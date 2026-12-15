package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// Lower-level checks behind the tower endpoints: typed team
// validation, quota reservation and team caps, concurrent
// creation and terminal races, the leader ceiling, and the
// documented synthetic fixtures.

func towerPublishAttempt(t *testing.T, h *svcHandle, token, challengeID, digest string, body map[string]any) (int, []byte) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return towerSubmitResult(t, h, token, challengeID, raw, uuidpkg.New().String())
}

func TestWifiTowerTeamValidation(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	installGiftClock(h, giftEpoch.Add(4*time.Hour))
	alice := mustCreateAccount(t, h, "ValidAlice", "valid-alice-phone")
	playthroughID := uuidpkg.New().String()

	// Challenge creation itself validates its bounds before any
	// state lands: rank and room ranges, the mode vocabulary,
	// the game mapping, and challenge identity agreement with
	// the idempotency key.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"rank zero", `{"challenge_id":"%s","game_id":"heartgold","rank":0,"room":1,"mode":"ranked","competition_ruleset":"gen4-retail@1","supported_capabilities":[]}`},
		{"rank eleven", `{"challenge_id":"%s","game_id":"heartgold","rank":11,"room":1,"mode":"ranked","competition_ruleset":"gen4-retail@1","supported_capabilities":[]}`},
		{"room zero", `{"challenge_id":"%s","game_id":"heartgold","rank":1,"room":0,"mode":"ranked","competition_ruleset":"gen4-retail@1","supported_capabilities":[]}`},
		{"room fifty-one", `{"challenge_id":"%s","game_id":"heartgold","rank":1,"room":51,"mode":"ranked","competition_ruleset":"gen4-retail@1","supported_capabilities":[]}`},
		{"unknown mode", `{"challenge_id":"%s","game_id":"heartgold","rank":1,"room":1,"mode":"ladder","competition_ruleset":"gen4-retail@1","supported_capabilities":[]}`},
		{"unknown game", `{"challenge_id":"%s","game_id":"emerald","rank":1,"room":1,"mode":"ranked","competition_ruleset":"gen4-retail@1","supported_capabilities":[]}`},
		{"missing ruleset", `{"challenge_id":"%s","game_id":"heartgold","rank":1,"room":1,"mode":"ranked","supported_capabilities":[]}`},
		{"missing supported", `{"challenge_id":"%s","game_id":"heartgold","rank":1,"room":1,"mode":"ranked","competition_ruleset":"gen4-retail@1"}`},
		{"null supported", `{"challenge_id":"%s","game_id":"heartgold","rank":1,"room":1,"mode":"ranked","competition_ruleset":"gen4-retail@1","supported_capabilities":null}`},
		{"unsorted supported", `{"challenge_id":"%s","game_id":"heartgold","rank":1,"room":1,"mode":"ranked","competition_ruleset":"gen4-retail@1","supported_capabilities":["species.gen9@1","species.gen5@1"]}`},
	} {
		challengeID := uuidpkg.New().String()
		status, data := towerPost(t, h, alice.DeviceToken, "/v1/playthroughs/"+playthroughID+"/wifi-tower/challenges",
			[]byte(fmt.Sprintf(tc.body, challengeID)), challengeID)
		if status != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400 (body: %s)", tc.name, status, data)
		}
	}
	mismatchID := uuidpkg.New().String()
	status, data := towerPost(t, h, alice.DeviceToken, "/v1/playthroughs/"+playthroughID+"/wifi-tower/challenges",
		towerCreateBody(t, mismatchID, 1, 1, "ranked"), uuidpkg.New().String())
	if status != http.StatusBadRequest {
		t.Fatalf("challenge id disagreeing with the idempotency key = %d, want 400 (body: %s)", status, data)
	}
	// None of the refused creations left an active challenge.
	status, data, state := towerState(t, h, alice.DeviceToken, playthroughID)
	if status == http.StatusOK {
		if current := towerCurrentChallenge(state); current != "" {
			t.Fatalf("refused creations left active challenge %q", current)
		}
	} else if status != http.StatusNotFound {
		t.Fatalf("state after refused creations = %d (%s), want 404 or an idle state", status, data)
	}

	challengeID := uuidpkg.New().String()
	status, data = towerCreate(t, h, alice.DeviceToken, playthroughID, 1, 1, "ranked", challengeID)
	expectStatus(t, "create validation challenge", status, http.StatusCreated, data)
	digest := towerDigest(towerChallengeObj(giftDecodeObject(t, data)))

	// A ranked challenge may not be created against a rank the
	// server does not currently hold for this playthrough.
	status, data = towerAbandon(t, h, alice.DeviceToken, challengeID, uuidpkg.New().String())
	if status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("abandon validation challenge = %d (body: %s)", status, data)
	}
	staleID := uuidpkg.New().String()
	status, data = towerCreate(t, h, alice.DeviceToken, playthroughID, 2, 1, "ranked", staleID)
	expectStatus(t, "ranked challenge at a stale rank", status, http.StatusConflict, data)
	if code := errorBodyOf(t, data).Code; code != "tower_rank_changed" {
		t.Fatalf("stale-rank creation code = %q, want tower_rank_changed", code)
	}
	// Practice may choose any rank, including a future one.
	status, data = towerCreate(t, h, alice.DeviceToken, playthroughID, 10, 50, "practice", staleID)
	expectStatus(t, "practice challenge at rank ten room fifty", status, http.StatusCreated, data)
	practiceDigest := towerDigest(towerChallengeObj(giftDecodeObject(t, data)))
	status, data = towerAbandon(t, h, alice.DeviceToken, staleID, uuidpkg.New().String())
	if status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("abandon practice challenge = %d (body: %s)", status, data)
	}
	_ = practiceDigest

	// Reopen a ranked challenge for the result-validation table.
	challengeID = uuidpkg.New().String()
	status, data = towerCreate(t, h, alice.DeviceToken, playthroughID, 1, 1, "ranked", challengeID)
	expectStatus(t, "recreate ranked challenge", status, http.StatusCreated, data)
	digest = towerDigest(towerChallengeObj(giftDecodeObject(t, data)))

	baseResult := func() map[string]any {
		return map[string]any{
			"snapshot_sha256": digest,
			"wins":            7,
			"completed":       true,
			"publish":         true,
			"profile":         towerProfile("ValidTrainer"),
			"team":            towerTeam([3]int{25, 133, 150}),
		}
	}
	monAt := func(body map[string]any, index int) map[string]any {
		mons := body["team"].(map[string]any)["mons"].([]any)
		return mons[index].(map[string]any)
	}
	cases := []struct {
		name   string
		mutate func(body map[string]any)
	}{
		{"wrong team schema", func(b map[string]any) { b["team"].(map[string]any)["schema"] = "gen4-tower-team-v1" }},
		{"two mons", func(b map[string]any) {
			team := b["team"].(map[string]any)
			team["mons"] = team["mons"].([]any)[:2]
		}},
		{"four mons", func(b map[string]any) {
			team := b["team"].(map[string]any)
			team["mons"] = append(team["mons"].([]any), towerMon(151, "Extra"))
		}},
		{"species zero", func(b map[string]any) { monAt(b, 0)["species"] = qualifiedRefWire("gen4", "0") }},
		{"species 494", func(b map[string]any) { monAt(b, 0)["species"] = qualifiedRefWire("gen4", "494") }},
		{"duplicate species", func(b map[string]any) { monAt(b, 1)["species"] = qualifiedRefWire("gen4", "25") }},
		{"bare species integer", func(b map[string]any) { monAt(b, 0)["species"] = 25 }},
		{"species namespace undeclared", func(b map[string]any) {
			monAt(b, 0)["species"] = qualifiedRefWire("species.gen5@1", "494")
		}},
		{"form 32", func(b map[string]any) { monAt(b, 0)["form"] = qualifiedRefWire("gen4", "32") }},
		{"ability missing", func(b map[string]any) { delete(monAt(b, 0), "ability") }},
		{"ability zero", func(b map[string]any) { monAt(b, 0)["ability"] = qualifiedRefWire("gen4", "0") }},
		{"phrase namespace undeclared", func(b map[string]any) {
			monAt(b, 0)["intro_phrase_id"] = qualifiedRefWire("phrases.gen5@1", "7")
		}},
		{"required capabilities missing", func(b map[string]any) {
			delete(b["team"].(map[string]any), "required_capabilities")
		}},
		{"required capabilities unsorted", func(b map[string]any) {
			b["team"].(map[string]any)["required_capabilities"] = []any{"species.gen9@1", "species.gen5@1"}
		}},
		{"level 49", func(b map[string]any) { monAt(b, 0)["level"] = 49 }},
		{"no moves", func(b map[string]any) {
			monAt(b, 0)["moves"] = []any{qualifiedRefWire("gen4", "0"), qualifiedRefWire("gen4", "0"), qualifiedRefWire("gen4", "0"), qualifiedRefWire("gen4", "0")}
		}},
		{"three move slots", func(b map[string]any) {
			monAt(b, 0)["moves"] = []any{qualifiedRefWire("gen4", "84"), qualifiedRefWire("gen4", "0"), qualifiedRefWire("gen4", "0")}
		}},
		{"move after an unused slot", func(b map[string]any) {
			monAt(b, 0)["moves"] = []any{qualifiedRefWire("gen4", "84"), qualifiedRefWire("gen4", "0"), qualifiedRefWire("gen4", "33"), qualifiedRefWire("gen4", "0")}
		}},
		{"duplicate held items", func(b map[string]any) {
			monAt(b, 0)["held_item"] = qualifiedRefWire("gen4", "200")
			monAt(b, 1)["held_item"] = qualifiedRefWire("gen4", "200")
		}},
		{"nature 25", func(b map[string]any) { monAt(b, 0)["nature"] = 25 }},
		{"iv 32", func(b map[string]any) { monAt(b, 0)["ivs"] = []any{32, 31, 31, 31, 31, 31} }},
		{"five ivs", func(b map[string]any) { monAt(b, 0)["ivs"] = []any{31, 31, 31, 31, 31} }},
		{"ev 256", func(b map[string]any) { monAt(b, 0)["evs"] = []any{256, 0, 0, 0, 0, 0} }},
		{"ev sum 511", func(b map[string]any) { monAt(b, 0)["evs"] = []any{255, 255, 1, 0, 0, 0} }},
		{"ability slot 256", func(b map[string]any) { monAt(b, 0)["ability_slot"] = 256 }},
		{"friendship 256", func(b map[string]any) { monAt(b, 0)["friendship"] = 256 }},
		{"unknown gender", func(b map[string]any) { monAt(b, 0)["gender"] = "other" }},
		{"control in nickname", func(b map[string]any) { monAt(b, 0)["nickname"] = "Bad\u0001Name" }},
		{"oversized nickname", func(b map[string]any) { monAt(b, 0)["nickname"] = strings.Repeat("a", 33) }},
		{"client supplied report reference", func(b map[string]any) {
			b["profile"].(map[string]any)["report_ref"] = strings.Repeat("a", 32)
		}},
	}
	for _, tc := range cases {
		body := baseResult()
		tc.mutate(body)
		status, data = towerPublishAttempt(t, h, alice.DeviceToken, challengeID, digest, body)
		if status != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400 (body: %s)", tc.name, status, data)
		}
	}

	// Publishing with profile and team absent is refused, and a
	// non-publishing result carrying either is refused too.
	body := baseResult()
	delete(body, "profile")
	status, data = towerPublishAttempt(t, h, alice.DeviceToken, challengeID, digest, body)
	expectStatus(t, "publishing result without a profile", status, http.StatusBadRequest, data)
	body = baseResult()
	body["publish"] = false
	status, data = towerPublishAttempt(t, h, alice.DeviceToken, challengeID, digest, body)
	expectStatus(t, "non-publishing result carrying a team", status, http.StatusBadRequest, data)

	// Every refusal left the challenge open: the valid result
	// still lands exactly once.
	status, data = towerSubmitResult(t, h, alice.DeviceToken, challengeID,
		towerResultBody(t, digest, 7, true, "ValidTrainer", [3]int{25, 133, 150}), uuidpkg.New().String())
	expectStatus(t, "valid result after refused attempts", status, http.StatusOK, data)
	oldRank, newRank, teamID := towerResultRanks(t, "valid result", data)
	if oldRank != 1 || newRank != 2 || teamID == "" {
		t.Fatalf("valid result = %d -> %d team %q, want 1 -> 2 with a team", oldRank, newRank, teamID)
	}
}

