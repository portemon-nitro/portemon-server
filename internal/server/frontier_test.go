package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// Shared plumbing for cooperative Frontier scenarios: two bound
// players recruit through the public facility or the mutual-friend
// club, freeze one contract, then run a boot-scoped challenge over
// the existing battle relay. Challenge payloads are synthetic
// opaque fixtures; the server only ever compares digests and
// relays sealed bytes.

type frontierNextView struct {
	Kind             string `json:"kind"`
	BatchID          string `json:"batch_id"`
	Stage            string `json:"stage"`
	RequiredSlots    []int  `json:"required_slots"`
	ChoiceSchema     string `json:"choice_schema"`
	DescriptorSHA256 string `json:"descriptor_sha256"`
	BattleID         string `json:"battle_id"`
	BattleIndex      string `json:"battle_index"`
	Result           string `json:"result"`
}

type frontierSnapshotView struct {
	ChallengeID      string            `json:"challenge_id"`
	SessionID        string            `json:"session_id"`
	ContractID       string            `json:"contract_id"`
	Format           string            `json:"format"`
	Phase            string            `json:"phase"`
	Barrier          string            `json:"barrier"`
	Seed             any               `json:"seed"`
	AgreedNext       *frontierNextView `json:"agreed_next"`
	SubmittedSlots   []int             `json:"submitted_slots"`
	BattleCount      string            `json:"battle_count"`
	ActiveBattleID   *string           `json:"active_battle_id"`
	LastBattleResult any               `json:"last_battle_result"`
	Result           any               `json:"result"`
}

func frontierChoiceSchema() string { return "gen4-frontier-choice-v1" }

// frontierDecisionDigest is the canonical commitment over a
// decision descriptor without its hash member: sorted keys, no
// whitespace, the same quoting rules as the battle relay.
func frontierDecisionDigest(batchID, stage string, required []int) string {
	slots := make([]string, len(required))
	for i, seat := range required {
		slots[i] = strconv.Itoa(seat)
	}
	canonical := fmt.Sprintf(`{"batch_id":%q,"choice_schema":%q,"kind":"decision","required_slots":[%s],"stage":%q}`,
		batchID, frontierChoiceSchema(), strings.Join(slots, ","), stage)
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

func frontierDecisionNext(batchID, stage string, required []int) map[string]any {
	return map[string]any{
		"kind":              "decision",
		"batch_id":          batchID,
		"stage":             stage,
		"required_slots":    required,
		"choice_schema":     frontierChoiceSchema(),
		"descriptor_sha256": frontierDecisionDigest(batchID, stage, required),
	}
}

func frontierBattleDigest(battleID, index string) string {
	canonical := fmt.Sprintf(`{"battle_id":%q,"battle_index":%q,"kind":"battle"}`, battleID, index)
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

func frontierBattleNext(battleID, index string) map[string]any {
	return map[string]any{
		"kind":              "battle",
		"battle_id":         battleID,
		"battle_index":      index,
		"descriptor_sha256": frontierBattleDigest(battleID, index),
	}
}

func frontierEndedDigest(result string) string {
	canonical := fmt.Sprintf(`{"kind":"ended","result":%q}`, result)
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

func frontierEndedNext(result string) map[string]any {
	return map[string]any{
		"kind":              "ended",
		"result":            result,
		"descriptor_sha256": frontierEndedDigest(result),
	}
}

type frontierDescriptorFixture struct {
	BatchID          string `json:"batch_id"`
	Stage            string `json:"stage"`
	RequiredSlots    []int  `json:"required_slots"`
	ChoiceSchema     string `json:"choice_schema"`
	DescriptorSHA256 string `json:"descriptor_sha256"`
}

// loadFrontierDescriptor returns one pinned decision descriptor
// from the fixture file, first re-deriving its digest with the
// canonical rules so the fixture cannot drift from them.
func loadFrontierDescriptor(t *testing.T, name string) map[string]any {
	t.Helper()
	data, err := os.ReadFile("testdata/protocol/frontier/descriptors.json") // #nosec G304 -- synthetic in-repo fixture
	if err != nil {
		t.Fatal(err)
	}
	var fixtures map[string]frontierDescriptorFixture
	decodeInto(t, data, &fixtures)
	fixture, ok := fixtures[name]
	if !ok {
		t.Fatalf("frontier descriptor fixture %q missing", name)
	}
	if fixture.ChoiceSchema != frontierChoiceSchema() {
		t.Fatalf("fixture %q choice_schema = %q", name, fixture.ChoiceSchema)
	}
	if got := frontierDecisionDigest(fixture.BatchID, fixture.Stage, fixture.RequiredSlots); got != fixture.DescriptorSHA256 {
		t.Fatalf("fixture %q digest = %s, canonical digest = %s", name, fixture.DescriptorSHA256, got)
	}
	return map[string]any{
		"kind":              "decision",
		"batch_id":          fixture.BatchID,
		"stage":             fixture.Stage,
		"required_slots":    fixture.RequiredSlots,
		"choice_schema":     fixture.ChoiceSchema,
		"descriptor_sha256": fixture.DescriptorSHA256,
	}
}

func frontierAdvertisement(format string) map[string]any {
	return battleAdvertisementMap("synthetic-engine", "1", "frontier-"+format)
}

func frontierTopology() []contractParticipantView {
	return []contractParticipantView{
		{Seat: 0, Side: sidePtr(0), Battlers: []int{0}},
		{Seat: 1, Side: sidePtr(0), Battlers: []int{2}},
	}
}

// startFrontierPair recruits through the public group flow in the
// leader's facility and freezes a cooperative contract: two human
// seats on side 0 in lanes 0 and 2, no network seat for the NPC
// side.
func startFrontierPair(t *testing.T, h *svcHandle, leader, member *onlinePlayer, facility, format string) frozenPair {
	t.Helper()
	ad := frontierAdvertisement(format)
	mustSetAdvertisement(t, h, leader, ad)
	mustSetAdvertisement(t, h, member, ad)
	frozen := startFrozenPublic(t, h, leader, []*onlinePlayer{member}, facility, "frontier", format)
	if frozen.contract.Facility != facility || frozen.contract.Kind != "frontier" || frozen.contract.Format != format {
		t.Fatalf("frontier contract = %+v, want %s frontier %s", frozen.contract, facility, format)
	}
	if frozen.contract.Ruleset != "frontier-"+format {
		t.Fatalf("frontier ruleset = %q, want %q", frozen.contract.Ruleset, "frontier-"+format)
	}
	if frozen.contract.Engine == nil || frozen.contract.Engine.ID != "synthetic-engine" || frozen.contract.Engine.Version != "1" {
		t.Fatalf("frontier engine = %+v, want the agreed synthetic engine", frozen.contract.Engine)
	}
	assertContractTopology(t, frozen.contract, format, frontierTopology())
	return frozen
}

func frontierDo(t *testing.T, h *svcHandle, method, path string, body []byte, p *onlinePlayer) (int, []byte) {
	t.Helper()
	return battleDo(t, h, method, path, body, p.acct.DeviceToken)
}

func frontierStartBody(challengeID string, frozen frozenPair) []byte {
	body, err := json.Marshal(map[string]string{
		"challenge_id": challengeID,
		"contract_id":  frozen.contract.ID,
		"revision":     frozen.contract.Revision,
	})
	if err != nil {
		panic(err)
	}
	return body
}

// frontierStartRaw issues a challenge start with the challenge ID
// doubling as the idempotency key, as the protocol requires.
func frontierStartRaw(t *testing.T, h *svcHandle, p *onlinePlayer, frozen frozenPair, challengeID string) (int, []byte, frontierSnapshotView) {
	t.Helper()
	status, data := battleDoKey(t, h, http.MethodPost, "/v1/sessions/"+frozen.sessionID+"/frontier",
		frontierStartBody(challengeID, frozen), p.acct.DeviceToken, challengeID)
	var view frontierSnapshotView
	if status == http.StatusCreated || status == http.StatusOK {
		decodeInto(t, data, &view)
	}
	return status, data, view
}

func mustFrontierStart(t *testing.T, h *svcHandle, p *onlinePlayer, frozen frozenPair, challengeID string) frontierSnapshotView {
	t.Helper()
	status, data, view := frontierStartRaw(t, h, p, frozen, challengeID)
	expectStatus(t, "start frontier challenge", status, http.StatusCreated, data)
	assertFrontierSnapshotIdentity(t, view, frozen, challengeID)
	return view
}

func assertFrontierSnapshotIdentity(t *testing.T, view frontierSnapshotView, frozen frozenPair, challengeID string) {
	t.Helper()
	if view.ChallengeID != challengeID || view.SessionID != frozen.sessionID || view.ContractID != frozen.contract.ID {
		t.Fatalf("frontier snapshot identity = %+v, want challenge %s session %s contract %s",
			view, challengeID, frozen.sessionID, frozen.contract.ID)
	}
}

func frontierGet(t *testing.T, h *svcHandle, p *onlinePlayer, sessionID string) (int, []byte, frontierSnapshotView) {
	t.Helper()
	status, data := frontierDo(t, h, http.MethodGet, "/v1/sessions/"+sessionID+"/frontier", nil, p)
	var view frontierSnapshotView
	if status == http.StatusOK {
		decodeInto(t, data, &view)
	}
	return status, data, view
}

func mustFrontierGet(t *testing.T, h *svcHandle, p *onlinePlayer, frozen frozenPair, challengeID string) frontierSnapshotView {
	t.Helper()
	status, data, view := frontierGet(t, h, p, frozen.sessionID)
	expectStatus(t, "read frontier snapshot", status, http.StatusOK, data)
	assertFrontierSnapshotIdentity(t, view, frozen, challengeID)
	return view
}

func frontierBoundaryRaw(t *testing.T, h *svcHandle, p *onlinePlayer, sessionID, challengeID, barrier, stateHash, rngCalls string, next map[string]any) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"challenge_id": challengeID,
		"barrier":      barrier,
		"state_sha256": stateHash,
		"rng_calls":    rngCalls,
		"next":         next,
	})
	if err != nil {
		t.Fatal(err)
	}
	return frontierDo(t, h, http.MethodPost, "/v1/sessions/"+sessionID+"/frontier/boundaries", body, p)
}

