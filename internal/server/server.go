package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/config"
	"github.com/portemon-nitro/portemon-server/internal/store"
	"github.com/portemon-nitro/portemon-server/internal/uuid"
)

// BuildInfo identifies the running binary. It is release identity, not
// gameplay compatibility.
type BuildInfo struct {
	Version   string
	Commit    string
	SourceURL string
}

// Server owns HTTP serving and process-lifetime state. It borrows the
// database: the caller closes the database after Shutdown.
type Server struct {
	cfg     config.Config
	db      *sql.DB
	log     *slog.Logger
	build   BuildInfo
	meta    store.Meta
	bootID  string
	httpSrv *http.Server

	// extraRoutes lets in-package tests attach handlers through the
	// production request boundary. It is never populated in production.
	extraRoutes map[string]http.HandlerFunc

	identityMu  sync.Mutex
	limiter     *rateLimiter
	uploadSem   chan struct{}
	downloadSem chan struct{}

	now     func() time.Time
	online  *onlineManager
	battles *battleManager
	rootCtx context.Context

	tradeMu      sync.Mutex
	tradeBrowses map[string]*tradeBrowse

	cancel          context.CancelFunc
	shutdownMu      sync.Mutex
	serving         bool
	served          bool
	serveDone       chan struct{}
	shutdownStarted bool
	shutdownDone    chan struct{}
	shutdownErr     error
	maintenanceDone chan struct{}
}

const defaultSourceURL = "https://github.com/portemon-nitro/portemon-server"

// New verifies dependencies and the current schema, reads the durable
// identity, and generates a fresh boot ID. It returns a fully usable
// server or an error without side effects.
func New(cfg config.Config, db *sql.DB, log *slog.Logger, build BuildInfo) (*Server, error) {
	if db == nil {
		return nil, errors.New("server: nil database")
	}
	if log == nil {
		log = slog.Default()
	}
	if build.Version == "" {
		build.Version = "dev"
	}
	if build.Commit == "" {
		build.Commit = "unknown"
	}
	if build.SourceURL == "" {
		build.SourceURL = defaultSourceURL
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	meta, err := store.ReadMeta(ctx, db, true)
	if err != nil {
		return nil, fmt.Errorf("server: verify schema: %w", err)
	}
	if cfg.StorageBudgetBytes <= 0 {
		cfg.StorageBudgetBytes = config.DefaultStorageBudgetBytes
	}
	rootCtx, rootCancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:          cfg,
		db:           db,
		log:          log,
		build:        build,
		meta:         meta,
		bootID:       uuid.New().String(),
		identityMu:   sync.Mutex{},
		limiter:      newRateLimiter(),
		uploadSem:    make(chan struct{}, 4),
		downloadSem:  make(chan struct{}, 2),
		extraRoutes:  map[string]http.HandlerFunc{},
		serveDone:    make(chan struct{}),
		shutdownDone: make(chan struct{}),
		cancel:       rootCancel,
		rootCtx:      rootCtx,
		now:          time.Now,
		tradeBrowses: map[string]*tradeBrowse{},
	}
	s.online = newOnlineManager(s)
	s.battles = newBattleManager(s)
	// Startup trade recovery runs before readiness: same-epoch
	// pending rounds from a previous boot abort durably here,
	// and a failure keeps the server from ever becoming ready.
	if err := recoverTrades(ctx, db, meta.RecoveryEpoch); err != nil {
		rootCancel()
		return nil, fmt.Errorf("server: recover trades: %w", err)
	}
	s.httpSrv = &http.Server{
		Handler:           http.HandlerFunc(s.dispatch),
		ReadHeaderTimeout: 5 * time.Second,
		// Bound total socket I/O so a stalled body or response
		// reader cannot hold admission slots or goroutines
		// indefinitely. Both exceed the 20s long-poll wait and
		// the 30s ordinary request deadline.
		ReadTimeout:    60 * time.Second,
		WriteTimeout:   60 * time.Second,
		IdleTimeout:    65 * time.Second,
		MaxHeaderBytes: 16 << 10,
		BaseContext: func(net.Listener) context.Context {
			return rootCtx
		},
	}
	// Maintenance starts only once Serve actually serves; a
	// failed listener startup has no worker to join.
	return s, nil
}

// cleanupContext bounds postcommit and shutdown cleanup work. It
// survives cancellation of the triggering request or root context
// (whose values it keeps) but never runs unbounded.
func (s *Server) cleanupContext() (context.Context, context.CancelFunc) {
	base := s.rootCtx
	if base == nil {
		base = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(base), 5*time.Second)
}

