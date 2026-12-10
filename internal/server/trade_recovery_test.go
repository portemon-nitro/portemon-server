package server

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/store"
	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

func recoverTradeAccount(t *testing.T, h *svcHandle, accountID, recoveryKey, deviceName string) accountResponse {
	t.Helper()
	body, err := json.Marshal(map[string]string{
		"account_id": accountID, "recovery_key": recoveryKey, "device_name": deviceName,
	})
	if err != nil {
		t.Fatal(err)
	}
	status, data := tradeDo(t, h, http.MethodPost, "/v1/accounts/recover", body, nil)
	expectStatus(t, "recover account", status, http.StatusOK, data)
	var recovered accountResponse
	decodeInto(t, data, &recovered)
	return recovered
}

func joinTradePresenceWithSeq(t *testing.T, h *svcHandle, p *onlinePlayer, facility, tradeSeq string) {
	t.Helper()
	status, data, resp := joinPresenceRaw(t, h, p, p.acct.DeviceToken, facility, p.playthrough, tradeSeq, randomKey(t), tradeAdvertisementMap("gen4-trade-v1"))
	expectStatus(t, "join facility at trade_seq "+tradeSeq, status, http.StatusCreated, data)
	p.presenceID = resp.PresenceID
}

func waitForTradeOutcomeState(t *testing.T, h *svcHandle, token, tradeID, wantState string, timeout time.Duration) tradeSummaryView {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		status, data, summary := getTradeOutcome(t, h, token, tradeID)
		if status == http.StatusOK && summary.State == wantState {
			return summary
		}
		if time.Now().After(deadline) {
			t.Fatalf("trade %q never reached %q (last status %d body: %s)", tradeID, wantState, status, data)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func waitForSessionState(t *testing.T, h *svcHandle, p *onlinePlayer, sessionID, want string, timeout time.Duration) sessionView {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		status, data, view := getSession(t, h, p, sessionID)
		expectStatus(t, "poll session state", status, http.StatusOK, data)
		if view.State == want {
			return view
		}
		if time.Now().After(deadline) {
			t.Fatalf("session %q never reached %q, last %q", sessionID, want, view.State)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A committed decision survives a lost confirmation response and a
// process restart; a merely half-confirmed round does not survive
// an ordinary restart as a hidden commit.
func TestTradeLostResponseAndRestartRecovery(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, bob, frozen, aliceClient, bobClient := startTradeClients(t, h, "union_room")
	headAlice := alice.acct

	tradeID := uuidpkg.New().String()
	_, summary := mustCreateTrade(t, h, alice, frozen, tradeID)
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 0, aliceClient.records()[0])
	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, "1", 0, bobClient.records()[0])
	aliceClient.escrowOutgoing(t, tradeID, *summary.ManifestSHA256, 0)
	bobClient.escrowOutgoing(t, tradeID, *summary.ManifestSHA256, 0)
	status, data, summary := confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, summary.Revision, *summary.ManifestSHA256)
	expectStatus(t, "first confirm", status, http.StatusOK, data)
	// Bob's second confirmation commits durably; its response is
	// then dropped on the floor, exactly as a lost connection
	// would drop it.
	body, _ := json.Marshal(map[string]string{"revision": summary.Revision, "manifest_sha256": *summary.ManifestSHA256})
	lostStatus, _, _, err := h.doRaw(http.MethodPost, "/v1/trades/"+tradeID+"/confirm", body,
		mutationHeaders(bob.acct.DeviceToken, h.epoch, randomKey(t)))
	if err != nil {
		t.Fatal(err)
	}
	if lostStatus != http.StatusOK {
		t.Fatalf("dropped confirm status = %d, want the commit to have landed (200)", lostStatus)
	}
	_ = data

	h = h.restartSvc(t)
	outcome := mustTradeOutcome(t, h, headAlice.DeviceToken, tradeID)
	if outcome.State != "committed" {
		t.Fatalf("outcome after restart = %+v, want committed retained", outcome)
	}
	assertTradeHeads(t, h, alice, bob, 1, 1, nil, nil)
	for _, participant := range outcome.Participants {
		if participant.Applied {
			t.Fatalf("restart fabricated application receipts: %+v", outcome.Participants)
		}
	}
	// Application acknowledgement is still owed and lands once.
	aliceClient.applyCommitted(t, "bob-alpha", "1")
	bobClient.applyCommitted(t, "alice-alpha", "1")
	aliceClient.localSaveSHA = aliceClient.resultingSaveSHA()
	bobClient.localSaveSHA = bobClient.resultingSaveSHA()
	status, data, _ = applyTradeRaw(t, h, headAlice.DeviceToken, tradeID, tradeStrValue(outcome.ManifestSHA256), "1", aliceClient.resultingSaveSHA())
	expectStatus(t, "apply after restart", status, http.StatusOK, data)

	// A fresh session at trade_seq 1, a round confirmed only once,
	// then an ordinary restart: the pending round is durably
	// aborted, never half-committed.
	joinTradePresenceWithSeq(t, h, alice, "union_room", "1")
	joinTradePresenceWithSeq(t, h, bob, "union_room", "1")
	frozenLive := startFrozenPair(t, h, alice, bob, "union_room", "trade", "trade", "private")
	submitBothParties(t, h, alice, bob, frozenLive, aliceClient, bobClient)
	secondID := uuidpkg.New().String()
	_, summary = mustCreateTrade(t, h, alice, frozenLive, secondID)
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, secondID, "0", "1", 0, aliceClient.records()[0])
	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, secondID, summary.Revision, "1", 0, bobClient.records()[0])
	status, data, summary = confirmTradeRaw(t, h, alice.acct.DeviceToken, secondID, summary.Revision, *summary.ManifestSHA256)
	expectStatus(t, "only confirmation before restart", status, http.StatusOK, data)
	if summary.State != "prepared" {
		t.Fatalf("one-confirm state = %q, want prepared", summary.State)
	}

	h = h.restartSvc(t)
	outcome = mustTradeOutcome(t, h, headAlice.DeviceToken, secondID)
	if outcome.State != "aborted" || tradeStrValue(outcome.TerminalReason) != "server_restart" {
		t.Fatalf("half-confirmed outcome after restart = %+v, want aborted/server_restart", outcome)
	}
	assertTradeHeads(t, h, alice, bob, 1, 1, nil, nil)
	// The committed first round is untouched by the second restart.
	first := mustTradeOutcome(t, h, headAlice.DeviceToken, tradeID)
	if first.State != "committed" {
		t.Fatalf("first outcome after second restart = %+v, want committed", first)
	}
}

