package server

import (
	"encoding/json/v2"
	"net/http"
	"testing"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// Exact terminal offer/confirmation replay is account-authorized:
// after the original device is replaced (pairing or recovery) the
// current device of the same account replays the accepted bytes
// and gets the recorded decision with no effects, while live
// (nonterminal) mutations stay bound to the original device and
// revoked tokens still fail.
func TestTerminalReplayWithReplacementDevice(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, bob, frozen, aliceClient, bobClient := startTradeClients(t, h, "union_room")
	tradeID := uuidpkg.New().String()
	_, summary := mustCreateTrade(t, h, alice, frozen, tradeID)
	offerBody, err := json.Marshal(map[string]any{
		"expected_revision": "0",
		"offer":             map[string]any{"party_revision": "1", "party_slot": 0, "sha256": tradeSlotSHAHex(aliceClient.records()[0])},
	})
	if err != nil {
		t.Fatal(err)
	}
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 0, aliceClient.records()[0])
	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, "1", 0, bobClient.records()[0])
	if summary.State != "prepared" {
		t.Fatalf("state = %q, want prepared", summary.State)
	}
	preparedRevision, preparedSHA := summary.Revision, *summary.ManifestSHA256

	// A second device for Alice's account.
	replacement := mustPairDevice(t, h, alice.acct, "alice-tablet")

	// Nonterminal mutations still require the bound device.
	status, data, _ := confirmTradeRaw(t, h, replacement.DeviceToken, tradeID, preparedRevision, preparedSHA)
	if status != http.StatusForbidden {
		t.Fatalf("confirm by replacement device before decision: status = %d, want 403 (body: %s)", status, data)
	}

	// The bound devices decide the trade.
	status, data, summary = confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, preparedRevision, preparedSHA)
	expectStatus(t, "alice confirm", status, http.StatusOK, data)
	status, data, summary = confirmTradeRaw(t, h, bob.acct.DeviceToken, tradeID, preparedRevision, preparedSHA)
	expectStatus(t, "bob confirm", status, http.StatusOK, data)
	if summary.State != "committed" {
		t.Fatalf("state = %q, want committed", summary.State)
	}

	// Byte-for-byte replay of the winning confirmation from the
	// original device returns the committed decision, not a
	// revision conflict; a wrong revision still fails.
	status, data, origReplay := confirmTradeRaw(t, h, bob.acct.DeviceToken, tradeID, preparedRevision, preparedSHA)
	expectStatus(t, "exact confirm replay by original device", status, http.StatusOK, data)
	if origReplay.State != "committed" || origReplay.Revision != summary.Revision {
		t.Fatalf("original-device replay = %+v, want committed at revision %q", origReplay, summary.Revision)
	}
	status, _, _ = confirmTradeRaw(t, h, bob.acct.DeviceToken, tradeID, "999", preparedSHA)
	if status != http.StatusConflict {
		t.Fatalf("wrong-revision replay status = %d, want 409", status)
	}

	// Exact terminal replay from the replacement device: same
	// recorded decision, no effects.
	status, data, replayed := confirmTradeRaw(t, h, replacement.DeviceToken, tradeID, preparedRevision, preparedSHA)
	expectStatus(t, "terminal confirm replay by replacement device", status, http.StatusOK, data)
	if replayed.State != "committed" || replayed.Revision != summary.Revision {
		t.Fatalf("replay = %+v, want committed at revision %q", replayed, summary.Revision)
	}
	status, data = tradeDo(t, h, http.MethodPut, "/v1/trades/"+tradeID+"/offer", offerBody,
		mutationHeaders(replacement.DeviceToken, h.epoch, randomKey(t)))
	expectStatus(t, "terminal offer replay by replacement device", status, http.StatusOK, data)
	var offerReplay tradeSummaryView
	decodeInto(t, data, &offerReplay)
	if offerReplay.State != "committed" {
		t.Fatalf("offer replay state = %q, want committed", offerReplay.State)
	}

	// Changed bytes are not a replay, whoever sends them.
	status, _, _ = confirmTradeRaw(t, h, replacement.DeviceToken, tradeID, preparedRevision,
		"0000000000000000000000000000000000000000000000000000000000000000")
	if status == http.StatusOK {
		t.Fatal("changed-bytes confirm replay by replacement device succeeded")
	}

	// After account recovery the recovered device may replay, and
	// every revoked original token fails authentication.
	recoverBody, err := json.Marshal(map[string]string{
		"account_id": alice.acct.AccountID, "recovery_key": alice.acct.RecoveryKey, "device_name": "alice-renewed",
	})
	if err != nil {
		t.Fatal(err)
	}
	status, data = tradeDo(t, h, http.MethodPost, "/v1/accounts/recover", recoverBody, nil)
	expectStatus(t, "recover alice", status, http.StatusOK, data)
	var recovered accountResponse
	decodeInto(t, data, &recovered)

	status, data, replayed = confirmTradeRaw(t, h, recovered.DeviceToken, tradeID, preparedRevision, preparedSHA)
	expectStatus(t, "terminal confirm replay after recovery", status, http.StatusOK, data)
	if replayed.State != "committed" {
		t.Fatalf("recovered replay state = %q, want committed", replayed.State)
	}
	status, _, _ = confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, preparedRevision, preparedSHA)
	if status != http.StatusUnauthorized {
		t.Fatalf("revoked original token replay: status = %d, want 401", status)
	}
	status, _, _ = confirmTradeRaw(t, h, replacement.DeviceToken, tradeID, preparedRevision, preparedSHA)
	if status != http.StatusUnauthorized {
		t.Fatalf("revoked replacement token replay: status = %d, want 401", status)
	}

	// An outsider account learns nothing.
	carol := mustCreateAccount(t, h, "carol", "carol-phone")
	status, _, _ = confirmTradeRaw(t, h, carol.DeviceToken, tradeID, preparedRevision, preparedSHA)
	if status == http.StatusOK {
		t.Fatal("outsider replay succeeded")
	}

	assertTradeHeads(t, h, alice, bob, 1, 1, nil, nil)
}
