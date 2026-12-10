package server

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"database/sql"
	"encoding/json/v2"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/store"
	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

func createPairingRaw(t *testing.T, h *svcHandle, deviceName string) (int, []byte, pairingCreated) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"device_name": deviceName})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data := h.do(t, http.MethodPost, "/v1/device-pairings", body, nil)
	var created pairingCreated
	if status == http.StatusCreated {
		decodeInto(t, data, &created)
	}
	return status, data, created
}

func claimPairing(t *testing.T, h *svcHandle, pairingID, claimToken string) (int, []byte, accountResponse) {
	t.Helper()
	status, _, data := h.do(t, http.MethodPost, "/v1/device-pairings/"+pairingID+"/claim", []byte(`{}`),
		map[string]string{"Authorization": "Pairing " + claimToken})
	var claimed accountResponse
	if status == http.StatusCreated {
		decodeInto(t, data, &claimed)
	}
	return status, data, claimed
}

func approvePairing(t *testing.T, h *svcHandle, owner accountResponse, code string) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"code": code})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data := h.do(t, http.MethodPost, "/v1/device-pairings/approve", body, authHeaders(owner.DeviceToken, h.epoch))
	return status, data
}

func TestPairingStateMachineAndConcurrentClaim(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	owner := mustCreateAccount(t, h, "Owner", "owner-phone")

	status, data, created := createPairingRaw(t, h, "second-phone")
	expectStatus(t, "create pairing", status, http.StatusCreated, data)

	// The claim credential reads the pending state; a wrong claim
	// credential is refused.
	status, _, data = h.do(t, http.MethodGet, "/v1/device-pairings/"+created.PairingID, nil,
		map[string]string{"Authorization": "Pairing " + created.ClaimToken})
	expectStatus(t, "read pending pairing", status, http.StatusOK, data)
	var view pairingView
	decodeInto(t, data, &view)
	if view.State != "pending" || view.DeviceName != "second-phone" || view.ExpiresAt == "" {
		t.Fatalf("pairing view = %+v", view)
	}
	status, _, data = h.do(t, http.MethodGet, "/v1/device-pairings/"+created.PairingID, nil,
		map[string]string{"Authorization": "Pairing ptp_wrongwrongwrongwrongwrongwrongwrongwrong"})
	if status >= 200 && status < 300 {
		t.Fatalf("wrong claim credential read pairing state: %d (body: %s)", status, data)
	}
	status, _, data = h.do(t, http.MethodGet, "/v1/device-pairings/"+created.PairingID, nil, nil)
	if status >= 200 && status < 300 {
		t.Fatalf("unauthenticated pairing read succeeded: %d (body: %s)", status, data)
	}

	// Claiming before approval mints nothing.
	status, _, _ = claimPairing(t, h, created.PairingID, created.ClaimToken)
	if status >= 200 && status < 300 {
		t.Fatal("claim before approval succeeded")
	}

	// A wrong code does not approve, and approval needs the epoch.
	other := "00000000"
	if other == created.Code {
		other = "11111111"
	}
	status, data = approvePairing(t, h, owner, other)
	if status >= 200 && status < 300 {
		t.Fatalf("wrong-code approval succeeded: %d (body: %s)", status, data)
	}
	approveBody, err := json.Marshal(map[string]string{"code": created.Code})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data = h.do(t, http.MethodPost, "/v1/device-pairings/approve", approveBody, authHeaders(owner.DeviceToken, ""))
	if status >= 200 && status < 300 {
		t.Fatalf("approval without recovery epoch succeeded: %d (body: %s)", status, data)
	}

	status, data = approvePairing(t, h, owner, created.Code)
	expectStatus(t, "approve pairing", status, http.StatusOK, data)
	var approved approveResponse
	decodeInto(t, data, &approved)
	if approved.PairingID != created.PairingID || approved.DeviceName != "second-phone" || approved.State != "approved" {
		t.Fatalf("approve response = %+v", approved)
	}

	// Concurrent claims: exactly one mints a device; the rest see the
	// pairing as consumed.
	const racers = 6
	results := make(chan int, racers)
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, _, _, err := h.doRaw(http.MethodPost, "/v1/device-pairings/"+created.PairingID+"/claim", []byte(`{}`),
				map[string]string{"Authorization": "Pairing " + created.ClaimToken})
			if err != nil {
				results <- -1
				return
			}
			results <- st
		}()
	}
	wg.Wait()
	close(results)
	wins, consumed := 0, 0
	for st := range results {
		switch st {
		case http.StatusCreated:
			wins++
		case http.StatusConflict:
			consumed++
		default:
			t.Errorf("concurrent claim status = %d, want one 201 and the rest 409 pairing_consumed", st)
		}
	}
	if wins != 1 || consumed != racers-1 {
		t.Fatalf("concurrent claims: %d wins, %d consumed, want 1 and %d", wins, consumed, racers-1)
	}

	// A sequential second claim is the locked conflict, and the
	// pairing now reads as consumed.
	status, data, _ = claimPairing(t, h, created.PairingID, created.ClaimToken)
	expectStatus(t, "second claim", status, http.StatusConflict, data)
	if code := errorBodyOf(t, data).Code; code != "pairing_consumed" {
		t.Errorf("second claim code = %q, want pairing_consumed", code)
	}
	status, _, data = h.do(t, http.MethodGet, "/v1/device-pairings/"+created.PairingID, nil,
		map[string]string{"Authorization": "Pairing " + created.ClaimToken})
	expectStatus(t, "read consumed pairing", status, http.StatusOK, data)
	decodeInto(t, data, &view)
	if view.State != "consumed" {
		t.Fatalf("pairing state after claim = %q, want consumed", view.State)
	}

	// Re-approving a consumed pairing cannot resurrect it.
	status, data = approvePairing(t, h, owner, created.Code)
	if status >= 200 && status < 300 {
		t.Fatalf("re-approval of consumed pairing succeeded: %d (body: %s)", status, data)
	}
}