func towerTeamIDs(t *testing.T, h *svcHandle, accountID string) map[string]bool {
	t.Helper()
	ctx := context.Background()
	for _, column := range []string{"owner_account_id", "account_id"} {
		rows, err := h.db.QueryContext(ctx, "SELECT id FROM tower_teams WHERE "+column+" = ?", accountID)
		if err != nil {
			continue
		}
		defer func() { _ = rows.Close() }()
		ids := map[string]bool{}
		for rows.Next() {
			var id string
			if scanErr := rows.Scan(&id); scanErr != nil {
				t.Fatal(scanErr)
			}
			ids[id] = true
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	t.Fatal("tower_teams carries neither owner_account_id nor account_id")
	return nil
}

func TestWifiTowerQuotaReserveAndTeamCap(t *testing.T) {
	// Logical budget: retained challenges charge the shared
	// account budget, and exhaustion refuses new challenges
	// with no partial state.
	dir := t.TempDir()
	cfg := testConfig(dir)
	cfg.StorageBudgetItems = 5
	h := startSvcCfg(t, dir, nil, cfg)
	installGiftClock(h, giftEpoch.Add(5*time.Hour))
	alice := mustCreateAccount(t, h, "QuotaAlice", "tower-quota-alice-phone")
	playthroughID := uuidpkg.New().String()
	created := 0
	refused := false
	for i := 0; i < 40 && !refused; i++ {
		challengeID := uuidpkg.New().String()
		status, data := towerCreate(t, h, alice.DeviceToken, playthroughID, 1, 1, "ranked", challengeID)
		if status == http.StatusConflict {
			if code := errorBodyOf(t, data).Code; code != "quota_exceeded" {
				t.Fatalf("creation over budget: code = %q, want quota_exceeded (body: %s)", code, data)
			}
			refused = true
			break
		}
		expectStatus(t, "create challenge within budget", status, http.StatusCreated, data)
		created++
		status, data = towerAbandon(t, h, alice.DeviceToken, challengeID, uuidpkg.New().String())
		if status != http.StatusOK && status != http.StatusCreated {
			t.Fatalf("abandon quota-loop challenge = %d (body: %s)", status, data)
		}
	}
	if !refused || created == 0 {
		t.Fatalf("logical budget refused=%v after %d retained challenges, want a refusal within forty creations", refused, created)
	}
	status, data, state := towerState(t, h, alice.DeviceToken, playthroughID)
	expectStatus(t, "state after quota refusal", status, http.StatusOK, data)
	if current := towerCurrentChallenge(state); current != "" {
		t.Fatalf("quota refusal left active challenge %q, want none", current)
	}
	h.stop()

	// Physical reserve: a publishing result is a terminal
	// decision, so it still commits below the reserve while
	// new challenges (discretionary growth) are refused.
	dir2 := t.TempDir()
	h2 := startSvc(t, dir2, nil)
	installGiftClock(h2, giftEpoch.Add(5*time.Hour))
	bob := mustCreateAccount(t, h2, "ReserveBob", "tower-reserve-bob-phone")
	bobPT := uuidpkg.New().String()
	challengeID := uuidpkg.New().String()
	status, data = towerCreate(t, h2, bob.DeviceToken, bobPT, 1, 1, "ranked", challengeID)
	expectStatus(t, "create challenge before reserve squeeze", status, http.StatusCreated, data)
	digest := towerDigest(towerChallengeObj(giftDecodeObject(t, data)))
	h2.srv.freeSpace = func() (int64, error) { return 0, nil }
	status, data = towerSubmitResult(t, h2, bob.DeviceToken, challengeID,
		towerResultBody(t, digest, 7, true, "BobTrainer", [3]int{25, 133, 150}), uuidpkg.New().String())
	expectStatus(t, "publishing result below the physical reserve", status, http.StatusOK, data)
	status, data = towerCreate(t, h2, bob.DeviceToken, bobPT, 2, 1, "ranked", uuidpkg.New().String())
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "quota_exceeded" {
		t.Fatalf("new challenge below the physical reserve = %d, want 409 quota_exceeded (body: %s)", status, data)
	}
	h2.srv.freeSpace = nil
	h2.stop()

	// Team cap: twenty active teams per account; the next
	// publication atomically replaces the oldest own team.
	dir3 := t.TempDir()
	h3 := startSvc(t, dir3, nil)
	installGiftClock(h3, giftEpoch.Add(5*time.Hour))
	carol := mustCreateAccount(t, h3, "CapCarol", "tower-cap-carol-phone")
	carolPT := uuidpkg.New().String()
	var firstTeam, lastTeam string
	for room := 1; room <= 20; room++ {
		teamID := towerPublish(t, h3, carol, carolPT, "CarolTrainer", 1, room, 3, [3]int{25, 133, 150})
		if room == 1 {
			firstTeam = teamID
		}
		lastTeam = teamID
	}
	if ids := towerTeamIDs(t, h3, carol.AccountID); len(ids) != 20 {
		t.Fatalf("active teams after twenty publications = %d, want 20", len(ids))
	}
	replacement := towerPublish(t, h3, carol, carolPT, "CarolTrainer", 1, 21, 3, [3]int{25, 133, 150})
	ids := towerTeamIDs(t, h3, carol.AccountID)
	if len(ids) != 20 {
		t.Fatalf("active teams after the twenty-first publication = %d, want the cap held at 20", len(ids))
	}
	if ids[firstTeam] {
		t.Fatalf("oldest team %q still active after cap replacement", firstTeam)
	}
	if !ids[replacement] || !ids[lastTeam] {
		t.Fatalf("cap replacement lost a retained team: replacement present=%v previous present=%v", ids[replacement], ids[lastTeam])
	}
}

// Publishing a team in one rank slot must not delete the same
// publisher's team in a different rank slot of the same room and
// pool: the slot is (ruleset, rank, room).
func TestWifiTowerPublishReplacesOnlySameRankSlot(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	defer h.stop()
	installGiftClock(h, giftEpoch.Add(5*time.Hour))
	dave := mustCreateAccount(t, h, "SlotDave", "tower-slot-dave-phone")
	playthroughID := uuidpkg.New().String()
	// A seven-win publish at rank 1 advances the rank to 2; its
	// team stays published in the rank-1 slot.
	firstTeam := towerPublish(t, h, dave, playthroughID, "DaveTrainer", 1, 1, 7, [3]int{25, 133, 150})
	secondTeam := towerPublish(t, h, dave, playthroughID, "DaveTrainer", 2, 1, 3, [3]int{25, 133, 150})
	ids := towerTeamIDs(t, h, dave.AccountID)
	if !ids[firstTeam] {
		t.Fatalf("rank-2 publication in the same room deleted the rank-1 team %q", firstTeam)
	}
	if !ids[secondTeam] {
		t.Fatalf("rank-2 publication did not retain its own team %q", secondTeam)
	}
}

func TestWifiTowerConcurrentCreationAndTerminalRace(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	installGiftClock(h, giftEpoch.Add(6*time.Hour))
	alice := mustCreateAccount(t, h, "RaceAlice", "race-alice-phone")
	playthroughID := uuidpkg.New().String()

	// Distinct concurrent creations for one playthrough: exactly
	// one frozen challenge is admitted.
	const creators = 8
	type outcome struct {
		status int
		id     string
	}
	outcomes := make(chan outcome, creators)
	var wg sync.WaitGroup
	for i := 0; i < creators; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := uuidpkg.New().String()
			body := towerCreateBody(t, id, 1, 1, "ranked")
			st, _, data, err := h.doRaw(http.MethodPost, "/v1/playthroughs/"+playthroughID+"/wifi-tower/challenges", body,
				mutationHeaders(alice.DeviceToken, h.epoch, id))
			if err != nil {
				outcomes <- outcome{status: -1, id: id}
				return
			}
			_ = data
			outcomes <- outcome{status: st, id: id}
		}()
	}
	wg.Wait()
	close(outcomes)
	winnerID := ""
	createdCount := 0
	for oc := range outcomes {
		if oc.status == http.StatusCreated || oc.status == http.StatusOK {
			createdCount++
			winnerID = oc.id
		} else if oc.status != http.StatusConflict {
			t.Fatalf("concurrent creation status = %d, want one success and the rest conflicts", oc.status)
		}
	}
	if createdCount != 1 {
		t.Fatalf("concurrent creations admitted = %d, want exactly one", createdCount)
	}

	// Result races abandon: exactly one terminal decision lands,
	// and rank moves if and only if the result won.
	status, data := towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/challenges/"+winnerID)
	expectStatus(t, "read race challenge", status, http.StatusOK, data)
	digest := towerDigest(towerChallengeObj(giftDecodeObject(t, data)))
	resultBody := towerResultBody(t, digest, 7, false, "", [3]int{})
	terminal := make(chan int, 2)
	var wg2 sync.WaitGroup
	wg2.Add(2)
	go func() {
		defer wg2.Done()
		st, _, _, err := h.doRaw(http.MethodPost, "/v1/wifi-tower/challenges/"+winnerID+"/result", resultBody,
			mutationHeaders(alice.DeviceToken, h.epoch, uuidpkg.New().String()))
		if err != nil {
			terminal <- -1
			return
		}
		terminal <- st
	}()
	go func() {
		defer wg2.Done()
		st, _, _, err := h.doRaw(http.MethodPost, "/v1/wifi-tower/challenges/"+winnerID+"/abandon", []byte(`{}`),
			mutationHeaders(alice.DeviceToken, h.epoch, uuidpkg.New().String()))
		if err != nil {
			terminal <- -1
			return
		}
		terminal <- st
	}()
	wg2.Wait()
	close(terminal)
	successes, conflicts := 0, 0
	for st := range terminal {
		switch st {
		case http.StatusOK, http.StatusCreated:
			successes++
		case http.StatusConflict, http.StatusNotFound:
			conflicts++
		default:
			t.Fatalf("terminal race status = %d, want one success and one refusal", st)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("terminal race successes=%d conflicts=%d, want exactly one decision", successes, conflicts)
	}
	status, data, state := towerState(t, h, alice.DeviceToken, playthroughID)
	expectStatus(t, "state after terminal race", status, http.StatusOK, data)
	rank := towerRankOf(t, "state after terminal race", state)
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/challenges/"+winnerID)
	expectStatus(t, "read raced challenge", status, http.StatusOK, data)
	finalState := towerStateOf(towerChallengeObj(giftDecodeObject(t, data)))
	if strings.Contains(finalState, "complet") && rank != 2 {
		t.Fatalf("result won the race (state %q) but rank = %d, want promoted 2", finalState, rank)
	}
	if (strings.Contains(finalState, "abandon") || strings.Contains(finalState, "expired")) && rank != 1 {
		t.Fatalf("abandon won the race (state %q) but rank = %d, want unchanged 1", finalState, rank)
	}
	if !strings.Contains(finalState, "complet") && !strings.Contains(finalState, "abandon") && !strings.Contains(finalState, "expired") && finalState != "closed" && finalState != "terminal" {
		t.Fatalf("raced challenge final state = %q, want a terminal state", finalState)
	}
}

func TestWifiTowerLeaderCapAndNoFabrication(t *testing.T) {
	// Seeding is direct-SQL (the pattern used by the
	// release-before-write leaders test): the HTTP publish path
	// is proven by the canonical tower tests, and thirty-one
	// full publish flows only re-drive it.
	h := startSvc(t, t.TempDir(), nil)
	installGiftClock(h, giftEpoch.Add(7*time.Hour))
	owner := mustCreateAccount(t, h, "LeaderOwner", "leader-owner-phone")
	ownerRef := moderationOwnViewOf(t, h, owner.DeviceToken).ReportRef
	ctx := context.Background()
	profileJSON := fmt.Sprintf(`{"game_id":"heartgold","trainer_name":"Leader","avatar_id":"avatar-01","language":"eng","country":1,"region":2,"report_ref":%q}`, ownerRef)
	teamRaw, err := json.Marshal(towerTeam([3]int{25, 133, 150}))
	if err != nil {
		t.Fatal(err)
	}
	teamJSON := string(teamRaw)
	teamSum := sha256.Sum256(teamRaw)
	teamSHA := hex.EncodeToString(teamSum[:])
	for room := 1; room <= 31; room++ {
		pt := uuidpkg.New().String()
		if _, err := h.db.ExecContext(ctx,
			"INSERT INTO playthroughs (account_id, playthrough_id, trade_seq, active_trade_id) VALUES (?, ?, 0, NULL)",
			owner.AccountID, pt); err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.ExecContext(ctx,
			`INSERT INTO tower_teams (id, owner_account_id, playthrough_id, competition_ruleset, required_capabilities_json, rank, room, profile_json, team_json, team_sha256, wins, created_at, expires_at)
			 VALUES (?, ?, ?, 'gen4-retail@1', '[]', 1, ?, ?, ?, ?, 7, ?, ?)`,
			uuidpkg.New().String(), owner.AccountID, pt, room,
			profileJSON, teamJSON, teamSHA, int64(room), time.Now().Unix()+86400); err != nil {
			t.Fatal(err)
		}
	}

	// Thirty-one populated rooms; the public leader list never
	// exceeds thirty, and an unpopulated rank fabricates nothing.
	status, data := towerGet(t, h, owner.DeviceToken, "/v1/wifi-tower/leaders?rank=1&competition_ruleset=gen4-retail@1&capabilities=")
	expectStatus(t, "leaders over thirty-one rooms", status, http.StatusOK, data)
	leaders := towerEntries(t, "leaders over thirty-one rooms", data)
	if len(leaders) != 30 {
		t.Fatalf("leader entries = %d, want the thirty-leader ceiling", len(leaders))
	}
	seenRooms := map[int64]bool{}
	for _, entry := range leaders {
		room, ok := towerIntField(entry, "room", "room_id", "number")
		if !ok || room < 1 || room > 31 {
			t.Fatalf("leader entry room = %v, want a populated room in 1..31", entry["room"])
		}
		if seenRooms[room] {
			t.Fatalf("room %d has two leaders", room)
		}
		seenRooms[room] = true
		if wins, _ := towerIntField(entry, "wins", "score"); wins != 7 {
			t.Fatalf("room %d leader wins = %d, want 7", room, wins)
		}
		if ref := terminalReportRef(entry); ref == "" {
			t.Fatalf("room %d leader carries no report_ref", room)
		}
	}
	status, data = towerGet(t, h, owner.DeviceToken, "/v1/wifi-tower/leaders?rank=10&competition_ruleset=gen4-retail@1&capabilities=")
	expectStatus(t, "leaders of an empty rank", status, http.StatusOK, data)
	if leaders := towerEntries(t, "leaders of an empty rank", data); len(leaders) != 0 {
		t.Fatalf("empty rank leaders = %d entries, want none fabricated", len(leaders))
	}
	status, data = towerGet(t, h, owner.DeviceToken, "/v1/wifi-tower/rooms?rank=1&competition_ruleset=gen4-retail@1&capabilities=")
	expectStatus(t, "rooms over thirty-one populated rooms", status, http.StatusOK, data)
	total := int64(0)
	for room := int64(1); room <= 50; room++ {
		count, present := towerRoomCount(t, "rooms over thirty-one populated rooms", data, room)
		if !present {
			t.Fatalf("room %d carries no published-team count", room)
		}
		total += count
		if room <= 31 && count != 1 {
			t.Fatalf("room %d count = %d, want one published team", room, count)
		}
		if room > 31 && count != 0 {
			t.Fatalf("room %d count = %d, want zero published teams", room, count)
		}
	}
	if total != 31 {
		t.Fatalf("total published teams across rooms = %d, want 31", total)
	}
}

func TestWifiTowerProtocolFixtures(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	installGiftClock(h, giftEpoch.Add(8*time.Hour))
	alice := mustCreateAccount(t, h, "FixtureAlice", "tower-fixture-alice-phone")
	aliceRef := moderationOwnViewOf(t, h, alice.DeviceToken).ReportRef

	fixtureDir := filepath.Join("..", "..", "testdata", "protocol", "wifi-tower")
	read := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(fixtureDir, name)) // #nosec G304 -- test-only fixture path
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	challengeID := "00000000-0000-4000-8000-000000000201"
	playthroughID := uuidpkg.New().String()
	status, data := towerPost(t, h, alice.DeviceToken, "/v1/playthroughs/"+playthroughID+"/wifi-tower/challenges",
		read("challenge-request.json"), challengeID)
	if status == http.StatusNotFound {
		t.Fatalf("challenge fixture endpoint is missing: POST challenges = 404 (%s)", data)
	}
	expectStatus(t, "submit the challenge fixture", status, http.StatusCreated, data)
	created := towerChallengeObj(giftDecodeObject(t, data))
	digest := towerDigest(created)
	towerAssertDigestShape(t, "fixture challenge", digest)
	if entries := towerEntries(t, "fixture challenge", data); len(entries) != 7 {
		t.Fatalf("fixture challenge holds %d entries, want seven sample entries on an empty pool", len(entries))
	}

	resultBytes := strings.ReplaceAll(string(read("result-request.json")), "__SNAPSHOT_SHA256__", digest)
	status, data = towerSubmitResult(t, h, alice.DeviceToken, challengeID, []byte(resultBytes), uuidpkg.New().String())
	expectStatus(t, "submit the result fixture", status, http.StatusOK, data)
	oldRank, newRank, teamID := towerResultRanks(t, "fixture result", data)
	if oldRank != 1 || newRank != 2 || teamID == "" {
		t.Fatalf("fixture result = %d -> %d team %q, want 1 -> 2 with a published team", oldRank, newRank, teamID)
	}
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/leaders?rank=1&competition_ruleset=gen4-retail@1&capabilities=")
	expectStatus(t, "leaders after fixture publication", status, http.StatusOK, data)
	leader := towerLeaderForRoom(towerEntries(t, "leaders after fixture publication", data), 1)
	if leader == nil {
		t.Fatalf("fixture publication produced no room 1 leader: %s", data)
	}
	if ref := terminalReportRef(leader); ref != aliceRef {
		t.Fatalf("fixture leader report_ref = %q, want the publisher %q", ref, aliceRef)
	}
}

