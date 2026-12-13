package server

import (
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

func putTradeCursorRaw(t *testing.T, h *svcHandle, token, sessionID, partyRevision string, side int, slot *int) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"party_revision": partyRevision, "side": side, "slot": slot,
	})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data, err := h.doRaw(http.MethodPut, "/v1/sessions/"+sessionID+"/trade/cursor", body,
		mutationHeaders(token, h.epoch, randomKey(t)))
	if err != nil {
		t.Fatal(err)
	}
	return status, data
}

func mustPutTradeCursor(t *testing.T, h *svcHandle, token, sessionID, partyRevision string, side int, slot *int) {
	t.Helper()
	status, data := putTradeCursorRaw(t, h, token, sessionID, partyRevision, side, slot)
	expectStatus(t, "put trade cursor", status, http.StatusNoContent, data)
}

func intPtrTrade(value int) *int { return &value }

func mustRefreshBoth(t *testing.T, h *svcHandle, alice, bob *onlinePlayer, frozen frozenPair, aliceClient, bobClient *coopClient, expectedAlice, expectedBob, settledTradeID string) {
	t.Helper()
	ackA := aliceClient.refreshParty(t, h, alice, frozen, expectedAlice, settledTradeID)
	if want := fmt.Sprintf("%d", mustParseDecimal(t, expectedAlice)+1); ackA.PartyRevision != want {
		t.Fatalf("alice refresh revision = %q, want %q", ackA.PartyRevision, want)
	}
	ackB := bobClient.refreshParty(t, h, bob, frozen, expectedBob, settledTradeID)
	if want := fmt.Sprintf("%d", mustParseDecimal(t, expectedBob)+1); ackB.PartyRevision != want {
		t.Fatalf("bob refresh revision = %q, want %q", ackB.PartyRevision, want)
	}
	state := mustTradeState(t, h, alice, frozen.sessionID)
	if state.Phase != "selecting" || state.TradeID != nil {
		t.Fatalf("state after both refreshes = %+v, want selecting with no round", state)
	}
}

func commitPreparedRound(t *testing.T, h *svcHandle, alice, bob *onlinePlayer, frozen frozenPair, aliceClient, bobClient *coopClient, aliceSlot, bobSlot int, aliceIncoming, bobIncoming string) tradeSummaryView {
	t.Helper()
	tradeID := uuidpkg.New().String()
	_, summary := mustCreateTrade(t, h, alice, frozen, tradeID)
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", tradeStrValue(mustTradeState(t, h, alice, frozen.sessionID).VisibleRevisions[0]), aliceSlot, aliceClient.records()[aliceSlot])
	partyRevisionBob := tradeStrValue(mustTradeState(t, h, bob, frozen.sessionID).VisibleRevisions[1])
	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, partyRevisionBob, bobSlot, bobClient.records()[bobSlot])
	if summary.State != "prepared" || summary.ManifestSHA256 == nil {
		t.Fatalf("round not prepared: %+v", summary)
	}
	aliceClient.escrowOutgoing(t, tradeID, *summary.ManifestSHA256, aliceSlot)
	bobClient.escrowOutgoing(t, tradeID, *summary.ManifestSHA256, bobSlot)
	status, data, summary := confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, summary.Revision, *summary.ManifestSHA256)
	expectStatus(t, "round first confirm", status, http.StatusOK, data)
	status, data, summary = confirmTradeRaw(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, *summary.ManifestSHA256)
	expectStatus(t, "round second confirm", status, http.StatusOK, data)
	if summary.State != "committed" {
		t.Fatalf("round outcome = %q, want committed", summary.State)
	}
	manifestSHA := *summary.ManifestSHA256
	// Each side applies at its own resulting sequence: the two
	// heads can differ when one playthrough carries earlier
	// history, so the confirming side's checkpoint is not shared.
	aliceOutcome := mustTradeOutcome(t, h, alice.acct.DeviceToken, tradeID)
	bobOutcome := mustTradeOutcome(t, h, bob.acct.DeviceToken, tradeID)
	aliceResulting := tradeStrValue(aliceOutcome.OwnCheckpoint.ResultingTradeSeq)
	bobResulting := tradeStrValue(bobOutcome.OwnCheckpoint.ResultingTradeSeq)
	if aliceResulting == "<nil>" || bobResulting == "<nil>" {
		t.Fatal("committed summary without a resulting sequence")
	}
	aliceClient.applyCommitted(t, aliceIncoming, aliceResulting)
	bobClient.applyCommitted(t, bobIncoming, bobResulting)
	aliceClient.localSaveSHA = aliceClient.resultingSaveSHA()
	bobClient.localSaveSHA = bobClient.resultingSaveSHA()
	for _, tc := range []struct {
		p     *onlinePlayer
		c     *coopClient
		token string
	}{
		{alice, aliceClient, alice.acct.DeviceToken},
		{bob, bobClient, bob.acct.DeviceToken},
	} {
		status, data, receipt := applyTradeRaw(t, h, tc.token, tradeID, manifestSHA, tc.c.journal.TradeSeq, tc.c.resultingSaveSHA())
		expectStatus(t, "applied receipt", status, http.StatusOK, data)
		if receipt.TradeID != tradeID || receipt.ManifestSHA256 != manifestSHA ||
			receipt.TradeSeq != tc.c.journal.TradeSeq || receipt.ResultingLocalSaveSHA256 != tc.c.resultingSaveSHA() {
			t.Fatalf("applied receipt = %+v", receipt)
		}
		// Identical application replay is idempotent; a conflicting
		// resulting save loses.
		status, data, _ = applyTradeRaw(t, h, tc.token, tradeID, manifestSHA, tc.c.journal.TradeSeq, tc.c.resultingSaveSHA())
		expectStatus(t, "applied replay", status, http.StatusOK, data)
		status, data, _ = applyTradeRaw(t, h, tc.token, tradeID, manifestSHA, tc.c.journal.TradeSeq, sha256Hex([]byte("conflicting-result:"+tradeID)))
		expectStatus(t, "conflicting applied receipt", status, http.StatusConflict, data)
	}
	return summary
}

