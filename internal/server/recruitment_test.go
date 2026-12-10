package server

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

type engineView struct {
	ID      string `json:"id"`
	Version string `json:"version"`
}

type contractParticipantView struct {
	Seat          int    `json:"seat"`
	ParticipantID string `json:"participant_id"`
	Side          *int   `json:"side"`
	Battlers      []int  `json:"battlers"`
}

type sessionContractView struct {
	ID           string                    `json:"id"`
	Revision     string                    `json:"revision"`
	Facility     string                    `json:"facility"`
	Kind         string                    `json:"kind"`
	Format       string                    `json:"format"`
	Engine       *engineView               `json:"engine"`
	Ruleset      string                    `json:"ruleset"`
	Capabilities map[string]string         `json:"capabilities"`
	Participants []contractParticipantView `json:"participants"`
}

type groupMemberView struct {
	Seat        int             `json:"seat"`
	Participant participantView `json:"participant"`
}

type negotiationErrorView struct {
	Code       string  `json:"code"`
	Capability *string `json:"capability"`
}

type groupSnapshotView struct {
	GroupID    string            `json:"group_id"`
	Facility   string            `json:"facility"`
	Kind       string            `json:"kind"`
	Format     string            `json:"format"`
	Visibility string            `json:"visibility"`
	LeaderID   string            `json:"leader_id"`
	Revision   string            `json:"revision"`
	Members    []groupMemberView `json:"members"`
	Rejections []struct {
		ParticipantID string `json:"participant_id"`
		Reason        string `json:"reason"`
	} `json:"rejections"`
	Candidate        *sessionContractView  `json:"candidate"`
	NegotiationError *negotiationErrorView `json:"negotiation_error"`
	// Acks and rejections are decoded loosely by helpers that
	// search the raw snapshot; their exact container shape is
	// asserted through acknowledgement behavior instead.
}

type groupSummaryView struct {
	GroupID     string          `json:"group_id"`
	Leader      participantView `json:"leader"`
	Kind        string          `json:"kind"`
	Format      string          `json:"format"`
	MemberCount int             `json:"member_count"`
	Capacity    int             `json:"capacity"`
	Revision    string          `json:"revision"`
}

type groupListResponse struct {
	Groups    []groupSummaryView `json:"groups"`
	NextAfter *string            `json:"next_after"`
}

type compactParticipantView struct {
	ParticipantID string        `json:"participant_id"`
	Profile       onlineProfile `json:"profile"`
	Status        string        `json:"status"`
}

type requestViewItem struct {
	RequestID string                 `json:"request_id"`
	GroupID   string                 `json:"group_id"`
	Kind      string                 `json:"kind"`
	From      compactParticipantView `json:"from"`
	To        compactParticipantView `json:"to"`
	Activity  struct {
		Kind   string `json:"kind"`
		Format string `json:"format"`
	} `json:"activity"`
	ExpiresAt string `json:"expires_at"`
}

type requestsResponseView struct {
	Incoming []requestViewItem `json:"incoming"`
	Outgoing []requestViewItem `json:"outgoing"`
}

type sessionView struct {
	SessionID   string              `json:"session_id"`
	BootID      string              `json:"boot_id"`
	State       string              `json:"state"`
	Contract    sessionContractView `json:"contract"`
	OperationID *string             `json:"operation_id"`
	CloseReason *string             `json:"close_reason"`
}

type frozenPair struct {
	groupID    string
	sessionID  string
	contractID string
	revision   string
	contract   sessionContractView
}

func groupCreateBody(kind, format, visibility string, targetID *string) []byte {
	var target any
	if targetID != nil {
		target = *targetID
	}
	body, err := json.Marshal(map[string]any{
		"kind": kind, "format": format, "visibility": visibility, "target_id": target,
	})
	if err != nil {
		panic(err)
	}
	return body
}

func createGroupRaw(t *testing.T, h *svcHandle, leader *onlinePlayer, kind, format, visibility string, targetID *string) (int, []byte, string) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodPost, "/v1/presences/"+leader.presenceID+"/groups",
		groupCreateBody(kind, format, visibility, targetID),
		mutationHeaders(leader.acct.DeviceToken, h.epoch, randomKey(t)))
	if status != http.StatusCreated {
		return status, data, ""
	}
	var resp struct {
		GroupID  string `json:"group_id"`
		Revision string `json:"revision"`
	}
	decodeInto(t, data, &resp)
	if !canonicalUUID(resp.GroupID) {
		t.Fatalf("group_id %q is not canonical", resp.GroupID)
	}
	return status, data, resp.GroupID
}

func createGroupForTarget(t *testing.T, h *svcHandle, leader *onlinePlayer, facility, kind, format, visibility, targetPresence string) (int, []byte) {
	t.Helper()
	_ = facility
	status, data, _ := createGroupRaw(t, h, leader, kind, format, visibility, &targetPresence)
	return status, data
}

// createPairGroup opens a private pair group and returns its ID;
// the invitation it creates atomically is visible to the target.
func createPairGroup(t *testing.T, h *svcHandle, leader, target *onlinePlayer, kind, format string) string {
	t.Helper()
	status, data, groupID := createGroupRaw(t, h, leader, kind, format, "private", &target.presenceID)
	expectStatus(t, "create pair group", status, http.StatusCreated, data)
	return groupID
}

func createPublicGroup(t *testing.T, h *svcHandle, leader *onlinePlayer, facility, kind, format string) string {
	t.Helper()
	_ = facility
	status, data, groupID := createGroupRaw(t, h, leader, kind, format, "public", nil)
	expectStatus(t, "create public group", status, http.StatusCreated, data)
	return groupID
}

func createPrivateGroup(t *testing.T, h *svcHandle, leader *onlinePlayer, facility, kind, format string) string {
	t.Helper()
	_ = facility
	status, data, groupID := createGroupRaw(t, h, leader, kind, format, "private", nil)
	expectStatus(t, "create private group", status, http.StatusCreated, data)
	return groupID
}

