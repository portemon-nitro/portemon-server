package server

import (
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/config"
	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// Public snapshot and replay sharing over real HTTP against a real
// disk database. Every client here is a synthetic account driving
// the production server on a loopback listener; the server clock
// is controlled through the ordinary now seam. Published trainers
// may share one display name while remaining distinct accounts.

func terminalProfile(trainer string, country, region int) map[string]any {
	return map[string]any{
		"game_id":      "heartgold",
		"trainer_name": trainer,
		"avatar_id":    "avatar-01",
		"language":     "eng",
		"country":      country,
		"region":       region,
	}
}

func terminalBoxSlots(count int) []any {
	slots := make([]any, count)
	for i := range slots {
		slots[i] = nil
	}
	if count > 0 {
		slots[0] = map[string]any{
			"species": 25, "form": 0, "shiny": false, "is_egg": false,
			"nickname": "Sparky", "ot_name": "OtAlice", "gender": "male",
		}
	}
	if count > 1 {
		slots[1] = map[string]any{
			"species": 133, "form": 0, "shiny": true, "is_egg": true,
			"nickname": "", "ot_name": "OtAlice", "gender": "genderless",
		}
	}
	return slots
}

func terminalBoxBody(t *testing.T, publicationID, trainer, boxName string, country, region int) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"publication_id": publicationID,
		"profile":        terminalProfile(trainer, country, region),
		"box_name":       boxName,
		"category":       0,
		"wallpaper":      0,
		"slots":          terminalBoxSlots(30),
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func terminalDressUpBody(t *testing.T, publicationID, trainer string, country, region, accessories int) []byte {
	t.Helper()
	items := make([]any, accessories)
	for i := range items {
		items[i] = map[string]any{"asset_id": 1, "x": 1, "y": 2, "z": 3}
	}
	body, err := json.Marshal(map[string]any{
		"publication_id": publicationID,
		"profile":        terminalProfile(trainer, country, region),
		"composition": map[string]any{
			"species":          25,
			"form":             0,
			"shiny":            false,
			"gender":           "male",
			"pokemon_name":     "Sparky",
			"ot_name":          "OtAlice",
			"pokemon_position": map[string]any{"x": 10, "y": 20, "z": -5},
			"backdrop":         0,
			"accessories":      items,
			"message":          nil,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func terminalReplay(label string, corruptDigest, swapSeats bool) map[string]any {
	initial := []byte("synthetic-initial-state-" + label)
	initialSHA := sha256Hex(initial)
	if corruptDigest {
		initialSHA = sha256Hex([]byte("not-the-initial-state-" + label))
	}
	choice := func(batch, seat int) map[string]any {
		raw := []byte(fmt.Sprintf("synthetic-choice-%s-batch-%d-seat-%d", label, batch, seat))
		return map[string]any{
			"seat":          seat,
			"choice_base64": base64.StdEncoding.EncodeToString(raw),
			"sha256":        sha256Hex(raw),
		}
	}
	batch := func(boundary int, seats []int) map[string]any {
		choices := make([]any, len(seats))
		for i, seat := range seats {
			choices[i] = choice(boundary, seat)
		}
		return map[string]any{
			"boundary":       boundary,
			"required_slots": seats,
			"choices":        choices,
			"state_sha256":   sha256Hex([]byte(fmt.Sprintf("synthetic-state-%s-before-%d", label, boundary))),
		}
	}
	secondSeats := []int{0, 1}
	if swapSeats {
		secondSeats = []int{1, 0}
	}
	return map[string]any{
		"schema":               "gen4-replay-v1",
		"initial_state_base64": base64.StdEncoding.EncodeToString(initial),
		"initial_state_sha256": initialSHA,
		"rng":                  map[string]any{"algorithm": "gen4-lcrng", "seed": 305419896},
		"batches":              []any{batch(0, []int{0, 1}), batch(1, secondSeats)},
		"end": map[string]any{
			"winner_side":        0,
			"reason":             "win",
			"final_state_sha256": sha256Hex([]byte("synthetic-final-state-" + label)),
		},
	}
}

func terminalVideoBody(t *testing.T, publicationID, trainer string, country, region int, facility string, species []int, replay map[string]any) []byte {
	t.Helper()
	speciesWire := make([]any, len(species))
	for i, value := range species {
		speciesWire[i] = value
	}
	body, err := json.Marshal(map[string]any{
		"publication_id": publicationID,
		"profile":        terminalProfile(trainer, country, region),
		"facility":       facility,
		"format":         "single",
		"engine":         map[string]any{"id": "synthetic-engine", "version": "1"},
		"ruleset":        "gen4-colosseum-single-free",
		"participants": []any{
			map[string]any{"trainer_name": trainer, "avatar_id": "avatar-01", "side": 0},
			map[string]any{"trainer_name": "OpponentTrainer", "avatar_id": "avatar-02", "side": 1},
		},
		"species": speciesWire,
		"replay":  replay,
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func terminalPost(t *testing.T, h *svcHandle, token, path string, body []byte) (int, []byte) {
	t.Helper()
	// Publication creation binds the idempotency key to the
	// publication id; other terminal mutations use a fresh key.
	key := randomKey(t)
	var probe struct {
		PublicationID string `json:"publication_id"`
	}
	if json.Unmarshal(body, &probe) == nil && canonicalUUID(probe.PublicationID) {
		key = probe.PublicationID
	}
	status, _, data := onlineDo(t, h, http.MethodPost, path, body, mutationHeaders(token, h.epoch, key))
	return status, data
}

func terminalPostKey(t *testing.T, h *svcHandle, token, path string, body []byte, key string) (int, []byte) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodPost, path, body, mutationHeaders(token, h.epoch, key))
	return status, data
}

func terminalGet(t *testing.T, h *svcHandle, token, path string) (int, []byte) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodGet, path, nil, readHeaders(token))
	return status, data
}

func terminalDelete(t *testing.T, h *svcHandle, token, path string) (int, []byte) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodDelete, path, nil, mutationHeaders(token, h.epoch, randomKey(t)))
	return status, data
}

// terminalExpectCreated accepts the two success codes a creation
// boundary may use here; every other outcome fails naming the step.
func terminalExpectCreated(t *testing.T, what string, status int, data []byte) {
	t.Helper()
	if status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("%s: status = %d, want a successful publication (body: %s)", what, status, data)
	}
}

func terminalExpectOK(t *testing.T, what string, status int, data []byte) {
	t.Helper()
	if status != http.StatusOK && status != http.StatusCreated && status != http.StatusNoContent {
		t.Fatalf("%s: status = %d, want a successful outcome (body: %s)", what, status, data)
	}
}

func terminalStringField(obj map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := obj[key]; ok {
			if s, isStr := value.(string); isStr && s != "" {
				return s
			}
		}
	}
	return ""
}

