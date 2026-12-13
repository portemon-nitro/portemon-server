package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/store"
	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// Lower-level checks for the public trainer profile, the record
// table, quotas, cursors, cleanup, and malformed inputs behind
// the terminal publication endpoints.

func TestTerminalProfileValidationAndAttribution(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	installGiftClock(h, giftEpoch.Add(time.Hour))
	alice := mustCreateAccount(t, h, "ProfileAlice", "profile-alice-phone")
	aliceRef := moderationOwnViewOf(t, h, alice.DeviceToken).ReportRef

	base := func() map[string]any {
		body := giftDecodeObject(t, terminalBoxBody(t, uuidpkg.New().String(), "SharedTrainer", "ProfileBox", 1, 2))
		return body
	}
	mutateProfile := func(body map[string]any, mutate func(profile map[string]any)) []byte {
		profile := body["profile"].(map[string]any)
		mutate(profile)
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	cases := []struct {
		name   string
		mutate func(profile map[string]any)
	}{
		{"unknown game", func(p map[string]any) { p["game_id"] = "emerald" }},
		{"unknown language", func(p map[string]any) { p["language"] = "xx" }},
		{"control in trainer name", func(p map[string]any) { p["trainer_name"] = "Bad\u0001Name" }},
		// Bidirectional-control names, region-without-country, and
		// caller-supplied report_ref are covered on both surfaces
		// by TestSharedTrainerProfileValidation.
		{"trainer name too long", func(p map[string]any) { p["trainer_name"] = strings.Repeat("a", 33) }},
		{"avatar with space", func(p map[string]any) { p["avatar_id"] = "bad avatar" }},
		{"country out of range", func(p map[string]any) { p["country"] = 256 }},
	}
	for _, tc := range cases {
		body := base()
		raw := mutateProfile(body, tc.mutate)
		status, data := terminalPost(t, h, alice.DeviceToken, "/v1/terminal/boxes", raw)
		if status != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400 (body: %s)", tc.name, status, data)
		}
	}

	// Unknown members and malformed bodies are refused at the
	// strict decoding boundary.
	status, data := terminalPost(t, h, alice.DeviceToken, "/v1/terminal/boxes", []byte(`{"publication_id":"x","surprise":true}`))
	expectStatus(t, "unknown box member", status, http.StatusBadRequest, data)
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/boxes", []byte(`{not json`))
	expectStatus(t, "malformed box body", status, http.StatusBadRequest, data)

	// A valid profile is attributed from the moderation row: the
	// stored reference is the publisher's own, never supplied.
	goodID := uuidpkg.New().String()
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/boxes",
		terminalBoxBody(t, goodID, "SharedTrainer", "ProfileBox", 1, 2))
	terminalExpectCreated(t, "publish valid profile box", status, data)
	published := giftDecodeObject(t, data)
	if ref := terminalReportRef(published); ref != aliceRef {
		t.Errorf("published profile report_ref = %q, want %q", ref, aliceRef)
	}

	// The transaction-local projection fails closed for an
	// unknown account.
	err := store.Write(context.Background(), h.srv.db, func(tx *sql.Tx) error {
		_, txErr := publicTrainerProfileTx(context.Background(), tx, uuidpkg.New().String(), publicTrainerProfileInput{
			GameID:      strPtr("heartgold"),
			TrainerName: strPtr("Nobody"),
			AvatarID:    strPtr("avatar-01"),
			Language:    strPtr("eng"),
			Country:     intPtr(1),
			Region:      intPtr(2),
		})
		return txErr
	})
	if err == nil {
		t.Fatal("publicTrainerProfileTx for an unknown account succeeded, want a refusal")
	}
}