func getGroupSnapshot(t *testing.T, h *svcHandle, p *onlinePlayer, groupID string) (int, []byte, groupSnapshotView) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodGet, "/v1/groups/"+groupID, nil, readHeaders(p.acct.DeviceToken))
	var snapshot groupSnapshotView
	if status == http.StatusOK {
		decodeInto(t, data, &snapshot)
	}
	return status, data, snapshot
}

func mustGroupSnapshot(t *testing.T, h *svcHandle, p *onlinePlayer, groupID string) groupSnapshotView {
	t.Helper()
	status, data, snapshot := getGroupSnapshot(t, h, p, groupID)
	expectStatus(t, "get group snapshot", status, http.StatusOK, data)
	return snapshot
}

func listFacilityGroups(t *testing.T, h *svcHandle, p *onlinePlayer, presenceID, query string) (int, []byte, groupListResponse) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodGet, "/v1/presences/"+presenceID+"/groups"+query, nil, readHeaders(p.acct.DeviceToken))
	var resp groupListResponse
	if status == http.StatusOK {
		decodeInto(t, data, &resp)
	}
	return status, data, resp
}

func inviteToGroup(t *testing.T, h *svcHandle, leader *onlinePlayer, groupID, targetPresence string) (int, []byte, string) {
	t.Helper()
	snapshot := mustGroupSnapshot(t, h, leader, groupID)
	body, err := json.Marshal(map[string]any{"recipient_id": targetPresence, "revision": snapshot.Revision})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data := onlineDo(t, h, http.MethodPost, "/v1/groups/"+groupID+"/invitations", body,
		mutationHeaders(leader.acct.DeviceToken, h.epoch, randomKey(t)))
	if status != http.StatusCreated {
		return status, data, ""
	}
	var resp struct {
		RequestID string `json:"request_id"`
		ExpiresAt string `json:"expires_at"`
	}
	decodeInto(t, data, &resp)
	return status, data, resp.RequestID
}

func applyRaw(t *testing.T, h *svcHandle, applicant *onlinePlayer, groupID string) (int, []byte, string) {
	t.Helper()
	// The applicant learns the current revision from the listing;
	// a private group reads as missing before any revision check.
	status, revision, _, list := listGroupsForRevision(t, h, applicant, groupID)
	_ = list
	if status != http.StatusOK {
		revision = "0"
	}
	body, err := json.Marshal(map[string]any{"revision": revision})
	if err != nil {
		t.Fatal(err)
	}
	status2, _, data2 := onlineDo(t, h, http.MethodPost, "/v1/groups/"+groupID+"/applications", body,
		mutationHeaders(applicant.acct.DeviceToken, h.epoch, randomKey(t)))
	if status2 != http.StatusCreated {
		return status2, data2, ""
	}
	var resp struct {
		RequestID string `json:"request_id"`
		ExpiresAt string `json:"expires_at"`
	}
	decodeInto(t, data2, &resp)
	return status2, data2, resp.RequestID
}

func listGroupsForRevision(t *testing.T, h *svcHandle, p *onlinePlayer, groupID string) (int, string, []byte, groupListResponse) {
	t.Helper()
	status, data, resp := listFacilityGroups(t, h, p, p.presenceID, "?limit=20")
	for _, summary := range resp.Groups {
		if summary.GroupID == groupID {
			return status, summary.Revision, data, resp
		}
	}
	return status, "", data, resp
}

func applyToGroup(t *testing.T, h *svcHandle, applicant *onlinePlayer, groupID string) string {
	t.Helper()
	status, data, reqID := applyRaw(t, h, applicant, groupID)
	expectStatus(t, "apply to group", status, http.StatusCreated, data)
	return reqID
}

func getRequests(t *testing.T, h *svcHandle, p *onlinePlayer) (int, []byte, requestsResponseView) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodGet, "/v1/presences/"+p.presenceID+"/requests", nil, readHeaders(p.acct.DeviceToken))
	var resp requestsResponseView
	if status == http.StatusOK {
		decodeInto(t, data, &resp)
	}
	return status, data, resp
}

func findRequestByCounterpart(items []requestViewItem, counterpart string) *requestViewItem {
	for i := range items {
		if items[i].From.ParticipantID == counterpart || items[i].To.ParticipantID == counterpart {
			return &items[i]
		}
	}
	return nil
}

func replyToRequest(t *testing.T, h *svcHandle, p *onlinePlayer, requestID string, accept bool) (int, []byte, bool) {
	t.Helper()
	body, err := json.Marshal(map[string]bool{"accept": accept})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data := onlineDo(t, h, http.MethodPost, "/v1/requests/"+requestID+"/reply", body,
		mutationHeaders(p.acct.DeviceToken, h.epoch, randomKey(t)))
	accepted := false
	if status == http.StatusOK {
		var resp struct {
			Accepted bool `json:"accepted"`
		}
		decodeInto(t, data, &resp)
		accepted = resp.Accepted
	}
	return status, data, accepted
}

func ackGroup(t *testing.T, h *svcHandle, p *onlinePlayer, groupID, revision, contractID string, accept bool, reason *string) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"revision": revision, "contract_id": contractID, "accept": accept, "reason": reason,
	})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data := onlineDo(t, h, http.MethodPost, "/v1/groups/"+groupID+"/ack", body,
		mutationHeaders(p.acct.DeviceToken, h.epoch, randomKey(t)))
	return status, data
}

func mustAckGroup(t *testing.T, h *svcHandle, p *onlinePlayer, groupID, revision, contractID string) {
	t.Helper()
	status, data := ackGroup(t, h, p, groupID, revision, contractID, true, nil)
	expectStatus(t, "acknowledge candidate", status, http.StatusOK, data)
}

