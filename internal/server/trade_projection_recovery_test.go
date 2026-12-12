package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

func lockedTradeExpiryPass(t *testing.T, h *svcHandle) {
	t.Helper()
	h.srv.identityMu.Lock()
	defer h.srv.identityMu.Unlock()
	h.srv.runTradeExpiryPass()
}

// The reservation-only fault: create reserved the session
// operation but the durable row (and the browse publication) never
// landed. Maintenance enumerates the authoritative session
// reservation, proves absence in the ledger, and releases exactly
// that reservation — no create retry or session abandonment needed.
func TestTradeMaintenanceReleasesReservationOnlyState(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, _, frozen, _, _ := startTradeClients(t, h, "union_room")

	tradeID := uuidpkg.New().String()
	pAlice := principalOf(t, h, alice.acct.DeviceToken)
	if _, err := h.srv.reserveSessionOperation(pAlice, frozen.sessionID, frozen.contractID, frozen.revision, tradeID); err != nil {
		t.Fatalf("reserve operation: %v", err)
	}
	browse, ok := h.srv.browseForSession(frozen.sessionID)
	if !ok {
		t.Fatal("no browse for session")
	}
	browse.mu.Lock()
	activeNil := browse.activeTradeID == nil
	reservationNil := browse.reservation == nil
	browse.mu.Unlock()
	if !activeNil || !reservationNil {
		t.Fatalf("precondition: browse active/reservation present = (%v, %v), want both nil", activeNil, reservationNil)
	}

	// Presence heartbeat traffic alone must not be required to
	// free the session; one maintenance pass resolves it.
	lockedTradeExpiryPass(t, h)

	if _, found := h.srv.sessionReservationFor(frozen.sessionID, tradeID); found {
		t.Fatal("reservation-only state still fenced after maintenance proved absence")
	}
	// The next round starts normally with a fresh trade ID.
	nextID := uuidpkg.New().String()
	_, summary := mustCreateTrade(t, h, alice, frozen, nextID)
	if summary.State != "negotiating" {
		t.Fatalf("next round state = %q, want negotiating", summary.State)
	}
}

