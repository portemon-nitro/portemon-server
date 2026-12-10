package server

import (
	"net/http"
	"testing"
	"time"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// The shared receipt owner retains an exact reply until its TTL:
// pressure from other receipts does not evict it early, a panic in
// the callback releases the reservation, and after expiry the
// callback runs again.
func TestWithReceiptRetentionPressureExpiryAndPanic(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	clock := installOnlineClock(h)
	alice := mustCreateAccount(t, h, "alice", "alice-phone")
	p := principalOf(t, h, alice.DeviceToken)
	m := h.srv.online

	runs := 0
	counting := func() (onlineReply, error) {
		runs++
		return onlineReply{status: http.StatusOK, body: []byte(`{"ok":true}`)}, nil
	}
	key := randomKey(t)
	body := []byte(`{"v":1}`)
	if _, err := m.withReceipt(p, http.MethodPut, "/v1/x", key, body, counting); err != nil {
		t.Fatal(err)
	}
	if runs != 1 {
		t.Fatalf("callback runs = %d, want 1", runs)
	}
	// Pressure: fill other receipts for the same account up to the
	// per-account cap. The original entry stays replayable.
	for i := 0; i < maxReceiptsPerAcct-1; i++ {
		other := []byte(`{"v":2}`)
		if _, err := m.withReceipt(p, http.MethodPut, "/v1/x", randomKey(t), other, counting); err != nil {
			t.Fatalf("pressure receipt %d: %v", i, err)
		}
	}
	if _, err := m.withReceipt(p, http.MethodPut, "/v1/x", key, body, counting); err != nil {
		t.Fatal(err)
	}
	if runs != 1+maxReceiptsPerAcct-1 {
		t.Fatalf("callback runs after pressure replay = %d, want no re-execution of the original key", runs)
	}
	// Same key, different bytes conflicts.
	if _, err := m.withReceipt(p, http.MethodPut, "/v1/x", key, []byte(`{"v":9}`), counting); err == nil {
		t.Fatal("same key with different bytes accepted")
	}
	// After the TTL the entry is gone and the callback re-executes.
	clock.Advance(receiptTTL + time.Second)
	before := runs
	if _, err := m.withReceipt(p, http.MethodPut, "/v1/x", key, body, counting); err != nil {
		t.Fatal(err)
	}
	if runs != before+1 {
		t.Fatalf("callback runs after expiry = %d, want re-execution", runs)
	}

	// A panicking callback releases its reservation (no leak that
	// would wedge later admissions).
	func() {
		defer func() { _ = recover() }()
		_, _ = m.withReceipt(p, http.MethodPut, "/v1/x", randomKey(t), body, func() (onlineReply, error) {
			panic("synthetic callback panic")
		})
	}()
	m.mu.Lock()
	reserved := m.receiptReserved
	m.mu.Unlock()
	if reserved != 0 {
		t.Fatalf("receiptReserved after panic = %d, want 0", reserved)
	}
}

// HTTP level: an exact party PUT replays its ack through the
// shared receipt owner across the settlement barrier and into the
// next round, while the same key with different bytes conflicts.
func TestPartyAckReplayAcrossRounds(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, bob, frozen := startTradePair(t, h, "union_room")
	parties := loadTradeFixtureParties(t)
	dir := t.TempDir()
	aliceClient := newCoopClient(t, h, dir, "alice", parties["alice_initial"])
	bobClient := newCoopClient(t, h, dir, "bob", parties["bob_initial"])
	mustPutTradeParty(t, h, bob, bob.acct.DeviceToken, frozen.sessionID, "0", nil,
		bobClient.journal.TradeSeq, bobClient.localSaveSHA, bobClient.records())

	alicePartyBody := tradePartyBody("0", nil, "0", aliceClient.localSaveSHA, aliceClient.records())
	aliceKey := randomKey(t)
	status, data := tradeDo(t, h, http.MethodPut, "/v1/sessions/"+frozen.sessionID+"/trade/party", alicePartyBody,
		mutationHeaders(alice.acct.DeviceToken, h.epoch, aliceKey))
	expectStatus(t, "alice party submit", status, http.StatusOK, data)
	var ack tradePartyAck
	decodeInto(t, data, &ack)
	if ack.PartyRevision != "1" {
		t.Fatalf("ack revision = %q, want 1", ack.PartyRevision)
	}
	// Same key, different bytes: conflict, no re-execution.
	otherBody := tradePartyBody("0", nil, "0", aliceClient.localSaveSHA, bobClient.records())
	status, data = tradeDo(t, h, http.MethodPut, "/v1/sessions/"+frozen.sessionID+"/trade/party", otherBody,
		mutationHeaders(alice.acct.DeviceToken, h.epoch, aliceKey))
	if status != http.StatusConflict {
		t.Fatalf("same key different bytes: status = %d, want 409 (body: %s)", status, data)
	}
	assertErrorCode(t, "party key conflict", data, status, "idempotency_conflict")

	// Complete round one, settle-refresh both parties, and start
	// round two.
	tradeID := uuidpkg.New().String()
	_, summary := mustCreateTrade(t, h, alice, frozen, tradeID)
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 0, aliceClient.records()[0])
	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, "1", 0, bobClient.records()[0])
	preparedSHA := *summary.ManifestSHA256
	aliceClient.escrowOutgoing(t, tradeID, preparedSHA, 0)
	bobClient.escrowOutgoing(t, tradeID, preparedSHA, 0)
	status, data, summary = confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, summary.Revision, preparedSHA)
	expectStatus(t, "alice confirm", status, http.StatusOK, data)
	status, data, summary = confirmTradeRaw(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, preparedSHA)
	expectStatus(t, "bob confirm", status, http.StatusOK, data)
	if summary.State != "committed" {
		t.Fatalf("state = %q, want committed", summary.State)
	}
	aliceClient.applyCommitted(t, "bob-incoming", "1")
	bobClient.applyCommitted(t, "alice-incoming", "1")
	aliceClient.localSaveSHA = aliceClient.resultingSaveSHA()
	bobClient.localSaveSHA = bobClient.resultingSaveSHA()
	for _, tc := range []struct {
		token string
		c     *coopClient
	}{
		{alice.acct.DeviceToken, aliceClient},
		{bob.acct.DeviceToken, bobClient},
	} {
		st, d, _ := applyTradeRaw(t, h, tc.token, tradeID, preparedSHA, "1", tc.c.resultingSaveSHA())
		expectStatus(t, "applied receipt", st, http.StatusOK, d)
	}
	mustRefreshBoth(t, h, alice, bob, frozen, aliceClient, bobClient, "1", "1", tradeID)

	// The original bytes now replay the round-one ack from the
	// shared receipt owner even though live party state moved on.
	status, data = tradeDo(t, h, http.MethodPut, "/v1/sessions/"+frozen.sessionID+"/trade/party", alicePartyBody,
		mutationHeaders(alice.acct.DeviceToken, h.epoch, aliceKey))
	expectStatus(t, "party ack replay after settlement", status, http.StatusOK, data)
	var replayed tradePartyAck
	decodeInto(t, data, &replayed)
	if replayed.PartyRevision != ack.PartyRevision {
		t.Fatalf("replayed ack revision = %q, want original %q", replayed.PartyRevision, ack.PartyRevision)
	}
}
