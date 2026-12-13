package server

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Weekly group standings and voluntary location over real HTTP
// against a real disk database, with the server clock driven
// across week boundaries through the ordinary now seam. Standings
// are group totals only: no individual leaderboard exists.

func terminalRankingsGet(t *testing.T, h *svcHandle, token string) map[string]any {
	t.Helper()
	status, data := terminalGet(t, h, token, "/v1/terminal/rankings?competition_ruleset=gen4-retail@1")
	if status == http.StatusNotFound {
		t.Fatalf("rankings endpoint is missing: GET /v1/terminal/rankings = 404 (%s)", data)
	}
	expectStatus(t, "read rankings", status, http.StatusOK, data)
	return giftDecodeObject(t, data)
}

func terminalRankWeek(t *testing.T, obj map[string]any) int64 {
	t.Helper()
	if week, ok := terminalCountField(obj, "week", "current_week", "week_id"); ok {
		return week
	}
	t.Fatalf("rankings response carries no week: %v", obj)
	return 0
}

// terminalSelectedRecordIDs extracts the three record identifiers
// selected for the current week from the rankings response.
func terminalSelectedRecordIDs(t *testing.T, obj map[string]any) []int64 {
	t.Helper()
	candidates := []string{
		"selected_record_ids", "selected_ids", "record_ids",
		"selected_records", "current_record_ids", "records",
	}
	for _, key := range candidates {
		raw, ok := obj[key].([]any)
		if !ok || len(raw) != 3 {
			continue
		}
		ids := make([]int64, 0, 3)
		valid := true
		for _, item := range raw {
			if entry, isObj := item.(map[string]any); isObj {
				n, isNum := terminalCountField(entry, "record_id", "id")
				if !isNum {
					valid = false
					break
				}
				ids = append(ids, n)
				continue
			}
			n, isNum := terminalIntValue(item)
			if !isNum {
				valid = false
				break
			}
			ids = append(ids, n)
		}
		if valid {
			return ids
		}
	}
	t.Fatalf("rankings response carries no three selected record ids: %v", obj)
	return nil
}

type terminalScoreEntry struct {
	record    int64
	hasRecord bool
	score     int64
}

// terminalCollectScores walks one standings subtree collecting
// the score carried for one group value. Group identity may sit
// on the entry itself or on an enclosing section; record identity
// may be inherited from an enclosing record section.
func terminalCollectScores(node any, groupKey string, gid int64, inSection bool, recordCtx int64, hasRecord bool, skipZero bool, out *[]terminalScoreEntry) {
	switch v := node.(type) {
	case map[string]any:
		rec, hasRec := recordCtx, hasRecord
		if n, ok := terminalCountField(v, "record_id"); ok {
			rec, hasRec = n, true
		}
		entryGID, hasGID := int64(0), false
		if groupKey == "favorite_species" {
			if ref, isRef := v[groupKey].(map[string]any); isRef && ref["namespace"] == "gen4" {
				if idText, isText := ref["id"].(string); isText {
					if n, err := strconv.ParseInt(idText, 10, 64); err == nil {
						entryGID, hasGID = n, true
					}
				}
			}
		}
		if !hasGID {
			if n, ok := terminalCountField(v, groupKey); ok {
				entryGID, hasGID = n, true
			} else if inSection {
				entryGID, hasGID = terminalCountField(v, "id", "group_id", "key")
			}
		}
		if hasGID && entryGID == gid {
			for _, key := range []string{"score", "total", "points", "value"} {
				raw, present := v[key]
				if !present {
					continue
				}
				if n, ok := terminalIntValue(raw); ok {
					if !(skipZero && n == 0) {
						*out = append(*out, terminalScoreEntry{record: rec, hasRecord: hasRec, score: n})
					}
					break
				}
			}
		}
		for key, child := range v {
			terminalCollectScores(child, groupKey, gid, inSection || key == groupKey, rec, hasRec, skipZero, out)
		}
	case []any:
		for _, child := range v {
			terminalCollectScores(child, groupKey, gid, inSection, recordCtx, hasRecord, skipZero, out)
		}
	}
}

// terminalFindWeek locates the standings object for one week value
// anywhere in the rankings response.
func terminalFindWeek(node any, week int64) map[string]any {
	switch v := node.(type) {
	case map[string]any:
		if n, ok := terminalCountField(v, "week"); ok && n == week {
			return v
		}
		for _, child := range v {
			if found := terminalFindWeek(child, week); found != nil {
				return found
			}
		}
	case []any:
		for _, child := range v {
			if found := terminalFindWeek(child, week); found != nil {
				return found
			}
		}
	}
	return nil
}

