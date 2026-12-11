package server

import (
	"encoding/json/v2"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// Shared test plumbing for the online facility scenarios. Players are
// real accounts over a real database and loopback HTTP; only the
// trainer profiles are synthetic.

type onlineProfile struct {
	GameID      string `json:"game_id"`
	TrainerName string `json:"trainer_name"`
	AvatarID    string `json:"avatar_id"`
}

type presenceJoinResponse struct {
	PresenceID string  `json:"presence_id"`
	BootID     string  `json:"boot_id"`
	Facility   string  `json:"facility"`
	PlazaID    *string `json:"plaza_id"`
}

type ownPresenceBinding struct {
	PresenceID    string  `json:"presence_id"`
	ParticipantID string  `json:"participant_id"`
	PlaythroughID string  `json:"playthrough_id"`
	Facility      string  `json:"facility"`
	PlazaID       *string `json:"plaza_id"`
	GroupID       *string `json:"group_id"`
	SessionID     *string `json:"session_id"`
}

type ownPresenceResponse struct {
	BootID        string              `json:"boot_id"`
	Presence      *ownPresenceBinding `json:"presence"`
	AccountOnline bool                `json:"account_online"`
}

type participantView struct {
	ParticipantID string        `json:"participant_id"`
	PlazaSlot     *int          `json:"plaza_slot"`
	Profile       onlineProfile `json:"profile"`
	Status        string        `json:"status"`
	Advertisement any           `json:"advertisement"`
	GroupID       *string       `json:"group_id"`
}

type participantListResponse struct {
	Participants []participantView `json:"participants"`
	NextAfter    *string           `json:"next_after"`
}

type presenceSnapshotResponse struct {
	Presence     participantView     `json:"presence"`
	Own          *ownPresenceBinding `json:"own_binding"`
	BootID       string              `json:"boot_id"`
	LastEventSeq string              `json:"last_event_seq"`
	GroupID      *string             `json:"group_id"`
	SessionID    *string             `json:"session_id"`
	Playthrough  *string             `json:"playthrough_id"`
}

type onlinePlayer struct {
	acct        accountResponse
	second      accountResponse // paired second device, zero until paired
	playthrough string          // primary playthrough identity
	extraSave   string          // second playthrough identity
	presenceID  string
	trainer     string
}

func battleAdvertisementMap(engineID, version string, rulesets ...string) map[string]any {
	return map[string]any{
		"engine":            map[string]string{"id": engineID, "version": version},
		"capabilities":      map[string]string{"voice": "supported", "hardcore": "active"},
		"accepted_rulesets": rulesets,
	}
}

func tradeAdvertisementMap(rulesets ...string) map[string]any {
	return map[string]any{
		"engine":            nil,
		"capabilities":      map[string]string{"voice": "supported", "hardcore": "active"},
		"accepted_rulesets": rulesets,
	}
}

func defaultBattleAdvertisement() map[string]any {
	return battleAdvertisementMap("synthetic-engine", "1",
		"gen4-wifi-single-free", "gen4-union-single", "gen4-colosseum-single-free",
		"gen4-colosseum-double-free", "gen4-colosseum-mix-free", "gen4-colosseum-multi-free",
		"gen4-colosseum-flat_single-free", "gen4-colosseum-flat_double-free",
		"gen4-wifi-double-free")
}

// onlineDo issues one online request, retrying only a 429 (which by
// contract mutates nothing) after its advertised delay. The same
// idempotency key is reused across retries.
func onlineDo(t *testing.T, h *svcHandle, method, path string, body []byte, headers map[string]string) (int, http.Header, []byte) {
	t.Helper()
	for attempt := 0; attempt < 40; attempt++ {
		status, header, data, err := h.doRaw(method, path, body, headers)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		if status != http.StatusTooManyRequests {
			return status, header, data
		}
		wait := 250 * time.Millisecond
		if secs, convErr := strconv.Atoi(header.Get("Retry-After")); convErr == nil && secs > 0 {
			wait = time.Duration(secs) * time.Second
		}
		if wait > 5*time.Second {
			wait = 5 * time.Second
		}
		time.Sleep(wait)
	}
	t.Fatalf("%s %s: still rate limited after retries", method, path)
	return 0, nil, nil
}

func mutationHeaders(token, epoch, key string) map[string]string {
	headers := authHeaders(token, epoch)
	if key != "" {
		headers["Idempotency-Key"] = key
	}
	return headers
}

func readHeaders(token string) map[string]string {
	return authHeaders(token, "")
}

func newOnlinePlayer(t *testing.T, h *svcHandle, display, device, trainer string) *onlinePlayer {
	t.Helper()
	acct := mustCreateAccount(t, h, display, device)
	return &onlinePlayer{
		acct:        acct,
		playthrough: uuidpkg.New().String(),
		extraSave:   uuidpkg.New().String(),
		trainer:     trainer,
	}
}

func (p *onlinePlayer) pairSecondDevice(t *testing.T, h *svcHandle, name string) {
	t.Helper()
	p.second = mustPairDevice(t, h, p.acct, name)
}

// createAccountsBatched creates accounts through the real API in
// small batches, restarting the service between batches so the
// process-local issuance bucket resets. All accounts are created
// before any presence work begins in the calling test.
func createAccountsBatched(t *testing.T, h *svcHandle, names [][2]string) (*svcHandle, []accountResponse) {
	t.Helper()
	out := make([]accountResponse, 0, len(names))
	for i, pair := range names {
		if i > 0 && i%4 == 0 {
			h = h.restartSvc(t)
		}
		out = append(out, mustCreateAccount(t, h, pair[0], pair[1]))
	}
	return h, out
}

func joinBody(facility, playthrough, tradeSeq, trainer string, advertisement map[string]any) []byte {
	body, err := json.Marshal(map[string]any{
		"facility":       facility,
		"playthrough_id": playthrough,
		"trade_seq":      tradeSeq,
		"profile":        map[string]string{"game_id": "heartgold", "trainer_name": trainer, "avatar_id": "avatar-01"},
		"advertisement":  advertisement,
	})
	if err != nil {
		panic(err)
	}
	return body
}

func joinPresenceRaw(t *testing.T, h *svcHandle, p *onlinePlayer, token, facility, playthrough, tradeSeq, key string, advertisement map[string]any) (int, []byte, presenceJoinResponse) {
	t.Helper()
	body := joinBody(facility, playthrough, tradeSeq, p.trainer, advertisement)
	return joinPresenceExact(t, h, token, body, key)
}

// joinPresenceExact sends one exact body; replay tests retain the
// original bytes, matching the exact-bytes receipt contract.
func joinPresenceExact(t *testing.T, h *svcHandle, token string, body []byte, key string) (int, []byte, presenceJoinResponse) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodPost, "/v1/presences", body, mutationHeaders(token, h.epoch, key))
	var resp presenceJoinResponse
	if status == http.StatusCreated {
		decodeInto(t, data, &resp)
	}
	return status, data, resp
}