// A matching durable row is restored by maintenance itself (no
// intervening create retry), for both live and terminal rows. A
// repaired terminal projection keeps the settlement deadline
// derived from the recorded decision and notifies participants
// exactly once; terminal confirm retries never extend it.
func TestTradeMaintenanceRestoresMatchingRows(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	clock := installOnlineClock(h)
	alice, bob, frozen, aliceClient, bobClient := startTradeClients(t, h, "union_room")

	tradeID := uuidpkg.New().String()
	_, summary := mustCreateTrade(t, h, alice, frozen, tradeID)
	browse, ok := h.srv.browseForSession(frozen.sessionID)
	if !ok {
		t.Fatal("no browse for session")
	}
	// Lose the live projection only (the session reservation and
	// submitted parties remain, as after a postcommit fault).
	browse.mu.Lock()
	browse.activeTradeID = nil
	browse.reservation = nil
	browse.mu.Unlock()
	if state := mustTradeState(t, h, alice, frozen.sessionID); state.TradeID != nil {
		t.Fatalf("state before maintenance = %+v, want no active trade", state)
	}
	lockedTradeExpiryPass(t, h)
	state := mustTradeState(t, h, alice, frozen.sessionID)
	if state.TradeID == nil || *state.TradeID != tradeID || state.Phase != "offering" {
		t.Fatalf("state after maintenance = %+v, want offering %s", state, tradeID)
	}

	// Drive to commit, then lose the terminal projection.
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 0, aliceClient.records()[0])
	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, "1", 0, bobClient.records()[0])
	preparedSHA := *summary.ManifestSHA256
	preparedRevision := summary.Revision
	aliceClient.escrowOutgoing(t, tradeID, preparedSHA, 0)
	bobClient.escrowOutgoing(t, tradeID, preparedSHA, 0)
	status, data, summary := confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, preparedRevision, preparedSHA)
	expectStatus(t, "first confirm", status, http.StatusOK, data)
	status, data, summary = confirmTradeRaw(t, h, bob.acct.DeviceToken, tradeID, preparedRevision, preparedSHA)
	expectStatus(t, "second confirm", status, http.StatusOK, data)
	if summary.State != "committed" {
		t.Fatalf("state = %q, want committed", summary.State)
	}
	var terminalAt int64
	if err := h.db.QueryRowContext(context.Background(),
		"SELECT terminal_at FROM trades WHERE id = ?", tradeID).Scan(&terminalAt); err != nil {
		t.Fatal(err)
	}
	wantDeadline := time.Unix(terminalAt, 0).Add(tradeSettlementLifetime)

	headBefore := ownLastEventSeq(t, h, alice)
	browse.mu.Lock()
	browse.activeTradeID = nil
	browse.reservation = nil
	browse.roundTerminal = false
	browse.terminalState = ""
	browse.settleDeadline = time.Time{}
	browse.mu.Unlock()

	lockedTradeExpiryPass(t, h)

	state = mustTradeState(t, h, alice, frozen.sessionID)
	if state.Phase != "settling" {
		t.Fatalf("phase after terminal repair = %q, want settling", state.Phase)
	}
	browse.mu.Lock()
	deadline := browse.settleDeadline
	browse.mu.Unlock()
	if !deadline.Equal(wantDeadline) {
		t.Fatalf("settlement deadline = %v, want %v (five minutes from recorded decision)", deadline, wantDeadline)
	}
	// Exactly one repair notification reached Alice's stream.
	events := pollEventsOnce(t, h, alice, headBefore, 0)
	count := 0
	for _, ev := range events.Events {
		if ev.Type == "trade_decided" {
			count++
			if ev.Payload["state"] != "committed" {
				t.Fatalf("repair event state = %v, want committed", ev.Payload["state"])
			}
		}
	}
	if count != 1 {
		t.Fatalf("trade_decided repair events = %d, want exactly 1", count)
	}
	headAfter := ownLastEventSeq(t, h, alice)
	lockedTradeExpiryPass(t, h)
	events = pollEventsOnce(t, h, alice, headAfter, 0)
	if ev := findEvent(events, "trade_decided"); ev != nil {
		t.Fatalf("second maintenance pass re-notified: %+v", ev)
	}

	// A later terminal confirm retry returns the decision without
	// extending the deadline or re-notifying.
	clock.Advance(time.Minute)
	status, data, _ = confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, preparedRevision, preparedSHA)
	expectStatus(t, "terminal confirm retry", status, http.StatusOK, data)
	browse.mu.Lock()
	deadlineAfterRetry := browse.settleDeadline
	browse.mu.Unlock()
	if !deadlineAfterRetry.Equal(wantDeadline) {
		t.Fatalf("deadline after retry = %v, want unchanged %v", deadlineAfterRetry, wantDeadline)
	}

	// Settlement proceeds after the repair instead of wedging:
	// both seats apply the committed decision, receipt it, and
	// refresh their saves.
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
	assertTradeHeads(t, h, alice, bob, 1, 1, nil, nil)
}

