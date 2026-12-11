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
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/portemon-nitro/portemon-server/internal/store"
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
	deadline := time.Now().Add(10 * time.Second)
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

	stopServe(t, cancel, done)

	// Lock released: a fresh serve can start again.
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan int, 1)
	go func() {
		var stdout, stderr bytes.Buffer
		done2 <- run(ctx2, []string{"serve"}, &stdout, &stderr)
	}()
	deadline = time.Now().Add(10 * time.Second)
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
	stopServe(t, cancel2, done2)
}

type infoBody struct {
	ProtocolVersion int    `json:"protocol_version"`
	ServiceID       string `json:"service_id"`
	RecoveryEpoch   string `json:"recovery_epoch"`
	BootID          string `json:"boot_id"`
}

type restoreResultBody struct {
	ServiceID         string `json:"service_id"`
	SourceEpoch       string `json:"source_epoch"`
	RecoveryEpoch     string `json:"recovery_epoch"`
	RecoveryDirectory string `json:"recovery_directory"`
	RestoredAt        any    `json:"restored_at"`
}

func freeListenAddr(t *testing.T) string {
	t.Helper()
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if closeErr := listener.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	return addr
}

func serveAsync(t *testing.T, addr string) (context.CancelFunc, chan int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		var stdout, stderr bytes.Buffer
		done <- run(ctx, []string{"serve"}, &stdout, &stderr)
	}()
	base := "http://" + addr
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp, getErr := tryGet(base + "/healthz")
		if getErr == nil {
			if closeErr := resp.Body.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			return cancel, done
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	t.Fatal("server never became ready")
	return cancel, done
}

func stopServe(t *testing.T, cancel context.CancelFunc, done chan int) {
	t.Helper()
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("serve shutdown exit = %d, want 0", code)
		}
	// The server's own shutdown budget is 10s (Serve's drain
	// context), and net/http Shutdown polls for quiescence —
	// including its 5s grace for a just-accepted connection —
	// so a wall-clock wait must exceed that budget plus
	// scheduling slack under parallel -race package load. A
	// shutdown that truly exceeds its budget still fails
	// here via the nonzero exit-code assertion above.
	case <-time.After(20 * time.Second):
		t.Fatal("serve did not stop after cancel")
	}
}

func getInfo(t *testing.T, addr string) (infoBody, http.Header) {
	t.Helper()
	resp, err := tryGet("http://" + addr + "/v1/info")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("info = %d %s", resp.StatusCode, body)
	}
	var info infoBody
	if err := json.Unmarshal(body, &info); err != nil {
		t.Fatal(err)
	}
	if info.ServiceID == "" || info.RecoveryEpoch == "" || info.BootID == "" {
		t.Fatalf("info identity incomplete: %+v", info)
	}
	return info, resp.Header
}

func liveMeta(t *testing.T, addr string) store.Meta {
	t.Helper()
	info, _ := getInfo(t, addr)
	return store.Meta{ServiceID: info.ServiceID, RecoveryEpoch: info.RecoveryEpoch}
}

func parseRestoreResult(t *testing.T, stdout string) restoreResultBody {
	t.Helper()
	var result restoreResultBody
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("restore output is not the typed result (%v): %s", err, stdout)
	}
	if result.ServiceID == "" || result.SourceEpoch == "" || result.RecoveryEpoch == "" {
		t.Fatalf("restore result identity incomplete: %+v", result)
	}
	if result.RestoredAt == nil || result.RestoredAt == "" {
		t.Errorf("restore result has no restored_at: %+v", result)
	}
	return result
}