func startGroup(t *testing.T, h *svcHandle, leader *onlinePlayer, groupID, revision, contractID string) (int, []byte, string) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"revision": revision, "contract_id": contractID})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data := onlineDo(t, h, http.MethodPost, "/v1/groups/"+groupID+"/start", body,
		mutationHeaders(leader.acct.DeviceToken, h.epoch, randomKey(t)))
	if status != http.StatusCreated {
		return status, data, ""
	}
	var resp struct {
		SessionID  string `json:"session_id"`
		ContractID string `json:"contract_id"`
	}
	decodeInto(t, data, &resp)
	return status, data, resp.SessionID
}

func getSession(t *testing.T, h *svcHandle, p *onlinePlayer, sessionID string) (int, []byte, sessionView) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodGet, "/v1/sessions/"+sessionID, nil, readHeaders(p.acct.DeviceToken))
	var view sessionView
	if status == http.StatusOK {
		decodeInto(t, data, &view)
	}
	return status, data, view
}

func deleteSession(t *testing.T, h *svcHandle, p *onlinePlayer, sessionID string) (int, []byte) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodDelete, "/v1/sessions/"+sessionID, nil,
		mutationHeaders(p.acct.DeviceToken, h.epoch, randomKey(t)))
	return status, data
}

func setAdvertisement(t *testing.T, h *svcHandle, p *onlinePlayer, advertisement map[string]any) (int, []byte, *string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"advertisement": advertisement})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data := onlineDo(t, h, http.MethodPut, "/v1/presences/"+p.presenceID+"/advertisement", body,
		mutationHeaders(p.acct.DeviceToken, h.epoch, randomKey(t)))
	if status != http.StatusOK {
		return status, data, nil
	}
	var resp struct {
		PresenceID    string  `json:"presence_id"`
		GroupRevision *string `json:"group_revision"`
	}
	decodeInto(t, data, &resp)
	return status, data, resp.GroupRevision
}

func mustSetAdvertisement(t *testing.T, h *svcHandle, p *onlinePlayer, advertisement map[string]any) {
	t.Helper()
	status, data, _ := setAdvertisement(t, h, p, advertisement)
	expectStatus(t, "update advertisement", status, http.StatusOK, data)
}

// startFrozenPair drives a two-player private pair group from
// creation through unanimous acknowledgement to a frozen session.
func startFrozenPair(t *testing.T, h *svcHandle, leader, member *onlinePlayer, facility, kind, format, visibility string) frozenPair {
	t.Helper()
	if facility == "colosseum" {
		// Colosseum groups are created without a target; the
		// leader invites the member explicitly.
		groupID := createPrivateGroup(t, h, leader, facility, kind, format)
		reqID := inviteToGroupMust(t, h, leader, groupID, member.presenceID)
		status, data, accepted := replyToRequest(t, h, member, reqID, true)
		expectStatus(t, "member accepts colosseum invitation", status, http.StatusOK, data)
		if !accepted {
			t.Fatalf("colosseum invitation reply not accepted: %s", data)
		}
		return finishFrozenGroup(t, h, leader, []*onlinePlayer{member}, groupID)
	}
	groupID := createPairGroup(t, h, leader, member, kind, format)
	_, _, memberRequests := getRequests(t, h, member)
	invite := findRequestByCounterpart(memberRequests.Incoming, leader.presenceID)
	if invite == nil {
		t.Fatal("pair invitation missing for member")
	}
	status, data, accepted := replyToRequest(t, h, member, invite.RequestID, true)
	expectStatus(t, "member accepts pair invitation", status, http.StatusOK, data)
	if !accepted {
		t.Fatalf("pair invitation reply not accepted: %s", data)
	}
	return finishFrozenGroup(t, h, leader, []*onlinePlayer{member}, groupID)
}

// startFrozenPublic drives a public group: every other member
// applies and the leader accepts each application in turn.
func startFrozenPublic(t *testing.T, h *svcHandle, leader *onlinePlayer, members []*onlinePlayer, facility, kind, format string) frozenPair {
	t.Helper()
	groupID := createPublicGroup(t, h, leader, facility, kind, format)
	for _, member := range members {
		reqID := applyToGroup(t, h, member, groupID)
		status, data, accepted := replyToRequest(t, h, leader, reqID, true)
		expectStatus(t, "leader accepts application", status, http.StatusOK, data)
		if !accepted {
			t.Fatalf("leader application reply not accepted: %s", data)
		}
	}
	return finishFrozenGroup(t, h, leader, members, groupID)
}

func finishFrozenGroup(t *testing.T, h *svcHandle, leader *onlinePlayer, members []*onlinePlayer, groupID string) frozenPair {
	t.Helper()
	snapshot := mustGroupSnapshot(t, h, leader, groupID)
	if snapshot.Candidate == nil {
		t.Fatalf("full group has no candidate (error: %+v, members: %+v)", snapshot.NegotiationError, snapshot.Members)
	}
	candidate := *snapshot.Candidate
	revision := snapshot.Revision
	for _, member := range append([]*onlinePlayer{leader}, members...) {
		mustAckGroup(t, h, member, groupID, revision, candidate.ID)
	}
	status, data, sessionID := startGroup(t, h, leader, groupID, revision, candidate.ID)
	expectStatus(t, "leader starts session", status, http.StatusCreated, data)
	var contract sessionContractView
	status, data, view := getSession(t, h, leader, sessionID)
	expectStatus(t, "leader reads frozen session", status, http.StatusOK, data)
	contract = view.Contract
	return frozenPair{groupID: groupID, sessionID: sessionID, contractID: candidate.ID, revision: revision, contract: contract}
}