// Guard against silent projection repair: when maintenance
// restores a matching live (nonterminal) round, the other seat
// must receive a discoverable trade_created event naming the
// trade ID — it cannot guess an ID it was never told. A second
// pass must not re-notify.
func TestTradeMaintenanceRestoresLiveRoundWithNotification(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, bob, frozen, _, _ := startTradeClients(t, h, "union_room")

	tradeID := uuidpkg.New().String()
	_, summary := mustCreateTrade(t, h, alice, frozen, tradeID)
	if summary.State != "negotiating" {
		t.Fatalf("state = %q, want negotiating", summary.State)
	}
	browse, ok := h.srv.browseForSession(frozen.sessionID)
	if !ok {
		t.Fatal("no browse for session")
	}
	browse.mu.Lock()
	browse.activeTradeID = nil
	browse.reservation = nil
	browse.mu.Unlock()

	headBefore := ownLastEventSeq(t, h, bob)
	lockedTradeExpiryPass(t, h)

	events := pollEventsOnce(t, h, bob, headBefore, 0)
	ev := findEvent(events, "trade_created")
	if ev == nil {
		t.Fatalf("bob received no trade_created after live-round repair (events: %+v)", events.Events)
	}
	if ev.Payload["trade_id"] != tradeID {
		t.Fatalf("repair trade_created trade_id = %v, want %s", ev.Payload["trade_id"], tradeID)
	}
	if state := mustTradeState(t, h, bob, frozen.sessionID); state.TradeID == nil || *state.TradeID != tradeID {
		t.Fatalf("bob state after repair = %+v, want trade %s", state, tradeID)
	}

	headAfter := ownLastEventSeq(t, h, bob)
	lockedTradeExpiryPass(t, h)
	events = pollEventsOnce(t, h, bob, headAfter, 0)
	if ev := findEvent(events, "trade_created"); ev != nil {
		t.Fatalf("second maintenance pass re-notified trade_created: %+v", ev)
	}
}

// An exact existing-row create retry must go through the same
// project-and-notify owner as maintenance: if the retry is the
// first observer of a restored live or terminal projection, the
// peer learns about it instead of the transition being consumed
// silently.
func TestTradeCreateRetryPublishesRecoveredProjection(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, bob, frozen, aliceClient, bobClient := startTradeClients(t, h, "union_room")

	tradeID := uuidpkg.New().String()
	mustCreateTrade(t, h, alice, frozen, tradeID)
	browse, ok := h.srv.browseForSession(frozen.sessionID)
	if !ok {
		t.Fatal("no browse for session")
	}
	loseProjection := func() {
		browse.mu.Lock()
		browse.activeTradeID = nil
		browse.reservation = nil
		browse.roundTerminal = false
		browse.terminalState = ""
		browse.settleDeadline = time.Time{}
		browse.mu.Unlock()
	}

	// Live round: the create retry repairs and notifies.
	loseProjection()
	headBefore := ownLastEventSeq(t, h, bob)
	status, summary := mustCreateTrade(t, h, alice, frozen, tradeID)
	if status != http.StatusOK || summary.State != "negotiating" {
		t.Fatalf("create retry = %d %q, want 200 negotiating", status, summary.State)
	}
	events := pollEventsOnce(t, h, bob, headBefore, 0)
	if ev := findEvent(events, "trade_created"); ev == nil || ev.Payload["trade_id"] != tradeID {
		t.Fatalf("bob received no trade_created from create-retry repair (events: %+v)", events.Events)
	}

	// Terminal round: the retry must not consume the missed
	// trade_decided transition.
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 0, aliceClient.records()[0])
	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, "1", 0, bobClient.records()[0])
	preparedSHA := *summary.ManifestSHA256
	preparedRevision := summary.Revision
	status2, data, summary := confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, preparedRevision, preparedSHA)
	expectStatus(t, "first confirm", status2, http.StatusOK, data)
	status2, data, summary = confirmTradeRaw(t, h, bob.acct.DeviceToken, tradeID, preparedRevision, preparedSHA)
	expectStatus(t, "second confirm", status2, http.StatusOK, data)
	if summary.State != "committed" {
		t.Fatalf("state = %q, want committed", summary.State)
	}
	loseProjection()
	headBefore = ownLastEventSeq(t, h, bob)
	status, summary = mustCreateTrade(t, h, alice, frozen, tradeID)
	if status != http.StatusOK || summary.State != "committed" {
		t.Fatalf("terminal create retry = %d %q, want 200 committed", status, summary.State)
	}
	events = pollEventsOnce(t, h, bob, headBefore, 0)
	ev := findEvent(events, "trade_decided")
	if ev == nil || ev.Payload["state"] != "committed" {
		t.Fatalf("bob received no trade_decided from create-retry repair (events: %+v)", events.Events)
	}
}

