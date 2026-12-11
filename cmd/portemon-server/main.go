// Command portemon-server is the single-binary coordination service.
// main owns the process lock, database, listener, and exit codes.
package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/portemon-nitro/portemon-server/internal/config"
	"github.com/portemon-nitro/portemon-server/internal/server"
	"github.com/portemon-nitro/portemon-server/internal/store"
)

// Release identity, set with -ldflags -X at build time.
var (
	version = "dev"
	commit  = "unknown"
)

const sourceURLBase = "https://github.com/portemon-nitro/portemon-server"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func writeLine(w io.Writer, line string) {
	if _, err := io.WriteString(w, line+"\n"); err != nil {
		return
	}
}

func reportError(w io.Writer, err error) {
	if _, writeErr := fmt.Fprintf(w, "error: %v\n", err); writeErr != nil {
		return
	}
}

func closeReporting(w io.Writer, name string, closer io.Closer) {
	if err := closer.Close(); err != nil {
		reportError(w, fmt.Errorf("close %s: %w", name, err))
	}
}

type versionResponse struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	GoVersion string `json:"go_version"`
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		writeLine(stderr, "usage: portemon-server <init|serve|migrate|snapshot|db-check|restore|moderation|version>")
		return 2
	}
	command, rest := args[0], args[1:]

	switch command {
	case "version":
		if len(rest) != 0 {
			writeLine(stderr, "usage: portemon-server version")
			return 2
		}
		body, err := json.Marshal(versionResponse{
			Version:   displayVersion(),
			Commit:    commit,
			GoVersion: goVersion(),
		})
		if err != nil {
			reportError(stderr, fmt.Errorf("marshal version: %w", err))
			return 1
		}
		writeLine(stdout, string(body))
		return 0
	case "init", "serve", "migrate", "db-check", "snapshot", "restore", "moderation":
		// handled below
	default:
		writeLine(stderr, fmt.Sprintf("unknown command %q", command))
		writeLine(stderr, "usage: portemon-server <init|serve|migrate|snapshot|db-check|restore|moderation|version>")
		return 2
	}

	// Argument shape is validated before configuration so usage errors
	// are reported consistently regardless of environment.
	var snapshotOutput, restoreSnapshot, restoreConfirm string
	var restoreResume bool
	var moderationAction, moderationRef, moderationReason string
	switch command {
	case "init", "serve", "migrate", "db-check":
		if len(rest) != 0 {
			writeLine(stderr, fmt.Sprintf("usage: portemon-server %s", command))
			return 2
		}
	case "restore":
		fs := flag.NewFlagSet("restore", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		snapshot := fs.String("snapshot", "", "completed snapshot directory")
		confirm := fs.String("confirm-service-id", "", "service ID confirmed by the operator")
		resume := fs.Bool("resume", false, "resume the recorded restore operation")
		if err := fs.Parse(rest); err != nil || fs.NArg() != 0 || *snapshot == "" || *confirm == "" {
			writeLine(stderr, "usage: portemon-server restore [--resume] --snapshot DIR --confirm-service-id UUID")
			return 2
		}
		restoreSnapshot, restoreConfirm, restoreResume = *snapshot, *confirm, *resume
	case "moderation":
		if len(rest) == 0 {
			writeLine(stderr, "usage: portemon-server moderation <lookup|ban|unban> --report-ref REF [--reason TEXT]")
			return 2
		}
		moderationAction = rest[0]
		if moderationAction != "lookup" && moderationAction != "ban" && moderationAction != "unban" {
			writeLine(stderr, "usage: portemon-server moderation <lookup|ban|unban> --report-ref REF [--reason TEXT]")
			return 2
		}
		fs := flag.NewFlagSet("moderation "+moderationAction, flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		reportRef := fs.String("report-ref", "", "32 lowercase hex report reference")
		var reasonFlag *string
		if moderationAction == "ban" {
			reasonFlag = fs.String("reason", "", "ban reason, 1-256 characters without control characters")
		}
		if err := fs.Parse(rest[1:]); err != nil || fs.NArg() != 0 || *reportRef == "" || (moderationAction == "ban" && reasonFlag == nil) {
			writeLine(stderr, "usage: portemon-server moderation <lookup|ban|unban> --report-ref REF [--reason TEXT]")
			return 2
		}
		moderationRef = *reportRef
		if reasonFlag != nil {
			moderationReason = *reasonFlag
		}
	case "snapshot":
		fs := flag.NewFlagSet("snapshot", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		output := fs.String("output", "", "snapshot output directory (must not exist)")
		if err := fs.Parse(rest); err != nil || fs.NArg() != 0 || *output == "" {
			writeLine(stderr, "usage: portemon-server snapshot --output DIR")
			return 2
		}
		snapshotOutput = *output
	}

	cfg, err := config.Load()
	if err != nil {
		reportError(stderr, err)
		return 1
	}
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))

	switch command {
	case "init":
		return runInit(ctx, cfg, stdout, stderr)
	case "migrate":
		return runMigrate(ctx, cfg, stdout, stderr)
	case "db-check":
		return runDBCheck(ctx, cfg, stdout, stderr)
	case "snapshot":
		return runSnapshot(ctx, cfg, snapshotOutput, stdout, stderr)
	case "restore":
		return runRestore(ctx, cfg, restoreSnapshot, restoreConfirm, restoreResume, stdout, stderr)
	case "serve":
		return runServe(ctx, cfg, log, stdout, stderr)
	case "moderation":
		return runModeration(ctx, cfg, moderationAction, moderationRef, moderationReason, stdout, stderr)
	default:
		return 2
	}
}

