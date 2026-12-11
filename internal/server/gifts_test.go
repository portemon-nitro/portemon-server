package server

import (
	stdjson "encoding/json"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// Weekly gift distribution over real HTTP against a real disk
// database. Every client here is a synthetic account driving the
// production server on a loopback listener; the embedded catalog
// under gift_catalog/hgss is the data under test, and the server
// clock is controlled through the ordinary now seam.

var giftEpoch = time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC)

var giftSHA256Pattern = regexp.MustCompile(`[0-9a-f]{64}`)

type giftClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *giftClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *giftClock) Set(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = at
}

func installGiftClock(h *svcHandle, at time.Time) *giftClock {
	clock := &giftClock{now: at}
	h.srv.setNow(clock.Now)
	return clock
}

func giftDo(t *testing.T, h *svcHandle, method, path string, body []byte, headers map[string]string) (int, http.Header, []byte) {
	t.Helper()
	return onlineDo(t, h, method, path, body, headers)
}

func giftWeekStart(week int64) time.Time {
	return giftEpoch.Add(time.Duration(week) * 7 * 24 * time.Hour)
}

type giftRotationEntry struct {
	effectiveWeek int64
	ids           []string
}

func giftWeekValue(value any) (int64, bool) {
	switch v := value.(type) {
	case float64:
		if v != float64(int64(v)) {
			return 0, false
		}
		return int64(v), true
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			return n, true
		}
		for _, layout := range []string{time.RFC3339, "2006-01-02"} {
			if at, err := time.Parse(layout, strings.TrimSpace(v)); err == nil {
				secs := int64(at.Sub(giftEpoch) / (7 * 24 * time.Hour))
				return secs, true
			}
		}
	}
	return 0, false
}

// loadGiftRotation reads the embedded weekly schedule in its
// prescribed location. The expected active gift for a week is
// derived here from the schedule semantics (latest revision whose
// effective week has begun, then cycling within that revision),
// independently of the server under test.
func loadGiftRotation(t *testing.T) []giftRotationEntry {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("gift_catalog", "hgss", "rotation.json")) // #nosec G304 -- fixed fixture path inside the package tree
	if err != nil {
		t.Fatalf("embedded gift schedule is missing at gift_catalog/hgss/rotation.json: %v", err)
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("gift schedule does not parse: %v", err)
	}
	var list []any
	switch v := decoded.(type) {
	case []any:
		list = v
	case map[string]any:
		for _, key := range []string{"revisions", "entries", "rotation", "schedule", "weeks"} {
			if arr, ok := v[key].([]any); ok {
				list = arr
				break
			}
		}
	}
	if len(list) == 0 {
		t.Fatalf("gift schedule carries no revision entries: %.200s", raw)
	}
	entries := make([]giftRotationEntry, 0, len(list))
	for i, item := range list {
		obj, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("gift schedule entry %d is not an object", i)
		}
		var ids []string
		for _, key := range []string{"ordered_gift_ids", "gift_ids", "ordered_ids", "ids"} {
			arr, isArr := obj[key].([]any)
			if !isArr {
				continue
			}
			for _, entry := range arr {
				if s, isStr := entry.(string); isStr && s != "" {
					ids = append(ids, s)
				}
			}
			break
		}
		var effective int64
		effectiveOK := false
		for _, key := range []string{"effective_week", "effectiveWeek", "effective", "week", "start_week"} {
			if rawWeek, present := obj[key]; present {
				effective, effectiveOK = giftWeekValue(rawWeek)
				if effectiveOK {
					break
				}
			}
		}
		if !effectiveOK {
			t.Fatalf("gift schedule entry %d carries no usable effective week", i)
		}
		entries = append(entries, giftRotationEntry{effectiveWeek: effective, ids: ids})
	}
	sort.SliceStable(entries, func(a, b int) bool {
		return entries[a].effectiveWeek < entries[b].effectiveWeek
	})
	return entries
}

func predictedGiftID(entries []giftRotationEntry, week int64) string {
	var current *giftRotationEntry
	for i := range entries {
		if entries[i].effectiveWeek <= week {
			current = &entries[i]
		}
	}
	if current == nil || len(current.ids) == 0 {
		return ""
	}
	offset := (week - current.effectiveWeek) % int64(len(current.ids))
	return current.ids[offset]
}

func giftCatalogTexts(t *testing.T) map[string]string {
	t.Helper()
	root := filepath.Join("gift_catalog", "hgss")
	texts := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		data, readErr := os.ReadFile(path) // #nosec G304 -- fixed fixture tree inside the package
		if readErr != nil {
			return readErr
		}
		texts[path] = string(data)
		return nil
	})
	if err != nil {
		t.Fatalf("read embedded gift catalog: %v", err)
	}
	return texts
}

func giftField(obj map[string]any, keys ...string) (any, bool) {
	for _, key := range keys {
		if value, ok := obj[key]; ok {
			return value, true
		}
	}
	// One nested level covers grouped schedule/receipt envelopes.
	for _, value := range obj {
		nested, ok := value.(map[string]any)
		if !ok {
			continue
		}
		for _, key := range keys {
			if found, present := nested[key]; present {
				return found, true
			}
		}
	}
	return nil, false
}

func giftStringField(obj map[string]any, keys ...string) string {
	value, ok := giftField(obj, keys...)
	if !ok {
		return ""
	}
	switch v := value.(type) {
	case string:
		return v
	case float64:
		return strconv.FormatInt(int64(v), 10)
	default:
		return fmt.Sprint(v)
	}
}

