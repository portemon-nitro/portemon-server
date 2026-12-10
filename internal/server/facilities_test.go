package server

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"
	"time"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

type onlineFriendRow struct {
	FriendCode  string           `json:"friend_code"`
	DisplayName string           `json:"display_name"`
	Participant *participantView `json:"participant"`
}

type onlineFriendsResponse struct {
	Friends   []onlineFriendRow `json:"friends"`
	NextAfter *string           `json:"next_after"`
}

func listOnlineFriends(t *testing.T, h *svcHandle, p *onlinePlayer, presenceID, query string) (int, []byte, onlineFriendsResponse) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodGet, "/v1/presences/"+presenceID+"/friends"+query, nil, readHeaders(p.acct.DeviceToken))
	var resp onlineFriendsResponse
	if status == http.StatusOK {
		decodeInto(t, data, &resp)
	}
	return status, data, resp
}

func registerMutual(t *testing.T, h *svcHandle, a, b *onlinePlayer) {
	t.Helper()
	status, data, _ := putFriend(t, h, a.acct.DeviceToken, b.acct.FriendCode)
	expectStatus(t, "register friend", status, http.StatusOK, data)
	status, data, _ = putFriend(t, h, b.acct.DeviceToken, a.acct.FriendCode)
	expectStatus(t, "register friend back", status, http.StatusOK, data)
}

func findOnlineFriendRow(rows []onlineFriendRow, code string) *onlineFriendRow {
	for i := range rows {
		if rows[i].FriendCode == code {
			return &rows[i]
		}
	}
	return nil
}

func ownPlazaSlot(t *testing.T, h *svcHandle, p *onlinePlayer) *int {
	t.Helper()
	status, data, snapshot := getPresenceSnapshot(t, h, p, p.presenceID)
	expectStatus(t, "own presence snapshot", status, http.StatusOK, data)
	return snapshot.Presence.PlazaSlot
}