// terminalAssertGroupScores proves the group total for one value:
// per-record when entries carry record identity, otherwise as an
// exact set of the three record totals.
func terminalAssertGroupScores(t *testing.T, what string, root any, groupKey string, gid int64, records []int64, expected []int64, skipZero bool) {
	t.Helper()
	var collected []terminalScoreEntry
	terminalCollectScores(root, groupKey, gid, false, 0, false, skipZero, &collected)
	if len(collected) == 0 {
		t.Fatalf("%s: no standings entry for %s=%d in %v", what, groupKey, gid, root)
	}
	anyRecord := false
	for _, entry := range collected {
		if entry.hasRecord {
			anyRecord = true
			break
		}
	}
	if anyRecord {
		byRecord := map[int64]int64{}
		for _, entry := range collected {
			if entry.hasRecord {
				if _, dup := byRecord[entry.record]; !dup {
					byRecord[entry.record] = entry.score
				}
			}
		}
		for i, record := range records {
			got, present := byRecord[record]
			if !present {
				t.Fatalf("%s: no entry for record %d (entries: %v)", what, record, collected)
			}
			if got != expected[i] {
				t.Errorf("%s: %s=%d record %d score = %d, want %d", what, groupKey, gid, record, got, expected[i])
			}
		}
		return
	}
	got := make([]int64, 0, len(collected))
	for _, entry := range collected {
		got = append(got, entry.score)
	}
	wantSorted := sortedTermInts(expected)
	gotSorted := sortedTermInts(got)
	if len(gotSorted) != len(wantSorted) {
		t.Fatalf("%s: %s=%d scores = %v, want the three record totals %v", what, groupKey, gid, gotSorted, wantSorted)
	}
	for i := range wantSorted {
		if gotSorted[i] != wantSorted[i] {
			t.Fatalf("%s: %s=%d scores = %v, want the three record totals %v", what, groupKey, gid, gotSorted, wantSorted)
		}
	}
}

func terminalRankSubmit(t *testing.T, h *svcHandle, token string, week int64, trainer string, trainerType, birthMonth, favoriteSpecies int, records []int64, values []string) (int, []byte) {
	t.Helper()
	wire := make([]any, len(records))
	for i := range records {
		wire[i] = map[string]any{"record_id": records[i], "value": values[i]}
	}
	body, err := json.Marshal(map[string]any{
		"profile":             terminalProfile(trainer, 1, 2),
		"trainer_type":        trainerType,
		"birth_month":         birthMonth,
		"competition_ruleset": "gen4-retail@1",
		"favorite_species":    qualifiedRefWire("gen4", strconv.Itoa(favoriteSpecies)),
		"records":             wire,
	})
	if err != nil {
		t.Fatal(err)
	}
	path := "/v1/terminal/rankings/" + strconv.FormatInt(week, 10)
	status, _, data := onlineDo(t, h, http.MethodPut, path, body, mutationHeaders(token, h.epoch, randomKey(t)))
	return status, data
}

// terminalGeonetCount looks for an aggregated location count for
// one country/region pair anywhere in a Geonet response.
func terminalGeonetCount(node any, country, region int) (int64, bool) {
	switch v := node.(type) {
	case map[string]any:
		c, hasCountry := terminalCountField(v, "country")
		r, hasRegion := terminalCountField(v, "region")
		if hasCountry && hasRegion && c == int64(country) && r == int64(region) {
			if n, ok := terminalCountField(v, "count", "accounts", "users", "total", "entries"); ok {
				return n, true
			}
		}
		for _, child := range v {
			if n, ok := terminalGeonetCount(child, country, region); ok {
				return n, true
			}
		}
	case []any:
		for _, child := range v {
			if n, ok := terminalGeonetCount(child, country, region); ok {
				return n, true
			}
		}
	}
	return 0, false
}

func terminalGeonetGet(t *testing.T, h *svcHandle, token string) (int, []byte) {
	t.Helper()
	return terminalGet(t, h, token, "/v1/terminal/geonet")
}

func terminalGeonetPut(t *testing.T, h *svcHandle, token string, country, region int) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"country": country, "region": region})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data := onlineDo(t, h, http.MethodPut, "/v1/terminal/geonet", body, mutationHeaders(token, h.epoch, randomKey(t)))
	return status, data
}