func giftDecodeObject(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("response is not one JSON object: %v (body: %.300s)", err, body)
	}
	obj, ok := decoded.(map[string]any)
	if !ok {
		t.Fatalf("response is not a JSON object: %.300s", body)
	}
	return obj
}

// giftCanonical renders one decoded JSON value with sorted
// object members so byte comparisons of two encodings of the
// same value are stable.
func giftCanonical(t *testing.T, body []byte) string {
	t.Helper()
	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("response does not parse: %v", err)
	}
	encoded, err := stdjson.Marshal(decoded)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func giftActiveDo(t *testing.T, h *svcHandle, token, gameID, language, playthroughID string) (int, []byte) {
	t.Helper()
	path := "/v1/gifts/active?game_id=" + url.QueryEscape(gameID) +
		"&language=" + url.QueryEscape(language)
	if playthroughID != "" {
		path += "&playthrough_id=" + url.QueryEscape(playthroughID)
	}
	status, _, data := giftDo(t, h, http.MethodGet, path, nil, readHeaders(token))
	return status, data
}

// requireGiftActiveEndpoint stands the production server up
// first so a missing route is named directly, before the
// embedded schedule is consulted for expected values.
func requireGiftActiveEndpoint(t *testing.T, h *svcHandle, token, playthroughID string) {
	t.Helper()
	status, data := giftActiveDo(t, h, token, "heartgold", "eng", playthroughID)
	if status == http.StatusNotFound {
		t.Fatalf("active gift endpoint is missing: GET /v1/gifts/active = 404 (%s)", data)
	}
}

func giftActiveView(t *testing.T, h *svcHandle, token, gameID, language, playthroughID string) map[string]any {
	t.Helper()
	status, data := giftActiveDo(t, h, token, gameID, language, playthroughID)
	expectStatus(t, "read active gift", status, http.StatusOK, data)
	return giftDecodeObject(t, data)
}