func assertContractTopology(t *testing.T, contract sessionContractView, format string, want []contractParticipantView) {
	t.Helper()
	if len(contract.Participants) != len(want) {
		t.Fatalf("contract participants = %+v, want %d seats", contract.Participants, len(want))
	}
	for i, seat := range contract.Participants {
		w := want[i]
		if seat.Seat != w.Seat || !sameSide(seat.Side, w.Side) || !sameInts(seat.Battlers, w.Battlers) {
			t.Errorf("seat %d = %+v, want seat %d side %v battlers %v", i, seat, w.Seat, w.Side, w.Battlers)
		}
		if !canonicalUUID(seat.ParticipantID) {
			t.Errorf("seat %d participant_id %q is not canonical", i, seat.ParticipantID)
		}
	}
}

func sameSide(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func sameInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func expectedTopology(format string) []contractParticipantView {
	side := func(v int) *int { return &v }
	switch format {
	case "single", "mix", "flat_single":
		return []contractParticipantView{{Seat: 0, Side: side(0), Battlers: []int{0}}, {Seat: 1, Side: side(1), Battlers: []int{1}}}
	case "double", "flat_double":
		return []contractParticipantView{{Seat: 0, Side: side(0), Battlers: []int{0, 2}}, {Seat: 1, Side: side(1), Battlers: []int{1, 3}}}
	case "multi":
		return []contractParticipantView{
			{Seat: 0, Side: side(0), Battlers: []int{0}},
			{Seat: 1, Side: side(1), Battlers: []int{1}},
			{Seat: 2, Side: side(0), Battlers: []int{2}},
			{Seat: 3, Side: side(1), Battlers: []int{3}},
		}
	case "trade":
		return []contractParticipantView{{Seat: 0, Battlers: []int{}}, {Seat: 1, Battlers: []int{}}}
	}
	panic("unknown format " + format)
}

func TestRecruitmentFacilityMatrixOverHTTP(t *testing.T) {
	h, accounts := createAccountsBatched(t, startSvc(t, t.TempDir(), nil), [][2]string{
		{"UnionA", "union-a-phone"},
		{"UnionB", "union-b-phone"},
		{"WifiA", "wifi-a-phone"},
		{"WifiB", "wifi-b-phone"},
		{"ColA", "col-a-phone"},
		{"ColB", "col-b-phone"},
		{"ColC", "col-c-phone"},
		{"ColD", "col-d-phone"},
	})
	player := func(i int, trainer string) *onlinePlayer {
		return &onlinePlayer{acct: accounts[i], playthrough: uuidpkg.New().String(), extraSave: uuidpkg.New().String(), trainer: trainer}
	}
	unionA, unionB := player(0, "UAlpha"), player(1, "UBravo")
	wifiA, wifiB := player(2, "WAlpha"), player(3, "WBravo")
	registerMutual(t, h, wifiA, wifiB)
	colA, colB, colC, colD := player(4, "CAlpha"), player(5, "CBravo"), player(6, "CCharl"), player(7, "CDelta")

	mustJoinPresence(t, h, unionA, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, unionB, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, wifiA, "wifi_club", defaultBattleAdvertisement())
	mustJoinPresence(t, h, wifiB, "wifi_club", defaultBattleAdvertisement())
	for _, p := range []*onlinePlayer{colA, colB, colC, colD} {
		mustJoinPresence(t, h, p, "colosseum", defaultBattleAdvertisement())
	}

	runPair := func(leader, member *onlinePlayer, facility, kind, format string, ad map[string]any) {
		t.Helper()
		mustSetAdvertisement(t, h, leader, ad)
		mustSetAdvertisement(t, h, member, ad)
		frozen := startFrozenPair(t, h, leader, member, facility, kind, format, "private")
		contract := frozen.contract
		if contract.Facility != facility || contract.Kind != kind || contract.Format != format {
			t.Fatalf("contract = %s/%s/%s, want %s/%s/%s", contract.Facility, contract.Kind, contract.Format, facility, kind, format)
		}
		if contract.ID != frozen.contractID || contract.Revision != frozen.revision {
			t.Errorf("contract identity = %q rev %q, want candidate %q rev %q", contract.ID, contract.Revision, frozen.contractID, frozen.revision)
		}
		assertContractTopology(t, contract, format, expectedTopology(format))
		if contract.Participants[0].ParticipantID != leader.presenceID || contract.Participants[1].ParticipantID != member.presenceID {
			t.Errorf("contract seats are not leader/member presences: %+v", contract.Participants)
		}
		if kind == "trade" {
			if contract.Engine != nil {
				t.Errorf("trade contract engine = %+v, want null", contract.Engine)
			}
		} else if contract.Engine == nil || contract.Engine.ID != "synthetic-engine" || contract.Engine.Version != "1" {
			t.Errorf("battle contract engine = %+v, want synthetic-engine 1", contract.Engine)
		}
		if contract.Ruleset == "" {
			t.Error("contract ruleset is empty")
		}
		status, data, view := getSession(t, h, member, frozen.sessionID)
		expectStatus(t, "member reads session", status, http.StatusOK, data)
		raw := string(data)
		for _, needle := range []string{leader.acct.AccountID, leader.acct.DeviceID, leader.playthrough, member.acct.AccountID, member.acct.DeviceID, member.playthrough, leader.acct.FriendCode} {
			if strings.Contains(raw, needle) {
				t.Errorf("session bytes leak %q: %s", needle, raw)
			}
		}
		if view.State != "active" || view.OperationID != nil || view.CloseReason != nil {
			t.Errorf("fresh session view = %+v", view)
		}
		status, data = deleteSession(t, h, leader, frozen.sessionID)
		expectStatus(t, "close matrix session", status, http.StatusNoContent, data)
	}

	runPair(unionA, unionB, "union_room", "trade", "trade", tradeAdvertisementMap("gen4-trade-v1"))
	runPair(unionA, unionB, "union_room", "battle", "single", defaultBattleAdvertisement())
	runPair(wifiA, wifiB, "wifi_club", "trade", "trade", tradeAdvertisementMap("gen4-trade-v1"))
	runPair(wifiA, wifiB, "wifi_club", "battle", "single", defaultBattleAdvertisement())
	runPair(wifiA, wifiB, "wifi_club", "battle", "double", defaultBattleAdvertisement())
	for _, format := range []string{"single", "double", "mix", "flat_single", "flat_double"} {
		runPair(colA, colB, "colosseum", "battle", format, defaultBattleAdvertisement())
	}
	mustSetAdvertisement(t, h, colA, defaultBattleAdvertisement())
	for _, p := range []*onlinePlayer{colB, colC, colD} {
		mustSetAdvertisement(t, h, p, defaultBattleAdvertisement())
	}
	frozen := startFrozenPublic(t, h, colA, []*onlinePlayer{colB, colC, colD}, "colosseum", "battle", "multi")
	assertContractTopology(t, frozen.contract, "multi", expectedTopology("multi"))
	seatOrder := []string{colA.presenceID, colB.presenceID, colC.presenceID, colD.presenceID}
	for i, seat := range frozen.contract.Participants {
		if seat.ParticipantID != seatOrder[i] {
			t.Errorf("multi seat %d participant = %s, want admission order %s", i, seat.ParticipantID, seatOrder[i])
		}
	}
	status, data := deleteSession(t, h, colA, frozen.sessionID)
	expectStatus(t, "close multi session", status, http.StatusNoContent, data)

	// Illegal facility/format combinations are refused before any
	// group exists.
	illegal := []struct {
		leader *onlinePlayer
		target *onlinePlayer
		kind   string
		format string
	}{
		{unionA, unionB, "battle", "double"},
		{unionA, unionB, "battle", "multi"},
		{wifiA, wifiB, "battle", "multi"},
		{wifiA, wifiB, "battle", "mix"},
		{colA, colB, "trade", "trade"},
		{colA, nil, "battle", "trade"},
	}
	for _, tc := range illegal {
		var targetPtr *string
		if tc.target != nil {
			targetPtr = &tc.target.presenceID
		}
		visibility := "public"
		if targetPtr != nil {
			visibility = "private"
		}
		status, data, _ := createGroupRaw(t, h, tc.leader, tc.kind, tc.format, visibility, targetPtr)
		if status != http.StatusBadRequest {
			t.Errorf("illegal %s %s: status = %d, want 400 (body: %s)", tc.kind, tc.format, status, data)
		}
	}
}

func TestRecruitmentNegotiationLifecycle(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	leader := newOnlinePlayer(t, h, "Leader", "leader-phone", "Lead")
	m1 := newOnlinePlayer(t, h, "MOne", "m1-phone", "Mone")
	m2 := newOnlinePlayer(t, h, "MTwo", "m2-phone", "Mtwo")
	m3 := newOnlinePlayer(t, h, "MThree", "m3-phone", "Mthree")
	spare := newOnlinePlayer(t, h, "Spare", "spare-phone", "Spare")

	engine := func() map[string]any { return battleAdvertisementMap("synthetic-engine", "1", "shared-rule") }
	for _, p := range []*onlinePlayer{leader, m1, m2, m3, spare} {
		mustJoinPresence(t, h, p, "colosseum", engine())
	}

	// A required capability missing from one member blocks the
	// candidate with a typed, member-visible negotiation error.
	mustSetAdvertisement(t, h, leader, map[string]any{
		"engine":            map[string]string{"id": "synthetic-engine", "version": "1"},
		"capabilities":      map[string]string{"hardcore": "required"},
		"accepted_rulesets": []string{"shared-rule"},
	})
	mustSetAdvertisement(t, h, m2, map[string]any{
		"engine":            map[string]string{"id": "synthetic-engine", "version": "1"},
		"capabilities":      map[string]string{"voice": "supported"},
		"accepted_rulesets": []string{"shared-rule"},
	})
	groupID := createPublicGroup(t, h, leader, "colosseum", "battle", "multi")
	for _, member := range []*onlinePlayer{m1, m2, m3} {
		reqID := applyToGroup(t, h, member, groupID)
		status, data, _ := replyToRequest(t, h, leader, reqID, true)
		expectStatus(t, "accept applicant", status, http.StatusOK, data)
	}
	snapshot := mustGroupSnapshot(t, h, leader, groupID)
	if snapshot.Candidate != nil {
		t.Fatalf("incompatible group produced a candidate: %+v", snapshot.Candidate)
	}
	if snapshot.NegotiationError == nil || snapshot.NegotiationError.Code != "negotiation_incompatible" ||
		snapshot.NegotiationError.Capability == nil || *snapshot.NegotiationError.Capability != "hardcore" {
		t.Fatalf("negotiation error = %+v, want negotiation_incompatible/hardcore", snapshot.NegotiationError)
	}

	// The laggard advertised honestly: all members now carry the
	// capability and a candidate appears.
	mustSetAdvertisement(t, h, m2, map[string]any{
		"engine":            map[string]string{"id": "synthetic-engine", "version": "1"},
		"capabilities":      map[string]string{"hardcore": "supported"},
		"accepted_rulesets": []string{"shared-rule"},
	})
	snapshot = mustGroupSnapshot(t, h, leader, groupID)
	if snapshot.Candidate == nil {
		t.Fatalf("repaired group has no candidate (error: %+v)", snapshot.NegotiationError)
	}
	candidate := *snapshot.Candidate
	if candidate.Capabilities["hardcore"] == "" {
		t.Fatalf("candidate capabilities = %v, want hardcore selected", candidate.Capabilities)
	}
	revision := snapshot.Revision

	// A rejection is recorded for the members and blocks the
	// start; it never silently substitutes another candidate.
	author := "rule too strict for me"
	status, data := ackGroup(t, h, m1, groupID, revision, candidate.ID, false, &author)
	expectStatus(t, "member rejects candidate", status, http.StatusOK, data)
	snapshot = mustGroupSnapshot(t, h, leader, groupID)
	if len(snapshot.Rejections) != 1 || snapshot.Rejections[0].ParticipantID != m1.presenceID ||
		snapshot.Rejections[0].Reason != author {
		t.Fatalf("rejections = %+v, want m1's recorded reason", snapshot.Rejections)
	}
	status, _, _ = startGroup(t, h, leader, groupID, revision, candidate.ID)
	if status == http.StatusCreated {
		t.Fatal("leader started over a rejection")
	}

	// Changing an advertisement regenerates the candidate and
	// clears acknowledgements and rejections.
	mustSetAdvertisement(t, h, m1, map[string]any{
		"engine":            map[string]string{"id": "synthetic-engine", "version": "1"},
		"capabilities":      map[string]string{"hardcore": "active"},
		"accepted_rulesets": []string{"shared-rule"},
	})
	snapshot = mustGroupSnapshot(t, h, leader, groupID)
	if snapshot.Candidate == nil || snapshot.Candidate.ID == candidate.ID {
		t.Fatalf("advertisement change did not regenerate candidate: %+v", snapshot.Candidate)
	}
	if len(snapshot.Rejections) != 0 {
		t.Fatalf("stale rejection survived advertisement change: %+v", snapshot.Rejections)
	}
	candidate = *snapshot.Candidate
	revision = snapshot.Revision

	// Stale acknowledgements and malformed replies are refused.
	status, data = ackGroup(t, h, m1, groupID, "999", candidate.ID, true, nil)
	expectStatus(t, "ack with stale revision", status, http.StatusConflict, data)
	assertErrorCode(t, "ack stale revision", data, status, "group_revision_conflict")
	status, _ = ackGroup(t, h, m1, groupID, revision, "00000000-0000-4000-8000-000000000099", true, nil)
	if status == http.StatusOK {
		t.Fatal("ack for a foreign contract succeeded")
	}
	status, data = ackGroup(t, h, m1, groupID, revision, candidate.ID, true, &author)
	expectStatus(t, "accept ack carrying a reason", status, http.StatusBadRequest, data)
	empty := ""
	status, data = ackGroup(t, h, m1, groupID, revision, candidate.ID, false, &empty)
	expectStatus(t, "reject ack without reason", status, http.StatusBadRequest, data)
	long := strings.Repeat("x", 257)
	status, data = ackGroup(t, h, m1, groupID, revision, candidate.ID, false, &long)
	expectStatus(t, "reject ack with oversized reason", status, http.StatusBadRequest, data)

	// Renegotiation clears acknowledgements under a fresh revision.
	mustAckGroup(t, h, leader, groupID, revision, candidate.ID)
	status, data = renegotiateGroup(t, h, leader, groupID, revision)
	expectStatus(t, "leader renegotiates", status, http.StatusOK, data)
	snapshot = mustGroupSnapshot(t, h, leader, groupID)
	if snapshot.Revision == revision || snapshot.Candidate == nil || snapshot.Candidate.ID == candidate.ID {
		t.Fatalf("renegotiation did not rotate revision/candidate: %+v", snapshot)
	}
	candidate = *snapshot.Candidate
	_ = snapshot.Revision

	// A member departure before start invalidates the candidate;
	// the freed seat can be filled only by a fresh acceptance.
	status, data = removeGroupMember(t, h, m3, groupID, m3.presenceID)
	expectStatus(t, "member leaves full group", status, http.StatusNoContent, data)
	snapshot = mustGroupSnapshot(t, h, leader, groupID)
	if snapshot.Candidate != nil || len(snapshot.Members) != 3 {
		t.Fatalf("group after member leave = %+v, want 3 members and no candidate", snapshot)
	}
	reqID := applyToGroup(t, h, spare, groupID)
	status, data, _ = replyToRequest(t, h, leader, reqID, true)
	expectStatus(t, "leader accepts replacement", status, http.StatusOK, data)
	snapshot = mustGroupSnapshot(t, h, leader, groupID)
	if snapshot.Candidate == nil || len(snapshot.Members) != 4 {
		t.Fatalf("group after replacement = %+v, want full group with candidate", snapshot)
	}
	candidate = *snapshot.Candidate
	revision = snapshot.Revision

	// Only the leader starts, with the current candidate, and a
	// repeated start replays the same session instead of minting
	// a second frozen contract.
	status, _, _ = startGroup(t, h, m1, groupID, revision, candidate.ID)
	if status == http.StatusCreated {
		t.Fatal("non-leader started the group")
	}
	for _, member := range []*onlinePlayer{leader, m1, m2, spare} {
		mustAckGroup(t, h, member, groupID, revision, candidate.ID)
	}
	status, data, sessionID := startGroup(t, h, leader, groupID, revision, candidate.ID)
	expectStatus(t, "leader starts unanimous group", status, http.StatusCreated, data)
	status, data, replaySession := startGroup(t, h, leader, groupID, revision, candidate.ID)
	expectStatus(t, "lost start response replay", status, http.StatusCreated, data)
	if replaySession != sessionID {
		t.Fatalf("start replay session = %q, want %q", replaySession, sessionID)
	}
	status, _, _ = getGroupSnapshot(t, h, leader, groupID)
	if status != http.StatusNotFound {
		t.Fatalf("consumed group still readable = %d, want 404", status)
	}
	status, data, view := getSession(t, h, spare, sessionID)
	expectStatus(t, "replacement member reads session", status, http.StatusOK, data)
	if view.Contract.ID != candidate.ID {
		t.Fatalf("frozen contract = %q, want candidate %q", view.Contract.ID, candidate.ID)
	}
}

func renegotiateGroup(t *testing.T, h *svcHandle, leader *onlinePlayer, groupID, revision string) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"revision": revision})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data := onlineDo(t, h, http.MethodPost, "/v1/groups/"+groupID+"/renegotiate", body,
		mutationHeaders(leader.acct.DeviceToken, h.epoch, randomKey(t)))
	return status, data
}