func mustJoinPresence(t *testing.T, h *svcHandle, p *onlinePlayer, facility string, advertisement map[string]any) presenceJoinResponse {
	t.Helper()
	status, data, resp := joinPresenceRaw(t, h, p, p.acct.DeviceToken, facility, p.playthrough, "0", randomKey(t), advertisement)
	expectStatus(t, "join "+facility, status, http.StatusCreated, data)
	if !canonicalUUID(resp.PresenceID) {
		t.Fatalf("presence_id %q is not a canonical UUID", resp.PresenceID)
	}
	if resp.Facility != facility {
		t.Fatalf("join facility = %q, want %q", resp.Facility, facility)
	}
	p.presenceID = resp.PresenceID
	return resp
}

func getOwnPresence(t *testing.T, h *svcHandle, token string) (int, []byte, ownPresenceResponse) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodGet, "/v1/presence", nil, readHeaders(token))
	var resp ownPresenceResponse
	if status == http.StatusOK {
		decodeInto(t, data, &resp)
	}
	return status, data, resp
}

func mustOwnPresence(t *testing.T, h *svcHandle, token string) ownPresenceResponse {
	t.Helper()
	status, data, resp := getOwnPresence(t, h, token)
	expectStatus(t, "get own presence", status, http.StatusOK, data)
	return resp
}

func leavePresence(t *testing.T, h *svcHandle, p *onlinePlayer, presenceID string) (int, []byte) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodDelete, "/v1/presences/"+presenceID, nil,
		mutationHeaders(p.acct.DeviceToken, h.epoch, randomKey(t)))
	return status, data
}

func listParticipants(t *testing.T, h *svcHandle, p *onlinePlayer, presenceID, query string) (int, []byte, participantListResponse) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodGet, "/v1/presences/"+presenceID+"/participants"+query, nil, readHeaders(p.acct.DeviceToken))
	var resp participantListResponse
	if status == http.StatusOK {
		decodeInto(t, data, &resp)
	}
	return status, data, resp
}

func getPresenceSnapshot(t *testing.T, h *svcHandle, p *onlinePlayer, presenceID string) (int, []byte, presenceSnapshotResponse) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodGet, "/v1/presences/"+presenceID, nil, readHeaders(p.acct.DeviceToken))
	var resp presenceSnapshotResponse
	if status == http.StatusOK {
		decodeInto(t, data, &resp)
	}
	return status, data, resp
}

func assertAbsentFromBytes(t *testing.T, what string, body []byte, forbidden ...string) {
	t.Helper()
	for _, needle := range forbidden {
		if needle == "" {
			continue
		}
		if strings.Contains(string(body), needle) {
			t.Errorf("%s leaks %q: %s", what, needle, body)
		}
	}
}

func assertErrorCode(t *testing.T, what string, body []byte, wantStatus int, wantCode string) {
	t.Helper()
	if got := errorBodyOf(t, body).Code; got != wantCode {
		t.Errorf("%s: error code = %q, want %q (status %d, body: %s)", what, got, wantCode, wantStatus, body)
	}
}

