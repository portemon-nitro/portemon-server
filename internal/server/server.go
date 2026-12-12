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
	"sync/atomic"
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

	// nowFunc holds the clock (func() time.Time) atomically: the
	// server runs maintenance goroutines from construction, and
	// tests install fake clocks after Serve has started.
	nowFunc atomic.Value
	// freeSpace reports bytes available on the data filesystem;
	// nil uses statfs. In-package tests override it as the narrow
	// capacity seam for low-space admission tests.
	freeSpace func() (int64, error)
	online    *onlineManager
	battles   *battleManager
	rootCtx   context.Context

	tradeMu      sync.Mutex
	tradeBrowses map[string]*tradeBrowse

	gifts *giftCatalog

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

// now reports the current time from the installed clock.
func (s *Server) now() time.Time {
	if fn, ok := s.nowFunc.Load().(func() time.Time); ok && fn != nil {
		return fn()
	}
	return time.Now()
}

// setNow installs the server clock. It is safe to call while the
// server is serving; tests use it to install fake clocks.
func (s *Server) setNow(fn func() time.Time) {
	s.nowFunc.Store(fn)
}

const defaultSourceURL = "https://github.com/portemon-nitro/portemon-server"

// normalizeBuildInfo fills empty BuildInfo fields with their defaults.
func normalizeBuildInfo(build BuildInfo) BuildInfo {
	if build.Version == "" {
		build.Version = "dev"
	}
	if build.Commit == "" {
		build.Commit = "unknown"
	}
	if build.SourceURL == "" {
		build.SourceURL = defaultSourceURL
	}
	return build
}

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
	build = normalizeBuildInfo(build)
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
		limiter:      newRateLimiter(),
		uploadSem:    make(chan struct{}, 4),
		downloadSem:  make(chan struct{}, 2),
		extraRoutes:  map[string]http.HandlerFunc{},
		serveDone:    make(chan struct{}),
		shutdownDone: make(chan struct{}),
		cancel:       rootCancel,
		rootCtx:      rootCtx,
		tradeBrowses: map[string]*tradeBrowse{},
	}
	s.nowFunc.Store(time.Now)
	s.online = newOnlineManager(s)
	s.battles = newBattleManager(s)
	catalog, err := loadGiftCatalog()
	if err != nil {
		rootCancel()
		return nil, err
	}
	s.gifts = catalog
	// Startup trade recovery runs before readiness: same-epoch
	// pending rounds from a previous boot abort durably here,
	// and a failure keeps the server from ever becoming ready.
	if err := recoverTrades(ctx, db, meta.RecoveryEpoch); err != nil {
		rootCancel()
		return nil, fmt.Errorf("server: recover trades: %w", err)
	}
	s.httpSrv = s.httpServer(rootCtx)
	// Maintenance starts only once Serve actually serves; a
	// failed listener startup has no worker to join.
	return s, nil
}

// httpServer builds the HTTP server bound to rootCtx.
func (s *Server) httpServer(rootCtx context.Context) *http.Server {
	return &http.Server{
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

// lockIdentity acquires the identity gate and returns its unlock
// as an idempotent function. Scope it with defer around the
// mutation-only closure so a panic cannot strand the gate, while
// still releasing explicitly before response transmission.
func (s *Server) lockIdentity() func() {
	s.identityMu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() { s.identityMu.Unlock() })
	}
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
			shutdownCtx, shutdownCancel := drainContext(ctx)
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
	// still run, and propagate its actual result: only a
	// successful drain proves the caller may relinquish the
	// borrowed database and service lock as a clean stop.
	shutdownCtx, shutdownCancel := drainContext(ctx)
	shutdownErr := s.Shutdown(shutdownCtx)
	shutdownCancel()
	s.shutdownMu.Lock()
	s.serving = false
	s.shutdownMu.Unlock()
	close(s.serveDone)

	if shutdownErr != nil {
		return fmt.Errorf("server: shutdown: %w", shutdownErr)
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("server: serve: %w", err)
	}
	return nil
}

// drainContext bounds a shutdown drain under parent.
func drainContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
}

// awaitShutdown waits for done or ctx cancellation and, once done
// closes, returns the shutdown result recorded under shutdownMu.
func (s *Server) awaitShutdown(ctx context.Context, done chan struct{}) error {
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
		return s.awaitShutdown(ctx, done)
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

	return s.awaitShutdown(ctx, done)
}

func (s *Server) doShutdown(ctx context.Context) error {
	if s.cancel != nil {
		s.cancel()
	}
	// Drain admitted handlers first, bounded by the one shared
	// shutdown budget (never a fresh timeout per session or pass).
	// On expiry the listener/connections are force-closed and the
	// failure is reported — never disguised as a clean drain.
	err := s.httpSrv.Shutdown(ctx)
	if err != nil {
		if closeErr := s.httpSrv.Close(); closeErr != nil {
			err = fmt.Errorf("server: shutdown: %w (close: %w)", err, closeErr)
		} else {
			err = fmt.Errorf("server: shutdown: %w", err)
		}
	}
	s.closeOnlineSessionsOnShutdown(ctx)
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

// closeOnlineSessionsOnShutdown best-effort marks active
// sessions closing for server shutdown. It never blocks on the
// identity gate: if the gate is held (a handler or maintenance
// pass is finishing under the same budget), ephemeral closure is
// skipped and the already-existing durable restart recovery
// owns any interrupted round. No goroutine is ever spawned to
// acquire the gate, so no lock ownership can outlive this call.
// Marking is in-memory only (no dispatch, no database work): the
// process owns no live traffic by the time this runs.
func (s *Server) closeOnlineSessionsOnShutdown(ctx context.Context) {
	if s.online == nil {
		return
	}
	if ctx.Err() != nil {
		return
	}
	if !s.identityMu.TryLock() {
		s.log.Debug("shutdown session closure skipped; gate busy, restart recovery applies")
		return
	}
	defer s.identityMu.Unlock()
	m := s.online
	m.mu.Lock()
	for _, sess := range m.sessions {
		if sess.state == sessionActive {
			_ = m.closeSessionLocked(sess, "server_shutdown")
		}
	}
	m.mu.Unlock()
}