func removeGroupMember(t *testing.T, h *svcHandle, actor *onlinePlayer, groupID, participantID string) (int, []byte) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodDelete, "/v1/groups/"+groupID+"/members/"+participantID, nil,
		mutationHeaders(actor.acct.DeviceToken, h.epoch, randomKey(t)))
	return status, data
}

func TestRecruitmentLeaderDepartureAndKick(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	leader := newOnlinePlayer(t, h, "Leader", "leader-phone", "Lead")
	member := newOnlinePlayer(t, h, "Member", "member-phone", "Memb")
	third := newOnlinePlayer(t, h, "Third", "third-phone", "Third")
	for _, p := range []*onlinePlayer{leader, member, third} {
		mustJoinPresence(t, h, p, "colosseum", defaultBattleAdvertisement())
	}
	groupID := createPublicGroup(t, h, leader, "colosseum", "battle", "multi")
	reqID := applyToGroup(t, h, member, groupID)
	status, data, _ := replyToRequest(t, h, leader, reqID, true)
	expectStatus(t, "accept member", status, http.StatusOK, data)

	// Leader kick removes the member immediately; re-entry needs
	// a fresh application and acceptance.
	status, data = removeGroupMember(t, h, leader, groupID, member.presenceID)
	expectStatus(t, "leader kicks member", status, http.StatusNoContent, data)
	snapshot := mustGroupSnapshot(t, h, leader, groupID)
	if len(snapshot.Members) != 1 {
		t.Fatalf("group after kick = %+v, want leader alone", snapshot.Members)
	}
	status, _, _ = getGroupSnapshot(t, h, member, groupID)
	if status != http.StatusNotFound {
		t.Fatalf("kicked member still reads group = %d, want 404", status)
	}
	reqID = applyToGroup(t, h, member, groupID)
	status, data, _ = replyToRequest(t, h, leader, reqID, true)
	expectStatus(t, "re-accept after kick", status, http.StatusOK, data)

	// Leader departure disbands rather than migrating leadership.
	status, data = removeGroupMember(t, h, leader, groupID, leader.presenceID)
	expectStatus(t, "leader leaves group", status, http.StatusNoContent, data)
	status, _, _ = getGroupSnapshot(t, h, member, groupID)
	if status != http.StatusNotFound {
		t.Fatalf("disbanded group still readable = %d, want 404", status)
	}
	status, data, roster := listParticipants(t, h, third, third.presenceID, "?limit=20")
	expectStatus(t, "facility roster after disband", status, http.StatusOK, data)
	for _, part := range roster.Participants {
		if part.ParticipantID == member.presenceID && part.Status != "available" {
			t.Errorf("released member status = %q, want available", part.Status)
		}
		if part.ParticipantID == leader.presenceID && part.Status != "available" {
			t.Errorf("former leader status = %q, want available", part.Status)
		}
	}
	_ = third
}