func TestTerminalQuotaLimitsAndReserve(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)
	cfg.StorageBudgetItems = 3
	h := startSvcCfg(t, dir, nil, cfg)
	installGiftClock(h, giftEpoch.Add(time.Hour))
	alice := mustCreateAccount(t, h, "QuotaAlice", "quota-alice-phone")

	// Each box charges one item against the shared budget;
	// the budget
	// refuses further growth with no partial row.
	published := 0
	for published < 10 {
		status, data := terminalPost(t, h, alice.DeviceToken, "/v1/terminal/boxes",
			terminalBoxBody(t, uuidpkg.New().String(), "SharedTrainer", "QuotaBox", 1, 2))
		if status == http.StatusConflict {
			if code := errorBodyOf(t, data).Code; code != "quota_exceeded" {
				t.Fatalf("publication over budget: code = %q, want quota_exceeded (body: %s)", code, data)
			}
			break
		}
		terminalExpectCreated(t, "publish box within budget", status, data)
		published++
	}
	if published == 0 || published >= 10 {
		t.Fatalf("published %d boxes before the logical budget refused, want a refusal within ten", published)
	}

	// The physical reserve refuses discretionary growth before
	// any row lands, for publications and for views alike.
	dir2 := t.TempDir()
	h2 := startSvc(t, dir2, nil)
	installGiftClock(h2, giftEpoch.Add(time.Hour))
	carol := mustCreateAccount(t, h2, "ReserveCarol", "reserve-carol-phone")
	dave := mustCreateAccount(t, h2, "ReserveDave", "reserve-dave-phone")
	boxID := uuidpkg.New().String()
	status, data := terminalPost(t, h2, carol.DeviceToken, "/v1/terminal/boxes",
		terminalBoxBody(t, boxID, "SharedTrainer", "ReserveBox", 1, 2))
	terminalExpectCreated(t, "publish box before reserve squeeze", status, data)
	h2.srv.freeSpace = func() (int64, error) { return 0, nil }
	status, data = terminalPost(t, h2, carol.DeviceToken, "/v1/terminal/boxes",
		terminalBoxBody(t, uuidpkg.New().String(), "SharedTrainer", "ReserveBox2", 1, 2))
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "quota_exceeded" {
		t.Fatalf("publication below the physical reserve = %d (body: %s), want 409 quota_exceeded", status, data)
	}
	status, data = terminalPost(t, h2, dave.DeviceToken, "/v1/terminal/boxes/"+boxID+"/view", []byte(`{}`))
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "quota_exceeded" {
		t.Fatalf("view below the physical reserve = %d (body: %s), want 409 quota_exceeded", status, data)
	}
	h2.srv.freeSpace = nil
	var count int
	if err := h2.srv.db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM terminal_views WHERE publication_id = ?", boxID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("refused view left %d view rows, want none", count)
	}

	// The per-kind active cap refuses a twenty-first box even
	// with budget to spare.
	dir3 := t.TempDir()
	h3 := startSvc(t, dir3, nil)
	installGiftClock(h3, giftEpoch.Add(time.Hour))
	eve := mustCreateAccount(t, h3, "CapEve", "cap-eve-phone")
	for i := 0; i < terminalMaxActivePerKind; i++ {
		status, data := terminalPost(t, h3, eve.DeviceToken, "/v1/terminal/boxes",
			terminalBoxBody(t, uuidpkg.New().String(), "SharedTrainer", fmt.Sprintf("CapBox%02d", i), 1, 2))
		terminalExpectCreated(t, "publish box under the cap", status, data)
	}
	status, data = terminalPost(t, h3, eve.DeviceToken, "/v1/terminal/boxes",
		terminalBoxBody(t, uuidpkg.New().String(), "SharedTrainer", "OneTooMany", 1, 2))
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "quota_exceeded" {
		t.Fatalf("twenty-first active box = %d (body: %s), want 409 quota_exceeded", status, data)
	}
}

func TestTerminalModerationHidesTopVideos(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	installGiftClock(h, giftEpoch.Add(time.Hour))
	alice := mustCreateAccount(t, h, "ModAlice", "mod-alice-phone")
	bob := mustCreateAccount(t, h, "ModBob", "mod-bob-phone")
	status, data := terminalPost(t, h, bob.DeviceToken, "/v1/terminal/videos",
		terminalVideoBody(t, uuidpkg.New().String(), "SharedTrainer", 1, 2, "colosseum", []int{25}, terminalReplay("modtop", false, false)))
	terminalExpectCreated(t, "bob publishes video", status, data)
	code := terminalVideoNumber(giftDecodeObject(t, data))
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/videos/"+code+"/view", []byte(`{}`))
	terminalExpectOK(t, "alice views video", status, data)
	status, data = terminalGet(t, h, alice.DeviceToken, "/v1/terminal/videos/top?scope=colosseum")
	expectStatus(t, "top videos before ban", status, http.StatusOK, data)
	if !strings.Contains(string(data), code) {
		t.Fatalf("top videos before ban missing %s: %s", code, data)
	}
	dirPath := h.dir
	h.stop()
	setModerationBanOffline(t, dirPath, bob.AccountID, "synthetic operator ban")
	h = startSvc(t, dirPath, nil)
	status, data = terminalGet(t, h, alice.DeviceToken, "/v1/terminal/videos/top?scope=colosseum")
	expectStatus(t, "top videos after ban", status, http.StatusOK, data)
	if strings.Contains(string(data), code) {
		t.Fatalf("banned publisher video still in top list: %s", data)
	}
	status, data = terminalGet(t, h, alice.DeviceToken, "/v1/terminal/videos/"+code)
	expectStatus(t, "banned publisher video detail", status, http.StatusNotFound, data)
}