// Serve serves on listener until ctx is canceled or Shutdown is
// called, then drains in-flight handlers and joins the maintenance
// worker before returning. The borrowed database may be closed by
// the caller only after Serve returns. A graceful stop returns nil.
func (s *Server) Serve(ctx context.Context, listener net.Listener) error {
	if listener == nil {
		return errors.New("server: nil listener")
	}
	s.shutdownMu.Lock()
	if s.serving || s.served {
		s.shutdownMu.Unlock()
		return errors.New("server: already serving")
	}
	if s.shutdownStarted {
		s.shutdownMu.Unlock()
		return errors.New("server: already shut down")
	}
	s.serving = true
	s.served = true
	s.maintenanceDone = make(chan struct{})
	maintenanceDone := s.maintenanceDone
	s.shutdownMu.Unlock()

	go func() {
		defer close(maintenanceDone)
		s.onlineMaintenanceLoop()
	}()

	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			shutdownCtx, shutdownCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer shutdownCancel()
			if shutdownErr := s.Shutdown(shutdownCtx); shutdownErr != nil {
				s.log.Error("server shutdown after context cancel failed", slog.String("error", shutdownErr.Error()))
			}
		case <-stopWatch:
		}
	}()

	err := s.httpSrv.Serve(listener)
	close(stopWatch)
	// httpSrv.Serve returns as soon as the listener closes, which
	// can precede handler drain. Always join the single shutdown
	// owner so Serve never returns while handlers or maintenance
	// still run.
	shutdownCtx, shutdownCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	_ = s.Shutdown(shutdownCtx)
	shutdownCancel()
	s.shutdownMu.Lock()
	s.serving = false
	s.shutdownMu.Unlock()
	close(s.serveDone)

	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("server: serve: %w", err)
	}
	return nil
}

// Shutdown stops admission, cancels process-owned waits, drains
// handlers, and joins the maintenance worker. Concurrent callers
// all observe the same completion and result: the first caller
// owns the orchestration, later callers wait for its done channel
// (bounded by their own context). It never closes the borrowed
// database.
func (s *Server) Shutdown(ctx context.Context) error {
	s.shutdownMu.Lock()
	if s.shutdownStarted {
		done := s.shutdownDone
		s.shutdownMu.Unlock()
		select {
		case <-done:
			s.shutdownMu.Lock()
			err := s.shutdownErr
			s.shutdownMu.Unlock()
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.shutdownStarted = true
	done := s.shutdownDone
	s.shutdownMu.Unlock()

	go func() {
		err := s.doShutdown(ctx)
		s.shutdownMu.Lock()
		s.shutdownErr = err
		s.shutdownMu.Unlock()
		close(done)
	}()

	select {
	case <-done:
		s.shutdownMu.Lock()
		err := s.shutdownErr
		s.shutdownMu.Unlock()
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) doShutdown(ctx context.Context) error {
	if s.cancel != nil {
		s.cancel()
	}
	s.closeOnlineSessionsOnShutdown(ctx)
	err := s.httpSrv.Shutdown(ctx)
	if err != nil {
		if closeErr := s.httpSrv.Close(); closeErr != nil {
			err = fmt.Errorf("server: shutdown: %w (close: %w)", err, closeErr)
		} else {
			err = fmt.Errorf("server: shutdown: %w", err)
		}
	}
	s.shutdownMu.Lock()
	maintenanceDone := s.maintenanceDone
	s.shutdownMu.Unlock()
	if maintenanceDone != nil {
		select {
		case <-maintenanceDone:
		case <-ctx.Done():
			if err == nil {
				err = fmt.Errorf("server: shutdown: %w", ctx.Err())
			}
		}
	}
	return err
}

// closeOnlineSessionsOnShutdown marks every active session closing
// for server shutdown and finalizes those proven to hold no
// operation reservation. Polls are already canceled through the
// root context. The gate acquisition itself is bounded by ctx.
func (s *Server) closeOnlineSessionsOnShutdown(ctx context.Context) {
	if s.online == nil {
		return
	}
	acquired := make(chan struct{})
	go func() {
		s.identityMu.Lock()
		close(acquired)
	}()
	select {
	case <-acquired:
	case <-ctx.Done():
		return
	}
	defer s.identityMu.Unlock()
	m := s.online
	m.mu.Lock()
	var works []closeWork
	for _, sess := range m.sessions {
		if sess.state == "active" {
			works = append(works, m.closeSessionLocked(sess, "server_shutdown"))
		}
	}
	m.mu.Unlock()
	s.dispatchCloseWorks(works)
}