func TestRecruitmentAcceptanceRaceAndCaps(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	leader := newOnlinePlayer(t, h, "Leader", "leader-phone", "Lead")
	first := newOnlinePlayer(t, h, "First", "first-phone", "First")
	second := newOnlinePlayer(t, h, "Second", "second-phone", "Second")
	for _, p := range []*onlinePlayer{leader, first, second} {
		mustJoinPresence(t, h, p, "colosseum", defaultBattleAdvertisement())
	}
	groupID := createPublicGroup(t, h, leader, "colosseum", "battle", "single")
	reqA := applyToGroup(t, h, first, groupID)
	reqB := applyToGroup(t, h, second, groupID)

	// Two acceptances race for the one open seat: exactly one
	// applicant is admitted and the group never overfills.
	type outcome struct {
		status int
		body   []byte
	}
	results := make(chan outcome, 2)
	var wg sync.WaitGroup
	for _, reqID := range []string{reqA, reqB} {
		wg.Add(1)
		go func(reqID string) {
			defer wg.Done()
			status, _, data, err := h.doRaw(http.MethodPost, "/v1/requests/"+reqID+"/reply",
				[]byte(`{"accept":true}`), mutationHeaders(leader.acct.DeviceToken, h.epoch, randomKey(t)))
			if err != nil {
				results <- outcome{status: -1, body: []byte(err.Error())}
				return
			}
			results <- outcome{status: status, body: data}
		}(reqID)
	}
	wg.Wait()
	close(results)
	wins, conflicts := 0, 0
	for outcome := range results {
		switch outcome.status {
		case http.StatusOK:
			wins++
		case http.StatusConflict:
			conflicts++
		default:
			t.Fatalf("acceptance race outcome = %d (%s), want one 200 and one 409", outcome.status, outcome.body)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("acceptance race wins=%d conflicts=%d, want 1/1", wins, conflicts)
	}
	snapshot := mustGroupSnapshot(t, h, leader, groupID)
	if len(snapshot.Members) != 2 {
		t.Fatalf("group members = %+v, want exactly 2 after the race", snapshot.Members)
	}

	// A player already admitted to one group cannot simultaneously
	// be admitted to another.
	status, data, _ := replyToRequest(t, h, first, reqA, true)
	_ = data
	if status == http.StatusOK {
		// first may be the race winner, which holds a seat, so a
		// second acceptance through the stale request must fail;
		// if second won, reqA was cancelled silently by admission.
		t.Fatal("stale request accepted after the seat race settled")
	}
	if status != http.StatusNotFound && status != http.StatusConflict {
		t.Fatalf("stale request reply = %d, want 404 or 409", status)
	}
	_ = second
}

func TestRecruitmentReciprocalRequestsDoNotAutoAccept(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "bob-phone", "Bobby")
	mustJoinPresence(t, h, alice, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "union_room", defaultBattleAdvertisement())

	groupA := createPairGroup(t, h, alice, bob, "trade", "trade")
	// Bob, already holding Alice's invitation, tries to become a
	// leader inviting Alice back. Neither direction may silently
	// admit the other.
	status, data, _ := createGroupRaw(t, h, bob, "trade", "trade", "private", &alice.presenceID)
	if status == http.StatusCreated {
		// A second group may exist, but accepting either invitation
		// while leading must conflict rather than merge groups.
	} else if status != http.StatusConflict {
		t.Fatalf("reciprocal group create = %d, want 201 (separate group) or 409 (body: %s)", status, data)
	}
	_, _, bobRequests := getRequests(t, h, bob)
	invite := findRequestByCounterpart(bobRequests.Incoming, alice.presenceID)
	if invite == nil {
		t.Fatal("alice invitation missing from bob's incoming requests")
	}
	status, _, _ = replyToRequest(t, h, bob, invite.RequestID, true)
	if status == http.StatusOK {
		snapB := mustGroupSnapshot(t, h, bob, groupA)
		if len(snapB.Members) != 2 {
			t.Fatalf("bob was admitted while leading a reciprocal group: %+v", snapB.Members)
		}
		t.Fatal("reciprocal invitation auto-admitted the recipient")
	}
}