func TestFacilityUnionPlazaSharding(t *testing.T) {
	names := make([][2]string, 0, 19)
	for i := 1; i <= 19; i++ {
		names = append(names, [2]string{fmt.Sprintf("Player%02d", i), fmt.Sprintf("player%02d-phone", i)})
	}
	h, accounts := createAccountsBatched(t, startSvc(t, t.TempDir(), nil), names)

	players := make([]*onlinePlayer, 19)
	joins := make([]presenceJoinResponse, 19)
	for i, acct := range accounts {
		players[i] = &onlinePlayer{
			acct:        acct,
			playthrough: uuidpkg.New().String(),
			extraSave:   uuidpkg.New().String(),
			trainer:     fmt.Sprintf("Trainer%02d", i+1),
		}
		// Only the first seventeen join here; the last two are
		// admitted by the later slot-reuse steps below.
		if i < 17 {
			joins[i] = mustJoinPresence(t, h, players[i], "union_room", defaultBattleAdvertisement())
		}
	}

	// Sixteen seats fill the first shard deterministically; the
	// seventeenth client opens a second shard at slot zero.
	firstPlaza := *joins[0].PlazaID
	slots := map[int]bool{}
	for i := 0; i < 16; i++ {
		if joins[i].PlazaID == nil || *joins[i].PlazaID != firstPlaza {
			t.Fatalf("player %d plaza = %v, want shared shard %q", i+1, joins[i].PlazaID, firstPlaza)
		}
		slot := ownPlazaSlot(t, h, players[i])
		if slot == nil || *slot < 0 || *slot > 15 || slots[*slot] {
			t.Fatalf("player %d slot = %v, want a unique slot in 0..15", i+1, slot)
		}
		slots[*slot] = true
	}
	if joins[16].PlazaID == nil || *joins[16].PlazaID == firstPlaza {
		t.Fatalf("17th player plaza = %v, want a second shard", joins[16].PlazaID)
	}
	if slot := ownPlazaSlot(t, h, players[16]); slot == nil || *slot != 0 {
		t.Fatalf("17th player slot = %v, want 0", slot)
	}

	// Rosters never cross shard boundaries and omit the viewer.
	status, data, roster := listParticipants(t, h, players[0], players[0].presenceID, "?limit=20")
	expectStatus(t, "first shard roster", status, http.StatusOK, data)
	if len(roster.Participants) != 15 {
		t.Fatalf("first shard roster size = %d, want 15 (body: %s)", len(roster.Participants), data)
	}
	for _, part := range roster.Participants {
		if part.ParticipantID == players[0].presenceID || part.ParticipantID == players[16].presenceID {
			t.Errorf("roster contains self or cross-shard peer: %+v", part)
		}
		if part.PlazaSlot == nil {
			t.Errorf("shard participant without slot: %+v", part)
		}
	}
	status, data, roster = listParticipants(t, h, players[16], players[16].presenceID, "?limit=20")
	expectStatus(t, "second shard roster", status, http.StatusOK, data)
	if len(roster.Participants) != 0 {
		t.Fatalf("second shard roster size = %d, want 0", len(roster.Participants))
	}

	// Paging walks the shard in stable order with an exclusive
	// cursor; malformed limits and cursors are refused.
	status, data, page := listParticipants(t, h, players[0], players[0].presenceID, "")
	expectStatus(t, "default page", status, http.StatusOK, data)
	if len(page.Participants) != 10 || page.NextAfter == nil {
		t.Fatalf("default page = %d rows next=%v, want 10 rows with cursor", len(page.Participants), page.NextAfter)
	}
	status, data, page2 := listParticipants(t, h, players[0], players[0].presenceID, "?after="+*page.NextAfter)
	expectStatus(t, "second page", status, http.StatusOK, data)
	if len(page2.Participants) != 5 || page2.NextAfter != nil {
		t.Fatalf("second page = %d rows next=%v, want 5 rows without cursor", len(page2.Participants), page2.NextAfter)
	}
	seen := map[string]bool{}
	for _, part := range append(page.Participants, page2.Participants...) {
		if seen[part.ParticipantID] {
			t.Fatalf("paging repeated participant %s", part.ParticipantID)
		}
		seen[part.ParticipantID] = true
	}
	for _, query := range []string{"?limit=0", "?limit=21", "?limit=abc", "?after=not-a-uuid"} {
		status, data, _ = listParticipants(t, h, players[0], players[0].presenceID, query)
		if status != http.StatusBadRequest {
			t.Errorf("participants %s: status = %d, want 400 (body: %s)", query, status, data)
		}
	}

	// A freed slot is the lowest free slot of the same shard, and
	// the recycled slot never recycles the participant identity.
	leaverSlot := ownPlazaSlot(t, h, players[1])
	leaverPresence := players[1].presenceID
	status, data = leavePresence(t, h, players[1], leaverPresence)
	expectStatus(t, "shard member leaves", status, http.StatusNoContent, data)
	status, data, _ = listParticipants(t, h, players[0], players[0].presenceID, "?limit=20")
	expectStatus(t, "roster after leave", status, http.StatusOK, data)
	join18 := mustJoinPresence(t, h, players[17], "union_room", defaultBattleAdvertisement())
	if join18.PlazaID == nil || *join18.PlazaID != firstPlaza {
		t.Fatalf("18th player plaza = %v, want the first shard with the freed seat", join18.PlazaID)
	}
	if slot := ownPlazaSlot(t, h, players[17]); slot == nil || leaverSlot == nil || *slot != *leaverSlot {
		t.Fatalf("18th player slot = %v, want freed slot %v", slot, leaverSlot)
	}
	if players[17].presenceID == leaverPresence {
		t.Fatal("reused slot reused the departed participant identity")
	}

	// Cross-shard targeting is indistinguishable from a missing
	// participant, while same-shard pairing works.
	status, data = createGroupForTarget(t, h, players[0], "union_room", "trade", "trade", "private", players[16].presenceID)
	if status != http.StatusNotFound {
		t.Fatalf("cross-shard group create = %d, want 404 (body: %s)", status, data)
	}
	groupID := createPairGroup(t, h, players[0], players[2], "trade", "trade")
	status, data = leavePresence(t, h, players[0], players[0].presenceID)
	expectStatus(t, "leader leaves to abandon pair group", status, http.StatusNoContent, data)
	status, _, _ = getGroupSnapshot(t, h, players[2], groupID)
	if status != http.StatusNotFound {
		t.Fatalf("abandoned pair group still readable = %d, want 404", status)
	}

	// An emptied shard is destroyed rather than remembered.
	status, data = leavePresence(t, h, players[16], players[16].presenceID)
	expectStatus(t, "second shard empties", status, http.StatusNoContent, data)
	join19 := mustJoinPresence(t, h, players[18], "union_room", defaultBattleAdvertisement())
	if join19.PlazaID == nil || *join19.PlazaID == *joins[16].PlazaID {
		t.Fatalf("19th player plaza = %v, want a fresh shard, not the destroyed one", join19.PlazaID)
	}
}