// terminalReportRef reads the publisher reference from the public
// profile projection, falling back to a top-level member.
func terminalReportRef(obj map[string]any) string {
	if profile, ok := obj["profile"].(map[string]any); ok {
		if ref := terminalStringField(profile, "report_ref"); ref != "" {
			return ref
		}
	}
	return terminalStringField(obj, "report_ref")
}

func terminalProfileField(obj map[string]any, key string) any {
	if profile, ok := obj["profile"].(map[string]any); ok {
		return profile[key]
	}
	return obj[key]
}

func terminalIntValue(value any) (int64, bool) {
	switch v := value.(type) {
	case float64:
		if v != float64(int64(v)) {
			return 0, false
		}
		return int64(v), true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return n, err == nil
	}
	return 0, false
}

func terminalCountField(obj map[string]any, keys ...string) (int64, bool) {
	for _, key := range keys {
		if value, ok := obj[key]; ok {
			if n, ok := terminalIntValue(value); ok {
				return n, true
			}
		}
	}
	return 0, false
}

func terminalEntries(t *testing.T, what string, data []byte) []map[string]any {
	t.Helper()
	obj := giftDecodeObject(t, data)
	raw, ok := obj["entries"].([]any)
	if !ok {
		t.Fatalf("%s: list response carries no entries array: %.400s", what, data)
	}
	entries := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if entry, isObj := item.(map[string]any); isObj {
			entries = append(entries, entry)
		}
	}
	return entries
}