// Cooperating clients keep playing locally while an outgoing record
// sits in escrow, survive a fixture restart mid-exchanges, and
// cannot smuggle any cloud snapshot past the trade head.
func TestTradeEscrowJournalAndCloudSaveCoherence(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, bob, frozen, aliceClient, bobClient := startTradeClients(t, h, "union_room")
	// The cloud snapshots belong to the traded playthroughs: the
	// trade head and reservation live on those identities.
	aliceSave := alice.playthrough
	bobSave := bob.playthrough
	mustPutSave(t, h, alice.acct, aliceSave, randomKey(t), saveBody(t, "0", "0", []byte("alice-cloud-before")))
	mustPutSave(t, h, bob.acct, bobSave, randomKey(t), saveBody(t, "0", "0", []byte("bob-cloud-before")))

	tradeID := uuidpkg.New().String()
	_, summary := mustCreateTrade(t, h, alice, frozen, tradeID)
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 1, aliceClient.records()[1])
	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, "1", 0, bobClient.records()[0])
	outgoing := "alice-beta"
	aliceClient.escrowOutgoing(t, tradeID, *summary.ManifestSHA256, 1)
	bobClient.escrowOutgoing(t, tradeID, *summary.ManifestSHA256, 0)
	status, data, summary := confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, summary.Revision, *summary.ManifestSHA256)
	expectStatus(t, "first confirm", status, http.StatusOK, data)

	// While the round is pending, even a cloud snapshot carrying
	// the current (equal) trade sequence cannot be adopted: the
	// reservation itself blocks it.
	status, _, data = putSaveDo(t, h, alice.acct.DeviceToken, aliceSave, randomKey(t),
		saveBody(t, "1", "0", []byte("alice-during-pending")), nil)
	expectStatus(t, "save upload during pending trade", status, http.StatusConflict, data)

	// Bob's confirming response is lost. Alice keeps playing with
	// the rest of her party; her escrowed record stays escrowed.
	body, _ := json.Marshal(map[string]string{"revision": summary.Revision, "manifest_sha256": *summary.ManifestSHA256})
	lostStatus, _, _, err := h.doRaw(http.MethodPost, "/v1/trades/"+tradeID+"/confirm", body,
		mutationHeaders(bob.acct.DeviceToken, h.epoch, randomKey(t)))
	if err != nil {
		t.Fatal(err)
	}
	expectStatus(t, "lost second confirm landed", lostStatus, http.StatusOK, nil)
	aliceClient.makeLocalProgress(t, "alice-kept-playing-offline")
	if aliceClient.journal.Escrowed != outgoing || aliceClient.journal.Party[1] != "" {
		t.Fatalf("escrow released by local progress: %+v", aliceClient.journal)
	}
	usable := 0
	for _, label := range aliceClient.journal.Party {
		if label != "" {
			usable++
		}
	}
	if usable != 2 {
		t.Fatalf("usable party after escrow = %d, want the two untouched records", usable)
	}
	// A fixture restart reloads the same escrowed journal.
	aliceRestarted := reloadCoopClient(t, aliceClient.path)
	if aliceRestarted.journal.Stage != "escrowed" || aliceRestarted.journal.Escrowed != outgoing ||
		aliceRestarted.journal.LocalProgress != "alice-kept-playing-offline" {
		t.Fatalf("restarted journal = %+v", aliceRestarted.journal)
	}
	aliceClient = aliceRestarted

	// Outcome recovery is repeatable and identical.
	first := mustTradeOutcome(t, h, alice.acct.DeviceToken, tradeID)
	second := mustTradeOutcome(t, h, alice.acct.DeviceToken, tradeID)
	if first.State != "committed" || second.State != "committed" || first.Revision != second.Revision {
		t.Fatalf("recovered outcomes = %+v / %+v", first, second)
	}
	aliceClient.applyCommitted(t, "bob-alpha", "1")
	aliceClient.applyCommitted(t, "bob-alpha", "1") // journal-level idempotence
	bobClient.applyCommitted(t, "alice-beta", "1")
	if aliceClient.journal.Party[1] != "bob-alpha" {
		t.Fatalf("applied party = %+v, want the incoming record in the reserved slot", aliceClient.journal.Party)
	}
	for _, label := range aliceClient.journal.Party {
		if label == outgoing {
			t.Fatalf("outgoing record applied twice: %+v", aliceClient.journal.Party)
		}
	}
	status, data, _ = applyTradeRaw(t, h, alice.acct.DeviceToken, tradeID, *first.ManifestSHA256, "1", aliceClient.resultingSaveSHA())
	expectStatus(t, "applied receipt", status, http.StatusOK, data)

	// Neither the stale sequence nor a blind restamp passes; only a
	// reconciled save at the new head lands.
	status, _, data = putSaveDo(t, h, alice.acct.DeviceToken, aliceSave, randomKey(t),
		saveBody(t, "1", "0", []byte("alice-stale-after-commit")), nil)
	expectStatus(t, "stale trade_seq upload after commit", status, http.StatusConflict, data)
	resp := mustPutSave(t, h, alice.acct, aliceSave, randomKey(t), saveBody(t, "1", "1", []byte("alice-reconciled-after-commit")))
	if resp.TradeSeq != "1" || resp.Revision != "2" {
		t.Fatalf("reconciled save response = %+v", resp)
	}
	view := mustGetSave(t, h, alice.acct.DeviceToken, aliceSave, "")
	assertPayload(t, view, []byte("alice-reconciled-after-commit"))
}