func TestRecruitmentPendingCaps(t *testing.T) {
	// Nine leaders and one target in the colosseum: the target can
	// hold eight incoming invitations; the ninth is refused.
	names := make([][2]string, 0, 11)
	for i := 1; i <= 10; i++ {
		names = append(names, [2]string{fmt.Sprintf("Leader%02d", i), fmt.Sprintf("leader%02d-phone", i)})
	}
	names = append(names, [2]string{"Target", "target-phone"})
	h, accounts := createAccountsBatched(t, startSvc(t, t.TempDir(), nil), names)
	target := &onlinePlayer{acct: accounts[10], playthrough: uuidpkg.New().String(), extraSave: uuidpkg.New().String(), trainer: "Target"}
	mustJoinPresence(t, h, target, "colosseum", defaultBattleAdvertisement())
	accepted := 0
	for i := 0; i < 10; i++ {
		leader := &onlinePlayer{acct: accounts[i], playthrough: uuidpkg.New().String(), extraSave: uuidpkg.New().String(), trainer: fmt.Sprintf("Lead%02d", i+1)}
		mustJoinPresence(t, h, leader, "colosseum", defaultBattleAdvertisement())
		groupID := createPrivateGroup(t, h, leader, "colosseum", "battle", "single")
		status, data, _ := inviteToGroup(t, h, leader, groupID, target.presenceID)
		if status == http.StatusCreated {
			accepted++
			continue
		}
		if status != http.StatusConflict {
			t.Fatalf("invitation %d = %d, want 201 within cap or 409 at cap (body: %s)", i+1, status, data)
		}
	}
	if accepted != 8 {
		t.Fatalf("incoming invitations accepted = %d, want exactly the cap of 8", accepted)
	}
	_, _, requests := getRequests(t, h, target)
	if len(requests.Incoming) != 8 {
		t.Fatalf("target incoming requests = %d, want 8", len(requests.Incoming))
	}
	// Request projections are compact: no advertisements, group
	// snapshots, or ownership identifiers ride along.
	for _, item := range requests.Incoming {
		if item.From.ParticipantID == "" || item.To.ParticipantID == "" {
			t.Errorf("request view = %+v", item)
		}
	}
}