// holdMaintenanceLock takes the maintenance flock directly, the way a
// competing storage command would, so contention is exercised through
// the lock protocol rather than through a test-only shortcut.
func holdMaintenanceLock(t *testing.T, dir string) *os.File {
	t.Helper()
	file, err := os.OpenFile(filepath.Join(dir, ".maintenance.lock"), os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- test-only temp path
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	return file
}

func TestRestoreUsageErrors(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	setDataEnv(t, dir, "127.0.0.1:0")
	snap := filepath.Join(t.TempDir(), "snap")
	someUUID := "123e4567-e89b-12d3-a456-426614174000"
	for _, args := range [][]string{
		{"restore"},
		{"restore", "--snapshot", snap},
		{"restore", "--confirm-service-id", someUUID},
		{"restore", "--snapshot", snap, "--confirm-service-id", someUUID, "extra"},
		{"restore", "--snapshot", snap, "--confirm-service-id", someUUID, "--bogus"},
		{"restore", "--resume"},
	} {
		if code, _, _ := runCLI(t, args...); code != 2 {
			t.Errorf("args %v exit = %d, want 2", args, code)
		}
	}
}

func TestRestoreCommandRotatesEpochAndServeShowsIt(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	addr := freeListenAddr(t)
	setDataEnv(t, dir, addr)

	if code, _, stderr := runCLI(t, "init"); code != 0 {
		t.Fatalf("init = %d (%s)", code, stderr)
	}
	snap := filepath.Join(t.TempDir(), "snap")
	if code, _, stderr := runCLI(t, "snapshot", "--output", snap); code != 0 {
		t.Fatalf("snapshot = %d (%s)", code, stderr)
	}

	cancel, done := serveAsync(t, addr)
	before := liveMeta(t, addr)
	stopServe(t, cancel, done)

	// Wrong confirmation fails and changes nothing.
	other := "223e4567-e89b-12d3-a456-426614174001"
	if code, _, _ := runCLI(t, "restore", "--snapshot", snap, "--confirm-service-id", other); code == 0 {
		t.Fatal("restore with wrong confirmation succeeded")
	}
	cancel, done = serveAsync(t, addr)
	if after := liveMeta(t, addr); after.RecoveryEpoch != before.RecoveryEpoch {
		t.Fatalf("epoch changed after refused restore: %q -> %q", before.RecoveryEpoch, after.RecoveryEpoch)
	}
	stopServe(t, cancel, done)

	code, stdout, stderr := runCLI(t, "restore", "--snapshot", snap, "--confirm-service-id", before.ServiceID)
	if code != 0 {
		t.Fatalf("restore = %d (%s)", code, stderr)
	}
	result := parseRestoreResult(t, stdout)
	if result.ServiceID != before.ServiceID {
		t.Errorf("result service_id = %q, want %q", result.ServiceID, before.ServiceID)
	}
	if result.SourceEpoch != before.RecoveryEpoch {
		t.Errorf("result source_epoch = %q, want %q", result.SourceEpoch, before.RecoveryEpoch)
	}
	if result.RecoveryEpoch == before.RecoveryEpoch {
		t.Error("restore result epoch was not rotated")
	}
	if result.RecoveryDirectory == "" {
		t.Error("restore result has no recovery directory")
	} else if info, err := os.Stat(result.RecoveryDirectory); err != nil || !info.IsDir() {
		t.Errorf("recovery directory %q is not a directory: %v", result.RecoveryDirectory, err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".restore-in-progress")); !os.IsNotExist(err) {
		t.Errorf("marker left behind after successful CLI restore (err=%v)", err)
	}

	// Resume with no recorded operation is an error, not a new restore.
	if code, _, _ := runCLI(t, "restore", "--resume", "--snapshot", snap, "--confirm-service-id", before.ServiceID); code == 0 {
		t.Fatal("resume with no recorded operation succeeded")
	}

	cancel, done = serveAsync(t, addr)
	info, header := getInfo(t, addr)
	if info.ServiceID != before.ServiceID {
		t.Errorf("served service_id = %q, want preserved %q", info.ServiceID, before.ServiceID)
	}
	if info.RecoveryEpoch != result.RecoveryEpoch {
		t.Errorf("served epoch = %q, want restore result %q", info.RecoveryEpoch, result.RecoveryEpoch)
	}
	if header.Get("X-Portemon-Recovery-Epoch") != result.RecoveryEpoch {
		t.Errorf("epoch header = %q, want %q", header.Get("X-Portemon-Recovery-Epoch"), result.RecoveryEpoch)
	}
	firstBoot := info.BootID
	stopServe(t, cancel, done)

	// Ordinary restart preserves the rotated epoch, with a fresh boot.
	cancel, done = serveAsync(t, addr)
	info, _ = getInfo(t, addr)
	if info.RecoveryEpoch != result.RecoveryEpoch {
		t.Errorf("epoch after restart = %q, want %q", info.RecoveryEpoch, result.RecoveryEpoch)
	}
	if info.BootID == firstBoot {
		t.Error("boot id repeated across restart")
	}
	stopServe(t, cancel, done)
}

func TestRestoreRefusedWhileServing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	addr := freeListenAddr(t)
	setDataEnv(t, dir, addr)

	if code, _, stderr := runCLI(t, "init"); code != 0 {
		t.Fatalf("init = %d (%s)", code, stderr)
	}
	snap := filepath.Join(t.TempDir(), "snap")
	if code, _, stderr := runCLI(t, "snapshot", "--output", snap); code != 0 {
		t.Fatalf("snapshot = %d (%s)", code, stderr)
	}

	cancel, done := serveAsync(t, addr)
	before := liveMeta(t, addr)

	if code, _, _ := runCLI(t, "restore", "--snapshot", snap, "--confirm-service-id", before.ServiceID); code == 0 {
		t.Fatal("restore succeeded while the service held the service lock")
	}
	if after := liveMeta(t, addr); after.RecoveryEpoch != before.RecoveryEpoch {
		t.Fatalf("epoch changed during refused restore: %q -> %q", before.RecoveryEpoch, after.RecoveryEpoch)
	}
	// Online snapshots remain possible while serving.
	onlineSnap := filepath.Join(t.TempDir(), "online-snap")
	if code, _, stderr := runCLI(t, "snapshot", "--output", onlineSnap); code != 0 {
		t.Fatalf("online snapshot while serving = %d (%s)", code, stderr)
	}
	stopServe(t, cancel, done)

	if code, stdout, stderr := runCLI(t, "restore", "--snapshot", snap, "--confirm-service-id", before.ServiceID); code != 0 {
		t.Fatalf("restore after serve stopped = %d (%s)", code, stderr)
	} else {
		result := parseRestoreResult(t, stdout)
		if result.RecoveryEpoch == before.RecoveryEpoch {
			t.Error("epoch not rotated by restore after serve stopped")
		}
	}
}