func TestFacilityWiFiClubMutualProjection(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "bob-phone", "Bobby")
	carol := newOnlinePlayer(t, h, "Carol", "carol-phone", "Carly")
	dave := newOnlinePlayer(t, h, "Dave", "dave-phone", "Davey")
	erin := newOnlinePlayer(t, h, "Erin", "erin-phone", "Eriny")

	registerMutual(t, h, alice, bob)
	// One-way registration from Alice toward Carol only.
	status, data, _ := putFriend(t, h, alice.acct.DeviceToken, carol.acct.FriendCode)
	expectStatus(t, "alice registers carol one-way", status, http.StatusOK, data)
	registerMutual(t, h, alice, erin)

	mustJoinPresence(t, h, alice, "wifi_club", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "wifi_club", defaultBattleAdvertisement())
	mustJoinPresence(t, h, carol, "wifi_club", defaultBattleAdvertisement())
	mustJoinPresence(t, h, dave, "wifi_club", defaultBattleAdvertisement())
	mustJoinPresence(t, h, erin, "union_room", defaultBattleAdvertisement())

	status, data, friends := listOnlineFriends(t, h, alice, alice.presenceID, "")
	expectStatus(t, "alice wifi friend roster", status, http.StatusOK, data)
	if findOnlineFriendRow(friends.Friends, carol.acct.FriendCode) != nil {
		t.Fatalf("one-way registration projected as a club friend: %+v", friends.Friends)
	}
	if findOnlineFriendRow(friends.Friends, dave.acct.FriendCode) != nil {
		t.Fatalf("unregistered account projected as a club friend: %+v", friends.Friends)
	}
	bobRow := findOnlineFriendRow(friends.Friends, bob.acct.FriendCode)
	if bobRow == nil || bobRow.Participant == nil || bobRow.Participant.ParticipantID != bob.presenceID ||
		bobRow.DisplayName != "Bob" {
		t.Fatalf("bob club row = %+v, want his live wifi participant", bobRow)
	}
	erinRow := findOnlineFriendRow(friends.Friends, erin.acct.FriendCode)
	if erinRow == nil || erinRow.Participant != nil {
		t.Fatalf("erin club row = %+v, want mutual row with null participant while she is in the union room", erinRow)
	}
	assertAbsentFromBytes(t, "wifi roster", data,
		carol.acct.AccountID, carol.presenceID, erin.presenceID, erin.playthrough)
	// The roster is sorted by friend code, the durable account code.
	for i := 1; i < len(friends.Friends); i++ {
		if friends.Friends[i-1].FriendCode >= friends.Friends[i].FriendCode {
			t.Fatalf("wifi roster not sorted by friend code: %+v", friends.Friends)
		}
	}

	// The public participants endpoint does not apply here.
	status, data, _ = listParticipants(t, h, alice, alice.presenceID, "")
	expectStatus(t, "wifi public participants", status, http.StatusConflict, data)

	// Friend-code sharing is a targeted command to a visible peer.
	shareBody, err := json.Marshal(map[string]string{"recipient_id": carol.presenceID})
	if err != nil {
		t.Fatal(err)
	}
	status, data = postFriendCodeShare(t, h, alice, shareBody)
	expectStatus(t, "share code with non-mutual peer", status, http.StatusNotFound, data)
	shareBody, err = json.Marshal(map[string]string{"recipient_id": erin.presenceID})
	if err != nil {
		t.Fatal(err)
	}
	status, data = postFriendCodeShare(t, h, alice, shareBody)
	expectStatus(t, "share code with peer in another facility", status, http.StatusNotFound, data)
	shareBody, err = json.Marshal(map[string]string{"recipient_id": bob.presenceID})
	if err != nil {
		t.Fatal(err)
	}
	status, data = postFriendCodeShare(t, h, alice, shareBody)
	expectStatus(t, "share code with visible mutual peer", status, http.StatusNoContent, data)
	events := pollEventsUntil(t, h, bob, "", "friend_code_shared", 5*time.Second)
	shared := findEvent(events, "friend_code_shared")
	if shared == nil {
		t.Fatalf("bob received no friend_code_shared event: %+v", events.Events)
	}
	if shared.Payload["friend_code"] != alice.acct.FriendCode || shared.Payload["from_participant_id"] != alice.presenceID {
		t.Fatalf("shared event payload = %+v", shared.Payload)
	}
	assertAbsentFromBytes(t, "shared event", mustMarshal(t, shared.Payload),
		alice.acct.AccountID, alice.acct.DeviceID, alice.playthrough)
	// Carol never receives the targeted share.
	carolEvents := pollEventsOnce(t, h, carol, "0", 0)
	if findEvent(carolEvents, "friend_code_shared") != nil {
		t.Fatalf("non-target received a friend code share: %+v", carolEvents.Events)
	}

	// Removing the mutual edge by the applicant cancels a pending
	// application and removes the club row immediately.
	groupID := createPublicGroup(t, h, alice, "wifi_club", "battle", "single")
	reqID := applyToGroup(t, h, bob, groupID)
	status, data = deleteFriendEdge(t, h, bob, alice.acct.FriendCode)
	expectStatus(t, "bob removes alice", status, http.StatusNoContent, data)
	status, data, friends = listOnlineFriends(t, h, alice, alice.presenceID, "")
	expectStatus(t, "alice roster after removal", status, http.StatusOK, data)
	if findOnlineFriendRow(friends.Friends, bob.acct.FriendCode) != nil {
		t.Fatalf("removed friend still rostered: %+v", friends.Friends)
	}
	assertAbsentFromBytes(t, "roster after removal", data, bob.presenceID, bob.playthrough)
	status, _, _ = replyToRequest(t, h, alice, reqID, true)
	if status == http.StatusOK {
		t.Fatalf("cancelled application still acceptable")
	}
	status, data, snapshot := getGroupSnapshot(t, h, alice, groupID)
	expectStatus(t, "leader group after application cancel", status, http.StatusOK, data)
	for _, member := range snapshot.Members {
		if member.Participant.ParticipantID == bob.presenceID {
			t.Fatalf("removed applicant remains a group member: %+v", snapshot.Members)
		}
	}

	// The friend code is account-wide: a new save on the same
	// account keeps the same code and club identity row.
	registerMutual(t, h, alice, bob)
	status, data = leavePresence(t, h, bob, bob.presenceID)
	expectStatus(t, "bob leaves to switch save", status, http.StatusNoContent, data)
	bob.playthrough, bob.extraSave = bob.extraSave, bob.playthrough
	mustJoinPresence(t, h, bob, "wifi_club", defaultBattleAdvertisement())
	status, data, friends = listOnlineFriends(t, h, alice, alice.presenceID, "")
	expectStatus(t, "alice roster after bob save switch", status, http.StatusOK, data)
	bobRow = findOnlineFriendRow(friends.Friends, bob.acct.FriendCode)
	if bobRow == nil || bobRow.Participant == nil || bobRow.Participant.ParticipantID != bob.presenceID {
		t.Fatalf("bob row after save switch = %+v", bobRow)
	}
	if code, err := h.srv.ownFriendCode(t.Context(), bob.acct.AccountID); err != nil || code != bob.acct.FriendCode {
		t.Fatalf("bob friend code after save switch = %q err=%v", code, err)
	}
}