// goVersion returns runtime.Version() without experiment suffixes so the
// reported toolchain version stays stable.
func goVersion() string {
	v, _, _ := strings.Cut(runtime.Version(), "-X:")
	return v
}

func displayVersion() string {
	if version == "" {
		return "dev"
	}
	return version
}

func databasePath(cfg config.Config) string {
	return filepath.Join(cfg.DataDir, "portemon.db")
}

// acquireStorageLocks takes the service lock and then the maintenance
// lock, the fixed order for commands that need both. Callers release
// in reverse order via the returned closers.
func acquireStorageLocks(cfg config.Config, stderr io.Writer) (func(), bool) {
	serviceLock, err := store.AcquireServiceLock(cfg.DataDir)
	if err != nil {
		reportError(stderr, err)
		return nil, false
	}
	maintenanceLock, err := store.AcquireMaintenanceLock(cfg.DataDir)
	if err != nil {
		closeReporting(stderr, "service lock", serviceLock)
		reportError(stderr, err)
		return nil, false
	}
	return func() {
		closeReporting(stderr, "maintenance lock", maintenanceLock)
		closeReporting(stderr, "service lock", serviceLock)
	}, true
}

func requireNoRestore(cfg config.Config, stderr io.Writer) bool {
	if err := store.RequireNoRestore(cfg.DataDir); err != nil {
		reportError(stderr, err)
		return false
	}
	return true
}

func runRestore(ctx context.Context, cfg config.Config, snapshotDir, confirmServiceID string, resume bool, stdout, stderr io.Writer) int {
	if cfg.Mode == config.ModeProduction {
		info, err := os.Stat(cfg.DataDir)
		if err != nil || !info.IsDir() {
			writeLine(stderr, "error: production data directory must already exist")
			return 1
		}
	}
	release, ok := acquireStorageLocks(cfg, stderr)
	if !ok {
		return 1
	}
	defer release()
	result, err := store.Restore(ctx, cfg.DataDir, snapshotDir, confirmServiceID, resume)
	if err != nil {
		reportError(stderr, err)
		return 1
	}
	body, err := json.Marshal(result)
	if err != nil {
		reportError(stderr, fmt.Errorf("marshal restore result: %w", err))
		return 1
	}
	writeLine(stdout, string(body))
	return 0
}

func runInit(ctx context.Context, cfg config.Config, stdout, stderr io.Writer) int {
	if cfg.Mode == config.ModeProduction {
		info, err := os.Stat(cfg.DataDir)
		if err != nil || !info.IsDir() {
			writeLine(stderr, "error: production data directory must already exist")
			return 1
		}
	} else if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		reportError(stderr, fmt.Errorf("create data directory: %w", err))
		return 1
	}
	release, ok := acquireStorageLocks(cfg, stderr)
	if !ok {
		return 1
	}
	defer release()
	if !requireNoRestore(cfg, stderr) {
		return 1
	}

	path := databasePath(cfg)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- path is the operator-configured data directory, created exclusively
	if err != nil {
		reportError(stderr, fmt.Errorf("create database: %w", err))
		return 1
	}
	if closeErr := file.Close(); closeErr != nil {
		reportError(stderr, fmt.Errorf("close new database file: %w", closeErr))
		return 1
	}

	initialized := false
	defer func() {
		if !initialized {
			// Remove only files this init created.
			for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
				if removeErr := os.Remove(path + suffix); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
					reportError(stderr, fmt.Errorf("remove incomplete database: %w", removeErr))
				}
			}
		}
	}()

	db, err := store.Open(ctx, path)
	if err != nil {
		reportError(stderr, err)
		return 1
	}
	defer closeReporting(stderr, "database", db)
	if err := store.Init(ctx, db); err != nil {
		reportError(stderr, err)
		return 1
	}
	initialized = true
	writeLine(stdout, `{"status":"ok","command":"init"}`)
	return 0
}