func TestTradeOlderBackupCannotInventAbort(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, bob, frozen, aliceClient, bobClient := startTradeClients(t, h, "union_room")
	snapBefore := filepath.Join(t.TempDir(), "snap-before")
	snapshotSvc(t, h, snapBefore)

	// Trade A commits in full, is never applied, and its session
	// closes leaving the terminal decision behind.
	tradeA := uuidpkg.New().String()
	_, summary := mustCreateTrade(t, h, alice, frozen, tradeA)
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeA, "0", "1", 0, aliceClient.records()[0])
	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, tradeA, summary.Revision, "1", 0, bobClient.records()[0])
	aliceClient.escrowOutgoing(t, tradeA, *summary.ManifestSHA256, 0)
	bobClient.escrowOutgoing(t, tradeA, *summary.ManifestSHA256, 0)
	status, data, summary := confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeA, summary.Revision, *summary.ManifestSHA256)
	expectStatus(t, "A first confirm", status, http.StatusOK, data)
	status, data, summary = confirmTradeRaw(t, h, bob.acct.DeviceToken, tradeA, summary.Revision, *summary.ManifestSHA256)
	expectStatus(t, "A second confirm", status, http.StatusOK, data)
	if summary.State != "committed" {
		t.Fatalf("trade A = %+v, want committed", summary)
	}
	recoveredA := mustTradeOutcome(t, h, bob.acct.DeviceToken, tradeA)
	status, data = deleteSession(t, h, alice, frozen.sessionID)
	expectStatus(t, "close session A", status, http.StatusNoContent, data)

	// Trade B, in a fresh session with fresh journals, reaches
	// exactly one confirmation; the backup taken here freezes
	// that uncertainty.
	for _, p := range []*onlinePlayer{alice, bob} {
		status, data = leavePresence(t, h, p, p.presenceID)
		expectStatus(t, "leave facility between sessions", status, http.StatusNoContent, data)
		joinTradePresenceWithSeq(t, h, p, "union_room", "1")
	}
	frozenB := startFrozenPair(t, h, alice, bob, "union_room", "trade", "trade", "private")
	dir := t.TempDir()
	aliceB := newCoopClient(t, h, dir, "alice-b", loadTradeFixtureParties(t)["alice_initial"])
	bobB := newCoopClient(t, h, dir, "bob-b", loadTradeFixtureParties(t)["bob_initial"])
	aliceB.journal.TradeSeq = "1"
	bobB.journal.TradeSeq = "1"
	aliceB.persist(t)
	bobB.persist(t)
	submitBothParties(t, h, alice, bob, frozenB, aliceB, bobB)
	// The second session starts from the post-A heads.
	tradeB := uuidpkg.New().String()
	_, summary = mustCreateTrade(t, h, alice, frozenB, tradeB)
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeB, "0", "1", 0, aliceB.records()[0])
	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, tradeB, summary.Revision, "1", 0, bobB.records()[0])
	aliceB.escrowOutgoing(t, tradeB, *summary.ManifestSHA256, 0)
	bobB.escrowOutgoing(t, tradeB, *summary.ManifestSHA256, 0)
	status, data, summary = confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeB, summary.Revision, *summary.ManifestSHA256)
	expectStatus(t, "B only confirmation", status, http.StatusOK, data)
	snapDuringB := filepath.Join(t.TempDir(), "snap-during-b")
	snapshotSvc(t, h, snapDuringB)

	// Life after both snapshots: B commits, A is applied. Neither
	// fact may leak backwards through a restore.
	status, data, summary = confirmTradeRaw(t, h, bob.acct.DeviceToken, tradeB, summary.Revision, *summary.ManifestSHA256)
	expectStatus(t, "B second confirm after snapshot", status, http.StatusOK, data)
	aliceClient.applyCommitted(t, "bob-alpha", "1")
	status, data, _ = applyTradeRaw(t, h, alice.acct.DeviceToken, tradeA, *recoveredA.ManifestSHA256, "1", aliceClient.resultingSaveSHA())
	expectStatus(t, "A applied after snapshot", status, http.StatusOK, data)

	// Restoring the pre-trade backup makes A unknowable, never
	// silently aborted.
	_, h2 := restoreSvc(t, h, snapBefore)
	recoveredAlice := recoverTradeAccount(t, h2, alice.acct.AccountID, alice.acct.RecoveryKey, "alice-restored")
	status, data, _ = getTradeOutcome(t, h2, recoveredAlice.DeviceToken, tradeA)
	expectStatus(t, "missing trade after rollback", status, http.StatusNotFound, data)
	assertErrorCode(t, "missing trade after rollback", data, status, "trade_unknown")
	seq, active := tradeHeadOf(t, h2, alice.acct.AccountID, alice.playthrough)
	if seq != 0 || active != nil {
		t.Fatalf("alice head in pre-trade backup = seq %d active %v, want 0 and none", seq, active)
	}

	// Restoring the during-B backup resurrects B as indeterminate
	// and keeps A terminal; escrow stays locked on both sides.
	_, h3 := restoreSvc(t, h2, snapDuringB)
	recoveredAlice = recoverTradeAccount(t, h3, alice.acct.AccountID, alice.acct.RecoveryKey, "alice-restored-b")
	recoveredBob := recoverTradeAccount(t, h3, bob.acct.AccountID, bob.acct.RecoveryKey, "bob-restored-b")
	outcomeA := mustTradeOutcome(t, h3, recoveredAlice.DeviceToken, tradeA)
	if outcomeA.State != "committed" {
		t.Fatalf("known terminal A after rollback = %+v, want committed retained", outcomeA)
	}
	for _, participant := range outcomeA.Participants {
		if participant.Seat == 0 && participant.Applied {
			t.Fatalf("post-snapshot application leaked into the backup: %+v", outcomeA.Participants)
		}
	}
	// A known old-epoch commit still accepts its application
	// acknowledgement under fresh credentials.
	status, data, receipt := applyTradeRaw(t, h3, recoveredAlice.DeviceToken, tradeA, *outcomeA.ManifestSHA256, "1", sha256Hex([]byte("restored-application-a")))
	expectStatus(t, "old-epoch committed application", status, http.StatusOK, data)
	if receipt.TradeSeq != "1" {
		t.Fatalf("old-epoch receipt = %+v", receipt)
	}
	status, data, _ = applyTradeRaw(t, h3, recoveredAlice.DeviceToken, tradeA, *outcomeA.ManifestSHA256, "1", sha256Hex([]byte("restored-application-a")))
	expectStatus(t, "old-epoch application replay", status, http.StatusOK, data)
	status, data, _ = applyTradeRaw(t, h3, recoveredAlice.DeviceToken, tradeA, *outcomeA.ManifestSHA256, "1", sha256Hex([]byte("conflicting-result")))
	expectStatus(t, "old-epoch conflicting application", status, http.StatusConflict, data)

	outcomeB := mustTradeOutcome(t, h3, recoveredAlice.DeviceToken, tradeB)
	if outcomeB.State != "indeterminate" {
		t.Fatalf("resurrected pending B = %+v, want the effective indeterminate state", outcomeB)
	}
	status, data, _ = abortTradeRaw(t, h3, recoveredAlice.DeviceToken, tradeB)
	expectStatus(t, "abort of indeterminate B", status, http.StatusConflict, data)
	assertErrorCode(t, "abort of indeterminate B", data, status, "trade_indeterminate")
	status, data, _ = confirmTradeRaw(t, h3, recoveredBob.DeviceToken, tradeB, outcomeB.Revision, tradeStrValue(outcomeB.ManifestSHA256))
	expectStatus(t, "confirm of indeterminate B", status, http.StatusConflict, data)
	// B's reservation and A's advanced head both survive untouched.
	seq, active = tradeHeadOf(t, h3, alice.acct.AccountID, alice.playthrough)
	if seq != 1 || active == nil || *active != tradeB {
		t.Fatalf("alice head after rollback = seq %d active %v, want seq 1 (A) with B still reserved", seq, active)
	}
	seq, active = tradeHeadOf(t, h3, bob.acct.AccountID, bob.playthrough)
	if seq != 1 || active == nil || *active != tradeB {
		t.Fatalf("bob head after rollback = seq %d active %v, want seq 1 (A) with B still reserved", seq, active)
	}
	// The indeterminate playthroughs cannot re-enter a facility;
	// uncertainty blocks admission rather than yawning open.
	for name, tc := range map[string]struct {
		token string
		acct  accountResponse
	}{
		"alice": {recoveredAlice.DeviceToken, recoveredAlice},
		"bob":   {recoveredBob.DeviceToken, recoveredBob},
	} {
		_ = tc.acct
		st, d, _ := joinPresenceRaw(t, h3, alice, tc.token, "union_room", alice.playthrough, "1", randomKey(t), tradeAdvertisementMap("gen4-trade-v1"))
		if name == "bob" {
			st, d, _ = joinPresenceRaw(t, h3, bob, tc.token, "union_room", bob.playthrough, "1", randomKey(t), tradeAdvertisementMap("gen4-trade-v1"))
		}
		if st >= 200 && st < 300 {
			t.Fatalf("%s re-entered a facility with an indeterminate trade: %d (body: %s)", name, st, d)
		}
	}
	outcomeA = mustTradeOutcome(t, h3, recoveredAlice.DeviceToken, tradeA)
	if outcomeA.State != "committed" {
		t.Fatalf("terminal A moved during indeterminate probes: %+v", outcomeA)
	}
	_ = recoveredA
	_ = strings.Contains
}