func TestFacilityWiFiRemovalClosesActiveSession(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "bob-phone", "Bobby")
	registerMutual(t, h, alice, bob)
	mustJoinPresence(t, h, alice, "wifi_club", tradeAdvertisementMap("gen4-trade-v1"))
	mustJoinPresence(t, h, bob, "wifi_club", tradeAdvertisementMap("gen4-trade-v1"))

	frozen := startFrozenPair(t, h, alice, bob, "wifi_club", "trade", "trade", "private")
	status, data, session := getSession(t, h, alice, frozen.sessionID)
	expectStatus(t, "wifi trade session before removal", status, http.StatusOK, data)
	if session.State != "active" {
		t.Fatalf("session state = %q, want active", session.State)
	}
	status, data = deleteFriendEdge(t, h, bob, alice.acct.FriendCode)
	expectStatus(t, "bob removes alice during session", status, http.StatusNoContent, data)
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, data, session = getSession(t, h, alice, frozen.sessionID)
		expectStatus(t, "wifi session after removal", status, http.StatusOK, data)
		if session.State == "closed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("session state after friend removal = %q, want closed (body: %s)", session.State, data)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Both players keep their facility presence and return to the
	// idle pool; removal at a public facility would not do this,
	// but the club session cannot continue without mutuality.
	for _, p := range []*onlinePlayer{alice, bob} {
		own := mustOwnPresence(t, h, p.acct.DeviceToken)
		if own.Presence == nil || own.Presence.SessionID != nil || own.Presence.Facility != "wifi_club" {
			t.Fatalf("presence after session close = %+v", own.Presence)
		}
	}
	status, data, friends := listOnlineFriends(t, h, alice, alice.presenceID, "")
	expectStatus(t, "alice roster after session close", status, http.StatusOK, data)
	if findOnlineFriendRow(friends.Friends, bob.acct.FriendCode) != nil {
		t.Fatalf("removed friend rostered after session close: %+v", friends.Friends)
	}
}