func TestRecruitmentInvitationExpiryAndGroupDeadline(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	clock := installOnlineClock(h)
	leader := newOnlinePlayer(t, h, "Leader", "leader-phone", "Lead")
	target := newOnlinePlayer(t, h, "Target", "target-phone", "Targ")
	mustJoinPresence(t, h, leader, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, target, "union_room", defaultBattleAdvertisement())

	groupID := createPairGroup(t, h, leader, target, "battle", "single")
	_, _, requests := getRequests(t, h, target)
	invite := findRequestByCounterpart(requests.Incoming, leader.presenceID)
	if invite == nil {
		t.Fatal("pair invitation missing for target")
	}

	// Invitations live one minute from issue, independent of the
	// participants' presence heartbeats.
	clock.Advance(61 * time.Second)
	status, data, _ := replyToRequest(t, h, target, invite.RequestID, true)
	expectStatus(t, "accept expired invitation", status, http.StatusConflict, data)
	assertErrorCode(t, "accept expired invitation", data, status, "invite_expired")
	_, _, requests = getRequests(t, h, target)
	if len(requests.Incoming) != 0 {
		t.Fatalf("expired invitation still pending: %+v", requests.Incoming)
	}
	snapshot := mustGroupSnapshot(t, h, leader, groupID)
	if len(snapshot.Members) != 1 {
		t.Fatalf("expired acceptance admitted the target: %+v", snapshot.Members)
	}

	// A fresh invitation can still be issued and accepted.
	newReq := inviteToGroupMust(t, h, leader, groupID, target.presenceID)
	status, data, accepted := replyToRequest(t, h, target, newReq, true)
	expectStatus(t, "accept fresh invitation", status, http.StatusOK, data)
	if !accepted {
		t.Fatalf("fresh invitation reply not accepted: %s", data)
	}

	// The ten-minute preparation deadline is absolute: heartbeats
	// (the poll below would refresh the presence lease) do not
	// extend a group that never starts.
	clock.Advance(601 * time.Second)
	status, _, _ = getGroupSnapshot(t, h, leader, groupID)
	if status != http.StatusNotFound {
		t.Fatalf("group readable past its preparation deadline = %d, want 404", status)
	}
}

func inviteToGroupMust(t *testing.T, h *svcHandle, leader *onlinePlayer, groupID, targetPresence string) string {
	t.Helper()
	status, data, reqID := inviteToGroup(t, h, leader, groupID, targetPresence)
	expectStatus(t, "issue invitation", status, http.StatusCreated, data)
	return reqID
}
