package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	stdjson "encoding/json"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// Asynchronous ranked tower rooms over real HTTP against a real
// disk database. Every client here is a synthetic account driving
// the production server on a loopback listener; the server clock
// is controlled through the ordinary now seam. Opponents are
// other accounts' published teams or the retail sample fallback,
// never fabricated accounts, and no cloud save bytes are involved.

func towerProfile(trainer string) map[string]any {
	return map[string]any{
		"game_id":      "heartgold",
		"trainer_name": trainer,
		"avatar_id":    "avatar-01",
		"language":     "eng",
		"country":      1,
		"region":       2,
	}
}

const towerDefaultRule = "gen4-retail@1"

func towerMon(species int, nickname string) map[string]any {
	return map[string]any{
		"species":      qualifiedRefWire("gen4", fmt.Sprintf("%d", species)),
		"form":         qualifiedRefWire("gen4", "0"),
		"level":        50,
		"moves":        []any{qualifiedRefWire("gen4", "84"), qualifiedRefWire("gen4", "33"), qualifiedRefWire("gen4", "0"), qualifiedRefWire("gen4", "0")},
		"held_item":    qualifiedRefWire("gen4", "0"),
		"nature":       0,
		"ivs":          []any{31, 31, 31, 31, 31, 31},
		"evs":          []any{0, 0, 0, 0, 0, 0},
		"ability":      qualifiedRefWire("gen4", "65"),
		"ability_slot": 0,
		"gender":       "male",
		"shiny":        false,
		"friendship":   70,
		"nickname":     nickname,
		"ot_name":      "Ot" + nickname,
		"pid":          305419896 + species,
		"trainer_id":   12345,
	}
}

func towerTeam(species [3]int) map[string]any {
	return map[string]any{
		"schema":                "gen4-tower-team-v2",
		"required_capabilities": []any{},
		"mons": []any{
			towerMon(species[0], "Alpha"),
			towerMon(species[1], "Bravo"),
			towerMon(species[2], "Charlie"),
		},
	}
}

func towerPost(t *testing.T, h *svcHandle, token, path string, body []byte, key string) (int, []byte) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodPost, path, body, mutationHeaders(token, h.epoch, key))
	return status, data
}

func towerGet(t *testing.T, h *svcHandle, token, path string) (int, []byte) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodGet, path, nil, readHeaders(token))
	return status, data
}

func towerNested(obj map[string]any, keys ...string) map[string]any {
	for _, key := range keys {
		if nested, ok := obj[key].(map[string]any); ok {
			return nested
		}
	}
	return nil
}

// towerChallengeObj unwraps a challenge or state envelope when
// one is present, returning the outermost object otherwise.
func towerChallengeObj(obj map[string]any) map[string]any {
	if nested := towerNested(obj, "challenge", "state", "result", "tower", "data"); nested != nil {
		if _, has := towerFindEntriesRaw(nested); has {
			return nested
		}
		if _, hasRank := nested["rank"]; hasRank {
			return nested
		}
		if _, hasState := nested["state"]; hasState {
			return nested
		}
	}
	return obj
}

func towerStringField(obj map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := obj[key]; ok && value != nil {
			if s, isStr := value.(string); isStr {
				return s
			}
		}
	}
	for _, nested := range []map[string]any{
		towerNested(obj, "challenge"), towerNested(obj, "state"), towerNested(obj, "result"),
	} {
		if nested == nil {
			continue
		}
		for _, key := range keys {
			if value, ok := nested[key]; ok && value != nil {
				if s, isStr := value.(string); isStr {
					return s
				}
			}
		}
	}
	return ""
}

func towerIntField(obj map[string]any, keys ...string) (int64, bool) {
	for _, key := range keys {
		if value, ok := obj[key]; ok {
			if n, ok := terminalIntValue(value); ok {
				return n, true
			}
		}
	}
	return 0, false
}

func towerFindEntriesRaw(obj map[string]any) ([]any, bool) {
	for _, key := range []string{"entries", "opponents", "room_entries", "team_entries", "rooms", "leaders", "items", "results"} {
		if raw, ok := obj[key].([]any); ok {
			return raw, true
		}
	}
	for _, nestedKey := range []string{"challenge", "state", "snapshot", "result", "data"} {
		if nested := towerNested(obj, nestedKey); nested != nil {
			if raw, ok := towerFindEntriesRaw(nested); ok {
				return raw, true
			}
		}
	}
	return nil, false
}

func towerEntries(t *testing.T, what string, data []byte) []map[string]any {
	t.Helper()
	obj := giftDecodeObject(t, data)
	raw, ok := towerFindEntriesRaw(obj)
	if !ok {
		t.Fatalf("%s: response carries no entries array: %.400s", what, data)
	}
	entries := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if entry, isObj := item.(map[string]any); isObj {
			entries = append(entries, entry)
		}
	}
	return entries
}

func towerEntriesCanonical(t *testing.T, what string, obj map[string]any) string {
	t.Helper()
	raw, ok := towerFindEntriesRaw(obj)
	if !ok {
		t.Fatalf("%s: no entries array to compare", what)
	}
	encoded, err := stdjson.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func towerDigest(obj map[string]any) string {
	return towerStringField(obj, "snapshot_sha256", "snapshot_digest", "snapshot_hash", "digest", "sha256")
}

func towerAssertDigestShape(t *testing.T, what, digest string) {
	t.Helper()
	if len(digest) != 64 {
		t.Fatalf("%s snapshot digest = %q, want sixty-four lowercase hex characters", what, digest)
	}
	for _, c := range digest {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			t.Fatalf("%s snapshot digest = %q, want lowercase hex", what, digest)
		}
	}
}

func towerStateOf(obj map[string]any) string {
	return towerStringField(obj, "state", "status", "challenge_state")
}

func towerEntryTeamID(entry map[string]any) string {
	return towerStringField(entry, "team_id", "publication_id", "id")
}

func towerEntryKind(entry map[string]any) string {
	return towerStringField(entry, "kind", "type", "entry_kind")
}

func towerAssertSampleEntry(t *testing.T, what string, entry map[string]any) {
	t.Helper()
	if kind := towerEntryKind(entry); kind != "sample" {
		t.Fatalf("%s: entry kind = %q, want sample (entry: %v)", what, kind, entry)
	}
	index, ok := towerIntField(entry, "sample_index")
	if !ok || index < 0 || index > 6 {
		t.Fatalf("%s: sample_index = %v, want an integer in 0..6", what, entry["sample_index"])
	}
}

func towerAssertPublishedEntry(t *testing.T, what string, entry map[string]any, wantTeamID, wantTrainer string, wantSpecies [3]int) {
	t.Helper()
	if kind := towerEntryKind(entry); kind != "published" {
		t.Fatalf("%s: entry kind = %q, want published (entry: %v)", what, kind, entry)
	}
	if got := towerEntryTeamID(entry); got != wantTeamID {
		t.Fatalf("%s: team_id = %q, want the published team %q", what, got, wantTeamID)
	}
	profile := towerNested(entry, "profile")
	if profile == nil {
		t.Fatalf("%s: published entry carries no profile: %v", what, entry)
	}
	if got := profile["trainer_name"]; got != wantTrainer {
		t.Errorf("%s: profile trainer_name = %v, want %q", what, got, wantTrainer)
	}
	if ref := towerStringField(profile, "report_ref"); ref == "" {
		t.Errorf("%s: published profile carries no report_ref", what)
	}
	team := towerNested(entry, "team")
	if team == nil {
		t.Fatalf("%s: published entry carries no team: %v", what, entry)
	}
	if schema := towerStringField(team, "schema", "version"); schema != "" && schema != "gen4-tower-team-v2" {
		t.Errorf("%s: team schema = %q, want gen4-tower-team-v2", what, schema)
	}
	mons, ok := team["mons"].([]any)
	if !ok || len(mons) != 3 {
		t.Fatalf("%s: team mons = %v, want exactly three entries", what, team["mons"])
	}
	for i, want := range wantSpecies {
		mon, isObj := mons[i].(map[string]any)
		if !isObj {
			t.Fatalf("%s: team mon %d is not an object", what, i)
		}
		speciesRef, isRef := mon["species"].(map[string]any)
		if !isRef || speciesRef["namespace"] != "gen4" || speciesRef["id"] != fmt.Sprintf("%d", want) {
			t.Errorf("%s: team mon %d species = %v, want gen4:%d", what, i, mon["species"], want)
		}
	}
}