// Same numeric token in different namespaces is a different
// resource: a team may hold species.gen5@1:494 beside
// species.gen9@1:494 and held items from two vocabularies with
// the same token, while capability matching stays exact and
// case-sensitive in rooms, leaders, and challenge selection.
func TestWifiTowerQualifiedNamespacesCoexistAndCaseSensitiveSelection(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	installGiftClock(h, giftEpoch.Add(9*time.Hour))
	alice := mustCreateAccount(t, h, "CaseAlice", "case-alice-phone")
	bob := mustCreateAccount(t, h, "CaseBob", "case-bob-phone")

	required := []string{"items.gen5@1", "items.gen9@1", "species.gen5@1", "species.gen9@1"}
	mon0 := towerQualifiedMonRaw("species.gen5@1", "494", "Alpha", 25)
	mon0["held_item"] = qualifiedRefWire("items.gen5@1", "200")
	mon1 := towerQualifiedMonRaw("species.gen9@1", "494", "Bravo", 26)
	mon1["held_item"] = qualifiedRefWire("items.gen9@1", "200")
	mon2 := towerQualifiedMonRaw("gen4", "25", "Charlie", 27)
	team := towerQualifiedTeamRaw([]map[string]any{mon0, mon1, mon2}, required)
	teamID := towerPublishQualified(t, h, bob, uuidpkg.New().String(), "BobTrainer", 1, 1, 7, towerDefaultRule, required, team)

	exactCaps := "items.gen5@1,items.gen9@1,species.gen5@1,species.gen9@1"
	status, data := towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/rooms?rank=1&competition_ruleset="+towerDefaultRule+"&capabilities="+exactCaps)
	expectStatus(t, "rooms with exact capabilities", status, http.StatusOK, data)
	if count, _ := towerRoomCount(t, "exact-capability rooms", data, 1); count != 1 {
		t.Fatalf("room 1 count with exact capabilities = %d, want the published team", count)
	}
	wrongCaseCaps := "Species.gen5@1,items.gen5@1,items.gen9@1,species.gen9@1"
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/rooms?rank=1&competition_ruleset="+towerDefaultRule+"&capabilities="+wrongCaseCaps)
	expectStatus(t, "rooms with case-mismatched capabilities", status, http.StatusOK, data)
	if count, _ := towerRoomCount(t, "case-mismatched rooms", data, 1); count != 0 {
		t.Fatalf("room 1 count with case-mismatched capabilities = %d, want zero (matching is case-exact)", count)
	}

	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/leaders?rank=1&competition_ruleset="+towerDefaultRule+"&capabilities="+exactCaps)
	expectStatus(t, "leaders with exact capabilities", status, http.StatusOK, data)
	leader := towerLeaderForRoom(towerEntries(t, "exact-capability leaders", data), 1)
	if leader == nil {
		t.Fatalf("room 1 leader missing: %s", data)
	}
	if got := towerEntryTeamID(leader); got != teamID {
		t.Fatalf("leader team = %q, want %q", got, teamID)
	}
	assertQualifiedRefList(t, "leader species", leader["species"], [][2]string{{"species.gen5@1", "494"}, {"species.gen9@1", "494"}, {"gen4", "25"}})

	alicePT := uuidpkg.New().String()
	challengeID := uuidpkg.New().String()
	status, data = towerPost(t, h, alice.DeviceToken, "/v1/playthroughs/"+alicePT+"/wifi-tower/challenges",
		towerCreateQualifiedBody(t, challengeID, 1, 1, "ranked", towerDefaultRule, required), challengeID)
	expectStatus(t, "create challenge with exact support", status, http.StatusCreated, data)
	if published := towerPublishedIDs(towerEntries(t, "exact-support challenge", data)); len(published) != 1 || !published[teamID] {
		t.Fatalf("exact-support challenge published = %v, want only %q", published, teamID)
	}

	otherPT := uuidpkg.New().String()
	otherID := uuidpkg.New().String()
	status, data = towerPost(t, h, alice.DeviceToken, "/v1/playthroughs/"+otherPT+"/wifi-tower/challenges",
		towerCreateQualifiedBody(t, otherID, 1, 1, "ranked", towerDefaultRule, []string{"Species.gen5@1", "items.gen5@1", "items.gen9@1", "species.gen9@1"}), otherID)
	expectStatus(t, "create challenge with case-mismatched support", status, http.StatusCreated, data)
	if published := towerPublishedIDs(towerEntries(t, "case-mismatched challenge", data)); len(published) != 0 {
		t.Fatalf("case-mismatched challenge published = %v, want no published teams (all samples)", published)
	}
}

