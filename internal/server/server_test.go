package server

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/config"
	"github.com/portemon-nitro/portemon-server/internal/store"
)

func testConfig(dataDir string) config.Config {
	return config.Config{
		Mode:     config.ModeDevelopment,
		DataDir:  dataDir,
		Listen:   "127.0.0.1:0",
		LogLevel: slog.LevelInfo,
	}
}

func initDBAt(t *testing.T, dir string) *sql.DB {
	t.Helper()
	path := filepath.Join(dir, "portemon.db")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- test-only temp directory path
	if err != nil {
		t.Fatal(err)
	}
	if closeErr := file.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	db, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Init(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	return db
}

func quietLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

func mustClose(t *testing.T, closer io.Closer) {
	t.Helper()
	if err := closer.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
}

func freeListener(t *testing.T) net.Listener {
	t.Helper()
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return listener
}

func getJSON(t *testing.T, url string) (int, http.Header, []byte) {
	t.Helper()
	req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil) // #nosec G107 -- test helper only requests loopback test servers
	if reqErr != nil {
		t.Fatal(reqErr)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer mustClose(t, resp.Body)
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, body
}

func TestCoreEndpointsAndRestartIdentity(t *testing.T) {
	dir := t.TempDir()
	db := initDBAt(t, dir)
	cfg := testConfig(dir)
	ctx := context.Background()
	meta, err := store.ReadMeta(ctx, db, true)
	if err != nil {
		t.Fatal(err)
	}

	srv, err := New(cfg, db, quietLogger(), BuildInfo{Version: "test", Commit: "abc123", SourceURL: "https://example.invalid/src"})
	if err != nil {
		t.Fatal(err)
	}
	listener := freeListener(t)
	base := "http://" + listener.Addr().String()

	serveCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(serveCtx, listener) }()

	status, header, body := getJSON(t, base+"/healthz")
	if status != http.StatusOK || stringsStatus(body) != "ok" {
		t.Fatalf("healthz = %d %s", status, body)
	}
	if header.Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", header.Get("Cache-Control"))
	}
	if header.Get("X-Portemon-Recovery-Epoch") != meta.RecoveryEpoch {
		t.Errorf("epoch header = %q, want %q", header.Get("X-Portemon-Recovery-Epoch"), meta.RecoveryEpoch)
	}

	status, _, body = getJSON(t, base+"/readyz")
	if status != http.StatusOK || stringsStatus(body) != "ok" {
		t.Fatalf("readyz = %d %s", status, body)
	}

	status, _, body = getJSON(t, base+"/v1/info")
	if status != http.StatusOK {
		t.Fatalf("info = %d %s", status, body)
	}
	var info infoResponse
	if unmarshalErr := json.Unmarshal(body, &info); unmarshalErr != nil {
		t.Fatal(unmarshalErr)
	}
	if info.ProtocolVersion != 1 {
		t.Errorf("protocol_version = %d, want 1", info.ProtocolVersion)
	}
	if info.ServiceID != meta.ServiceID || info.RecoveryEpoch != meta.RecoveryEpoch {
		t.Errorf("info identity mismatch: %+v vs %+v", info, meta)
	}
	if info.BootID == "" {
		t.Error("boot_id is empty")
	}
	if info.Build.Version != "test" || info.Build.Commit != "abc123" || info.Build.SourceURL != "https://example.invalid/src" {
		t.Errorf("build = %+v", info.Build)
	}

	// Unknown route: envelope 404.
	status, _, body = getJSON(t, base+"/missing")
	if status != http.StatusNotFound {
		t.Fatalf("missing route = %d, want 404", status)
	}
	var env errorEnvelope
	if unmarshalErr := json.Unmarshal(body, &env); unmarshalErr != nil {
		t.Fatal(unmarshalErr)
	}
	if env.Error.Code != "not_found" || env.Error.RequestID == "" {
		t.Errorf("404 envelope = %+v", env.Error)
	}

	// Wrong method: envelope 405 with Allow.
	postReq, postErr := http.NewRequestWithContext(context.Background(), http.MethodPost, base+"/v1/info", nil)
	if postErr != nil {
		t.Fatal(postErr)
	}
	postReq.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(postReq)
	if err != nil {
		t.Fatal(err)
	}
	if closeErr := resp.Body.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST info = %d, want 405", resp.StatusCode)
	}
	if resp.Header.Get("Allow") != http.MethodGet {
		t.Errorf("Allow = %q, want GET", resp.Header.Get("Allow"))
	}

	bootID := info.BootID

	// Shutdown via context, then a fresh server on the same database:
	// identity persists, boot ID changes.
	cancel()
	select {
	case recvErr := <-done:
		if recvErr != nil {
			t.Fatalf("Serve returned %v", recvErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
	srv2, err := New(cfg, db, quietLogger(), BuildInfo{})
	if err != nil {
		t.Fatal(err)
	}
	listener2 := freeListener(t)
	base2 := "http://" + listener2.Addr().String()
	ctx2, cancel2 := context.WithCancel(ctx)
	done2 := make(chan error, 1)
	go func() { done2 <- srv2.Serve(ctx2, listener2) }()
	defer cancel2()
	_, _, body = getJSON(t, base2+"/v1/info")
	var info2 infoResponse
	if unmarshalErr := json.Unmarshal(body, &info2); unmarshalErr != nil {
		t.Fatal(unmarshalErr)
	}
	if info2.ServiceID != info.ServiceID || info2.RecoveryEpoch != info.RecoveryEpoch {
		t.Errorf("identity changed across restart: %+v -> %+v", info, info2)
	}
	if info2.BootID == bootID {
		t.Error("boot_id repeated across restarts")
	}
	cancel2()
	select {
	case recvErr := <-done2:
		if recvErr != nil {
			t.Fatalf("second Serve returned %v", recvErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second Serve did not return")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func stringsStatus(body []byte) string {
	var sr statusResponse
	if err := json.Unmarshal(body, &sr); err != nil {
		return "<invalid>"
	}
	return sr.Status
}

func TestReadinessFailureIs503(t *testing.T) {
	dir := t.TempDir()
	db := initDBAt(t, dir)
	srv, err := New(testConfig(dir), db, quietLogger(), BuildInfo{})
	if err != nil {
		t.Fatal(err)
	}
	// Break the borrowed database the way a closed pool would.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	listener := freeListener(t)
	base := "http://" + listener.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, listener) }()
	defer func() {
		cancel()
		if recvErr := <-done; recvErr != nil {
			t.Errorf("Serve: %v", recvErr)
		}
	}()

	status, _, body := getJSON(t, base+"/readyz")
	if status != http.StatusServiceUnavailable {
		t.Fatalf("readyz with closed db = %d %s, want 503", status, body)
	}
	var env errorEnvelope
	if unmarshalErr := json.Unmarshal(body, &env); unmarshalErr != nil {
		t.Fatal(unmarshalErr)
	}
	if env.Error.Code != "unavailable" || !env.Error.Retryable {
		t.Errorf("readiness envelope = %+v", env.Error)
	}
	// Liveness still answers without storage.
	status, _, _ = getJSON(t, base+"/healthz")
	if status != http.StatusOK {
		t.Errorf("healthz with closed db = %d, want 200", status)
	}
}

func TestShutdownCancelsWaitingHandler(t *testing.T) {
	dir := t.TempDir()
	db := initDBAt(t, dir)
	defer mustClose(t, db)
	srv, err := New(testConfig(dir), db, quietLogger(), BuildInfo{})
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	started := make(chan struct{})
	srv.extraRoutes["/wait"] = func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(released)
		w.WriteHeader(http.StatusOK)
	}

	listener := freeListener(t)
	base := "http://" + listener.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, listener) }()

	type result struct{}
	resCh := make(chan result, 1)
	go func() {
		defer func() { resCh <- result{} }()
		req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodGet, base+"/wait", nil)
		if reqErr != nil {
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return
		}
		if closeErr := resp.Body.Close(); closeErr != nil {
			return
		}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("waiting handler never started")
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- srv.Shutdown(shutdownCtx) }()

	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("waiting handler was not released by shutdown/cancel")
	}
	select {
	case recvErr := <-shutdownDone:
		if recvErr != nil {
			t.Fatalf("Shutdown: %v", recvErr)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("Shutdown did not return in bound")
	}
	select {
	case recvErr := <-done:
		if recvErr != nil {
			t.Fatalf("Serve: %v", recvErr)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("Serve did not return")
	}
	select {
	case <-resCh:
	case <-time.After(5 * time.Second):
		t.Fatal("client request never completed")
	}
	cancel()

	// The database was borrowed: still usable and closable by its owner,
	// and the service lock can be taken again once released by the owner
	// process logic (here: no lock was taken by the test server).
	if _, err := store.ReadMeta(context.Background(), db, true); err != nil {
		t.Fatalf("database unusable after server shutdown: %v", err)
	}
}

func TestNewRejectsNilDatabase(t *testing.T) {
	if _, err := New(testConfig(t.TempDir()), nil, quietLogger(), BuildInfo{}); err == nil {
		t.Fatal("New with nil database succeeded")
	}
}