func terminalEntryID(entry map[string]any) string {
	return terminalStringField(entry, "publication_id", "id")
}

func terminalFindEntry(entries []map[string]any, id string) map[string]any {
	for _, entry := range entries {
		if terminalEntryID(entry) == id {
			return entry
		}
	}
	return nil
}

func terminalListIDs(entries []map[string]any) []string {
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		ids = append(ids, terminalEntryID(entry))
	}
	return ids
}

func terminalVideoNumber(obj map[string]any) string {
	return terminalStringField(obj, "video_number", "code")
}

func terminalAssertVideoNumber(t *testing.T, what, code string) {
	t.Helper()
	if len(code) != 12 {
		t.Fatalf("%s: video number = %q, want exactly twelve decimal digits", what, code)
	}
	for _, c := range code {
		if c < '0' || c > '9' {
			t.Fatalf("%s: video number = %q, want exactly twelve decimal digits", what, code)
		}
	}
}

// terminalViewsOf reads the distinct-view count from a detail
// response when it carries one, otherwise from the list header.
func terminalViewsOf(t *testing.T, h *svcHandle, token, detailPath, listPath, id string, keys ...string) int64 {
	t.Helper()
	status, data := terminalGet(t, h, token, detailPath)
	expectStatus(t, "read publication for view count", status, http.StatusOK, data)
	detail := giftDecodeObject(t, data)
	if n, ok := terminalCountField(detail, keys...); ok {
		return n
	}
	status, data = terminalGet(t, h, token, listPath)
	expectStatus(t, "list publications for view count", status, http.StatusOK, data)
	entry := terminalFindEntry(terminalEntries(t, "list publications", data), id)
	if entry == nil {
		t.Fatalf("publication %s missing from list %s", id, listPath)
	}
	n, ok := terminalCountField(entry, keys...)
	if !ok {
		t.Fatalf("publication %s carries no count under %v (detail: %s)", id, keys, detail)
	}
	return n
}