func giftClaimBody(t *testing.T, active map[string]any, gameID, language string) []byte {
	t.Helper()
	week, ok := giftField(active, "week")
	if !ok {
		t.Fatalf("active gift response carries no week: %v", active)
	}
	revision, ok := giftField(active, "rotation_revision", "schedule_revision", "revision")
	if !ok {
		t.Fatalf("active gift response carries no schedule revision: %v", active)
	}
	body, err := json.Marshal(map[string]any{
		"game_id":           gameID,
		"language":          language,
		"week":              week,
		"rotation_revision": revision,
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func giftClaimDo(t *testing.T, h *svcHandle, token, playthroughID, giftID string, body []byte, key string, headers map[string]string) (int, []byte) {
	t.Helper()
	if headers == nil {
		headers = mutationHeaders(token, h.epoch, key)
	}
	status, _, data := giftDo(t, h, http.MethodPost,
		"/v1/playthroughs/"+playthroughID+"/gifts/"+giftID, body, headers)
	return status, data
}

func giftTemplateOf(t *testing.T, body []byte) map[string]any {
	t.Helper()
	obj := giftDecodeObject(t, body)
	for _, key := range []string{"template", "template_snapshot", "gift"} {
		if nested, ok := obj[key].(map[string]any); ok {
			if _, has := giftField(nested, "gift_schema"); has {
				return nested
			}
			merged := make(map[string]any, len(nested)+len(obj))
			for k, v := range obj {
				merged[k] = v
			}
			for k, v := range nested {
				merged[k] = v
			}
			return merged
		}
	}
	if _, has := giftField(obj, "gift_schema"); has {
		return obj
	}
	t.Fatalf("receipt carries no template snapshot: %.400s", body)
	return nil
}

func giftDigestOf(body []byte) string {
	text := string(body)
	if matches := giftSHA256Pattern.FindAllString(text, -1); len(matches) > 0 {
		return matches[0]
	}
	return ""
}

func assertGiftReceiptShape(t *testing.T, what string, body []byte, wantGiftID, wantPlaythrough string) {
	t.Helper()
	obj := giftDecodeObject(t, body)
	if got := giftStringField(obj, "gift_id"); got != wantGiftID {
		t.Errorf("%s gift_id = %q, want %q (body: %.400s)", what, got, wantGiftID, body)
	}
	if got := giftStringField(obj, "playthrough_id"); got != "" && got != wantPlaythrough {
		t.Errorf("%s playthrough_id = %q, want %q", what, got, wantPlaythrough)
	}
	template := giftTemplateOf(t, body)
	if schema := giftStringField(template, "gift_schema"); schema != "gen4-gift-v1" {
		t.Errorf("%s template gift_schema = %q, want gen4-gift-v1", what, schema)
	}
	if digest := giftDigestOf(body); digest == "" {
		t.Errorf("%s carries no SHA-256 template digest (body: %.400s)", what, body)
	}
}

func giftReceiptTemplateText(t *testing.T, body []byte) string {
	t.Helper()
	encoded, err := json.Marshal(giftTemplateOf(t, body))
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func assertSameGiftReceipt(t *testing.T, what string, got, want []byte) {
	t.Helper()
	if giftReceiptTemplateText(t, got) != giftReceiptTemplateText(t, want) {
		t.Errorf("%s template snapshot changed:\ngot  %.600s\nwant %.600s", what, got, want)
	}
	if giftDigestOf(got) != giftDigestOf(want) {
		t.Errorf("%s template digest changed: %q -> %q", what, giftDigestOf(want), giftDigestOf(got))
	}
}

func giftReceiptDo(t *testing.T, h *svcHandle, token, playthroughID, giftID string) (int, []byte) {
	t.Helper()
	status, _, data := giftDo(t, h, http.MethodGet,
		"/v1/playthroughs/"+playthroughID+"/gifts/"+giftID, nil, readHeaders(token))
	return status, data
}

func giftListDo(t *testing.T, h *svcHandle, token, playthroughID, query string) (int, []byte) {
	t.Helper()
	status, _, data := giftDo(t, h, http.MethodGet,
		"/v1/playthroughs/"+playthroughID+"/gifts"+query, nil, readHeaders(token))
	return status, data
}

func giftListGiftIDs(t *testing.T, body []byte) ([]string, string) {
	t.Helper()
	obj := giftDecodeObject(t, body)
	var items []any
	for _, key := range []string{"gifts", "receipts", "items"} {
		if arr, ok := obj[key].([]any); ok {
			items = arr
			break
		}
	}
	ids := []string{}
	for _, item := range items {
		if entry, ok := item.(map[string]any); ok {
			ids = append(ids, giftStringField(entry, "gift_id"))
		}
	}
	cursor := giftStringField(obj, "next_after", "next_cursor", "after", "cursor")
	return ids, cursor
}

func TestGiftCatalogInventoryIsComplete(t *testing.T) {
	entries := loadGiftRotation(t)
	if len(entries) == 0 {
		t.Fatal("gift schedule has no revisions")
	}
	seenEffective := map[int64]bool{}
	for _, entry := range entries {
		if seenEffective[entry.effectiveWeek] {
			t.Errorf("duplicate effective week %d in gift schedule", entry.effectiveWeek)
		}
		seenEffective[entry.effectiveWeek] = true
		if len(entry.ids) == 0 {
			t.Errorf("gift schedule revision at week %d is empty", entry.effectiveWeek)
		}
		seenInRevision := map[string]bool{}
		for _, id := range entry.ids {
			if seenInRevision[id] {
				t.Errorf("gift id %q repeats within the revision at week %d", id, entry.effectiveWeek)
			}
			seenInRevision[id] = true
		}
	}
	if entries[0].effectiveWeek != 0 {
		t.Errorf("first gift schedule revision effective week = %d, want 0 (the opening week)", entries[0].effectiveWeek)
	}
	served := map[string]bool{}
	for _, id := range entries[0].ids {
		served[id] = true
	}
	for _, entry := range entries[1:] {
		current := map[string]bool{}
		for _, id := range entry.ids {
			current[id] = true
		}
		for id := range served {
			if !current[id] {
				t.Errorf("gift id %q served by an earlier revision vanished from the revision at week %d", id, entry.effectiveWeek)
			}
		}
		for id := range current {
			served[id] = true
		}
	}

	texts := giftCatalogTexts(t)
	jsonFiles := 0
	var combined, manifestText, nonRotationText, rotationText strings.Builder
	for path, text := range texts {
		lower := strings.ToLower(text)
		combined.WriteString(lower)
		combined.WriteByte('\n')
		if strings.HasSuffix(path, ".json") {
			jsonFiles++
		}
		if strings.Contains(filepath.Base(path), "rotation") {
			rotationText.WriteString(lower)
		} else {
			nonRotationText.WriteString(lower)
			nonRotationText.WriteByte('\n')
		}
		if strings.Contains(filepath.Base(path), "manifest") || strings.Contains(lower, "disposition") {
			manifestText.WriteString(lower)
			manifestText.WriteByte('\n')
		}
	}
	if jsonFiles < 3 {
		t.Errorf("embedded gift catalog spans %d JSON files, want at least schedule, templates, and manifest files", jsonFiles)
	}
	rotationLower := rotationText.String()
	for _, excluded := range []string{"lock_capsule", "lock-capsule", "lock capsule"} {
		if strings.Contains(rotationLower, excluded) {
			t.Errorf("weekly schedule offers the never-released %q", excluded)
		}
	}

	combinedText := combined.String()
	for _, language := range []string{"eng", "jpn", "kor", "fre", "ger", "ita", "spa"} {
		found := false
		for _, candidate := range []string{`"` + language + `"`, language + ","} {
			if strings.Contains(combinedText, candidate) {
				found = true
			}
		}
		if !found {
			t.Errorf("embedded catalog carries no %q language material", language)
		}
	}
	for _, kind := range []string{"pokemon", "egg", "item"} {
		if !strings.Contains(combinedText, kind) {
			t.Errorf("embedded catalog carries no %q gift kind", kind)
		}
	}
	if !strings.Contains(combinedText, "pokewalker") {
		t.Errorf("embedded catalog carries no course-unlock (pokewalker) gift kind")
	}
	if !strings.Contains(combinedText, "gen4-gift-v1") {
		t.Errorf("embedded catalog templates carry no gen4-gift-v1 schema marker")
	}

	// Provenance markers every faithful catalog must account for,
	// matched by campaign/species name or by numeric species id.
	markers := []struct {
		label string
		alts  []string
	}{
		{"night-sky Jirachi", []string{"jirachi", `re:\b385\b`}},
		{"Eevee event", []string{"eevee", `re:\b133\b`}},
		{"Anniversary Mew", []string{"mew", `re:\b151\b`}},
		{"shiny beasts", []string{"raikou", "entei", "suicune", `re:\b243\b`}},
		{"Celebi event", []string{"celebi", `re:\b251\b`}},
		{"Pikachu event", []string{"pikachu", `re:\b25\b`}},
		{"Worlds Crobat", []string{"crobat", `re:\b169\b`}},
		{"Charmander event", []string{"charmander"}},
		{"Chimchar event", []string{"chimchar", `re:\b390\b`}},
		{"Goone Scizor", []string{"scizor", `re:\b212\b`}},
		{"Manaphy event", []string{"manaphy", `re:\b490\b`}},
		{"Shaymin event", []string{"shaymin", `re:\b492\b`}},
		{"Milotic event", []string{"milotic", `re:\b350\b`}},
		{"Pichu adaptation", []string{"pichu", `re:\b172\b`}},
		{"Arceus adaptation", []string{"arceus", `re:\b493\b`}},
		{"Enigma Stone", []string{"enigma"}},
		{"Darkrai companion", []string{"darkrai", `re:\b491\b`}},
		{"Deoxys companion", []string{"deoxys", `re:\b386\b`}},
		{"Heatran companion", []string{"heatran", `re:\b485\b`}},
		{"Electivire companion", []string{"electivire", `re:\b466\b`}},
		{"Magmortar companion", []string{"magmortar", `re:\b467\b`}},
		{"Riolu companion", []string{"riolu", `re:\b447\b`}},
	}
	for _, marker := range markers {
		found := false
		for _, alt := range marker.alts {
			if strings.HasPrefix(alt, "re:") {
				if regexp.MustCompile(alt[len("re:"):]).MatchString(combinedText) {
					found = true
				}
			} else if strings.Contains(combinedText, alt) {
				found = true
			}
		}
		if !found {
			t.Errorf("embedded catalog accounts for no %s", marker.label)
		}
	}

	if manifestText.Len() == 0 {
		t.Fatal("embedded catalog carries no source manifest accounting for archive candidates")
	}
	manifest := manifestText.String()
	for _, required := range []string{"disposition", "provenance"} {
		if !strings.Contains(manifest, required) {
			t.Errorf("gift source manifest carries no %q field", required)
		}
	}
	rightsFound := false
	for _, candidate := range []string{"rights", "redistribution", "license", "licence"} {
		if strings.Contains(manifest, candidate) {
			rightsFound = true
		}
	}
	if !rightsFound {
		t.Errorf("gift source manifest carries no rights/redistribution disposition")
	}
	digests := giftSHA256Pattern.FindAllString(manifest, -1)
	if len(digests) < len(served) {
		t.Errorf("gift source manifest carries %d source digests for %d scheduled gifts, want at least one per distinct gift", len(digests), len(served))
	}
	nonRotation := nonRotationText.String()
	for id := range served {
		if !strings.Contains(nonRotation, strings.ToLower(id)) {
			t.Errorf("scheduled gift %q has no template definition outside the weekly schedule", id)
		}
	}
}

func TestGiftWeeklyRotationAndVariants(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	clock := installGiftClock(h, giftEpoch)
	alice := mustCreateAccount(t, h, "GiftWatcher", "watcher-phone")
	playthrough := uuidpkg.New().String()
	requireGiftActiveEndpoint(t, h, alice.DeviceToken, playthrough)
	entries := loadGiftRotation(t)
	clock.Set(giftEpoch.Add(-time.Hour))

	// The completed feature is discoverable.
	status, _, data := giftDo(t, h, http.MethodGet, "/v1/info", nil, nil)
	expectStatus(t, "read server info", status, http.StatusOK, data)
	var info struct {
		Features []string `json:"features"`
	}
	decodeInto(t, data, &info)
	featureListed := false
	for _, feature := range info.Features {
		if feature == "mystery_gift" {
			featureListed = true
		}
	}
	if !featureListed {
		t.Errorf("info features = %v, want the weekly gift feature listed", info.Features)
	}

	// Nothing is offered before the opening week, and the active
	// read is authenticated.
	if status, data := giftActiveDo(t, h, alice.DeviceToken, "heartgold", "eng", playthrough); status == http.StatusOK {
		t.Errorf("active gift before the opening week = 200 (%s), want no offering", data)
	} else if status != http.StatusNotFound && status != http.StatusConflict {
		t.Errorf("active gift before the opening week = %d, want 404 or 409 (body: %s)", status, data)
	}
	if status, data := giftActiveDo(t, h, "", "heartgold", "eng", playthrough); status != http.StatusUnauthorized {
		t.Errorf("unauthenticated active gift read = %d, want 401 (body: %s)", status, data)
	}

	clock.Set(giftEpoch)
	first := predictedGiftID(entries, 0)
	active := giftActiveView(t, h, alice.DeviceToken, "heartgold", "eng", playthrough)
	if got := giftStringField(active, "gift_id"); got != first {
		t.Errorf("first-week gift_id = %q, want scheduled %q", got, first)
	}
	if got := giftStringField(active, "week"); got != "0" {
		t.Errorf("first-week week = %q, want canonical 0", got)
	}
	weekStartText := giftStringField(active, "week_start", "week_starts_at", "start")
	weekEndText := giftStringField(active, "week_end", "week_ends_at", "end")
	startAt, startErr := time.Parse(time.RFC3339, weekStartText)
	endAt, endErr := time.Parse(time.RFC3339, weekEndText)
	if startErr != nil || !startAt.Equal(giftEpoch) {
		t.Errorf("week_start = %q, want %s", weekStartText, giftEpoch.Format(time.RFC3339))
	}
	if endErr != nil || !endAt.Equal(giftWeekStart(1)) {
		t.Errorf("week_end = %q, want %s", weekEndText, giftWeekStart(1).Format(time.RFC3339))
	}
	if received, ok := giftField(active, "already_received"); ok {
		if flag, isBool := received.(bool); !isBool || flag {
			t.Errorf("already_received before any claim = %v, want false or absent", received)
		}
	}

	// Unknown game, language, or a missing playthrough identity is
	// a client error, never a guessed offering.
	if status, data := giftActiveDo(t, h, alice.DeviceToken, "platinum", "eng", playthrough); status != http.StatusBadRequest {
		t.Errorf("active gift for unknown game = %d, want 400 (body: %s)", status, data)
	}
	if status, data := giftActiveDo(t, h, alice.DeviceToken, "heartgold", "xyz", playthrough); status != http.StatusBadRequest {
		t.Errorf("active gift for unknown language = %d, want 400 (body: %s)", status, data)
	}
	if status, data := giftActiveDo(t, h, alice.DeviceToken, "heartgold", "eng", ""); status != http.StatusBadRequest {
		t.Errorf("active gift without playthrough_id = %d, want 400 (body: %s)", status, data)
	}

	// One shared gift per week across the paired games and every
	// language, stable midweek, switching exactly at the boundary.
	clock.Set(giftEpoch.Add(3 * 24 * time.Hour))
	if got := giftStringField(giftActiveView(t, h, alice.DeviceToken, "soulsilver", "eng", playthrough), "gift_id"); got != first {
		t.Errorf("paired-game midweek gift_id = %q, want the shared %q", got, first)
	}
	for _, language := range []string{"jpn", "kor", "fre", "ger", "ita", "spa"} {
		got := giftStringField(giftActiveView(t, h, alice.DeviceToken, "heartgold", language, playthrough), "gift_id")
		if got != first {
			t.Errorf("active gift for language %s = %q, want the shared canonical %q", language, got, first)
		}
	}
	clock.Set(giftWeekStart(1).Add(-time.Second))
	if got := giftStringField(giftActiveView(t, h, alice.DeviceToken, "heartgold", "eng", playthrough), "gift_id"); got != first {
		t.Errorf("gift one second before the boundary = %q, want %q", got, first)
	}
	clock.Set(giftWeekStart(1))
	second := predictedGiftID(entries, 1)
	if got := giftStringField(giftActiveView(t, h, alice.DeviceToken, "heartgold", "eng", playthrough), "gift_id"); got != second {
		t.Errorf("gift at the week boundary = %q, want scheduled %q", got, second)
	}

	// Later weeks, a later revision, and the wrap after a complete
	// cycle all follow the same schedule arithmetic.
	for _, week := range []int64{2, 3, 5, 8, 13} {
		clock.Set(giftWeekStart(week).Add(time.Hour))
		want := predictedGiftID(entries, week)
		got := giftStringField(giftActiveView(t, h, alice.DeviceToken, "heartgold", "eng", playthrough), "gift_id")
		if got != want {
			t.Errorf("week %d gift_id = %q, want %q", week, got, want)
		}
		if gotWeek := giftStringField(giftActiveView(t, h, alice.DeviceToken, "heartgold", "eng", playthrough), "week"); gotWeek != strconv.FormatInt(week, 10) {
			t.Errorf("week %d reported week = %q", week, gotWeek)
		}
	}
	firstRevision := entries[0]
	if len(firstRevision.ids) > 1 {
		wrapWeek := firstRevision.effectiveWeek + int64(len(firstRevision.ids))
		if predictedGiftID(entries, wrapWeek) == first {
			clock.Set(giftWeekStart(wrapWeek))
			got := giftStringField(giftActiveView(t, h, alice.DeviceToken, "heartgold", "eng", playthrough), "gift_id")
			if got != first {
				t.Errorf("gift after a complete cycle = %q, want the wrapped %q", got, first)
			}
		}
	}
}

func TestGiftClaimIsDurableOncePerPlaythrough(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	clock := installGiftClock(h, giftEpoch.Add(time.Hour))
	alice := mustCreateAccount(t, h, "GiftClaimer", "claimer-phone")
	bob := mustCreateAccount(t, h, "GiftOutsider", "outsider-phone")
	playthrough := uuidpkg.New().String()
	secondPlaythrough := uuidpkg.New().String()
	requireGiftActiveEndpoint(t, h, alice.DeviceToken, playthrough)
	entries := loadGiftRotation(t)

	active := giftActiveView(t, h, alice.DeviceToken, "heartgold", "eng", playthrough)
	firstGift := giftStringField(active, "gift_id")
	claimBody := giftClaimBody(t, active, "heartgold", "eng")

	// Mutations require the current epoch and a UUID idempotency
	// key; neither refusal creates a receipt.
	headers := mutationHeaders(alice.DeviceToken, h.epoch, "")
	status, data := giftClaimDo(t, h, alice.DeviceToken, playthrough, firstGift, claimBody, "", headers)
	if status != http.StatusBadRequest {
		t.Errorf("claim without an idempotency key = %d, want 400 (body: %s)", status, data)
	}
	staleEpoch := map[string]string{
		"Authorization":             "Bearer " + alice.DeviceToken,
		"X-Portemon-Recovery-Epoch": "00000000-0000-4000-8000-000000000000",
		"Idempotency-Key":           randomKey(t),
	}
	status, data = giftClaimDo(t, h, alice.DeviceToken, playthrough, firstGift, claimBody, "", staleEpoch)
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "recovery_epoch_changed" {
		t.Errorf("claim under a stale epoch = %d %s, want 409 recovery_epoch_changed", status, data)
	}
	if status, _ := giftReceiptDo(t, h, alice.DeviceToken, playthrough, firstGift); status != http.StatusNotFound {
		t.Fatalf("receipt before any successful claim = %d, want 404", status)
	}

	// Claiming an unsynced playthrough creates no cloud save bytes
	// and leaves the ownership checkpoint untouched.
	claimKey := randomKey(t)
	status, data = giftClaimDo(t, h, alice.DeviceToken, playthrough, firstGift, claimBody, claimKey, nil)
	expectStatus(t, "claim first gift", status, http.StatusCreated, data)
	firstReceipt := data
	assertGiftReceiptShape(t, "first claim", firstReceipt, firstGift, playthrough)
	if status, _, body := giftDo(t, h, http.MethodGet, "/v1/saves/"+playthrough, nil, readHeaders(alice.DeviceToken)); status != http.StatusNotFound {
		t.Errorf("save bytes after claim = %d (%s), want 404 (claim creates no cloud bytes)", status, body)
	}
	status, _, data = giftDo(t, h, http.MethodGet, "/v1/playthroughs/"+playthrough+"/online-state", nil, readHeaders(alice.DeviceToken))
	expectStatus(t, "read ownership state after claim", status, http.StatusOK, data)
	state := giftDecodeObject(t, data)
	if got := giftStringField(state, "trade_seq"); got != "0" {
		t.Errorf("trade_seq after claim = %q, want 0 (claims never move the checkpoint)", got)
	}
	if activeID, ok := giftField(state, "active_trade_id"); ok && activeID != nil {
		t.Errorf("active trade reservation after claim = %v, want none", activeID)
	}
	if got := giftStringField(giftActiveView(t, h, alice.DeviceToken, "heartgold", "eng", playthrough), "already_received"); got != "true" {
		t.Errorf("already_received after claim = %q, want true", got)
	}

	// A lost response replays byte-identically under the same key,
	// and a fresh key for the same gift returns the same stored
	// receipt instead of a second entitlement.
	status, data = giftClaimDo(t, h, alice.DeviceToken, playthrough, firstGift, claimBody, claimKey, nil)
	if status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("same-key claim replay = %d, want 200 or 201 (body: %s)", status, data)
	}
	if string(data) != string(firstReceipt) {
		t.Errorf("same-key claim replay body differs from the first receipt")
	}
	status, data = giftClaimDo(t, h, alice.DeviceToken, playthrough, firstGift, claimBody, randomKey(t), nil)
	expectStatus(t, "same-gift claim under a fresh key", status, http.StatusOK, data)
	if string(data) != string(firstReceipt) {
		t.Errorf("fresh-key same-gift claim returned a different receipt body")
	}
	// Changing the requested language cannot mint a second copy:
	// the variant frozen at first claim is the one returned.
	otherLanguageBody := giftClaimBody(t, active, "heartgold", "jpn")
	status, data = giftClaimDo(t, h, alice.DeviceToken, playthrough, firstGift, otherLanguageBody, randomKey(t), nil)
	expectStatus(t, "same-gift claim in another language", status, http.StatusOK, data)
	assertSameGiftReceipt(t, "other-language replay", data, firstReceipt)

	// The receipt outlives its week, and a stale claim for a
	// playthrough that never received the gift is refused without
	// creating anything.
	clock.Set(giftWeekStart(1).Add(time.Hour))
	secondGift := predictedGiftID(entries, 1)
	status, data = giftReceiptDo(t, h, alice.DeviceToken, playthrough, firstGift)
	expectStatus(t, "read receipt after its week ended", status, http.StatusOK, data)
	assertSameGiftReceipt(t, "receipt after week rollover", data, firstReceipt)
	thirdPlaythrough := uuidpkg.New().String()
	status, data = giftClaimDo(t, h, alice.DeviceToken, thirdPlaythrough, firstGift, claimBody, randomKey(t), nil)
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "gift_not_active" {
		t.Errorf("stale-week claim = %d (%s), want 409 gift_not_active", status, data)
	}
	if status, _ := giftReceiptDo(t, h, alice.DeviceToken, thirdPlaythrough, firstGift); status != http.StatusNotFound {
		t.Errorf("receipt after refused stale claim = %d, want 404", status)
	}

	// A second week claims independently, and the receipt list is
	// paginated in occurrence order without overlap.
	weekOneActive := giftActiveView(t, h, alice.DeviceToken, "heartgold", "eng", playthrough)
	if got := giftStringField(weekOneActive, "gift_id"); got != secondGift {
		t.Fatalf("week-one active gift = %q, want %q", got, secondGift)
	}
	weekOneBody := giftClaimBody(t, weekOneActive, "heartgold", "eng")
	if secondGift != firstGift {
		status, data = giftClaimDo(t, h, alice.DeviceToken, playthrough, secondGift, weekOneBody, randomKey(t), nil)
		expectStatus(t, "claim second-week gift", status, http.StatusCreated, data)
		assertGiftReceiptShape(t, "second claim", data, secondGift, playthrough)
	}
	status, data = giftListDo(t, h, alice.DeviceToken, playthrough, "?limit=20")
	expectStatus(t, "list receipts", status, http.StatusOK, data)
	ids, _ := giftListGiftIDs(t, data)
	if len(ids) != 2 || ids[0] != firstGift || ids[1] != secondGift {
		t.Fatalf("receipt list = %v, want [%s %s]", ids, firstGift, secondGift)
	}
	status, data = giftListDo(t, h, alice.DeviceToken, playthrough, "?limit=1")
	expectStatus(t, "first receipt page", status, http.StatusOK, data)
	pageOne, cursor := giftListGiftIDs(t, data)
	if len(pageOne) != 1 || pageOne[0] != firstGift {
		t.Fatalf("first receipt page = %v, want [%s]", pageOne, firstGift)
	}
	if cursor == "" {
		t.Errorf("first receipt page carries no continuation cursor")
	}
	status, data = giftListDo(t, h, alice.DeviceToken, playthrough, "?limit=1&after="+url.QueryEscape(cursor))
	expectStatus(t, "second receipt page", status, http.StatusOK, data)
	pageTwo, _ := giftListGiftIDs(t, data)
	if len(pageTwo) != 1 || pageTwo[0] != secondGift {
		t.Fatalf("second receipt page = %v, want [%s]", pageTwo, secondGift)
	}
	for _, bad := range []string{"?limit=0", "?limit=21", "?limit=abc"} {
		if status, body := giftListDo(t, h, alice.DeviceToken, playthrough, bad); status != http.StatusBadRequest {
			t.Errorf("receipt list with %q = %d, want 400 (body: %s)", bad, status, body)
		}
	}

	// A paired second device reads and replays the same receipt;
	// another account sees neither the receipt nor the list.
	secondDevice := mustPairDevice(t, h, alice, "claimer-tablet")
	status, data = giftClaimDo(t, h, secondDevice.DeviceToken, playthrough, firstGift, claimBody, randomKey(t), nil)
	expectStatus(t, "claim replay from the paired device", status, http.StatusOK, data)
	assertSameGiftReceipt(t, "paired-device replay", data, firstReceipt)
	status, data = giftReceiptDo(t, h, bob.DeviceToken, playthrough, firstGift)
	if status != http.StatusNotFound {
		t.Errorf("cross-account receipt read = %d, want 404 (body: %.200s)", status, data)
	}
	status, data = giftClaimDo(t, h, bob.DeviceToken, playthrough, firstGift, claimBody, randomKey(t), nil)
	if status != http.StatusNotFound {
		t.Errorf("cross-account claim = %d, want 404 (body: %s)", status, data)
	}
	if status, _ := giftListDo(t, h, bob.DeviceToken, playthrough, "?limit=20"); status != http.StatusNotFound {
		t.Errorf("cross-account receipt list = %d, want 404", status)
	}
	if status, _ := giftReceiptDo(t, h, alice.DeviceToken, playthrough, firstGift); status != http.StatusOK {
		t.Errorf("owner receipt read after cross-account attempts = %d, want 200", status)
	}

	// The entitlement survives a restart against the same file.
	h = h.restartSvc(t)
	clock = installGiftClock(h, giftWeekStart(3).Add(time.Hour))
	status, data = giftReceiptDo(t, h, alice.DeviceToken, playthrough, firstGift)
	expectStatus(t, "read receipt after restart", status, http.StatusOK, data)
	assertSameGiftReceipt(t, "receipt after restart", data, firstReceipt)

	// Another playthrough of the same account claims independently,
	// while a deleted playthrough keeps its history but takes no
	// new claim.
	clock.Set(giftEpoch.Add(time.Hour))
	status, data = giftClaimDo(t, h, alice.DeviceToken, secondPlaythrough, firstGift, claimBody, randomKey(t), nil)
	expectStatus(t, "claim same gift for second playthrough", status, http.StatusCreated, data)
	assertGiftReceiptShape(t, "second playthrough claim", data, firstGift, secondPlaythrough)

	doomed := uuidpkg.New().String()
	mustPutSave(t, h, alice, doomed, randomKey(t), saveBody(t, "0", "0", []byte("doomed-save-bytes")))
	status, data = giftClaimDo(t, h, alice.DeviceToken, doomed, firstGift, claimBody, randomKey(t), nil)
	expectStatus(t, "claim before save deletion", status, http.StatusCreated, data)
	status, data = deleteSaveDo(t, h, alice.DeviceToken, doomed, randomKey(t), deleteBody(t, "1", "0"))
	expectStatus(t, "delete save after claim", status, http.StatusOK, data)
	if status, _ := giftReceiptDo(t, h, alice.DeviceToken, doomed, firstGift); status != http.StatusOK {
		t.Errorf("receipt after save deletion = %d, want 200 (history survives deletion)", status)
	}
	if secondGift != firstGift {
		status, data = giftClaimDo(t, h, alice.DeviceToken, doomed, secondGift, weekOneBody, randomKey(t), nil)
		if status != http.StatusConflict && status != http.StatusGone {
			t.Errorf("new claim for a deleted playthrough = %d, want 409 or 410 (body: %s)", status, data)
		}
		if status, _ := giftReceiptDo(t, h, alice.DeviceToken, doomed, secondGift); status != http.StatusNotFound {
			t.Errorf("receipt for refused deleted-playthrough claim = %d, want 404", status)
		}
	}

	// Unknown gift identifiers never mint receipts.
	if status, _ := giftClaimDo(t, h, alice.DeviceToken, thirdPlaythrough, "no-such-gift", claimBody, randomKey(t), nil); status != http.StatusBadRequest && status != http.StatusNotFound {
		t.Errorf("claim of unknown gift = %d, want 400 or 404", status)
	}
	if status, _ := giftReceiptDo(t, h, alice.DeviceToken, thirdPlaythrough, "no-such-gift"); status != http.StatusNotFound {
		t.Errorf("receipt for unknown gift = %d, want 404", status)
	}
}

func TestGiftQuotaRefusalLeavesNoReceipt(t *testing.T) {
	// Logical budget: receipts charge the shared account budget,
	// refusal arrives before any partial row, prior receipts stay
	// readable, and replaying an existing receipt needs no growth.
	dir := t.TempDir()
	cfg := testConfig(dir)
	cfg.StorageBudgetBytes = 40960
	h := startSvcCfg(t, dir, nil, cfg)
	clock := installGiftClock(h, giftEpoch.Add(time.Hour))
	alice := mustCreateAccount(t, h, "GiftBudget", "budget-phone")
	playthrough := uuidpkg.New().String()
	requireGiftActiveEndpoint(t, h, alice.DeviceToken, playthrough)
	entries := loadGiftRotation(t)
	cycle := len(entries[0].ids)
	if cycle < 1 {
		t.Fatal("first gift schedule revision is empty")
	}
	claimed := map[string][]byte{}
	var claimedOrder []string
	refusedGift := ""
	var refusedWeek int64
	for week := int64(0); week < int64(cycle)+14 && refusedGift == ""; week++ {
		clock.Set(giftWeekStart(week).Add(time.Hour))
		active := giftActiveView(t, h, alice.DeviceToken, "heartgold", "eng", playthrough)
		giftID := giftStringField(active, "gift_id")
		body := giftClaimBody(t, active, "heartgold", "eng")
		status, data := giftClaimDo(t, h, alice.DeviceToken, playthrough, giftID, body, randomKey(t), nil)
		if status == http.StatusConflict && errorBodyOf(t, data).Code == "quota_exceeded" {
			refusedGift = giftID
			refusedWeek = week
			break
		}
		if _, already := claimed[giftID]; already {
			expectStatus(t, "replay wrapped receipt", status, http.StatusOK, data)
			continue
		}
		expectStatus(t, "claim within budget", status, http.StatusCreated, data)
		claimed[giftID] = body
		claimedOrder = append(claimedOrder, giftID)
	}
	if refusedGift == "" {
		t.Fatalf("logical budget never refused a distinct receipt after %d claims", len(claimedOrder))
	}
	if len(claimedOrder) == 0 {
		t.Fatal("logical budget refused the very first receipt")
	}
	if status, _ := giftReceiptDo(t, h, alice.DeviceToken, playthrough, refusedGift); status != http.StatusNotFound {
		t.Errorf("receipt for quota-refused gift = %d, want 404 (no partial row)", status)
	}
	for _, giftID := range claimedOrder {
		status, data := giftReceiptDo(t, h, alice.DeviceToken, playthrough, giftID)
		expectStatus(t, "read claimed receipt under exhausted budget", status, http.StatusOK, data)
	}
	keepGift := claimedOrder[0]
	keepWeek := int64(refusedWeek)
	for week := int64(0); week < refusedWeek; week++ {
		if predictedGiftID(entries, week) == keepGift {
			keepWeek = week
			break
		}
	}
	clock.Set(giftWeekStart(keepWeek).Add(time.Hour))
	keepActive := giftActiveView(t, h, alice.DeviceToken, "heartgold", "eng", playthrough)
	status, data := giftClaimDo(t, h, alice.DeviceToken, playthrough, keepGift,
		giftClaimBody(t, keepActive, "heartgold", "eng"), randomKey(t), nil)
	expectStatus(t, "replay existing receipt under exhausted budget", status, http.StatusOK, data)
	h.stop()

	// Physical reserve: a full filesystem refuses new receipts
	// while existing-receipt replay still succeeds.
	h = startSvc(t, t.TempDir(), nil)
	clock = installGiftClock(h, giftEpoch.Add(time.Hour))
	carol := mustCreateAccount(t, h, "GiftReserve", "reserve-phone")
	reservePlaythrough := uuidpkg.New().String()
	active := giftActiveView(t, h, carol.DeviceToken, "heartgold", "eng", reservePlaythrough)
	reserveGift := giftStringField(active, "gift_id")
	reserveBody := giftClaimBody(t, active, "heartgold", "eng")
	status, data = giftClaimDo(t, h, carol.DeviceToken, reservePlaythrough, reserveGift, reserveBody, randomKey(t), nil)
	expectStatus(t, "claim before reserve exhaustion", status, http.StatusCreated, data)
	claimedReceipt := data

	var free atomic.Int64
	h.srv.freeSpace = func() (int64, error) { return free.Load(), nil }
	free.Store(0)

	clock.Set(giftWeekStart(1).Add(time.Hour))
	nextGift := predictedGiftID(entries, 1)
	nextActive := giftActiveView(t, h, carol.DeviceToken, "heartgold", "eng", reservePlaythrough)
	status, data = giftClaimDo(t, h, carol.DeviceToken, reservePlaythrough, nextGift,
		giftClaimBody(t, nextActive, "heartgold", "eng"), randomKey(t), nil)
	if nextGift != reserveGift {
		if status != http.StatusConflict || errorBodyOf(t, data).Code != "quota_exceeded" {
			t.Errorf("claim under exhausted reserve = %d (%s), want 409 quota_exceeded", status, data)
		}
		if status, _ := giftReceiptDo(t, h, carol.DeviceToken, reservePlaythrough, nextGift); status != http.StatusNotFound {
			t.Errorf("receipt for reserve-refused claim = %d, want 404", status)
		}
	}
	status, data = giftClaimDo(t, h, carol.DeviceToken, reservePlaythrough, reserveGift, reserveBody, randomKey(t), nil)
	expectStatus(t, "replay existing receipt under exhausted reserve", status, http.StatusOK, data)
	assertSameGiftReceipt(t, "reserve replay", data, claimedReceipt)
}