func TestPresenceAdmissionExclusivityAndReplay(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")
	alice.pairSecondDevice(t, h, "alice-tablet")
	bob := newOnlinePlayer(t, h, "Bob", "bob-phone", "Bobby")

	joinKey := randomKey(t)
	joinBodyBytes := joinBody("union_room", alice.playthrough, "0", alice.trainer, defaultBattleAdvertisement())
	status, data, joined := joinPresenceExact(t, h, alice.acct.DeviceToken, joinBodyBytes, joinKey)
	expectStatus(t, "alice joins union room", status, http.StatusCreated, data)
	if joined.PlazaID == nil || *joined.PlazaID == "" {
		t.Fatalf("union join plaza_id = %v, want a shard id", joined.PlazaID)
	}
	alice.presenceID = joined.PresenceID

	// A lost join response is replayed by the same device, key, and
	// exact original body bytes: the original live presence comes
	// back. (Rebuilding the body from maps is not a retry: map
	// encoding order is not part of the contract.)
	status, data, replay := joinPresenceExact(t, h, alice.acct.DeviceToken, joinBodyBytes, joinKey)
	expectStatus(t, "alice join replay", status, http.StatusCreated, data)
	if replay.PresenceID != joined.PresenceID {
		t.Fatalf("join replay presence = %q, want original %q", replay.PresenceID, joined.PresenceID)
	}
	// The same key with different bytes conflicts instead of moving
	// the live binding.
	status, data, _ = joinPresenceRaw(t, h, alice, alice.acct.DeviceToken,
		"wifi_club", alice.playthrough, "0", joinKey, defaultBattleAdvertisement())
	expectStatus(t, "join key reuse with different body", status, http.StatusConflict, data)
	assertErrorCode(t, "join key reuse", data, status, "idempotency_conflict")

	// One account, one presence: the paired device and a different
	// facility or playthrough on the bound device all lose without
	// learning the live presence ID.
	status, data, _ = joinPresenceRaw(t, h, alice, alice.second.DeviceToken,
		"wifi_club", alice.playthrough, "0", randomKey(t), defaultBattleAdvertisement())
	expectStatus(t, "paired device second admission", status, http.StatusConflict, data)
	assertErrorCode(t, "paired device second admission", data, status, "account_online")
	assertAbsentFromBytes(t, "second admission refusal", data, joined.PresenceID, alice.acct.AccountID, alice.acct.DeviceID)
	status, data, _ = joinPresenceRaw(t, h, alice, alice.acct.DeviceToken,
		"colosseum", alice.extraSave, "0", randomKey(t), defaultBattleAdvertisement())
	expectStatus(t, "bound device facility switch", status, http.StatusConflict, data)
	assertErrorCode(t, "bound device facility switch", data, status, "account_online")

	// The paired device discovers only that the account is online;
	// the bound device discovers its own binding.
	own := mustOwnPresence(t, h, alice.second.DeviceToken)
	if own.Presence != nil || !own.AccountOnline {
		t.Fatalf("paired device own presence = %+v, want null with account_online=true", own)
	}
	own = mustOwnPresence(t, h, alice.acct.DeviceToken)
	if own.Presence == nil || own.Presence.PresenceID != joined.PresenceID ||
		own.Presence.PlaythroughID != alice.playthrough || own.Presence.Facility != "union_room" || own.AccountOnline {
		t.Fatalf("bound device own presence = %+v", own)
	}
	own = mustOwnPresence(t, h, bob.acct.DeviceToken)
	if own.Presence != nil || own.AccountOnline {
		t.Fatalf("absent account own presence = %+v, want null with account_online=false", own)
	}

	// Online registration creates no cloud save payload, and
	// ordinary save sync for another playthrough is unaffected by
	// the live presence.
	status, _, _ = getSave(t, h, alice.acct.DeviceToken, alice.playthrough, "")
	if status != http.StatusNotFound {
		t.Fatalf("online playthrough gained cloud bytes: GET save = %d, want 404", status)
	}
	mustPutSave(t, h, alice.acct, alice.extraSave, randomKey(t), saveBody(t, "0", "0", []byte("synced-while-online")))

	// Public views carry the advertised profile but no ownership
	// identifiers, and the own snapshot endpoint is private.
	mustJoinPresence(t, h, bob, "union_room", defaultBattleAdvertisement())
	status, rosterData, roster := listParticipants(t, h, bob, bob.presenceID, "?limit=20")
	expectStatus(t, "bob lists union participants", status, http.StatusOK, rosterData)
	foundAlice := false
	for _, part := range roster.Participants {
		if part.ParticipantID == alice.presenceID {
			foundAlice = true
			if part.Profile.TrainerName != "Ally" || part.GroupID != nil {
				t.Errorf("alice public participant = %+v", part)
			}
		}
	}
	if !foundAlice {
		t.Fatalf("alice missing from bob's union roster: %+v", roster.Participants)
	}
	assertAbsentFromBytes(t, "union roster", rosterData,
		alice.acct.AccountID, alice.acct.DeviceID, alice.playthrough, alice.acct.FriendCode, alice.acct.DeviceToken)
	status, data, _ = getPresenceSnapshot(t, h, bob, alice.presenceID)
	expectStatus(t, "bob reads alice own snapshot", status, http.StatusNotFound, data)
	status, data, snapshot := getPresenceSnapshot(t, h, alice, alice.presenceID)
	expectStatus(t, "alice reads own snapshot", status, http.StatusOK, data)
	if snapshot.Playthrough == nil && snapshot.Own == nil {
		t.Fatalf("own snapshot carries no caller playthrough id: %s", data)
	}

	// Explicit leave is retryable for the known owner ID, stranger
	// attempts are indistinguishable from missing, and switching
	// facility or save requires leave plus a fresh admission.
	status, data = leavePresence(t, h, bob, alice.presenceID)
	expectStatus(t, "stranger leaves alice presence", status, http.StatusNotFound, data)
	status, data = leavePresence(t, h, alice, alice.presenceID)
	expectStatus(t, "alice leaves", status, http.StatusNoContent, data)
	status, data = leavePresence(t, h, alice, alice.presenceID)
	expectStatus(t, "alice leave retry", status, http.StatusNoContent, data)
	own = mustOwnPresence(t, h, alice.acct.DeviceToken)
	if own.Presence != nil || own.AccountOnline {
		t.Fatalf("own presence after leave = %+v, want null/false", own)
	}
	rejoined := mustJoinPresence(t, h, alice, "wifi_club", defaultBattleAdvertisement())
	if rejoined.PresenceID == joined.PresenceID || rejoined.PlazaID != nil {
		t.Fatalf("wifi rejoin = %+v, want a fresh presence without a plaza", rejoined)
	}
	status, data = leavePresence(t, h, alice, alice.presenceID)
	expectStatus(t, "alice leaves wifi presence", status, http.StatusNoContent, data)
	// Switching the online save is a leave plus a fresh admission
	// naming the other playthrough.
	alice.playthrough, alice.extraSave = alice.extraSave, alice.playthrough
	other := mustJoinPresence(t, h, alice, "colosseum", defaultBattleAdvertisement())
	if other.PresenceID == joined.PresenceID {
		t.Fatal("rejoin reused the closed presence ID")
	}
	if other.PlazaID != nil {
		t.Fatalf("colosseum plaza_id = %v, want null", other.PlazaID)
	}
}

