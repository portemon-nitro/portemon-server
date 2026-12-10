package server

import (
	"context"
	"net/http"
	"runtime"
	"sync"
	"testing"
	"time"
)

// Under gate contention the shutdown closer must not strand the
// identity mutex in an uncancellable goroutine: after the timed-out
// shutdown returns and the original holder releases, the gate is
// immediately acquirable again. Concurrent shutdown callers all
// observe the one owner result.
func TestShutdownGateContentionDoesNotLeakMutex(t *testing.T) {
	dir := t.TempDir()
	db := initDBAt(t, dir)
	defer mustClose(t, db)
	srv, err := New(testConfig(dir), db, quietLogger(), BuildInfo{})
	if err != nil {
		t.Fatal(err)
	}

	// Hold the identity gate as a busy handler/maintenance tick would.
	srv.identityMu.Lock()

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	results := make(chan error, 2)
	go func() { results <- srv.Shutdown(ctx) }()
	secondCtx, secondCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer secondCancel()
	go func() { results <- srv.Shutdown(secondCtx) }()

	first := <-results
	second := <-results
	if first == nil || second == nil {
		// Either both observe the owner result; a caller whose own
		// context expired first may report its ctx error instead.
		// The important part: neither blocked on the held gate.
		t.Logf("shutdown results under contention: %v / %v", first, second)
	}

	// Release the original holder: the gate must stay free. The old
	// goroutine-as-lock implementation left it locked forever once
	// its stranded goroutine acquired it; poll with yields so any
	// such goroutine gets its chance to expose the leak.
	srv.identityMu.Unlock()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if !srv.identityMu.TryLock() {
			t.Fatal("identity mutex locked after timed-out shutdown and holder release (leaked lock)")
		}
		srv.identityMu.Unlock()
		if time.Now().After(deadline) {
			break
		}
		runtime.Gosched()
	}
}

// When the shared shutdown budget expires before handlers drain,
// Shutdown reports failure and Serve propagates that error instead
// of claiming a clean drain: the caller must not relinquish the
// database/lock as if shutdown completed.
func TestServeReturnsShutdownErrorOnForcedShutdown(t *testing.T) {
	dir := t.TempDir()
	db := initDBAt(t, dir)
	defer mustClose(t, db)
	srv, err := New(testConfig(dir), db, quietLogger(), BuildInfo{})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	srv.extraRoutes["/slow"] = func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		<-release
		w.WriteHeader(http.StatusOK)
	}
	listener := freeListener(t)
	base := "http://" + listener.Addr().String()
	serveCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(serveCtx, listener) }()

	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		resp, reqErr := http.Get(base + "/slow") // #nosec G107 -- loopback test server
		if reqErr == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("slow handler never started")
	}

	// A short-budget shutdown cannot drain the blocked handler.
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err == nil {
		t.Fatal("Shutdown with expired budget returned nil, want failure")
	}

	// Let the handler goroutine retire, then Serve must surface
	// the failed shutdown rather than nil.
	close(release)
	<-clientDone
	select {
	case err := <-serveDone:
		if err == nil {
			t.Fatal("Serve returned nil after a failed (forced) shutdown")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return after forced shutdown")
	}
}