func TestTerminalRecordTableSourceMapping(t *testing.T) {
	if len(terminalRankedGameStats) != 87 {
		t.Fatalf("ranked record table holds %d entries, want 87", len(terminalRankedGameStats))
	}
	supported := terminalSupportedRecordIDs()
	if len(supported) != 71 {
		t.Fatalf("supported records = %d, want 71", len(supported))
	}
	unsupported := map[int]bool{}
	gameStats := map[int]bool{}
	parts := make([]string, 0, len(terminalRankedGameStats))
	for index, gameStat := range terminalRankedGameStats {
		recordID := index + 1
		parts = append(parts, strconv.Itoa(recordID)+":"+strconv.Itoa(gameStat))
		if gameStat >= 0 {
			if gameStats[gameStat] {
				t.Fatalf("game statistic %d claimed by two records", gameStat)
			}
			gameStats[gameStat] = true
		} else {
			if gameStat != -1 {
				t.Fatalf("unsupported record %d carries game statistic %d, want the none marker", recordID, gameStat)
			}
			unsupported[recordID] = true
		}
	}
	wantUnsupported := []int{5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 82, 83, 84, 85, 86, 87}
	if len(unsupported) != len(wantUnsupported) {
		t.Fatalf("unsupported records = %v, want %v", unsupported, wantUnsupported)
	}
	for _, id := range wantUnsupported {
		if !unsupported[id] {
			t.Fatalf("record %d is supported, want unsupported", id)
		}
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, ";")))
	if got, want := hex.EncodeToString(sum[:]), "3adef844be7992e813e3b2afbd137224f64f0bf4c7c700f1a30098d4b2506ca4"; got != want {
		t.Fatalf("record table digest = %s, want %s (the extracted mapping changed)", got, want)
	}
	if got := terminalSelectedWeekRecordIDs(0); fmt.Sprint(got) != "[1 2 3]" {
		t.Fatalf("week zero selection = %v, want [1 2 3]", got)
	}
	if got := terminalSelectedWeekRecordIDs(1); fmt.Sprint(got) != "[4 15 16]" {
		t.Fatalf("week one selection = %v, want [4 15 16]", got)
	}
	if got, want := terminalSelectedWeekRecordIDs(71), terminalSelectedWeekRecordIDs(0); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("week 71 selection = %v, want the week zero selection %v", got, want)
	}
	week, ok := terminalWeekFor(giftEpochStart.Add(-time.Second))
	if ok || week != 0 {
		t.Fatalf("pre-epoch week = %d, %v, want 0, false", week, ok)
	}
	week, ok = terminalWeekFor(giftEpochStart.Add(7*24*time.Hour - time.Second))
	if !ok || week != 0 {
		t.Fatalf("last second of week zero = %d, %v, want 0, true", week, ok)
	}
	week, ok = terminalWeekFor(giftEpochStart.Add(7 * 24 * time.Hour))
	if !ok || week != 1 {
		t.Fatalf("first second of week one = %d, %v, want 1, true", week, ok)
	}
}

func TestTerminalCursorPaginationAndMalformedReplay(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	installGiftClock(h, giftEpoch.Add(time.Hour))
	alice := mustCreateAccount(t, h, "CursorAlice", "cursor-alice-phone")
	bob := mustCreateAccount(t, h, "CursorBob", "cursor-bob-phone")
	names := []string{"AlphaBox", "BravoBox", "CharlieBox", "DeltaBox", "EchoBox"}
	// Publish out of name order so the name sort must reorder.
	for _, index := range []int{3, 0, 4, 1, 2} {
		id := uuidpkg.New().String()
		status, data := terminalPost(t, h, alice.DeviceToken, "/v1/terminal/boxes",
			terminalBoxBody(t, id, "SharedTrainer", names[index], 1, 2))
		terminalExpectCreated(t, "publish box for pagination", status, data)
	}
	seen := map[string]bool{}
	var after string
	var firstCursor string
	pages := 0
	for {
		path := "/v1/terminal/boxes?sort=name&limit=2"
		if after != "" {
			path += "&after=" + after
		}
		status, data := terminalGet(t, h, bob.DeviceToken, path)
		expectStatus(t, "list boxes by name", status, http.StatusOK, data)
		page := giftDecodeObject(t, data)
		for _, entry := range terminalEntries(t, "name-sorted boxes", data) {
			id := terminalEntryID(entry)
			if seen[id] {
				t.Fatalf("box %s returned twice across pages", id)
			}
			seen[id] = true
		}
		next, _ := page["next_after"].(string)
		if firstCursor == "" {
			firstCursor = next
		}
		after = next
		pages++
		if after == "" {
			break
		}
		if pages > 10 {
			t.Fatal("pagination did not terminate")
		}
	}
	if len(seen) != len(names) {
		t.Fatalf("paginated boxes = %d distinct, want %d", len(seen), len(names))
	}
	// A cursor that is not a well-formed sort key is refused.
	status, data := terminalGet(t, h, bob.DeviceToken, "/v1/terminal/boxes?sort=recent&after="+firstCursor)
	expectStatus(t, "cursor bound to another sort", status, http.StatusBadRequest, data)
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/boxes?sort=name&after=aGVsbG8")
	expectStatus(t, "malformed cursor", status, http.StatusBadRequest, data)

	// Replay envelope defects: wrong schema, a boundary gap,
	// and a corrupt choice digest.
	badSchema := terminalReplay("cursor-schema", false, false)
	badSchema["schema"] = "gen4-replay-v1"
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/videos",
		terminalVideoBody(t, uuidpkg.New().String(), "SharedTrainer", 1, 2, "colosseum", []int{25}, badSchema))
	expectStatus(t, "video with unsupported schema", status, http.StatusBadRequest, data)

	gapReplay := terminalReplay("cursor-gap", false, false)
	batches := gapReplay["batches"].([]any)
	batches[1].(map[string]any)["boundary"] = 7
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/videos",
		terminalVideoBody(t, uuidpkg.New().String(), "SharedTrainer", 1, 2, "colosseum", []int{25}, gapReplay))
	expectStatus(t, "video with a boundary gap", status, http.StatusBadRequest, data)

	badChoice := terminalReplay("cursor-choice", false, false)
	badBatches := badChoice["batches"].([]any)
	choices := badBatches[0].(map[string]any)["choices"].([]any)
	choices[0].(map[string]any)["sha256"] = sha256Hex([]byte("not the choice"))
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/videos",
		terminalVideoBody(t, uuidpkg.New().String(), "SharedTrainer", 1, 2, "colosseum", []int{25}, badChoice))
	expectStatus(t, "video with a corrupt choice digest", status, http.StatusBadRequest, data)
}