func frontierChoiceRaw(t *testing.T, h *svcHandle, p *onlinePlayer, sessionID, challengeID, barrier, batchID, choicesBase64, hash string) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]string{
		"challenge_id":   challengeID,
		"barrier":        barrier,
		"batch_id":       batchID,
		"choices_base64": choicesBase64,
		"sha256":         hash,
	})
	if err != nil {
		t.Fatal(err)
	}
	return frontierDo(t, h, http.MethodPost, "/v1/sessions/"+sessionID+"/frontier/choices", body, p)
}

func mustFrontierBoundaries(t *testing.T, h *svcHandle, players []*onlinePlayer, frozen frozenPair, challengeID, barrier, stateHash, rngCalls string, next map[string]any) {
	t.Helper()
	// Report in reverse seat order: arrival order must not matter.
	for i := len(players) - 1; i >= 0; i-- {
		status, data := frontierBoundaryRaw(t, h, players[i], frozen.sessionID, challengeID, barrier, stateHash, rngCalls, next)
		expectStatus(t, "report frontier boundary", status, http.StatusOK, data)
	}
}

func mustFrontierChoice(t *testing.T, h *svcHandle, p *onlinePlayer, frozen frozenPair, challengeID, barrier, batchID string, payload []byte) {
	t.Helper()
	b64, hash := battleChoiceParts(payload)
	status, data := frontierChoiceRaw(t, h, p, frozen.sessionID, challengeID, barrier, batchID, b64, hash)
	expectStatus(t, "submit frontier choice", status, http.StatusOK, data)
}

func frontierAbortRaw(t *testing.T, h *svcHandle, p *onlinePlayer, sessionID, challengeID, reason string) (int, []byte, frontierSnapshotView) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"challenge_id": challengeID, "reason": reason})
	if err != nil {
		t.Fatal(err)
	}
	status, data := frontierDo(t, h, http.MethodPost, "/v1/sessions/"+sessionID+"/frontier/abort", body, p)
	var view frontierSnapshotView
	if status == http.StatusOK {
		decodeInto(t, data, &view)
	}
	return status, data, view
}

func countFrontierEvents(t *testing.T, h *svcHandle, p *onlinePlayer, eventType, challengeID string) int {
	t.Helper()
	count := 0
	for _, event := range battleEvents(t, h, p) {
		if event.Type == eventType && event.Payload["challenge_id"] == challengeID {
			count++
		}
	}
	return count
}

func findFrontierEvent(t *testing.T, h *svcHandle, p *onlinePlayer, eventType, challengeID string) *onlineEventView {
	t.Helper()
	for _, event := range battleEvents(t, h, p) {
		if event.Type == eventType && event.Payload["challenge_id"] == challengeID {
			found := event
			return &found
		}
	}
	return nil
}

func assertFrontierPresenceIdle(t *testing.T, h *svcHandle, p *onlinePlayer, facility string) {
	t.Helper()
	own := mustOwnPresence(t, h, p.acct.DeviceToken)
	if own.Presence == nil || own.Presence.SessionID != nil || own.Presence.GroupID != nil || own.Presence.Facility != facility {
		t.Fatalf("presence after frontier close = %+v, want idle %s presence", own.Presence, facility)
	}
}

func assertFrontierSessionClosed(t *testing.T, h *svcHandle, p *onlinePlayer, sessionID string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		status, data, view := getSession(t, h, p, sessionID)
		expectStatus(t, "read frontier session", status, http.StatusOK, data)
		if view.State == "closed" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("frontier session state = %q, want closed (body: %s)", view.State, data)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// frontierResultText renders a terminal result projection without
// assuming whether the snapshot carries it as a bare string or a
// small object.
func frontierResultText(result any) string {
	switch value := result.(type) {
	case nil:
		return ""
	case string:
		return value
	case map[string]any:
		for _, field := range []string{"result", "status", "reason"} {
			if text, ok := value[field].(string); ok && text != "" {
				return text
			}
		}
		encoded, _ := json.Marshal(value)
		return string(encoded)
	default:
		encoded, _ := json.Marshal(value)
		return string(encoded)
	}
}

// frontierPlayChild runs one complete cooperative child battle
// through the existing relay to an agreed end.
func frontierPlayChild(t *testing.T, h *svcHandle, players []*onlinePlayer, frozen frozenPair, battleID string, winner *int, reason string) {
	t.Helper()
	mustBattleCreate(t, h, players[0], frozen, battleID)
	mustBattleSetup(t, h, players[0], battleID, 0)
	mustBattleSetup(t, h, players[1], battleID, 1)
	batch := "frontier-child-" + battleID[:8]
	mustBattleBoundaries(t, h, players, battleID, "0", battleStateHash("frontier-child-"+battleID), "3",
		battleDecisionNext(batch, []int{0, 1}))
	for seat, p := range players {
		marker := fmt.Sprintf("synthetic-frontier-child%d-seat%d-", len(battleID)%97, seat)
		mustBattleChoice(t, h, p, battleID, "0", batch, battlePayload(marker, 512))
	}
	mustBattleBoundaries(t, h, players, battleID, "1", battleStateHash("frontier-child-end-"+battleID), "9",
		battleEndedNext(winner, reason))
	view, _ := mustBattleSnapshot(t, h, players[1], battleID)
	assertBattleResult(t, view, "finished", reason, winner)
}

func frontierDisbandGroup(t *testing.T, h *svcHandle, leader *onlinePlayer, groupID string) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodDelete,
		"/v1/groups/"+groupID+"/members/"+leader.presenceID, nil,
		mutationHeaders(leader.acct.DeviceToken, h.epoch, randomKey(t)))
	expectStatus(t, "disband frontier group", status, http.StatusNoContent, data)
}

