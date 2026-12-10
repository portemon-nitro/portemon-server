package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func tryGet(url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	return http.DefaultClient.Do(req)
}

func setDataEnv(t *testing.T, dir, listen string) {
	t.Helper()
	t.Setenv("PORTEMON_MODE", "development")
	t.Setenv("PORTEMON_DATA_DIR", dir)
	t.Setenv("PORTEMON_LISTEN", listen)
	t.Setenv("PORTEMON_LOG_LEVEL", "info")
}

func runCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestVersionCommand(t *testing.T) {
	// version must not require server configuration.
	for _, key := range []string{"PORTEMON_MODE", "PORTEMON_DATA_DIR"} {
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	code, stdout, _ := runCLI(t, "version")
	if code != 0 {
		t.Fatalf("version exit = %d", code)
	}
	var resp versionResponse
	if err := json.Unmarshal([]byte(stdout), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Version == "" || resp.Commit == "" {
		t.Errorf("version response = %+v", resp)
	}
	if resp.GoVersion == "" || resp.GoVersion[:2] != "go" {
		t.Errorf("go_version = %q", resp.GoVersion)
	}
}

func TestUsageErrors(t *testing.T) {
	for _, args := range [][]string{nil, {"bogus"}, {"version", "extra"}, {"init", "extra"}} {
		code, _, _ := runCLI(t, args...)
		if code != 2 {
			t.Errorf("args %v exit = %d, want 2", args, code)
		}
	}
}

func TestServeRefusesMissingDatabase(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	setDataEnv(t, dir, "127.0.0.1:0")
	code, _, stderr := runCLI(t, "serve")
	if code == 0 {
		t.Fatalf("serve on missing database succeeded (stderr: %s)", stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "portemon.db")); !os.IsNotExist(err) {
		t.Fatalf("serve created a database file (stat err = %v)", err)
	}
}

func TestInitMigrateCheckSnapshotLifecycle(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	setDataEnv(t, dir, "127.0.0.1:0")

	if code, _, stderr := runCLI(t, "init"); code != 0 {
		t.Fatalf("init = %d (%s)", code, stderr)
	}
	if code, _, _ := runCLI(t, "init"); code == 0 {
		t.Fatal("second init succeeded")
	}
	if code, _, stderr := runCLI(t, "migrate"); code != 0 {
		t.Fatalf("migrate = %d (%s)", code, stderr)
	}
	if code, _, stderr := runCLI(t, "db-check"); code != 0 {
		t.Fatalf("db-check = %d (%s)", code, stderr)
	}
	out := filepath.Join(t.TempDir(), "snap")
	if code, _, stderr := runCLI(t, "snapshot", "--output", out); code != 0 {
		t.Fatalf("snapshot = %d (%s)", code, stderr)
	}
	for _, name := range []string{"portemon.db", "manifest.json"} {
		if _, err := os.Stat(filepath.Join(out, name)); err != nil {
			t.Errorf("snapshot missing %s: %v", name, err)
		}
	}
	if code, _, _ := runCLI(t, "snapshot", "--output", out); code == 0 {
		t.Fatal("snapshot into existing directory succeeded")
	}
	if code, _, _ := runCLI(t, "snapshot"); code != 2 {
		t.Fatalf("snapshot without --output exit = %d, want 2", code)
	}

	// The snapshot is itself a valid data directory, and db-check on
	// the live database still passes afterwards.
	setDataEnv(t, out, "127.0.0.1:0")
	if code, _, stderr := runCLI(t, "db-check"); code != 0 {
		t.Fatalf("snapshot db-check = %d (%s)", code, stderr)
	}
}

func TestServeStartsAndCompetingProcessRefused(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if closeErr := listener.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	setDataEnv(t, dir, addr)

	if code, _, stderr := runCLI(t, "init"); code != 0 {
		t.Fatalf("init = %d (%s)", code, stderr)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		var stdout, stderr bytes.Buffer
		done <- run(ctx, []string{"serve"}, &stdout, &stderr)
	}()

	base := "http://" + addr
	deadline := time.Now().Add(5 * time.Second)
	up := false
	for time.Now().Before(deadline) {
		resp, getErr := tryGet(base + "/healthz")
		if getErr == nil {
			if closeErr := resp.Body.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			up = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !up {
		cancel()
		t.Fatal("server never became ready")
	}
	resp, err := tryGet(base + "/v1/info")
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if closeErr := resp.Body.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"protocol_version":1`)) {
		t.Fatalf("info = %d %s", resp.StatusCode, body)
	}

	// A competing serve must fail on the service lock while the first
	// process (goroutine here, same flock semantics) is running.
	if code, _, _ := runCLI(t, "serve"); code == 0 {
		t.Fatal("competing serve succeeded")
	}

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("serve shutdown exit = %d, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not stop after cancel")
	}

	// Lock released: a fresh serve can start again.
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan int, 1)
	go func() {
		var stdout, stderr bytes.Buffer
		done2 <- run(ctx2, []string{"serve"}, &stdout, &stderr)
	}()
	deadline = time.Now().Add(5 * time.Second)
	up = false
	for time.Now().Before(deadline) {
		resp, getErr := tryGet(base + "/healthz")
		if getErr == nil {
			if closeErr := resp.Body.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			up = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !up {
		cancel2()
		t.Fatal("restarted server never became ready")
	}
	cancel2()
	select {
	case code := <-done2:
		if code != 0 {
			t.Fatalf("restarted serve exit = %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("restarted serve did not stop")
	}
}