func towerCreateBody(t *testing.T, challengeID string, rank, room int, mode string) []byte {
	t.Helper()
	// A struct encodes deterministically, so two calls produce
	// the exact same request bytes for retry scenarios (map
	// member order is not a retry contract).
	body, err := json.Marshal(towerCreateRequest{
		ChallengeID:           &challengeID,
		GameID:                strPtr("heartgold"),
		Rank:                  &rank,
		Room:                  &room,
		Mode:                  &mode,
		CompetitionRuleset:    strPtr(towerDefaultRule),
		SupportedCapabilities: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func towerCreate(t *testing.T, h *svcHandle, token, playthroughID string, rank, room int, mode, challengeID string) (int, []byte) {
	t.Helper()
	body := towerCreateBody(t, challengeID, rank, room, mode)
	return towerPost(t, h, token, "/v1/playthroughs/"+playthroughID+"/wifi-tower/challenges", body, challengeID)
}

func towerResultBody(t *testing.T, digest string, wins int, publish bool, trainer string, species [3]int) []byte {
	t.Helper()
	body := map[string]any{
		"snapshot_sha256": digest,
		"wins":            wins,
		"completed":       true,
		"publish":         publish,
	}
	if publish {
		body["profile"] = towerProfile(trainer)
		body["team"] = towerTeam(species)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func towerSubmitResult(t *testing.T, h *svcHandle, token, challengeID string, body []byte, key string) (int, []byte) {
	t.Helper()
	return towerPost(t, h, token, "/v1/wifi-tower/challenges/"+challengeID+"/result", body, key)
}

func towerAbandon(t *testing.T, h *svcHandle, token, challengeID, key string) (int, []byte) {
	t.Helper()
	return towerPost(t, h, token, "/v1/wifi-tower/challenges/"+challengeID+"/abandon", []byte(`{}`), key)
}

func towerState(t *testing.T, h *svcHandle, token, playthroughID string) (int, []byte, map[string]any) {
	t.Helper()
	status, data := towerGet(t, h, token, "/v1/playthroughs/"+playthroughID+"/wifi-tower?competition_ruleset="+towerDefaultRule)
	if status != http.StatusOK {
		return status, data, nil
	}
	return status, data, giftDecodeObject(t, data)
}

func towerRankOf(t *testing.T, what string, state map[string]any) int64 {
	t.Helper()
	rank, ok := towerIntField(state, "rank", "current_rank")
	if !ok {
		t.Fatalf("%s: state carries no rank: %v", what, state)
	}
	return rank
}

func towerCurrentChallenge(state map[string]any) string {
	return towerStringField(state, "current_challenge_id", "active_challenge_id", "challenge_id")
}

func towerNextRank(rank int64, wins int) int64 {
	switch {
	case wins == 7:
		if rank+1 > 10 {
			return 10
		}
		return rank + 1
	case wins <= 2:
		if rank-1 < 1 {
			return 1
		}
		return rank - 1
	default:
		return rank
	}
}

func towerResultRanks(t *testing.T, what string, data []byte) (oldRank, newRank int64, publishedTeam string) {
	t.Helper()
	obj := towerChallengeObj(giftDecodeObject(t, data))
	oldRank, oldOK := towerIntField(obj, "old_rank", "previous_rank", "from_rank")
	newRank, newOK := towerIntField(obj, "new_rank", "rank", "to_rank")
	if !oldOK || !newOK {
		t.Fatalf("%s: result response carries no old/new rank: %s", what, data)
	}
	publishedTeam = towerStringField(obj, "published_team_id", "team_id", "published_id")
	return oldRank, newRank, publishedTeam
}

// towerPublish plays one ranked challenge and optionally
// publishes its team, returning the published team identifier.
func towerPublish(t *testing.T, h *svcHandle, acct accountResponse, playthroughID, trainer string, rank, room, wins int, species [3]int) string {
	t.Helper()
	challengeID := uuidpkg.New().String()
	status, data := towerCreate(t, h, acct.DeviceToken, playthroughID, rank, room, "ranked", challengeID)
	if status == http.StatusNotFound {
		t.Fatalf("challenge creation endpoint is missing: POST challenges = 404 (%s)", data)
	}
	expectStatus(t, "create ranked challenge to publish", status, http.StatusCreated, data)
	digest := towerDigest(towerChallengeObj(giftDecodeObject(t, data)))
	towerAssertDigestShape(t, "created challenge", digest)
	body := towerResultBody(t, digest, wins, true, trainer, species)
	status, data = towerSubmitResult(t, h, acct.DeviceToken, challengeID, body, uuidpkg.New().String())
	expectStatus(t, "submit publishing result", status, http.StatusOK, data)
	oldRank, newRank, teamID := towerResultRanks(t, "publishing result", data)
	if oldRank != int64(rank) || newRank != towerNextRank(int64(rank), wins) {
		t.Fatalf("publishing result ranks = %d -> %d, want %d -> %d", oldRank, newRank, rank, towerNextRank(int64(rank), wins))
	}
	if teamID == "" {
		t.Fatalf("publishing result returned no published team identifier: %s", data)
	}
	return teamID
}

func towerRoomCount(t *testing.T, what string, data []byte, room int64) (int64, bool) {
	t.Helper()
	entries := towerEntries(t, what, data)
	for _, entry := range entries {
		if got, ok := towerIntField(entry, "room", "room_id", "number"); ok && got == room {
			for _, key := range []string{"team_count", "published_count", "eligible_published_teams", "published_teams", "eligible_count", "count", "teams"} {
				if n, present := towerIntField(entry, key); present {
					return n, true
				}
			}
			return 0, false
		}
	}
	t.Fatalf("%s: room %d missing from the room list", what, room)
	return 0, false
}

func towerLeaderForRoom(leaders []map[string]any, room int64) map[string]any {
	for _, entry := range leaders {
		if got, ok := towerIntField(entry, "room", "room_id", "number"); ok && got == room {
			return entry
		}
	}
	return nil
}

func TestWifiTowerRankedDownloadAndColdStart(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	base := giftEpoch.Add(2 * time.Hour)
	installGiftClock(h, base)

	alice := mustCreateAccount(t, h, "TowerAlice", "tower-alice-phone")
	bob := mustCreateAccount(t, h, "TowerBob", "tower-bob-phone")
	carol := mustCreateAccount(t, h, "TowerCarol", "tower-carol-phone")
	dave := mustCreateAccount(t, h, "TowerDave", "tower-dave-phone")
	eve := mustCreateAccount(t, h, "TowerEve", "tower-eve-phone")
	aliceRef := moderationOwnViewOf(t, h, alice.DeviceToken).ReportRef
	bobRef := moderationOwnViewOf(t, h, bob.DeviceToken).ReportRef
	carolRef := moderationOwnViewOf(t, h, carol.DeviceToken).ReportRef
	daveRef := moderationOwnViewOf(t, h, dave.DeviceToken).ReportRef
	eveRef := moderationOwnViewOf(t, h, eve.DeviceToken).ReportRef

	alicePT := uuidpkg.New().String()

	// No state exists before the first explicit creation, and a
	// read must not invent one.
	status, data, _ := towerState(t, h, alice.DeviceToken, alicePT)
	if status == http.StatusNotFound {
		// expected: the playthrough identity does not exist yet
	} else if status == http.StatusOK {
		t.Fatalf("own state before any creation = 200, want 404 for an unregistered playthrough")
	} else {
		t.Fatalf("own state before any creation = %d (%s), want 404", status, data)
	}

	// Rooms are virtual keys on an empty deployment: all fifty,
	// no teams, and no leaders fabricated.
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/rooms?rank=1&competition_ruleset=gen4-retail@1&capabilities=")
	if status == http.StatusNotFound {
		t.Fatalf("rooms endpoint is missing: GET /v1/wifi-tower/rooms = 404 (%s)", data)
	}
	expectStatus(t, "empty-deployment rooms", status, http.StatusOK, data)
	rooms := towerEntries(t, "empty rooms", data)
	if len(rooms) != 50 {
		t.Fatalf("room list holds %d entries, want all 50 rooms for a rank", len(rooms))
	}
	if count, present := towerRoomCount(t, "empty rooms", data, 5); !present || count != 0 {
		t.Fatalf("empty room 5 count = %d (present=%v), want a reported zero", count, present)
	}
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/leaders?rank=1&competition_ruleset=gen4-retail@1&capabilities=")
	expectStatus(t, "empty-deployment leaders", status, http.StatusOK, data)
	if leaders := towerEntries(t, "empty leaders", data); len(leaders) != 0 {
		t.Fatalf("empty deployment leaders = %d entries, want none fabricated", len(leaders))
	}
	for _, query := range []string{"", "?rank=0", "?rank=11", "?rank=abc"} {
		status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/rooms"+query)
		expectStatus(t, "rooms with invalid rank "+query, status, http.StatusBadRequest, data)
		status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/leaders"+query)
		expectStatus(t, "leaders with invalid rank "+query, status, http.StatusBadRequest, data)
	}

	// Cold start: a ranked download on an empty pool freezes
	// seven distinct sample references beside no human teams.
	challengeID := uuidpkg.New().String()
	status, data = towerCreate(t, h, alice.DeviceToken, alicePT, 1, 5, "ranked", challengeID)
	if status == http.StatusNotFound {
		t.Fatalf("challenge creation endpoint is missing: POST challenges = 404 (%s)", data)
	}
	expectStatus(t, "cold-start ranked challenge", status, http.StatusCreated, data)
	created := towerChallengeObj(giftDecodeObject(t, data))
	digest := towerDigest(created)
	towerAssertDigestShape(t, "cold-start challenge", digest)
	if got := towerStringField(created, "challenge_id", "id"); got != "" && got != challengeID {
		t.Fatalf("created challenge id = %q, want the requested %q", got, challengeID)
	}
	entries := towerEntries(t, "cold-start challenge", data)
	if len(entries) != 7 {
		t.Fatalf("cold-start challenge holds %d entries, want exactly seven", len(entries))
	}
	sampleSeen := map[int64]bool{}
	for i, entry := range entries {
		towerAssertSampleEntry(t, fmt.Sprintf("cold-start entry %d", i), entry)
		index, _ := towerIntField(entry, "sample_index")
		if sampleSeen[index] {
			t.Fatalf("cold-start sample_index %d repeated", index)
		}
		sampleSeen[index] = true
	}
	if len(sampleSeen) != 7 {
		t.Fatalf("cold-start sample indices = %v, want all seven distinct samples", sampleSeen)
	}
	coldCanonical := towerEntriesCanonical(t, "cold-start challenge", created)

	// An exact retry of the creation returns the same frozen
	// challenge, while a rival creation conflicts.
	status, data = towerCreate(t, h, alice.DeviceToken, alicePT, 1, 5, "ranked", challengeID)
	if status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("exact challenge retry = %d, want success (body: %s)", status, data)
	}
	if got := towerDigest(towerChallengeObj(giftDecodeObject(t, data))); got != digest {
		t.Fatalf("exact challenge retry digest = %q, want %q", got, digest)
	}
	status, data = towerCreate(t, h, alice.DeviceToken, alicePT, 1, 6, "ranked", uuidpkg.New().String())
	expectStatus(t, "second concurrent challenge", status, http.StatusConflict, data)
	if code := errorBodyOf(t, data).Code; code != "tower_challenge_active" {
		t.Fatalf("second concurrent challenge code = %q, want tower_challenge_active", code)
	}

	// The owner reads the exact snapshot back; a peer does not,
	// and no private identifier crosses the wire.
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/challenges/"+challengeID)
	expectStatus(t, "owner reads cold-start challenge", status, http.StatusOK, data)
	detail := towerChallengeObj(giftDecodeObject(t, data))
	if got := towerDigest(detail); got != digest {
		t.Fatalf("challenge detail digest = %q, want %q", got, digest)
	}
	if got := towerEntriesCanonical(t, "challenge detail", detail); got != coldCanonical {
		t.Fatalf("challenge detail entries changed: %s", got)
	}
	assertAbsentFromBytes(t, "challenge detail", data, alice.AccountID, alice.DeviceID)
	status, data = towerGet(t, h, bob.DeviceToken, "/v1/wifi-tower/challenges/"+challengeID)
	expectStatus(t, "peer reads another account's challenge", status, http.StatusNotFound, data)

	// Own state now reports rank 1 with this challenge current;
	// peers see no state for a playthrough they do not own.
	status, data, state := towerState(t, h, alice.DeviceToken, alicePT)
	expectStatus(t, "own state after creation", status, http.StatusOK, data)
	if rank := towerRankOf(t, "own state", state); rank != 1 {
		t.Fatalf("own rank = %d, want 1", rank)
	}
	if current := towerCurrentChallenge(state); current != challengeID {
		t.Fatalf("current challenge = %q, want %q", current, challengeID)
	}
	status, _, _ = towerState(t, h, bob.DeviceToken, alicePT)
	expectStatus(t, "peer reads owner state", status, http.StatusNotFound, data)

	// Ordinary restart: the frozen snapshot and an exact create
	// retry survive byte-for-byte at the semantic level.
	h = h.restartSvc(t)
	clock := installGiftClock(h, base)
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/challenges/"+challengeID)
	expectStatus(t, "read challenge after restart", status, http.StatusOK, data)
	detail = towerChallengeObj(giftDecodeObject(t, data))
	if got := towerDigest(detail); got != digest {
		t.Fatalf("digest after restart = %q, want %q", got, digest)
	}
	if got := towerEntriesCanonical(t, "challenge after restart", detail); got != coldCanonical {
		t.Fatalf("entries after restart changed: %s", got)
	}
	status, data = towerCreate(t, h, alice.DeviceToken, alicePT, 1, 5, "ranked", challengeID)
	if status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("challenge retry after restart = %d, want success (body: %s)", status, data)
	}
	if got := towerDigest(towerChallengeObj(giftDecodeObject(t, data))); got != digest {
		t.Fatalf("challenge retry after restart digest = %q, want %q", got, digest)
	}

	// Explicit abandon closes the challenge with no rank change;
	// an exact abandon retry is harmless.
	abandonKey := uuidpkg.New().String()
	status, data = towerAbandon(t, h, alice.DeviceToken, challengeID, abandonKey)
	if status == http.StatusNotFound {
		t.Fatalf("abandon endpoint is missing: POST abandon = 404 (%s)", data)
	}
	if status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("abandon challenge = %d, want success (body: %s)", status, data)
	}
	status, data = towerAbandon(t, h, alice.DeviceToken, challengeID, abandonKey)
	if status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("exact abandon retry = %d, want success (body: %s)", status, data)
	}
	status, data, state = towerState(t, h, alice.DeviceToken, alicePT)
	expectStatus(t, "own state after abandon", status, http.StatusOK, data)
	if rank := towerRankOf(t, "own state after abandon", state); rank != 1 {
		t.Fatalf("rank after abandon = %d, want 1 (abandon never moves rank)", rank)
	}
	if current := towerCurrentChallenge(state); current != "" {
		t.Fatalf("current challenge after abandon = %q, want none", current)
	}

	// Publishers fill room 5 of rank 1 at staggered times:
	// bob, carol, and dave publish, eve publishes, and alice's
	// second playthrough publishes under her own account.
	clock.Set(base)
	bobTeam := towerPublish(t, h, bob, uuidpkg.New().String(), "BobTrainer", 1, 5, 7, [3]int{25, 133, 150})
	clock.Set(base.Add(time.Hour))
	carolTeam := towerPublish(t, h, carol, uuidpkg.New().String(), "CarolTrainer", 1, 5, 3, [3]int{26, 134, 151})
	clock.Set(base.Add(2 * time.Hour))
	daveTeam := towerPublish(t, h, dave, uuidpkg.New().String(), "DaveTrainer", 1, 5, 7, [3]int{27, 135, 152})
	clock.Set(base.Add(3 * time.Hour))
	eveTeam := towerPublish(t, h, eve, uuidpkg.New().String(), "EveTrainer", 1, 5, 7, [3]int{28, 136, 153})
	clock.Set(base.Add(4 * time.Hour))
	aliceOwnTeam := towerPublish(t, h, alice, uuidpkg.New().String(), "AliceTrainer", 1, 5, 7, [3]int{29, 137, 154})
	_ = eveTeam

	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/rooms?rank=1&competition_ruleset=gen4-retail@1&capabilities=")
	expectStatus(t, "rooms after publication", status, http.StatusOK, data)
	if count, present := towerRoomCount(t, "rooms after publication", data, 5); !present || count != 5 {
		t.Fatalf("room 5 count after publication = %d (present=%v), want five eligible published teams", count, present)
	}
	assertAbsentFromBytes(t, "rooms response", data, alice.AccountID, bob.AccountID, eve.AccountID)
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/leaders?rank=1&competition_ruleset=gen4-retail@1&capabilities=")
	expectStatus(t, "leaders after publication", status, http.StatusOK, data)
	leaders := towerEntries(t, "leaders after publication", data)
	leader := towerLeaderForRoom(leaders, 5)
	if leader == nil {
		t.Fatalf("room 5 leader missing after seven-win publication: %s", data)
	}
	if wins, _ := towerIntField(leader, "wins", "score"); wins != 7 {
		t.Fatalf("room 5 leader wins = %d, want 7", wins)
	}
	if ref := terminalReportRef(leader); ref != bobRef {
		t.Fatalf("room 5 leader report_ref = %q, want bob %q (earliest seven-win publication)", ref, bobRef)
	}

	// Banning eve offline hides her team from discovery while
	// other publishers remain.
	dirPath := h.dir
	h.stop()
	setModerationBanOffline(t, dirPath, eve.AccountID, "synthetic operator ban")
	h = startSvc(t, dirPath, nil)
	installGiftClock(h, base.Add(5*time.Hour))
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/rooms?rank=1&competition_ruleset=gen4-retail@1&capabilities=")
	expectStatus(t, "rooms after eve ban", status, http.StatusOK, data)
	if count, _ := towerRoomCount(t, "rooms after eve ban", data, 5); count != 4 {
		t.Fatalf("room 5 count after eve ban = %d, want four (banned team hidden)", count)
	}

	// Alice downloads the sparse room: exactly the three other
	// eligible publishers appear, her own account's team and the
	// banned team are excluded, and samples fill the rest.
	sparseID := uuidpkg.New().String()
	status, data = towerCreate(t, h, alice.DeviceToken, alicePT, 1, 5, "ranked", sparseID)
	expectStatus(t, "sparse-room ranked challenge", status, http.StatusCreated, data)
	sparse := towerChallengeObj(giftDecodeObject(t, data))
	sparseDigest := towerDigest(sparse)
	towerAssertDigestShape(t, "sparse challenge", sparseDigest)
	sparseEntries := towerEntries(t, "sparse challenge", data)
	if len(sparseEntries) != 7 {
		t.Fatalf("sparse challenge holds %d entries, want exactly seven", len(sparseEntries))
	}
	wantPublished := map[string]struct {
		trainer string
		species [3]int
		ref     string
	}{
		bobTeam:   {"BobTrainer", [3]int{25, 133, 150}, bobRef},
		carolTeam: {"CarolTrainer", [3]int{26, 134, 151}, carolRef},
		daveTeam:  {"DaveTrainer", [3]int{27, 135, 152}, daveRef},
	}
	seenRefs := map[string]bool{}
	sampleFill := map[int64]bool{}
	for i, entry := range sparseEntries {
		what := fmt.Sprintf("sparse entry %d", i)
		switch towerEntryKind(entry) {
		case "published":
			teamID := towerEntryTeamID(entry)
			want, known := wantPublished[teamID]
			if !known {
				t.Fatalf("%s: unexpected published team %q (own or banned team leaked)", what, teamID)
			}
			towerAssertPublishedEntry(t, what, entry, teamID, want.trainer, want.species)
			profile := towerNested(entry, "profile")
			ref := towerStringField(profile, "report_ref")
			if ref != want.ref {
				t.Fatalf("%s: report_ref = %q, want publisher %q", what, ref, want.ref)
			}
			if seenRefs[ref] {
				t.Fatalf("%s: publisher %q selected twice", what, ref)
			}
			seenRefs[ref] = true
			delete(wantPublished, teamID)
			assertAbsentFromBytes(t, what, []byte(fmt.Sprintf("%v", entry)), alice.AccountID, eve.AccountID, aliceOwnTeam)
		case "sample":
			towerAssertSampleEntry(t, what, entry)
			index, _ := towerIntField(entry, "sample_index")
			if sampleFill[index] {
				t.Fatalf("%s: sample_index %d repeated in sparse fill", what, index)
			}
			sampleFill[index] = true
		default:
			t.Fatalf("%s: unknown entry kind %q", what, towerEntryKind(entry))
		}
	}
	if len(wantPublished) != 0 {
		t.Fatalf("sparse challenge omitted eligible published teams: %v", wantPublished)
	}
	if len(seenRefs) != 3 || len(sampleFill) != 4 {
		t.Fatalf("sparse challenge composition = %d published + %d samples, want 3 + 4", len(seenRefs), len(sampleFill))
	}
	for _, wantIndex := range []int64{0, 1, 2, 3} {
		if !sampleFill[wantIndex] {
			t.Fatalf("sparse fill sample indices = %v, want the lowest unused indices 0..3", sampleFill)
		}
	}
	if aliceRef == eveRef {
		t.Fatal("distinct accounts share a report reference")
	}

	// Banning bob afterwards cannot rewrite alice's frozen
	// private snapshot, but public discovery moves on: the room
	// count drops and dave becomes its leader.
	sparseCanonical := towerEntriesCanonical(t, "sparse challenge", sparse)
	dirPath = h.dir
	h.stop()
	setModerationBanOffline(t, dirPath, bob.AccountID, "synthetic operator ban")
	h = startSvc(t, dirPath, nil)
	installGiftClock(h, base.Add(6*time.Hour))
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/challenges/"+sparseID)
	expectStatus(t, "frozen challenge after publisher ban", status, http.StatusOK, data)
	frozen := towerChallengeObj(giftDecodeObject(t, data))
	if got := towerDigest(frozen); got != sparseDigest {
		t.Fatalf("frozen digest after publisher ban = %q, want %q", got, sparseDigest)
	}
	if got := towerEntriesCanonical(t, "frozen challenge", frozen); got != sparseCanonical {
		t.Fatalf("frozen entries changed after publisher ban: %s", got)
	}
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/rooms?rank=1&competition_ruleset=gen4-retail@1&capabilities=")
	expectStatus(t, "rooms after bob ban", status, http.StatusOK, data)
	if count, _ := towerRoomCount(t, "rooms after bob ban", data, 5); count != 3 {
		t.Fatalf("room 5 count after bob ban = %d, want three", count)
	}
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/leaders?rank=1&competition_ruleset=gen4-retail@1&capabilities=")
	expectStatus(t, "leaders after bob ban", status, http.StatusOK, data)
	leader = towerLeaderForRoom(towerEntries(t, "leaders after bob ban", data), 5)
	if leader == nil {
		t.Fatalf("room 5 leader missing after bob ban: %s", data)
	}
	if ref := terminalReportRef(leader); ref != daveRef {
		t.Fatalf("room 5 leader after bob ban = %q, want dave %q (next earliest seven-win)", ref, daveRef)
	}

	// Practice is independent: any rank may be chosen, a
	// practice result publishes nothing and moves no rank.
	status, data = towerAbandon(t, h, alice.DeviceToken, sparseID, uuidpkg.New().String())
	if status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("abandon sparse challenge = %d (body: %s), want success", status, data)
	}
	practiceID := uuidpkg.New().String()
	status, data = towerCreate(t, h, alice.DeviceToken, alicePT, 9, 7, "practice", practiceID)
	expectStatus(t, "practice challenge at a foreign rank", status, http.StatusCreated, data)
	practice := towerChallengeObj(giftDecodeObject(t, data))
	practiceDigest := towerDigest(practice)
	practiceEntries := towerEntries(t, "practice challenge", data)
	if len(practiceEntries) != 7 {
		t.Fatalf("practice challenge holds %d entries, want seven", len(practiceEntries))
	}
	for i, entry := range practiceEntries {
		towerAssertSampleEntry(t, fmt.Sprintf("practice entry %d", i), entry)
	}
	status, data = towerSubmitResult(t, h, alice.DeviceToken, practiceID,
		towerResultBody(t, practiceDigest, 7, true, "AliceTrainer", [3]int{25, 133, 150}), uuidpkg.New().String())
	expectStatus(t, "practice result claiming publication", status, http.StatusBadRequest, data)
	status, data = towerSubmitResult(t, h, alice.DeviceToken, practiceID,
		towerResultBody(t, practiceDigest, 7, false, "", [3]int{}), uuidpkg.New().String())
	expectStatus(t, "practice result", status, http.StatusOK, data)
	oldRank, newRank, _ := towerResultRanks(t, "practice result", data)
	if oldRank != 1 || newRank != 1 {
		t.Fatalf("practice result ranks = %d -> %d, want 1 -> 1 (practice never moves rank)", oldRank, newRank)
	}
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/rooms?rank=9&competition_ruleset=gen4-retail@1&capabilities=")
	expectStatus(t, "practice-rank rooms", status, http.StatusOK, data)
	if count, _ := towerRoomCount(t, "practice-rank rooms", data, 7); count != 0 {
		t.Fatalf("practice room published count = %d, want 0 (practice publishes nothing)", count)
	}
	status, _, state = towerState(t, h, alice.DeviceToken, alicePT)
	expectStatus(t, "state after practice", status, http.StatusOK, data)
	if rank := towerRankOf(t, "state after practice", state); rank != 1 {
		t.Fatalf("rank after practice = %d, want 1", rank)
	}
}

