package server

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"strconv"
	"testing"
	"time"
)

// Weekly group standings and voluntary location over real HTTP
// against a real disk database, with the server clock driven
// across week boundaries through the ordinary now seam. Standings
// are group totals only: no individual leaderboard exists.

func terminalRankingsGet(t *testing.T, h *svcHandle, token string) map[string]any {
	t.Helper()
	status, data := terminalGet(t, h, token, "/v1/terminal/rankings")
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
		if n, ok := terminalCountField(v, groupKey); ok {
			entryGID, hasGID = n, true
		} else if inSection {
			entryGID, hasGID = terminalCountField(v, "id", "group_id", "key")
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
		"profile":          terminalProfile(trainer, 1, 2),
		"trainer_type":     trainerType,
		"birth_month":      birthMonth,
		"favorite_species": favoriteSpecies,
		"records":          wire,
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
			"profile":          terminalProfile("RankAlice", 1, 2),
			"trainer_type":     1,
			"birth_month":      1,
			"favorite_species": 25,
			"records":          wire,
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