// Every cooperative format recruits in both eligible facilities
// with the exact two-human same-side topology; invalid facility,
// kind, format, engine, and non-mutual combinations are refused
// before any contract freezes.
func TestFrontierRecruitmentFormatsAndTopology(t *testing.T) {
	h, accounts := createAccountsBatched(t, startSvc(t, t.TempDir(), nil), [][2]string{
		{"FrontierA", "frontier-a-phone"},
		{"FrontierB", "frontier-b-phone"},
		{"WifiA", "frontier-wifi-a-phone"},
		{"WifiB", "frontier-wifi-b-phone"},
		{"Dave", "frontier-dave-phone"},
		{"Union", "frontier-union-phone"},
		{"Colo", "frontier-colo-phone"},
	})
	player := func(i int, trainer string) *onlinePlayer {
		return &onlinePlayer{acct: accounts[i], playthrough: uuidpkg.New().String(), extraSave: uuidpkg.New().String(), trainer: trainer}
	}
	frontierA, frontierB := player(0, "FAAlpha"), player(1, "FABravo")
	wifiA, wifiB := player(2, "FWAlpha"), player(3, "FWBravo")
	stranger, union, colo := player(4, "Davey"), player(5, "UAlpha"), player(6, "CAlpha")
	registerMutual(t, h, wifiA, wifiB)

	mustJoinPresence(t, h, frontierA, "battle_frontier", defaultBattleAdvertisement())
	mustJoinPresence(t, h, frontierB, "battle_frontier", defaultBattleAdvertisement())
	mustJoinPresence(t, h, wifiA, "wifi_club", defaultBattleAdvertisement())
	mustJoinPresence(t, h, wifiB, "wifi_club", defaultBattleAdvertisement())
	mustJoinPresence(t, h, stranger, "wifi_club", defaultBattleAdvertisement())
	mustJoinPresence(t, h, union, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, colo, "colosseum", defaultBattleAdvertisement())

	formats := []string{"tower", "factory_lv50", "factory_open", "hall", "castle", "arcade"}
	for _, format := range formats {
		frozen := startFrontierPair(t, h, frontierA, frontierB, "battle_frontier", format)
		status, data := deleteSession(t, h, frontierA, frozen.sessionID)
		expectStatus(t, "close battle_frontier session", status, http.StatusNoContent, data)
		assertFrontierPresenceIdle(t, h, frontierA, "battle_frontier")
	}
	for _, format := range formats {
		frozen := startFrontierPair(t, h, wifiA, wifiB, "wifi_club", format)
		status, data := deleteSession(t, h, wifiB, frozen.sessionID)
		expectStatus(t, "close wifi club session", status, http.StatusNoContent, data)
		assertFrontierPresenceIdle(t, h, wifiA, "wifi_club")
	}

	// The public facility lists recruiting frontier groups to
	// same-facility peers with their kind, format, and capacity.
	mustSetAdvertisement(t, h, frontierA, frontierAdvertisement("tower"))
	groupID := createPublicGroup(t, h, frontierA, "battle_frontier", "frontier", "tower")
	status, data, listing := listFacilityGroups(t, h, frontierB, frontierB.presenceID, "")
	expectStatus(t, "battle_frontier group listing", status, http.StatusOK, data)
	found := false
	for _, summary := range listing.Groups {
		if summary.GroupID != groupID {
			continue
		}
		found = true
		if summary.Kind != "frontier" || summary.Format != "tower" || summary.Capacity != 2 || summary.MemberCount != 1 {
			t.Fatalf("listed frontier group = %+v, want frontier tower capacity 2 with one member", summary)
		}
		if summary.Leader.ParticipantID != frontierA.presenceID {
			t.Fatalf("listed frontier leader = %+v", summary.Leader)
		}
	}
	if !found {
		t.Fatalf("public frontier group missing from listing (body: %s)", data)
	}
	assertAbsentFromBytes(t, "battle_frontier listing", data,
		frontierA.acct.AccountID, frontierA.acct.DeviceID, frontierA.playthrough)
	frontierDisbandGroup(t, h, frontierA, groupID)

	// Invalid facility, kind, and format combinations are refused
	// at group creation in every facility.
	invalid := []struct {
		leader *onlinePlayer
		kind   string
		format string
	}{
		{frontierA, "battle", "tower"},
		{frontierA, "trade", "tower"},
		{frontierA, "frontier", "single"},
		{frontierA, "frontier", "multi"},
		{union, "frontier", "tower"},
		{colo, "frontier", "tower"},
		{wifiA, "frontier", "single"},
		{wifiA, "battle", "tower"},
	}
	for _, tc := range invalid {
		status, data, _ := createGroupRaw(t, h, tc.leader, tc.kind, tc.format, "public", nil)
		expectStatus(t, "invalid frontier combination "+tc.kind+"/"+tc.format, status, http.StatusBadRequest, data)
	}

	// Divergent explicit engines never produce a candidate.
	mustSetAdvertisement(t, h, frontierA, battleAdvertisementMap("engine-alpha", "1", "frontier-tower"))
	mustSetAdvertisement(t, h, frontierB, battleAdvertisementMap("engine-beta", "9", "frontier-tower"))
	groupID = createPublicGroup(t, h, frontierA, "battle_frontier", "frontier", "tower")
	reqID := applyToGroup(t, h, frontierB, groupID)
	status, data, accepted := replyToRequest(t, h, frontierA, reqID, true)
	expectStatus(t, "leader accepts divergent applicant", status, http.StatusOK, data)
	if !accepted {
		t.Fatalf("application not accepted: %s", data)
	}
	snapshot := mustGroupSnapshot(t, h, frontierA, groupID)
	if snapshot.Candidate != nil {
		t.Fatalf("divergent engines produced a candidate: %+v", snapshot.Candidate)
	}
	if snapshot.NegotiationError == nil || snapshot.NegotiationError.Code != "negotiation_incompatible" {
		t.Fatalf("divergent engine error = %+v, want negotiation_incompatible", snapshot.NegotiationError)
	}
	frontierDisbandGroup(t, h, frontierA, groupID)

	// A non-mutual Wi-Fi peer cannot see or apply to a club group.
	mustSetAdvertisement(t, h, wifiA, frontierAdvertisement("tower"))
	groupID = createPublicGroup(t, h, wifiA, "wifi_club", "frontier", "tower")
	status, data, listing = listFacilityGroups(t, h, stranger, stranger.presenceID, "")
	expectStatus(t, "stranger wifi listing", status, http.StatusOK, data)
	for _, summary := range listing.Groups {
		if summary.GroupID == groupID {
			t.Fatalf("non-mutual club group leaked to a stranger: %+v", summary)
		}
	}
	status, data, _ = applyRaw(t, h, stranger, groupID)
	expectStatus(t, "non-mutual application", status, http.StatusNotFound, data)
	frontierDisbandGroup(t, h, wifiA, groupID)
}