func TestTerminalViewConcurrencyAndCleanup(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	clock := installGiftClock(h, giftEpoch.Add(time.Hour))
	alice := mustCreateAccount(t, h, "ConcAlice", "conc-alice-phone")
	bob := mustCreateAccount(t, h, "ConcBob", "conc-bob-phone")
	boxID := uuidpkg.New().String()
	status, data := terminalPost(t, h, alice.DeviceToken, "/v1/terminal/boxes",
		terminalBoxBody(t, boxID, "SharedTrainer", "ConcBox", 1, 2))
	terminalExpectCreated(t, "alice publishes box", status, data)

	const viewers = 8
	statuses := make(chan int, viewers)
	var wg sync.WaitGroup
	for i := 0; i < viewers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, _, _, err := h.doRaw(http.MethodPost, "/v1/terminal/boxes/"+boxID+"/view", []byte(`{}`),
				mutationHeaders(bob.DeviceToken, h.epoch, randomKey(t)))
			if err != nil {
				statuses <- -1
				return
			}
			statuses <- st
		}()
	}
	wg.Wait()
	close(statuses)
	for st := range statuses {
		if st != http.StatusOK && st != http.StatusCreated {
			t.Fatalf("concurrent view status = %d, want a successful outcome", st)
		}
	}
	if views := terminalViewsOf(t, h, bob.DeviceToken, "/v1/terminal/boxes/"+boxID, "/v1/terminal/boxes?limit=20", boxID, "views"); views != 1 {
		t.Fatalf("views after concurrent repeats = %d, want exactly one distinct view", views)
	}

	// The owner hides the box; after the tombstone window the
	// bounded cleanup purges the row and its views.
	status, data = terminalDelete(t, h, alice.DeviceToken, "/v1/terminal/boxes/"+boxID)
	terminalExpectOK(t, "owner deletes box", status, data)
	status, data = terminalDelete(t, h, alice.DeviceToken, "/v1/terminal/boxes/"+boxID)
	terminalExpectOK(t, "owner delete is idempotent", status, data)
	clock.Set(giftEpoch.Add(time.Hour + 8*24*time.Hour))
	h.srv.runDurableCleanup()
	var remaining int
	if err := h.srv.db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM terminal_publications WHERE id = ?", boxID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("tombstoned box rows after cleanup = %d, want 0", remaining)
	}
	if err := h.srv.db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM terminal_views WHERE publication_id = ?", boxID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("view rows after cleanup = %d, want 0", remaining)
	}
}

func TestTerminalVideoNumberShape(t *testing.T) {
	for i := 0; i < 200; i++ {
		number, err := newTerminalVideoNumber()
		if err != nil {
			t.Fatal(err)
		}
		if !validTerminalVideoNumber(number) {
			t.Fatalf("video number %q is not twelve decimal digits", number)
		}
	}
}

func TestTerminalProtocolFixtures(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	installGiftClock(h, giftEpoch.Add(time.Hour))
	alice := mustCreateAccount(t, h, "FixtureAlice", "fixture-alice-phone")
	fixtureDir := filepath.Join("..", "..", "testdata", "protocol", "terminal")
	read := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(fixtureDir, name)) // #nosec G304 -- test-only fixture path
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	status, data := terminalPost(t, h, alice.DeviceToken, "/v1/terminal/boxes", read("box-request.json"))
	terminalExpectCreated(t, "submit the box fixture", status, data)
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/dress-up", read("dress-up-request.json"))
	terminalExpectCreated(t, "submit the dress-up fixture", status, data)
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/videos", read("video-request.json"))
	terminalExpectCreated(t, "submit the video fixture", status, data)
	terminalAssertVideoNumber(t, "fixture video", terminalVideoNumber(giftDecodeObject(t, data)))

	rankings := terminalRankingsGet(t, h, alice.DeviceToken)
	week := terminalRankWeek(t, rankings)
	var fixture struct {
		Records []struct {
			RecordID int    `json:"record_id"`
			Value    string `json:"value"`
		} `json:"records"`
	}
	decodeInto(t, read("rankings-request.json"), &fixture)
	values := make([]string, len(fixture.Records))
	recordIDs := make([]int64, len(fixture.Records))
	for i, record := range fixture.Records {
		recordIDs[i] = int64(record.RecordID)
		values[i] = record.Value
	}
	status, data = terminalRankSubmit(t, h, alice.DeviceToken, week, "ExampleTrainer", 1, 1, 25, recordIDs, values)
	terminalExpectOK(t, "submit the rankings fixture records", status, data)
}