// A lost offer publication (response lost after the durable
// commit) is repaired by the exact offer retry: the peer
// receives trade_offer_changed for the accepted revision
// without any intervening request of its own. The same holds
// for a lost first-confirmation publication.
func TestTradeOfferAndConfirmReplayRepublish(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, bob, frozen, aliceClient, bobClient := startTradeClients(t, h, "union_room")

	tradeID := uuidpkg.New().String()
	mustCreateTrade(t, h, alice, frozen, tradeID)
	browse, ok := h.srv.browseForSession(frozen.sessionID)
	if !ok {
		t.Fatal("no browse for session")
	}
	loseProjection := func() {
		browse.mu.Lock()
		browse.activeTradeID = nil
		browse.reservation = nil
		browse.roundTerminal = false
		browse.terminalState = ""
		browse.settleDeadline = time.Time{}
		browse.mu.Unlock()
	}

	// Alice's offer commits; her response is lost. Simulate the
	// lost live publication by dropping the projection (the
	// durable row and reservation remain) and advancing Bob's
	// cursor past any event the first attempt queued.
	summary := mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 0, aliceClient.records()[0])
	loseProjection()
	headBefore := ownLastEventSeq(t, h, bob)
	retry := mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 0, aliceClient.records()[0])
	if retry.Revision != summary.Revision {
		t.Fatalf("offer retry revision = %q, want unchanged %q", retry.Revision, summary.Revision)
	}
	events := pollEventsOnce(t, h, bob, headBefore, 0)
	ev := findEvent(events, "trade_offer_changed")
	if ev == nil {
		t.Fatalf("bob received no trade_offer_changed from offer replay (events: %+v)", events.Events)
	}
	if ev.Payload["revision"] != summary.Revision {
		t.Fatalf("replayed trade_offer_changed revision = %v, want %s", ev.Payload["revision"], summary.Revision)
	}

	// Bob offers (prepared), Alice first-confirms; her response
	// is lost the same way. Her exact confirm retry republishes
	// trade_confirmed to Bob.
	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, "1", 0, bobClient.records()[0])
	preparedSHA := *summary.ManifestSHA256
	preparedRevision := summary.Revision
	status, data, _ := confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, preparedRevision, preparedSHA)
	expectStatus(t, "first confirm", status, http.StatusOK, data)
	loseProjection()
	headBefore = ownLastEventSeq(t, h, bob)
	status, data, _ = confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, preparedRevision, preparedSHA)
	expectStatus(t, "first confirm retry", status, http.StatusOK, data)
	events = pollEventsOnce(t, h, bob, headBefore, 0)
	if ev := findEvent(events, "trade_confirmed"); ev == nil {
		t.Fatalf("bob received no trade_confirmed from confirm replay (events: %+v)", events.Events)
	}
}

