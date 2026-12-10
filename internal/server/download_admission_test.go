package server

import (
	"net/http"
	"testing"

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
	for i := 0; i < 80 && !sawRateLimited; i++ {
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