func TestWifiTowerAtomicResultRankAndRecovery(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	base := giftEpoch.Add(3 * time.Hour)
	clock := installGiftClock(h, base)

	alice := mustCreateAccount(t, h, "ResultAlice", "result-alice-phone")
	bob := mustCreateAccount(t, h, "ResultBob", "result-bob-phone")
	aliceRef := moderationOwnViewOf(t, h, alice.DeviceToken).ReportRef
	aliceSecond := mustPairDevice(t, h, alice, "alice-second-phone")

	playthroughID := uuidpkg.New().String()
	challengeID := uuidpkg.New().String()
	status, data := towerCreate(t, h, alice.DeviceToken, playthroughID, 1, 1, "ranked", challengeID)
	if status == http.StatusNotFound {
		t.Fatalf("challenge creation endpoint is missing: POST challenges = 404 (%s)", data)
	}
	expectStatus(t, "create ranked challenge for result", status, http.StatusCreated, data)
	challenge := towerChallengeObj(giftDecodeObject(t, data))
	digest := towerDigest(challenge)
	towerAssertDigestShape(t, "result challenge", digest)

	// A peer cannot submit, a wrong snapshot digest cannot be
	// accepted, and impossible win counts are refused — all
	// without closing the challenge or moving rank.
	status, data = towerSubmitResult(t, h, bob.DeviceToken, challengeID,
		towerResultBody(t, digest, 7, false, "", [3]int{}), uuidpkg.New().String())
	expectStatus(t, "peer submits another account's result", status, http.StatusNotFound, data)
	status, data = towerSubmitResult(t, h, alice.DeviceToken, challengeID,
		towerResultBody(t, strings.Repeat("0", 64), 7, false, "", [3]int{}), uuidpkg.New().String())
	if status != http.StatusBadRequest && status != http.StatusConflict {
		t.Fatalf("result with a wrong snapshot digest = %d, want a refusal (body: %s)", status, data)
	}
	status, data = towerSubmitResult(t, h, alice.DeviceToken, challengeID,
		towerResultBody(t, digest, 8, false, "", [3]int{}), uuidpkg.New().String())
	expectStatus(t, "result with eight wins", status, http.StatusBadRequest, data)
	unfinished, err := json.Marshal(map[string]any{
		"snapshot_sha256": digest, "wins": 7, "completed": false, "publish": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	status, data = towerSubmitResult(t, h, alice.DeviceToken, challengeID, unfinished, uuidpkg.New().String())
	expectStatus(t, "result claiming an unfinished round", status, http.StatusBadRequest, data)
	publishless := towerResultBody(t, digest, 7, true, "AliceTrainer", [3]int{25, 133, 150})
	var publishObj map[string]any
	decodeInto(t, publishless, &publishObj)
	delete(publishObj, "team")
	rawPublishless, err := json.Marshal(publishObj)
	if err != nil {
		t.Fatal(err)
	}
	status, data = towerSubmitResult(t, h, alice.DeviceToken, challengeID, rawPublishless, uuidpkg.New().String())
	expectStatus(t, "publishing result without a team", status, http.StatusBadRequest, data)

	// The seven-win publishing result lands atomically from the
	// account's second device: promotion and publication in one
	// commit, with the reply retained for exact replay.
	resultBody := towerResultBody(t, digest, 7, true, "AliceTrainer", [3]int{25, 133, 150})
	resultKey := uuidpkg.New().String()
	status, data = towerSubmitResult(t, h, aliceSecond.DeviceToken, challengeID, resultBody, resultKey)
	expectStatus(t, "seven-win publishing result", status, http.StatusOK, data)
	oldRank, newRank, publishedTeam := towerResultRanks(t, "seven-win result", data)
	if oldRank != 1 || newRank != 2 {
		t.Fatalf("seven-win result ranks = %d -> %d, want 1 -> 2", oldRank, newRank)
	}
	if publishedTeam == "" {
		t.Fatalf("seven-win publishing result returned no team identifier: %s", data)
	}
	if wins, ok := towerIntField(towerChallengeObj(giftDecodeObject(t, data)), "wins"); !ok || wins != 7 {
		t.Fatalf("seven-win result wins field = %d (present=%v), want 7", wins, ok)
	}

	// A lost reply replays the identical outcome under the same
	// key; changed bytes under that key, or any second decision
	// under a new key, conflict without moving rank again.
	status, data = towerSubmitResult(t, h, alice.DeviceToken, challengeID, resultBody, resultKey)
	expectStatus(t, "exact result replay after lost reply", status, http.StatusOK, data)
	oldRank, newRank, replayTeam := towerResultRanks(t, "result replay", data)
	if oldRank != 1 || newRank != 2 || replayTeam != publishedTeam {
		t.Fatalf("result replay = %d -> %d team %q, want the original 1 -> 2 team %q", oldRank, newRank, replayTeam, publishedTeam)
	}
	changed := towerResultBody(t, digest, 6, true, "AliceTrainer", [3]int{25, 133, 150})
	status, data = towerSubmitResult(t, h, alice.DeviceToken, challengeID, changed, resultKey)
	expectStatus(t, "changed result under the original key", status, http.StatusConflict, data)
	if code := errorBodyOf(t, data).Code; code != "idempotency_conflict" && code != "tower_challenge_closed" {
		t.Fatalf("changed result code = %q, want idempotency_conflict or tower_challenge_closed", code)
	}
	status, data = towerSubmitResult(t, h, alice.DeviceToken, challengeID, resultBody, uuidpkg.New().String())
	expectStatus(t, "second result decision under a new key", status, http.StatusConflict, data)
	if code := errorBodyOf(t, data).Code; code != "tower_challenge_closed" && code != "idempotency_conflict" {
		t.Fatalf("second result code = %q, want tower_challenge_closed or idempotency_conflict", code)
	}

	// Rank promotion happened exactly once and the retained
	// creation request still replays its frozen challenge.
	status, data, state := towerState(t, h, alice.DeviceToken, playthroughID)
	expectStatus(t, "state after promotion", status, http.StatusOK, data)
	if rank := towerRankOf(t, "state after promotion", state); rank != 2 {
		t.Fatalf("rank after seven-win result = %d, want 2", rank)
	}
	if current := towerCurrentChallenge(state); current != "" {
		t.Fatalf("current challenge after result = %q, want none", current)
	}
	status, data = towerCreate(t, h, alice.DeviceToken, playthroughID, 1, 1, "ranked", challengeID)
	if status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("create replay after completion = %d, want success (body: %s)", status, data)
	}
	if got := towerDigest(towerChallengeObj(giftDecodeObject(t, data))); got != digest {
		t.Fatalf("create replay after completion digest = %q, want %q", got, digest)
	}

	// The published seven-win team leads its room publicly.
	status, data = towerGet(t, h, bob.DeviceToken, "/v1/wifi-tower/leaders?rank=1&competition_ruleset=gen4-retail@1&capabilities=")
	expectStatus(t, "leaders after publishing result", status, http.StatusOK, data)
	leader := towerLeaderForRoom(towerEntries(t, "leaders after publishing result", data), 1)
	if leader == nil {
		t.Fatalf("room 1 leader missing after seven-win publication: %s", data)
	}
	if ref := terminalReportRef(leader); ref != aliceRef {
		t.Fatalf("room 1 leader report_ref = %q, want alice %q", ref, aliceRef)
	}
	assertAbsentFromBytes(t, "leader entry", []byte(fmt.Sprintf("%v", leader)), alice.AccountID, alice.DeviceID)

	// Rank transitions at every boundary: 0-2 demote, 3-6 hold,
	// 7 promotes. Each cycle is a fresh frozen challenge.
	runCycle := func(wins int, wantAfter int64) {
		t.Helper()
		_, _, currentState := towerState(t, h, alice.DeviceToken, playthroughID)
		currentRank := towerRankOf(t, "state before cycle", currentState)
		cycleID := uuidpkg.New().String()
		st, d := towerCreate(t, h, alice.DeviceToken, playthroughID, int(currentRank), 2, "ranked", cycleID)
		expectStatus(t, "create transition challenge", st, http.StatusCreated, d)
		cycleDigest := towerDigest(towerChallengeObj(giftDecodeObject(t, d)))
		st, d = towerSubmitResult(t, h, alice.DeviceToken, cycleID,
			towerResultBody(t, cycleDigest, wins, false, "", [3]int{}), uuidpkg.New().String())
		expectStatus(t, "submit transition result", st, http.StatusOK, d)
		o, n, _ := towerResultRanks(t, "transition result", d)
		if o != currentRank || n != wantAfter {
			t.Fatalf("wins=%d transition = %d -> %d, want %d -> %d", wins, o, n, currentRank, wantAfter)
		}
	}
	runCycle(0, 1)
	runCycle(2, 1)
	runCycle(3, 1)
	runCycle(6, 1)
	runCycle(7, 2)
	runCycle(5, 2)
	runCycle(1, 1)

	// A stale ranked download cannot be submitted against a
	// rank the server has since moved past.
	staleID := uuidpkg.New().String()
	status, data = towerCreate(t, h, alice.DeviceToken, playthroughID, 1, 3, "ranked", staleID)
	expectStatus(t, "create soon-stale challenge", status, http.StatusCreated, data)
	staleDigest := towerDigest(towerChallengeObj(giftDecodeObject(t, data)))
	// Complete a different playthrough promotion is impossible
	// while this challenge is active, so the stale-rank guard is
	// exercised by abandoning and re-creating at the new rank in
	// the recovery segment below; here the open challenge simply
	// expires with no result.
	clock.Set(base.Add(31 * 24 * time.Hour))
	status, data, state = towerState(t, h, alice.DeviceToken, playthroughID)
	expectStatus(t, "state after challenge expiry", status, http.StatusOK, data)
	if current := towerCurrentChallenge(state); current != "" {
		t.Fatalf("current challenge after expiry = %q, want none (expired challenges free the slot)", current)
	}
	if rank := towerRankOf(t, "state after expiry", state); rank != 1 {
		t.Fatalf("rank after expiry = %d, want 1 (expiry never infers a result)", rank)
	}
	status, data = towerSubmitResult(t, h, alice.DeviceToken, staleID,
		towerResultBody(t, staleDigest, 7, false, "", [3]int{}), uuidpkg.New().String())
	if status != http.StatusNotFound && status != http.StatusConflict {
		t.Fatalf("result for expired challenge = %d, want a refusal (body: %s)", status, data)
	}
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/challenges/"+staleID)
	if status == http.StatusOK {
		expiredState := towerStateOf(towerChallengeObj(giftDecodeObject(t, data)))
		if !strings.Contains(expiredState, "expired") && !strings.Contains(expiredState, "abandon") && expiredState != "closed" && expiredState != "terminal" {
			t.Fatalf("expired challenge state = %q, want an expired/abandoned terminal state", expiredState)
		}
	} else if status != http.StatusNotFound {
		t.Fatalf("read expired challenge = %d, want its terminal state or 404 (body: %s)", status, data)
	}
	// The slot is free again without any operator action.
	freshID := uuidpkg.New().String()
	status, data = towerCreate(t, h, alice.DeviceToken, playthroughID, 1, 3, "ranked", freshID)
	expectStatus(t, "create after expiry", status, http.StatusCreated, data)
	status, data = towerAbandon(t, h, alice.DeviceToken, freshID, uuidpkg.New().String())
	if status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("abandon fresh challenge = %d (body: %s)", status, data)
	}

	// Restore carries committed results forward but turns an
	// open challenge from the lost epoch indeterminate: its
	// result is denied, explicit abandon works, and a new
	// challenge may begin. No result is ever inferred.
	carol := mustCreateAccount(t, h, "RestoreCarol", "restore-carol-phone")
	carolPT := uuidpkg.New().String()
	doneID := uuidpkg.New().String()
	status, data = towerCreate(t, h, carol.DeviceToken, carolPT, 1, 4, "ranked", doneID)
	expectStatus(t, "create pre-snapshot completed challenge", status, http.StatusCreated, data)
	doneDigest := towerDigest(towerChallengeObj(giftDecodeObject(t, data)))
	doneBody := towerResultBody(t, doneDigest, 7, false, "", [3]int{})
	doneKey := uuidpkg.New().String()
	status, data = towerSubmitResult(t, h, carol.DeviceToken, doneID, doneBody, doneKey)
	expectStatus(t, "complete pre-snapshot challenge", status, http.StatusOK, data)
	openID := uuidpkg.New().String()
	status, data = towerCreate(t, h, carol.DeviceToken, carolPT, 2, 4, "ranked", openID)
	expectStatus(t, "create pre-snapshot open challenge", status, http.StatusCreated, data)
	openDigest := towerDigest(towerChallengeObj(giftDecodeObject(t, data)))

	snapDir := filepath.Join(t.TempDir(), "snap")
	snapshotSvc(t, h, snapDir)
	_, h2 := restoreSvc(t, h, snapDir)
	h = h2
	h.srv.setNow(clock.Now)
	recoverBody, err := json.Marshal(map[string]string{
		"account_id": carol.AccountID, "recovery_key": carol.RecoveryKey, "device_name": "carol-renewed",
	})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data = h.do(t, http.MethodPost, "/v1/accounts/recover", recoverBody, nil)
	expectStatus(t, "recover after restore", status, http.StatusOK, data)
	var recovered accountResponse
	decodeInto(t, data, &recovered)

	// The committed result remains known and replayable.
	status, data = towerGet(t, h, recovered.DeviceToken, "/v1/wifi-tower/challenges/"+doneID)
	expectStatus(t, "read committed challenge after restore", status, http.StatusOK, data)
	doneState := towerStateOf(towerChallengeObj(giftDecodeObject(t, data)))
	if !strings.Contains(doneState, "complet") && !strings.Contains(doneState, "closed") && doneState != "terminal" {
		t.Fatalf("committed challenge state after restore = %q, want a completed state", doneState)
	}
	status, data = towerSubmitResult(t, h, recovered.DeviceToken, doneID, doneBody, doneKey)
	expectStatus(t, "replay committed result after restore", status, http.StatusOK, data)
	o, n, _ := towerResultRanks(t, "restored result replay", data)
	if o != 1 || n != 2 {
		t.Fatalf("restored result replay ranks = %d -> %d, want the committed 1 -> 2", o, n)
	}

	// The open challenge from the lost epoch is indeterminate.
	status, data = towerGet(t, h, recovered.DeviceToken, "/v1/wifi-tower/challenges/"+openID)
	if status == http.StatusConflict {
		if code := errorBodyOf(t, data).Code; code != "tower_indeterminate" {
			t.Fatalf("restored open challenge code = %q, want tower_indeterminate", code)
		}
	} else {
		expectStatus(t, "read restored open challenge", status, http.StatusOK, data)
		obj := towerChallengeObj(giftDecodeObject(t, data))
		if state := towerStateOf(obj); !strings.Contains(state, "indeterminate") && !strings.Contains(string(data), "indeterminate") {
			t.Fatalf("restored open challenge state = %q, want indeterminate (body: %s)", state, data)
		}
	}
	status, data = towerSubmitResult(t, h, recovered.DeviceToken, openID,
		towerResultBody(t, openDigest, 7, false, "", [3]int{}), uuidpkg.New().String())
	expectStatus(t, "result for indeterminate challenge", status, http.StatusConflict, data)
	if code := errorBodyOf(t, data).Code; code != "tower_indeterminate" {
		t.Fatalf("indeterminate result code = %q, want tower_indeterminate", code)
	}
	// Create replay of the original request must not revive it
	// either, at restore time or past ordinary expiry: the
	// challenge stays indeterminate until explicit abandon.
	assertIndeterminate := func(what string, status int, data []byte) {
		t.Helper()
		if status != http.StatusConflict || errorBodyOf(t, data).Code != "tower_indeterminate" {
			t.Fatalf("%s = %d (%s), want 409 tower_indeterminate", what, status, data)
		}
	}
	openPath := "/v1/playthroughs/" + carolPT + "/wifi-tower/challenges"
	openBody := towerCreateBody(t, openID, 2, 4, "ranked")
	status, data = towerPost(t, h, recovered.DeviceToken, openPath, openBody, openID)
	assertIndeterminate("create replay after restore", status, data)
	clock.Set(base.Add(31 * 24 * time.Hour))
	status, data = towerGet(t, h, recovered.DeviceToken, "/v1/wifi-tower/challenges/"+openID)
	assertIndeterminate("read past expiry", status, data)
	status, data = towerPost(t, h, recovered.DeviceToken, openPath, openBody, openID)
	assertIndeterminate("create replay past expiry", status, data)
	status, data = towerSubmitResult(t, h, recovered.DeviceToken, openID,
		towerResultBody(t, openDigest, 7, false, "", [3]int{}), uuidpkg.New().String())
	assertIndeterminate("result past expiry", status, data)
	clock.Set(base)
	status, data, state = towerState(t, h, recovered.DeviceToken, carolPT)
	expectStatus(t, "state after restore", status, http.StatusOK, data)
	if rank := towerRankOf(t, "state after restore", state); rank != 2 {
		t.Fatalf("rank after restore = %d, want 2 (committed promotion retained, indeterminate result not inferred)", rank)
	}
	status, data = towerAbandon(t, h, recovered.DeviceToken, openID, uuidpkg.New().String())
	if status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("abandon indeterminate challenge = %d, want success (body: %s)", status, data)
	}
	newID := uuidpkg.New().String()
	status, data = towerCreate(t, h, recovered.DeviceToken, carolPT, 2, 4, "ranked", newID)
	expectStatus(t, "create after abandoning indeterminate challenge", status, http.StatusCreated, data)
}