func TestTradeBrowseBothPartiesCursorAndRepeatedRounds(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, bob, frozen := startTradePair(t, h, "union_room")
	alice.pairSecondDevice(t, h, "alice-tablet")
	parties := loadTradeFixtureParties(t)
	dir := t.TempDir()
	aliceClient := newCoopClient(t, h, dir, "alice", parties["alice_initial"])
	bobClient := newCoopClient(t, h, dir, "bob", parties["bob_initial"])

	// One submitted party is invisible to everyone, including its
	// owner, until the second party lands.
	ack := mustPutTradeParty(t, h, alice, alice.acct.DeviceToken, frozen.sessionID, "0", nil,
		"0", aliceClient.localSaveSHA, aliceClient.records())
	if ack.PartyRevision != "1" || ack.Phase != "party_setup" {
		t.Fatalf("first party ack = %+v, want revision 1 in party_setup", ack)
	}
	// Exact replay does not advance the revision.
	ackReplay := mustPutTradeParty(t, h, alice, alice.acct.DeviceToken, frozen.sessionID, "0", nil,
		"0", aliceClient.localSaveSHA, aliceClient.records())
	if ackReplay.PartyRevision != "1" {
		t.Fatalf("replayed party revision = %q, want 1 unchanged", ackReplay.PartyRevision)
	}
	for name, tc := range map[string]struct {
		token string
		seat  int
	}{
		"peer before own submission": {bob.acct.DeviceToken, 0},
		"own before peer submission": {alice.acct.DeviceToken, 0},
		"bob own before submission":  {bob.acct.DeviceToken, 1},
	} {
		status, data, _ := getTradeParty(t, h, tc.token, frozen.sessionID, tc.seat)
		expectStatus(t, name, status, http.StatusConflict, data)
		assertErrorCode(t, name, data, status, "parties_pending")
	}
	state := mustTradeState(t, h, alice, frozen.sessionID)
	if state.Phase != "party_setup" || len(state.SubmittedSeats) != 1 || state.SubmittedSeats[0] != 0 {
		t.Fatalf("state with one party = %+v, want party_setup with only seat 0 submitted", state)
	}
	aliceHead := ownLastEventSeq(t, h, alice)
	ack = mustPutTradeParty(t, h, bob, bob.acct.DeviceToken, frozen.sessionID, "0", nil,
		"0", bobClient.localSaveSHA, bobClient.records())
	if ack.PartyRevision != "1" {
		t.Fatalf("bob party revision = %q, want 1", ack.PartyRevision)
	}
	ready := pollEventsUntil(t, h, alice, aliceHead, "trade_parties_ready", 10*time.Second)
	if ev := findEvent(ready, "trade_parties_ready"); ev == nil {
		t.Fatalf("no parties-ready event: %+v", ready.Events)
	}
	state = mustTradeState(t, h, alice, frozen.sessionID)
	if state.Phase != "selecting" || tradeStrValue(state.VisibleRevisions[0]) != "1" || tradeStrValue(state.VisibleRevisions[1]) != "1" ||
		len(state.SubmittedSeats) != 2 {
		t.Fatalf("state with both parties = %+v, want selecting at [1 1]", state)
	}

	// Each side inspects either party; only the owner sees its own
	// checkpoint, and no private peer checkpoint ever crosses.
	bobParty := mustGetTradeParty(t, h, alice.acct.DeviceToken, frozen.sessionID, 1)
	if bobParty.OwnCheckpoint != nil {
		t.Fatalf("peer party leaked a checkpoint: %+v", bobParty.OwnCheckpoint)
	}
	if len(bobParty.Party) != len(bobClient.records()) {
		t.Fatalf("peer party slots = %+v", bobParty.Party)
	}
	for i, slot := range bobParty.Party {
		if slot.Slot != i || slot.MonBase64 != base64Of(bobClient.records()[i]) || slot.SHA256 != tradeSlotSHAHex(bobClient.records()[i]) {
			t.Fatalf("peer slot %d = %+v", i, slot)
		}
	}
	ownParty := mustGetTradeParty(t, h, bob.acct.DeviceToken, frozen.sessionID, 1)
	if ownParty.OwnCheckpoint == nil || ownParty.OwnCheckpoint.PlaythroughID != bob.playthrough ||
		ownParty.OwnCheckpoint.TradeSeq != "0" || ownParty.OwnCheckpoint.LocalSaveSHA256 != bobClient.localSaveSHA {
		t.Fatalf("own checkpoint = %+v", ownParty.OwnCheckpoint)
	}
	for _, body := range [][]byte{mustMarshal(t, bobParty), mustMarshal(t, state)} {
		assertAbsentFromBytes(t, "browse projection", body,
			bob.acct.AccountID, bob.acct.DeviceID, bob.playthrough, bobClient.localSaveSHA, bob.acct.FriendCode)
	}

	// Cursors are absolute-side presentation only: a changed cursor
	// publishes one small event, a repeat publishes none, stale
	// revisions and invalid slots lose, and another device of the
	// same account cannot drive the bound seat.
	bobHead := ownLastEventSeq(t, h, bob)
	mustPutTradeCursor(t, h, alice.acct.DeviceToken, frozen.sessionID, "1", 1, intPtrTrade(1))
	delivered := pollEventsUntil(t, h, bob, bobHead, "trade_cursor", 10*time.Second)
	cursorEvent := findEvent(delivered, "trade_cursor")
	if cursorEvent == nil || cursorEvent.Payload["seat"] != float64(0) || cursorEvent.Payload["side"] != float64(1) || cursorEvent.Payload["slot"] != float64(1) {
		t.Fatalf("cursor event = %+v", cursorEvent)
	}
	bobHead = delivered.NextAfter
	mustPutTradeCursor(t, h, alice.acct.DeviceToken, frozen.sessionID, "1", 1, intPtrTrade(1))
	again := pollEventsOnce(t, h, bob, bobHead, 0)
	if findEvent(again, "trade_cursor") != nil {
		t.Fatalf("unchanged cursor republished: %+v", again.Events)
	}
	status, data := putTradeCursorRaw(t, h, alice.acct.DeviceToken, frozen.sessionID, "9", 1, intPtrTrade(0))
	expectTradeStatusIn(t, "cursor at stale party revision", status, data, 409)
	status, data = putTradeCursorRaw(t, h, alice.acct.DeviceToken, frozen.sessionID, "1", 1, intPtrTrade(99))
	expectTradeStatusIn(t, "cursor at invalid slot", status, data, 400, 409)
	status, data = putTradeCursorRaw(t, h, alice.second.DeviceToken, frozen.sessionID, "1", 1, intPtrTrade(0))
	expectStatus(t, "cursor from an unbound second device", status, http.StatusForbidden, data)
	mustPutTradeCursor(t, h, alice.acct.DeviceToken, frozen.sessionID, "1", 1, nil)
	// A rapid burst is coalesced by the rate bound: refusals are
	// ordinary 429s, never a wedged or erroring browse state.
	saw429 := false
	for i := 0; i < 10; i++ {
		slot := i % len(bobClient.records())
		st, _ := putTradeCursorRaw(t, h, alice.acct.DeviceToken, frozen.sessionID, "1", 1, intPtrTrade(slot))
		if st == http.StatusTooManyRequests {
			saw429 = true
		} else if st != http.StatusNoContent {
			t.Fatalf("burst cursor %d = %d, want 204 or 429", i, st)
		}
	}
	if !saw429 {
		t.Fatal("cursor burst never hit the coalescing rate bound")
	}

	// Round one is declined: both offers, then an abort. Heads stay
	// put, the same session lives on, and no new round may start
	// until both fresh parties settle the aborted round.
	first := uuidpkg.New().String()
	_, summary := mustCreateTrade(t, h, alice, frozen, first)
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, first, "0", "1", 0, aliceClient.records()[0])
	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, first, summary.Revision, "1", 0, bobClient.records()[0])
	status, data, summary = abortTradeRaw(t, h, bob.acct.DeviceToken, first)
	expectStatus(t, "decline round one", status, http.StatusOK, data)
	if summary.State != "aborted" || tradeStrValue(summary.TerminalReason) != "user_cancel" {
		t.Fatalf("declined round = %+v", summary)
	}
	assertTradeHeads(t, h, alice, bob, 0, 0, nil, nil)
	aliceClient.applyAborted(t)
	bobClient.applyAborted(t)
	aliceClient.refreshParty(t, h, alice, frozen, "1", first)
	state = mustTradeState(t, h, alice, frozen.sessionID)
	if state.Phase != "settling" || len(state.StagedSeats) != 1 || state.StagedSeats[0] != 0 {
		t.Fatalf("state with one refresh = %+v, want settling staged excluding bob", state)
	}
	stillOld := mustGetTradeParty(t, h, bob.acct.DeviceToken, frozen.sessionID, 0)
	if stillOld.PartyRevision != "1" {
		t.Fatalf("staged party leaked early at revision %q, want old visible 1", stillOld.PartyRevision)
	}
	nextID := uuidpkg.New().String()
	body, _ := json.Marshal(map[string]string{"trade_id": nextID, "contract_id": frozen.contractID, "revision": frozen.revision})
	status, data = tradeDo(t, h, http.MethodPost, "/v1/sessions/"+frozen.sessionID+"/trades", body,
		mutationHeaders(alice.acct.DeviceToken, h.epoch, nextID))
	expectStatus(t, "round start before the refresh barrier", status, http.StatusConflict, data)
	bobClient.refreshParty(t, h, bob, frozen, "1", first)
	state = mustTradeState(t, h, alice, frozen.sessionID)
	if state.Phase != "selecting" || tradeStrValue(state.VisibleRevisions[0]) != "2" || tradeStrValue(state.VisibleRevisions[1]) != "2" {
		t.Fatalf("state after abort settlement = %+v, want selecting at [2 2]", state)
	}
	for _, cursor := range state.Cursors {
		if cursor != nil {
			t.Fatalf("cursor survived a fresh party revision: %+v", cursor)
		}
	}
	// The session event stream narrates the barrier without blobs.
	aliceHead = ownLastEventSeq(t, h, alice)
	_ = aliceHead

	// Round two commits. Alice applies and refreshes first; bob
	// still sees the old visible party and cannot start round
	// three until his own refresh lands.
	second := commitPreparedRound(t, h, alice, bob, frozen, aliceClient, bobClient, 1, 0, "bob-alpha", "alice-beta")
	assertTradeHeads(t, h, alice, bob, 1, 1, nil, nil)
	aliceClient.refreshParty(t, h, alice, frozen, "2", second.TradeID)
	stillOld = mustGetTradeParty(t, h, bob.acct.DeviceToken, frozen.sessionID, 0)
	if stillOld.PartyRevision != "2" {
		t.Fatalf("one-sided refresh exposed revision %q, want old visible 2", stillOld.PartyRevision)
	}
	thirdID := uuidpkg.New().String()
	body, _ = json.Marshal(map[string]string{"trade_id": thirdID, "contract_id": frozen.contractID, "revision": frozen.revision})
	status, data = tradeDo(t, h, http.MethodPost, "/v1/sessions/"+frozen.sessionID+"/trades", body,
		mutationHeaders(bob.acct.DeviceToken, h.epoch, thirdID))
	expectStatus(t, "round start with one refresh outstanding", status, http.StatusConflict, data)
	bobClient.refreshParty(t, h, bob, frozen, "2", second.TradeID)
	refreshed := mustGetTradeParty(t, h, alice.acct.DeviceToken, frozen.sessionID, 1)
	if refreshed.PartyRevision != "3" || len(refreshed.Party) != 2 || refreshed.Party[0].SHA256 != tradeSlotSHAHex(bobClient.records()[0]) {
		t.Fatalf("refreshed bob party = %+v", refreshed)
	}

	// Round three commits with an evolved incoming record on
	// Alice's side, represented purely by her refreshed bytes.
	third := commitPreparedRound(t, h, alice, bob, frozen, aliceClient, bobClient, 1, 0, "bob-beta-evolved", "alice-beta-evolved")
	if third.TradeID == second.TradeID || third.TradeID == first {
		t.Fatalf("rounds reused an identity: %q", third.TradeID)
	}
	assertTradeHeads(t, h, alice, bob, 2, 2, nil, nil)
	mustRefreshBoth(t, h, alice, bob, frozen, aliceClient, bobClient, "3", "3", third.TradeID)
	evolved := mustGetTradeParty(t, h, bob.acct.DeviceToken, frozen.sessionID, 0)
	if evolved.PartyRevision != "4" || len(evolved.Party) != 3 ||
		evolved.Party[1].SHA256 != tradeSlotSHAHex(tradeRecord("bob-beta-evolved")) {
		t.Fatalf("evolved alice party = %+v", evolved)
	}

	// History pages by resulting sequence and names the live head.
	status, data = tradeDo(t, h, http.MethodGet, "/v1/playthroughs/"+alice.playthrough+"/trades?after=0&limit=1",
		nil, readHeaders(alice.acct.DeviceToken))
	expectStatus(t, "history first page", status, http.StatusOK, data)
	var page tradeHistoryView
	decodeInto(t, data, &page)
	if len(page.Trades) != 1 || page.Trades[0].TradeID != second.TradeID || page.CurrentTradeSeq != "2" || page.ActiveTradeID != nil {
		t.Fatalf("history first page = %+v", page)
	}
	if page.Trades[0].OwnCheckpoint == nil || tradeStrValue(page.Trades[0].OwnCheckpoint.ResultingTradeSeq) != "1" {
		t.Fatalf("history checkpoint = %+v", page.Trades[0].OwnCheckpoint)
	}
	if page.NextAfter == nil || *page.NextAfter != "1" {
		t.Fatalf("history next_after = %v, want 1", page.NextAfter)
	}
	status, data = tradeDo(t, h, http.MethodGet, "/v1/playthroughs/"+alice.playthrough+"/trades?after=1&limit=50",
		nil, readHeaders(alice.acct.DeviceToken))
	expectStatus(t, "history second page", status, http.StatusOK, data)
	decodeInto(t, data, &page)
	if len(page.Trades) != 1 || page.Trades[0].TradeID != third.TradeID || page.NextAfter != nil {
		t.Fatalf("history second page = %+v", page)
	}
	for _, bad := range []string{"after=-1", "after=01", "limit=0", "limit=51", "limit=abc"} {
		st, d := tradeDo(t, h, http.MethodGet, "/v1/playthroughs/"+alice.playthrough+"/trades?"+bad, nil, readHeaders(alice.acct.DeviceToken))
		expectStatus(t, "history bad query "+bad, st, http.StatusBadRequest, d)
	}

	// The activity closes independently of its committed rounds;
	// presences return to the facility and outcomes stay readable.
	status, data = deleteSession(t, h, alice, frozen.sessionID)
	expectStatus(t, "close settled trade session", status, http.StatusNoContent, data)
	for _, p := range []*onlinePlayer{alice, bob} {
		own := mustOwnPresence(t, h, p.acct.DeviceToken)
		if own.Presence == nil || own.Presence.SessionID != nil || own.Presence.Facility != "union_room" {
			t.Fatalf("presence after session close = %+v", own.Presence)
		}
	}
	outcome := mustTradeOutcome(t, h, alice.acct.DeviceToken, third.TradeID)
	if outcome.State != "committed" {
		t.Fatalf("outcome after session close = %+v, want committed retained", outcome)
	}
}