// A two-human challenge runs sealed facility decisions and two
// successive child battles over one frozen contract: the first
// normal child releases the reservation without closing the
// session, the second still works, and only the agreed end closes
// the challenge exactly once.
func TestFrontierMultiStageChallengeRepeatedBattles(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "frontier-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "frontier-bob-phone", "Bobby")
	carol := newOnlinePlayer(t, h, "Carol", "frontier-carol-phone", "Carly")
	players := []*onlinePlayer{alice, bob}

	mustPutSave(t, h, alice.acct, alice.playthrough, randomKey(t), saveBody(t, "0", "0", []byte("frontier-alice-save")))
	mustPutSave(t, h, bob.acct, bob.playthrough, randomKey(t), saveBody(t, "0", "0", []byte("frontier-bob-save")))
	aliceSave := mustGetSave(t, h, alice.acct.DeviceToken, alice.playthrough, "")
	bobSave := mustGetSave(t, h, bob.acct.DeviceToken, bob.playthrough, "")

	mustJoinPresence(t, h, alice, "battle_frontier", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "battle_frontier", defaultBattleAdvertisement())
	mustJoinPresence(t, h, carol, "battle_frontier", defaultBattleAdvertisement())
	frozen := startFrontierPair(t, h, alice, bob, "battle_frontier", "tower")

	challengeID := uuidpkg.New().String()
	started := mustFrontierStart(t, h, alice, frozen, challengeID)
	if started.Phase != "barrier" || started.Barrier != "0" || started.BattleCount != "0" ||
		started.Format != "tower" || started.AgreedNext != nil || started.ActiveBattleID != nil ||
		len(started.SubmittedSlots) != 0 || started.LastBattleResult != nil || started.Result != nil {
		t.Fatalf("started challenge = %+v, want an unstarted barrier snapshot", started)
	}
	assertSeedIsUint32(t, started.Seed)

	// Both bound members read the same seed; a stranger in the
	// same facility reads and mutates nothing.
	otherView := mustFrontierGet(t, h, bob, frozen, challengeID)
	if otherView.Seed != started.Seed {
		t.Fatalf("member seeds differ: %v vs %v", started.Seed, otherView.Seed)
	}
	status, data, _ := frontierGet(t, h, carol, frozen.sessionID)
	expectStatus(t, "stranger frontier read", status, http.StatusNotFound, data)
	status, data = frontierBoundaryRaw(t, h, carol, frozen.sessionID, challengeID, "0",
		battleStateHash("frontier-stranger"), "0", frontierDecisionNext("stranger-batch", "lobby_party", []int{0}))
	expectStatus(t, "stranger frontier boundary", status, http.StatusNotFound, data)

	// Exact repeats from either member return the same seed;
	// a different challenge ID conflicts and displaces nothing.
	status, data, retry := frontierStartRaw(t, h, alice, frozen, challengeID)
	expectStatus(t, "same-member challenge restart", status, http.StatusOK, data)
	if retry.Seed != started.Seed {
		t.Fatalf("exact restart changed the seed: %v vs %v", retry.Seed, started.Seed)
	}
	status, data, retry = frontierStartRaw(t, h, bob, frozen, challengeID)
	expectStatus(t, "other-member challenge start", status, http.StatusOK, data)
	if retry.Seed != started.Seed {
		t.Fatalf("other-member start changed the seed: %v vs %v", retry.Seed, started.Seed)
	}
	status, data, _ = frontierStartRaw(t, h, alice, frozen, uuidpkg.New().String())
	expectStatus(t, "competing challenge id", status, http.StatusConflict, data)
	view := mustFrontierGet(t, h, alice, frozen, challengeID)
	if view.Seed != started.Seed || view.Barrier != "0" {
		t.Fatalf("competing start disturbed the challenge: %+v", view)
	}
	if count := countFrontierEvents(t, h, alice, "frontier_started", challengeID); count != 1 {
		t.Fatalf("frontier_started events = %d, want exactly 1", count)
	}

	// Barrier 0: Alice reports the pinned tower decision first.
	// No agreed descriptor, pending hash, or choice escapes.
	next0 := loadFrontierDescriptor(t, "tower")
	state0 := battleStateHash("frontier-barrier-0")
	status, data = frontierBoundaryRaw(t, h, alice, frozen.sessionID, challengeID, "0", state0, "4", next0)
	expectStatus(t, "alice frontier barrier 0", status, http.StatusOK, data)
	view = mustFrontierGet(t, h, bob, frozen, challengeID)
	if view.AgreedNext != nil || len(view.SubmittedSlots) != 1 || view.SubmittedSlots[0] != 0 || view.Barrier != "0" {
		t.Fatalf("snapshot after one frontier report = %+v, want unagreed [0] at barrier 0", view)
	}
	_, snapshotData, _ := frontierGet(t, h, bob, frozen.sessionID)
	assertAbsentFromBytes(t, "frontier snapshot with pending report", snapshotData, state0)
	assertAbsentFromBytes(t, "frontier events with pending report", battleEventsBytes(t, h, bob), state0)
	if count := countFrontierEvents(t, h, alice, "frontier_boundary_agreed", challengeID); count != 0 {
		t.Fatalf("frontier_boundary_agreed events before agreement = %d, want 0", count)
	}
	aliceChoice := battlePayload("synthetic-frontier-tower-choice-seat0-", 256)
	aliceB64, aliceHash := battleChoiceParts(aliceChoice)
	status, data = frontierChoiceRaw(t, h, alice, frozen.sessionID, challengeID, "0",
		next0["batch_id"].(string), aliceB64, aliceHash)
	expectStatus(t, "frontier choice before agreement", status, http.StatusConflict, data)

	// An exact report retry is inert; a changed report conflicts;
	// a future barrier is out of order.
	status, data = frontierBoundaryRaw(t, h, alice, frozen.sessionID, challengeID, "0", state0, "4", next0)
	expectStatus(t, "exact frontier boundary retry", status, http.StatusOK, data)
	status, data = frontierBoundaryRaw(t, h, alice, frozen.sessionID, challengeID, "0",
		battleStateHash("frontier-changed"), "4", next0)
	expectStatus(t, "changed frontier report", status, http.StatusConflict, data)
	assertErrorCode(t, "changed frontier report", data, status, "submission_conflict")
	status, data = frontierBoundaryRaw(t, h, alice, frozen.sessionID, challengeID, "9", state0, "4", next0)
	expectStatus(t, "future frontier barrier", status, http.StatusConflict, data)
	assertErrorCode(t, "future frontier barrier", data, status, "boundary_out_of_order")

	status, data = frontierBoundaryRaw(t, h, bob, frozen.sessionID, challengeID, "0", state0, "4", next0)
	expectStatus(t, "bob frontier barrier 0", status, http.StatusOK, data)
	view = mustFrontierGet(t, h, alice, frozen, challengeID)
	if view.AgreedNext == nil || view.AgreedNext.Kind != "decision" || view.AgreedNext.Stage != "tower_opponents" ||
		view.AgreedNext.BatchID != "tower-batch-0" || !sameInts(view.AgreedNext.RequiredSlots, []int{0, 1}) {
		t.Fatalf("agreed frontier decision = %+v", view.AgreedNext)
	}
	if count := countFrontierEvents(t, h, bob, "frontier_boundary_agreed", challengeID); count != 1 {
		t.Fatalf("frontier_boundary_agreed events = %d, want exactly 1", count)
	}

	// Sealed choices: Bob first, nothing escapes, then Alice
	// completes the batch and exactly one ordered release lands.
	bobChoice := battlePayload("synthetic-frontier-tower-choice-seat1-", 256)
	bobB64, bobHash := battleChoiceParts(bobChoice)
	status, data = frontierChoiceRaw(t, h, bob, frozen.sessionID, challengeID, "0", "tower-batch-0", bobB64, bobHash)
	expectStatus(t, "bob frontier choice", status, http.StatusOK, data)
	_, snapshotData, _ = frontierGet(t, h, alice, frozen.sessionID)
	assertAbsentFromBytes(t, "frontier snapshot with pending choice", snapshotData, bobB64, bobHash)
	assertAbsentFromBytes(t, "frontier events with pending choice", battleEventsBytes(t, h, alice), bobB64, bobHash)
	if count := countFrontierEvents(t, h, alice, "frontier_choices", challengeID); count != 0 {
		t.Fatalf("frontier_choices events before release = %d, want 0", count)
	}
	mustFrontierChoice(t, h, alice, frozen, challengeID, "0", "tower-batch-0", aliceChoice)
	view = mustFrontierGet(t, h, alice, frozen, challengeID)
	if view.Phase != "barrier" || view.Barrier != "1" || view.AgreedNext != nil {
		t.Fatalf("snapshot after choice release = %+v, want barrier 1", view)
	}
	if count := countFrontierEvents(t, h, alice, "frontier_choices", challengeID); count != 1 {
		t.Fatalf("frontier_choices events = %d, want exactly 1", count)
	}
	release := findFrontierEvent(t, h, bob, "frontier_choices", challengeID)
	if release == nil {
		t.Fatal("bob never received frontier_choices")
	}
	released, _ := release.Payload["choices"].([]any)
	if len(released) != 2 {
		t.Fatalf("released frontier choices = %+v, want both seats in order", release.Payload["choices"])
	}
	for seat, wantB64 := range []string{aliceB64, bobB64} {
		slot, _ := released[seat].(map[string]any)
		if slot == nil || slot["seat"] != float64(seat) || slot["choices_base64"] != wantB64 {
			t.Fatalf("released choice seat %d = %+v", seat, slot)
		}
	}

	// The immediately previous barrier still accepts exact
	// retries without a second release; changed bytes conflict.
	status, data = frontierChoiceRaw(t, h, bob, frozen.sessionID, challengeID, "0", "tower-batch-0", bobB64, bobHash)
	expectStatus(t, "previous frontier choice retry", status, http.StatusOK, data)
	changedB64, changedHash := battleChoiceParts(battlePayload("synthetic-frontier-changed-choice-", 256))
	status, data = frontierChoiceRaw(t, h, bob, frozen.sessionID, challengeID, "0", "tower-batch-0", changedB64, changedHash)
	expectStatus(t, "changed previous frontier choice", status, http.StatusConflict, data)
	assertErrorCode(t, "changed previous frontier choice", data, status, "submission_conflict")
	if count := countFrontierEvents(t, h, alice, "frontier_choices", challengeID); count != 1 {
		t.Fatalf("frontier_choices events after retries = %d, want 1", count)
	}

	// Barrier 1 agrees the first child. Only the agreed ID may
	// be created, by either bound human, through the existing
	// battle route.
	child1 := uuidpkg.New().String()
	next1 := frontierBattleNext(child1, "0")
	mustFrontierBoundaries(t, h, players, frozen, challengeID, "1", battleStateHash("frontier-barrier-1"), "12", next1)
	view = mustFrontierGet(t, h, bob, frozen, challengeID)
	if view.Phase != "await_battle" || view.AgreedNext == nil || view.AgreedNext.Kind != "battle" ||
		view.AgreedNext.BattleID != child1 || view.AgreedNext.BattleIndex != "0" {
		t.Fatalf("snapshot after battle agreement = %+v, want await_battle for child 0", view)
	}
	status, data = frontierBoundaryRaw(t, h, alice, frozen.sessionID, challengeID, "1",
		battleStateHash("frontier-barrier-1"), "12", next1)
	expectStatus(t, "exact agreed battle boundary retry", status, http.StatusOK, data)
	status, data = battleCreateRaw(t, h, alice, frozen, uuidpkg.New().String(), randomKey(t))
	expectStatus(t, "unagreed child battle", status, http.StatusConflict, data)
	assertErrorCode(t, "unagreed child battle", data, status, "frontier_battle_not_agreed")

	frontierPlayChild(t, h, players, frozen, child1, nil, "draw")
	view = mustFrontierGet(t, h, alice, frozen, challengeID)
	if view.Phase != "barrier" || view.Barrier != "2" || view.BattleCount != "1" ||
		view.ActiveBattleID != nil || view.AgreedNext != nil {
		t.Fatalf("snapshot after first child = %+v, want barrier 2 with one finished child", view)
	}
	if frontierResultText(view.LastBattleResult) != "finished" && !strings.Contains(frontierResultText(view.LastBattleResult), "draw") {
		t.Fatalf("last_battle_result = %+v, want the finished draw child", view.LastBattleResult)
	}
	status, data, sessionView := getSession(t, h, bob, frozen.sessionID)
	expectStatus(t, "session after first child", status, http.StatusOK, data)
	if sessionView.State != "active" || sessionView.OperationID != nil {
		t.Fatalf("session after first child = %+v, want active with no reservation", sessionView)
	}
	if count := countFrontierEvents(t, h, alice, "frontier_battle_finished", challengeID); count != 1 {
		t.Fatalf("frontier_battle_finished events = %d, want exactly 1", count)
	}
	finished := findFrontierEvent(t, h, alice, "frontier_battle_finished", challengeID)
	if finished == nil {
		t.Fatal("alice never received frontier_battle_finished")
	}
	finishedBytes, _ := json.Marshal(finished.Payload)
	if !strings.Contains(string(finishedBytes), child1) {
		t.Fatalf("frontier_battle_finished payload = %s, want it to name child %s", finishedBytes, child1)
	}

	// Exact child creation retry after its terminal is
	// acknowledged from the retained record and changes nothing.
	status, data = battleCreateRaw(t, h, bob, frozen, child1, randomKey(t))
	expectStatus(t, "finished child create retry", status, http.StatusOK, data)
	view = mustFrontierGet(t, h, alice, frozen, challengeID)
	if view.Barrier != "2" || view.BattleCount != "1" || view.Phase != "barrier" {
		t.Fatalf("child retry disturbed the challenge: %+v", view)
	}

	// Barrier 2 is a leader-only between-battles decision: both
	// report, only seat 0 may submit, and no fake pass is taken
	// for the other seat.
	next2 := frontierDecisionNext("tower-between-0", "between_battles", []int{0})
	mustFrontierBoundaries(t, h, players, frozen, challengeID, "2", battleStateHash("frontier-barrier-2"), "20", next2)
	bobB64, bobHash = battleChoiceParts(battlePayload("synthetic-frontier-must-not-submit-", 64))
	status, data = frontierChoiceRaw(t, h, bob, frozen.sessionID, challengeID, "2", "tower-between-0", bobB64, bobHash)
	expectStatus(t, "nonrequired frontier choice", status, http.StatusConflict, data)
	mustFrontierChoice(t, h, alice, frozen, challengeID, "2", "tower-between-0",
		battlePayload("synthetic-frontier-between-choice-", 128))
	view = mustFrontierGet(t, h, bob, frozen, challengeID)
	if view.Barrier != "3" || view.Phase != "barrier" {
		t.Fatalf("snapshot after leader decision = %+v, want barrier 3", view)
	}

	// Barrier 3 agrees and plays the second child on the same
	// presence and contract.
	child2 := uuidpkg.New().String()
	mustFrontierBoundaries(t, h, players, frozen, challengeID, "3", battleStateHash("frontier-barrier-3"), "31",
		frontierBattleNext(child2, "1"))
	frontierPlayChild(t, h, players, frozen, child2, sidePtr(0), "win")
	view = mustFrontierGet(t, h, alice, frozen, challengeID)
	if view.Phase != "barrier" || view.Barrier != "4" || view.BattleCount != "2" || view.ActiveBattleID != nil {
		t.Fatalf("snapshot after second child = %+v, want barrier 4 with two finished children", view)
	}
	if count := countFrontierEvents(t, h, alice, "frontier_battle_finished", challengeID); count != 2 {
		t.Fatalf("frontier_battle_finished events = %d, want exactly 2", count)
	}

	// A finished child ID can never be agreed again at a later
	// barrier, even though its diagnostic record may expire.
	status, data = frontierBoundaryRaw(t, h, alice, frozen.sessionID, challengeID, "4",
		battleStateHash("frontier-barrier-4"), "40", frontierBattleNext(child1, "2"))
	assertStatusIn(t, "reused child id", status, data, http.StatusBadRequest, http.StatusConflict)
	view = mustFrontierGet(t, h, alice, frozen, challengeID)
	if view.Barrier != "4" || view.AgreedNext != nil || view.BattleCount != "2" {
		t.Fatalf("reused child agreement disturbed the challenge: %+v", view)
	}

	// Barrier 4 agrees the completed end: the terminal freezes
	// once, the session closes, and no reward is inferred.
	mustFrontierBoundaries(t, h, players, frozen, challengeID, "4", battleStateHash("frontier-barrier-4"), "40",
		frontierEndedNext("completed"))
	view = mustFrontierGet(t, h, bob, frozen, challengeID)
	if view.Phase != "terminal" || !strings.Contains(frontierResultText(view.Result), "completed") {
		t.Fatalf("terminal frontier snapshot = %+v, want completed terminal", view)
	}
	assertFrontierSessionClosed(t, h, alice, frozen.sessionID)
	for _, p := range players {
		assertFrontierPresenceIdle(t, h, p, "battle_frontier")
	}
	if count := countFrontierEvents(t, h, alice, "frontier_terminal", challengeID); count != 1 {
		t.Fatalf("frontier_terminal events = %d, want exactly 1", count)
	}
	status, data = frontierBoundaryRaw(t, h, alice, frozen.sessionID, challengeID, "4",
		battleStateHash("frontier-barrier-4"), "40", frontierEndedNext("completed"))
	expectStatus(t, "boundary after frontier terminal", status, http.StatusConflict, data)
	assertErrorCode(t, "boundary after frontier terminal", data, status, "frontier_terminal")

	// Nothing durable moved: both saves keep their pre-challenge
	// revision, digest, and trade sequence.
	for _, tc := range []struct {
		player *onlinePlayer
		before saveView
	}{
		{alice, aliceSave},
		{bob, bobSave},
	} {
		got := mustBattleSave(t, h, tc.player.acct.DeviceToken, tc.player.playthrough)
		if got.Revision != tc.before.Revision || got.SHA256 != tc.before.SHA256 || got.TradeSeq != tc.before.TradeSeq {
			t.Fatalf("save moved during frontier challenge: %+v -> %+v", tc.before, got)
		}
	}
}