func TestPairingApprovalRateLimitAndExpiry(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	owner := mustCreateAccount(t, h, "Owner", "owner-phone")

	status, data, created := createPairingRaw(t, h, "target-phone")
	expectStatus(t, "create pairing", status, http.StatusCreated, data)

	// Five failed approvals are tolerated; the next is rate limited.
	wrong := "99999999"
	if wrong == created.Code {
		wrong = "88888888"
	}
	for attempt := 0; attempt < 5; attempt++ {
		st, body := approvePairing(t, h, owner, wrong)
		if st == http.StatusTooManyRequests {
			t.Fatalf("approval attempt %d was rate limited early (body: %s)", attempt+1, body)
		}
		if st >= 200 && st < 300 {
			t.Fatalf("wrong-code approval attempt %d succeeded", attempt+1)
		}
	}
	body, err := json.Marshal(map[string]string{"code": wrong})
	if err != nil {
		t.Fatal(err)
	}
	status, header, data := h.do(t, http.MethodPost, "/v1/device-pairings/approve", body, authHeaders(owner.DeviceToken, h.epoch))
	expectStatus(t, "sixth failed approval", status, http.StatusTooManyRequests, data)
	if header.Get("Retry-After") == "" {
		t.Error("approval 429 has no Retry-After header")
	}

	// An expired pairing can neither be approved nor claimed. Moving
	// the stored expiry into the past stands in for five minutes
	// passing; the row follows the locked table layout.
	status, data, expiring := createPairingRaw(t, h, "late-phone")
	expectStatus(t, "create expiring pairing", status, http.StatusCreated, data)
	err = store.Write(context.Background(), h.db, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(context.Background(),
			"UPDATE pairings SET expires_at = ? WHERE id = ?", time.Now().Add(-time.Hour).Unix(), expiring.PairingID)
		return execErr
	})
	if err != nil {
		t.Fatal(err)
	}
	before := deviceCount(t, h, owner)
	status, data = approvePairing(t, h, owner, expiring.Code)
	if status >= 200 && status < 300 {
		t.Fatalf("approval of expired pairing succeeded: %d (body: %s)", status, data)
	}
	status, _, _ = claimPairing(t, h, expiring.PairingID, expiring.ClaimToken)
	if status >= 200 && status < 300 {
		t.Fatal("claim of expired pairing minted a device")
	}
	if after := deviceCount(t, h, owner); after != before {
		t.Fatalf("expired pairing changed device count %d -> %d", before, after)
	}
}

func deviceCount(t *testing.T, h *svcHandle, owner accountResponse) int {
	t.Helper()
	var count int
	err := h.db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM devices WHERE account_id = ?", owner.AccountID).Scan(&count)
	if err != nil {
		t.Fatal(err)
	}
	return count
}

// TestPairingPoolExhaustionSeededNearCap fills the live-pairing pool
// to its bound with SQL rows in the locked layout, then proves HTTP
// creation is refused until a slot frees. Seeding is necessary here
// because the per-minute pairing-creation limit makes 256 HTTP
// creations unreachable inside one test minute.
func TestPairingPoolExhaustion(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	owner := mustCreateAccount(t, h, "Owner", "owner-phone")

	epoch := h.epoch
	now := time.Now().Unix()
	err := store.Write(context.Background(), h.db, func(tx *sql.Tx) error {
		for i := 0; i < 256; i++ {
			codeHash := sha256.Sum256([]byte("seed-code-" + uuidpkg.New().String()))
			claimHash := sha512.Sum512([]byte("seed-claim-" + uuidpkg.New().String()))
			if _, execErr := tx.ExecContext(context.Background(),
				"INSERT INTO pairings (id, code_hash, claim_hash, device_name, state, issued_epoch, expires_at, approved_account_id) VALUES (?, ?, ?, ?, 'pending', ?, ?, NULL)",
				uuidpkg.New().String(), codeHash[:], claimHash[:32], "seeded-device", epoch, now+300); execErr != nil {
				return execErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	body, err := json.Marshal(map[string]string{"device_name": "overflow-phone"})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data := h.do(t, http.MethodPost, "/v1/device-pairings", body, nil)
	if status != http.StatusTooManyRequests && status != http.StatusServiceUnavailable {
		t.Fatalf("pairing creation at full pool = %d, want 429 or 503 (body: %s)", status, data)
	}
	status, _, _ = h.getAccount(t, owner.DeviceToken)
	expectStatus(t, "owner unaffected by full pool", status, http.StatusOK, nil)
}