func TestRestoreAndSnapshotRespectMaintenanceLock(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	addr := freeListenAddr(t)
	setDataEnv(t, dir, addr)

	if code, _, stderr := runCLI(t, "init"); code != 0 {
		t.Fatalf("init = %d (%s)", code, stderr)
	}
	snap := filepath.Join(t.TempDir(), "snap")
	if code, _, stderr := runCLI(t, "snapshot", "--output", snap); code != 0 {
		t.Fatalf("snapshot = %d (%s)", code, stderr)
	}
	holder := holdMaintenanceLock(t, dir)

	if code, _, _ := runCLI(t, "restore", "--snapshot", snap, "--confirm-service-id", "123e4567-e89b-12d3-a456-426614174000"); code == 0 {
		t.Fatal("restore succeeded while the maintenance lock was held")
	}
	blockedSnap := filepath.Join(t.TempDir(), "blocked-snap")
	if code, _, _ := runCLI(t, "snapshot", "--output", blockedSnap); code == 0 {
		t.Fatal("snapshot succeeded while the maintenance lock was held")
	}
	if _, err := os.Stat(blockedSnap); !os.IsNotExist(err) {
		t.Fatalf("blocked snapshot published output (err=%v)", err)
	}
	if err := holder.Close(); err != nil {
		t.Fatal(err)
	}

	cancel, done := serveAsync(t, addr)
	before := liveMeta(t, addr)
	stopServe(t, cancel, done)

	laterSnap := filepath.Join(t.TempDir(), "later-snap")
	if code, _, stderr := runCLI(t, "snapshot", "--output", laterSnap); code != 0 {
		t.Fatalf("snapshot after maintenance release = %d (%s)", code, stderr)
	}
	if code, _, stderr := runCLI(t, "restore", "--snapshot", snap, "--confirm-service-id", before.ServiceID); code != 0 {
		t.Fatalf("restore after maintenance release = %d (%s)", code, stderr)
	}
}