// Each facility format exercises its own decision stage, releases
// it, and aborts cleanly: the stage allowlist is per facility
// while the common stages stay available everywhere.
func TestFrontierFacilityStageMatrix(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "frontier-stage-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "frontier-stage-bob-phone", "Bobby")
	players := []*onlinePlayer{alice, bob}
	mustJoinPresence(t, h, alice, "battle_frontier", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "battle_frontier", defaultBattleAdvertisement())

	cases := []struct {
		format string
		stage  string
		wrong  string
	}{
		{"tower", "tower_opponents", "factory_rentals"},
		{"factory_lv50", "factory_rentals", "hall_type"},
		{"factory_open", "factory_swap", "castle_service"},
		{"hall", "hall_type", "tower_opponents"},
		{"castle", "castle_service", "arcade_roulette"},
		{"arcade", "arcade_roulette", "factory_swap"},
	}
	for _, tc := range cases {
		frozen := startFrontierPair(t, h, alice, bob, "battle_frontier", tc.format)
		challengeID := uuidpkg.New().String()
		mustFrontierStart(t, h, alice, frozen, challengeID)

		wrong := frontierDecisionNext("stage-wrong-"+tc.format, tc.wrong, []int{1})
		status, data := frontierBoundaryRaw(t, h, alice, frozen.sessionID, challengeID, "0",
			battleStateHash("frontier-stage-wrong"), "1", wrong)
		expectStatus(t, "wrong stage for "+tc.format, status, http.StatusBadRequest, data)
		view := mustFrontierGet(t, h, alice, frozen, challengeID)
		if view.Barrier != "0" || len(view.SubmittedSlots) != 0 || view.AgreedNext != nil {
			t.Fatalf("refused wrong-stage report mutated %s challenge: %+v", tc.format, view)
		}

		// Only seat 1 is required this time: the release needs
		// just that sealed choice after both reports agree.
		next := frontierDecisionNext("stage-"+tc.format+"-0", tc.stage, []int{1})
		mustFrontierBoundaries(t, h, players, frozen, challengeID, "0",
			battleStateHash("frontier-stage-"+tc.format), "2", next)
		mustFrontierChoice(t, h, bob, frozen, challengeID, "0", "stage-"+tc.format+"-0",
			battlePayload("synthetic-frontier-stage-"+tc.format+"-", 128))
		view = mustFrontierGet(t, h, alice, frozen, challengeID)
		if view.Barrier != "1" || view.Phase != "barrier" {
			t.Fatalf("%s snapshot after stage release = %+v, want barrier 1", tc.format, view)
		}

		status, data, aborted := frontierAbortRaw(t, h, bob, frozen.sessionID, challengeID, "user_cancel")
		expectStatus(t, "abort "+tc.format+" challenge", status, http.StatusOK, data)
		if aborted.Phase != "terminal" {
			t.Fatalf("aborted %s challenge = %+v, want terminal", tc.format, aborted)
		}
		assertFrontierSessionClosed(t, h, alice, frozen.sessionID)
		assertFrontierPresenceIdle(t, h, alice, "battle_frontier")
		assertFrontierPresenceIdle(t, h, bob, "battle_frontier")
	}
}

