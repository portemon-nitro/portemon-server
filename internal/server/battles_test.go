package server

import (
	"crypto/sha256"
	"encoding/base64"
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

// Shared plumbing for battle relay scenarios: real accounts, real
// frozen sessions, and real HTTP against the production server.
// Team and choice payloads are synthetic opaque fixtures; the
// server is only ever asked to relay bytes it cannot interpret.

type battleTeamFixture struct {
	Seat        int    `json:"seat"`
	TeamSchema  string `json:"team_schema"`
	TeamBase64  string `json:"team_base64"`
	SHA256      string `json:"sha256"`
	Diagnostics any    `json:"diagnostics"`
}

type battleChoiceFixture struct {
	Seat          int    `json:"seat"`
	ChoicesBase64 string `json:"choices_base64"`
	SHA256        string `json:"sha256"`
}

type battleRNGView struct {
	Algorithm string `json:"algorithm"`
	Seed      any    `json:"seed"`
}

type battleSetupTeamView struct {
	Seat        int    `json:"seat"`
	TeamSchema  string `json:"team_schema"`
	SHA256      string `json:"sha256"`
	Diagnostics any    `json:"diagnostics"`
}

type battleSetupView struct {
	TeamSchema string                `json:"team_schema"`
	Teams      []battleSetupTeamView `json:"teams"`
	RNG        *battleRNGView        `json:"rng"`
}

type battleResultView struct {
	Status     string `json:"status"`
	Reason     string `json:"reason"`
	WinnerSide *int   `json:"winner_side"`
	Boundary   string `json:"boundary"`
}

type battleNextView struct {
	Kind             string `json:"kind"`
	BatchID          string `json:"batch_id"`
	RequiredSlots    []int  `json:"required_slots"`
	ChoiceSchema     string `json:"choice_schema"`
	DescriptorSHA256 string `json:"descriptor_sha256"`
	WinnerSide       *int   `json:"winner_side"`
	Reason           string `json:"reason"`
}

type battleSnapshotView struct {
	BattleID       string              `json:"battle_id"`
	SessionID      string              `json:"session_id"`
	BootID         string              `json:"boot_id"`
	Contract       sessionContractView `json:"contract"`
	Phase          string              `json:"phase"`
	Boundary       string              `json:"boundary"`
	SubmittedSlots []int               `json:"submitted_slots"`
	Setup          *battleSetupView    `json:"setup"`
	AgreedNext     *battleNextView     `json:"agreed_next"`
	Result         *battleResultView   `json:"result"`
}

func loadBattleTeam(t *testing.T, seat int) battleTeamFixture {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("testdata/protocol/battles/team%d.json", seat)) // #nosec G304 -- synthetic in-repo fixture
	if err != nil {
		t.Fatal(err)
	}
	var fixture battleTeamFixture
	decodeInto(t, data, &fixture)
	if fixture.Seat != seat || fixture.TeamSchema != "gen4-team-v2" {
		t.Fatalf("team fixture %d = %+v", seat, fixture)
	}
	raw, err := base64.StdEncoding.DecodeString(fixture.TeamBase64)
	if err != nil {
		t.Fatalf("team fixture %d base64: %v", seat, err)
	}
	if sha256Hex(raw) != fixture.SHA256 {
		t.Fatalf("team fixture %d sha256 does not match its bytes", seat)
	}
	if len(raw) > 64<<10 {
		t.Fatalf("team fixture %d is %d decoded bytes, over the per-team cap", seat, len(raw))
	}
	return fixture
}

func loadBattleChoice(t *testing.T, seat int) battleChoiceFixture {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("testdata/protocol/battles/choice%d.json", seat)) // #nosec G304 -- synthetic in-repo fixture
	if err != nil {
		t.Fatal(err)
	}
	var fixture battleChoiceFixture
	decodeInto(t, data, &fixture)
	if fixture.Seat != seat {
		t.Fatalf("choice fixture = %+v, want seat %d", fixture, seat)
	}
	raw, err := base64.StdEncoding.DecodeString(fixture.ChoicesBase64)
	if err != nil {
		t.Fatalf("choice fixture %d base64: %v", seat, err)
	}
	if sha256Hex(raw) != fixture.SHA256 {
		t.Fatalf("choice fixture %d sha256 does not match its bytes", seat)
	}
	return fixture
}

// battlePayload returns a synthetic opaque choice blob of exactly
// size bytes whose content carries the given marker.
func battlePayload(marker string, size int) []byte {
	raw := []byte(strings.Repeat(marker, size/len(marker)+1))
	return raw[:size]
}

func battleChoiceParts(payload []byte) (string, string) {
	return base64.StdEncoding.EncodeToString(payload), sha256Hex(payload)
}

func battleStateHash(label string) string {
	sum := sha256.Sum256([]byte("synthetic-battle-state-" + label))
	return hex.EncodeToString(sum[:])
}

// battleDescriptorHash is the canonical commitment over a decision
// descriptor without its hash member: sorted keys, no whitespace.
func battleDescriptorHash(batchID, schema string, required []int) string {
	slots := make([]string, len(required))
	for i, seat := range required {
		slots[i] = strconv.Itoa(seat)
	}
	canonical := fmt.Sprintf(`{"batch_id":%q,"choice_schema":%q,"kind":"decision","required_slots":[%s]}`,
		batchID, schema, strings.Join(slots, ","))
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

func battleDecisionNext(batchID string, required []int) map[string]any {
	return map[string]any{
		"kind":              "decision",
		"batch_id":          batchID,
		"required_slots":    required,
		"choice_schema":     "gen4-choice-batch-v1",
		"descriptor_sha256": battleDescriptorHash(batchID, "gen4-choice-batch-v1", required),
	}
}

func battleEndedNext(winnerSide *int, reason string) map[string]any {
	var winner any
	if winnerSide != nil {
		winner = *winnerSide
	}
	return map[string]any{"kind": "ended", "winner_side": winner, "reason": reason}
}

// battleDo issues one battle request, retrying only rate limiting
// (which mutates nothing) with the same idempotency key and body.
func battleDo(t *testing.T, h *svcHandle, method, path string, body []byte, token string) (int, []byte) {
	t.Helper()
	return battleDoKey(t, h, method, path, body, token, randomKey(t))
}

func battleDoKey(t *testing.T, h *svcHandle, method, path string, body []byte, token, key string) (int, []byte) {
	t.Helper()
	var headers map[string]string
	if method == http.MethodGet {
		headers = readHeaders(token)
	} else {
		headers = mutationHeaders(token, h.epoch, key)
	}
	for attempt := 0; attempt < 60; attempt++ {
		status, _, data, err := h.doRaw(method, path, body, headers)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		if status != http.StatusTooManyRequests {
			return status, data
		}
		// Incidental pacing only: refill the buckets instead of
		// sleeping out the advertised delay. See fastForwardLimiter.
		h.fastForwardLimiter()
	}
	t.Fatalf("%s %s: still rate limited after retries", method, path)
	return 0, nil
}

func battleCreateBody(battleID string, frozen frozenPair) []byte {
	body, err := json.Marshal(map[string]string{
		"battle_id":   battleID,
		"contract_id": frozen.contract.ID,
		"revision":    frozen.contract.Revision,
	})
	if err != nil {
		panic(err)
	}
	return body
}

func battleCreateRaw(t *testing.T, h *svcHandle, p *onlinePlayer, frozen frozenPair, battleID, key string) (int, []byte) {
	t.Helper()
	return battleDoKey(t, h, http.MethodPost, "/v1/sessions/"+frozen.sessionID+"/battles",
		battleCreateBody(battleID, frozen), p.acct.DeviceToken, key)
}

func mustBattleCreate(t *testing.T, h *svcHandle, p *onlinePlayer, frozen frozenPair, battleID string) {
	t.Helper()
	status, data := battleCreateRaw(t, h, p, frozen, battleID, randomKey(t))
	expectStatus(t, "create battle", status, http.StatusCreated, data)
	var resp struct {
		BattleID  string `json:"battle_id"`
		SessionID string `json:"session_id"`
	}
	decodeInto(t, data, &resp)
	if resp.BattleID != battleID || resp.SessionID != frozen.sessionID {
		t.Fatalf("create battle ack = %+v, want battle %s session %s", resp, battleID, frozen.sessionID)
	}
}

func battleSnapshot(t *testing.T, h *svcHandle, p *onlinePlayer, battleID string) (int, []byte, battleSnapshotView) {
	t.Helper()
	status, data := battleDo(t, h, http.MethodGet, "/v1/battles/"+battleID, nil, p.acct.DeviceToken)
	var view battleSnapshotView
	if status == http.StatusOK {
		decodeInto(t, data, &view)
	}
	return status, data, view
}

func mustBattleSnapshot(t *testing.T, h *svcHandle, p *onlinePlayer, battleID string) (battleSnapshotView, []byte) {
	t.Helper()
	status, data, view := battleSnapshot(t, h, p, battleID)
	expectStatus(t, "read battle snapshot", status, http.StatusOK, data)
	if view.BattleID != battleID || view.SessionID == "" || view.BootID == "" {
		t.Fatalf("snapshot identity = %+v", view)
	}
	return view, data
}

func battleSetupBody(team battleTeamFixture) []byte {
	body, err := json.Marshal(map[string]any{
		"team_schema": team.TeamSchema,
		"team_base64": team.TeamBase64,
		"sha256":      team.SHA256,
		"diagnostics": team.Diagnostics,
	})
	if err != nil {
		panic(err)
	}
	return body
}

func battleSetupRaw(t *testing.T, h *svcHandle, p *onlinePlayer, battleID string, body []byte, key string) (int, []byte) {
	t.Helper()
	return battleDoKey(t, h, http.MethodPut, "/v1/battles/"+battleID+"/setup", body, p.acct.DeviceToken, key)
}

func mustBattleSetup(t *testing.T, h *svcHandle, p *onlinePlayer, battleID string, seat int) []byte {
	t.Helper()
	status, data := battleSetupRaw(t, h, p, battleID, battleSetupBody(loadBattleTeam(t, seat)), randomKey(t))
	expectStatus(t, "submit battle setup", status, http.StatusOK, data)
	return data
}

func battleBoundaryRaw(t *testing.T, h *svcHandle, p *onlinePlayer, battleID, boundary, stateHash, rngCalls string, next map[string]any) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"boundary":     boundary,
		"state_sha256": stateHash,
		"rng_calls":    rngCalls,
		"next":         next,
	})
	if err != nil {
		t.Fatal(err)
	}
	return battleDo(t, h, http.MethodPost, "/v1/battles/"+battleID+"/boundaries", body, p.acct.DeviceToken)
}