func runMigrate(ctx context.Context, cfg config.Config, stdout, stderr io.Writer) int {
	release, ok := acquireStorageLocks(cfg, stderr)
	if !ok {
		return 1
	}
	defer release()
	if !requireNoRestore(cfg, stderr) {
		return 1
	}
	db, err := store.Open(ctx, databasePath(cfg))
	if err != nil {
		reportError(stderr, err)
		return 1
	}
	defer closeReporting(stderr, "database", db)
	if _, err := store.ReadMeta(ctx, db, false); err != nil {
		reportError(stderr, fmt.Errorf("database is not initialized: %w", err))
		return 1
	}
	if err := store.Migrate(ctx, db); err != nil {
		reportError(stderr, err)
		return 1
	}
	writeLine(stdout, `{"status":"ok","command":"migrate"}`)
	return 0
}

func runDBCheck(ctx context.Context, cfg config.Config, stdout, stderr io.Writer) int {
	maintenanceLock, err := store.AcquireMaintenanceLock(cfg.DataDir)
	if err != nil {
		reportError(stderr, err)
		return 1
	}
	defer closeReporting(stderr, "maintenance lock", maintenanceLock)
	if !requireNoRestore(cfg, stderr) {
		return 1
	}
	if err := store.Check(ctx, databasePath(cfg)); err != nil {
		reportError(stderr, err)
		return 1
	}
	writeLine(stdout, `{"status":"ok","command":"db-check"}`)
	return 0
}

func runSnapshot(ctx context.Context, cfg config.Config, output string, stdout, stderr io.Writer) int {
	maintenanceLock, err := store.AcquireMaintenanceLock(cfg.DataDir)
	if err != nil {
		reportError(stderr, err)
		return 1
	}
	defer closeReporting(stderr, "maintenance lock", maintenanceLock)
	if !requireNoRestore(cfg, stderr) {
		return 1
	}
	if err := store.Snapshot(ctx, databasePath(cfg), output, commit); err != nil {
		reportError(stderr, err)
		return 1
	}
	writeLine(stdout, `{"status":"ok","command":"snapshot"}`)
	return 0
}

// runModeration executes one offline operator action under the
// exclusive storage lock. The service must be stopped: while it
// serves, the lock is held and the command refuses without
// touching the database. Output is operator-only JSON with no
// credential material.
func runModeration(ctx context.Context, cfg config.Config, action, reportRef, reason string, stdout, stderr io.Writer) int {
	release, ok := acquireStorageLocks(cfg, stderr)
	if !ok {
		return 1
	}
	defer release()
	if !requireNoRestore(cfg, stderr) {
		return 1
	}
	db, err := store.Open(ctx, databasePath(cfg))
	if err != nil {
		reportError(stderr, err)
		return 1
	}
	defer closeReporting(stderr, "database", db)
	if _, err := store.SchemaVersion(ctx, db, true); err != nil {
		reportError(stderr, err)
		return 1
	}
	var result server.ModerationAccount
	switch action {
	case "lookup":
		result, err = server.LookupModerationAccount(ctx, db, reportRef)
	case "ban":
		result, err = server.BanModerationAccount(ctx, db, reportRef, reason)
	case "unban":
		result, err = server.UnbanModerationAccount(ctx, db, reportRef)
	default:
		reportError(stderr, fmt.Errorf("unknown moderation action %q", action))
		return 1
	}
	if err != nil {
		reportError(stderr, err)
		return 1
	}
	body, err := json.Marshal(result)
	if err != nil {
		reportError(stderr, fmt.Errorf("marshal moderation result: %w", err))
		return 1
	}
	writeLine(stdout, string(body))
	return 0
}

func runServe(ctx context.Context, cfg config.Config, log *slog.Logger, _ io.Writer, stderr io.Writer) int {
	lock, err := store.AcquireServiceLock(cfg.DataDir)
	if err != nil {
		reportError(stderr, err)
		return 1
	}
	defer closeReporting(stderr, "service lock", lock)
	if !requireNoRestore(cfg, stderr) {
		return 1
	}

	db, err := store.Open(ctx, databasePath(cfg))
	if err != nil {
		reportError(stderr, err)
		return 1
	}
	defer closeReporting(stderr, "database", db)

	build := server.BuildInfo{
		Version:   displayVersion(),
		Commit:    commit,
		SourceURL: sourceURL(),
	}
	srv, err := server.New(cfg, db, log, build) //nolint:contextcheck // the constructor signature carries no context; its startup check is internally bounded
	if err != nil {
		reportError(stderr, err)
		return 1
	}
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		reportError(stderr, fmt.Errorf("listen: %w", err))
		return 1
	}
	log.Info("serving", slog.String("listen", cfg.Listen))
	if err := srv.Serve(ctx, listener); err != nil {
		if errors.Is(err, context.Canceled) {
			return 0
		}
		reportError(stderr, err)
		return 1
	}
	return 0
}

func sourceURL() string {
	if commit == "unknown" || commit == "" {
		return sourceURLBase
	}
	if strings.Contains(commit, "/") || strings.Contains(commit, "?") || strings.Contains(commit, "#") {
		return sourceURLBase
	}
	return sourceURLBase + "/commit/" + commit
}