// Failure matrix: mismatched reports, unagreed children, child
// forfeit and desync, and lost club mutuality each close the
// whole challenge exactly once with no winner, reward, or
// lingering reservation, and both presences return to idle.
func TestFrontierFailureClosesChallenge(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "frontier-fail-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "frontier-fail-bob-phone", "Bobby")
	wifiA := newOnlinePlayer(t, h, "WifiA", "frontier-fail-wifi-a-phone", "FWAlpha")
	wifiB := newOnlinePlayer(t, h, "WifiB", "frontier-fail-wifi-b-phone", "FWBravo")
	players := []*onlinePlayer{alice, bob}
	registerMutual(t, h, wifiA, wifiB)
	mustJoinPresence(t, h, alice, "battle_frontier", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "battle_frontier", defaultBattleAdvertisement())
	mustJoinPresence(t, h, wifiA, "wifi_club", defaultBattleAdvertisement())
	mustJoinPresence(t, h, wifiB, "wifi_club", defaultBattleAdvertisement())

	decision := func(batch, stage string, required []int) map[string]any {
		return frontierDecisionNext(batch, stage, required)
	}
	reachBattleAgreement := func(t *testing.T, frozen frozenPair, challengeID string, childID string) {
		t.Helper()
		mustFrontierBoundaries(t, h, players, frozen, challengeID, "0", battleStateHash("frontier-fail-decision"),
			"2", decision("fail-decision-0", "lobby_party", []int{0, 1}))
		for seat, p := range players {
			mustFrontierChoice(t, h, p, frozen, challengeID, "0", "fail-decision-0",
				battlePayload(fmt.Sprintf("synthetic-frontier-fail-seat%d-", seat), 128))
		}
		mustFrontierBoundaries(t, h, players, frozen, challengeID, "1", battleStateHash("frontier-fail-battle"),
			"5", frontierBattleNext(childID, "0"))
	}
	assertTerminal := func(t *testing.T, frozen frozenPair, challengeID string, facility string) {
		t.Helper()
		assertFrontierSessionClosed(t, h, alice, frozen.sessionID)
		view := mustFrontierGet(t, h, alice, frozen, challengeID)
		if view.Phase != "terminal" || view.ActiveBattleID != nil {
			t.Fatalf("failed challenge snapshot = %+v, want terminal with no active child", view)
		}
		for _, p := range players {
			assertFrontierPresenceIdle(t, h, p, facility)
		}
	}

	// Mismatched state reports desync-close the challenge: no
	// agreed descriptor, no result, no lingering session.
	frozen := startFrontierPair(t, h, alice, bob, "battle_frontier", "tower")
	challengeID := uuidpkg.New().String()
	mustFrontierStart(t, h, alice, frozen, challengeID)
	next := decision("fail-mismatch-0", "lobby_party", []int{0, 1})
	status, data := frontierBoundaryRaw(t, h, alice, frozen.sessionID, challengeID, "0",
		battleStateHash("frontier-canonical"), "3", next)
	expectStatus(t, "canonical frontier report", status, http.StatusOK, data)
	status, data = frontierBoundaryRaw(t, h, bob, frozen.sessionID, challengeID, "0",
		battleStateHash("frontier-divergent"), "3", next)
	assertStatusIn(t, "mismatched frontier report", status, data, http.StatusOK, http.StatusConflict)
	assertTerminal(t, frozen, challengeID, "battle_frontier")
	if count := countFrontierEvents(t, h, alice, "frontier_terminal", challengeID); count != 1 {
		t.Fatalf("mismatch frontier_terminal events = %d, want exactly 1", count)
	}

	// An unstarted session has no frontier snapshot and still
	// closes through the ordinary session path.
	frozen = startFrontierPair(t, h, alice, bob, "battle_frontier", "tower")
	status, data, _ = frontierGet(t, h, alice, frozen.sessionID)
	expectStatus(t, "unstarted frontier read", status, http.StatusNotFound, data)
	status, data, _ = frontierAbortRaw(t, h, alice, frozen.sessionID, uuidpkg.New().String(), "user_cancel")
	assertStatusIn(t, "abort unstarted frontier", status, data, http.StatusNotFound, http.StatusConflict)
	status, data = deleteSession(t, h, bob, frozen.sessionID)
	expectStatus(t, "close unstarted frontier session", status, http.StatusNoContent, data)
	assertFrontierPresenceIdle(t, h, alice, "battle_frontier")

	// An unagreed child is refused without disturbing the
	// challenge; an explicit abort then closes it once.
	frozen = startFrontierPair(t, h, alice, bob, "battle_frontier", "tower")
	challengeID = uuidpkg.New().String()
	mustFrontierStart(t, h, bob, frozen, challengeID)
	childID := uuidpkg.New().String()
	reachBattleAgreement(t, frozen, challengeID, childID)
	view := mustFrontierGet(t, h, alice, frozen, challengeID)
	if view.Phase != "await_battle" {
		t.Fatalf("snapshot before invalid child = %+v, want await_battle", view)
	}
	status, data = battleCreateRaw(t, h, bob, frozen, uuidpkg.New().String(), randomKey(t))
	expectStatus(t, "unagreed child after agreement", status, http.StatusConflict, data)
	assertErrorCode(t, "unagreed child after agreement", data, status, "frontier_battle_not_agreed")
	view = mustFrontierGet(t, h, alice, frozen, challengeID)
	if view.Phase != "await_battle" || view.ChallengeID != challengeID {
		t.Fatalf("refused child disturbed the challenge: %+v", view)
	}
	status, data, aborted := frontierAbortRaw(t, h, bob, frozen.sessionID, challengeID, "client_error")
	expectStatus(t, "abort awaiting child", status, http.StatusOK, data)
	if aborted.Phase != "terminal" {
		t.Fatalf("aborted challenge = %+v, want terminal", aborted)
	}
	assertTerminal(t, frozen, challengeID, "battle_frontier")

	// A child forfeit aborts the challenge: no finished child,
	// no artificial winner carried into the challenge result.
	frozen = startFrontierPair(t, h, alice, bob, "battle_frontier", "tower")
	challengeID = uuidpkg.New().String()
	mustFrontierStart(t, h, alice, frozen, challengeID)
	childID = uuidpkg.New().String()
	reachBattleAgreement(t, frozen, challengeID, childID)
	mustBattleCreate(t, h, alice, frozen, childID)
	mustBattleSetup(t, h, alice, childID, 0)
	mustBattleSetup(t, h, bob, childID, 1)
	status, data = battleDo(t, h, http.MethodPost, "/v1/battles/"+childID+"/forfeit", []byte(`{}`), bob.acct.DeviceToken)
	expectStatus(t, "frontier child forfeit", status, http.StatusOK, data)
	childView, _ := mustBattleSnapshot(t, h, alice, childID)
	if childView.Phase != "terminal" || childView.Result == nil || childView.Result.Status == "finished" {
		t.Fatalf("forfeited child = %+v, want a non-finished terminal", childView)
	}
	assertTerminal(t, frozen, challengeID, "battle_frontier")
	if count := countFrontierEvents(t, h, alice, "frontier_battle_finished", challengeID); count != 0 {
		t.Fatalf("frontier_battle_finished events after forfeit = %d, want 0", count)
	}

	// A child desync likewise closes the challenge with the
	// existing battle desync result and no frontier finish.
	frozen = startFrontierPair(t, h, alice, bob, "battle_frontier", "tower")
	challengeID = uuidpkg.New().String()
	mustFrontierStart(t, h, alice, frozen, challengeID)
	childID = uuidpkg.New().String()
	reachBattleAgreement(t, frozen, challengeID, childID)
	mustBattleCreate(t, h, bob, frozen, childID)
	mustBattleSetup(t, h, alice, childID, 0)
	mustBattleSetup(t, h, bob, childID, 1)
	next = battleDecisionNext("fail-desync-batch", []int{0, 1})
	status, data = battleBoundaryRaw(t, h, alice, childID, "0", battleStateHash("frontier-child-canonical"), "1", next)
	expectStatus(t, "canonical child report", status, http.StatusOK, data)
	status, data = battleBoundaryRaw(t, h, bob, childID, "0", battleStateHash("frontier-child-divergent"), "1", next)
	expectStatus(t, "divergent child report", status, http.StatusOK, data)
	childView, _ = mustBattleSnapshot(t, h, alice, childID)
	assertBattleResult(t, childView, "desync", "desync", nil)
	assertTerminal(t, frozen, challengeID, "battle_frontier")
	if count := countFrontierEvents(t, h, alice, "frontier_battle_finished", challengeID); count != 0 {
		t.Fatalf("frontier_battle_finished events after desync = %d, want 0", count)
	}

	// Losing club mutuality mid-challenge closes the Wi-Fi
	// session through the ordinary invalidation path.
	wifiFrozen := startFrontierPair(t, h, wifiA, wifiB, "wifi_club", "castle")
	wifiChallenge := uuidpkg.New().String()
	mustFrontierStart(t, h, wifiA, wifiFrozen, wifiChallenge)
	status, data = frontierBoundaryRaw(t, h, wifiA, wifiFrozen.sessionID, wifiChallenge, "0",
		battleStateHash("frontier-wifi-report"), "1", decision("wifi-fail-0", "lobby_party", []int{0}))
	expectStatus(t, "wifi frontier report before removal", status, http.StatusOK, data)
	status, data = deleteFriendEdge(t, h, wifiB, wifiA.acct.FriendCode)
	expectStatus(t, "remove club mutuality mid-challenge", status, http.StatusNoContent, data)
	assertFrontierSessionClosed(t, h, wifiA, wifiFrozen.sessionID)
	view = mustFrontierGet(t, h, wifiA, wifiFrozen, wifiChallenge)
	if view.Phase != "terminal" {
		t.Fatalf("mutuality-loss challenge = %+v, want terminal", view)
	}
	assertFrontierPresenceIdle(t, h, wifiA, "wifi_club")
	assertFrontierPresenceIdle(t, h, wifiB, "wifi_club")
}

