package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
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
		{"bidirectional control in trainer name", func(p map[string]any) { p["trainer_name"] = "Bad\u202eName" }},
		{"trainer name too long", func(p map[string]any) { p["trainer_name"] = strings.Repeat("a", 33) }},
		{"avatar with space", func(p map[string]any) { p["avatar_id"] = "bad avatar" }},
		{"country out of range", func(p map[string]any) { p["country"] = 256 }},
		{"region without country", func(p map[string]any) { p["country"] = 0; p["region"] = 2 }},
		{"client supplied report reference", func(p map[string]any) { p["report_ref"] = strings.Repeat("a", 32) }},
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
	cfg.StorageBudgetBytes = 14000
	h := startSvcCfg(t, dir, nil, cfg)
	installGiftClock(h, giftEpoch.Add(time.Hour))
	alice := mustCreateAccount(t, h, "QuotaAlice", "quota-alice-phone")

	// Each box charges its publication base plus payload and
	// profile bytes against the shared budget; the budget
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
	if len(terminalRankedRecords) != 87 {
		t.Fatalf("ranked record table holds %d entries, want 87", len(terminalRankedRecords))
	}
	supported := terminalSupportedRecordIDs()
	if len(supported) != 71 {
		t.Fatalf("supported records = %d, want 71", len(supported))
	}
	unsupported := map[int]bool{}
	gameStats := map[int]bool{}
	parts := make([]string, 0, len(terminalRankedRecords))
	for index, record := range terminalRankedRecords {
		if record.recordID != index+1 {
			t.Fatalf("record at position %d has identifier %d, want %d", index, record.recordID, index+1)
		}
		parts = append(parts, strconv.Itoa(record.recordID)+":"+strconv.Itoa(record.gameStat))
		if record.supported {
			if record.gameStat < 0 {
				t.Fatalf("supported record %d carries no game statistic", record.recordID)
			}
			if gameStats[record.gameStat] {
				t.Fatalf("game statistic %d claimed by two records", record.gameStat)
			}
			gameStats[record.gameStat] = true
		} else {
			if record.gameStat != -1 {
				t.Fatalf("unsupported record %d carries game statistic %d, want the none marker", record.recordID, record.gameStat)
			}
			unsupported[record.recordID] = true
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
	badSchema["schema"] = "gen4-replay-v2"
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

func TestTerminalRankingValueBoundsAndExpiryCleanup(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	clock := installGiftClock(h, giftEpoch.Add(24*time.Hour))
	alice := mustCreateAccount(t, h, "BoundAlice", "bound-alice-phone")
	rankings := terminalRankingsGet(t, h, alice.DeviceToken)
	week := terminalRankWeek(t, rankings)
	records := terminalSelectedRecordIDs(t, rankings)
	for _, bad := range []string{"4294967296", "-1", "010", "1.5", ""} {
		status, data := terminalRankSubmit(t, h, alice.DeviceToken, week, "BoundTrainer", 1, 1, 25, records, []string{bad, "1", "1"})
		if status != http.StatusBadRequest {
			t.Errorf("record value %q: status = %d, want 400 (body: %s)", bad, status, data)
		}
	}
	status, data := terminalRankSubmit(t, h, alice.DeviceToken, week, "BoundTrainer", 1, 1, 25, records, []string{"4294967295", "1", "1"})
	terminalExpectOK(t, "submit the largest uint32 value", status, data)

	// Ranking rows past the retained weeks are purged by the
	// bounded cleanup.
	clock.Set(giftEpoch.Add(24*time.Hour + 5*7*24*time.Hour))
	h.srv.runDurableCleanup()
	var remaining int
	if err := h.srv.db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM terminal_rankings WHERE week = ?", week).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("ranking rows for week %d after cleanup = %d, want 0", week, remaining)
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