// The largest legal qualified team (maximum-length namespaces,
// tokens, names, and phrase references on every monster) fits
// the team bound, and seven copies of it beside a near-maximum
// support set fit the frozen snapshot bound.
func TestWifiTowerLargestQualifiedTeamAndFrozenSnapshotFit(t *testing.T) {
	namespace := func(kind string) string {
		name := kind
		for len(name) < 96 {
			name += "a"
		}
		return name
	}
	token := strings.Repeat("a", 64)
	ref := func(kind string) map[string]any {
		return qualifiedRefWire(namespace(kind), token)
	}
	requiredSet := map[string]bool{}
	mons := make([]map[string]any, 0, 3)
	for i := 0; i < 3; i++ {
		mon := towerQualifiedMonRaw("gen4", "25", strings.Repeat("n", 32), i)
		mon["ot_name"] = strings.Repeat("o", 32)
		for _, kind := range []string{"species", "form", "moves", "held", "ability", "phrase"} {
			requiredSet[namespace(fmt.Sprintf("%s%d", kind, i))] = true
		}
		mon["species"] = ref(fmt.Sprintf("species%d", i))
		mon["form"] = ref(fmt.Sprintf("form%d", i))
		move := ref(fmt.Sprintf("moves%d", i))
		mon["moves"] = []any{move, move, move, move}
		mon["held_item"] = ref(fmt.Sprintf("held%d", i))
		mon["ability"] = ref(fmt.Sprintf("ability%d", i))
		phrase := ref(fmt.Sprintf("phrase%d", i))
		mon["intro_phrase_id"] = phrase
		mon["win_phrase_id"] = phrase
		mon["loss_phrase_id"] = phrase
		mons = append(mons, mon)
	}
	required := make([]string, 0, len(requiredSet))
	for name := range requiredSet {
		required = append(required, name)
	}
	slices.Sort(required)
	teamRaw := towerQualifiedTeamRaw(mons, required)
	rawTeam, err := json.Marshal(teamRaw)
	if err != nil {
		t.Fatal(err)
	}
	var teamInput towerTeamInput
	if err := json.Unmarshal(rawTeam, &teamInput, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	team, err := validateTowerTeam(&teamInput)
	if err != nil {
		t.Fatalf("largest qualified team rejected: %v", err)
	}
	teamBytes, err := json.Marshal(team)
	if err != nil {
		t.Fatal(err)
	}
	if len(teamBytes) > towerTeamMaxBytes {
		t.Fatalf("largest qualified team = %d bytes, want within %d", len(teamBytes), towerTeamMaxBytes)
	}

	support := append([]string(nil), required...)
	for i := 0; ; i++ {
		candidate := append(append([]string(nil), support...), fmt.Sprintf("zfiller%04d@1", i))
		slices.Sort(candidate)
		if _, err := validateCapabilitySet(candidate, maxCapabilities); err != nil {
			break
		}
		support = candidate
	}
	profile := publicTrainerProfile{
		GameID: "heartgold", TrainerName: strings.Repeat("t", 32), AvatarID: strings.Repeat("a", 32),
		Language: "eng", Country: 233, Region: 255, ReportRef: strings.Repeat("b", 32),
	}
	teamSHA := strings.Repeat("0", 64)
	entries := make([]towerRoomEntry, 0, 7)
	for i := 0; i < 7; i++ {
		id := uuidpkg.New().String()
		teamCopy := team
		profileCopy := profile
		entries = append(entries, towerRoomEntry{
			Kind: "published", TeamID: &id, Profile: &profileCopy, Team: &teamCopy, TeamSHA256: &teamSHA,
		})
	}
	frozenBytes, err := json.Marshal(towerFrozenEntries{
		CompetitionRuleset: towerDefaultRule, SupportedCapabilities: support, Entries: entries,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(frozenBytes) > towerSnapshotMaxBytes {
		t.Fatalf("largest frozen snapshot = %d bytes, want within %d", len(frozenBytes), towerSnapshotMaxBytes)
	}
}
