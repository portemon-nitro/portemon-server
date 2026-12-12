package server

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// Expensive authenticated reads (trade outcome/history, battle
// report/team, party reads, save downloads) share one bounded
// download admission held from load through delivery. With both
// slots occupied they refuse with download_busy before doing the
// expensive load, and trade outcome reads also charge the ordinary
// authenticated read-rate bucket.
func TestExpensiveReadsShareDownloadAdmission(t *testing.T) {
	h := startSvc(t, t.TempDir(), quietLogger())
	alice := mustCreateAccount(t, h, "alice", "alice-phone")

	// Occupy every download slot.
	for i := 0; i < 2; i++ {
		select {
		case h.srv.downloadSem <- struct{}{}:
		default:
			t.Fatal("download semaphore not accepting test slots")
		}
	}
	defer func() {
		for i := 0; i < 2; i++ {
			<-h.srv.downloadSem
		}
	}()

	paths := map[string]string{
		"trade outcome":    "/v1/trades/" + uuidpkg.New().String(),
		"trade history":    "/v1/playthroughs/" + uuidpkg.New().String() + "/trades",
		"battle report":    "/v1/battles/" + uuidpkg.New().String() + "/report",
		"battle team":      "/v1/battles/" + uuidpkg.New().String() + "/teams/0",
		"trade party read": "/v1/sessions/" + uuidpkg.New().String() + "/trade/parties/0",
	}
	for name, path := range paths {
		status, _, data := h.do(t, http.MethodGet, path, nil, authHeaders(alice.DeviceToken, ""))
		if status != http.StatusServiceUnavailable {
			t.Errorf("%s with download slots full: status = %d, want 503 (body: %s)", name, status, data)
			continue
		}
		if code := errorBodyOf(t, data).Code; code != "download_busy" {
			t.Errorf("%s with download slots full: error code = %q, want download_busy", name, code)
		}
	}
}

func TestTradeOutcomeReadsAreRateLimited(t *testing.T) {
	h := startSvc(t, t.TempDir(), quietLogger())
	alice := mustCreateAccount(t, h, "alice", "alice-phone")
	path := "/v1/trades/" + uuidpkg.New().String()
	sawRateLimited := false
	// The command bucket bursts 30 (normalAllowedErr) and refills
	// 2/s, so a 429 must arrive well within this bound; the
	// generous cap tolerates burst raises without masking a
	// removed limiter (which would loop to the cap and fail).
	for i := 0; i < 300 && !sawRateLimited; i++ {
		status, _, _ := h.do(t, http.MethodGet, path, nil, authHeaders(alice.DeviceToken, ""))
		if status == http.StatusTooManyRequests {
			sawRateLimited = true
		} else if status != http.StatusNotFound {
			t.Fatalf("outcome read %d: status = %d, want 404 or 429", i, status)
		}
	}
	if !sawRateLimited {
		t.Fatal("trade outcome reads never hit the authenticated read-rate bucket")
	}
}

// Unauthenticated requests to download-admission endpoints must
// be refused by authentication before any shared slot is taken:
// with the identity gate held by another holder, they complete
// immediately with 401 and the semaphore stays empty.
func TestUnauthenticatedDownloadsDoNotHoldSlotsWhileGateBlocked(t *testing.T) {
	h := startSvc(t, t.TempDir(), quietLogger())

	paths := []string{
		"/v1/sessions/" + uuidpkg.New().String() + "/trade/parties/0",
		"/v1/battles/" + uuidpkg.New().String() + "/teams/0",
		"/v1/battles/" + uuidpkg.New().String() + "/report",
	}

	h.srv.identityMu.Lock()
	defer h.srv.identityMu.Unlock()

	statuses := make(chan int, len(paths))
	var wg sync.WaitGroup
	for _, path := range paths {
		wg.Add(1)
		go func(path string) {
			defer wg.Done()
			status, _, _, err := h.doRaw(http.MethodGet, path, nil, nil)
			if err != nil {
				statuses <- -1
				return
			}
			statuses <- status
		}(path)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("unauthenticated download requests blocked behind the identity gate (slots held: %d)", len(h.srv.downloadSem))
	}
	close(statuses)
	for status := range statuses {
		if status != http.StatusUnauthorized {
			t.Errorf("unauthenticated download status = %d, want 401", status)
		}
	}
	if held := len(h.srv.downloadSem); held != 0 {
		t.Fatalf("unauthenticated requests held %d download slots, want 0", held)
	}
}

// blockingResponseWriter stalls the first body write until
// released, modelling a slow reader on a legitimate large read.
// It records the status (before signalling entry) and the body
// it was asked to write, so a test can prove the stalled
// response is the successful one it intends to exercise, not
// an earlier error path. Body contents are only read after the
// dispatch goroutine has finished.
type blockingResponseWriter struct {
	header      http.Header
	status      int
	body        []byte
	entered     chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
	once        sync.Once
}

func (w *blockingResponseWriter) Header() http.Header { return w.header }
func (w *blockingResponseWriter) WriteHeader(status int) {
	w.status = status
}

func (w *blockingResponseWriter) Write(p []byte) (int, error) {
	w.body = append(w.body, p...)
	w.once.Do(func() { close(w.entered) })
	<-w.release
	return len(p), nil
}

// unblock releases a stalled write exactly once, so a deferred
// cleanup can guarantee the handler is freed even when an
// assertion fails while the write is still paused.
func (w *blockingResponseWriter) unblock() {
	w.releaseOnce.Do(func() { close(w.release) })
}

// A legitimate authenticated large read holds its download slot
// until the response has actually been delivered, then frees it.
func TestDownloadSlotHeldThroughSlowDelivery(t *testing.T) {
	h := startSvc(t, t.TempDir(), quietLogger())
	alice, _, frozen, _, _ := startTradeClients(t, h, "union_room")

	writer := &blockingResponseWriter{
		header:  http.Header{},
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	defer writer.unblock()
	path := "/v1/sessions/" + frozen.sessionID + "/trade/parties/0"
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+alice.acct.DeviceToken)
	req.RemoteAddr = "127.0.0.1:1234"

	done := make(chan struct{})
	go func() {
		h.srv.dispatch(writer, req)
		close(done)
	}()
	select {
	case <-writer.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("party read never reached response delivery")
	}
	if held := len(h.srv.downloadSem); held != 1 {
		t.Fatalf("slots held during slow delivery = %d, want 1", held)
	}
	writer.unblock()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("party read never completed after delivery released")
	}
	if held := len(h.srv.downloadSem); held != 0 {
		t.Fatalf("slots held after delivery = %d, want 0", held)
	}
	if writer.status != http.StatusOK {
		t.Fatalf("party read status = %d, want 200", writer.status)
	}
}