func base64Of(record []byte) string {
	return base64.StdEncoding.EncodeToString(record)
}

func TestTradeBrowseWiFiVisibilityAndNonTradeRejection(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, bob, frozen, aliceClient, bobClient := startTradeClients(t, h, "wifi_club")
	_ = aliceClient
	party := mustGetTradeParty(t, h, bob.acct.DeviceToken, frozen.sessionID, 0)
	if party.PartyRevision != "1" || len(party.Party) != 3 {
		t.Fatalf("wifi peer party = %+v", party)
	}
	assertAbsentFromBytes(t, "wifi peer party", mustMarshal(t, party),
		alice.acct.AccountID, alice.acct.DeviceID, alice.playthrough, aliceClient.localSaveSHA)
	mustPutTradeCursor(t, h, bob.acct.DeviceToken, frozen.sessionID, "1", 0, intPtrTrade(0))
	// A browse-only session closes cleanly and frees both members.
	status, data := deleteSession(t, h, bob, frozen.sessionID)
	expectStatus(t, "close browse-only wifi session", status, http.StatusNoContent, data)
	for _, p := range []*onlinePlayer{alice, bob} {
		own := mustOwnPresence(t, h, p.acct.DeviceToken)
		if own.Presence == nil || own.Presence.SessionID != nil || own.Presence.Facility != "wifi_club" {
			t.Fatalf("wifi presence after close = %+v", own.Presence)
		}
	}
	_ = bobClient

	// A battle session owns no browse state at all.
	battleAlice := newOnlinePlayer(t, h, "BattleAlice", "battle-alice-phone", "Bally")
	battleBob := newOnlinePlayer(t, h, "BattleBob", "battle-bob-phone", "Bobby")
	mustJoinPresence(t, h, battleAlice, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, battleBob, "union_room", defaultBattleAdvertisement())
	battle := startFrozenPair(t, h, battleAlice, battleBob, "union_room", "battle", "single", "private")
	status, data = putTradePartyRaw(t, h, battleAlice.acct.DeviceToken, battle.sessionID,
		tradePartyBody("0", nil, "0", aliceClient.localSaveSHA, aliceClient.records()))
	expectTradeStatusIn(t, "party put into a battle session", status, data, 400, 404, 409)
	status, data = tradeDo(t, h, http.MethodGet, "/v1/sessions/"+battle.sessionID+"/trade", nil, readHeaders(battleAlice.acct.DeviceToken))
	expectTradeStatusIn(t, "browse state of a battle session", status, data, 400, 404, 409)
}