// A challenge that stops making progress closes at its progress
// deadline even while both presences stay alive: polls and one
// incomplete report never extend it.
func TestFrontierProgressDeadlineClosesChallenge(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "frontier-expiry-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "frontier-expiry-bob-phone", "Bobby")
	players := []*onlinePlayer{alice, bob}
	mustJoinPresence(t, h, alice, "battle_frontier", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "battle_frontier", defaultBattleAdvertisement())
	frozen := startFrontierPair(t, h, alice, bob, "battle_frontier", "hall")
	challengeID := uuidpkg.New().String()
	mustFrontierStart(t, h, alice, frozen, challengeID)

	clock := installOnlineClock(h)
	clock.Advance(60 * time.Second)
	for _, p := range players {
		pollEventsOnce(t, h, p, "0", 0)
	}
	status, data := frontierBoundaryRaw(t, h, alice, frozen.sessionID, challengeID, "0",
		battleStateHash("frontier-expiry-halfway"), "1",
		frontierDecisionNext("expiry-batch-0", "hall_type", []int{0, 1}))
	expectStatus(t, "halfway frontier report", status, http.StatusOK, data)

	clock.Advance(61 * time.Second)
	view := mustFrontierGet(t, h, bob, frozen, challengeID)
	if view.Phase != "terminal" {
		t.Fatalf("expired challenge = %+v, want terminal after the progress deadline", view)
	}
	assertFrontierSessionClosed(t, h, alice, frozen.sessionID)
	for _, p := range players {
		assertFrontierPresenceIdle(t, h, p, "battle_frontier")
	}
}