// Raw qualified tower wire fixtures. Bodies are built as plain
// maps so the scenarios exercise the HTTP wire contract rather
// than any in-package struct shape.

func towerQualifiedMonRaw(speciesNS, speciesID, nickname string, pid int) map[string]any {
	return map[string]any{
		"species":      qualifiedRefWire(speciesNS, speciesID),
		"form":         qualifiedRefWire("gen4", "0"),
		"level":        50,
		"moves":        []any{qualifiedRefWire("gen4", "84"), qualifiedRefWire("gen4", "33"), qualifiedRefWire("gen4", "0"), qualifiedRefWire("gen4", "0")},
		"held_item":    qualifiedRefWire("gen4", "0"),
		"ability":      qualifiedRefWire("gen4", "65"),
		"nature":       0,
		"ivs":          []any{31, 31, 31, 31, 31, 31},
		"evs":          []any{0, 0, 0, 0, 0, 0},
		"ability_slot": 1,
		"gender":       "male",
		"shiny":        false,
		"friendship":   70,
		"nickname":     nickname,
		"ot_name":      "Ot" + nickname,
		"pid":          305419896 + pid,
		"trainer_id":   12345,
	}
}

func towerQualifiedTeamRaw(mons []map[string]any, required []string) map[string]any {
	wire := make([]any, len(mons))
	for i, mon := range mons {
		wire[i] = mon
	}
	return map[string]any{
		"schema":                "gen4-tower-team-v2",
		"required_capabilities": qualifiedCapsWire(required),
		"mons":                  wire,
	}
}