func FuzzTradePartyEnvelope(f *testing.F) {
	record := tradeRecord("seed")
	seed := tradePartyBody("0", nil, "0", strings.Repeat("a", 64), [][]byte{record})
	f.Add(string(seed))
	f.Add(`{"expected_party_revision":"0"}`)
	f.Add(`{}`)
	f.Fuzz(func(t *testing.T, input string) {
		var req tradePartyRequestWire
		if err := decodeJSONBytes([]byte(input), &req); err != nil {
			return
		}
		parsed, err := validateTradePartyRequest(req)
		if err != nil {
			return
		}
		if len(parsed.records) < 1 || len(parsed.records) > 6 {
			t.Fatalf("accepted party escaped its record bound: %d", len(parsed.records))
		}
		for _, rec := range parsed.records {
			if len(rec.blob) == 0 || len(rec.blob) > maxTradeRecordBytes {
				t.Fatalf("accepted record escaped its byte bound: %d", len(rec.blob))
			}
			if _, err := validateCapabilitySet(rec.requiredCapabilities, maxRecordCapabilities); err != nil {
				t.Fatalf("accepted record requirements escaped their bound: %v", err)
			}
			canonical, err := json.Marshal(rec.requiredCapabilities)
			if err != nil || rec.requiredCapabilities == nil || len(canonical) > 3169 {
				t.Fatalf("accepted record requirements escaped their byte bound: %d", len(canonical))
			}
		}
	})
}