// A stranded event cursor closes the challenge as history lost:
// no snapshot reconstruction, no continuation, exactly the
// existing expired-cursor refusal.
func TestFrontierHistoryLossClosesChallenge(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "frontier-hist-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "frontier-hist-bob-phone", "Bobby")
	players := []*onlinePlayer{alice, bob}
	mustJoinPresence(t, h, alice, "battle_frontier", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "battle_frontier", defaultBattleAdvertisement())
	frozen := startFrontierPair(t, h, alice, bob, "battle_frontier", "arcade")
	challengeID := uuidpkg.New().String()
	mustFrontierStart(t, h, alice, frozen, challengeID)

	stranded := false
	for cycle := 0; cycle < 40 && !stranded; cycle++ {
		barrier := strconv.Itoa(cycle)
		batch := fmt.Sprintf("history-batch-%d", cycle)
		mustFrontierBoundaries(t, h, players, frozen, challengeID, barrier,
			battleStateHash("frontier-history-"+barrier), barrier,
			frontierDecisionNext(batch, "lobby_party", []int{0, 1}))
		for seat, p := range players {
			marker := fmt.Sprintf("synthetic-frontier-history-%d-%d-", cycle, seat)
			mustFrontierChoice(t, h, p, frozen, challengeID, barrier, batch, battlePayload(marker, 8<<10))
		}
		// Alice never advances her cursor; once the retained
		// window passes her, the poll itself reports the loss.
		status, _, data := onlineDo(t, h, http.MethodGet, pollEventsPath(alice.presenceID, "0", 0), nil, readHeaders(alice.acct.DeviceToken))
		if status == http.StatusGone {
			assertErrorCode(t, "stranded frontier cursor", data, status, "event_cursor_expired")
			stranded = true
		} else {
			expectStatus(t, "frontier poll before window fills", status, http.StatusOK, data)
		}
	}
	if !stranded {
		t.Fatal("alice event cursor never stranded across forty fat decision releases")
	}
	assertFrontierSessionClosed(t, h, bob, frozen.sessionID)
	view := mustFrontierGet(t, h, bob, frozen, challengeID)
	if view.Phase != "terminal" {
		t.Fatalf("history-loss challenge = %+v, want terminal", view)
	}
	assertFrontierPresenceIdle(t, h, alice, "battle_frontier")
	assertFrontierPresenceIdle(t, h, bob, "battle_frontier")
}

// Challenges are boot-scoped: a restart loses the challenge and
// the old session outright, while fresh recruitment on the new
// boot works immediately.
func TestFrontierRestartLosesChallenge(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "frontier-boot-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "frontier-boot-bob-phone", "Bobby")
	mustJoinPresence(t, h, alice, "battle_frontier", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "battle_frontier", defaultBattleAdvertisement())
	frozen := startFrontierPair(t, h, alice, bob, "battle_frontier", "factory_lv50")
	challengeID := uuidpkg.New().String()
	mustFrontierStart(t, h, alice, frozen, challengeID)

	h = h.restartSvc(t)
	status, data, _ := frontierGet(t, h, alice, frozen.sessionID)
	expectStatus(t, "frontier read after restart", status, http.StatusNotFound, data)
	status, data, sessionView := getSession(t, h, alice, frozen.sessionID)
	expectStatus(t, "session read after restart", status, http.StatusNotFound, data)
	_ = sessionView
	own := mustOwnPresence(t, h, alice.acct.DeviceToken)
	if own.Presence != nil {
		t.Fatalf("presence survived restart: %+v, want null", own.Presence)
	}

	mustJoinPresence(t, h, alice, "battle_frontier", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "battle_frontier", defaultBattleAdvertisement())
	frozen = startFrontierPair(t, h, alice, bob, "battle_frontier", "factory_open")
	freshChallenge := uuidpkg.New().String()
	view := mustFrontierStart(t, h, bob, frozen, freshChallenge)
	if view.Phase != "barrier" || view.Barrier != "0" {
		t.Fatalf("post-restart challenge = %+v, want a fresh barrier", view)
	}
}

// Existing PvP terminal closure and forfeit, and the ordinary
// trade session lifecycle, are unchanged by the cooperative
// branch: this is the passing baseline the new lifecycle must
// not regress.
func TestFrontierCompatibilityPreserved(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "frontier-compat-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "frontier-compat-bob-phone", "Bobby")
	players := []*onlinePlayer{alice, bob}
	mustJoinPresence(t, h, alice, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "union_room", defaultBattleAdvertisement())

	// Ordinary PvP still closes on its first normal terminal.
	frozen := startBattlePair(t, h, alice, bob, "union_room", "single", "gen4-union-single")
	runMiniBattle(t, h, players, frozen, "single")
	status, data, sessionView := getSession(t, h, alice, frozen.sessionID)
	expectStatus(t, "pvp session after normal terminal", status, http.StatusOK, data)
	if sessionView.State != "closed" {
		t.Fatalf("pvp session state = %q, want closed after its only battle", sessionView.State)
	}

	// Ordinary PvP forfeit still names the opposing winner.
	frozen = startBattlePair(t, h, alice, bob, "union_room", "single", "gen4-union-single")
	battleID := uuidpkg.New().String()
	mustBattleCreate(t, h, alice, frozen, battleID)
	mustBattleSetup(t, h, alice, battleID, 0)
	mustBattleSetup(t, h, bob, battleID, 1)
	status, data = battleDo(t, h, http.MethodPost, "/v1/battles/"+battleID+"/forfeit", []byte(`{}`), alice.acct.DeviceToken)
	expectStatus(t, "pvp forfeit", status, http.StatusOK, data)
	view, _ := mustBattleSnapshot(t, h, bob, battleID)
	assertBattleResult(t, view, "forfeit", "forfeit", sidePtr(1))

	// Trade sessions still freeze and close untouched.
	mustSetAdvertisement(t, h, alice, tradeAdvertisementMap("gen4-trade-v1"))
	mustSetAdvertisement(t, h, bob, tradeAdvertisementMap("gen4-trade-v1"))
	tradeFrozen := startFrozenPair(t, h, alice, bob, "union_room", "trade", "trade", "private")
	status, data = deleteSession(t, h, alice, tradeFrozen.sessionID)
	expectStatus(t, "close trade session", status, http.StatusNoContent, data)
	assertFrontierSessionClosed(t, h, bob, tradeFrozen.sessionID)
	for _, p := range players {
		own := mustOwnPresence(t, h, p.acct.DeviceToken)
		if own.Presence == nil || own.Presence.SessionID != nil || own.Presence.Facility != "union_room" {
			t.Fatalf("presence after trade close = %+v", own.Presence)
		}
	}
}

// Frontier choice bytes stay canonical and sealed at the wire
// boundary: only the exact canonical encoding of a bounded,
// digest-matching payload is ever accepted for release.
func TestFrontierChoiceEncodingBoundaries(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "frontier-enc-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "frontier-enc-bob-phone", "Bobby")
	players := []*onlinePlayer{alice, bob}
	mustJoinPresence(t, h, alice, "battle_frontier", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "battle_frontier", defaultBattleAdvertisement())
	frozen := startFrontierPair(t, h, alice, bob, "battle_frontier", "tower")
	challengeID := uuidpkg.New().String()
	mustFrontierStart(t, h, alice, frozen, challengeID)
	mustFrontierBoundaries(t, h, players, frozen, challengeID, "0", battleStateHash("frontier-enc-0"), "1",
		frontierDecisionNext("enc-batch-0", "lobby_party", []int{0, 1}))

	payload := battlePayload("synthetic-frontier-enc-choice-", 256)
	b64, hash := battleChoiceParts(payload)
	unpadded := strings.TrimRight(b64, "=")
	if unpadded != b64 {
		status, data := frontierChoiceRaw(t, h, alice, frozen.sessionID, challengeID, "0", "enc-batch-0", unpadded, hash)
		expectStatus(t, "frontier choice unpadded base64", status, http.StatusBadRequest, data)
	}
	withNewline := b64[:8] + "\n" + b64[8:]
	status, data := frontierChoiceRaw(t, h, alice, frozen.sessionID, challengeID, "0", "enc-batch-0", withNewline, hash)
	expectStatus(t, "frontier choice base64 whitespace", status, http.StatusBadRequest, data)

	oversizeB64, oversizeHash := battleChoiceParts(battlePayload("synthetic-frontier-enc-oversize-", (8<<10)+1))
	status, data = frontierChoiceRaw(t, h, alice, frozen.sessionID, challengeID, "0", "enc-batch-0", oversizeB64, oversizeHash)
	expectStatus(t, "frontier choice oversized", status, http.StatusRequestEntityTooLarge, data)

	view := mustFrontierGet(t, h, alice, frozen, challengeID)
	if len(view.SubmittedSlots) != 0 || view.Barrier != "0" {
		t.Fatalf("refused frontier choices mutated state: %+v", view)
	}
}