func TestTerminalBoxAndDressUpSharing(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	clock := installGiftClock(h, giftEpoch.Add(2*time.Hour))

	alice := mustCreateAccount(t, h, "AliceDisplay", "alice-phone")
	bob := mustCreateAccount(t, h, "BobDisplay", "bob-phone")
	aliceRef := moderationOwnViewOf(t, h, alice.DeviceToken).ReportRef
	bobRef := moderationOwnViewOf(t, h, bob.DeviceToken).ReportRef
	assertReportRefShape(t, "box publisher", aliceRef)
	assertReportRefShape(t, "peer reader", bobRef)
	if aliceRef == bobRef {
		t.Fatalf("distinct accounts share report_ref %q", aliceRef)
	}

	// Two publishers deliberately use one trainer name. Alice
	// publishes a thirty-slot box and a Dress-Up composition.
	boxID := uuidpkg.New().String()
	boxBody := terminalBoxBody(t, boxID, "SharedTrainer", "AliceBox", 1, 2)
	boxKey := boxID // publication creation requires key == publication_id
	status, data := terminalPostKey(t, h, alice.DeviceToken, "/v1/terminal/boxes", boxBody, boxKey)
	if status == http.StatusNotFound {
		t.Fatalf("box publication endpoint is missing: POST /v1/terminal/boxes = 404 (%s)", data)
	}
	terminalExpectCreated(t, "alice publishes box", status, data)
	published := giftDecodeObject(t, data)
	if ref := terminalReportRef(published); ref != "" && ref != aliceRef {
		t.Fatalf("box publication report_ref = %q, want the publisher reference %q", ref, aliceRef)
	}

	// An exact retry under the same key returns the same record
	// without a second publication; different bytes under the same
	// publication identifier conflict.
	status, data = terminalPostKey(t, h, alice.DeviceToken, "/v1/terminal/boxes", boxBody, boxKey)
	terminalExpectCreated(t, "alice retries box publication", status, data)
	changedBox := terminalBoxBody(t, boxID, "SharedTrainer", "ChangedBox", 1, 2)
	status, data = terminalPostKey(t, h, alice.DeviceToken, "/v1/terminal/boxes", changedBox, boxID)
	expectStatus(t, "same publication id with a different box", status, http.StatusConflict, data)

	// The key == publication_id binding is uniform at an
	// exhausted budget and after capacity returns: an alias key
	// can neither replay nor create, whatever a compact receipt
	// happened to fit earlier.
	h.srv.cfg.StorageBudgetItems = review3GlobalItems(t, h, alice.AccountID)
	aliasKey := uuidpkg.New().String()
	status, data = terminalPostKey(t, h, alice.DeviceToken, "/v1/terminal/boxes", boxBody, aliasKey)
	if status != http.StatusBadRequest {
		t.Fatalf("replay with alias key at quota = %d (%s), want 400: key must equal publication_id at every capacity", status, data)
	}
	h.srv.cfg.StorageBudgetItems = config.DefaultStorageBudgetItems
	aliasID := uuidpkg.New().String()
	aliasBody := terminalBoxBody(t, aliasID, "SharedTrainer", "AliasBox", 1, 2)
	status, data = terminalPostKey(t, h, alice.DeviceToken, "/v1/terminal/boxes", aliasBody, aliasKey)
	if status != http.StatusBadRequest {
		t.Fatalf("new publication with alias key = %d (%s), want 400", status, data)
	}
	status, data = terminalGet(t, h, alice.DeviceToken, "/v1/terminal/boxes/"+aliasID)
	if status != http.StatusNotFound {
		t.Fatalf("alias-key publication was created: %d (%s)", status, data)
	}

	bobBoxID := uuidpkg.New().String()
	bobBoxBody := terminalBoxBody(t, bobBoxID, "SharedTrainer", "BobBox", 2, 2)
	status, data = terminalPost(t, h, bob.DeviceToken, "/v1/terminal/boxes", bobBoxBody)
	terminalExpectCreated(t, "bob publishes his own box", status, data)

	dressID := uuidpkg.New().String()
	dressBody := terminalDressUpBody(t, dressID, "SharedTrainer", 1, 2, 2)
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/dress-up", dressBody)
	terminalExpectCreated(t, "alice publishes dress-up", status, data)

	// The peer reads the box back unchanged: names, slots, and egg
	// flag survive verbatim, attribution is the publisher's alone,
	// and no private identifier crosses the wire.
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/boxes/"+boxID)
	expectStatus(t, "bob reads alice box", status, http.StatusOK, data)
	box := giftDecodeObject(t, data)
	if got := terminalProfileField(box, "trainer_name"); got != "SharedTrainer" {
		t.Errorf("box trainer_name = %v, want SharedTrainer", got)
	}
	if got := terminalReportRef(box); got != aliceRef {
		t.Errorf("box report_ref = %q, want publisher %q (peer is %q)", got, aliceRef, bobRef)
	}
	if got := box["box_name"]; got != "AliceBox" {
		t.Errorf("box_name = %v, want AliceBox", got)
	}
	slots, ok := box["slots"].([]any)
	if !ok || len(slots) != 30 {
		t.Fatalf("box slots = %v, want exactly thirty slots", box["slots"])
	}
	first, _ := slots[0].(map[string]any)
	if first["species"] != float64(25) || first["nickname"] != "Sparky" || first["ot_name"] != "OtAlice" {
		t.Errorf("first slot = %v, want the published species and names", first)
	}
	egg, _ := slots[1].(map[string]any)
	if egg["is_egg"] != true || egg["species"] != float64(133) {
		t.Errorf("egg slot = %v, want the published egg preserved", egg)
	}
	assertAbsentFromBytes(t, "box detail", data, alice.AccountID, alice.DeviceID, bob.AccountID, bob.DeviceID)

	// Listing shows both publishers' boxes, each under its own
	// attribution; the identical trainer name merges nothing.
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/boxes?limit=20")
	expectStatus(t, "bob lists boxes", status, http.StatusOK, data)
	entries := terminalEntries(t, "box list", data)
	if terminalFindEntry(entries, boxID) == nil || terminalFindEntry(entries, bobBoxID) == nil {
		t.Fatalf("box list ids = %v, want both publications", terminalListIDs(entries))
	}
	if got := terminalReportRef(terminalFindEntry(entries, boxID)); got != aliceRef {
		t.Errorf("listed alice box report_ref = %q, want %q", got, aliceRef)
	}
	if got := terminalReportRef(terminalFindEntry(entries, bobBoxID)); got != bobRef {
		t.Errorf("listed bob box report_ref = %q, want %q", got, bobRef)
	}

	// The Dress-Up composition round-trips as structured data.
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/dress-up/"+dressID)
	expectStatus(t, "bob reads dress-up", status, http.StatusOK, data)
	dress := giftDecodeObject(t, data)
	if got := terminalReportRef(dress); got != aliceRef {
		t.Errorf("dress-up report_ref = %q, want publisher %q", got, aliceRef)
	}
	composition, _ := dress["composition"].(map[string]any)
	if composition == nil {
		t.Fatalf("dress-up detail carries no composition: %s", data)
	}
	if composition["species"] != float64(25) || composition["pokemon_name"] != "Sparky" {
		t.Errorf("composition = %v, want the published species and name", composition)
	}
	accessories, _ := composition["accessories"].([]any)
	if len(accessories) != 2 {
		t.Errorf("composition accessories = %v, want the two published entries in order", composition["accessories"])
	}
	position, _ := composition["pokemon_position"].(map[string]any)
	if position["x"] != float64(10) || position["y"] != float64(20) || position["z"] != float64(-5) {
		t.Errorf("pokemon_position = %v, want the published coordinates", position)
	}
	assertAbsentFromBytes(t, "dress-up detail", data, alice.AccountID, alice.DeviceID)

	// One distinct view per account: a repeat view and the
	// publisher's own view inflate nothing.
	for i := 0; i < 2; i++ {
		status, data = terminalPost(t, h, bob.DeviceToken, "/v1/terminal/boxes/"+boxID+"/view", []byte(`{}`))
		terminalExpectOK(t, "bob views box", status, data)
	}
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/boxes/"+boxID+"/view", []byte(`{}`))
	if status == http.StatusNotFound || status >= 500 {
		t.Fatalf("publisher view of own box = %d (body: %s), want a handled outcome", status, data)
	}
	if views := terminalViewsOf(t, h, bob.DeviceToken, "/v1/terminal/boxes/"+boxID, "/v1/terminal/boxes?limit=20", boxID, "views", "view_count", "distinct_views"); views != 1 {
		t.Fatalf("box views = %d, want exactly one distinct view", views)
	}

	// Structurally impossible snapshots are refused and publish
	// nothing: an out-of-range species and an over-full accessory
	// list.
	badBox := terminalBoxBody(t, uuidpkg.New().String(), "SharedTrainer", "BadBox", 1, 2)
	var badBoxObj map[string]any
	decodeInto(t, badBox, &badBoxObj)
	badSlots := terminalBoxSlots(30)
	badSlots[0] = map[string]any{
		"species": 494, "form": 0, "shiny": false, "is_egg": false,
		"nickname": "Bad", "ot_name": "OtAlice", "gender": "male",
	}
	badBoxObj["slots"] = badSlots
	badBoxBytes, err := json.Marshal(badBoxObj)
	if err != nil {
		t.Fatal(err)
	}
	status, data = terminalPost(t, h, bob.DeviceToken, "/v1/terminal/boxes", badBoxBytes)
	expectStatus(t, "box with species 494", status, http.StatusBadRequest, data)

	badDress := terminalDressUpBody(t, uuidpkg.New().String(), "SharedTrainer", 1, 2, 11)
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/dress-up", badDress)
	expectStatus(t, "dress-up with eleven accessories", status, http.StatusBadRequest, data)

	// A peer cannot delete another publisher's box, and the box
	// stays readable; the owner then hides her own Dress-Up.
	status, data = terminalDelete(t, h, bob.DeviceToken, "/v1/terminal/boxes/"+boxID)
	expectStatus(t, "bob deletes alice box", status, http.StatusNotFound, data)
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/boxes/"+boxID)
	expectStatus(t, "alice box after peer delete attempt", status, http.StatusOK, data)

	status, data = terminalDelete(t, h, alice.DeviceToken, "/v1/terminal/dress-up/"+dressID)
	terminalExpectOK(t, "alice deletes her dress-up", status, data)
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/dress-up/"+dressID)
	expectStatus(t, "deleted dress-up detail", status, http.StatusNotFound, data)

	// Banning the publisher offline hides her remaining box from
	// direct reads and lists alike, while the peer's own box and
	// account are untouched.
	dirPath := h.dir
	h.stop()
	setModerationBanOffline(t, dirPath, alice.AccountID, "synthetic operator ban")
	h = startSvc(t, dirPath, nil)
	h.srv.setNow(clock.Now)

	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/boxes/"+boxID)
	expectStatus(t, "banned publisher box detail", status, http.StatusNotFound, data)
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/boxes?limit=20")
	expectStatus(t, "list after publisher ban", status, http.StatusOK, data)
	entries = terminalEntries(t, "box list after ban", data)
	if terminalFindEntry(entries, boxID) != nil {
		t.Errorf("banned publisher box still listed: %v", terminalListIDs(entries))
	}
	if terminalFindEntry(entries, bobBoxID) == nil {
		t.Errorf("peer box missing after publisher ban: %v", terminalListIDs(entries))
	}
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/boxes/"+bobBoxID)
	expectStatus(t, "peer box detail after ban", status, http.StatusOK, data)
}

