package server

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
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
		{"rank zero", `{"challenge_id":"%s","game_id":"heartgold","rank":0,"room":1,"mode":"ranked"}`},
		{"rank eleven", `{"challenge_id":"%s","game_id":"heartgold","rank":11,"room":1,"mode":"ranked"}`},
		{"room zero", `{"challenge_id":"%s","game_id":"heartgold","rank":1,"room":0,"mode":"ranked"}`},
		{"room fifty-one", `{"challenge_id":"%s","game_id":"heartgold","rank":1,"room":51,"mode":"ranked"}`},
		{"unknown mode", `{"challenge_id":"%s","game_id":"heartgold","rank":1,"room":1,"mode":"ladder"}`},
		{"unknown game", `{"challenge_id":"%s","game_id":"emerald","rank":1,"room":1,"mode":"ranked"}`},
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
		{"wrong team schema", func(b map[string]any) { b["team"].(map[string]any)["schema"] = "gen4-tower-team-v2" }},
		{"two mons", func(b map[string]any) {
			team := b["team"].(map[string]any)
			team["mons"] = team["mons"].([]any)[:2]
		}},
		{"four mons", func(b map[string]any) {
			team := b["team"].(map[string]any)
			team["mons"] = append(team["mons"].([]any), towerMon(151, "Extra"))
		}},
		{"species zero", func(b map[string]any) { monAt(b, 0)["species"] = 0 }},
		{"species 494", func(b map[string]any) { monAt(b, 0)["species"] = 494 }},
		{"duplicate species", func(b map[string]any) { monAt(b, 1)["species"] = 25 }},
		{"level 49", func(b map[string]any) { monAt(b, 0)["level"] = 49 }},
		{"no moves", func(b map[string]any) { monAt(b, 0)["moves"] = []any{0, 0, 0, 0} }},
		{"three move slots", func(b map[string]any) { monAt(b, 0)["moves"] = []any{84, 0, 0} }},
		{"move after an unused slot", func(b map[string]any) { monAt(b, 0)["moves"] = []any{84, 0, 33, 0} }},
		{"duplicate held items", func(b map[string]any) { monAt(b, 0)["held_item"] = 200; monAt(b, 1)["held_item"] = 200 }},
		{"nature 25", func(b map[string]any) { monAt(b, 0)["nature"] = 25 }},
		{"iv 32", func(b map[string]any) { monAt(b, 0)["ivs"] = []any{32, 31, 31, 31, 31, 31} }},
		{"five ivs", func(b map[string]any) { monAt(b, 0)["ivs"] = []any{31, 31, 31, 31, 31} }},
		{"ev 256", func(b map[string]any) { monAt(b, 0)["evs"] = []any{256, 0, 0, 0, 0, 0} }},
		{"ev sum 511", func(b map[string]any) { monAt(b, 0)["evs"] = []any{255, 255, 1, 0, 0, 0} }},
		{"ability slot 2", func(b map[string]any) { monAt(b, 0)["ability_slot"] = 2 }},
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
	cfg.StorageBudgetBytes = 45000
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

	// Physical reserve: a challenge pre-reserves its terminal
	// growth, so its publishing result still commits below the
	// reserve while new challenges are refused.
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
	teamJSON := `{"schema":"gen4-tower-team-v1","mons":[]}`
	for room := 1; room <= 31; room++ {
		pt := uuidpkg.New().String()
		if _, err := h.db.ExecContext(ctx,
			"INSERT INTO playthroughs (account_id, playthrough_id, trade_seq, active_trade_id) VALUES (?, ?, 0, NULL)",
			owner.AccountID, pt); err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.ExecContext(ctx,
			`INSERT INTO tower_teams (id, owner_account_id, playthrough_id, rank, room, profile_json, team_json, team_sha256, wins, created_at, expires_at)
			 VALUES (?, ?, ?, 1, ?, ?, ?, ?, 7, ?, ?)`,
			uuidpkg.New().String(), owner.AccountID, pt, room,
			profileJSON, teamJSON, strings.Repeat("0", 64), int64(room), time.Now().Unix()+86400); err != nil {
			t.Fatal(err)
		}
	}

	// Thirty-one populated rooms; the public leader list never
	// exceeds thirty, and an unpopulated rank fabricates nothing.
	status, data := towerGet(t, h, owner.DeviceToken, "/v1/wifi-tower/leaders?rank=1")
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
	status, data = towerGet(t, h, owner.DeviceToken, "/v1/wifi-tower/leaders?rank=10")
	expectStatus(t, "leaders of an empty rank", status, http.StatusOK, data)
	if leaders := towerEntries(t, "leaders of an empty rank", data); len(leaders) != 0 {
		t.Fatalf("empty rank leaders = %d entries, want none fabricated", len(leaders))
	}
	status, data = towerGet(t, h, owner.DeviceToken, "/v1/wifi-tower/rooms?rank=1")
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
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/leaders?rank=1")
	expectStatus(t, "leaders after fixture publication", status, http.StatusOK, data)
	leader := towerLeaderForRoom(towerEntries(t, "leaders after fixture publication", data), 1)
	if leader == nil {
		t.Fatalf("fixture publication produced no room 1 leader: %s", data)
	}
	if ref := terminalReportRef(leader); ref != aliceRef {
		t.Fatalf("fixture leader report_ref = %q, want the publisher %q", ref, aliceRef)
	}
}