// TestTradePartySlotRequirementShapes pins the per-slot sidecar
// grammar at the envelope boundary: the list is required, sorted,
// distinct, at most 32 entries, and never contains the implicit
// base label; an unknown label is admitted as a claim.
func TestTradePartySlotRequirementShapes(t *testing.T) {
	record := tradeRecord("shape-seed")
	validBody := func() map[string]any {
		body := tradePartyBody("0", nil, "0", strings.Repeat("a", 64), [][]byte{record})
		var obj map[string]any
		decodeInto(t, body, &obj)
		return obj
	}
	setCaps := func(obj map[string]any, value any) {
		slots := obj["party"].([]any)
		slots[0].(map[string]any)["required_capabilities"] = value
	}
	tooMany := make([]string, 33)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("cap%02d.gen@1", i)
	}
	cases := []struct {
		name   string
		mutate func(obj map[string]any)
	}{
		{"missing list", func(obj map[string]any) {
			delete(obj["party"].([]any)[0].(map[string]any), "required_capabilities")
		}},
		{"null list", func(obj map[string]any) { setCaps(obj, nil) }},
		{"unsorted list", func(obj map[string]any) {
			setCaps(obj, []string{"species.gen9@1", "species.gen5@1"})
		}},
		{"duplicate entry", func(obj map[string]any) {
			setCaps(obj, []string{"species.gen5@1", "species.gen5@1"})
		}},
		{"too many entries", func(obj map[string]any) { setCaps(obj, tooMany) }},
		{"implicit base member", func(obj map[string]any) { setCaps(obj, []string{"gen4"}) }},
		{"invalid identifier", func(obj map[string]any) { setCaps(obj, []string{"bad cap"}) }},
		{"non-string entry", func(obj map[string]any) { setCaps(obj, []any{7}) }},
	}
	for _, tc := range cases {
		obj := validBody()
		tc.mutate(obj)
		encoded, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		var req tradePartyRequestWire
		if err := decodeJSONBytes(encoded, &req); err != nil {
			continue // strict decode itself refused the shape
		}
		if _, err := validateTradePartyRequest(req); err == nil {
			t.Errorf("%s: accepted, want refusal", tc.name)
		} else if apiErr, ok := err.(*apiError); ok && apiErr.Status != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", tc.name, apiErr.Status)
		}
	}
	// An unknown vocabulary label is a valid claim: publishing a
	// party is never gated on negotiated capabilities.
	obj := validBody()
	setCaps(obj, []string{"unknown.modpack@9"})
	encoded, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	var req tradePartyRequestWire
	if err := decodeJSONBytes(encoded, &req); err != nil {
		t.Fatalf("unknown-label party decode: %v", err)
	}
	parsed, err := validateTradePartyRequest(req)
	if err != nil {
		t.Fatalf("unknown-label party refused: %v", err)
	}
	if len(parsed.records) != 1 || len(parsed.records[0].requiredCapabilities) != 1 ||
		parsed.records[0].requiredCapabilities[0] != "unknown.modpack@9" {
		t.Fatalf("parsed requirements = %+v", parsed.records)
	}
}