func TestTerminalWeeklyRankingsAndGeonet(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	clock := installGiftClock(h, giftEpoch.Add(24*time.Hour))

	alice := mustCreateAccount(t, h, "RankAlice", "rank-alice-phone")
	bob := mustCreateAccount(t, h, "RankBob", "rank-bob-phone")
	carol := mustCreateAccount(t, h, "RankCarol", "rank-carol-phone")

	rankings := terminalRankingsGet(t, h, alice.DeviceToken)
	week := terminalRankWeek(t, rankings)
	records := terminalSelectedRecordIDs(t, rankings)
	seen := map[int64]bool{}
	for _, record := range records {
		if seen[record] {
			t.Fatalf("selected record ids = %v, want three distinct ids", records)
		}
		seen[record] = true
	}

	// Submission is a PUT on the week resource; other methods
	// are refused without touching standings.
	{
		values := []string{"1", "2", "3"}
		wire := make([]any, len(records))
		for i := range records {
			wire[i] = map[string]any{"record_id": records[i], "value": values[i]}
		}
		body, err := json.Marshal(map[string]any{
			"profile":             terminalProfile("RankAlice", 1, 2),
			"trainer_type":        1,
			"birth_month":         1,
			"competition_ruleset": "gen4-retail@1",
			"favorite_species":    qualifiedRefWire("gen4", "25"),
			"records":             wire,
		})
		if err != nil {
			t.Fatal(err)
		}
		path := "/v1/terminal/rankings/" + strconv.FormatInt(week, 10)
		methodStatus, _, methodData := onlineDo(t, h, http.MethodPost, path, body, mutationHeaders(alice.DeviceToken, h.epoch, randomKey(t)))
		if methodStatus != http.StatusMethodNotAllowed {
			t.Fatalf("POST rankings submit = %d (%s), want 405", methodStatus, methodData)
		}
	}

	// Record values are canonical uint32 decimals; the largest
	// value is admitted. A fourth account in its own groups
	// carries this phase so the shared-group totals below stay
	// exact.
	dave := mustCreateAccount(t, h, "RankDave", "rank-dave-phone")
	for _, bad := range []string{"4294967296", "-1", "010", "1.5", ""} {
		bStatus, bData := terminalRankSubmit(t, h, dave.DeviceToken, week, "BoundTrainer", 3, 3, 200, records, []string{bad, "1", "1"})
		if bStatus != http.StatusBadRequest {
			t.Errorf("record value %q: status = %d, want 400 (body: %s)", bad, bStatus, bData)
		}
	}
	bStatus, bData := terminalRankSubmit(t, h, dave.DeviceToken, week, "BoundTrainer", 3, 3, 200, records, []string{"4294967295", "1", "1"})
	terminalExpectOK(t, "submit the largest uint32 value", bStatus, bData)

	// Three accounts contribute once each under frozen group
	// memberships: alice and bob share trainer type 1, birth
	// month 1, and favorite species 25; carol stands alone in
	// every group with a different favorite species.
	status, data := terminalRankSubmit(t, h, alice.DeviceToken, week, "SharedTrainer", 1, 1, 25, records, []string{"100", "200", "300"})
	terminalExpectOK(t, "alice submits week records", status, data)
	status, data = terminalRankSubmit(t, h, bob.DeviceToken, week, "SharedTrainer", 1, 1, 25, records, []string{"50", "50", "50"})
	terminalExpectOK(t, "bob submits week records", status, data)
	status, data = terminalRankSubmit(t, h, carol.DeviceToken, week, "SharedTrainer", 2, 2, 133, records, []string{"7", "7", "7"})
	terminalExpectOK(t, "carol submits week records", status, data)

	// A repeat submission keeps only per-record maxima: alice's
	// first record rises to 150 while nothing double-counts.
	status, data = terminalRankSubmit(t, h, alice.DeviceToken, week, "SharedTrainer", 1, 1, 25, records, []string{"150", "200", "250"})
	terminalExpectOK(t, "alice resubmits week records", status, data)

	rankings = terminalRankingsGet(t, h, alice.DeviceToken)
	if got := terminalRankWeek(t, rankings); got != week {
		t.Fatalf("current week = %d, want the submission week %d", got, week)
	}
	current := terminalFindWeek(rankings, week)
	if current == nil {
		current = rankings
	}
	sharedSums := []int64{200, 250, 350}
	terminalAssertGroupScores(t, "current trainer-type standings", current, "trainer_type", 1, records, sharedSums, false)
	terminalAssertGroupScores(t, "current birth-month standings", current, "birth_month", 1, records, sharedSums, false)
	terminalAssertGroupScores(t, "current favorite-species standings", current, "favorite_species", 25, records, sharedSums, false)
	terminalAssertGroupScores(t, "current lone species standings", current, "favorite_species", 133, records, []int64{7, 7, 7}, false)

	// Group membership is frozen for the week: alice cannot move
	// to another trainer type, and the totals above still stand.
	status, data = terminalRankSubmit(t, h, alice.DeviceToken, week, "SharedTrainer", 2, 1, 25, records, []string{"999", "999", "999"})
	expectStatus(t, "alice changes trainer type mid-week", status, http.StatusConflict, data)
	rankings = terminalRankingsGet(t, h, alice.DeviceToken)
	current = terminalFindWeek(rankings, week)
	if current == nil {
		current = rankings
	}
	terminalAssertGroupScores(t, "trainer-type standings after group-change attempt", current, "trainer_type", 1, records, sharedSums, false)

	// Location is voluntary only: two accounts opt into one pair,
	// a third never opts in, an impossible pair is refused, and
	// no account identifier appears in any Geonet response.
	status, data = terminalGeonetPut(t, h, bob.DeviceToken, 2, 2)
	terminalExpectOK(t, "bob opts into a location", status, data)
	status, data = terminalGeonetPut(t, h, carol.DeviceToken, 2, 2)
	terminalExpectOK(t, "carol opts into the same location", status, data)
	status, data = terminalGeonetPut(t, h, alice.DeviceToken, 0, 2)
	expectStatus(t, "region without a country", status, http.StatusBadRequest, data)

	status, data = terminalGeonetGet(t, h, bob.DeviceToken)
	expectStatus(t, "bob reads his location", status, http.StatusOK, data)
	own := giftDecodeObject(t, data)
	if c, ok := terminalCountField(own, "country"); !ok || c != 2 {
		t.Errorf("bob geonet country = %v, want his chosen 2", own["country"])
	}
	if r, ok := terminalCountField(own, "region"); !ok || r != 2 {
		t.Errorf("bob geonet region = %v, want his chosen 2", own["region"])
	}
	if n, ok := terminalGeonetCount(own, 2, 2); !ok {
		t.Errorf("geonet response carries no aggregated count for the opted-in pair: %s", data)
	} else if n != 2 {
		t.Errorf("geonet aggregated count = %d, want the two opted-in accounts", n)
	}
	assertAbsentFromBytes(t, "bob geonet response", data, bob.AccountID, carol.AccountID, alice.AccountID)

	status, data = terminalGeonetGet(t, h, alice.DeviceToken)
	expectStatus(t, "non-opted-in account reads geonet", status, http.StatusOK, data)
	own = giftDecodeObject(t, data)
	if c, ok := terminalCountField(own, "country"); !ok || c != 0 {
		t.Errorf("alice geonet country = %v, want the unset 0", own["country"])
	}
	if r, ok := terminalCountField(own, "region"); !ok || r != 0 {
		t.Errorf("alice geonet region = %v, want the unset 0", own["region"])
	}

	// Crossing into the next week closes the old one: current
	// standings restart, last week keeps its totals, and a late
	// submission to the closed week is refused as stale.
	clock.Set(giftEpoch.Add(24*time.Hour + 7*24*time.Hour))
	rankings = terminalRankingsGet(t, h, alice.DeviceToken)
	newWeek := terminalRankWeek(t, rankings)
	if newWeek != week+1 {
		t.Fatalf("week after advancing seven days = %d, want %d", newWeek, week+1)
	}
	previous := terminalFindWeek(rankings, week)
	if previous == nil {
		previous = rankings
	}
	terminalAssertGroupScores(t, "last week trainer-type standings", previous, "trainer_type", 1, records, sharedSums, true)

	status, data = terminalRankSubmit(t, h, alice.DeviceToken, week, "SharedTrainer", 1, 1, 25, records, []string{"1", "1", "1"})
	expectStatus(t, "submit into the closed week", status, http.StatusConflict, data)
	assertErrorCode(t, "submit into the closed week", data, status, "ranking_week_changed")

	// Banning bob offline removes his contribution from the
	// visible totals and from the location aggregate, while the
	// remaining contributors and the prior week stay readable.
	dirPath := h.dir
	h.stop()
	setModerationBanOffline(t, dirPath, bob.AccountID, "synthetic operator ban")
	h = startSvc(t, dirPath, nil)
	h.srv.setNow(clock.Now)

	rankings = terminalRankingsGet(t, h, alice.DeviceToken)
	previous = terminalFindWeek(rankings, week)
	if previous == nil {
		previous = rankings
	}
	terminalAssertGroupScores(t, "last week standings after ban", previous, "trainer_type", 1, records, []int64{150, 200, 300}, true)

	status, data = terminalGeonetGet(t, h, carol.DeviceToken)
	expectStatus(t, "carol reads geonet after peer ban", status, http.StatusOK, data)
	own = giftDecodeObject(t, data)
	if n, ok := terminalGeonetCount(own, 2, 2); !ok {
		t.Errorf("geonet response after ban carries no aggregated count: %s", data)
	} else if n != 1 {
		t.Errorf("geonet aggregated count after ban = %d, want only the remaining opted-in account", n)
	}

	// Clearing is explicit: carol withdraws to the unset pair and
	// the aggregate follows.
	status, data = terminalGeonetPut(t, h, carol.DeviceToken, 0, 0)
	terminalExpectOK(t, "carol clears her location", status, data)
	status, data = terminalGeonetGet(t, h, carol.DeviceToken)
	expectStatus(t, "carol reads cleared location", status, http.StatusOK, data)
	own = giftDecodeObject(t, data)
	if c, ok := terminalCountField(own, "country"); !ok || c != 0 {
		t.Errorf("carol cleared country = %v, want 0", own["country"])
	}
	if r, ok := terminalCountField(own, "region"); !ok || r != 0 {
		t.Errorf("carol cleared region = %v, want 0", own["region"])
	}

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

func terminalRankingsGetRule(t *testing.T, h *svcHandle, token, rule string) (int, []byte, map[string]any) {
	t.Helper()
	path := "/v1/terminal/rankings"
	if rule != "" {
		path += "?competition_ruleset=" + rule
	}
	status, data := terminalGet(t, h, token, path)
	if status != http.StatusOK {
		return status, data, nil
	}
	return status, data, giftDecodeObject(t, data)
}

func terminalRankSubmitQualified(t *testing.T, h *svcHandle, token string, week int64, trainer string, trainerType, birthMonth int, favNS, favID, rule string, records []int64, values []string) (int, []byte) {
	t.Helper()
	wire := make([]any, len(records))
	for i := range records {
		wire[i] = map[string]any{"record_id": records[i], "value": values[i]}
	}
	body, err := json.Marshal(map[string]any{
		"profile":             terminalProfile(trainer, 1, 2),
		"trainer_type":        trainerType,
		"birth_month":         birthMonth,
		"favorite_species":    qualifiedRefWire(favNS, favID),
		"competition_ruleset": rule,
		"records":             wire,
	})
	if err != nil {
		t.Fatal(err)
	}
	path := "/v1/terminal/rankings/" + strconv.FormatInt(week, 10)
	status, _, data := onlineDo(t, h, http.MethodPut, path, body, mutationHeaders(token, h.epoch, randomKey(t)))
	return status, data
}

// terminalFavSpecies extracts one record's qualified favorite
// species standings as canonical keys and scores, in order.
func terminalFavSpecies(t *testing.T, section map[string]any, recordIndex int) ([]string, []int64) {
	t.Helper()
	records, ok := section["records"].([]any)
	if !ok || recordIndex >= len(records) {
		t.Fatalf("standings section carries no record %d: %v", recordIndex, section)
	}
	record, ok := records[recordIndex].(map[string]any)
	if !ok {
		t.Fatalf("standings record %d is not an object", recordIndex)
	}
	raw, ok := record["favorite_species"].([]any)
	if !ok {
		t.Fatalf("record favorite_species = %v, want qualified entries", record["favorite_species"])
	}
	keys := make([]string, 0, len(raw))
	scores := make([]int64, 0, len(raw))
	for _, item := range raw {
		entry, isObj := item.(map[string]any)
		if !isObj {
			t.Fatalf("favorite species entry is not an object: %v", item)
		}
		ref, isRef := entry["favorite_species"].(map[string]any)
		if !isRef {
			t.Fatalf("favorite species entry carries no qualified reference: %v", entry)
		}
		ns, _ := ref["namespace"].(string)
		id, _ := ref["id"].(string)
		keys = append(keys, ns+":"+id)
		score, present := terminalIntValue(entry["score"])
		if !present {
			// Scores may arrive as decimal strings.
			if text, isStr := entry["score"].(string); isStr {
				parsed, parseErr := strconv.ParseInt(text, 10, 64)
				if parseErr != nil {
					t.Fatalf("favorite species score %q is not a decimal", text)
				}
				score, present = parsed, true
			}
		}
		if !present {
			t.Fatalf("favorite species entry carries no numeric score: %v", entry)
		}
		scores = append(scores, score)
	}
	return keys, scores
}

func terminalSection(obj map[string]any, key string) map[string]any {
	if section, ok := obj[key].(map[string]any); ok {
		return section
	}
	return nil
}

func TestTerminalWeeklyRankingsSeparatePoolsAndQualifiedFavorites(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	base := giftEpoch.Add(24 * time.Hour)
	clock := installGiftClock(h, base)

	alice := mustCreateAccount(t, h, "PoolRankAlice", "poolrank-alice-phone")
	bob := mustCreateAccount(t, h, "PoolRankBob", "poolrank-bob-phone")
	carol := mustCreateAccount(t, h, "PoolRankCarol", "poolrank-carol-phone")
	dave := mustCreateAccount(t, h, "PoolRankDave", "poolrank-dave-phone")

	const ruleA = "gen4-retail@1"
	const ruleB = "custom-rules@1"

	status, data, rankings := terminalRankingsGetRule(t, h, alice.DeviceToken, ruleA)
	expectStatus(t, "read pool-A rankings before submissions", status, http.StatusOK, data)
	if got := rankings["competition_ruleset"]; got != ruleA {
		t.Fatalf("rankings competition_ruleset = %v, want %q (body: %s)", got, ruleA, data)
	}
	week := terminalRankWeek(t, rankings)
	records := terminalSelectedRecordIDs(t, rankings)

	// The pool is required on reads and writes, and the old
	// integer favorite species shape is malformed.
	status, data, _ = terminalRankingsGetRule(t, h, alice.DeviceToken, "")
	expectStatus(t, "read rankings without a pool", status, http.StatusBadRequest, data)
	{
		wire := make([]any, len(records))
		for i := range records {
			wire[i] = map[string]any{"record_id": records[i], "value": "1"}
		}
		for _, bodyObj := range []map[string]any{
			{
				"profile": terminalProfile("PoolTrainer", 1, 2), "trainer_type": 1, "birth_month": 1,
				"favorite_species": qualifiedRefWire("gen4", "25"), "records": wire,
			},
			{
				"profile": terminalProfile("PoolTrainer", 1, 2), "trainer_type": 1, "birth_month": 1,
				"favorite_species": 25, "competition_ruleset": ruleA, "records": wire,
			},
		} {
			body, err := json.Marshal(bodyObj)
			if err != nil {
				t.Fatal(err)
			}
			path := "/v1/terminal/rankings/" + strconv.FormatInt(week, 10)
			status, _, data = onlineDo(t, h, http.MethodPut, path, body, mutationHeaders(alice.DeviceToken, h.epoch, randomKey(t)))
			expectStatus(t, "submit rankings missing pool or with integer favorite", status, http.StatusBadRequest, data)
		}
	}

	// Contributions in pool A: the same numeric token in two
	// namespaces stays distinct, a base favorite stands alone,
	// and the no-species sentinel contributes to trainer and
	// month marginals but never to species standings.
	status, data = terminalRankSubmitQualified(t, h, alice.DeviceToken, week, "PoolTrainer", 1, 1, "species.gen5@1", "494", ruleA, records, []string{"100", "200", "300"})
	terminalExpectOK(t, "alice submits pool-A records", status, data)
	status, data = terminalRankSubmitQualified(t, h, bob.DeviceToken, week, "PoolTrainer", 1, 1, "species.gen9@1", "494", ruleA, records, []string{"50", "50", "50"})
	terminalExpectOK(t, "bob submits pool-A records", status, data)
	status, data = terminalRankSubmitQualified(t, h, carol.DeviceToken, week, "PoolTrainer", 2, 2, "gen4", "25", ruleA, records, []string{"50", "50", "50"})
	terminalExpectOK(t, "carol submits pool-A records", status, data)
	status, data = terminalRankSubmitQualified(t, h, dave.DeviceToken, week, "PoolTrainer", 3, 3, "gen4", "0", ruleA, records, []string{"9", "9", "9"})
	terminalExpectOK(t, "dave submits pool-A records with no favorite", status, data)

	// Per-record maxima hold within the pool: a lower retry
	// changes nothing and a higher first record raises only it.
	status, data = terminalRankSubmitQualified(t, h, alice.DeviceToken, week, "PoolTrainer", 1, 1, "species.gen5@1", "494", ruleA, records, []string{"1", "2", "3"})
	terminalExpectOK(t, "alice resubmits lower pool-A records", status, data)
	status, data = terminalRankSubmitQualified(t, h, alice.DeviceToken, week, "PoolTrainer", 1, 1, "species.gen5@1", "494", ruleA, records, []string{"150", "200", "250"})
	terminalExpectOK(t, "alice resubmits higher pool-A records", status, data)

	// Group membership freezes within the pool...
	status, data = terminalRankSubmitQualified(t, h, alice.DeviceToken, week, "PoolTrainer", 2, 1, "species.gen5@1", "494", ruleA, records, []string{"999", "999", "999"})
	expectStatus(t, "alice changes pool-A group", status, http.StatusConflict, data)
	if code := errorBodyOf(t, data).Code; code != "ranking_group_changed" {
		t.Fatalf("pool-A group change code = %q, want ranking_group_changed", code)
	}
	// ...but the same account keeps an independent membership
	// and maxima in another pool.
	status, data = terminalRankSubmitQualified(t, h, alice.DeviceToken, week, "PoolTrainer", 2, 2, "species.gen9@1", "494", ruleB, records, []string{"11", "12", "13"})
	terminalExpectOK(t, "alice submits pool-B records in another group", status, data)
	status, data = terminalRankSubmitQualified(t, h, alice.DeviceToken, week, "PoolTrainer", 2, 2, "species.gen9@1", "494", ruleB, records, []string{"20", "12", "13"})
	terminalExpectOK(t, "alice resubmits pool-B records", status, data)

	// Pool-A standings aggregate only pool-A claims.
	status, data, rankings = terminalRankingsGetRule(t, h, alice.DeviceToken, ruleA)
	expectStatus(t, "read pool-A rankings", status, http.StatusOK, data)
	if got := rankings["competition_ruleset"]; got != ruleA {
		t.Fatalf("pool-A rankings competition_ruleset = %v, want %q", got, ruleA)
	}
	current := terminalSection(rankings, "standings")
	if current == nil {
		t.Fatalf("pool-A rankings carry no standings section: %s", data)
	}
	keys, scores := terminalFavSpecies(t, current, 0)
	wantKeys := []string{"species.gen5@1:494", "gen4:25", "species.gen9@1:494"}
	if strings.Join(keys, ",") != strings.Join(wantKeys, ",") {
		t.Fatalf("pool-A first-record species order = %v, want %v (descending score, canonical-key ties)", keys, wantKeys)
	}
	if len(scores) != 3 || scores[0] != 150 || scores[1] != 50 || scores[2] != 50 {
		t.Fatalf("pool-A first-record species scores = %v, want [150 50 50] with namespaces unmerged", scores)
	}
	for recordIndex := 0; recordIndex < 3; recordIndex++ {
		recordKeys, _ := terminalFavSpecies(t, current, recordIndex)
		for _, key := range recordKeys {
			if key == "gen4:0" {
				t.Fatalf("no-species sentinel appears in pool-A species standings for record %d", recordIndex)
			}
		}
	}
	terminalAssertGroupScores(t, "pool-A trainer-type standings", current, "trainer_type", 1, records, []int64{200, 250, 350}, false)
	terminalAssertGroupScores(t, "pool-A trainer-type sentinel standings", current, "trainer_type", 3, records, []int64{9, 9, 9}, false)
	trainerTypes, _ := current["records"].([]any)[0].(map[string]any)["trainer_types"].([]any)
	if len(trainerTypes) != 16 {
		t.Fatalf("pool-A trainer standings = %d entries, want the zero-filled sixteen", len(trainerTypes))
	}
	birthMonths, _ := current["records"].([]any)[0].(map[string]any)["birth_months"].([]any)
	if len(birthMonths) != 12 {
		t.Fatalf("pool-A birth-month standings = %d entries, want the zero-filled twelve", len(birthMonths))
	}

	// Pool-B standings contain only pool-B claims.
	status, data, rankingsB := terminalRankingsGetRule(t, h, alice.DeviceToken, ruleB)
	expectStatus(t, "read pool-B rankings", status, http.StatusOK, data)
	if got := rankingsB["competition_ruleset"]; got != ruleB {
		t.Fatalf("pool-B rankings competition_ruleset = %v, want %q", got, ruleB)
	}
	currentB := terminalSection(rankingsB, "standings")
	keysB, scoresB := terminalFavSpecies(t, currentB, 0)
	if len(keysB) != 1 || keysB[0] != "species.gen9@1:494" || len(scoresB) != 1 || scoresB[0] != 20 {
		t.Fatalf("pool-B first-record species = %v scores %v, want only Alice's pool-B gen9 favorite at 20", keysB, scoresB)
	}
	terminalAssertGroupScores(t, "pool-B trainer-type standings", currentB, "trainer_type", 2, records, []int64{20, 12, 13}, false)
	terminalAssertGroupScores(t, "pool-B trainer-type pool-A-only standings", currentB, "trainer_type", 1, records, []int64{0, 0, 0}, false)

	// Crossing the week boundary scopes both weeks by pool:
	// the new week starts empty and last week keeps its totals.
	clock.Set(base.Add(7 * 24 * time.Hour))
	status, data, rankings = terminalRankingsGetRule(t, h, alice.DeviceToken, ruleA)
	expectStatus(t, "read pool-A rankings next week", status, http.StatusOK, data)
	if got := terminalRankWeek(t, rankings); got != week+1 {
		t.Fatalf("week after advancing = %d, want %d", got, week+1)
	}
	currentNext := terminalSection(rankings, "standings")
	if keysNext, _ := terminalFavSpecies(t, currentNext, 0); len(keysNext) != 0 {
		t.Fatalf("new-week pool-A species = %v, want empty", keysNext)
	}
	previous := terminalSection(rankings, "previous_week")
	if previous == nil {
		t.Fatalf("next-week rankings carry no previous week: %s", data)
	}
	prevKeys, prevScores := terminalFavSpecies(t, previous, 0)
	if len(prevKeys) != 3 || prevScores[0] != 150 {
		t.Fatalf("previous-week pool-A species = %v scores %v, want the prior pool totals", prevKeys, prevScores)
	}
	status, data, rankingsB = terminalRankingsGetRule(t, h, alice.DeviceToken, ruleB)
	expectStatus(t, "read pool-B rankings next week", status, http.StatusOK, data)
	prevB := terminalSection(rankingsB, "previous_week")
	prevKeysB, _ := terminalFavSpecies(t, prevB, 0)
	if len(prevKeysB) != 1 || prevKeysB[0] != "species.gen9@1:494" {
		t.Fatalf("previous-week pool-B species = %v, want only the pool-B favorite", prevKeysB)
	}

	// Banning bob removes only his pool-A contribution; Alice's
	// pool-A totals and the pool-B standings remain.
	dirPath := h.dir
	h.stop()
	setModerationBanOffline(t, dirPath, bob.AccountID, "synthetic operator ban")
	h = startSvc(t, dirPath, nil)
	h.srv.setNow(clock.Now)
	status, data, rankings = terminalRankingsGetRule(t, h, alice.DeviceToken, ruleA)
	expectStatus(t, "read pool-A rankings after bob ban", status, http.StatusOK, data)
	previous = terminalSection(rankings, "previous_week")
	terminalAssertGroupScores(t, "previous-week pool-A standings after ban", previous, "trainer_type", 1, records, []int64{150, 200, 300}, true)
	keysAfterBan, _ := terminalFavSpecies(t, previous, 0)
	for _, key := range keysAfterBan {
		if key == "species.gen9@1:494" {
			t.Fatalf("banned contributor's species remains in pool-A standings: %v", keysAfterBan)
		}
	}
	status, data, rankingsB = terminalRankingsGetRule(t, h, alice.DeviceToken, ruleB)
	expectStatus(t, "read pool-B rankings after bob ban", status, http.StatusOK, data)
	prevB = terminalSection(rankingsB, "previous_week")
	if prevKeysB, _ := terminalFavSpecies(t, prevB, 0); len(prevKeysB) != 1 || prevKeysB[0] != "species.gen9@1:494" {
		t.Fatalf("pool-B previous species after bob ban = %v, want Alice's pool-B favorite retained", prevKeysB)
	}
}