func TestPresenceTradeHeadAndTombstoneGuards(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")

	// Register the identity at sequence zero, leave, then stand at
	// sequence three: stale joins lose, the current head joins.
	mustJoinPresence(t, h, alice, "union_room", defaultBattleAdvertisement())
	status, data := leavePresence(t, h, alice, alice.presenceID)
	expectStatus(t, "leave before head checks", status, http.StatusNoContent, data)
	setTradeHead(t, h, alice.acct.AccountID, alice.playthrough, 3, nil)
	status, data, _ = joinPresenceRaw(t, h, alice, alice.acct.DeviceToken,
		"union_room", alice.playthrough, "0", randomKey(t), defaultBattleAdvertisement())
	expectStatus(t, "join behind trade head", status, http.StatusConflict, data)
	assertErrorCode(t, "join behind trade head", data, status, "trade_history_conflict")
	status, data, atHead := joinPresenceRaw(t, h, alice, alice.acct.DeviceToken,
		"union_room", alice.playthrough, "3", randomKey(t), defaultBattleAdvertisement())
	expectStatus(t, "join at trade head", status, http.StatusCreated, data)
	alice.presenceID = atHead.PresenceID
	status, data = leavePresence(t, h, alice, alice.presenceID)
	expectStatus(t, "leave at head", status, http.StatusNoContent, data)

	// A pending trade blocks that playthrough from entering.
	activeID := uuidpkg.New().String()
	setTradeHead(t, h, alice.acct.AccountID, alice.playthrough, 3, &activeID)
	status, data, _ = joinPresenceRaw(t, h, alice, alice.acct.DeviceToken,
		"union_room", alice.playthrough, "3", randomKey(t), defaultBattleAdvertisement())
	expectStatus(t, "join with pending trade", status, http.StatusConflict, data)
	assertErrorCode(t, "join with pending trade", data, status, "trade_pending")
	setTradeHead(t, h, alice.acct.AccountID, alice.playthrough, 3, nil)

	// A tombstoned save identity can never come back online, and
	// the refusal creates no phase of online identity row beyond
	// what already exists.
	tombstone := alice.extraSave
	mustPutSave(t, h, alice.acct, tombstone, randomKey(t), saveBody(t, "0", "0", []byte("doomed")))
	status, data = deleteSaveDo(t, h, alice.acct.DeviceToken, tombstone, randomKey(t), deleteBody(t, "1", "0"))
	expectStatus(t, "delete save for tombstone case", status, http.StatusOK, data)
	status, data, _ = joinPresenceRaw(t, h, alice, alice.acct.DeviceToken,
		"union_room", tombstone, "0", randomKey(t), defaultBattleAdvertisement())
	expectStatus(t, "join tombstoned playthrough", status, http.StatusConflict, data)
}