func TestTradeRestartRecoveryFailureBlocksReadiness(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, _, frozen, aliceClient, _ := startTradeClients(t, h, "union_room")
	tradeID := uuidpkg.New().String()
	_, summary := mustCreateTrade(t, h, alice, frozen, tradeID)
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 0, aliceClient.records()[0])
	if summary.Revision != "1" || summary.State != "negotiating" {
		t.Fatalf("offer before restart fault = %+v, want revision 1 negotiating", summary)
	}
	installTradeFaultTriggers(t, h, "ready")
	h.stop()

	db, err := store.Open(context.Background(), filepath.Join(h.dir, "portemon.db"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(h.dir)
	srv, newErr := New(cfg, db, quietLogger(), BuildInfo{Version: "test", Commit: "testcommit"})
	if newErr == nil {
		// Recovery may be deferred past construction: readiness
		// must then stay false while the fault persists.
		listener := freeListener(t)
		base := "http://" + listener.Addr().String()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- srv.Serve(ctx, listener) }()
		deadline := time.Now().Add(3 * time.Second)
		ready := false
		for time.Now().Before(deadline) {
			status, _, _, reqErr := getJSONResult(base + "/readyz")
			if reqErr == nil && status == http.StatusOK {
				ready = true
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		cancel()
		select {
		case serveErr := <-done:
			if serveErr != nil {
				t.Logf("faulted server serve returned: %v", serveErr)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("faulted server did not stop")
		}
		if ready {
			t.Fatal("server reported ready while trade recovery was failing")
		}
	}
	dropTradeFaultTriggers(t, &svcHandle{db: db}, "ready")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// With the fault gone a fresh server becomes ready and the
	// pending round reads as durably aborted by the restart.
	h2 := startSvc(t, h.dir, nil)
	outcome := mustTradeOutcome(t, h2, alice.acct.DeviceToken, tradeID)
	if outcome.State != "aborted" {
		t.Fatalf("pending round after recovered restart = %+v, want aborted", outcome)
	}
}

func getJSONResult(url string) (int, http.Header, []byte, error) {
	client := &http.Client{Timeout: 2 * time.Second}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return 0, nil, nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode, resp.Header, nil, nil
}

// Private ownership never crosses to the peer, a revoked or
// unbound device cannot move a live round, and a failed close
// keeps its fence until the durable abort actually lands.
func TestTradePrivateOwnershipRevocationAndClosingFence(t *testing.T) {
	var logBuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	h := startSvc(t, t.TempDir(), logger)
	alice, bob, frozen, aliceClient, bobClient := startTradeClients(t, h, "wifi_club")
	alice.pairSecondDevice(t, h, "alice-tablet")

	tradeID := uuidpkg.New().String()
	_, summary := mustCreateTrade(t, h, alice, frozen, tradeID)
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 0, aliceClient.records()[0])
	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, "1", 0, bobClient.records()[0])
	if summary.State != "prepared" {
		t.Fatalf("round state = %q, want prepared", summary.State)
	}

	// Everything bob can fetch or overhear is free of alice's
	// private identifiers, checkpoints, credentials, and friend
	// code; his own checkpoint is the only private projection.
	manifest := decodeTradeManifest(t, summary)
	manifestRaw, _ := base64.StdEncoding.DecodeString(*summary.ManifestBase64)
	assertAbsentFromBytes(t, "shared manifest", manifestRaw,
		alice.acct.AccountID, alice.acct.DeviceID, alice.playthrough, aliceClient.localSaveSHA, alice.acct.FriendCode)
	bobSummary := mustTradeOutcome(t, h, bob.acct.DeviceToken, tradeID)
	assertAbsentFromBytes(t, "bob outcome", mustMarshal(t, bobSummary),
		alice.acct.AccountID, alice.acct.DeviceID, alice.playthrough, aliceClient.localSaveSHA, alice.acct.FriendCode, aliceClient.localSaveSHA)
	if bobSummary.OwnCheckpoint == nil || bobSummary.OwnCheckpoint.PlaythroughID != bob.playthrough ||
		bobSummary.OwnCheckpoint.LocalSaveSHA256 != bobClient.localSaveSHA {
		t.Fatalf("bob own checkpoint = %+v", bobSummary.OwnCheckpoint)
	}
	bobPartyView := mustGetTradeParty(t, h, bob.acct.DeviceToken, frozen.sessionID, 0)
	assertAbsentFromBytes(t, "bob view of alice party", mustMarshal(t, bobPartyView),
		alice.acct.AccountID, alice.acct.DeviceID, alice.playthrough, aliceClient.localSaveSHA)
	if bobPartyView.OwnCheckpoint != nil {
		t.Fatalf("peer party carried bob a checkpoint for alice: %+v", bobPartyView.OwnCheckpoint)
	}
	events := pollEventsOnce(t, h, bob, "0", 0)
	assertAbsentFromBytes(t, "bob event stream", mustMarshal(t, events.Events),
		alice.acct.AccountID, alice.acct.DeviceID, alice.playthrough, aliceClient.localSaveSHA)
	_ = manifest

	// Alice confirms once, then her bound device is revoked. The
	// revoked device cannot confirm late, and her second device
	// cannot take over live commands — but it may read the outcome.
	aliceClient.escrowOutgoing(t, tradeID, *summary.ManifestSHA256, 0)
	bobClient.escrowOutgoing(t, tradeID, *summary.ManifestSHA256, 0)
	status, data, summary := confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, summary.Revision, *summary.ManifestSHA256)
	expectStatus(t, "alice first confirm", status, http.StatusOK, data)
	revision := summary.Revision
	manifestSHA := *summary.ManifestSHA256
	boundDeviceID := alice.acct.DeviceID
	status, data = tradeDo(t, h, http.MethodDelete, "/v1/devices/"+boundDeviceID, nil, authHeaders(alice.acct.DeviceToken, h.epoch))
	expectStatus(t, "revoke bound device", status, http.StatusNoContent, data)
	status, data, _ = confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, revision, manifestSHA)
	expectStatus(t, "revoked device confirms late", status, http.StatusUnauthorized, data)
	// The bound device was revoked, which fenced the session and
	// aborted the pending round synchronously. The second device
	// may not mutate live state, but the exact bytes now replay
	// the recorded terminal decision (account-authorized).
	status, data, replayed := confirmTradeRaw(t, h, alice.second.DeviceToken, tradeID, revision, manifestSHA)
	expectStatus(t, "second device replays terminal confirm", status, http.StatusOK, data)
	if replayed.State != "aborted" {
		t.Fatalf("second device replay state = %q, want aborted (recorded decision)", replayed.State)
	}
	status, data = putTradePartyRaw(t, h, alice.second.DeviceToken, frozen.sessionID,
		tradePartyBody("1", nil, "0", aliceClient.localSaveSHA, aliceClient.records()))
	expectTradeStatusIn(t, "second device submits a party for the bound seat", status, data, 403, 404)
	status, data, _ = getTradeOutcome(t, h, alice.second.DeviceToken, tradeID)
	expectStatus(t, "second device reads the outcome", status, http.StatusOK, data)
	// Revocation fenced the session: the pending round resolves to
	// exactly one abort and never to a late commit.
	outcome := waitForTradeOutcomeState(t, h, bob.acct.DeviceToken, tradeID, "aborted", 20*time.Second)
	_ = outcome
	assertTradeHeads(t, h, alice, bob, 0, 0, nil, nil)
	assertAbsentFromBytes(t, "server logs", []byte(logBuf.String()),
		alice.acct.AccountID, boundDeviceID, alice.playthrough, aliceClient.localSaveSHA,
		alice.acct.DeviceToken, alice.second.DeviceToken)

	// Recover alice on a fresh device and enter a new session for
	// the closing-fence phase.
	recovered := recoverTradeAccount(t, h, alice.acct.AccountID, alice.acct.RecoveryKey, "alice-recovered-device")
	alice.acct = recovered
	alice.pairSecondDevice(t, h, "alice-recovered-tablet")
	joinTradePresenceWithSeq(t, h, alice, "wifi_club", "0")
	// Bob's presence returned to the idle pool when the fenced
	// session finalized; if he is still bound, leave and rejoin.
	if own := mustOwnPresence(t, h, bob.acct.DeviceToken); own.Presence != nil && own.Presence.SessionID != nil {
		waitForSessionState(t, h, bob, *own.Presence.SessionID, "closed", 20*time.Second)
	}
	frozen2 := startFrozenPair(t, h, alice, bob, "wifi_club", "trade", "trade", "private")
	dir := t.TempDir()
	alice2 := newCoopClient(t, h, dir, "alice-fence", loadTradeFixtureParties(t)["alice_initial"])
	bob2 := newCoopClient(t, h, dir, "bob-fence", loadTradeFixtureParties(t)["bob_initial"])
	submitBothParties(t, h, alice, bob, frozen2, alice2, bob2)
	fenceTrade := uuidpkg.New().String()
	_, summary = mustCreateTrade(t, h, alice, frozen2, fenceTrade)
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, fenceTrade, "0", "1", 1, alice2.records()[1])
	_ = summary

	// Closing under an injected storage failure must not finalize:
	// the session stays fenced, a second presence for the account
	// is refused, and no abort is invented.
	installTradeFaultTriggers(t, h, "fence")
	status, data = deleteSession(t, h, bob, frozen2.sessionID)
	// The close request itself may report the fence or be accepted
	// into closing; the durable state below is the contract.
	_ = status
	_ = data
	waitForSessionState(t, h, bob, frozen2.sessionID, "closing", 20*time.Second)
	status, data, _ = joinPresenceRaw(t, h, alice, alice.second.DeviceToken, "wifi_club", alice.playthrough, "0", randomKey(t), tradeAdvertisementMap("gen4-trade-v1"))
	expectStatus(t, "second presence during close fence", status, http.StatusConflict, data)
	assertErrorCode(t, "second presence during close fence", data, status, "account_online")
	pending := mustTradeOutcome(t, h, bob.acct.DeviceToken, fenceTrade)
	if pending.State == "committed" {
		t.Fatalf("fenced close invented a commit: %+v", pending)
	}
	dropTradeFaultTriggers(t, h, "fence")
	// Maintenance retries the fenced close; the abort now lands
	// durably and both presences return to the hub.
	closed := waitForTradeOutcomeState(t, h, bob.acct.DeviceToken, fenceTrade, "aborted", 30*time.Second)
	if tradeStrValue(closed.TerminalReason) != "session_closed" {
		t.Fatalf("fenced close terminal = %+v, want aborted/session_closed", closed)
	}
	waitForSessionState(t, h, bob, frozen2.sessionID, "closed", 30*time.Second)
	for _, p := range []*onlinePlayer{alice, bob} {
		own := mustOwnPresence(t, h, p.acct.DeviceToken)
		if own.Presence == nil || own.Presence.SessionID != nil || own.Presence.Facility != "wifi_club" {
			t.Fatalf("presence after fenced close = %+v, want live and idle in wifi_club", own.Presence)
		}
	}
	assertTradeHeads(t, h, alice, bob, 0, 0, nil, nil)
}