// Qualified-record party fixtures for the direct-trade acceptance
// flow below. Bodies are built as raw JSON maps so the slot shape
// (including the per-record requirement list) is exercised exactly
// as a client sends it.
type qualifiedTradeSlotSpec struct {
	record   []byte
	required []string
}

func qualifiedCapsList(required []string) []string {
	out := make([]string, len(required))
	copy(out, required)
	return out
}

func qualifiedTradePartyBody(expectedRevision string, settledTradeID *string, tradeSeq, localSaveSHA string, slots []qualifiedTradeSlotSpec) []byte {
	wireSlots := make([]map[string]any, len(slots))
	for i, slot := range slots {
		wireSlots[i] = map[string]any{
			"slot":                  i,
			"mon_base64":            base64Of(slot.record),
			"sha256":                tradeSlotSHAHex(slot.record),
			"required_capabilities": qualifiedCapsList(slot.required),
		}
	}
	body, err := json.Marshal(map[string]any{
		"expected_party_revision": expectedRevision,
		"settled_trade_id":        settledTradeID,
		"trade_seq":               tradeSeq,
		"local_save_sha256":       localSaveSHA,
		"mon_schema":              "gen4-mon-v2",
		"party":                   wireSlots,
	})
	if err != nil {
		panic(err)
	}
	return body
}

func putQualifiedTradePartyRaw(t *testing.T, h *svcHandle, token, sessionID string, body []byte) (int, []byte) {
	t.Helper()
	status, data := tradeDo(t, h, http.MethodPut, "/v1/sessions/"+sessionID+"/trade/party", body,
		mutationHeaders(token, h.epoch, randomKey(t)))
	return status, data
}

func assertRawCapsList(t *testing.T, what string, value any, want []string) {
	t.Helper()
	items, ok := value.([]any)
	if !ok {
		t.Fatalf("%s = %v (%T), want the capability array %v", what, value, value, want)
	}
	got := make([]string, 0, len(items))
	for _, item := range items {
		text, isText := item.(string)
		if !isText {
			t.Fatalf("%s holds a non-string capability: %v", what, items)
		}
		got = append(got, text)
	}
	if len(got) != len(want) {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s = %v, want %v", what, got, want)
		}
	}
}

func rawTradePartySlots(t *testing.T, h *svcHandle, token, sessionID string, seat int) (map[string]any, []map[string]any) {
	t.Helper()
	status, data := tradeDo(t, h, http.MethodGet,
		fmt.Sprintf("/v1/sessions/%s/trade/parties/%d", sessionID, seat), nil, readHeaders(token))
	expectStatus(t, "read qualified trade party", status, http.StatusOK, data)
	obj := giftDecodeObject(t, data)
	rawSlots, ok := obj["party"].([]any)
	if !ok {
		t.Fatalf("party read carries no slot array: %s", data)
	}
	slots := make([]map[string]any, 0, len(rawSlots))
	for _, raw := range rawSlots {
		slot, isMap := raw.(map[string]any)
		if !isMap {
			t.Fatalf("party slot is not an object: %v", raw)
		}
		slots = append(slots, slot)
	}
	return obj, slots
}