// Replay publications bind their content requirements and the
// exact simulation context independently: two replays sharing an
// engine, ruleset, and species set stay distinguishable by the
// simulation set alone, and the stored bytes keep that binding
// across a restart without the server simulating anything.
func TestTerminalReplaySimulationContextPersists(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	clock := installGiftClock(h, giftEpoch.Add(3*time.Hour))
	alice := mustCreateAccount(t, h, "ReplayAlice", "replay-alice-phone")
	bob := mustCreateAccount(t, h, "ReplayBob", "replay-bob-phone")

	species := []any{
		qualifiedRefWire("gen4", "25"),
		qualifiedRefWire("species.gen5@1", "494"),
	}
	wantSpecies := [][2]string{{"gen4", "25"}, {"species.gen5@1", "494"}}

	firstRequired := []string{"moves.gen5@1", "species.gen5@1"}
	firstSim := []string{"sim.weather@1"}
	firstID := uuidpkg.New().String()
	firstReplay := qualifiedReplayWire("context-first")
	firstBody := qualifiedVideoBody(t, firstID, "SharedTrainer", "colosseum", species, firstRequired, firstSim, firstReplay)
	status, data := terminalPost(t, h, alice.DeviceToken, "/v1/terminal/videos", firstBody)
	terminalExpectCreated(t, "alice publishes first replay", status, data)
	firstCode := terminalVideoNumber(giftDecodeObject(t, data))
	terminalAssertVideoNumber(t, "first replay", firstCode)

	secondSpecies := []any{species[1], species[0]}
	secondRequired := []string{"moves.gen9@1", "species.gen5@1"}
	secondSim := []string{"sim.extra@1", "sim.weather@1"}
	secondID := uuidpkg.New().String()
	secondReplay := qualifiedReplayWire("context-second")
	secondBody := qualifiedVideoBody(t, secondID, "SharedTrainer", "colosseum", secondSpecies, secondRequired, secondSim, secondReplay)
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/videos", secondBody)
	terminalExpectCreated(t, "alice publishes second replay", status, data)
	secondCode := terminalVideoNumber(giftDecodeObject(t, data))
	terminalAssertVideoNumber(t, "second replay", secondCode)
	if firstCode == secondCode {
		t.Fatalf("distinct replays share video number %q", firstCode)
	}

	assertReplayContext := func(what string, obj map[string]any, required, simulation []string) {
		t.Helper()
		assertQualifiedCaps(t, what, obj, "required_capabilities", required)
		assertQualifiedCaps(t, what, obj, "simulation_capabilities", simulation)
		assertQualifiedRefList(t, what+" species", obj["species"], wantSpecies)
		if obj["schema"] != "gen4-replay-v2" {
			t.Errorf("%s schema = %v, want gen4-replay-v2", what, obj["schema"])
		}
		if engine, ok := obj["engine"].(map[string]any); !ok || engine["id"] != "synthetic-engine" || engine["version"] != "1" {
			t.Errorf("%s engine = %v, want the shared published engine", what, obj["engine"])
		}
		if obj["ruleset"] != "gen4-colosseum-single-free" {
			t.Errorf("%s ruleset = %v, want the shared published ruleset", what, obj["ruleset"])
		}
	}

	// List and top headers keep the two contexts apart and carry
	// no replay bytes.
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/videos?limit=20")
	expectStatus(t, "bob lists replay contexts", status, http.StatusOK, data)
	if strings.Contains(string(data), "initial_state_base64") {
		t.Errorf("replay list leaked initial state: %s", data)
	}
	entries := terminalEntries(t, "replay context list", data)
	firstEntry := terminalFindEntry(entries, firstID)
	secondEntry := terminalFindEntry(entries, secondID)
	if firstEntry == nil || secondEntry == nil {
		t.Fatalf("replay list ids = %v, want both replays", terminalListIDs(entries))
	}
	assertReplayContext("first replay header", firstEntry, firstRequired, firstSim)
	assertReplayContext("second replay header", secondEntry, secondRequired, secondSim)

	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/videos/top?scope=colosseum")
	expectStatus(t, "top replay contexts", status, http.StatusOK, data)
	entries = terminalEntries(t, "replay context top list", data)
	if top := terminalFindEntry(entries, secondID); top == nil {
		t.Fatalf("second replay missing from top list: %s", data)
	} else {
		assertReplayContext("second replay top header", top, secondRequired, secondSim)
	}

	// An exact retry replays the first publication; the same id
	// with only the simulation set altered conflicts, proving the
	// context is bound into the stored record.
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/videos", firstBody)
	terminalExpectCreated(t, "exact replay retry", status, data)
	if got := terminalVideoNumber(giftDecodeObject(t, data)); got != firstCode {
		t.Errorf("exact replay retry video number = %q, want %q", got, firstCode)
	}
	altered := qualifiedVideoBody(t, firstID, "SharedTrainer", "colosseum", species, firstRequired, secondSim, firstReplay)
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/videos", altered)
	expectStatus(t, "same replay id with altered simulation set", status, http.StatusConflict, data)

	// Malformed capability sets, duplicate species, a species
	// outside the declared requirements, the old replay schema,
	// and bare species numbers are refused and publish nothing.
	refusedIDs := []string{}
	refuse := func(what string, mutate func(body map[string]any)) {
		t.Helper()
		id := uuidpkg.New().String()
		body := giftDecodeObject(t, qualifiedVideoBody(t, id, "SharedTrainer", "colosseum", species, firstRequired, firstSim, qualifiedReplayWire("refused-"+what)))
		mutate(body)
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		status, data := terminalPost(t, h, alice.DeviceToken, "/v1/terminal/videos", raw)
		expectStatus(t, what, status, http.StatusBadRequest, data)
		refusedIDs = append(refusedIDs, id)
	}
	refuse("unsorted simulation set", func(body map[string]any) {
		body["simulation_capabilities"] = []any{"sim.weather@1", "sim.extra@1"}
	})
	refuse("missing required set", func(body map[string]any) {
		delete(body, "required_capabilities")
	})
	refuse("null simulation set", func(body map[string]any) {
		body["simulation_capabilities"] = nil
	})
	refuse("base label in simulation set", func(body map[string]any) {
		body["simulation_capabilities"] = []any{"gen4"}
	})
	refuse("duplicate video species", func(body map[string]any) {
		body["species"] = []any{qualifiedRefWire("gen4", "25"), qualifiedRefWire("gen4", "25")}
	})
	refuse("species outside declared requirements", func(body map[string]any) {
		body["required_capabilities"] = []any{"moves.gen5@1"}
	})
	refuse("old replay schema", func(body map[string]any) {
		body["replay"].(map[string]any)["schema"] = "gen4-replay-v1"
	})
	refuse("bare species numbers", func(body map[string]any) {
		body["species"] = []any{25, 494}
	})
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/videos?limit=20")
	expectStatus(t, "list after refused replays", status, http.StatusOK, data)
	entries = terminalEntries(t, "list after refused replays", data)
	for _, id := range refusedIDs {
		if terminalFindEntry(entries, id) != nil {
			t.Errorf("refused replay %s was published", id)
		}
	}

	// The stored canonical payload commits to the simulation
	// context: its digest matches the stored bytes, which carry
	// the exact set.
	var payload, storedDigest []byte
	if err := h.srv.db.QueryRowContext(context.Background(),
		"SELECT payload, payload_sha256 FROM terminal_publications WHERE id = ?", firstID).Scan(&payload, &storedDigest); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	if hex.EncodeToString(sum[:]) != hex.EncodeToString(storedDigest) {
		t.Errorf("stored replay payload digest does not commit to the canonical payload")
	}
	if !strings.Contains(string(payload), `"simulation_capabilities":["sim.weather@1"]`) {
		t.Errorf("stored replay payload does not carry the exact simulation set: %.300s", payload)
	}
	if !strings.Contains(string(payload), `"required_capabilities":["moves.gen5@1","species.gen5@1"]`) {
		t.Errorf("stored replay payload does not carry the exact content set: %.300s", payload)
	}

	// After restart both numbers resolve to the same opaque
	// replay bytes and contexts.
	h = h.restartSvc(t)
	h.srv.setNow(clock.Now)
	for _, tc := range []struct {
		what       string
		code       string
		required   []string
		simulation []string
		replay     map[string]any
	}{
		{"first replay after restart", firstCode, firstRequired, firstSim, firstReplay},
		{"second replay after restart", secondCode, secondRequired, secondSim, secondReplay},
	} {
		status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/videos/"+tc.code)
		expectStatus(t, tc.what, status, http.StatusOK, data)
		detail := giftDecodeObject(t, data)
		assertReplayContext(tc.what, detail, tc.required, tc.simulation)
		if got := terminalVideoNumber(detail); got != tc.code {
			t.Errorf("%s: video number = %q, want the stable %q", tc.what, got, tc.code)
		}
		replayDetail, _ := detail["replay"].(map[string]any)
		if replayDetail == nil {
			t.Fatalf("%s: no replay carried: %s", tc.what, data)
		}
		if replayDetail["schema"] != "gen4-replay-v2" {
			t.Errorf("%s: replay schema = %v, want gen4-replay-v2", tc.what, replayDetail["schema"])
		}
		if replayDetail["initial_state_base64"] != tc.replay["initial_state_base64"] ||
			replayDetail["initial_state_sha256"] != tc.replay["initial_state_sha256"] {
			t.Errorf("%s: opaque initial state changed across restart", tc.what)
		}
	}
}

