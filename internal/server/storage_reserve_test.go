package server

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// The physical free-space reserve is an admission invariant for
// every persistent-growth path, not only saves and trades: under a
// (simulated) full filesystem, new accounts, pairings, pairing
// claims, friend edges, playthrough identities, and save versions
// are refused before any row is written, while the deliberate
// small emergency budget still lets account recovery proceed and
// essential transitions stay possible.
func TestLowSpaceRejectsGrowthPaths(t *testing.T) {
	h := startSvc(t, t.TempDir(), quietLogger())
	alice := mustCreateAccount(t, h, "alice", "alice-phone")
	bob := mustCreateAccount(t, h, "bob", "bob-phone")

	// An approved pairing claimed later, under low space.
	pairBody, err := json.Marshal(map[string]string{"device_name": "alice-tablet"})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data := h.do(t, http.MethodPost, "/v1/device-pairings", pairBody, nil)
	expectStatus(t, "create pairing", status, http.StatusCreated, data)
	var pairing pairingCreated
	decodeInto(t, data, &pairing)
	approveBody, err := json.Marshal(map[string]string{"code": pairing.Code})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data = h.do(t, http.MethodPost, "/v1/device-pairings/approve", approveBody, authHeaders(alice.DeviceToken, h.epoch))
	expectStatus(t, "approve pairing", status, http.StatusOK, data)

	// One existing save/playthrough for the no-growth paths.
	existingSave := uuidpkg.New().String()
	mustPutSave(t, h, alice, existingSave, randomKey(t), saveBody(t, "0", "0", []byte("existing-payload")))

	var free atomic.Int64
	h.srv.freeSpace = func() (int64, error) { return free.Load(), nil }
	free.Store(0)

	countRows := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := h.db.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
			t.Fatalf("count %q: %v", query, err)
		}
		return n
	}
	expectQuota := func(what string, got int, body []byte) {
		t.Helper()
		if got != http.StatusConflict {
			t.Fatalf("%s under exhausted space: status = %d, want 409 quota (body: %s)", what, got, body)
		}
		if code := errorBodyOf(t, body).Code; code != "quota_exceeded" {
			t.Fatalf("%s under exhausted space: error code = %q, want quota_exceeded", what, code)
		}
	}

	accountsBefore := countRows("SELECT COUNT(*) FROM accounts")
	createBody, err := json.Marshal(map[string]string{"display_name": "carol", "device_name": "carol-phone"})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data = h.do(t, http.MethodPost, "/v1/accounts", createBody, nil)
	expectQuota("create account", status, data)
	if n := countRows("SELECT COUNT(*) FROM accounts"); n != accountsBefore {
		t.Fatalf("create account under exhausted space wrote rows: accounts %d -> %d", accountsBefore, n)
	}

	status, _, data = h.do(t, http.MethodPost, "/v1/device-pairings", pairBody, nil)
	expectQuota("create pairing", status, data)

	status, _, data = h.do(t, http.MethodPost, "/v1/device-pairings/"+pairing.PairingID+"/claim", []byte(`{}`),
		map[string]string{"Authorization": "Pairing " + pairing.ClaimToken})
	expectQuota("claim pairing", status, data)
	var pairingState string
	if err := h.db.QueryRowContext(context.Background(),
		"SELECT state FROM pairings WHERE id = ?", pairing.PairingID).Scan(&pairingState); err != nil {
		t.Fatal(err)
	}
	if pairingState != "approved" {
		t.Fatalf("claim under exhausted space changed pairing state to %q, want approved", pairingState)
	}

	status, data, _ = putFriend(t, h, alice.DeviceToken, bob.FriendCode)
	expectQuota("register friend", status, data)
	if n := countRows("SELECT COUNT(*) FROM friend_registrations WHERE account_id = ?", alice.AccountID); n != 0 {
		t.Fatalf("friend registration written under exhausted space: %d rows", n)
	}

	// Online-only playthrough registration creates a row; an
	// already-registered playthrough needs no growth and succeeds.
	p := principal{accountID: alice.AccountID, deviceID: alice.DeviceID}
	if err := h.srv.ensureOnlinePlaythrough(context.Background(), p, uuidpkg.New().String(), 0); err == nil {
		t.Fatal("new online playthrough accepted under exhausted space")
	} else {
		var apiErr *apiError
		if !errors.As(err, &apiErr) || apiErr.Code != "quota_exceeded" {
			t.Fatalf("new online playthrough error = %v, want quota_exceeded", err)
		}
	}
	if err := h.srv.ensureOnlinePlaythrough(context.Background(), p, existingSave, 0); err != nil {
		t.Fatalf("existing playthrough under exhausted space: %v", err)
	}

	// Save versions: both a new head and a new revision are growth.
	newSave := uuidpkg.New().String()
	status, _, data = putSaveDo(t, h, alice.DeviceToken, newSave, randomKey(t), saveBody(t, "0", "0", []byte("new-payload")), nil)
	expectQuota("put save (new head)", status, data)
	if n := countRows("SELECT COUNT(*) FROM save_heads WHERE save_id = ?", newSave); n != 0 {
		t.Fatalf("save head written under exhausted space: %d rows", n)
	}
	status, _, data = putSaveDo(t, h, alice.DeviceToken, existingSave, randomKey(t), saveBody(t, "1", "0", []byte("rev2-payload")), nil)
	expectQuota("put save (new revision)", status, data)
	if n := countRows("SELECT COUNT(*) FROM save_versions WHERE save_id = ?", existingSave); n != 1 {
		t.Fatalf("save version written under exhausted space: %d versions, want 1", n)
	}

	// Recovery obeys only the small emergency budget: refused at
	// zero free bytes (leaving the old device valid), allowed at
	// exactly the emergency reserve while discretionary growth is
	// still refused there.
	// The earlier issuance calls exhausted the per-IP issuance
	// allowance; reset it so this phase tests storage, not issuance.
	h.srv.limiter = newRateLimiter()
	recoverBody, err := json.Marshal(map[string]string{
		"account_id": alice.AccountID, "recovery_key": alice.RecoveryKey, "device_name": "alice-new",
	})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data = h.do(t, http.MethodPost, "/v1/accounts/recover", recoverBody, nil)
	expectQuota("recover account at zero free", status, data)
	status, _, data = h.do(t, http.MethodGet, "/v1/account", nil, authHeaders(alice.DeviceToken, ""))
	expectStatus(t, "old device still valid after refused recovery", status, http.StatusOK, data)

	free.Store(emergencyReserveBytes)
	status, _, data = h.do(t, http.MethodPost, "/v1/accounts", createBody, nil)
	expectQuota("create account at emergency reserve", status, data)
	status, _, data = h.do(t, http.MethodPost, "/v1/accounts/recover", recoverBody, nil)
	expectStatus(t, "recover account at emergency reserve", status, http.StatusOK, data)
	// The successful recovery rotated alice's credentials: the
	// pre-recovery token is revoked from here on.
	var recovered accountResponse
	decodeInto(t, data, &recovered)

	// Save deletion is storage-releasing, so it succeeds below
	// the discretionary reserve (above the emergency floor)
	// while new uploads remain refused there.
	free.Store(8 << 20)
	deleteKey := randomKey(t)
	delBody := deleteBody(t, "1", "0")
	status, data = deleteSaveDo(t, h, recovered.DeviceToken, existingSave, deleteKey, delBody)
	expectStatus(t, "delete save below discretionary reserve", status, http.StatusOK, data)
	var delResp savePutResponse
	decodeInto(t, data, &delResp)
	if !delResp.Deleted {
		t.Fatalf("delete response = %+v, want deleted tombstone", delResp)
	}
	status, data = deleteSaveDo(t, h, recovered.DeviceToken, existingSave, deleteKey, delBody)
	expectStatus(t, "exact delete retry", status, http.StatusOK, data)
	decodeInto(t, data, &delResp)
	if delResp.Revision != "2" || !delResp.Deleted {
		t.Fatalf("delete retry revision = %q deleted=%v, want 2/true", delResp.Revision, delResp.Deleted)
	}
	status, _, data = putSaveDo(t, h, recovered.DeviceToken, uuidpkg.New().String(), randomKey(t),
		saveBody(t, "0", "0", []byte("new-growth")), nil)
	expectQuota("put below discretionary reserve", status, data)
}