func TestFacilityColosseumPublicAndPrivateGroups(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	leaderA := newOnlinePlayer(t, h, "LeaderA", "leader-a-phone", "Alpha")
	leaderB := newOnlinePlayer(t, h, "LeaderB", "leader-b-phone", "Beta")
	leaderC := newOnlinePlayer(t, h, "LeaderC", "leader-c-phone", "Gamma")
	guest := newOnlinePlayer(t, h, "Guest", "guest-phone", "Guestie")
	outsider := newOnlinePlayer(t, h, "Outsider", "outsider-phone", "Outlaw")
	for _, p := range []*onlinePlayer{leaderA, leaderB, leaderC, guest, outsider} {
		mustJoinPresence(t, h, p, "colosseum", defaultBattleAdvertisement())
	}
	groupA := createPublicGroup(t, h, leaderA, "colosseum", "battle", "single")
	groupB := createPublicGroup(t, h, leaderB, "colosseum", "battle", "multi")
	groupC := createPrivateGroup(t, h, leaderC, "colosseum", "battle", "double")

	// Public listings are viewer-scoped: anyone in the facility
	// sees the recruiting public groups, never the private one.
	status, data, groups := listFacilityGroups(t, h, outsider, outsider.presenceID, "")
	expectStatus(t, "outsider group listing", status, http.StatusOK, data)
	visible := map[string]bool{}
	for _, summary := range groups.Groups {
		visible[summary.GroupID] = true
		if summary.Leader.ParticipantID == "" || summary.Capacity == 0 {
			t.Errorf("group summary = %+v", summary)
		}
	}
	if !visible[groupA] || !visible[groupB] {
		t.Fatalf("public groups missing from listing: %v (body: %s)", visible, data)
	}
	if visible[groupC] {
		t.Fatal("private group leaked into a stranger's listing")
	}
	assertAbsentFromBytes(t, "colosseum group listing", data,
		leaderC.acct.AccountID, leaderC.acct.DeviceID, leaderC.playthrough, leaderC.acct.FriendCode)

	// A private group is not discoverable or joinable by guessing:
	// snapshot and application both read as missing for strangers,
	// while public application succeeds.
	status, data, _ = getGroupSnapshot(t, h, outsider, groupC)
	expectStatus(t, "stranger reads private group", status, http.StatusNotFound, data)
	status, data, _ = applyRaw(t, h, outsider, groupC)
	expectStatus(t, "stranger applies to private group", status, http.StatusNotFound, data)
	status, data, _ = applyRaw(t, h, outsider, groupA)
	expectStatus(t, "outsider applies to public group", status, http.StatusCreated, data)

	// Two public groups recruit independently at the same time.
	status, data, snapshotB := getGroupSnapshot(t, h, leaderB, groupB)
	expectStatus(t, "second public group while first recruits", status, http.StatusOK, data)
	if snapshotB.GroupID != groupB || len(snapshotB.Members) != 1 {
		t.Fatalf("second group snapshot = %+v", snapshotB)
	}

	// Facility presence listing is facility-scoped: union and wifi
	// presences never appear here, and statuses are public.
	status, data, roster := listParticipants(t, h, leaderA, leaderA.presenceID, "?limit=20")
	expectStatus(t, "colosseum roster", status, http.StatusOK, data)
	statuses := map[string]string{}
	for _, part := range roster.Participants {
		statuses[part.ParticipantID] = part.Status
	}
	if statuses[leaderB.presenceID] != "recruiting" {
		t.Fatalf("recruiting leader status = %q, want recruiting (roster: %+v)", statuses[leaderB.presenceID], roster.Participants)
	}
	assertAbsentFromBytes(t, "colosseum roster", data,
		leaderA.acct.AccountID, leaderA.playthrough, leaderB.acct.AccountID)
	_ = guest
}