// Qualified references keep their per-field base ranges and gaps,
// custom semantic tokens are admitted only with their namespace
// declared, and every capability set is a required non-nil list.
func TestTerminalQualifiedBoundsAndRequirements(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	installGiftClock(h, giftEpoch.Add(time.Hour))
	alice := mustCreateAccount(t, h, "BoundsAlice", "bounds-alice-phone")

	boxMutant := func(mutate func(body map[string]any)) []byte {
		body := giftDecodeObject(t, terminalBoxBody(t, uuidpkg.New().String(), "SharedTrainer", "BoundsBox", 1, 2))
		mutate(body)
		body["publication_id"] = uuidpkg.New().String()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	slot0 := func(body map[string]any) map[string]any {
		return body["slots"].([]any)[0].(map[string]any)
	}
	ref := func(namespace, id string) map[string]any {
		return map[string]any{"namespace": namespace, "id": id}
	}
	refuseBox := func(what string, mutate func(body map[string]any)) {
		t.Helper()
		raw := boxMutant(mutate)
		status, data := terminalPost(t, h, alice.DeviceToken, "/v1/terminal/boxes", raw)
		expectStatus(t, what, status, http.StatusBadRequest, data)
	}
	refuseBox("wallpaper in the base gap", func(b map[string]any) { b["wallpaper"] = ref("gen4", "16") })
	refuseBox("wallpaper above the base range", func(b map[string]any) { b["wallpaper"] = ref("gen4", "40") })
	refuseBox("base species zero", func(b map[string]any) { slot0(b)["species"] = ref("gen4", "0") })
	refuseBox("base form above range", func(b map[string]any) { slot0(b)["form"] = ref("gen4", "32") })
	refuseBox("custom form without its requirement", func(b map[string]any) { slot0(b)["form"] = ref("forms.regional@1", "kantonian") })
	refuseBox("non-base zero species", func(b map[string]any) {
		slot0(b)["species"] = ref("species.gen5@1", "0")
		b["required_capabilities"] = []any{"species.gen5@1"}
	})
	refuseBox("non-base species with leading zero", func(b map[string]any) {
		slot0(b)["species"] = ref("species.gen5@1", "0494")
		b["required_capabilities"] = []any{"species.gen5@1"}
	})
	refuseBox("null required set", func(b map[string]any) { b["required_capabilities"] = nil })
	refuseBox("missing required set", func(b map[string]any) { delete(b, "required_capabilities") })
	refuseBox("unsorted required set", func(b map[string]any) { b["required_capabilities"] = []any{"species.gen9@1", "species.gen5@1"} })
	refuseBox("base label in required set", func(b map[string]any) { b["required_capabilities"] = []any{"gen4"} })
	refuseBox("duplicate required entries", func(b map[string]any) { b["required_capabilities"] = []any{"species.gen5@1", "species.gen5@1"} })
	// A capability set whose canonical encoding exceeds the bound
	// is refused before any row exists.
	longCaps := make([]any, 60)
	for i := range longCaps {
		longCaps[i] = fmt.Sprintf("cap%02d-%s", i, strings.Repeat("x", 72))
	}
	refuseBox("oversized required set", func(b map[string]any) { b["required_capabilities"] = longCaps })

	// The bonus wallpaper range and a named custom wallpaper with
	// its requirement declared both publish.
	for what, mutate := range map[string]func(body map[string]any){
		"bonus base wallpaper": func(b map[string]any) { b["wallpaper"] = ref("gen4", "32") },
		"named custom wallpaper": func(b map[string]any) {
			b["wallpaper"] = ref("wallpaper.aurora@1", "glimmer-x.y_z")
			b["required_capabilities"] = []any{"wallpaper.aurora@1"}
		},
		"custom form with requirement": func(b map[string]any) {
			slot0(b)["form"] = ref("forms.regional@1", "kantonian")
			b["required_capabilities"] = []any{"forms.regional@1"}
		},
	} {
		status, data := terminalPost(t, h, alice.DeviceToken, "/v1/terminal/boxes", boxMutant(mutate))
		terminalExpectCreated(t, what, status, data)
	}

	dressMutant := func(mutate func(body map[string]any)) []byte {
		body := giftDecodeObject(t, terminalDressUpBody(t, uuidpkg.New().String(), "SharedTrainer", 1, 2, 1))
		mutate(body)
		body["publication_id"] = uuidpkg.New().String()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	composition := func(body map[string]any) map[string]any {
		return body["composition"].(map[string]any)
	}
	message := func(body map[string]any) {
		composition(body)["message"] = map[string]any{
			"bank_id":    ref("gen4", "0"),
			"message_id": ref("gen4", "0"),
			"word_ids":   []any{ref("gen4", "0")},
		}
	}
	refuseDress := func(what string, mutate func(body map[string]any)) {
		t.Helper()
		status, data := terminalPost(t, h, alice.DeviceToken, "/v1/terminal/dress-up", dressMutant(mutate))
		expectStatus(t, what, status, http.StatusBadRequest, data)
	}
	refuseDress("backdrop above base range", func(b map[string]any) { composition(b)["backdrop"] = ref("gen4", "18") })
	refuseDress("custom backdrop without requirement", func(b map[string]any) { composition(b)["backdrop"] = ref("backdrop.aurora@1", "lagoon") })
	refuseDress("accessory above base range", func(b map[string]any) {
		composition(b)["accessories"].([]any)[0].(map[string]any)["asset_id"] = ref("gen4", "100")
	})
	refuseDress("custom accessory without requirement", func(b map[string]any) {
		composition(b)["accessories"].([]any)[0].(map[string]any)["asset_id"] = ref("accessories.aurora@1", "ribbon-1")
	})
	refuseDress("message bank above base range", func(b map[string]any) {
		message(b)
		composition(b)["message"].(map[string]any)["bank_id"] = ref("gen4", "5")
	})
	refuseDress("custom word without requirement", func(b map[string]any) {
		message(b)
		composition(b)["message"].(map[string]any)["word_ids"] = []any{ref("words.aurora@1", "hello")}
	})
	refuseDress("null dress-up required set", func(b map[string]any) { b["required_capabilities"] = nil })

	// A video species list is capped at twenty-four distinct keys.
	manySpecies := make([]any, 25)
	for i := range manySpecies {
		manySpecies[i] = ref("gen4", strconv.Itoa(i+1))
	}
	manyBody := giftDecodeObject(t, qualifiedVideoBody(t, uuidpkg.New().String(), "SharedTrainer", "colosseum", manySpecies, []string{}, []string{}, qualifiedReplayWire("bounds-many")))
	status, data := terminalPost(t, h, alice.DeviceToken, "/v1/terminal/videos", mustJSONBytes(t, manyBody))
	expectStatus(t, "video with twenty-five species", status, http.StatusBadRequest, data)

	// A canonical replay past the publication payload bound is
	// refused as too large before any row lands.
	bigReplay := qualifiedReplayWire("bounds-big")
	batches := make([]any, 1500)
	choiceRaw := []byte("bounds-big-choice")
	for i := range batches {
		batches[i] = map[string]any{
			"boundary":       i,
			"required_slots": []int{0},
			"choices": []any{map[string]any{
				"seat":          0,
				"choice_base64": base64.StdEncoding.EncodeToString(choiceRaw),
				"sha256":        sha256Hex(choiceRaw),
			}},
			"state_sha256": sha256Hex([]byte(fmt.Sprintf("bounds-big-state-%d", i))),
		}
	}
	bigReplay["batches"] = batches
	bigID := uuidpkg.New().String()
	bigBody := qualifiedVideoBody(t, bigID, "SharedTrainer", "colosseum",
		[]any{ref("gen4", "25")}, []string{}, []string{}, bigReplay)
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/videos", bigBody)
	expectStatus(t, "video past the canonical payload bound", status, http.StatusRequestEntityTooLarge, data)
	status, data = terminalGet(t, h, alice.DeviceToken, "/v1/terminal/videos?limit=20")
	expectStatus(t, "list after oversized replay", status, http.StatusOK, data)
	if entry := terminalFindEntry(terminalEntries(t, "list after oversized replay", data), bigID); entry != nil {
		t.Errorf("oversized replay was published: %v", entry)
	}
}

// The protocol fixtures encode to fixed canonical payload digests:
// the v2 field order and labels are pinned independently of any
// stamped profile, which is unstamped here by construction.
func TestTerminalProtocolFixtureCanonicalHashes(t *testing.T) {
	fixtureDir := filepath.Join("..", "..", "testdata", "protocol", "terminal")
	read := func(name string) []byte {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(fixtureDir, name)) // #nosec G304 -- test-only fixture path
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	boxRaw := read("box-request.json")
	var boxReq terminalBoxRequest
	if err := decodeJSONBytes(boxRaw, &boxReq); err != nil {
		t.Fatal(err)
	}
	_, _, boxPayload, err := validateTerminalBox(&boxReq)
	if err != nil {
		t.Fatal(err)
	}
	boxCanonical, err := json.Marshal(boxPayload)
	if err != nil {
		t.Fatal(err)
	}
	if got := sha256Hex(boxCanonical); got != "b73ca43348631239ab6bddf0a416d1cf817c7c1f4da5f6aa23103bcc7e7315d5" {
		t.Errorf("box fixture canonical sha256 = %s, want the pinned v2 digest", got)
	}
	if boxPayload.Schema != "gen4-box-v2" {
		t.Errorf("box fixture schema = %q, want gen4-box-v2", boxPayload.Schema)
	}

	dressRaw := read("dress-up-request.json")
	var dressReq terminalDressUpRequest
	if err := decodeJSONBytes(dressRaw, &dressReq); err != nil {
		t.Fatal(err)
	}
	_, _, dressPayload, err := validateTerminalDressUp(&dressReq)
	if err != nil {
		t.Fatal(err)
	}
	dressCanonical, err := json.Marshal(dressPayload)
	if err != nil {
		t.Fatal(err)
	}
	if got := sha256Hex(dressCanonical); got != "547885eca67ea21de7cf3d9312edce5bf568ae956a4e318e5084ff4830d160e5" {
		t.Errorf("dress-up fixture canonical sha256 = %s, want the pinned v2 digest", got)
	}
	if dressPayload.Schema != "gen4-dress-up-v2" {
		t.Errorf("dress-up fixture schema = %q, want gen4-dress-up-v2", dressPayload.Schema)
	}

	videoRaw := read("video-request.json")
	var videoReq terminalVideoRequest
	if err := decodeJSONBytes(videoRaw, &videoReq); err != nil {
		t.Fatal(err)
	}
	_, _, videoPayload, err := validateTerminalVideo(&videoReq)
	if err != nil {
		t.Fatal(err)
	}
	videoCanonical, err := json.Marshal(videoPayload)
	if err != nil {
		t.Fatal(err)
	}
	if got := sha256Hex(videoCanonical); got != "d70be3da893816b6d4c0bc3b7ea8fe150826bab1334092c48588fe375850d39f" {
		t.Errorf("video fixture canonical sha256 = %s, want the pinned v2 digest", got)
	}
	if videoPayload.Schema != "gen4-replay-v2" || videoPayload.Replay.Schema != "gen4-replay-v2" {
		t.Errorf("video fixture schemas = %q/%q, want gen4-replay-v2", videoPayload.Schema, videoPayload.Replay.Schema)
	}
	if videoPayload.RequiredCapabilities == nil || videoPayload.SimulationCapabilities == nil {
		t.Errorf("video fixture capability sets = %v/%v, want present empty sets", videoPayload.RequiredCapabilities, videoPayload.SimulationCapabilities)
	}
}
