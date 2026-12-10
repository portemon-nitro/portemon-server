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

	identityMu sync.Mutex
	limiter    *rateLimiter
	uploadSem  chan struct{}

	now     func() time.Time
	online  *onlineManager
	battles *battleManager
	rootCtx context.Context

	tradeMu      sync.Mutex
	tradeBrowses map[string]*tradeBrowse

	cancel     context.CancelFunc
	shutdownMu sync.Mutex
	serving    bool
	serveDone  chan struct{}
	shutdown   bool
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
		extraRoutes:  map[string]http.HandlerFunc{},
		serveDone:    make(chan struct{}),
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
		IdleTimeout:       65 * time.Second,
		MaxHeaderBytes:    16 << 10,
		BaseContext: func(net.Listener) context.Context {
			return rootCtx
		},
	}
	go s.onlineMaintenanceLoop()
	return s, nil
}

// Serve serves on listener until ctx is canceled or Shutdown is called,
// then drains in-flight handlers within the shutdown bound. A graceful
// stop returns nil.
func (s *Server) Serve(ctx context.Context, listener net.Listener) error {
	if listener == nil {
		return errors.New("server: nil listener")
	}
	s.shutdownMu.Lock()
	if s.serving {
		s.shutdownMu.Unlock()
		return errors.New("server: already serving")
	}
	if s.shutdown {
		s.shutdownMu.Unlock()
		return errors.New("server: already shut down")
	}
	s.serving = true
	s.shutdownMu.Unlock()

	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			// The parent context is already canceled; WithoutCancel
			// keeps its values while allowing a fresh drain bound.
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

// Shutdown stops admission, cancels process-owned waits, and drains
// handlers within ctx. It is idempotent. It never closes the borrowed
// database.
func (s *Server) Shutdown(ctx context.Context) error {
	s.shutdownMu.Lock()
	if s.shutdown {
		s.shutdownMu.Unlock()
		return nil
	}
	s.shutdown = true
	cancel := s.cancel
	s.shutdownMu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.closeOnlineSessionsOnShutdown()
	err := s.httpSrv.Shutdown(ctx)
	if err != nil {
		if closeErr := s.httpSrv.Close(); closeErr != nil {
			return fmt.Errorf("server: shutdown: %w (close: %w)", err, closeErr)
		}
		return fmt.Errorf("server: shutdown: %w", err)
	}
	return nil
}

// closeOnlineSessionsOnShutdown marks every active session closing
// for server shutdown and finalizes those proven to hold no
// operation reservation. Polls are already canceled through the
// root context.
func (s *Server) closeOnlineSessionsOnShutdown() {
	if s.online == nil {
		return
	}
	s.identityMu.Lock()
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