// T03: an offer or first confirmation commits but its postcommit
// publication is lost while the browse binding and session
// reservation remain intact. The caller recovers through the
// documented outcome GET (no repeated mutation); maintenance
// must then announce the durable state to the peer exactly once.
func TestTradeMaintenanceNotifiesAlreadyBoundAfterOutcomeGET(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, bob, frozen, aliceClient, bobClient := startTradeClients(t, h, "union_room")

	tradeID := uuidpkg.New().String()
	mustCreateTrade(t, h, alice, frozen, tradeID)
	browse, ok := h.srv.browseForSession(frozen.sessionID)
	if !ok {
		t.Fatal("no browse for session")
	}

	// Alice's offer commits; simulate the lost publication by
	// clearing only the notified watermark. The active binding
	// stays intact (unlike the replay test's projection loss).
	summary := mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 0, aliceClient.records()[0])
	browse.mu.Lock()
	browse.offerNotifiedRevision = 0
	bound := browse.activeTradeID != nil && *browse.activeTradeID == tradeID
	browse.mu.Unlock()
	if !bound {
		t.Fatal("precondition: round no longer bound to browse")
	}
	headBefore := ownLastEventSeq(t, h, bob)

	// Documented recovery: outcome GET only, no mutation resend.
	outcome := mustTradeOutcome(t, h, alice.acct.DeviceToken, tradeID)
	if outcome.Revision != summary.Revision || outcome.State != summary.State {
		t.Fatalf("outcome GET = %q rev %q, want %q rev %q", outcome.State, outcome.Revision, summary.State, summary.Revision)
	}
	lockedTradeExpiryPass(t, h)
	events := pollEventsOnce(t, h, bob, headBefore, 0)
	ev := findEvent(events, "trade_offer_changed")
	if ev == nil {
		t.Fatalf("bob received no trade_offer_changed from maintenance after outcome GET (events: %+v)", events.Events)
	}
	if ev.Payload["revision"] != summary.Revision {
		t.Fatalf("maintenance trade_offer_changed revision = %v, want %s", ev.Payload["revision"], summary.Revision)
	}
	bobOutcome := mustTradeOutcome(t, h, bob.acct.DeviceToken, tradeID)
	if bobOutcome.Revision != summary.Revision {
		t.Fatalf("bob outcome revision = %q, want %q", bobOutcome.Revision, summary.Revision)
	}

	// Repeated maintenance and an exact offer retry must not storm.
	headAfter := ownLastEventSeq(t, h, bob)
	lockedTradeExpiryPass(t, h)
	_ = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 0, aliceClient.records()[0])
	lockedTradeExpiryPass(t, h)
	events = pollEventsOnce(t, h, bob, headAfter, 0)
	if ev := findEvent(events, "trade_offer_changed"); ev != nil {
		t.Fatalf("repeated maintenance/retry re-notified offer: %+v", ev)
	}

	// Bob offers (prepared); Alice first-confirms and that
	// publication is lost the same way.
	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, "1", 0, bobClient.records()[0])
	preparedSHA := *summary.ManifestSHA256
	preparedRevision := summary.Revision
	status, data, _ := confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, preparedRevision, preparedSHA)
	expectStatus(t, "first confirm", status, http.StatusOK, data)
	browse.mu.Lock()
	browse.confirmNotified = false
	browse.confirmNotifiedSeat = 0
	bound = browse.activeTradeID != nil && *browse.activeTradeID == tradeID
	browse.mu.Unlock()
	if !bound {
		t.Fatal("precondition: round no longer bound before confirm repair")
	}
	headBefore = ownLastEventSeq(t, h, bob)
	outcome = mustTradeOutcome(t, h, alice.acct.DeviceToken, tradeID)
	if outcome.Revision != preparedRevision {
		t.Fatalf("confirm outcome revision = %q, want %q", outcome.Revision, preparedRevision)
	}
	lockedTradeExpiryPass(t, h)
	events = pollEventsOnce(t, h, bob, headBefore, 0)
	ev = findEvent(events, "trade_confirmed")
	if ev == nil {
		t.Fatalf("bob received no trade_confirmed from maintenance after outcome GET (events: %+v)", events.Events)
	}
	if ev.Payload["seat"] != float64(0) {
		t.Fatalf("maintenance trade_confirmed seat = %v, want 0", ev.Payload["seat"])
	}
	headAfter = ownLastEventSeq(t, h, bob)
	lockedTradeExpiryPass(t, h)
	status, data, _ = confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, preparedRevision, preparedSHA)
	expectStatus(t, "first confirm retry", status, http.StatusOK, data)
	events = pollEventsOnce(t, h, bob, headAfter, 0)
	if ev := findEvent(events, "trade_confirmed"); ev != nil {
		t.Fatalf("repeated maintenance/retry re-notified confirmation: %+v", ev)
	}
}