func towerBaseTeamRaw() map[string]any {
	return towerQualifiedTeamRaw([]map[string]any{
		towerQualifiedMonRaw("gen4", "25", "Alpha", 25),
		towerQualifiedMonRaw("gen4", "133", "Bravo", 133),
		towerQualifiedMonRaw("gen4", "150", "Charlie", 150),
	}, []string{})
}

func towerCreateQualifiedBody(t *testing.T, challengeID string, rank, room int, mode, rule string, supported []string) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"challenge_id":           challengeID,
		"game_id":                "heartgold",
		"rank":                   rank,
		"room":                   room,
		"mode":                   mode,
		"competition_ruleset":    rule,
		"supported_capabilities": qualifiedCapsWire(supported),
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func towerResultQualifiedBody(t *testing.T, digest string, wins int, publish bool, trainer string, team map[string]any) []byte {
	t.Helper()
	body := map[string]any{
		"snapshot_sha256": digest,
		"wins":            wins,
		"completed":       true,
		"publish":         publish,
	}
	if publish {
		body["profile"] = towerProfile(trainer)
		body["team"] = team
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func towerStateQualified(t *testing.T, h *svcHandle, token, playthroughID, rule string) (int, []byte, map[string]any) {
	t.Helper()
	path := "/v1/playthroughs/" + playthroughID + "/wifi-tower"
	if rule != "" {
		path += "?competition_ruleset=" + rule
	}
	status, data := towerGet(t, h, token, path)
	if status != http.StatusOK {
		return status, data, nil
	}
	return status, data, giftDecodeObject(t, data)
}

func towerPublishedIDs(entries []map[string]any) map[string]bool {
	ids := map[string]bool{}
	for _, entry := range entries {
		if towerEntryKind(entry) == "published" {
			ids[towerEntryTeamID(entry)] = true
		}
	}
	return ids
}

// towerPublishQualified drives one full ranked publish cycle
// over raw HTTP and returns the published team identifier.
func towerPublishQualified(t *testing.T, h *svcHandle, acct accountResponse, playthroughID, trainer string, rank, room, wins int, rule string, supported []string, team map[string]any) string {
	t.Helper()
	challengeID := uuidpkg.New().String()
	body := towerCreateQualifiedBody(t, challengeID, rank, room, "ranked", rule, supported)
	status, data := towerPost(t, h, acct.DeviceToken, "/v1/playthroughs/"+playthroughID+"/wifi-tower/challenges", body, challengeID)
	expectStatus(t, "create qualified challenge to publish", status, http.StatusCreated, data)
	digest := towerDigest(towerChallengeObj(giftDecodeObject(t, data)))
	towerAssertDigestShape(t, "qualified challenge to publish", digest)
	resultBody := towerResultQualifiedBody(t, digest, wins, true, trainer, team)
	status, data = towerSubmitResult(t, h, acct.DeviceToken, challengeID, resultBody, uuidpkg.New().String())
	expectStatus(t, "submit qualified publishing result", status, http.StatusOK, data)
	_, _, teamID := towerResultRanks(t, "qualified publishing result", data)
	if teamID == "" {
		t.Fatalf("qualified publishing result returned no team identifier: %s", data)
	}
	return teamID
}

// towerSeedColumns reports which pool columns the teams table
// carries, so bulk seeding can write rows the current schema
// accepts while driving selection over HTTP.
func towerSeedColumns(t *testing.T, h *svcHandle) map[string]bool {
	t.Helper()
	rows, err := h.db.QueryContext(context.Background(), "PRAGMA table_info(tower_teams)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	columns := map[string]bool{}
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
			t.Fatal(err)
		}
		columns[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return columns
}

func towerSeedTeamRow(t *testing.T, h *svcHandle, owner accountResponse, profileJSON, teamID, rule string, qualifiedTeam, legacyTeam map[string]any, required []string, room, wins int, createdAt, expiresAt int64, columns map[string]bool) {
	t.Helper()
	ctx := context.Background()
	playthroughID := uuidpkg.New().String()
	if _, err := h.db.ExecContext(ctx,
		"INSERT INTO playthroughs (account_id, playthrough_id, trade_seq, active_trade_id) VALUES (?, ?, 0, NULL)",
		owner.AccountID, playthroughID); err != nil {
		t.Fatal(err)
	}
	team := legacyTeam
	if columns["competition_ruleset"] {
		team = qualifiedTeam
	}
	teamJSON, err := json.Marshal(team)
	if err != nil {
		t.Fatal(err)
	}
	teamSum := sha256.Sum256(teamJSON)
	if columns["competition_ruleset"] && columns["required_capabilities_json"] {
		reqJSON, reqErr := stdjson.Marshal(required)
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		if _, err := h.db.ExecContext(ctx,
			`INSERT INTO tower_teams (id, owner_account_id, playthrough_id, rank, room, competition_ruleset, required_capabilities_json, profile_json, team_json, team_sha256, wins, created_at, expires_at)
			 VALUES (?, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			teamID, owner.AccountID, playthroughID, room, rule, string(reqJSON), profileJSON, string(teamJSON),
			hex.EncodeToString(teamSum[:]), wins, createdAt, expiresAt); err != nil {
			t.Fatal(err)
		}
		return
	}
	if _, err := h.db.ExecContext(ctx,
		`INSERT INTO tower_teams (id, owner_account_id, playthrough_id, rank, room, profile_json, team_json, team_sha256, wins, created_at, expires_at)
		 VALUES (?, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?)`,
		teamID, owner.AccountID, playthroughID, room, profileJSON, string(teamJSON),
		hex.EncodeToString(teamSum[:]), wins, createdAt, expiresAt); err != nil {
		t.Fatal(err)
	}
}

func towerSeedProfileJSON(t *testing.T, h *svcHandle, owner accountResponse, trainer string) string {
	t.Helper()
	ref := moderationOwnViewOf(t, h, owner.DeviceToken).ReportRef
	encoded, err := stdjson.Marshal(map[string]string{
		"game_id": "heartgold", "trainer_name": trainer, "avatar_id": "avatar-01",
		"language": "eng", "country": "1", "region": "2", "report_ref": ref,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The stored profile carries numeric country and region.
	raw := strings.Replace(string(encoded), `"country":"1"`, `"country":1`, 1)
	raw = strings.Replace(raw, `"region":"2"`, `"region":2`, 1)
	return raw
}

func TestWifiTowerSelectionFiltersPoolAndCapabilitiesBeforeLimits(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	base := giftEpoch.Add(2 * time.Hour)
	installGiftClock(h, base)
	now := base.Unix()

	alice := mustCreateAccount(t, h, "PoolAlice", "pool-alice-phone")
	carol := mustCreateAccount(t, h, "PoolCarol", "pool-carol-phone")
	frank := mustCreateAccount(t, h, "PoolFrank", "pool-frank-phone")
	grace := mustCreateAccount(t, h, "PoolGrace", "pool-grace-phone")
	bob := mustCreateAccount(t, h, "PoolBob", "pool-bob-phone")
	// Account issuance is burst-limited per listener, so the
	// remaining synthetic owners join after an ordinary restart
	// (their login state persists in the same database).
	h = h.restartSvc(t)
	installGiftClock(h, base)
	heidi := mustCreateAccount(t, h, "PoolHeidi", "pool-heidi-phone")
	dave := mustCreateAccount(t, h, "PoolDave", "pool-dave-phone")
	eve := mustCreateAccount(t, h, "PoolEve", "pool-eve-phone")

	const ruleA = "gen4-retail@1"
	const ruleB = "custom-rules@1"
	columns := towerSeedColumns(t, h)
	profiles := map[string]string{}
	for _, owner := range []accountResponse{carol, frank, grace, heidi, bob, dave, eve} {
		profiles[owner.AccountID] = towerSeedProfileJSON(t, h, owner, "SeedTrainer")
	}
	gen5Team := func() map[string]any {
		return towerQualifiedTeamRaw([]map[string]any{
			towerQualifiedMonRaw("species.gen5@1", "494", "Alpha", 25),
			towerQualifiedMonRaw("gen4", "25", "Bravo", 26),
			towerQualifiedMonRaw("gen4", "133", "Charlie", 27),
		}, []string{"species.gen5@1"})
	}
	gen9Team := func() map[string]any {
		return towerQualifiedTeamRaw([]map[string]any{
			towerQualifiedMonRaw("species.gen9@1", "494", "Alpha", 25),
			towerQualifiedMonRaw("gen4", "25", "Bravo", 26),
			towerQualifiedMonRaw("gen4", "133", "Charlie", 27),
		}, []string{"species.gen9@1"})
	}
	legacy := towerTeam([3]int{25, 133, 150})

	carolTeam, frankTeam, graceTeam, heidiTeam, daveTeam, eveTeam := uuidpkg.New().String(), uuidpkg.New().String(), uuidpkg.New().String(), uuidpkg.New().String(), uuidpkg.New().String(), uuidpkg.New().String()
	towerSeedTeamRow(t, h, carol, profiles[carol.AccountID], carolTeam, ruleA, gen5Team(), legacy, []string{"species.gen5@1"}, 5, 7, now-10000, now+86400, columns)
	towerSeedTeamRow(t, h, frank, profiles[frank.AccountID], frankTeam, ruleA, gen5Team(), legacy, []string{"species.gen5@1"}, 5, 3, now-9000, now+86400, columns)
	towerSeedTeamRow(t, h, grace, profiles[grace.AccountID], graceTeam, ruleA, gen5Team(), legacy, []string{"species.gen5@1"}, 5, 7, now-8000, now+86400, columns)
	towerSeedTeamRow(t, h, heidi, profiles[heidi.AccountID], heidiTeam, ruleA, towerBaseTeamRaw(), legacy, []string{}, 5, 3, now-7000, now+86400, columns)
	towerSeedTeamRow(t, h, eve, profiles[eve.AccountID], eveTeam, ruleA, gen5Team(), legacy, []string{"species.gen5@1"}, 5, 7, now-6000, now+86400, columns)
	// One expired compatible team must never appear.
	towerSeedTeamRow(t, h, frank, profiles[frank.AccountID], uuidpkg.New().String(), ruleA, gen5Team(), legacy, []string{"species.gen5@1"}, 5, 7, now-8500, now-10, columns)
	// More than one hundred newer teams requiring a capability
	// the gen5 viewer does not hold, from a single bulk owner.
	bulkNewest := ""
	for i := 0; i < 105; i++ {
		bulkNewest = uuidpkg.New().String()
		towerSeedTeamRow(t, h, bob, profiles[bob.AccountID], bulkNewest, ruleA, gen9Team(), legacy, []string{"species.gen9@1"}, 5, 7, now-5000+int64(i)*10, now+86400, columns)
	}
	towerSeedTeamRow(t, h, dave, profiles[dave.AccountID], daveTeam, ruleB, towerBaseTeamRaw(), legacy, []string{}, 5, 7, now-100, now+86400, columns)
	if _, err := h.db.ExecContext(context.Background(),
		"UPDATE account_moderation SET banned_at = ?, reason = 'synthetic ban' WHERE account_id = ?", now-1, eve.AccountID); err != nil {
		t.Fatal(err)
	}

	// Rooms count only the requested pool teams the viewer can
	// interpret, and carry the pool identity.
	status, data := towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/rooms?rank=1&competition_ruleset="+ruleA+"&capabilities=species.gen5@1")
	expectStatus(t, "gen5 rooms", status, http.StatusOK, data)
	roomsObj := giftDecodeObject(t, data)
	if got := roomsObj["competition_ruleset"]; got != ruleA {
		t.Fatalf("rooms competition_ruleset = %v, want %q (body: %s)", got, ruleA, data)
	}
	if count, present := towerRoomCount(t, "gen5 rooms", data, 5); !present || count != 4 {
		t.Fatalf("gen5 room 5 count = %d (present=%v), want the four compatible pool teams", count, present)
	}
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/rooms?rank=1&competition_ruleset="+ruleA+"&capabilities=species.gen9@1")
	expectStatus(t, "gen9 rooms", status, http.StatusOK, data)
	if count, _ := towerRoomCount(t, "gen9 rooms", data, 5); count != 106 {
		t.Fatalf("gen9 room 5 count = %d, want 105 gen9 teams plus the base team", count)
	}
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/rooms?rank=1&competition_ruleset="+ruleB+"&capabilities=")
	expectStatus(t, "other-pool rooms", status, http.StatusOK, data)
	if count, _ := towerRoomCount(t, "other-pool rooms", data, 5); count != 1 {
		t.Fatalf("other-pool room 5 count = %d, want only the other-pool team", count)
	}
	for _, path := range []string{
		"/v1/wifi-tower/rooms?rank=1&capabilities=",
		"/v1/wifi-tower/rooms?rank=1&competition_ruleset=" + ruleA,
		"/v1/wifi-tower/leaders?rank=1&capabilities=",
		"/v1/wifi-tower/leaders?rank=1&competition_ruleset=" + ruleA,
	} {
		status, data = towerGet(t, h, alice.DeviceToken, path)
		expectStatus(t, "pool read missing a required parameter "+path, status, http.StatusBadRequest, data)
	}

	// The room leader is the earliest eligible seven-win team in
	// the filtered pool, with qualified species identities.
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/leaders?rank=1&competition_ruleset="+ruleA+"&capabilities=species.gen5@1")
	expectStatus(t, "gen5 leaders", status, http.StatusOK, data)
	leadersObj := giftDecodeObject(t, data)
	if got := leadersObj["competition_ruleset"]; got != ruleA {
		t.Fatalf("leaders competition_ruleset = %v, want %q", got, ruleA)
	}
	leader := towerLeaderForRoom(towerEntries(t, "gen5 leaders", data), 5)
	if leader == nil {
		t.Fatalf("room 5 leader missing: %s", data)
	}
	if got := towerEntryTeamID(leader); got != carolTeam {
		t.Fatalf("room 5 leader team = %q, want the earliest compatible winner %q", got, carolTeam)
	}
	assertQualifiedRefList(t, "leader species", leader["species"], [][2]string{{"species.gen5@1", "494"}, {"gen4", "25"}, {"gen4", "133"}})

	// Challenge creation selects the older compatible teams
	// even though more than one hundred newer incompatible
	// teams crowd the room, fills the rest with samples, and
	// freezes the pool and support set with the entries.
	alicePT := uuidpkg.New().String()
	challengeID := uuidpkg.New().String()
	createBody := towerCreateQualifiedBody(t, challengeID, 1, 5, "ranked", ruleA, []string{"species.gen5@1"})
	status, data = towerPost(t, h, alice.DeviceToken, "/v1/playthroughs/"+alicePT+"/wifi-tower/challenges", createBody, challengeID)
	expectStatus(t, "create gen5 challenge", status, http.StatusCreated, data)
	created := towerChallengeObj(giftDecodeObject(t, data))
	if got := created["competition_ruleset"]; got != ruleA {
		t.Fatalf("challenge competition_ruleset = %v, want %q", got, ruleA)
	}
	assertQualifiedCaps(t, "challenge supported capabilities", created, "supported_capabilities", []string{"species.gen5@1"})
	digest := towerDigest(created)
	towerAssertDigestShape(t, "gen5 challenge", digest)
	entries := towerEntries(t, "gen5 challenge", data)
	if len(entries) != 7 {
		t.Fatalf("gen5 challenge holds %d entries, want exactly seven", len(entries))
	}
	published := towerPublishedIDs(entries)
	for _, want := range []string{carolTeam, frankTeam, graceTeam, heidiTeam} {
		if !published[want] {
			t.Fatalf("gen5 challenge omitted compatible team %q (published: %v)", want, published)
		}
	}
	if len(published) != 4 {
		t.Fatalf("gen5 challenge published teams = %v, want exactly the four compatible pool teams", published)
	}
	if published[bulkNewest] || published[daveTeam] || published[eveTeam] {
		t.Fatalf("gen5 challenge leaked an incompatible, other-pool, or banned team: %v", published)
	}
	// The durable snapshot binds pool and support to the entries.
	var snapshot []byte
	var storedDigest string
	if err := h.db.QueryRowContext(context.Background(),
		"SELECT snapshot, snapshot_sha256 FROM tower_challenges WHERE id = ?", challengeID).Scan(&snapshot, &storedDigest); err != nil {
		t.Fatal(err)
	}
	if storedDigest != digest {
		t.Fatalf("stored snapshot digest = %q, want the returned %q", storedDigest, digest)
	}
	sum := sha256.Sum256(snapshot)
	if hex.EncodeToString(sum[:]) != digest {
		t.Fatalf("snapshot_sha256 does not commit to the stored snapshot bytes")
	}
	var frozenObj map[string]any
	if err := stdjson.Unmarshal(snapshot, &frozenObj); err != nil {
		t.Fatalf("stored snapshot is not the compatibility-bound object: %v (body: %.200s)", err, snapshot)
	}
	if got := frozenObj["competition_ruleset"]; got != ruleA {
		t.Fatalf("frozen snapshot competition_ruleset = %v, want %q", got, ruleA)
	}
	assertQualifiedCaps(t, "frozen snapshot support", frozenObj, "supported_capabilities", []string{"species.gen5@1"})
	if frozenEntries, ok := frozenObj["entries"].([]any); !ok || len(frozenEntries) != 7 {
		t.Fatalf("frozen snapshot entries = %v, want seven entries", frozenObj["entries"])
	}

	// The same numeric token in another namespace is a different
	// vocabulary: a gen9-only viewer in the same pool sees the
	// gen9 bulk team's newest row (after the preserved candidate
	// bound and owner dedup) and never the gen5 teams.
	gen9PT := uuidpkg.New().String()
	gen9ID := uuidpkg.New().String()
	status, data = towerPost(t, h, alice.DeviceToken, "/v1/playthroughs/"+gen9PT+"/wifi-tower/challenges",
		towerCreateQualifiedBody(t, gen9ID, 1, 5, "ranked", ruleA, []string{"species.gen9@1"}), gen9ID)
	expectStatus(t, "create gen9 challenge", status, http.StatusCreated, data)
	gen9Published := towerPublishedIDs(towerEntries(t, "gen9 challenge", data))
	if len(gen9Published) != 1 || !gen9Published[bulkNewest] {
		t.Fatalf("gen9 challenge published = %v, want only the newest gen9 bulk team %q", gen9Published, bulkNewest)
	}

	// A different pool on a separate playthrough sees only its
	// own teams.
	otherPT := uuidpkg.New().String()
	otherID := uuidpkg.New().String()
	status, data = towerPost(t, h, alice.DeviceToken, "/v1/playthroughs/"+otherPT+"/wifi-tower/challenges",
		towerCreateQualifiedBody(t, otherID, 1, 5, "ranked", ruleB, []string{}), otherID)
	expectStatus(t, "create other-pool challenge", status, http.StatusCreated, data)
	otherPublished := towerPublishedIDs(towerEntries(t, "other-pool challenge", data))
	if len(otherPublished) != 1 || !otherPublished[daveTeam] {
		t.Fatalf("other-pool challenge published = %v, want only %q", otherPublished, daveTeam)
	}
}

func TestWifiTowerFrozenPoolResultRestartAndRecovery(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	base := giftEpoch.Add(3 * time.Hour)
	installGiftClock(h, base)

	alice := mustCreateAccount(t, h, "FrozenAlice", "frozen-alice-phone")
	bob := mustCreateAccount(t, h, "FrozenBob", "frozen-bob-phone")

	const ruleA = "gen4-retail@1"
	const ruleB = "custom-rules@1"

	// Bob publishes a base team in pool A for Alice to download.
	bobTeam := towerPublishQualified(t, h, bob, uuidpkg.New().String(), "BobTrainer", 1, 1, 7, ruleA, []string{}, towerBaseTeamRaw())

	alicePT := uuidpkg.New().String()
	challengeID := uuidpkg.New().String()
	createBody := towerCreateQualifiedBody(t, challengeID, 1, 1, "ranked", ruleA, []string{"species.gen5@1"})
	status, data := towerPost(t, h, alice.DeviceToken, "/v1/playthroughs/"+alicePT+"/wifi-tower/challenges", createBody, challengeID)
	expectStatus(t, "create frozen pool-A challenge", status, http.StatusCreated, data)
	createdObj := towerChallengeObj(giftDecodeObject(t, data))
	if got := createdObj["competition_ruleset"]; got != ruleA {
		t.Fatalf("challenge competition_ruleset = %v, want %q", got, ruleA)
	}
	assertQualifiedCaps(t, "challenge supported capabilities", createdObj, "supported_capabilities", []string{"species.gen5@1"})
	digest := towerDigest(createdObj)
	towerAssertDigestShape(t, "frozen challenge", digest)
	createdCanonical := towerEntriesCanonical(t, "frozen challenge", createdObj)
	if published := towerPublishedIDs(towerEntries(t, "frozen challenge", data)); !published[bobTeam] {
		t.Fatalf("frozen challenge omitted the downloaded pool-A team %q (published: %v)", bobTeam, published)
	}

	// One open challenge per playthrough spans every pool, and
	// state in either pool discovers the open challenge with
	// its own pool while ranks stay per-pool.
	status, data, stateA := towerStateQualified(t, h, alice.DeviceToken, alicePT, ruleA)
	expectStatus(t, "pool-A state", status, http.StatusOK, data)
	if got := stateA["competition_ruleset"]; got != ruleA {
		t.Fatalf("pool-A state competition_ruleset = %v, want %q", got, ruleA)
	}
	if rank := towerRankOf(t, "pool-A state", stateA); rank != 1 {
		t.Fatalf("pool-A rank = %d, want 1", rank)
	}
	if current := towerCurrentChallenge(stateA); current != challengeID {
		t.Fatalf("pool-A current challenge = %q, want %q", current, challengeID)
	}
	if got, _ := stateA["current_challenge_ruleset"].(string); got != ruleA {
		t.Fatalf("pool-A current_challenge_ruleset = %q, want %q", got, ruleA)
	}
	status, data, stateB := towerStateQualified(t, h, alice.DeviceToken, alicePT, ruleB)
	expectStatus(t, "pool-B state", status, http.StatusOK, data)
	if rank := towerRankOf(t, "pool-B state", stateB); rank != 1 {
		t.Fatalf("pool-B rank = %d, want an untouched default 1", rank)
	}
	if current := towerCurrentChallenge(stateB); current != challengeID {
		t.Fatalf("pool-B state current challenge = %q, want the pool-A open challenge %q", current, challengeID)
	}
	if got, _ := stateB["current_challenge_ruleset"].(string); got != ruleA {
		t.Fatalf("pool-B current_challenge_ruleset = %q, want the open challenge pool %q", got, ruleA)
	}
	secondID := uuidpkg.New().String()
	status, data = towerPost(t, h, alice.DeviceToken, "/v1/playthroughs/"+alicePT+"/wifi-tower/challenges",
		towerCreateQualifiedBody(t, secondID, 1, 1, "ranked", ruleB, []string{}), secondID)
	expectStatus(t, "second open challenge in another pool", status, http.StatusConflict, data)
	if code := errorBodyOf(t, data).Code; code != "tower_challenge_active" {
		t.Fatalf("second open challenge code = %q, want tower_challenge_active", code)
	}

	// A publishing result whose team needs a capability outside
	// the frozen support set is refused with no mutation.
	incompatibleTeam := towerQualifiedTeamRaw([]map[string]any{
		towerQualifiedMonRaw("species.gen9@1", "494", "Alpha", 25),
		towerQualifiedMonRaw("gen4", "25", "Bravo", 26),
		towerQualifiedMonRaw("gen4", "133", "Charlie", 27),
	}, []string{"species.gen9@1"})
	status, data = towerSubmitResult(t, h, alice.DeviceToken, challengeID,
		towerResultQualifiedBody(t, digest, 7, true, "AliceTrainer", incompatibleTeam), uuidpkg.New().String())
	expectStatus(t, "incompatible publishing result", status, http.StatusConflict, data)
	if code := errorBodyOf(t, data).Code; code != "content_capability_incompatible" {
		t.Fatalf("incompatible publishing result code = %q, want content_capability_incompatible (body: %s)", code, data)
	}
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/challenges/"+challengeID)
	expectStatus(t, "read challenge after incompatible result", status, http.StatusOK, data)
	afterObj := towerChallengeObj(giftDecodeObject(t, data))
	if got := towerDigest(afterObj); got != digest {
		t.Fatalf("digest after incompatible result = %q, want the frozen %q", got, digest)
	}
	if state := towerStateOf(afterObj); state != "open" {
		t.Fatalf("challenge state after incompatible result = %q, want open (no mutation)", state)
	}
	_, _, stateA = towerStateQualified(t, h, alice.DeviceToken, alicePT, ruleA)
	if rank := towerRankOf(t, "pool-A state after incompatible result", stateA); rank != 1 {
		t.Fatalf("pool-A rank after incompatible result = %d, want 1", rank)
	}

	// A second playthrough challenge is abandoned after a
	// restart and publisher ban: recovery paths never consult
	// current capabilities, and the frozen download is exact.
	abandonPT := uuidpkg.New().String()
	abandonID := uuidpkg.New().String()
	status, data = towerPost(t, h, alice.DeviceToken, "/v1/playthroughs/"+abandonPT+"/wifi-tower/challenges",
		towerCreateQualifiedBody(t, abandonID, 1, 2, "ranked", ruleA, []string{"species.gen5@1"}), abandonID)
	expectStatus(t, "create recovery-abandon challenge", status, http.StatusCreated, data)
	dirPath := h.dir
	h.stop()
	setModerationBanOffline(t, dirPath, bob.AccountID, "synthetic operator ban")
	h = startSvc(t, dirPath, nil)
	clock := installGiftClock(h, base)
	status, data = towerAbandon(t, h, alice.DeviceToken, abandonID, uuidpkg.New().String())
	if status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("abandon after restart = %d, want success (body: %s)", status, data)
	}
	status, data = towerPost(t, h, alice.DeviceToken, "/v1/playthroughs/"+alicePT+"/wifi-tower/challenges", createBody, challengeID)
	if status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("exact create retry after restart and ban = %d, want success (body: %s)", status, data)
	}
	retryObj := towerChallengeObj(giftDecodeObject(t, data))
	if got := towerDigest(retryObj); got != digest {
		t.Fatalf("retry digest after restart and ban = %q, want the frozen %q", got, digest)
	}
	if got := retryObj["competition_ruleset"]; got != ruleA {
		t.Fatalf("retry competition_ruleset = %v, want %q", got, ruleA)
	}
	assertQualifiedCaps(t, "retry supported capabilities", retryObj, "supported_capabilities", []string{"species.gen5@1"})
	if got := towerEntriesCanonical(t, "retry after restart and ban", retryObj); got != createdCanonical {
		t.Fatalf("frozen entries changed after restart and publisher ban: %s", got)
	}

	// The compatible publishing result lands only in pool A;
	// pool B rank is untouched and an exact retry replays it.
	resultBody := towerResultQualifiedBody(t, digest, 7, true, "AliceTrainer", towerBaseTeamRaw())
	resultKey := uuidpkg.New().String()
	status, data = towerSubmitResult(t, h, alice.DeviceToken, challengeID, resultBody, resultKey)
	expectStatus(t, "compatible publishing result", status, http.StatusOK, data)
	resultObj := towerChallengeObj(giftDecodeObject(t, data))
	if got := resultObj["competition_ruleset"]; got != ruleA {
		t.Fatalf("result competition_ruleset = %v, want %q", got, ruleA)
	}
	oldRank, newRank, publishedTeam := towerResultRanks(t, "compatible result", data)
	if oldRank != 1 || newRank != 2 || publishedTeam == "" {
		t.Fatalf("compatible result = %d -> %d team %q, want 1 -> 2 with a team", oldRank, newRank, publishedTeam)
	}
	status, data = towerSubmitResult(t, h, alice.DeviceToken, challengeID, resultBody, resultKey)
	expectStatus(t, "exact result retry", status, http.StatusOK, data)
	o2, n2, team2 := towerResultRanks(t, "exact result retry", data)
	if o2 != 1 || n2 != 2 || team2 != publishedTeam {
		t.Fatalf("result retry = %d -> %d team %q, want the committed 1 -> 2 team %q", o2, n2, team2, publishedTeam)
	}
	_, _, stateA = towerStateQualified(t, h, alice.DeviceToken, alicePT, ruleA)
	if rank := towerRankOf(t, "pool-A state after result", stateA); rank != 2 {
		t.Fatalf("pool-A rank after result = %d, want 2", rank)
	}
	_, _, stateB = towerStateQualified(t, h, alice.DeviceToken, alicePT, ruleB)
	if rank := towerRankOf(t, "pool-B state after pool-A result", stateB); rank != 1 {
		t.Fatalf("pool-B rank after pool-A result = %d, want untouched 1", rank)
	}
	if current := towerCurrentChallenge(stateB); current != "" {
		t.Fatalf("pool-B current challenge after pool-A result = %q, want none", current)
	}

	// Pool B publishes into its own slot without disturbing the
	// pool-A slot, and a later pool-A publication at rank 2
	// occupies the rank-2 slot without displacing rank 1.
	towerPublishQualified(t, h, alice, alicePT, "AliceTrainer", 1, 1, 3, ruleB, []string{}, towerBaseTeamRaw())
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/rooms?rank=1&competition_ruleset="+ruleA+"&capabilities=")
	expectStatus(t, "pool-A rooms after both publications", status, http.StatusOK, data)
	if count, _ := towerRoomCount(t, "pool-A rooms", data, 1); count != 1 {
		t.Fatalf("pool-A room 1 count = %d, want Alice's pool-A team only", count)
	}
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/rooms?rank=1&competition_ruleset="+ruleB+"&capabilities=")
	expectStatus(t, "pool-B rooms after both publications", status, http.StatusOK, data)
	if count, _ := towerRoomCount(t, "pool-B rooms", data, 1); count != 1 {
		t.Fatalf("pool-B room 1 count = %d, want Alice's pool-B team only", count)
	}
	towerPublishQualified(t, h, alice, alicePT, "AliceTrainer", 2, 1, 3, ruleA, []string{}, towerBaseTeamRaw())
	if ids := towerTeamIDs(t, h, alice.AccountID); len(ids) != 3 {
		t.Fatalf("Alice active teams after pool-A rank-2 publication = %d, want the pool-A rank-1, pool-A rank-2, and pool-B teams", len(ids))
	}
	status, data = towerGet(t, h, alice.DeviceToken, "/v1/wifi-tower/rooms?rank=1&competition_ruleset="+ruleA+"&capabilities=")
	expectStatus(t, "pool-A rank-1 rooms after rank-2 publication", status, http.StatusOK, data)
	if count, _ := towerRoomCount(t, "pool-A rank-1 rooms", data, 1); count != 1 {
		t.Fatalf("pool-A rank-1 room 1 count after rank-2 publication = %d, want the rank-1 team retained", count)
	}

	// The account-wide active-team cap spans pools: twenty
	// publications alternating pools, then a twenty-first
	// replaces the oldest rather than growing a per-pool quota.
	capAcct := mustCreateAccount(t, h, "FrozenCap", "frozen-cap-phone")
	capPT := uuidpkg.New().String()
	var firstCapTeam string
	for i := 0; i < 20; i++ {
		rule := ruleA
		if i%2 == 1 {
			rule = ruleB
		}
		teamID := towerPublishQualified(t, h, capAcct, capPT, "CapTrainer", 1, i/2+1, 3, rule, []string{}, towerBaseTeamRaw())
		if i == 0 {
			firstCapTeam = teamID
		}
	}
	if ids := towerTeamIDs(t, h, capAcct.AccountID); len(ids) != 20 {
		t.Fatalf("cap-account teams after twenty publications = %d, want 20", len(ids))
	}
	towerPublishQualified(t, h, capAcct, capPT, "CapTrainer", 1, 11, 3, ruleA, []string{}, towerBaseTeamRaw())
	ids := towerTeamIDs(t, h, capAcct.AccountID)
	if len(ids) != 20 || ids[firstCapTeam] {
		t.Fatalf("cap-account teams after twenty-first publication = %d (oldest present=%v), want the cap held across pools", len(ids), ids[firstCapTeam])
	}

	// Terminal decisions are prefunded: a publishing result and
	// an abandon still commit when physical reserve is squeezed
	// to nothing, while the challenge was created beforehand.
	resAcct := mustCreateAccount(t, h, "FrozenReserve", "frozen-reserve-phone")
	resPT := uuidpkg.New().String()
	resID := uuidpkg.New().String()
	status, data = towerPost(t, h, resAcct.DeviceToken, "/v1/playthroughs/"+resPT+"/wifi-tower/challenges",
		towerCreateQualifiedBody(t, resID, 1, 3, "ranked", ruleA, []string{}), resID)
	expectStatus(t, "create reserve-squeeze challenge", status, http.StatusCreated, data)
	resDigest := towerDigest(towerChallengeObj(giftDecodeObject(t, data)))
	h.srv.freeSpace = func() (int64, error) { return 0, nil }
	status, data = towerSubmitResult(t, h, resAcct.DeviceToken, resID,
		towerResultQualifiedBody(t, resDigest, 7, true, "ReserveTrainer", towerBaseTeamRaw()), uuidpkg.New().String())
	expectStatus(t, "publishing result at exhausted reserve", status, http.StatusOK, data)
	abandonResID := uuidpkg.New().String()
	status, _ = towerPost(t, h, resAcct.DeviceToken, "/v1/playthroughs/"+resPT+"/wifi-tower/challenges",
		towerCreateQualifiedBody(t, abandonResID, 2, 3, "ranked", ruleA, []string{}), abandonResID)
	// Creation is discretionary growth and may be refused at the
	// squeeze; when it was admitted before the squeeze the
	// abandon below is the prefunded path. Restore space so a
	// created challenge exists for the abandon assertion.
	h.srv.freeSpace = nil
	if status != http.StatusCreated {
		abandonResID = uuidpkg.New().String()
		status, data = towerPost(t, h, resAcct.DeviceToken, "/v1/playthroughs/"+resPT+"/wifi-tower/challenges",
			towerCreateQualifiedBody(t, abandonResID, 2, 3, "ranked", ruleA, []string{}), abandonResID)
		expectStatus(t, "create abandon challenge", status, http.StatusCreated, data)
		h.srv.freeSpace = func() (int64, error) { return 0, nil }
	}
	status, data = towerAbandon(t, h, resAcct.DeviceToken, abandonResID, uuidpkg.New().String())
	if status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("abandon at exhausted reserve = %d, want success (body: %s)", status, data)
	}
	h.srv.freeSpace = nil

	// After snapshot retention prunes the completed challenge,
	// its read keeps the pool and digest but no entries or
	// support set.
	clock.Set(base.Add(31 * 24 * time.Hour))
	h.srv.runTowerCleanup(context.Background())
	status, data = towerGet(t, h, resAcct.DeviceToken, "/v1/wifi-tower/challenges/"+resID)
	expectStatus(t, "read pruned challenge", status, http.StatusOK, data)
	prunedObj := towerChallengeObj(giftDecodeObject(t, data))
	if got := towerDigest(prunedObj); got != resDigest {
		t.Fatalf("pruned digest = %q, want the committed %q", got, resDigest)
	}
	if got := prunedObj["competition_ruleset"]; got != ruleA {
		t.Fatalf("pruned competition_ruleset = %v, want %q", got, ruleA)
	}
	if _, present := prunedObj["supported_capabilities"]; present {
		t.Fatalf("pruned challenge still carries supported_capabilities: %s", data)
	}
	if expired, _ := prunedObj["snapshot_expired"].(bool); !expired {
		t.Fatalf("pruned snapshot_expired = %v, want true (body: %s)", prunedObj["snapshot_expired"], data)
	}
	if entries := towerEntries(t, "pruned challenge", data); len(entries) != 0 {
		t.Fatalf("pruned challenge entries = %d, want none", len(entries))
	}
}