// mustBattleBoundaries has every player report the same boundary
// agreement in seat order.
func mustBattleBoundaries(t *testing.T, h *svcHandle, players []*onlinePlayer, battleID, boundary, stateHash, rngCalls string, next map[string]any) {
	t.Helper()
	for _, p := range players {
		status, data := battleBoundaryRaw(t, h, p, battleID, boundary, stateHash, rngCalls, next)
		expectStatus(t, "report boundary", status, http.StatusOK, data)
	}
}

func battleChoiceRaw(t *testing.T, h *svcHandle, p *onlinePlayer, battleID, boundary, batchID, choicesBase64, hash string) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]string{
		"boundary":       boundary,
		"batch_id":       batchID,
		"choices_base64": choicesBase64,
		"sha256":         hash,
	})
	if err != nil {
		t.Fatal(err)
	}
	return battleDo(t, h, http.MethodPost, "/v1/battles/"+battleID+"/choices", body, p.acct.DeviceToken)
}

func mustBattleChoice(t *testing.T, h *svcHandle, p *onlinePlayer, battleID, boundary, batchID string, payload []byte) {
	t.Helper()
	b64, hash := battleChoiceParts(payload)
	status, data := battleChoiceRaw(t, h, p, battleID, boundary, batchID, b64, hash)
	expectStatus(t, "submit battle choice", status, http.StatusOK, data)
}

func battleTeamGet(t *testing.T, h *svcHandle, p *onlinePlayer, battleID string, seat int) (int, []byte) {
	t.Helper()
	return battleDo(t, h, http.MethodGet, fmt.Sprintf("/v1/battles/%s/teams/%d", battleID, seat), nil, p.acct.DeviceToken)
}

func battleEvents(t *testing.T, h *svcHandle, p *onlinePlayer) []onlineEventView {
	t.Helper()
	resp := pollEventsOnce(t, h, p, "0", 0)
	return resp.Events
}