func TestOrdinaryCommandsRefuseRestoreMarker(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	addr := freeListenAddr(t)
	setDataEnv(t, dir, addr)

	if code, _, stderr := runCLI(t, "init"); code != 0 {
		t.Fatalf("init = %d (%s)", code, stderr)
	}
	snap := filepath.Join(t.TempDir(), "snap")
	if code, _, stderr := runCLI(t, "snapshot", "--output", snap); code != 0 {
		t.Fatalf("snapshot = %d (%s)", code, stderr)
	}
	dbBytes, err := os.ReadFile(filepath.Join(dir, "portemon.db"))
	if err != nil {
		t.Fatal(err)
	}

	marker := filepath.Join(dir, ".restore-in-progress")
	if err := os.WriteFile(marker, []byte("garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Serve is exercised asynchronously with a bounded refusal wait:
	// a serve that wrongly starts must be stopped, never waited on.
	{
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan int, 1)
		go func() {
			var stdout, stderr bytes.Buffer
			done <- run(ctx, []string{"serve"}, &stdout, &stderr)
		}()
		select {
		case code := <-done:
			if code == 0 {
				t.Error("serve succeeded with a restore marker present")
			}
		case <-time.After(5 * time.Second):
			t.Error("serve started and kept running with a restore marker present")
			cancel()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("wrongly-started serve did not stop after cancel")
			}
		}
		cancel()
	}
	for _, args := range [][]string{
		{"migrate"},
		{"db-check"},
		{"snapshot", "--output", filepath.Join(t.TempDir(), "blocked")},
	} {
		if code, _, _ := runCLI(t, args...); code == 0 {
			t.Errorf("%v succeeded with a restore marker present", args)
		}
	}
	// A malformed marker is not cleared or interpreted as complete:
	// fresh restore and resume both refuse, and the marker survives.
	if code, _, _ := runCLI(t, "restore", "--snapshot", snap, "--confirm-service-id", "123e4567-e89b-12d3-a456-426614174000"); code == 0 {
		t.Error("fresh restore succeeded over an existing marker")
	}
	if code, _, _ := runCLI(t, "restore", "--resume", "--snapshot", snap, "--confirm-service-id", "123e4567-e89b-12d3-a456-426614174000"); code == 0 {
		t.Error("resume from a malformed marker succeeded")
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "garbage\n" {
		t.Fatalf("marker was modified by refused commands: %q err=%v", data, err)
	}
	if after, err := os.ReadFile(filepath.Join(dir, "portemon.db")); err != nil || !bytes.Equal(after, dbBytes) {
		t.Fatalf("active database changed while marker refused commands (err=%v)", err)
	}

	// Init on a fresh directory is likewise blocked by a marker.
	freshDir := filepath.Join(t.TempDir(), "fresh")
	if err := os.MkdirAll(freshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	setDataEnv(t, freshDir, addr)
	if err := os.WriteFile(filepath.Join(freshDir, ".restore-in-progress"), []byte("garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runCLI(t, "init"); code == 0 {
		t.Fatal("init succeeded with a restore marker present")
	}
	if _, err := os.Stat(filepath.Join(freshDir, "portemon.db")); !os.IsNotExist(err) {
		t.Fatalf("blocked init created a database file (err=%v)", err)
	}

	// Removing the marker restores ordinary operation.
	setDataEnv(t, dir, addr)
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := runCLI(t, "db-check"); code != 0 {
		t.Fatalf("db-check after marker removal = %d (%s)", code, stderr)
	}
}

// moderationCLIAccount is the registration response plus the
// server-minted public reference read back from the own-account
// projection.
type moderationCLIAccount struct {
	AccountID     string `json:"account_id"`
	DeviceID      string `json:"device_id"`
	DeviceToken   string `json:"device_token"`
	RecoveryKey   string `json:"recovery_key"`
	RecoveryEpoch string `json:"recovery_epoch"`
	FriendCode    string `json:"friend_code"`
	ReportRef     string `json:"report_ref"`
}

func postJSON(t *testing.T, url string, body []byte, headers map[string]string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, data
}

func moderationPairingCount(t *testing.T, dir, pairingID string) int {
	t.Helper()
	db, err := store.Open(context.Background(), filepath.Join(dir, "portemon.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var count int
	if err := db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM pairings WHERE id = ?", pairingID).Scan(&count); err != nil {
		t.Fatalf("count pairings: %v", err)
	}
	return count
}

// The offline operator commands refuse to run against live storage,
// reject malformed input without mutating anything, survive a
// snapshot restore, and never print credential material.
func TestModerationOperatorCommandsLockAndRestoreSafety(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	addr := freeListenAddr(t)
	setDataEnv(t, dir, addr)
	if code, _, stderr := runCLI(t, "init"); code != 0 {
		t.Fatalf("init = %d (%s)", code, stderr)
	}

	cancel, done := serveAsync(t, addr)
	base := "http://" + addr
	info, _ := getInfo(t, addr)

	status, body := postJSON(t, base+"/v1/accounts",
		[]byte(`{"display_name":"OperatorTarget","device_name":"target-phone"}`), nil)
	if status != http.StatusCreated {
		t.Fatalf("create account = %d (%s)", status, body)
	}
	var acct moderationCLIAccount
	if err := json.Unmarshal(body, &acct); err != nil {
		t.Fatal(err)
	}
	status, body = func() (int, []byte) {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, base+"/v1/account", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+acct.DeviceToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, data
	}()
	if status != http.StatusOK {
		t.Fatalf("read own account = %d (%s)", status, body)
	}
	var own moderationCLIAccount
	if err := json.Unmarshal(body, &own); err != nil {
		t.Fatal(err)
	}
	acct.ReportRef = own.ReportRef
	if len(acct.ReportRef) != 32 {
		t.Errorf("own account report_ref = %q, want 32 lowercase hex characters", acct.ReportRef)
	}
	ref := acct.ReportRef

	// An approved, unclaimed pairing exists before the ban so the
	// operator transaction's pairing cleanup is observable.
	status, body = postJSON(t, base+"/v1/device-pairings", []byte(`{"device_name":"late-device"}`), nil)
	if status != http.StatusCreated {
		t.Fatalf("create pairing = %d (%s)", status, body)
	}
	var pairing struct {
		PairingID string `json:"pairing_id"`
		Code      string `json:"code"`
	}
	if err := json.Unmarshal(body, &pairing); err != nil {
		t.Fatal(err)
	}
	approveBody, err := json.Marshal(map[string]string{"code": pairing.Code})
	if err != nil {
		t.Fatal(err)
	}
	status, body = postJSON(t, base+"/v1/device-pairings/approve", approveBody, map[string]string{
		"Authorization":             "Bearer " + acct.DeviceToken,
		"X-Portemon-Recovery-Epoch": info.RecoveryEpoch,
	})
	if status != http.StatusOK {
		t.Fatalf("approve pairing = %d (%s)", status, body)
	}

	// While the service holds the storage lock, the ban command is
	// refused and the live account is untouched.
	if code, _, _ := runCLI(t, "moderation", "ban", "--report-ref", ref, "--reason", "while serving"); code == 0 {
		t.Fatal("moderation ban succeeded while the service lock was held")
	}
	accountStatus, _ := func() (int, []byte) {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, base+"/v1/account", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+acct.DeviceToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, data
	}()
	if accountStatus != http.StatusOK {
		t.Fatalf("account read after refused live ban = %d, want 200 (lock refusal changed nothing)", accountStatus)
	}
	stopServe(t, cancel, done)

	// A lookup against the stopped database resolves the reference
	// to the account, unbanned, with no credential material.
	code, stdout, stderr := runCLI(t, "moderation", "lookup", "--report-ref", ref)
	if code != 0 {
		t.Fatalf("moderation lookup on stopped database = %d (stderr: %s)", code, stderr)
	}
	for _, secret := range []string{acct.DeviceToken, acct.RecoveryKey} {
		if secret != "" && strings.Contains(stdout, secret) {
			t.Errorf("lookup output leaked a credential: %s", stdout)
		}
	}
	if !strings.Contains(stdout, acct.AccountID) || !strings.Contains(stdout, "OperatorTarget") {
		t.Errorf("lookup output = %s, want the resolved account UUID and display name", stdout)
	}
	if strings.Contains(stdout, "synthetic operator ban") {
		t.Errorf("lookup before any ban carries a ban reason: %s", stdout)
	}

	// Malformed references and reasons are refused without
	// mutating the stored state, as is a well-formed reference that
	// resolves to no account.
	unknownRef := strings.Repeat("0", 32)
	malformed := [][]string{
		{"moderation", "lookup", "--report-ref", "not-a-reference"},
		{"moderation", "lookup", "--report-ref", strings.Repeat("A", 32)},
		{"moderation", "lookup", "--report-ref", strings.Repeat("a", 31)},
		{"moderation", "lookup", "--report-ref", unknownRef},
		{"moderation", "ban", "--report-ref", ref, "--reason", ""},
		{"moderation", "ban", "--report-ref", ref, "--reason", strings.Repeat("é", 257)},
		{"moderation", "ban", "--report-ref", ref, "--reason", "bad\nreason"},
		{"moderation", "ban", "--report-ref", unknownRef, "--reason", "no such account"},
		{"moderation", "unban", "--report-ref", "not-a-reference"},
	}
	for _, args := range malformed {
		if code, _, _ := runCLI(t, args...); code == 0 {
			t.Errorf("%v succeeded, want nonzero refusal", args)
		}
	}
	code, stdout, _ = runCLI(t, "moderation", "lookup", "--report-ref", ref)
	if code != 0 {
		t.Fatalf("lookup after malformed commands = %d", code)
	}
	if strings.Contains(stdout, "no such account") || strings.Contains(stdout, "bad") {
		t.Errorf("malformed commands mutated ban state: %s", stdout)
	}

	// A valid ban lands, repeats idempotently without overwriting
	// the recorded reason, deletes the approved pairing, and stays
	// within disclosure bounds.
	code, stdout, stderr = runCLI(t, "moderation", "ban", "--report-ref", ref, "--reason", "synthetic operator ban")
	if code != 0 {
		t.Fatalf("moderation ban = %d (stderr: %s)", code, stderr)
	}
	for _, secret := range []string{acct.DeviceToken, acct.RecoveryKey} {
		if strings.Contains(stdout+stderr, secret) {
			t.Errorf("ban output leaked a credential")
		}
	}
	code, _, _ = runCLI(t, "moderation", "ban", "--report-ref", ref, "--reason", "a different reason")
	if code != 0 {
		t.Fatalf("repeat moderation ban = %d, want idempotent success", code)
	}
	code, stdout, _ = runCLI(t, "moderation", "lookup", "--report-ref", ref)
	if code != 0 {
		t.Fatalf("lookup after ban = %d", code)
	}
	if !strings.Contains(stdout, "synthetic operator ban") {
		t.Errorf("lookup after ban = %s, want the recorded ban reason", stdout)
	}
	if strings.Contains(stdout, "a different reason") {
		t.Errorf("repeat ban overwrote the recorded reason: %s", stdout)
	}
	if got := moderationPairingCount(t, dir, pairing.PairingID); got != 0 {
		t.Errorf("approved pairing rows after ban = %d, want the pairing deleted by the ban transaction", got)
	}

	// The ban is durable across a snapshot restore; the unban on
	// the live database in between does not leak into the snapshot.
	snap := filepath.Join(t.TempDir(), "snap-after-ban")
	if code, _, stderr := runCLI(t, "snapshot", "--output", snap); code != 0 {
		t.Fatalf("snapshot after ban = %d (%s)", code, stderr)
	}
	code, _, _ = runCLI(t, "moderation", "unban", "--report-ref", ref)
	if code != 0 {
		t.Fatalf("moderation unban = %d, want success", code)
	}
	code, stdout, _ = runCLI(t, "moderation", "lookup", "--report-ref", ref)
	if code != 0 || strings.Contains(stdout, "synthetic operator ban") {
		t.Fatalf("lookup after unban = %d (%s), want the reason cleared", code, stdout)
	}
	code, stdout, stderr = runCLI(t, "restore", "--snapshot", snap, "--confirm-service-id", info.ServiceID)
	if code != 0 {
		t.Fatalf("restore snapshot taken after ban = %d (stderr: %s)", code, stderr)
	}
	_ = stdout
	code, stdout, _ = runCLI(t, "moderation", "lookup", "--report-ref", ref)
	if code != 0 {
		t.Fatalf("lookup after restore = %d (stdout: %s)", code, stdout)
	}
	if !strings.Contains(stdout, "synthetic operator ban") {
		t.Errorf("lookup after restore = %s, want the ban durable across the restored snapshot", stdout)
	}
	for _, secret := range []string{acct.DeviceToken, acct.RecoveryKey} {
		if strings.Contains(stdout, secret) {
			t.Errorf("post-restore lookup leaked a credential: %s", stdout)
		}
	}
}