func deleteFriendEdge(t *testing.T, h *svcHandle, p *onlinePlayer, code string) (int, []byte) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodDelete, "/v1/friends/"+code, nil,
		mutationHeaders(p.acct.DeviceToken, h.epoch, randomKey(t)))
	return status, data
}

func postFriendCodeShare(t *testing.T, h *svcHandle, p *onlinePlayer, body []byte) (int, []byte) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodPost, "/v1/presences/"+p.presenceID+"/friend-code-shares", body,
		mutationHeaders(p.acct.DeviceToken, h.epoch, randomKey(t)))
	return status, data
}

func TestFacilityFriendCodeShareRateLimit(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "bob-phone", "Bobby")
	registerMutual(t, h, alice, bob)
	mustJoinPresence(t, h, alice, "wifi_club", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "wifi_club", defaultBattleAdvertisement())

	body, err := json.Marshal(map[string]string{"recipient_id": bob.presenceID})
	if err != nil {
		t.Fatal(err)
	}
	// Five targeted shares per minute per account; the sixth is
	// refused and no code changes hands.
	for i := 0; i < 5; i++ {
		status, data := postFriendCodeShare(t, h, alice, body)
		expectStatus(t, "targeted share within allowance", status, http.StatusNoContent, data)
	}
	// The sixth share is issued without the 429-retry helper so
	// its refusal is observed directly.
	status, _, data, err := h.doRaw(http.MethodPost, "/v1/presences/"+alice.presenceID+"/friend-code-shares", body,
		mutationHeaders(alice.acct.DeviceToken, h.epoch, randomKey(t)))
	if err != nil {
		t.Fatalf("sixth targeted share: %v", err)
	}
	expectStatus(t, "sixth targeted share", status, http.StatusTooManyRequests, data)
}