// battleEventsBytes encodes the retained event page exactly as a
// client could observe it, for leak checks over the wire bytes.
func battleEventsBytes(t *testing.T, h *svcHandle, p *onlinePlayer) []byte {
	t.Helper()
	data, err := json.Marshal(battleEvents(t, h, p))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func countBattleEvents(events []onlineEventView, eventType, battleID string) int {
	count := 0
	for _, event := range events {
		if event.Type != eventType {
			continue
		}
		if got, _ := event.Payload["battle_id"].(string); got == battleID {
			count++
		}
	}
	return count
}

func findBattleEvent(events []onlineEventView, eventType, battleID string) *onlineEventView {
	for i := range events {
		if events[i].Type == eventType {
			if got, _ := events[i].Payload["battle_id"].(string); got == battleID {
				return &events[i]
			}
		}
	}
	return nil
}

// waitBattleTerminal polls the snapshot on a bounded real deadline
// until the battle reaches its terminal phase. Clock-driven expiry
// is advanced by the test; this only observes the transition.
func waitBattleTerminal(t *testing.T, h *svcHandle, p *onlinePlayer, battleID string) battleSnapshotView {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		status, data, view := battleSnapshot(t, h, p, battleID)
		if status == http.StatusOK && view.Phase == "terminal" {
			if view.Result == nil {
				t.Fatalf("terminal snapshot without result: %s", data)
			}
			return view
		}
		if time.Now().After(deadline) {
			t.Fatalf("battle never reached terminal (last status %d: %s)", status, data)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func assertBattleResult(t *testing.T, view battleSnapshotView, wantStatus, wantReason string, wantWinner *int) {
	t.Helper()
	if view.Phase != "terminal" || view.Result == nil {
		t.Fatalf("snapshot = %+v, want terminal result", view)
	}
	result := view.Result
	if result.Status != wantStatus || result.Reason != wantReason {
		t.Fatalf("result = %+v, want status %q reason %q", result, wantStatus, wantReason)
	}
	if !sameSide(result.WinnerSide, wantWinner) {
		t.Fatalf("result winner_side = %v, want %v", result.WinnerSide, wantWinner)
	}
	if result.Boundary != view.Boundary {
		t.Errorf("result boundary = %q, snapshot boundary = %q", result.Boundary, view.Boundary)
	}
	if view.Setup != nil || view.AgreedNext != nil || len(view.SubmittedSlots) != 0 {
		t.Errorf("terminal snapshot retains live state: %+v", view)
	}
}

func sidePtr(v int) *int { return &v }

// Two bound clients run one sealed battle from creation to an
// agreed end: no team or choice escapes before its barrier, only
// required seats release choices, retries are inert, and the
// terminal result names a side while presences and saves survive.
func TestBattleTwoControllerSealedRelay(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-battle-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "bob-battle-phone", "Bobby")
	stranger := newOnlinePlayer(t, h, "Eve", "eve-battle-phone", "Evie")

	// Saves exist before the battle so any battle-time mutation of
	// durable save state is observable.
	mustPutSave(t, h, alice.acct, alice.playthrough, randomKey(t), saveBody(t, "0", "0", []byte("alice-save-before-battle")))
	mustPutSave(t, h, bob.acct, bob.playthrough, randomKey(t), saveBody(t, "0", "0", []byte("bob-save-before-battle")))
	aliceSave := mustGetSave(t, h, alice.acct.DeviceToken, alice.playthrough, "")
	bobSave := mustGetSave(t, h, bob.acct.DeviceToken, bob.playthrough, "")

	mustJoinPresence(t, h, alice, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, stranger, "union_room", defaultBattleAdvertisement())
	frozen := startFrozenPair(t, h, alice, bob, "union_room", "battle", "single", "private")
	players := []*onlinePlayer{alice, bob}

	battleID := uuidpkg.New().String()
	createKey := randomKey(t)
	createBody := battleCreateBody(battleID, frozen)
	status, data := battleDoKey(t, h, http.MethodPost, "/v1/sessions/"+frozen.sessionID+"/battles", createBody, alice.acct.DeviceToken, createKey)
	expectStatus(t, "create battle", status, http.StatusCreated, data)

	// The same creation key replays the original ack (exact
	// original bytes); a second bound member naming the same
	// battle is acknowledged; a different battle id conflicts
	// and never displaces the first.
	status, data = battleDoKey(t, h, http.MethodPost, "/v1/sessions/"+frozen.sessionID+"/battles", createBody, alice.acct.DeviceToken, createKey)
	expectStatus(t, "create battle replay", status, http.StatusCreated, data)
	status, data = battleCreateRaw(t, h, bob, frozen, battleID, randomKey(t))
	expectStatus(t, "second member same battle", status, http.StatusOK, data)
	otherID := uuidpkg.New().String()
	status, data = battleCreateRaw(t, h, bob, frozen, otherID, randomKey(t))
	expectStatus(t, "competing battle id", status, http.StatusConflict, data)
	status, data, _ = battleSnapshot(t, h, bob, otherID)
	expectStatus(t, "competing battle never installed", status, http.StatusNotFound, data)
	assertErrorCode(t, "competing battle snapshot", data, status, "battle_unknown")

	// A stranger learns nothing about the live battle.
	status, data, _ = battleSnapshot(t, h, stranger, battleID)
	expectStatus(t, "stranger snapshot", status, http.StatusNotFound, data)
	assertErrorCode(t, "stranger snapshot", data, status, "battle_unknown")

	team0, team1 := loadBattleTeam(t, 0), loadBattleTeam(t, 1)

	// Boundary reports cannot start before every setup lands.
	status, data = battleBoundaryRaw(t, h, alice, battleID, "0", battleStateHash("early"), "0", battleDecisionNext("batch-0", []int{0, 1}))
	expectStatus(t, "boundary before setups", status, http.StatusConflict, data)

	// Seat 1 sets up first: arrival order must not matter, and no
	// peer team bytes or digest escape before the barrier.
	mustBattleSetup(t, h, bob, battleID, 1)
	view, snapshotData := mustBattleSnapshot(t, h, alice, battleID)
	if view.Phase != "setup" || view.Boundary != "0" || view.Setup != nil {
		t.Fatalf("snapshot after one setup = %+v, want setup phase with no released setup", view)
	}
	if len(view.SubmittedSlots) != 1 || view.SubmittedSlots[0] != 1 {
		t.Fatalf("submitted_slots after bob setup = %v, want [1]", view.SubmittedSlots)
	}
	assertAbsentFromBytes(t, "snapshot before setup barrier", snapshotData, team1.TeamBase64, team1.SHA256)
	for _, p := range players {
		assertAbsentFromBytes(t, "events before setup barrier", battleEventsBytes(t, h, p), team1.TeamBase64, team1.SHA256)
	}
	if count := countBattleEvents(battleEvents(t, h, alice), "battle_setup", battleID); count != 0 {
		t.Fatalf("battle_setup events before barrier = %d, want 0", count)
	}
	for seat := 0; seat < 2; seat++ {
		status, data = battleTeamGet(t, h, alice, battleID, seat)
		expectStatus(t, "team fetch before barrier", status, http.StatusConflict, data)
		assertErrorCode(t, "team fetch before barrier", data, status, "setup_pending")
	}

	// An exact setup retry is inert; changed bytes conflict.
	setupKey := randomKey(t)
	status, data = battleSetupRaw(t, h, bob, battleID, battleSetupBody(team1), setupKey)
	expectStatus(t, "exact setup retry", status, http.StatusOK, data)
	changedTeam := team1
	if raw, err := base64.StdEncoding.DecodeString(team1.TeamBase64); err == nil {
		raw[0] ^= 0xff
		changedTeam.TeamBase64 = base64.StdEncoding.EncodeToString(raw)
		changedTeam.SHA256 = sha256Hex(raw)
	}
	status, data = battleSetupRaw(t, h, bob, battleID, battleSetupBody(changedTeam), randomKey(t))
	expectStatus(t, "changed setup", status, http.StatusConflict, data)
	assertErrorCode(t, "changed setup", data, status, "submission_conflict")

	// The last setup releases the barrier exactly once.
	mustBattleSetup(t, h, alice, battleID, 0)
	view, snapshotData = mustBattleSnapshot(t, h, bob, battleID)
	if view.Phase != "boundary" || view.Setup == nil {
		t.Fatalf("snapshot after setup barrier = %+v", view)
	}
	if view.Setup.TeamSchema != "gen4-team-v2" || len(view.Setup.Teams) != 2 {
		t.Fatalf("released setup = %+v", view.Setup)
	}
	for seat, team := range []battleTeamFixture{team0, team1} {
		got := view.Setup.Teams[seat]
		if got.Seat != seat || got.SHA256 != team.SHA256 || got.TeamSchema != "gen4-team-v2" {
			t.Errorf("released team %d = %+v, want fixture digest", seat, got)
		}
		if got.Diagnostics == nil {
			t.Errorf("released team %d carries no diagnostics", seat)
		}
	}
	if view.Setup.RNG == nil || view.Setup.RNG.Algorithm != "gen4-lcrng" {
		t.Fatalf("released rng = %+v", view.Setup.RNG)
	}
	assertSeedIsUint32(t, view.Setup.RNG.Seed)
	assertAbsentFromBytes(t, "snapshot after setup barrier", snapshotData, team0.TeamBase64, team1.TeamBase64)
	if count := countBattleEvents(battleEvents(t, h, alice), "battle_setup", battleID); count != 1 {
		t.Fatalf("battle_setup events = %d, want exactly 1", count)
	}
	setupEvent := findBattleEvent(battleEvents(t, h, bob), "battle_setup", battleID)
	if setupEvent == nil {
		t.Fatal("bob never received battle_setup")
	}
	eventBytes, _ := json.Marshal(setupEvent.Payload)
	assertAbsentFromBytes(t, "setup event", eventBytes, team0.TeamBase64, team1.TeamBase64, "synthetic-client-0", "synthetic-client-1")

	// Released teams are fetchable seat by seat, whole, within the
	// single-team response bound, by bound members only.
	for _, p := range players {
		for seat := 0; seat < 2; seat++ {
			status, data = battleTeamGet(t, h, p, battleID, seat)
			expectStatus(t, "fetch released team", status, http.StatusOK, data)
			if len(data) > 96<<10 {
				t.Fatalf("team response = %d bytes, want within 96 KiB", len(data))
			}
			var got struct {
				Seat       int    `json:"seat"`
				TeamSchema string `json:"team_schema"`
				TeamBase64 string `json:"team_base64"`
				SHA256     string `json:"sha256"`
			}
			decodeInto(t, data, &got)
			want := []battleTeamFixture{team0, team1}[seat]
			if got.Seat != seat || got.TeamBase64 != want.TeamBase64 || got.SHA256 != want.SHA256 || got.TeamSchema != "gen4-team-v2" {
				t.Errorf("team %d fetch = %+v", seat, got)
			}
		}
	}
	status, data = battleTeamGet(t, h, stranger, battleID, 0)
	expectStatus(t, "stranger team fetch", status, http.StatusNotFound, data)
	status, data = battleTeamGet(t, h, alice, battleID, 7)
	if status == http.StatusOK {
		t.Fatalf("fetch of nonexistent seat succeeded: %s", data)
	}

	// Boundary 0: seat 1 reports first; nothing is agreed and no
	// choice is accepted until seat 0 reports the same agreement.
	sharedHash := battleStateHash("boundary-0")
	next0 := battleDecisionNext("batch-0", []int{0, 1})
	status, data = battleBoundaryRaw(t, h, bob, battleID, "0", sharedHash, "3", next0)
	expectStatus(t, "bob boundary 0", status, http.StatusOK, data)
	view, _ = mustBattleSnapshot(t, h, alice, battleID)
	if view.AgreedNext != nil || len(view.SubmittedSlots) != 1 || view.SubmittedSlots[0] != 1 {
		t.Fatalf("snapshot after one boundary report = %+v, want unagreed [1]", view)
	}
	choice0, choice1 := loadBattleChoice(t, 0), loadBattleChoice(t, 1)
	status, data = battleChoiceRaw(t, h, alice, battleID, "0", "batch-0", choice0.ChoicesBase64, choice0.SHA256)
	expectStatus(t, "choice before boundary agreement", status, http.StatusConflict, data)
	// Exact boundary retry is inert; a changed report conflicts;
	// a future boundary is out of order.
	status, data = battleBoundaryRaw(t, h, bob, battleID, "0", sharedHash, "3", next0)
	expectStatus(t, "exact boundary retry", status, http.StatusOK, data)
	if count := countBattleEvents(battleEvents(t, h, alice), "battle_boundary", battleID); count != 0 {
		t.Fatalf("battle_boundary events before agreement = %d, want 0", count)
	}
	status, data = battleBoundaryRaw(t, h, bob, battleID, "0", battleStateHash("changed"), "3", next0)
	expectStatus(t, "changed boundary report", status, http.StatusConflict, data)
	assertErrorCode(t, "changed boundary report", data, status, "submission_conflict")
	status, data = battleBoundaryRaw(t, h, alice, battleID, "9", sharedHash, "3", next0)
	expectStatus(t, "future boundary", status, http.StatusConflict, data)
	assertErrorCode(t, "future boundary", data, status, "boundary_out_of_order")

	status, data = battleBoundaryRaw(t, h, alice, battleID, "0", sharedHash, "3", next0)
	expectStatus(t, "alice boundary 0", status, http.StatusOK, data)
	view, _ = mustBattleSnapshot(t, h, bob, battleID)
	if view.Phase != "choices" || view.AgreedNext == nil || view.AgreedNext.BatchID != "batch-0" {
		t.Fatalf("snapshot after boundary agreement = %+v", view)
	}
	if count := countBattleEvents(battleEvents(t, h, alice), "battle_boundary", battleID); count != 1 {
		t.Fatalf("battle_boundary events = %d, want exactly 1", count)
	}

	// Sealed choices: seat 1 first, nothing escapes, then seat 0
	// completes the batch and exactly one release is published.
	status, data = battleChoiceRaw(t, h, bob, battleID, "0", "batch-0", choice1.ChoicesBase64, choice1.SHA256)
	expectStatus(t, "bob choice", status, http.StatusOK, data)
	view, snapshotData = mustBattleSnapshot(t, h, alice, battleID)
	if len(view.SubmittedSlots) != 1 || view.SubmittedSlots[0] != 1 {
		t.Fatalf("submitted_slots after one choice = %v, want [1]", view.SubmittedSlots)
	}
	assertAbsentFromBytes(t, "snapshot with pending choice", snapshotData, choice1.ChoicesBase64, choice1.SHA256)
	assertAbsentFromBytes(t, "events with pending choice", battleEventsBytes(t, h, alice), choice1.ChoicesBase64, choice1.SHA256)
	if count := countBattleEvents(battleEvents(t, h, alice), "battle_choices", battleID); count != 0 {
		t.Fatalf("battle_choices events before release = %d, want 0", count)
	}
	status, data = battleChoiceRaw(t, h, alice, battleID, "0", "batch-0", choice0.ChoicesBase64, choice0.SHA256)
	expectStatus(t, "alice choice completes batch", status, http.StatusOK, data)
	view, _ = mustBattleSnapshot(t, h, alice, battleID)
	if view.Phase != "boundary" || view.Boundary != "1" {
		t.Fatalf("snapshot after release = %+v, want boundary 1", view)
	}
	if count := countBattleEvents(battleEvents(t, h, bob), "battle_choices", battleID); count != 1 {
		t.Fatalf("battle_choices events = %d, want exactly 1", count)
	}
	release := findBattleEvent(battleEvents(t, h, bob), "battle_choices", battleID)
	releaseChoices, _ := release.Payload["choices"].([]any)
	if len(releaseChoices) != 2 {
		t.Fatalf("release choices = %v, want both seats in order", release.Payload["choices"])
	}

	// The immediately previous boundary still accepts exact
	// retries without a second release.
	status, data = battleBoundaryRaw(t, h, alice, battleID, "0", sharedHash, "3", next0)
	expectStatus(t, "previous boundary exact retry", status, http.StatusOK, data)
	status, data = battleChoiceRaw(t, h, bob, battleID, "0", "batch-0", choice1.ChoicesBase64, choice1.SHA256)
	expectStatus(t, "previous choices exact retry", status, http.StatusOK, data)
	if count := countBattleEvents(battleEvents(t, h, alice), "battle_choices", battleID); count != 1 {
		t.Fatalf("battle_choices events after retries = %d, want 1", count)
	}

	// Forced-switch boundary: only seat 1 is required. Seat 0
	// still reports and compares, but must not submit a choice or
	// be made to pass.
	next1 := battleDecisionNext("batch-1", []int{1})
	mustBattleBoundaries(t, h, players, battleID, "1", battleStateHash("boundary-1"), "11", next1)
	seat0ChoiceB64, seat0ChoiceHash := battleChoiceParts(battlePayload("synthetic-seat0-must-not-submit-", 128))
	status, data = battleChoiceRaw(t, h, alice, battleID, "1", "batch-1", seat0ChoiceB64, seat0ChoiceHash)
	expectStatus(t, "nonrequired seat choice", status, http.StatusConflict, data)
	mustBattleChoice(t, h, bob, battleID, "1", "batch-1", battlePayload("synthetic-forced-switch-seat1-", 256))
	view, _ = mustBattleSnapshot(t, h, alice, battleID)
	if view.Boundary != "2" {
		t.Fatalf("snapshot after forced switch release = %+v, want boundary 2", view)
	}

	// Both clients agree on the end at boundary 2.
	next2 := battleEndedNext(sidePtr(0), "win")
	mustBattleBoundaries(t, h, players, battleID, "2", battleStateHash("boundary-2"), "42", next2)
	view, _ = mustBattleSnapshot(t, h, alice, battleID)
	assertBattleResult(t, view, "finished", "win", sidePtr(0))
	if view.Result.Boundary != "2" {
		t.Fatalf("result boundary = %q, want 2", view.Result.Boundary)
	}
	if count := countBattleEvents(battleEvents(t, h, bob), "battle_terminal", battleID); count != 1 {
		t.Fatalf("battle_terminal events = %d, want exactly 1", count)
	}

	// Terminal battles refuse further inputs with the frozen result.
	status, data = battleBoundaryRaw(t, h, alice, battleID, "2", battleStateHash("boundary-2"), "42", next2)
	expectStatus(t, "boundary after terminal", status, http.StatusConflict, data)
	assertErrorCode(t, "boundary after terminal", data, status, "battle_terminal")
	status, data = battleSetupRaw(t, h, alice, battleID, battleSetupBody(team0), randomKey(t))
	expectStatus(t, "setup after terminal", status, http.StatusConflict, data)
	assertErrorCode(t, "setup after terminal", data, status, "battle_terminal")

	// The session is closed, both presences remain in their
	// facility, and durable saves never moved.
	for _, p := range players {
		own := mustOwnPresence(t, h, p.acct.DeviceToken)
		if own.Presence == nil || own.Presence.SessionID != nil || own.Presence.Facility != "union_room" {
			t.Fatalf("presence after battle = %+v, want facility presence with no session", own.Presence)
		}
	}
	assertPayload(t, mustBattleSave(t, h, alice.acct.DeviceToken, alice.playthrough), []byte("alice-save-before-battle"))
	assertPayload(t, mustBattleSave(t, h, bob.acct.DeviceToken, bob.playthrough), []byte("bob-save-before-battle"))
	if got := mustBattleSave(t, h, alice.acct.DeviceToken, alice.playthrough); got.Revision != aliceSave.Revision || got.SHA256 != aliceSave.SHA256 {
		t.Errorf("alice save moved during battle: %+v -> %+v", aliceSave, got)
	}
	if got := mustBattleSave(t, h, bob.acct.DeviceToken, bob.playthrough); got.Revision != bobSave.Revision || got.SHA256 != bobSave.SHA256 {
		t.Errorf("bob save moved during battle")
	}
}

// mustBattleSave reads a save through the rate-limit-retrying
// battle transport: long battles legitimately exhaust command
// buckets, and a 429 asserts nothing about durable save state.
func mustBattleSave(t *testing.T, h *svcHandle, token, saveID string) saveView {
	t.Helper()
	status, data := battleDo(t, h, http.MethodGet, "/v1/saves/"+saveID, nil, token)
	expectStatus(t, "get save after battle", status, http.StatusOK, data)
	var view saveView
	decodeInto(t, data, &view)
	return view
}

func assertSeedIsUint32(t *testing.T, raw any) {
	t.Helper()
	value, ok := raw.(float64)
	if !ok {
		t.Fatalf("seed %v (%T) is not a bare JSON number", raw, raw)
	}
	if value < 0 || value > 4294967295 || value != float64(uint32(value)) {
		t.Fatalf("seed %v is not a uint32 value", value)
	}
}

// Battle creation from a frozen non-battle session is refused
// before any reservation, including when the trade participants
// happen to disagree on battle engines: a trade session kind can
// never launder engine equality into a battle.
func TestBattleCreationRejectsNonBattleSession(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-trade-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "bob-trade-phone", "Bobby")

	mustJoinPresence(t, h, alice, "union_room", tradeAdvertisementMap("gen4-trade-v1"))
	mustJoinPresence(t, h, bob, "union_room", tradeAdvertisementMap("gen4-trade-v1"))
	frozen := startFrozenPair(t, h, alice, bob, "union_room", "trade", "trade", "private")

	battleID := uuidpkg.New().String()
	status, data := battleCreateRaw(t, h, alice, frozen, battleID, randomKey(t))
	expectStatus(t, "battle from trade session", status, http.StatusConflict, data)
	assertErrorCode(t, "battle from trade session", data, status, "session_kind_mismatch")
	status, data, _ = battleSnapshot(t, h, alice, battleID)
	expectStatus(t, "rejected battle snapshot", status, http.StatusNotFound, data)
	if count := countBattleEvents(battleEvents(t, h, alice), "battle_created", battleID); count != 0 {
		t.Fatalf("battle_created events for rejected battle = %d, want 0", count)
	}
	status, data, sessionView := getSession(t, h, alice, frozen.sessionID)
	expectStatus(t, "trade session after rejected battle", status, http.StatusOK, data)
	if sessionView.State != "active" || sessionView.OperationID != nil {
		t.Fatalf("trade session disturbed by rejected battle: %+v", sessionView)
	}
	status, data = deleteSession(t, h, alice, frozen.sessionID)
	expectStatus(t, "close trade session", status, http.StatusNoContent, data)

	// The same refusal holds when the two trade participants
	// advertised different battle engines.
	mustSetAdvertisement(t, h, alice, battleAdvertisementMap("engine-alpha", "1", "gen4-trade-v1"))
	mustSetAdvertisement(t, h, bob, battleAdvertisementMap("engine-beta", "9", "gen4-trade-v1"))
	frozen2 := startFrozenPair(t, h, alice, bob, "union_room", "trade", "trade", "private")
	battleID2 := uuidpkg.New().String()
	status, data = battleCreateRaw(t, h, bob, frozen2, battleID2, randomKey(t))
	expectStatus(t, "battle from mismatched-engine trade session", status, http.StatusConflict, data)
	assertErrorCode(t, "battle from mismatched-engine trade session", data, status, "session_kind_mismatch")
	status, data, _ = battleSnapshot(t, h, bob, battleID2)
	expectStatus(t, "second rejected battle snapshot", status, http.StatusNotFound, data)
}

// startBattlePair advertises exactly one mutually accepted rule
// and drives a two-player group to a frozen battle session.
func startBattlePair(t *testing.T, h *svcHandle, leader, member *onlinePlayer, facility, format, rule string) frozenPair {
	t.Helper()
	ad := battleAdvertisementMap("synthetic-engine", "1", rule)
	mustSetAdvertisement(t, h, leader, ad)
	mustSetAdvertisement(t, h, member, ad)
	return startFrozenPair(t, h, leader, member, facility, "battle", format, "private")
}

// runMiniBattle plays one complete two-controller battle to an
// agreed draw through the shared relay, whatever the format.
func runMiniBattle(t *testing.T, h *svcHandle, players []*onlinePlayer, frozen frozenPair, format string) battleSnapshotView {
	t.Helper()
	assertContractTopology(t, frozen.contract, format, expectedTopology(format))
	battleID := uuidpkg.New().String()
	mustBattleCreate(t, h, players[0], frozen, battleID)
	for seat, p := range players {
		mustBattleSetup(t, h, p, battleID, seat)
	}
	next0 := battleDecisionNext("matrix-batch-0", []int{0, 1})
	mustBattleBoundaries(t, h, players, battleID, "0", battleStateHash("matrix-"+format+"-0"), "5", next0)
	for seat, p := range players {
		marker := fmt.Sprintf("synthetic-%s-seat%d-multi-actor-", format, seat)
		mustBattleChoice(t, h, p, battleID, "0", "matrix-batch-0", battlePayload(marker, 1024))
	}
	next1 := battleEndedNext(nil, "draw")
	mustBattleBoundaries(t, h, players, battleID, "1", battleStateHash("matrix-"+format+"-1"), "9", next1)
	view, _ := mustBattleSnapshot(t, h, players[1], battleID)
	assertBattleResult(t, view, "finished", "draw", nil)
	if view.Contract.Format != format || view.Contract.Kind != "battle" {
		t.Fatalf("mini battle contract = %+v, want battle format %s", view.Contract, format)
	}
	return view
}

// One four-controller battle exercises subset decisions with no
// early reveal and side-based forfeit, then every two-controller
// structural format runs through the same relay owner.
func TestBattleFourControllerMultiAndFormatMatrix(t *testing.T) {
	h, accounts := createAccountsBatched(t, startSvc(t, t.TempDir(), nil), [][2]string{
		{"UnionA", "m-union-a-phone"},
		{"UnionB", "m-union-b-phone"},
		{"WifiA", "m-wifi-a-phone"},
		{"WifiB", "m-wifi-b-phone"},
		{"ColA", "m-col-a-phone"},
		{"ColB", "m-col-b-phone"},
		{"ColC", "m-col-c-phone"},
		{"ColD", "m-col-d-phone"},
	})
	player := func(i int, trainer string) *onlinePlayer {
		return &onlinePlayer{acct: accounts[i], playthrough: uuidpkg.New().String(), extraSave: uuidpkg.New().String(), trainer: trainer}
	}
	unionA, unionB := player(0, "MUAlpha"), player(1, "MUBravo")
	wifiA, wifiB := player(2, "MWAlpha"), player(3, "MWBravo")
	registerMutual(t, h, wifiA, wifiB)
	colA, colB, colC, colD := player(4, "MCAlpha"), player(5, "MCBravo"), player(6, "MCCharl"), player(7, "MCDelta")
	colPlayers := []*onlinePlayer{colA, colB, colC, colD}

	// The Colosseum pair carries a save across the whole scenario:
	// no battle in any format may move it.
	mustPutSave(t, h, colA.acct, colA.playthrough, randomKey(t), saveBody(t, "0", "0", []byte("colosseum-save-anchor")))
	colSave := mustGetSave(t, h, colA.acct.DeviceToken, colA.playthrough, "")

	mustJoinPresence(t, h, unionA, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, unionB, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, wifiA, "wifi_club", defaultBattleAdvertisement())
	mustJoinPresence(t, h, wifiB, "wifi_club", defaultBattleAdvertisement())
	for _, p := range colPlayers {
		mustJoinPresence(t, h, p, "colosseum", defaultBattleAdvertisement())
	}

	// --- Four-controller Multi ---
	frozen := startFrozenPublic(t, h, colA, []*onlinePlayer{colB, colC, colD}, "colosseum", "battle", "multi")
	assertContractTopology(t, frozen.contract, "multi", expectedTopology("multi"))
	battleID := uuidpkg.New().String()
	// Any bound controller may start the battle.
	mustBattleCreate(t, h, colC, frozen, battleID)

	teams := make([]battleTeamFixture, 4)
	for seat := range teams {
		teams[seat] = loadBattleTeam(t, seat)
	}
	for seat := 0; seat < 3; seat++ {
		mustBattleSetup(t, h, colPlayers[seat], battleID, seat)
	}
	view, snapshotData := mustBattleSnapshot(t, h, colD, battleID)
	if view.Phase != "setup" || view.Setup != nil || len(view.SubmittedSlots) != 3 {
		t.Fatalf("snapshot after 3 of 4 setups = %+v", view)
	}
	secrets := []string{}
	for seat := 0; seat < 3; seat++ {
		secrets = append(secrets, teams[seat].TeamBase64, teams[seat].SHA256)
	}
	assertAbsentFromBytes(t, "multi snapshot before barrier", snapshotData, secrets...)
	assertAbsentFromBytes(t, "multi events before barrier", battleEventsBytes(t, h, colD), secrets...)
	if count := countBattleEvents(battleEvents(t, h, colA), "battle_setup", battleID); count != 0 {
		t.Fatalf("multi battle_setup events before barrier = %d, want 0", count)
	}
	status, data := battleTeamGet(t, h, colA, battleID, 0)
	expectStatus(t, "multi team fetch before barrier", status, http.StatusConflict, data)
	assertErrorCode(t, "multi team fetch before barrier", data, status, "setup_pending")

	mustBattleSetup(t, h, colD, battleID, 3)
	view, _ = mustBattleSnapshot(t, h, colA, battleID)
	if view.Setup == nil || view.Setup.RNG == nil || len(view.Setup.Teams) != 4 {
		t.Fatalf("multi released setup = %+v", view.Setup)
	}
	for seat := 0; seat < 4; seat++ {
		status, data = battleTeamGet(t, h, colPlayers[(seat+1)%4], battleID, seat)
		expectStatus(t, "multi fetch released team", status, http.StatusOK, data)
		if len(data) > 96<<10 {
			t.Fatalf("multi team response = %d bytes, want within 96 KiB", len(data))
		}
		var got struct {
			Seat       int    `json:"seat"`
			TeamBase64 string `json:"team_base64"`
			SHA256     string `json:"sha256"`
		}
		decodeInto(t, data, &got)
		if got.Seat != seat || got.TeamBase64 != teams[seat].TeamBase64 || got.SHA256 != teams[seat].SHA256 {
			t.Errorf("multi team %d fetch = %+v", seat, got)
		}
	}

	// Boundary 0 requires all four reports even though only seat 2
	// must submit a choice.
	next0 := battleDecisionNext("multi-batch-0", []int{2})
	for seat := 0; seat < 3; seat++ {
		status, data = battleBoundaryRaw(t, h, colPlayers[seat], battleID, "0", battleStateHash("multi-0"), "4", next0)
		expectStatus(t, "multi boundary report", status, http.StatusOK, data)
	}
	view, _ = mustBattleSnapshot(t, h, colD, battleID)
	if view.AgreedNext != nil || view.Phase != "boundary" {
		t.Fatalf("multi snapshot after 3 boundary reports = %+v, want unagreed", view)
	}
	status, data = battleBoundaryRaw(t, h, colD, battleID, "0", battleStateHash("multi-0"), "4", next0)
	expectStatus(t, "multi fourth boundary report", status, http.StatusOK, data)
	seat2Choice := battlePayload("synthetic-multi-seat2-sealed-", 512)
	seat2B64, seat2Hash := battleChoiceParts(seat2Choice)
	status, data = battleChoiceRaw(t, h, colA, battleID, "0", "multi-batch-0", seat2B64, seat2Hash)
	expectStatus(t, "nonrequired multi seat choice", status, http.StatusConflict, data)
	mustBattleChoice(t, h, colC, battleID, "0", "multi-batch-0", seat2Choice)
	view, _ = mustBattleSnapshot(t, h, colA, battleID)
	if view.Boundary != "1" {
		t.Fatalf("multi snapshot after seat2 release = %+v, want boundary 1", view)
	}

	// Boundary 1 requires seats 0 and 3; seat 3 answers first and
	// nothing escapes until seat 0 completes the subset.
	next1 := battleDecisionNext("multi-batch-1", []int{0, 3})
	mustBattleBoundaries(t, h, colPlayers, battleID, "1", battleStateHash("multi-1"), "8", next1)
	seat3Choice := battlePayload("synthetic-multi-seat3-sealed-", 512)
	seat3B64, seat3Hash := battleChoiceParts(seat3Choice)
	status, data = battleChoiceRaw(t, h, colD, battleID, "1", "multi-batch-1", seat3B64, seat3Hash)
	expectStatus(t, "multi seat3 choice", status, http.StatusOK, data)
	view, snapshotData = mustBattleSnapshot(t, h, colB, battleID)
	if len(view.SubmittedSlots) != 1 || view.SubmittedSlots[0] != 3 {
		t.Fatalf("multi submitted_slots = %v, want [3]", view.SubmittedSlots)
	}
	assertAbsentFromBytes(t, "multi snapshot with pending seat3 choice", snapshotData, seat3B64, seat3Hash)
	assertAbsentFromBytes(t, "multi events with pending seat3 choice", battleEventsBytes(t, h, colB), seat3B64, seat3Hash)
	if count := countBattleEvents(battleEvents(t, h, colB), "battle_choices", battleID); count != 1 {
		t.Fatalf("multi release events before subset complete = %d, want only the earlier release", count)
	}
	mustBattleChoice(t, h, colA, battleID, "1", "multi-batch-1", battlePayload("synthetic-multi-seat0-choice-", 512))
	view, _ = mustBattleSnapshot(t, h, colA, battleID)
	if view.Boundary != "2" {
		t.Fatalf("multi snapshot after subset release = %+v, want boundary 2", view)
	}

	// Boundary 2 requires all four seats.
	next2 := battleDecisionNext("multi-batch-2", []int{0, 1, 2, 3})
	mustBattleBoundaries(t, h, colPlayers, battleID, "2", battleStateHash("multi-2"), "12", next2)
	for seat, p := range colPlayers {
		mustBattleChoice(t, h, p, battleID, "2", "multi-batch-2", battlePayload(fmt.Sprintf("synthetic-multi-all-seat%d-", seat), 256))
	}
	view, _ = mustBattleSnapshot(t, h, colA, battleID)
	if view.Boundary != "3" {
		t.Fatalf("multi snapshot after all-four release = %+v, want boundary 3", view)
	}

	// Seat 2 (side 0) forfeits: the opposing side wins, not a seat.
	status, data = battleDo(t, h, http.MethodPost, "/v1/battles/"+battleID+"/forfeit", []byte(`{}`), colC.acct.DeviceToken)
	expectStatus(t, "multi forfeit", status, http.StatusOK, data)
	view, _ = mustBattleSnapshot(t, h, colB, battleID)
	assertBattleResult(t, view, "forfeit", "forfeit", sidePtr(1))
	for _, p := range colPlayers {
		own := mustOwnPresence(t, h, p.acct.DeviceToken)
		if own.Presence == nil || own.Presence.SessionID != nil || own.Presence.Facility != "colosseum" {
			t.Fatalf("multi presence after forfeit = %+v", own.Presence)
		}
	}

	// --- Two-controller format matrix over the same relay ---
	unionFrozen := startBattlePair(t, h, unionA, unionB, "union_room", "single", "gen4-union-single")
	runMiniBattle(t, h, []*onlinePlayer{unionA, unionB}, unionFrozen, "single")

	wifiFrozen := startBattlePair(t, h, wifiA, wifiB, "wifi_club", "single", "gen4-wifi-single-free")
	runMiniBattle(t, h, []*onlinePlayer{wifiA, wifiB}, wifiFrozen, "single")
	wifiFrozen2 := startBattlePair(t, h, wifiA, wifiB, "wifi_club", "double", "gen4-wifi-double-free")
	runMiniBattle(t, h, []*onlinePlayer{wifiA, wifiB}, wifiFrozen2, "double")

	for _, tc := range []struct{ format, rule string }{
		{"single", "gen4-colosseum-single-free"},
		{"double", "gen4-colosseum-double-free"},
		{"mix", "gen4-colosseum-mix-free"},
		{"flat_single", "gen4-colosseum-flat_single-free"},
		{"flat_double", "gen4-colosseum-flat_double-free"},
	} {
		frozen := startBattlePair(t, h, colA, colB, "colosseum", tc.format, tc.rule)
		if frozen.contract.Ruleset != tc.rule {
			t.Fatalf("%s contract ruleset = %q, want %q", tc.format, frozen.contract.Ruleset, tc.rule)
		}
		runMiniBattle(t, h, []*onlinePlayer{colA, colB}, frozen, tc.format)
	}

	// No format mutated durable save state.
	got := mustBattleSave(t, h, colA.acct.DeviceToken, colA.playthrough)
	if got.Revision != colSave.Revision || got.SHA256 != colSave.SHA256 || got.TradeSeq != colSave.TradeSeq {
		t.Fatalf("colosseum save moved across formats: %+v -> %+v", colSave, got)
	}
}

// An incomplete setup set does not reset the phase deadline: once
// the setup phase window closes the battle aborts with no winner
// while refreshed presences survive.
func TestBattlePhaseTimeoutAbortsWithoutWinner(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	clock := installOnlineClock(h)
	alice := newOnlinePlayer(t, h, "Alice", "timeout-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "timeout-bob-phone", "Bobby")
	mustJoinPresence(t, h, alice, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "union_room", defaultBattleAdvertisement())
	frozen := startFrozenPair(t, h, alice, bob, "union_room", "battle", "single", "private")

	battleID := uuidpkg.New().String()
	mustBattleCreate(t, h, alice, frozen, battleID)

	// Halfway through the window both clients stay present and one
	// setup lands. Neither the polls nor the incomplete submission
	// may extend the phase deadline.
	clock.Advance(60 * time.Second)
	pollEventsOnce(t, h, alice, "0", 0)
	pollEventsOnce(t, h, bob, "0", 0)
	mustBattleSetup(t, h, alice, battleID, 0)

	clock.Advance(61 * time.Second)
	view := waitBattleTerminal(t, h, bob, battleID)
	assertBattleResult(t, view, "aborted", "battle_timeout", nil)

	for _, p := range []*onlinePlayer{alice, bob} {
		own := mustOwnPresence(t, h, p.acct.DeviceToken)
		if own.Presence == nil || own.Presence.SessionID != nil || own.Presence.Facility != "union_room" {
			t.Fatalf("presence after timeout = %+v, want live facility presence", own.Presence)
		}
	}
}

// Session loss and device revocation terminate a battle as an
// abort with no winner, discard the pending sealed choice, reject
// the revoked credential, and leave the other presence intact.
func TestBattleSessionCloseAndRevocationAbort(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "close-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "close-bob-phone", "Bobby")
	mustJoinPresence(t, h, alice, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "union_room", defaultBattleAdvertisement())
	players := []*onlinePlayer{alice, bob}

	startPendingBattle := func() (frozenPair, string, string, string) {
		t.Helper()
		frozen := startFrozenPair(t, h, alice, bob, "union_room", "battle", "single", "private")
		battleID := uuidpkg.New().String()
		mustBattleCreate(t, h, alice, frozen, battleID)
		mustBattleSetup(t, h, alice, battleID, 0)
		mustBattleSetup(t, h, bob, battleID, 1)
		mustBattleBoundaries(t, h, players, battleID, "0", battleStateHash("pending-choice"), "2", battleDecisionNext("pending-batch", []int{0, 1}))
		b64, hash := battleChoiceParts(battlePayload("synthetic-pending-choice-secret-", 256))
		status, data := battleChoiceRaw(t, h, alice, battleID, "0", "pending-batch", b64, hash)
		expectStatus(t, "submit pending choice", status, http.StatusOK, data)
		return frozen, battleID, b64, hash
	}

	// Session close first.
	frozen, battleID, pendingB64, pendingHash := startPendingBattle()
	status, data := deleteSession(t, h, bob, frozen.sessionID)
	expectStatus(t, "close battle session", status, http.StatusNoContent, data)
	view, _ := mustBattleSnapshot(t, h, alice, battleID)
	assertBattleResult(t, view, "aborted", "session_closed", nil)
	_, reportData, _ := battleReportGet(t, h, alice, battleID)
	assertAbsentFromBytes(t, "report after session close", reportData, pendingB64, pendingHash)
	for _, p := range players {
		own := mustOwnPresence(t, h, p.acct.DeviceToken)
		if own.Presence == nil || own.Presence.SessionID != nil {
			t.Fatalf("presence after session close = %+v", own.Presence)
		}
	}

	// Revocation of the bound device mid-battle.
	_, battleID2, pendingB64, pendingHash := startPendingBattle()
	status, _, data, _ = h.doRaw(http.MethodDelete, "/v1/devices/"+bob.acct.DeviceID, nil, authHeaders(bob.acct.DeviceToken, h.epoch))
	expectStatus(t, "revoke bound device", status, http.StatusNoContent, data)
	status, data, _ = battleSnapshot(t, h, bob, battleID2)
	expectStatus(t, "revoked device battle read", status, http.StatusUnauthorized, data)
	view, _ = mustBattleSnapshot(t, h, alice, battleID2)
	assertBattleResult(t, view, "aborted", "session_closed", nil)
	_, reportData, _ = battleReportGet(t, h, alice, battleID2)
	assertAbsentFromBytes(t, "report after revocation", reportData, pendingB64, pendingHash)
	own := mustOwnPresence(t, h, alice.acct.DeviceToken)
	if own.Presence == nil || own.Presence.SessionID != nil {
		t.Fatalf("alice presence after bob revocation = %+v", own.Presence)
	}
}

// A client whose buffered event history has been evicted loses
// the battle explicitly: the poll reports the expired cursor and
// the battle terminates with no winner and no snapshot-based
// continuation.
func TestBattleHistoryLossTerminates(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "hist-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "hist-bob-phone", "Bobby")
	mustJoinPresence(t, h, alice, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "union_room", defaultBattleAdvertisement())
	frozen := startFrozenPair(t, h, alice, bob, "union_room", "battle", "single", "private")
	players := []*onlinePlayer{alice, bob}

	battleID := uuidpkg.New().String()
	mustBattleCreate(t, h, alice, frozen, battleID)
	mustBattleSetup(t, h, alice, battleID, 0)
	mustBattleSetup(t, h, bob, battleID, 1)

	// Fat sealed batches fill the retained event window while
	// Alice never polls; her cursor at 0 is then stranded.
	for cycle := 0; cycle < 30; cycle++ {
		boundary := strconv.Itoa(cycle)
		batch := fmt.Sprintf("history-batch-%d", cycle)
		mustBattleBoundaries(t, h, players, battleID, boundary, battleStateHash("history-"+boundary), boundary, battleDecisionNext(batch, []int{0, 1}))
		for seat, p := range players {
			marker := fmt.Sprintf("synthetic-history-cycle%d-seat%d-", cycle, seat)
			mustBattleChoice(t, h, p, battleID, boundary, batch, battlePayload(marker, 8<<10))
		}
	}

	status, _, data := onlineDo(t, h, http.MethodGet, pollEventsPath(alice.presenceID, "0", 0), nil, readHeaders(alice.acct.DeviceToken))
	expectStatus(t, "poll with stranded cursor", status, http.StatusGone, data)
	assertErrorCode(t, "poll with stranded cursor", data, status, "event_cursor_expired")

	view := waitBattleTerminal(t, h, bob, battleID)
	assertBattleResult(t, view, "aborted", "battle_history_lost", nil)

	status, data = battleSetupRaw(t, h, alice, battleID, battleSetupBody(loadBattleTeam(t, 0)), randomKey(t))
	expectStatus(t, "setup after history loss", status, http.StatusConflict, data)
	assertErrorCode(t, "setup after history loss", data, status, "battle_terminal")
}

// Process restart loses volatile battle coordination entirely
// under a new boot identity; durable saves are untouched.
func TestBattleRestartLosesBattle(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "restart-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "restart-bob-phone", "Bobby")
	mustPutSave(t, h, alice.acct, alice.playthrough, randomKey(t), saveBody(t, "0", "0", []byte("alice-save-across-restart")))
	before := mustGetSave(t, h, alice.acct.DeviceToken, alice.playthrough, "")
	mustJoinPresence(t, h, alice, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "union_room", defaultBattleAdvertisement())
	frozen := startFrozenPair(t, h, alice, bob, "union_room", "battle", "single", "private")

	battleID := uuidpkg.New().String()
	mustBattleCreate(t, h, alice, frozen, battleID)
	mustBattleSetup(t, h, alice, battleID, 0)
	view, _ := mustBattleSnapshot(t, h, alice, battleID)
	bootBefore := view.BootID

	h = h.restartSvc(t)

	status, data, _ := battleSnapshot(t, h, alice, battleID)
	expectStatus(t, "battle snapshot after restart", status, http.StatusNotFound, data)
	assertErrorCode(t, "battle snapshot after restart", data, status, "battle_unknown")
	status, data, _ = battleReportGet(t, h, alice, battleID)
	if status != http.StatusNotFound {
		t.Fatalf("report after restart = %d, want 404 (body: %s)", status, data)
	}
	status, _, infoData, _ := h.doRaw(http.MethodGet, "/v1/info", nil, nil)
	expectStatus(t, "info after restart", status, http.StatusOK, infoData)
	var info infoResponse
	decodeInto(t, infoData, &info)
	if info.BootID == "" || info.BootID == bootBefore {
		t.Fatalf("boot id after restart = %q, want fresh (was %q)", info.BootID, bootBefore)
	}
	own := mustOwnPresence(t, h, alice.acct.DeviceToken)
	if own.Presence != nil {
		t.Fatalf("presence survived restart: %+v", own.Presence)
	}
	got := mustGetSave(t, h, alice.acct.DeviceToken, alice.playthrough, "")
	if got.Revision != before.Revision || got.SHA256 != before.SHA256 {
		t.Fatalf("save moved across restart/battle: %+v -> %+v", before, got)
	}
}

// Terminal reports outlive the session for any current device of
// a frozen participant account, then expire from bounded
// retention. Live reads stay bound to the exact device.
func TestBattleTerminalReportReplacementDeviceAndExpiry(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	clock := installOnlineClock(h)
	alice := newOnlinePlayer(t, h, "Alice", "report-alice-phone", "Ally")
	alice.pairSecondDevice(t, h, "alice-second-phone")
	bob := newOnlinePlayer(t, h, "Bob", "report-bob-phone", "Bobby")
	mustJoinPresence(t, h, alice, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "union_room", defaultBattleAdvertisement())
	frozen := startFrozenPair(t, h, alice, bob, "union_room", "battle", "single", "private")

	battleID := uuidpkg.New().String()
	mustBattleCreate(t, h, alice, frozen, battleID)
	mustBattleSetup(t, h, alice, battleID, 0)
	mustBattleSetup(t, h, bob, battleID, 1)

	second := &onlinePlayer{acct: alice.second}
	status, data, _ := battleSnapshot(t, h, second, battleID)
	expectStatus(t, "second device live snapshot", status, http.StatusNotFound, data)
	status, data, _ = battleReportGet(t, h, second, battleID)
	expectStatus(t, "second device live report", status, http.StatusNotFound, data)

	status, data = battleDo(t, h, http.MethodPost, "/v1/battles/"+battleID+"/forfeit", []byte(`{}`), alice.acct.DeviceToken)
	expectStatus(t, "alice forfeit", status, http.StatusOK, data)

	status, data, view := battleSnapshot(t, h, second, battleID)
	expectStatus(t, "second device terminal snapshot", status, http.StatusOK, data)
	assertBattleResult(t, view, "forfeit", "forfeit", sidePtr(1))
	status, data, _ = battleReportGet(t, h, second, battleID)
	expectStatus(t, "second device terminal report", status, http.StatusOK, data)

	// Past the ten-minute retention the report is explicitly gone.
	clock.Advance(601 * time.Second)
	deadline := time.Now().Add(20 * time.Second)
	for {
		status, data, _ = battleReportGet(t, h, second, battleID)
		if status == http.StatusNotFound {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("terminal report never expired (status %d: %s)", status, data)
		}
		time.Sleep(10 * time.Millisecond)
	}
	assertErrorCode(t, "expired terminal report", data, status, "report_expired")
}

// The sealed setup barrier carries the qualified team schema:
// the frozen negotiation stays authoritative over differing
// capability advertisements, diagnostic mod declarations never
// drive matching, no team escapes before the barrier, the old
// team label is refused, and a cooperative Frontier child runs
// through the same sealed contract.
func TestBattleSealedQualifiedTeamSchema(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "sealed-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "sealed-bob-phone", "Bobby")

	teamParts := func(marker string) (string, string) {
		raw := []byte(marker)
		return base64.StdEncoding.EncodeToString(raw), sha256Hex(raw)
	}
	diagnosticsFor := func(modID string) map[string]any {
		return map[string]any{
			"client_version": "synthetic-client",
			"client_commit":  nil,
			"mods":           []any{map[string]string{"id": modID, "version": "1"}},
		}
	}
	setupBodyFor := func(schema, teamB64, hash string, diagnostics map[string]any) []byte {
		body, err := json.Marshal(map[string]any{
			"team_schema": schema, "team_base64": teamB64, "sha256": hash, "diagnostics": diagnostics,
		})
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	assertOnlyHardcoreSelected := func(what string, contract sessionContractView) {
		t.Helper()
		if len(contract.Capabilities) != 1 || contract.Capabilities["hardcore"] != "active" {
			t.Errorf("%s capabilities = %v, want only the mutually active hardcore selection", what, contract.Capabilities)
		}
		if contract.Engine == nil || contract.Engine.ID != "synthetic-engine" || contract.Engine.Version != "1" {
			t.Errorf("%s engine = %+v, want the agreed synthetic engine", what, contract.Engine)
		}
	}
	assertDiagnosticsMod := func(what string, diagnostics any, modID string) {
		t.Helper()
		decl, ok := diagnostics.(map[string]any)
		if !ok {
			t.Fatalf("%s diagnostics = %v, want the submitted declaration", what, diagnostics)
		}
		mods, ok := decl["mods"].([]any)
		if !ok || len(mods) != 1 || mods[0].(map[string]any)["id"] != modID {
			t.Fatalf("%s diagnostics mods = %v, want the single %s declaration", what, decl["mods"], modID)
		}
	}
	playSealedBattle := func(what string, p0, p1 *onlinePlayer, frozen frozenPair, battleID string, mod0, mod1 string) {
		t.Helper()
		players := []*onlinePlayer{p0, p1}
		mustBattleCreate(t, h, p0, frozen, battleID)
		team0B64, team0Hash := teamParts("synthetic-sealed-team-seat0-" + battleID[:8])
		team1B64, team1Hash := teamParts("synthetic-sealed-team-seat1-" + battleID[:8])

		// The retired team label is refused before any state moves.
		status, data := battleSetupRaw(t, h, p0, battleID,
			setupBodyFor("gen4-team-v1", team0B64, team0Hash, diagnosticsFor(mod0)), randomKey(t))
		expectStatus(t, what+" setup with the old team label", status, http.StatusBadRequest, data)
		view, _ := mustBattleSnapshot(t, h, p0, battleID)
		if view.Phase != "setup" || len(view.SubmittedSlots) != 0 {
			t.Fatalf("%s: refused old-label setup mutated state: %+v", what, view)
		}

		// Seat 0 seals first: nothing escapes before the barrier.
		status, data = battleSetupRaw(t, h, p0, battleID,
			setupBodyFor("gen4-team-v2", team0B64, team0Hash, diagnosticsFor(mod0)), randomKey(t))
		expectStatus(t, what+" seat 0 v2 setup", status, http.StatusOK, data)
		view, snapshotData := mustBattleSnapshot(t, h, p1, battleID)
		if view.Phase != "setup" || view.Setup != nil || len(view.SubmittedSlots) != 1 || view.SubmittedSlots[0] != 0 {
			t.Fatalf("%s: snapshot before the barrier = %+v, want setup phase holding only seat 0", what, view)
		}
		assertAbsentFromBytes(t, what+" snapshot before barrier", snapshotData, team0B64, team0Hash)
		assertAbsentFromBytes(t, what+" events before barrier", battleEventsBytes(t, h, p1), team0B64, team0Hash)
		status, data = battleTeamGet(t, h, p1, battleID, 0)
		expectStatus(t, what+" team fetch before barrier", status, http.StatusConflict, data)
		assertErrorCode(t, what+" team fetch before barrier", data, status, "setup_pending")

		// Seat 1 completes the seal under a different diagnostic
		// declaration, which is preserved but never matched on.
		status, data = battleSetupRaw(t, h, p1, battleID,
			setupBodyFor("gen4-team-v2", team1B64, team1Hash, diagnosticsFor(mod1)), randomKey(t))
		expectStatus(t, what+" seat 1 v2 setup", status, http.StatusOK, data)
		view, _ = mustBattleSnapshot(t, h, p0, battleID)
		if view.Phase != "boundary" || view.Setup == nil || view.Setup.TeamSchema != "gen4-team-v2" || len(view.Setup.Teams) != 2 {
			t.Fatalf("%s: released setup = %+v, want the v2 barrier release", what, view.Setup)
		}
		for seat, want := range []struct {
			b64, hash, mod string
		}{{team0B64, team0Hash, mod0}, {team1B64, team1Hash, mod1}} {
			got := view.Setup.Teams[seat]
			if got.Seat != seat || got.TeamSchema != "gen4-team-v2" || got.SHA256 != want.hash {
				t.Errorf("%s: released team %d = %+v, want the v2 digest", what, seat, got)
			}
			assertDiagnosticsMod(fmt.Sprintf("%s released team %d", what, seat), got.Diagnostics, want.mod)
		}
		for seat, wantB64 := range []string{team0B64, team1B64} {
			wantHash := []string{team0Hash, team1Hash}[seat]
			status, data = battleTeamGet(t, h, players[seat], battleID, seat)
			expectStatus(t, what+" released team fetch", status, http.StatusOK, data)
			var got struct {
				Seat       int    `json:"seat"`
				TeamSchema string `json:"team_schema"`
				TeamBase64 string `json:"team_base64"`
				SHA256     string `json:"sha256"`
			}
			decodeInto(t, data, &got)
			if got.Seat != seat || got.TeamSchema != "gen4-team-v2" || got.TeamBase64 != wantB64 || got.SHA256 != wantHash {
				t.Errorf("%s: team %d fetch = %+v, want the sealed v2 bytes unchanged", what, seat, got)
			}
		}

		// Ordinary agreed boundary comparison still governs the
		// relay after the seal.
		batch := "sealed-batch-" + battleID[:8]
		mustBattleBoundaries(t, h, players, battleID, "0", battleStateHash(what+"-boundary-0"), "3",
			battleDecisionNext(batch, []int{0, 1}))
		for seat, p := range players {
			mustBattleChoice(t, h, p, battleID, "0", batch,
				battlePayload(fmt.Sprintf("synthetic-sealed-choice-%s-seat%d-", battleID[:8], seat), 256))
		}
		mustBattleBoundaries(t, h, players, battleID, "1", battleStateHash(what+"-boundary-1"), "9",
			battleEndedNext(nil, "draw"))
		view, _ = mustBattleSnapshot(t, h, p1, battleID)
		assertBattleResult(t, view, "finished", "draw", nil)
	}

	// Divergent content advertisements do not block agreement:
	// only the mutually active selection is frozen.
	aliceAd := map[string]any{
		"engine":            map[string]string{"id": "synthetic-engine", "version": "1"},
		"capabilities":      map[string]string{"hardcore": "active", "species.gen5@1": "active", "voice": "supported"},
		"accepted_rulesets": []string{"gen4-union-single"},
	}
	bobAd := map[string]any{
		"engine":            map[string]string{"id": "synthetic-engine", "version": "1"},
		"capabilities":      map[string]string{"hardcore": "active", "species.gen9@1": "active"},
		"accepted_rulesets": []string{"gen4-union-single"},
	}
	mustJoinPresence(t, h, alice, "union_room", aliceAd)
	mustJoinPresence(t, h, bob, "union_room", bobAd)
	frozen := startFrozenPair(t, h, alice, bob, "union_room", "battle", "single", "private")
	assertOnlyHardcoreSelected("live battle contract", frozen.contract)
	playSealedBattle("live battle", alice, bob, frozen, uuidpkg.New().String(), "diagnostic-mod-a", "diagnostic-mod-b")

	// The same sealed contract carries a cooperative Frontier
	// child battle, again under divergent advertisements.
	carol := newOnlinePlayer(t, h, "Carol", "sealed-carol-phone", "Carla")
	dave := newOnlinePlayer(t, h, "Dave", "sealed-dave-phone", "Davy")
	carolAd := map[string]any{
		"engine":            map[string]string{"id": "synthetic-engine", "version": "1"},
		"capabilities":      map[string]string{"hardcore": "active", "species.gen5@1": "active"},
		"accepted_rulesets": []string{"frontier-tower"},
	}
	daveAd := map[string]any{
		"engine":            map[string]string{"id": "synthetic-engine", "version": "1"},
		"capabilities":      map[string]string{"hardcore": "supported", "species.gen9@1": "active"},
		"accepted_rulesets": []string{"frontier-tower"},
	}
	mustJoinPresence(t, h, carol, "battle_frontier", carolAd)
	mustJoinPresence(t, h, dave, "battle_frontier", daveAd)
	frontierFrozen := startFrozenPublic(t, h, carol, []*onlinePlayer{dave}, "battle_frontier", "frontier", "tower")
	assertOnlyHardcoreSelected("frontier contract", frontierFrozen.contract)
	challengeID := uuidpkg.New().String()
	mustFrontierStart(t, h, carol, frontierFrozen, challengeID)
	descriptor := loadFrontierDescriptor(t, "tower")
	batchID, _ := descriptor["batch_id"].(string)
	frontierPlayers := []*onlinePlayer{carol, dave}
	mustFrontierBoundaries(t, h, frontierPlayers, frontierFrozen, challengeID, "0",
		battleStateHash("sealed-frontier-barrier-0"), "3", descriptor)
	for seat, p := range frontierPlayers {
		mustFrontierChoice(t, h, p, frontierFrozen, challengeID, "0", batchID,
			battlePayload(fmt.Sprintf("synthetic-sealed-frontier-choice-seat%d-", seat), 256))
	}
	childID := uuidpkg.New().String()
	mustFrontierBoundaries(t, h, frontierPlayers, frontierFrozen, challengeID, "1",
		battleStateHash("sealed-frontier-barrier-1"), "12", frontierBattleNext(childID, "0"))
	playSealedBattle("frontier child", carol, dave, frontierFrozen, childID, "diagnostic-mod-c", "diagnostic-mod-d")

	status, data, aborted := frontierAbortRaw(t, h, carol, frontierFrozen.sessionID, challengeID, "user_cancel")
	expectStatus(t, "abort frontier challenge after child", status, http.StatusOK, data)
	if aborted.Phase != "terminal" {
		t.Fatalf("frontier challenge after abort = %+v, want terminal", aborted)
	}
}
