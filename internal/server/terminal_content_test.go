package server

import (
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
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
			"species": qualifiedRefWire("gen4", "25"), "form": qualifiedRefWire("gen4", "0"), "shiny": false, "is_egg": false,
			"nickname": "Sparky", "ot_name": "OtAlice", "gender": "male",
		}
	}
	if count > 1 {
		slots[1] = map[string]any{
			"species": qualifiedRefWire("gen4", "133"), "form": qualifiedRefWire("gen4", "0"), "shiny": true, "is_egg": true,
			"nickname": "", "ot_name": "OtAlice", "gender": "genderless",
		}
	}
	return slots
}

func terminalBoxBody(t *testing.T, publicationID, trainer, boxName string, country, region int) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"publication_id":        publicationID,
		"profile":               terminalProfile(trainer, country, region),
		"box_name":              boxName,
		"category":              0,
		"wallpaper":             qualifiedRefWire("gen4", "0"),
		"slots":                 terminalBoxSlots(30),
		"required_capabilities": []any{},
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
		items[i] = map[string]any{"asset_id": qualifiedRefWire("gen4", "1"), "x": 1, "y": 2, "z": 3}
	}
	body, err := json.Marshal(map[string]any{
		"publication_id": publicationID,
		"profile":        terminalProfile(trainer, country, region),
		"composition": map[string]any{
			"species":          qualifiedRefWire("gen4", "25"),
			"form":             qualifiedRefWire("gen4", "0"),
			"shiny":            false,
			"gender":           "male",
			"pokemon_name":     "Sparky",
			"ot_name":          "OtAlice",
			"pokemon_position": map[string]any{"x": 10, "y": 20, "z": -5},
			"backdrop":         qualifiedRefWire("gen4", "0"),
			"accessories":      items,
			"message":          nil,
		},
		"required_capabilities": []any{},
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
		"schema":               "gen4-replay-v2",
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
		speciesWire[i] = qualifiedRefWire("gen4", strconv.Itoa(value))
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
		"species":                 speciesWire,
		"required_capabilities":   []any{},
		"simulation_capabilities": []any{},
		"replay":                  replay,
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
	assertQualifiedRefValue(t, "first slot species", first["species"], "gen4", "25")
	if first["nickname"] != "Sparky" || first["ot_name"] != "OtAlice" {
		t.Errorf("first slot = %v, want the published species and names", first)
	}
	egg, _ := slots[1].(map[string]any)
	assertQualifiedRefValue(t, "egg slot species", egg["species"], "gen4", "133")
	if egg["is_egg"] != true {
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
	assertQualifiedRefValue(t, "composition species", composition["species"], "gen4", "25")
	if composition["pokemon_name"] != "Sparky" {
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
		"species": qualifiedRefWire("gen4", "494"), "form": qualifiedRefWire("gen4", "0"), "shiny": false, "is_egg": false,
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
	if replay["schema"] != "gen4-replay-v2" {
		t.Errorf("replay schema = %v, want gen4-replay-v2", replay["schema"])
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
		{query: "species=gen4%3A25", wantID: aliceVideoID, notID: bobVideoID, code: aliceCode, notCode: bobCode},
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
	assertQualifiedRefList(t, "colosseum top video species", topEntries[0].(map[string]any)["species"], [][2]string{{"gen4", "133"}, {"gen4", "25"}})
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

// Qualified wire fixtures: resource identities are namespaced
// objects and capability requirements travel with the record.
func qualifiedRefWire(namespace, id string) map[string]any {
	return map[string]any{"namespace": namespace, "id": id}
}

func qualifiedCapsWire(values []string) []any {
	out := make([]any, len(values))
	for i, value := range values {
		out[i] = value
	}
	return out
}

func qualifiedStringList(t *testing.T, what string, obj map[string]any, key string) []string {
	t.Helper()
	raw, ok := obj[key].([]any)
	if !ok {
		t.Fatalf("%s: %q = %v, want a string array", what, key, obj[key])
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		text, isText := item.(string)
		if !isText {
			t.Fatalf("%s: %q entry %v is not a string", what, key, item)
		}
		out = append(out, text)
	}
	return out
}

func assertQualifiedCaps(t *testing.T, what string, obj map[string]any, key string, want []string) {
	t.Helper()
	got := qualifiedStringList(t, what, obj, key)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("%s: %s = %v, want %v", what, key, got, want)
	}
}

func assertQualifiedRefValue(t *testing.T, what string, value any, namespace, id string) {
	t.Helper()
	ref, ok := value.(map[string]any)
	if !ok || ref["namespace"] != namespace || ref["id"] != id || len(ref) != 2 {
		t.Errorf("%s = %v, want {%s %s}", what, value, namespace, id)
	}
}

func assertQualifiedRefList(t *testing.T, what string, value any, want [][2]string) {
	t.Helper()
	raw, ok := value.([]any)
	if !ok || len(raw) != len(want) {
		t.Fatalf("%s = %v, want %d qualified references", what, value, len(want))
	}
	for i, pair := range want {
		assertQualifiedRefValue(t, fmt.Sprintf("%s[%d]", what, i), raw[i], pair[0], pair[1])
	}
}

func qualifiedBoxBody(t *testing.T, publicationID, trainer, boxName string, slots []any, wallpaper any, required []string) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"publication_id":        publicationID,
		"profile":               terminalProfile(trainer, 1, 2),
		"box_name":              boxName,
		"category":              0,
		"wallpaper":             wallpaper,
		"slots":                 slots,
		"required_capabilities": qualifiedCapsWire(required),
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func qualifiedBoxSlots() []any {
	slots := make([]any, 30)
	slots[0] = map[string]any{
		"species": qualifiedRefWire("species.gen5@1", "494"),
		"form":    qualifiedRefWire("gen4", "0"),
		"shiny":   false, "is_egg": false,
		"nickname": "Aurora", "ot_name": "OtAlice", "gender": "female",
	}
	slots[1] = map[string]any{
		"species": qualifiedRefWire("species.gen9@1", "494"),
		"form":    qualifiedRefWire("forms.regional@1", "kantonian"),
		"shiny":   true, "is_egg": true,
		"nickname": "", "ot_name": "OtAlice", "gender": "genderless",
	}
	return slots
}

func qualifiedDressUpBody(t *testing.T, publicationID, trainer string, composition map[string]any, required []string) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"publication_id":        publicationID,
		"profile":               terminalProfile(trainer, 1, 2),
		"composition":           composition,
		"required_capabilities": qualifiedCapsWire(required),
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func qualifiedReplayWire(label string) map[string]any {
	initial := []byte("qualified-initial-state-" + label)
	choice := func(batch, seat int) map[string]any {
		raw := []byte(fmt.Sprintf("qualified-choice-%s-batch-%d-seat-%d", label, batch, seat))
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
			"state_sha256":   sha256Hex([]byte(fmt.Sprintf("qualified-state-%s-before-%d", label, boundary))),
		}
	}
	return map[string]any{
		"schema":               "gen4-replay-v2",
		"initial_state_base64": base64.StdEncoding.EncodeToString(initial),
		"initial_state_sha256": sha256Hex(initial),
		"rng":                  map[string]any{"algorithm": "gen4-lcrng", "seed": 305419896},
		"batches":              []any{batch(0, []int{0, 1}), batch(1, []int{0, 1})},
		"end": map[string]any{
			"winner_side":        0,
			"reason":             "win",
			"final_state_sha256": sha256Hex([]byte("qualified-final-state-" + label)),
		},
	}
}

func qualifiedVideoBody(t *testing.T, publicationID, trainer, facility string, species []any, required, simulation []string, replay map[string]any) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"publication_id": publicationID,
		"profile":        terminalProfile(trainer, 1, 2),
		"facility":       facility,
		"format":         "single",
		"engine":         map[string]any{"id": "synthetic-engine", "version": "1"},
		"ruleset":        "gen4-colosseum-single-free",
		"participants": []any{
			map[string]any{"trainer_name": trainer, "avatar_id": "avatar-01", "side": 0},
			map[string]any{"trainer_name": "OpponentTrainer", "avatar_id": "avatar-02", "side": 1},
		},
		"species":                 species,
		"required_capabilities":   qualifiedCapsWire(required),
		"simulation_capabilities": qualifiedCapsWire(simulation),
		"replay":                  replay,
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// Display publications keep qualified identities distinct and
// expose their requirements in headers without granting any
// record ownership or moving durable save state.
func TestTerminalQualifiedPublicationsAndDiscovery(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	clock := installGiftClock(h, giftEpoch.Add(2*time.Hour))

	alice := mustCreateAccount(t, h, "QualifiedAlice", "qualified-alice-phone")
	bob := mustCreateAccount(t, h, "QualifiedBob", "qualified-bob-phone")

	saveID := uuidpkg.New().String()
	mustPutSave(t, h, alice, saveID, randomKey(t), saveBody(t, "0", "0", []byte("alice-save-before-publications")))
	before := mustGetSave(t, h, alice.DeviceToken, saveID, "")

	boxRequired := []string{"forms.regional@1", "species.gen5@1", "species.gen9@1", "wallpaper.aurora@1"}
	boxID := uuidpkg.New().String()
	boxBody := qualifiedBoxBody(t, boxID, "SharedTrainer", "AuroraBox", qualifiedBoxSlots(),
		qualifiedRefWire("wallpaper.aurora@1", "glimmer"), boxRequired)
	boxKey := boxID
	status, data := terminalPostKey(t, h, alice.DeviceToken, "/v1/terminal/boxes", boxBody, boxKey)
	terminalExpectCreated(t, "alice publishes qualified box", status, data)
	published := giftDecodeObject(t, data)
	if published["schema"] != "gen4-box-v2" {
		t.Errorf("box schema = %v, want gen4-box-v2", published["schema"])
	}
	assertQualifiedCaps(t, "box publication", published, "required_capabilities", boxRequired)
	assertQualifiedRefValue(t, "box publication wallpaper", published["wallpaper"], "wallpaper.aurora@1", "glimmer")

	// An exact retry replays the same publication; changed bytes
	// under the same id conflict.
	status, data = terminalPostKey(t, h, alice.DeviceToken, "/v1/terminal/boxes", boxBody, boxKey)
	terminalExpectCreated(t, "alice retries qualified box", status, data)
	changed := qualifiedBoxBody(t, boxID, "SharedTrainer", "ChangedBox", qualifiedBoxSlots(),
		qualifiedRefWire("wallpaper.aurora@1", "glimmer"), boxRequired)
	status, data = terminalPostKey(t, h, alice.DeviceToken, "/v1/terminal/boxes", changed, boxID)
	expectStatus(t, "same box id with changed bytes", status, http.StatusConflict, data)

	dressRequired := []string{"accessories.aurora@1", "backdrop.aurora@1", "species.gen5@1", "words.aurora@1"}
	dressID := uuidpkg.New().String()
	dressBody := qualifiedDressUpBody(t, dressID, "SharedTrainer", map[string]any{
		"species":          qualifiedRefWire("species.gen5@1", "494"),
		"form":             qualifiedRefWire("gen4", "0"),
		"shiny":            false,
		"gender":           "female",
		"pokemon_name":     "Aurora",
		"ot_name":          "OtAlice",
		"pokemon_position": map[string]any{"x": 10, "y": 20, "z": -5},
		"backdrop":         qualifiedRefWire("backdrop.aurora@1", "lagoon"),
		"accessories": []any{
			map[string]any{"asset_id": qualifiedRefWire("accessories.aurora@1", "ribbon-1"), "x": 1, "y": 2, "z": 3},
		},
		"message": map[string]any{
			"bank_id":    qualifiedRefWire("gen4", "2"),
			"message_id": qualifiedRefWire("gen4", "7"),
			"word_ids":   []any{qualifiedRefWire("words.aurora@1", "hello")},
		},
	}, dressRequired)
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/dress-up", dressBody)
	terminalExpectCreated(t, "alice publishes qualified dress-up", status, data)
	published = giftDecodeObject(t, data)
	if published["schema"] != "gen4-dress-up-v2" {
		t.Errorf("dress-up schema = %v, want gen4-dress-up-v2", published["schema"])
	}
	assertQualifiedCaps(t, "dress-up publication", published, "required_capabilities", dressRequired)

	// A second composition shares the Gen5 species number so the
	// qualified filter cursor is bound to the full canonical key.
	dress2ID := uuidpkg.New().String()
	dress2Body := qualifiedDressUpBody(t, dress2ID, "SharedTrainer", map[string]any{
		"species":          qualifiedRefWire("species.gen5@1", "494"),
		"form":             qualifiedRefWire("gen4", "0"),
		"shiny":            false,
		"gender":           "female",
		"pokemon_name":     "Second",
		"ot_name":          "OtAlice",
		"pokemon_position": map[string]any{"x": 1, "y": 1, "z": 0},
		"backdrop":         qualifiedRefWire("gen4", "0"),
		"accessories":      []any{},
		"message":          nil,
	}, []string{"species.gen5@1"})
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/dress-up", dress2Body)
	terminalExpectCreated(t, "alice publishes second dress-up", status, data)

	videoRequired := []string{"species.gen5@1", "species.gen9@1"}
	videoSim := []string{"sim.weather@1"}
	videoSpecies := []any{
		qualifiedRefWire("species.gen9@1", "494"),
		qualifiedRefWire("gen4", "25"),
		qualifiedRefWire("species.gen5@1", "494"),
	}
	wantVideoSpecies := [][2]string{{"gen4", "25"}, {"species.gen5@1", "494"}, {"species.gen9@1", "494"}}
	videoID := uuidpkg.New().String()
	replay := qualifiedReplayWire("qualified-main")
	videoBody := qualifiedVideoBody(t, videoID, "SharedTrainer", "colosseum", videoSpecies, videoRequired, videoSim, replay)
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/videos", videoBody)
	terminalExpectCreated(t, "alice publishes qualified video", status, data)
	published = giftDecodeObject(t, data)
	code := terminalVideoNumber(published)
	terminalAssertVideoNumber(t, "qualified video", code)
	if published["schema"] != "gen4-replay-v2" {
		t.Errorf("video schema = %v, want gen4-replay-v2", published["schema"])
	}
	assertQualifiedRefList(t, "video publication species", published["species"], wantVideoSpecies)
	assertQualifiedCaps(t, "video publication", published, "required_capabilities", videoRequired)
	assertQualifiedCaps(t, "video publication", published, "simulation_capabilities", videoSim)

	// A visible non-base reference outside the declared set and
	// a bare numeric identity are both refused, publishing nothing.
	missingID := uuidpkg.New().String()
	missingBody := qualifiedBoxBody(t, missingID, "SharedTrainer", "MissingBox", qualifiedBoxSlots(),
		qualifiedRefWire("wallpaper.aurora@1", "glimmer"), []string{"forms.regional@1", "species.gen5@1", "species.gen9@1"})
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/boxes", missingBody)
	expectStatus(t, "box missing a visible requirement", status, http.StatusBadRequest, data)
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/boxes/"+missingID)
	expectStatus(t, "refused box detail", status, http.StatusNotFound, data)

	bareObj := giftDecodeObject(t, boxBody)
	bareSlots := bareObj["slots"].([]any)
	bareSlots[0].(map[string]any)["species"] = 494
	bareObj["publication_id"] = uuidpkg.New().String()
	bareBody, err := json.Marshal(bareObj)
	if err != nil {
		t.Fatal(err)
	}
	status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/boxes", bareBody)
	expectStatus(t, "box with a bare species number", status, http.StatusBadRequest, data)

	// Headers carry the requirements and qualified projections;
	// display stays public regardless of the reader's own mods.
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/boxes?limit=20")
	expectStatus(t, "bob lists qualified boxes", status, http.StatusOK, data)
	entry := terminalFindEntry(terminalEntries(t, "qualified box list", data), boxID)
	if entry == nil {
		t.Fatalf("qualified box missing from list: %s", data)
	}
	assertQualifiedCaps(t, "box header", entry, "required_capabilities", boxRequired)
	assertQualifiedRefValue(t, "box header wallpaper", entry["wallpaper"], "wallpaper.aurora@1", "glimmer")
	if _, present := entry["simulation_capabilities"]; present {
		t.Errorf("box header carries simulation_capabilities: %v", entry)
	}

	gen5Key := url.QueryEscape("species.gen5@1:494")
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/dress-up?species="+gen5Key+"&limit=1")
	expectStatus(t, "filter dress-up by qualified species", status, http.StatusOK, data)
	page := giftDecodeObject(t, data)
	firstPage := terminalEntries(t, "qualified dress-up page", data)
	if len(firstPage) != 1 {
		t.Fatalf("qualified dress-up first page = %d entries, want 1", len(firstPage))
	}
	cursor, _ := page["next_after"].(string)
	if cursor == "" {
		t.Fatalf("qualified dress-up page carries no cursor: %s", data)
	}
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/dress-up?species="+url.QueryEscape("species.gen9@1:494")+"&limit=1&after="+url.QueryEscape(cursor))
	expectStatus(t, "cursor reused under another species key", status, http.StatusBadRequest, data)
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/dress-up?species="+gen5Key+"&limit=1&after="+url.QueryEscape(cursor))
	expectStatus(t, "qualified dress-up second page", status, http.StatusOK, data)
	secondPage := terminalEntries(t, "qualified dress-up second page", data)
	if len(secondPage) != 1 || terminalEntryID(secondPage[0]) == terminalEntryID(firstPage[0]) {
		t.Fatalf("qualified dress-up second page = %v, want the other composition", secondPage)
	}

	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/dress-up?species="+url.QueryEscape("species.gen9@1:494"))
	expectStatus(t, "filter dress-up by the other namespace", status, http.StatusOK, data)
	if entry := terminalFindEntry(terminalEntries(t, "other-namespace dress-up list", data), dressID); entry != nil {
		t.Errorf("Gen5 dress-up listed under the Gen9 species key: %v", entry)
	}
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/dress-up?backdrop="+url.QueryEscape("backdrop.aurora@1:lagoon"))
	expectStatus(t, "filter dress-up by qualified backdrop", status, http.StatusOK, data)
	entry = terminalFindEntry(terminalEntries(t, "qualified backdrop list", data), dressID)
	if entry == nil {
		t.Fatalf("qualified dress-up missing under its backdrop key: %s", data)
	}
	assertQualifiedCaps(t, "dress-up header", entry, "required_capabilities", dressRequired)
	assertQualifiedRefValue(t, "dress-up header backdrop", entry["backdrop"], "backdrop.aurora@1", "lagoon")
	assertQualifiedRefList(t, "dress-up header species", entry["species"], [][2]string{{"species.gen5@1", "494"}})
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/dress-up?species=494")
	expectStatus(t, "dress-up filter by bare number", status, http.StatusBadRequest, data)

	for _, key := range []string{"species.gen9@1:494", "gen4:25"} {
		status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/videos?species="+url.QueryEscape(key))
		expectStatus(t, "filter videos by "+key, status, http.StatusOK, data)
		entry = terminalFindEntry(terminalEntries(t, "qualified video list", data), videoID)
		if entry == nil {
			t.Fatalf("qualified video missing under species key %s: %s", key, data)
		}
	}
	assertQualifiedCaps(t, "video header", entry, "required_capabilities", videoRequired)
	assertQualifiedCaps(t, "video header", entry, "simulation_capabilities", videoSim)
	assertQualifiedRefList(t, "video header species", entry["species"], wantVideoSpecies)
	if engine, ok := entry["engine"].(map[string]any); !ok || engine["id"] != "synthetic-engine" || engine["version"] != "1" {
		t.Errorf("video header engine = %v, want the published engine", entry["engine"])
	}
	if entry["ruleset"] != "gen4-colosseum-single-free" {
		t.Errorf("video header ruleset = %v, want the published ruleset", entry["ruleset"])
	}
	if strings.Contains(string(data), "initial_state_base64") {
		t.Errorf("video list leaked replay payloads: %s", data)
	}
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/videos/top?scope=colosseum")
	expectStatus(t, "top qualified videos", status, http.StatusOK, data)
	entry = terminalFindEntry(terminalEntries(t, "top qualified videos", data), videoID)
	if entry == nil {
		t.Fatalf("qualified video missing from top list: %s", data)
	}
	assertQualifiedCaps(t, "top video header", entry, "simulation_capabilities", videoSim)
	assertQualifiedRefList(t, "top video species", entry["species"], wantVideoSpecies)
	if strings.Contains(string(data), "initial_state_base64") {
		t.Errorf("top video list leaked replay payloads: %s", data)
	}

	// Details round-trip the exact references and canonical order.
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/boxes/"+boxID)
	expectStatus(t, "bob reads qualified box", status, http.StatusOK, data)
	box := giftDecodeObject(t, data)
	if box["schema"] != "gen4-box-v2" {
		t.Errorf("box detail schema = %v, want gen4-box-v2", box["schema"])
	}
	slots, ok := box["slots"].([]any)
	if !ok || len(slots) != 30 {
		t.Fatalf("qualified box slots = %v, want thirty slots", box["slots"])
	}
	first, _ := slots[0].(map[string]any)
	assertQualifiedRefValue(t, "slot 0 species", first["species"], "species.gen5@1", "494")
	assertQualifiedRefValue(t, "slot 0 form", first["form"], "gen4", "0")
	second, _ := slots[1].(map[string]any)
	assertQualifiedRefValue(t, "slot 1 species", second["species"], "species.gen9@1", "494")
	assertQualifiedRefValue(t, "slot 1 form", second["form"], "forms.regional@1", "kantonian")
	if second["is_egg"] != true {
		t.Errorf("slot 1 = %v, want the published egg preserved", second)
	}
	assertAbsentFromBytes(t, "qualified box detail", data, alice.AccountID, alice.DeviceID)

	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/dress-up/"+dressID)
	expectStatus(t, "bob reads qualified dress-up", status, http.StatusOK, data)
	dress := giftDecodeObject(t, data)
	composition, _ := dress["composition"].(map[string]any)
	if composition == nil {
		t.Fatalf("qualified dress-up carries no composition: %s", data)
	}
	assertQualifiedRefValue(t, "composition species", composition["species"], "species.gen5@1", "494")
	assertQualifiedRefValue(t, "composition form", composition["form"], "gen4", "0")
	assertQualifiedRefValue(t, "composition backdrop", composition["backdrop"], "backdrop.aurora@1", "lagoon")
	accessories, _ := composition["accessories"].([]any)
	if len(accessories) != 1 {
		t.Fatalf("composition accessories = %v, want one entry", composition["accessories"])
	}
	assertQualifiedRefValue(t, "accessory asset_id", accessories[0].(map[string]any)["asset_id"], "accessories.aurora@1", "ribbon-1")
	message, _ := composition["message"].(map[string]any)
	if message == nil {
		t.Fatalf("composition message = %v, want the published message", composition["message"])
	}
	assertQualifiedRefValue(t, "message bank_id", message["bank_id"], "gen4", "2")
	assertQualifiedRefValue(t, "message message_id", message["message_id"], "gen4", "7")
	assertQualifiedRefList(t, "message word_ids", message["word_ids"], [][2]string{{"words.aurora@1", "hello"}})

	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/videos/"+code)
	expectStatus(t, "bob reads qualified video", status, http.StatusOK, data)
	video := giftDecodeObject(t, data)
	assertQualifiedRefList(t, "video detail species", video["species"], wantVideoSpecies)
	replayDetail, _ := video["replay"].(map[string]any)
	if replayDetail == nil || replayDetail["schema"] != "gen4-replay-v2" {
		t.Fatalf("video detail replay = %v, want the v2 replay envelope", video["replay"])
	}
	if replayDetail["initial_state_base64"] != replay["initial_state_base64"] || replayDetail["initial_state_sha256"] != replay["initial_state_sha256"] {
		t.Errorf("qualified replay initial state changed in transit: %v", replayDetail)
	}

	// Publication moved no durable save state.
	after := mustGetSave(t, h, alice.DeviceToken, saveID, "")
	if after.Revision != before.Revision || after.SHA256 != before.SHA256 || after.TradeSeq != before.TradeSeq {
		t.Errorf("save moved across publications: %+v -> %+v", before, after)
	}

	// The qualified records survive restart, owner deletion hides
	// only its target, and a publisher ban hides the rest.
	h = h.restartSvc(t)
	h.srv.setNow(clock.Now)
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/boxes/"+boxID)
	expectStatus(t, "qualified box after restart", status, http.StatusOK, data)
	assertQualifiedRefValue(t, "restarted box wallpaper", giftDecodeObject(t, data)["wallpaper"], "wallpaper.aurora@1", "glimmer")

	status, data = terminalDelete(t, h, alice.DeviceToken, "/v1/terminal/dress-up/"+dressID)
	terminalExpectOK(t, "alice deletes qualified dress-up", status, data)
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/dress-up/"+dressID)
	expectStatus(t, "deleted qualified dress-up detail", status, http.StatusNotFound, data)

	dirPath := h.dir
	h.stop()
	setModerationBanOffline(t, dirPath, alice.AccountID, "synthetic operator ban")
	h = startSvc(t, dirPath, nil)
	h.srv.setNow(clock.Now)
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/boxes/"+boxID)
	expectStatus(t, "banned publisher qualified box", status, http.StatusNotFound, data)
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/videos/"+code)
	expectStatus(t, "banned publisher qualified video", status, http.StatusNotFound, data)
	status, data = terminalGet(t, h, bob.DeviceToken, "/v1/terminal/boxes?limit=20")
	expectStatus(t, "qualified box list after ban", status, http.StatusOK, data)
	if entry := terminalFindEntry(terminalEntries(t, "qualified box list after ban", data), boxID); entry != nil {
		t.Errorf("banned publisher box still listed: %v", entry)
	}
}

func TestTerminalMalformedQueryEscapeRejected(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	acct := mustCreateAccount(t, h, "QueryViewer", "query-viewer-phone")
	// The malformed escape is set after construction because the
	// request constructor itself rejects it client-side.
	req, err := http.NewRequest(http.MethodGet, h.base+"/v1/terminal/videos", nil)
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range readHeaders(acct.DeviceToken) {
		req.Header.Set(key, value)
	}
	req.URL.RawQuery = "species=%zz"
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body: %s)", resp.StatusCode, data)
	}
	if code := errorBodyOf(t, data).Code; code != "invalid_request" {
		t.Fatalf("code = %q, want invalid_request (body: %s)", code, data)
	}
}