func TestPresenceConcurrentAdmissionRace(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")
	alice.pairSecondDevice(t, h, "alice-tablet")

	type outcome struct {
		status int
		body   []byte
	}
	results := make(chan outcome, 2)
	var wg sync.WaitGroup
	for _, attempt := range []struct {
		token    string
		facility string
	}{
		{alice.acct.DeviceToken, "union_room"},
		{alice.second.DeviceToken, "wifi_club"},
	} {
		wg.Add(1)
		go func(token, facility string) {
			defer wg.Done()
			body := joinBody(facility, alice.playthrough, "0", alice.trainer, defaultBattleAdvertisement())
			status, _, data, err := h.doRaw(http.MethodPost, "/v1/presences", body,
				mutationHeaders(token, h.epoch, randomKey(t)))
			if err != nil {
				results <- outcome{status: -1, body: []byte(err.Error())}
				return
			}
			results <- outcome{status: status, body: data}
		}(attempt.token, attempt.facility)
	}
	wg.Wait()
	close(results)
	wins, conflicts := 0, 0
	for outcome := range results {
		switch outcome.status {
		case http.StatusCreated:
			wins++
		case http.StatusConflict:
			conflicts++
			assertErrorCode(t, "losing admission", outcome.body, outcome.status, "account_online")
		default:
			t.Fatalf("admission race outcome = %d (%s), want one 201 and one 409", outcome.status, outcome.body)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("admission race wins=%d conflicts=%d, want exactly 1/1", wins, conflicts)
	}
}

func TestPresenceRevocationReleasesAdmission(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")
	alice.pairSecondDevice(t, h, "alice-tablet")
	mustJoinPresence(t, h, alice, "union_room", defaultBattleAdvertisement())

	// The paired device revokes the bound device; the revoked
	// token loses all online access and the account fence is
	// released for a fresh admission on the surviving device.
	status, _, data := onlineDo(t, h, http.MethodDelete, "/v1/devices/"+alice.acct.DeviceID, nil,
		mutationHeaders(alice.second.DeviceToken, h.epoch, randomKey(t)))
	expectStatus(t, "revoke bound device", status, http.StatusNoContent, data)
	status, _, _ = getOwnPresence(t, h, alice.acct.DeviceToken)
	if status != http.StatusUnauthorized {
		t.Fatalf("revoked device own presence = %d, want 401", status)
	}
	own := mustOwnPresence(t, h, alice.second.DeviceToken)
	if own.Presence != nil || own.AccountOnline {
		t.Fatalf("surviving device own presence after revoke = %+v, want null/false", own)
	}
	status, data, _ = joinPresenceRaw(t, h, alice, alice.second.DeviceToken,
		"wifi_club", alice.playthrough, "0", randomKey(t), defaultBattleAdvertisement())
	expectStatus(t, "join on surviving device after revoke", status, http.StatusCreated, data)
}

func TestPresenceValidationBoundaries(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")
	valid := func() []byte {
		return joinBody("union_room", alice.playthrough, "0", "Ally", defaultBattleAdvertisement())
	}
	post := func(body []byte, headers map[string]string) (int, []byte) {
		status, _, data := onlineDo(t, h, http.MethodPost, "/v1/presences", body, headers)
		return status, data
	}
	key := func() map[string]string { return mutationHeaders(alice.acct.DeviceToken, h.epoch, randomKey(t)) }

	status, data := post(valid(), readHeaders(alice.acct.DeviceToken))
	expectStatus(t, "join without epoch header", status, http.StatusConflict, data)
	assertErrorCode(t, "join without epoch header", data, status, "recovery_epoch_changed")
	status, data = post(valid(), mutationHeaders("", h.epoch, randomKey(t)))
	expectStatus(t, "join without token", status, http.StatusUnauthorized, data)

	badGameBody, err := json.Marshal(map[string]any{
		"facility":       "union_room",
		"playthrough_id": alice.playthrough,
		"trade_seq":      "0",
		"profile":        map[string]string{"game_id": "bad game!", "trainer_name": "Ally", "avatar_id": "avatar-01"},
		"advertisement":  defaultBattleAdvertisement(),
	})
	if err != nil {
		t.Fatal(err)
	}
	badBodies := map[string][]byte{
		"unknown facility":    joinBody("moon_room", alice.playthrough, "0", "Ally", defaultBattleAdvertisement()),
		"non-canonical save":  joinBody("union_room", strings.ToUpper(alice.playthrough), "0", "Ally", defaultBattleAdvertisement()),
		"negative trade seq":  joinBody("union_room", alice.playthrough, "-1", "Ally", defaultBattleAdvertisement()),
		"padded trade seq":    joinBody("union_room", alice.playthrough, "01", "Ally", defaultBattleAdvertisement()),
		"empty trainer":       joinBody("union_room", alice.playthrough, "0", "", defaultBattleAdvertisement()),
		"long trainer":        joinBody("union_room", alice.playthrough, "0", strings.Repeat("x", 33), defaultBattleAdvertisement()),
		"control trainer":     joinBody("union_room", alice.playthrough, "0", "bad\x01name", defaultBattleAdvertisement()),
		"bad game identifier": badGameBody,
	}
	for name, body := range badBodies {
		status, data = post(body, key())
		if status != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400 (body: %s)", name, status, data)
		}
	}
	// No rejected attempt consumed the account's one admission.
	own := mustOwnPresence(t, h, alice.acct.DeviceToken)
	if own.Presence != nil {
		t.Fatalf("rejected joins created a presence: %+v", own.Presence)
	}
}

func TestPresenceFixtureJoinBodyIsSynthetic(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "protocol", "online", "presence-join.request.json")) // #nosec G304 -- test-only fixture path
	if err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"ptd_", "ptr_", "ptp_"} {
		if strings.Contains(string(data), prefix) {
			t.Fatalf("presence fixture contains credential-shaped material")
		}
	}
	var fixture map[string]any
	decodeInto(t, data, &fixture)
	if fixture["facility"] != "union_room" || fixture["trade_seq"] != "0" {
		t.Fatalf("presence fixture shape = %v", fixture)
	}

	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")
	fixture["playthrough_id"] = alice.playthrough
	profile := fixture["profile"].(map[string]any)
	profile["trainer_name"] = alice.trainer
	body, err := json.Marshal(fixture)
	if err != nil {
		t.Fatal(err)
	}
	status, _, data2 := onlineDo(t, h, http.MethodPost, "/v1/presences", body, mutationHeaders(alice.acct.DeviceToken, h.epoch, randomKey(t)))
	expectStatus(t, "fixture-shaped join", status, http.StatusCreated, data2)
}

// A manually advanced clock drives lease and deadline behavior
// deterministically; the server reads time only through this seam
// for online state.

type onlineFakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *onlineFakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *onlineFakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func installOnlineClock(h *svcHandle) *onlineFakeClock {
	clock := &onlineFakeClock{now: time.Now()}
	h.srv.setNow(clock.Now)
	return clock
}