// sortedTermInts copies and sorts parsed counts for order-free
// comparison against expected sets.
func sortedTermInts(values []int64) []int64 {
	out := append([]int64(nil), values...)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func TestTerminalBattleVideos(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	clock := installGiftClock(h, giftEpoch.Add(3*time.Hour))

	alice := mustCreateAccount(t, h, "VideoAlice", "video-alice-phone")
	bob := mustCreateAccount(t, h, "VideoBob", "video-bob-phone")
	carol := mustCreateAccount(t, h, "VideoCarol", "video-carol-phone")
	aliceRef := moderationOwnViewOf(t, h, alice.DeviceToken).ReportRef
	assertReportRefShape(t, "video publisher", aliceRef)

	aliceVideoID := uuidpkg.New().String()
	aliceReplay := terminalReplay("alpha", false, false)
	aliceVideo := terminalVideoBody(t, aliceVideoID, "SharedTrainer", 1, 2, "colosseum", []int{25, 133}, aliceReplay)
	status, data := terminalPost(t, h, alice.DeviceToken, "/v1/terminal/videos", aliceVideo)
	if status == http.StatusNotFound {
		t.Fatalf("battle video endpoint is missing: POST /v1/terminal/videos = 404 (%s)", data)
	}
	terminalExpectCreated(t, "alice publishes video", status, data)
	published := giftDecodeObject(t, data)
	aliceCode := terminalVideoNumber(published)
	terminalAssertVideoNumber(t, "alice video", aliceCode)
	if ref := terminalReportRef(published); ref != "" && ref != aliceRef {
		t.Fatalf("video publication report_ref = %q, want publisher %q", ref, aliceRef)
	}

	bobVideoID := uuidpkg.New().String()
	bobVideo := terminalVideoBody(t, bobVideoID, "SharedTrainer", 2, 2, "tower", []int{150}, terminalReplay("bravo", false, false))
	status, data = terminalPost(t, h, bob.DeviceToken, "/v1/terminal/videos", bobVideo)
	terminalExpectCreated(t, "bob publishes video", status, data)
	bobCode := terminalVideoNumber(giftDecodeObject(t, data))
	terminalAssertVideoNumber(t, "bob video", bobCode)
	if bobCode == aliceCode {
		t.Fatalf("distinct videos share number %q", aliceCode)
	}

	// The peer fetches the full replay by its twelve-digit number:
	// exact encoded bytes and digests survive, attribution is the
	// uploader's, and no account identifier leaks. There is no
	// live battle behind this capture.
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/videos/"+aliceCode)
	expectStatus(t, "bob fetches video by number", status, http.StatusOK, data)
	video := giftDecodeObject(t, data)
	if got := terminalReportRef(video); got != aliceRef {
		t.Errorf("video report_ref = %q, want uploader %q", got, aliceRef)
	}
	if got := terminalVideoNumber(video); got != aliceCode {
		t.Errorf("fetched video number = %q, want issued %q", got, aliceCode)
	}
	replay, _ := video["replay"].(map[string]any)
	if replay == nil {
		t.Fatalf("video detail carries no replay: %s", data)
	}
	wantReplay := giftDecodeObject(t, mustJSONBytes(t, aliceReplay))
	if replay["initial_state_base64"] != wantReplay["initial_state_base64"] ||
		replay["initial_state_sha256"] != wantReplay["initial_state_sha256"] {
		t.Errorf("replay initial state changed in transit: %v", replay)
	}
	if replay["schema"] != "gen4-replay-v1" {
		t.Errorf("replay schema = %v, want gen4-replay-v1", replay["schema"])
	}
	batches, _ := replay["batches"].([]any)
	if len(batches) != 2 {
		t.Fatalf("replay batches = %v, want the two published batches", replay["batches"])
	}
	end, _ := replay["end"].(map[string]any)
	if end["winner_side"] != float64(0) || end["reason"] != "win" {
		t.Errorf("replay end = %v, want the published win for side 0", end)
	}
	assertAbsentFromBytes(t, "video detail", data, alice.AccountID, alice.DeviceID)

	// Unknown numbers, including a well-formed unused one, are
	// simply not found.
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/videos/000000000001")
	if aliceCode == "000000000001" || bobCode == "000000000001" {
		t.Skip("randomly issued the probe number; wrong-code check skipped")
	}
	expectStatus(t, "unused video number", status, http.StatusNotFound, data)

	// Header search filters by facility, species, and country,
	// and headers carry no replay payload.
	filterCases := []struct {
		query   string
		wantID  string
		notID   string
		code    string
		notCode string
	}{
		{query: "facility=tower", wantID: bobVideoID, notID: aliceVideoID, code: bobCode, notCode: aliceCode},
		{query: "species=25", wantID: aliceVideoID, notID: bobVideoID, code: aliceCode, notCode: bobCode},
		{query: "country=2", wantID: bobVideoID, notID: aliceVideoID, code: bobCode, notCode: aliceCode},
	}
	for _, tc := range filterCases {
		status, data = terminalGet(t, h, carol.DeviceToken, "/v1/terminal/videos?limit=20&"+tc.query)
		expectStatus(t, "filter videos by "+tc.query, status, http.StatusOK, data)
		entries := terminalEntries(t, "filtered video list", data)
		if terminalFindEntry(entries, tc.wantID) == nil && !strings.Contains(string(data), tc.code) {
			t.Errorf("filter %s: want video %s listed, ids=%v", tc.query, tc.code, terminalListIDs(entries))
		}
		if terminalFindEntry(entries, tc.notID) != nil || strings.Contains(string(data), tc.notCode) {
			t.Errorf("filter %s: video %s must not be listed", tc.query, tc.notCode)
		}
		if strings.Contains(string(data), "initial_state_base64") {
			t.Errorf("filter %s: list leaked replay payloads", tc.query)
		}
	}

	// Distinct views and saves count once per account however
	// often they repeat; the publisher's own view adds nothing.
	for i := 0; i < 2; i++ {
		status, data = terminalPost(t, h, bob.DeviceToken, "/v1/terminal/videos/"+aliceCode+"/view", []byte(`{}`))
		terminalExpectOK(t, "bob views video", status, data)
		status, data = terminalPost(t, h, bob.DeviceToken, "/v1/terminal/videos/"+aliceCode+"/saved", []byte(`{}`))
		terminalExpectOK(t, "bob saves video", status, data)
	}
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/videos/"+aliceCode+"/view", []byte(`{}`))
	if status == http.StatusNotFound || status >= 500 {
		t.Fatalf("publisher view of own video = %d (body: %s), want a handled outcome", status, data)
	}
	status, data = terminalPost(t, h, carol.DeviceToken, "/v1/terminal/videos/"+aliceCode+"/view", []byte(`{}`))
	terminalExpectOK(t, "carol views video", status, data)

	if views := terminalViewsOf(t, h, bob.DeviceToken, "/v1/terminal/videos/"+aliceCode, "/v1/terminal/videos?limit=20", aliceVideoID, "views", "view_count", "distinct_views"); views != 2 {
		t.Fatalf("video distinct views = %d, want bob and carol exactly once", views)
	}
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/videos/"+aliceCode)
	expectStatus(t, "read video counters", status, http.StatusOK, data)
	video = giftDecodeObject(t, data)
	if saved, ok := terminalCountField(video, "saved", "saves", "saved_count", "save_count"); !ok || saved != 1 {
		t.Errorf("video saved count = %v (present=%v), want exactly one distinct save", video["saved"], ok)
	}

	// Popularity listings surface each scope's viewed video.
	status, data = terminalGet(t, h, carol.DeviceToken, "/v1/terminal/videos/top?scope=colosseum")
	expectStatus(t, "colosseum top videos", status, http.StatusOK, data)
	if !strings.Contains(string(data), aliceCode) {
		t.Errorf("colosseum top videos missing %s: %s", aliceCode, data)
	}
	// Top headers carry the same species projection as list
	// headers, not an empty stand-in.
	topEntries := giftDecodeObject(t, data)["entries"].([]any)
	if len(topEntries) != 1 {
		t.Fatalf("colosseum top videos = %d entries, want 1", len(topEntries))
	}
	if topSpecies := topEntries[0].(map[string]any)["species"]; fmt.Sprint(topSpecies) != "[25 133]" {
		t.Errorf("colosseum top video species = %v, want [25 133]", topSpecies)
	}
	status, data = terminalGet(t, h, carol.DeviceToken, "/v1/terminal/videos/top?scope=frontier")
	expectStatus(t, "frontier top videos", status, http.StatusOK, data)
	if !strings.Contains(string(data), bobCode) {
		t.Errorf("frontier top videos missing %s: %s", bobCode, data)
	}

	// A corrupt initial-state digest and out-of-order choice seats
	// are refused without publishing anything.
	badDigestVideo := terminalVideoBody(t, uuidpkg.New().String(), "SharedTrainer", 1, 2, "colosseum", []int{25}, terminalReplay("bad-digest", true, false))
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/videos", badDigestVideo)
	expectStatus(t, "video with corrupt initial digest", status, http.StatusBadRequest, data)

	badSeatsVideo := terminalVideoBody(t, uuidpkg.New().String(), "SharedTrainer", 1, 2, "colosseum", []int{25}, terminalReplay("bad-seats", false, true))
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/videos", badSeatsVideo)
	expectStatus(t, "video with out-of-order choice seats", status, http.StatusBadRequest, data)

	// The stored replay survives a full restart byte-for-byte at
	// the semantic level, then expires ninety days after upload
	// even though it was viewed.
	h = h.restartSvc(t)
	h.srv.setNow(clock.Now)
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/videos/"+aliceCode)
	expectStatus(t, "fetch video after restart", status, http.StatusOK, data)
	afterRestart := giftDecodeObject(t, data)
	restartedReplay, _ := afterRestart["replay"].(map[string]any)
	if restartedReplay["initial_state_base64"] != wantReplay["initial_state_base64"] {
		t.Errorf("initial state after restart = %v, want the published bytes", restartedReplay["initial_state_base64"])
	}

	clock.Set(giftEpoch.Add(3*time.Hour + 91*24*time.Hour))
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/videos/"+aliceCode)
	expectStatus(t, "expired video detail", status, http.StatusNotFound, data)
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/videos?limit=20")
	expectStatus(t, "list after expiry", status, http.StatusOK, data)
	if strings.Contains(string(data), aliceCode) {
		t.Errorf("expired video %s still listed: %s", aliceCode, data)
	}
}

func mustJSONBytes(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