func TestTradePartyQualifiedRecordRequirements(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "QualAlice", "qual-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "QualBob", "qual-bob-phone", "Bobby")
	// Both players actively advertise only the Gen5 vocabulary (on
	// top of the implicit base contracts), so Gen9 requirements are
	// outside the negotiated common set.
	advertisement := map[string]any{
		"engine":            nil,
		"capabilities":      map[string]string{"voice": "supported", "hardcore": "active", "species.gen5@1": "active"},
		"accepted_rulesets": []string{"gen4-trade-v1"},
	}
	mustJoinPresence(t, h, alice, "union_room", advertisement)
	mustJoinPresence(t, h, bob, "union_room", advertisement)
	frozen := startFrozenPair(t, h, alice, bob, "union_room", "trade", "trade", "private")

	aliceBase := tradeRecord("qualified-alice-base")
	aliceGen5 := tradeRecord("qualified-alice-gen5")
	aliceGen9 := tradeRecord("qualified-alice-gen9")
	bobBase := tradeRecord("qualified-bob-base")
	bobGen5 := tradeRecord("qualified-bob-gen5")
	aliceSlots := []qualifiedTradeSlotSpec{
		{record: aliceBase, required: nil},
		{record: aliceGen5, required: []string{"species.gen5@1"}},
		{record: aliceGen9, required: []string{"species.gen9@1"}},
	}
	bobSlots := []qualifiedTradeSlotSpec{
		{record: bobBase, required: nil},
		{record: bobGen5, required: []string{"species.gen5@1"}},
	}
	aliceSaveSHA := sha256Hex([]byte("qualified-alice-save"))
	bobSaveSHA := sha256Hex([]byte("qualified-bob-save"))

	// The party carrying an unrelated unsupported record still
	// publishes: only a selected offer is checked against the
	// negotiated set.
	aliceBody := qualifiedTradePartyBody("0", nil, "0", aliceSaveSHA, aliceSlots)
	status, data := putQualifiedTradePartyRaw(t, h, alice.acct.DeviceToken, frozen.sessionID, aliceBody)
	expectStatus(t, "publish party with an unsupported slot", status, http.StatusOK, data)
	var ack tradePartyAck
	decodeInto(t, data, &ack)
	if ack.PartyRevision != "1" {
		t.Fatalf("alice party revision = %q, want 1", ack.PartyRevision)
	}
	bobBody := qualifiedTradePartyBody("0", nil, "0", bobSaveSHA, bobSlots)
	status, data = putQualifiedTradePartyRaw(t, h, bob.acct.DeviceToken, frozen.sessionID, bobBody)
	expectStatus(t, "publish peer qualified party", status, http.StatusOK, data)
	decodeInto(t, data, &ack)
	if ack.PartyRevision != "1" {
		t.Fatalf("bob party revision = %q, want 1", ack.PartyRevision)
	}

	// Exact replay keeps the revision; changing only one record's
	// requirement list is a different snapshot and conflicts.
	status, data = putQualifiedTradePartyRaw(t, h, alice.acct.DeviceToken, frozen.sessionID, aliceBody)
	expectStatus(t, "exact qualified party replay", status, http.StatusOK, data)
	decodeInto(t, data, &ack)
	if ack.PartyRevision != "1" {
		t.Fatalf("replayed party revision = %q, want 1 unchanged", ack.PartyRevision)
	}
	changedSlots := []qualifiedTradeSlotSpec{
		{record: aliceBase, required: nil},
		{record: aliceGen5, required: nil},
		{record: aliceGen9, required: []string{"species.gen9@1"}},
	}
	status, data = putQualifiedTradePartyRaw(t, h, alice.acct.DeviceToken, frozen.sessionID,
		qualifiedTradePartyBody("0", nil, "0", aliceSaveSHA, changedSlots))
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "party_conflict" {
		t.Fatalf("sidecar-only party change = %d (%s), want 409 party_conflict", status, data)
	}

	// The peer can inspect every slot, including the unsupported
	// one, with its requirement list intact.
	partyObj, slots := rawTradePartySlots(t, h, bob.acct.DeviceToken, frozen.sessionID, 0)
	if got := gtsShallowStr(partyObj, "mon_schema"); got != "gen4-mon-v2" {
		t.Fatalf("party mon_schema = %q, want gen4-mon-v2", got)
	}
	if len(slots) != 3 {
		t.Fatalf("peer party slots = %d, want 3", len(slots))
	}
	assertRawCapsList(t, "slot 0 required_capabilities", slots[0]["required_capabilities"], []string{})
	assertRawCapsList(t, "slot 1 required_capabilities", slots[1]["required_capabilities"], []string{"species.gen5@1"})
	assertRawCapsList(t, "slot 2 required_capabilities", slots[2]["required_capabilities"], []string{"species.gen9@1"})
	for i, record := range [][]byte{aliceBase, aliceGen5, aliceGen9} {
		if got := gtsShallowStr(slots[i], "mon_base64"); got != base64Of(record) {
			t.Fatalf("slot %d bytes changed in the party read", i)
		}
	}

	tradeID := uuidpkg.New().String()
	_, summary := mustCreateTrade(t, h, alice, frozen, tradeID)
	if summary.Revision != "0" {
		t.Fatalf("created trade revision = %q, want 0", summary.Revision)
	}
	// Selecting the unsupported record is refused without moving
	// the trade revision or either playthrough head.
	status, data, _ = offerTradeRaw(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 2, tradeSlotSHAHex(aliceGen9))
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "content_capability_incompatible" {
		t.Fatalf("offer of unsupported record = %d (%s), want 409 content_capability_incompatible", status, data)
	}
	status, data = tradeDo(t, h, http.MethodGet, "/v1/trades/"+tradeID, nil, readHeaders(alice.acct.DeviceToken))
	expectStatus(t, "read trade after refused offer", status, http.StatusOK, data)
	refusedObj := giftDecodeObject(t, data)
	if got := gtsShallowStr(refusedObj, "revision"); got != "0" {
		t.Fatalf("trade revision after refused offer = %q, want unchanged 0", got)
	}
	if offers, ok := refusedObj["offers"].([]any); !ok || len(offers) != 0 {
		t.Fatalf("refused offer was recorded: %v", refusedObj["offers"])
	}
	if seq, _ := tradeHeadOf(t, h, alice.acct.AccountID, alice.playthrough); seq != 0 {
		t.Fatalf("alice head after refused offer = %d, want 0", seq)
	}
	if seq, _ := tradeHeadOf(t, h, bob.acct.AccountID, bob.playthrough); seq != 0 {
		t.Fatalf("bob head after refused offer = %d, want 0", seq)
	}

	// The compatible Gen5 record offers cleanly and its summary
	// carries the frozen requirement list.
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 1, aliceGen5)
	status, data = tradeDo(t, h, http.MethodGet, "/v1/trades/"+tradeID, nil, readHeaders(alice.acct.DeviceToken))
	expectStatus(t, "read trade after compatible offer", status, http.StatusOK, data)
	offerObj := giftDecodeObject(t, data)
	offerList, ok := offerObj["offers"].([]any)
	if !ok || len(offerList) != 1 {
		t.Fatalf("compatible offer summary offers = %v, want one offer", offerObj["offers"])
	}
	firstOffer, isMap := offerList[0].(map[string]any)
	if !isMap {
		t.Fatalf("summary offer is not an object: %v", offerList[0])
	}
	if got := gtsShallowStr(firstOffer, "mon_schema"); got != "gen4-mon-v2" {
		t.Fatalf("summary offer mon_schema = %q, want gen4-mon-v2", got)
	}
	assertRawCapsList(t, "summary offer required_capabilities", firstOffer["required_capabilities"], []string{"species.gen5@1"})

	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, "1", 0, bobBase)
	if summary.State != "prepared" || summary.ManifestSHA256 == nil {
		t.Fatalf("round not prepared: %+v", summary)
	}
	manifest := decodeTradeManifest(t, summary)
	if got := gtsShallowStr(manifest, "format"); got != "portemon-trade-manifest-v2" {
		t.Fatalf("manifest format = %q, want portemon-trade-manifest-v2", got)
	}
	manifestOffers, ok := manifest["offers"].([]any)
	if !ok || len(manifestOffers) != 2 {
		t.Fatalf("manifest offers = %v, want two offers", manifest["offers"])
	}
	manifestFirst, isMap := manifestOffers[0].(map[string]any)
	if !isMap {
		t.Fatalf("manifest offer is not an object: %v", manifestOffers[0])
	}
	assertRawCapsList(t, "manifest alice required_capabilities", manifestFirst["required_capabilities"], []string{"species.gen5@1"})
	manifestSecond, isMap := manifestOffers[1].(map[string]any)
	if !isMap {
		t.Fatalf("manifest offer is not an object: %v", manifestOffers[1])
	}
	assertRawCapsList(t, "manifest bob required_capabilities", manifestSecond["required_capabilities"], []string{})
	manifestSHA := *summary.ManifestSHA256

	status, data, summary = confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, summary.Revision, manifestSHA)
	expectStatus(t, "first qualified confirm", status, http.StatusOK, data)
	status, data, summary = confirmTradeRaw(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, manifestSHA)
	expectStatus(t, "second qualified confirm", status, http.StatusOK, data)
	if summary.State != "committed" {
		t.Fatalf("qualified round outcome = %q, want committed", summary.State)
	}
	assertTradeHeads(t, h, alice, bob, 1, 1, nil, nil)

	// The committed decision, manifest bytes, and requirement lists
	// survive a restart byte-for-byte at the same heads.
	h = h.restartSvc(t)
	outcome := mustTradeOutcome(t, h, alice.acct.DeviceToken, tradeID)
	if outcome.State != "committed" || outcome.ManifestSHA256 == nil || *outcome.ManifestSHA256 != manifestSHA {
		t.Fatalf("outcome after restart = %+v, want committed at %q", outcome, manifestSHA)
	}
	manifest = decodeTradeManifest(t, outcome)
	manifestOffers, ok = manifest["offers"].([]any)
	if !ok || len(manifestOffers) != 2 {
		t.Fatalf("manifest after restart offers = %v, want two offers", manifest["offers"])
	}
	manifestFirst, isMap = manifestOffers[0].(map[string]any)
	if !isMap {
		t.Fatalf("manifest offer after restart is not an object: %v", manifestOffers[0])
	}
	assertRawCapsList(t, "manifest after restart alice required_capabilities", manifestFirst["required_capabilities"], []string{"species.gen5@1"})
	assertTradeHeads(t, h, alice, bob, 1, 1, nil, nil)
}