func principalOf(t *testing.T, h *svcHandle, token string) principal {
	t.Helper()
	p, err := h.srv.authenticate(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPresenceLeaseHeartbeatAndExpiry(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	clock := installOnlineClock(h)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")

	joinKey := randomKey(t)
	joinBodyBytes := joinBody("union_room", alice.playthrough, "0", alice.trainer, defaultBattleAdvertisement())
	status, data, joined := joinPresenceExact(t, h, alice.acct.DeviceToken, joinBodyBytes, joinKey)
	expectStatus(t, "join for lease checks", status, http.StatusCreated, data)
	alice.presenceID = joined.PresenceID

	// A poll just inside each window refreshes the lease, so total
	// elapsed time may exceed one window without expiring.
	clock.Advance(119 * time.Second)
	resp := pollEventsOnce(t, h, alice, "0", 0)
	_ = resp
	clock.Advance(119 * time.Second)
	own := mustOwnPresence(t, h, alice.acct.DeviceToken)
	if own.Presence == nil {
		t.Fatal("presence expired despite a poll 119s ago")
	}
	// A valid short command also refreshes.
	clock.Advance(119 * time.Second)
	mustSetAdvertisement(t, h, alice, defaultBattleAdvertisement())
	clock.Advance(119 * time.Second)
	own = mustOwnPresence(t, h, alice.acct.DeviceToken)
	if own.Presence == nil {
		t.Fatal("presence expired despite an advertisement command 119s ago")
	}

	// Silence past the lease window ends the presence for good:
	// the same-key join cannot replay a dead admission.
	clock.Advance(121 * time.Second)
	own = mustOwnPresence(t, h, alice.acct.DeviceToken)
	if own.Presence != nil || own.AccountOnline {
		t.Fatalf("own presence after lease expiry = %+v, want null/false", own)
	}
	status, data, _ = joinPresenceExact(t, h, alice.acct.DeviceToken, joinBodyBytes, joinKey)
	expectStatus(t, "replay of expired join", status, http.StatusConflict, data)
	assertErrorCode(t, "replay of expired join", data, status, "presence_expired")

	// A fresh key admits a brand-new presence on the same device
	// and playthrough; the expired ID never revives.
	status, data, rejoined := joinPresenceRaw(t, h, alice, alice.acct.DeviceToken,
		"union_room", alice.playthrough, "0", randomKey(t), defaultBattleAdvertisement())
	expectStatus(t, "fresh join after expiry", status, http.StatusCreated, data)
	if rejoined.PresenceID == joined.PresenceID {
		t.Fatal("fresh join revived the expired presence ID")
	}
	alice.presenceID = rejoined.PresenceID
	status, data, _ = getPresenceSnapshot(t, h, alice, joined.PresenceID)
	if status == http.StatusOK {
		t.Fatalf("expired presence snapshot readable again: %s", data)
	}
}

func TestOnlineSessionReservationLifecycle(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")
	alice.pairSecondDevice(t, h, "alice-tablet")
	bob := newOnlinePlayer(t, h, "Bob", "bob-phone", "Bobby")
	carol := newOnlinePlayer(t, h, "Carol", "carol-phone", "Carly")
	mustJoinPresence(t, h, alice, "union_room", tradeAdvertisementMap("gen4-trade-v1"))
	mustJoinPresence(t, h, bob, "union_room", tradeAdvertisementMap("gen4-trade-v1"))

	frozen := startFrozenPair(t, h, alice, bob, "union_room", "trade", "trade", "private")
	pAlice := principalOf(t, h, alice.acct.DeviceToken)
	pBob := principalOf(t, h, bob.acct.DeviceToken)
	pCarol := principalOf(t, h, carol.acct.DeviceToken)

	// Exact-device lease touches only work for the bound device.
	if err := h.srv.touchPresence(pAlice, alice.presenceID); err != nil {
		t.Fatalf("touch own presence: %v", err)
	}
	if err := h.srv.touchPresence(pAlice, bob.presenceID); err == nil {
		t.Fatal("alice touched bob's presence")
	}
	if err := h.srv.touchPresence(pCarol, alice.presenceID); err == nil {
		t.Fatal("stranger touched alice's presence")
	}

	// The member binding is exact, ordered, and detached.
	binding, err := h.srv.sessionForMember(pAlice, frozen.sessionID)
	if err != nil {
		t.Fatalf("sessionForMember: %v", err)
	}
	if binding.Contract.ID != frozen.contractID || binding.CallerSeat != 0 || len(binding.Members) != 2 {
		t.Fatalf("binding contract/seat/members = %+v", binding)
	}
	self := binding.Members[binding.CallerSeat]
	if self.Seat != 0 || self.AccountID != alice.acct.AccountID || self.DeviceID != alice.acct.DeviceID ||
		self.PlaythroughID != alice.playthrough || self.PresenceID != alice.presenceID {
		t.Fatalf("caller binding = %+v", self)
	}
	if binding.Members[1].AccountID != bob.acct.AccountID || binding.Members[1].PresenceID != bob.presenceID {
		t.Fatalf("peer binding = %+v", binding.Members[1])
	}
	binding.Members[0].AccountID = "mutated"
	again, err := h.srv.sessionForMember(pAlice, frozen.sessionID)
	if err != nil || again.Members[0].AccountID != alice.acct.AccountID {
		t.Fatalf("binding is not detached: %+v err=%v", again.Members, err)
	}
	if _, err := h.srv.sessionForMember(pCarol, frozen.sessionID); err == nil {
		t.Fatal("non-member obtained a session binding")
	}
	if _, err := h.srv.sessionForMember(pAlice, "00000000-0000-4000-8000-0000000000aa"); err == nil {
		t.Fatal("binding minted for an unknown session")
	}

	// One immutable reservation per operation; retries replay,
	// rivals conflict, and a foreign contract never reserves.
	op1 := randomKey(t)
	res1, err := h.srv.reserveSessionOperation(pAlice, frozen.sessionID, frozen.contractID, frozen.revision, op1)
	if err != nil {
		t.Fatalf("reserve first operation: %v", err)
	}
	if res1.ReservationID == "" || res1.OperationID != op1 || res1.SessionID != frozen.sessionID {
		t.Fatalf("reservation = %+v", res1)
	}
	retry, err := h.srv.reserveSessionOperation(pAlice, frozen.sessionID, frozen.contractID, frozen.revision, op1)
	if err != nil || retry.ReservationID != res1.ReservationID {
		t.Fatalf("reservation retry = %+v err=%v, want the same reservation", retry, err)
	}
	_, err = h.srv.reserveSessionOperation(pBob, frozen.sessionID, frozen.contractID, frozen.revision, randomKey(t))
	if apiErr := asAPIError(err); err == nil || apiErr.Code != "session_busy" {
		t.Fatalf("competing reservation err = %v, want session_busy", err)
	}
	_, err = h.srv.reserveSessionOperation(pCarol, frozen.sessionID, frozen.contractID, frozen.revision, randomKey(t))
	if err == nil {
		t.Fatal("non-member reserved an operation")
	}
	_, err = h.srv.reserveSessionOperation(pAlice, frozen.sessionID, "00000000-0000-4000-8000-0000000000bb", frozen.revision, randomKey(t))
	if err == nil {
		t.Fatal("reservation minted against a foreign contract")
	}

	// Reserved events reach every frozen member and only with the
	// exact reservation; bare browse events cannot jump a live
	// reservation either.
	bobHead := ownLastEventSeq(t, h, bob)
	if err := h.srv.publishSessionEvent(binding, &res1, "synthetic_tick", []byte(`{"n":1}`)); err != nil {
		t.Fatalf("publish reserved event: %v", err)
	}
	delivered := pollEventsOnce(t, h, bob, bobHead, 0)
	if tick := findEvent(delivered, "synthetic_tick"); tick == nil {
		t.Fatalf("reserved event not delivered to peer: %+v", delivered.Events)
	}
	if err := h.srv.publishSessionEvent(binding, nil, "synthetic_tick", []byte(`{"n":2}`)); err == nil {
		t.Fatal("browse event published over a live reservation")
	}
	tampered := res1
	tampered.OperationID = randomKey(t)
	if err := h.srv.publishSessionEvent(binding, &tampered, "synthetic_tick", []byte(`{"n":3}`)); err == nil {
		t.Fatal("event published with a tampered reservation")
	}

	// Finishing the round clears only the reservation: the
	// activity and both social presences live on for the next
	// round under a fresh operation identity.
	if err := h.srv.finishSessionOperation(res1, []byte(`{"terminal":1}`)); err != nil {
		t.Fatalf("finish first operation: %v", err)
	}
	status, data, view := getSession(t, h, alice, frozen.sessionID)
	expectStatus(t, "session after round finish", status, http.StatusOK, data)
	if view.State != "active" || view.OperationID != nil {
		t.Fatalf("session after round finish = %+v, want active with no operation", view)
	}
	own := mustOwnPresence(t, h, alice.acct.DeviceToken)
	if own.Presence == nil || own.Presence.SessionID == nil || *own.Presence.SessionID != frozen.sessionID {
		t.Fatalf("presence lost after round finish: %+v", own.Presence)
	}
	op2 := randomKey(t)
	res2, err := h.srv.reserveSessionOperation(pBob, frozen.sessionID, frozen.contractID, frozen.revision, op2)
	if err != nil {
		t.Fatalf("reserve second operation: %v", err)
	}
	if res2.ReservationID == res1.ReservationID {
		t.Fatal("second round reused the first reservation identity")
	}
	if err := h.srv.finishSessionOperation(res1, []byte(`{"terminal":1}`)); err == nil {
		t.Fatal("stale reservation finished the new round")
	}
	_, err = h.srv.reserveSessionOperation(pAlice, frozen.sessionID, frozen.contractID, frozen.revision, randomKey(t))
	if apiErr := asAPIError(err); err == nil || apiErr.Code != "session_busy" {
		t.Fatalf("third reservation during second round err = %v, want session_busy", err)
	}
	if err := h.srv.releaseSessionReservation(res2); err != nil {
		t.Fatalf("release uninstalled reservation: %v", err)
	}
	op3 := randomKey(t)
	res3, err := h.srv.reserveSessionOperation(pAlice, frozen.sessionID, frozen.contractID, frozen.revision, op3)
	if err != nil {
		t.Fatalf("reserve after release: %v", err)
	}

	// Closing fences the account until the concrete cleanup
	// proves safe; unsafe or ambiguous cleanup finalizes nothing.
	work, err := h.srv.closeSession(frozen.sessionID, "user_leave")
	if err != nil {
		t.Fatalf("close session: %v", err)
	}
	if work.SessionID != frozen.sessionID || work.Kind != "trade" || work.Reason != "user_leave" ||
		work.Reservation == nil || work.Reservation.OperationID != op3 {
		t.Fatalf("close work = %+v", work)
	}
	if _, err := h.srv.closeSession(frozen.sessionID, "user_leave"); err == nil {
		t.Fatal("second close of a closing session succeeded")
	}
	status, data, view = getSession(t, h, alice, frozen.sessionID)
	expectStatus(t, "closing session view", status, http.StatusOK, data)
	if view.State != "closing" {
		t.Fatalf("session state = %q, want closing", view.State)
	}
	status, data, _ = joinPresenceRaw(t, h, alice, alice.second.DeviceToken,
		"wifi_club", alice.playthrough, "0", randomKey(t), defaultBattleAdvertisement())
	expectStatus(t, "second device during close fence", status, http.StatusConflict, data)
	assertErrorCode(t, "second device during close fence", data, status, "account_online")

	// Cleanup runs outside the manager lock: re-entering the
	// manager from the dispatch path completes instead of
	// deadlocking, and answering unsafe leaves the fence in place.
	if err := h.srv.touchPresence(pAlice, alice.presenceID); err != nil {
		t.Fatalf("manager re-entry during cleanup dispatch: %v", err)
	}
	status, data, _ = joinPresenceRaw(t, h, alice, alice.second.DeviceToken,
		"wifi_club", alice.playthrough, "0", randomKey(t), defaultBattleAdvertisement())
	expectStatus(t, "second device while cleanup unsafe", status, http.StatusConflict, data)
	if err := h.srv.finalizeSessionClose(work); err != nil {
		t.Fatalf("finalize safe close: %v", err)
	}
	status, data, view = getSession(t, h, bob, frozen.sessionID)
	expectStatus(t, "finalized session view", status, http.StatusOK, data)
	if view.State != "closed" {
		t.Fatalf("session state = %q, want closed", view.State)
	}
	for _, p := range []*onlinePlayer{alice, bob} {
		own = mustOwnPresence(t, h, p.acct.DeviceToken)
		if own.Presence == nil || own.Presence.SessionID != nil {
			t.Fatalf("presence after finalized close = %+v, want live and idle", own.Presence)
		}
	}
	if err := h.srv.publishSessionEvent(binding, &res3, "synthetic_tick", []byte(`{}`)); err == nil {
		t.Fatal("event published into a finalized session")
	}
	// The released members can negotiate a fresh session at once.
	fresh := createPairGroup(t, h, alice, bob, "trade", "trade")
	status, data = removeGroupMember(t, h, alice, fresh, alice.presenceID)
	expectStatus(t, "disband fresh pair group", status, http.StatusNoContent, data)
}

func TestOnlineBattleFinishReturnsPresences(t *testing.T) {
	h, accounts := createAccountsBatched(t, startSvc(t, t.TempDir(), nil), [][2]string{
		{"Leader", "leader-phone"},
		{"Second", "second-phone"},
		{"Third", "third-phone"},
		{"Fourth", "fourth-phone"},
	})
	players := make([]*onlinePlayer, 4)
	for i, acct := range accounts {
		players[i] = &onlinePlayer{
			acct: acct, playthrough: uuidpkg.New().String(),
			extraSave: uuidpkg.New().String(), trainer: "Battler",
		}
		mustJoinPresence(t, h, players[i], "colosseum", defaultBattleAdvertisement())
	}
	frozen := startFrozenPublic(t, h, players[0], players[1:], "colosseum", "battle", "multi")
	pLeader := principalOf(t, h, players[0].acct.DeviceToken)
	binding, err := h.srv.sessionForMember(pLeader, frozen.sessionID)
	if err != nil {
		t.Fatalf("battle binding: %v", err)
	}
	if binding.CallerSeat != 0 || len(binding.Members) != 4 {
		t.Fatalf("battle binding = %+v", binding)
	}
	reservation, err := h.srv.reserveSessionOperation(pLeader, frozen.sessionID, frozen.contractID, frozen.revision, randomKey(t))
	if err != nil {
		t.Fatalf("reserve battle: %v", err)
	}
	if err := h.srv.publishSessionEvent(binding, &reservation, "synthetic_battle_tick", []byte(`{"phase":"open"}`)); err != nil {
		t.Fatalf("publish battle event: %v", err)
	}
	if err := h.srv.finishSessionOperation(reservation, []byte(`{"terminal":"battle-complete"}`)); err != nil {
		t.Fatalf("finish battle: %v", err)
	}
	// An exact repeat finish is a no-op while the close is
	// retained, never a second terminal event or a reopening.
	if err := h.srv.finishSessionOperation(reservation, []byte(`{"terminal":"battle-complete"}`)); err != nil {
		t.Fatalf("repeat battle finish: %v", err)
	}
	for _, p := range players {
		status, data, view := getSession(t, h, p, frozen.sessionID)
		expectStatus(t, "finished battle session view", status, http.StatusOK, data)
		if view.State != "closed" {
			t.Fatalf("battle session state = %q, want closed", view.State)
		}
		own := mustOwnPresence(t, h, p.acct.DeviceToken)
		if own.Presence == nil || own.Presence.SessionID != nil || own.Presence.Facility != "colosseum" {
			t.Fatalf("presence after battle finish = %+v, want live idle colosseum presence", own.Presence)
		}
	}
	status, data, roster := listParticipants(t, h, players[0], players[0].presenceID, "?limit=20")
	expectStatus(t, "colosseum roster after battle", status, http.StatusOK, data)
	for _, part := range roster.Participants {
		if part.Status != "available" {
			t.Errorf("participant %s status = %q after battle, want available", part.ParticipantID, part.Status)
		}
	}
}
