package server

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/uuid"
)

// facility is the internal facility vocabulary. Wire structs keep
// plain string facility fields; conversions happen at wire and
// negotiation boundaries.
type facility string

const (
	facilityUnionRoom      facility = "union_room"
	facilityWifiClub       facility = "wifi_club"
	facilityColosseum      facility = "colosseum"
	facilityBattleFrontier facility = "battle_frontier"
)

// invitationKind is the internal kind of a pending request.
type invitationKind string

const (
	invitationInvite      invitationKind = "invite"
	invitationApplication invitationKind = "application"
)

// group is one unstarted recruitment: a leader-owned set of seats
// that becomes a frozen session only on unanimous acknowledgement.
type group struct {
	id         string
	facility   facility
	kind       string
	format     string
	visibility string
	leaderID   string
	capacity   int
	revision   int64
	seats      []*presence

	candidate        *sessionContract
	negotiationError *negotiationErrorWire
	acks             map[string]bool
	rejections       map[string]string
	deadline         time.Time
}

// invitation is a pending targeted invite or group application.
// For an application the sender is the applicant and the recipient
// is the group leader; for an invitation the sender is the leader.
type invitation struct {
	id        string
	groupID   string
	kind      invitationKind
	fromID    string
	toID      string
	expiresAt time.Time
}

// session is a frozen activity. Bindings and the contract never
// change; only the operation reservation and lifecycle state do.
type session struct {
	id                  string
	contract            sessionContract
	bindings            []seatBinding
	frontier            *frontierChallenge
	state               sessionState // active | closing | closed
	reservation         *sessionReservation
	finishedReservation *sessionReservation
	finishedHash        string
	finishedViaFinish   bool
	closeReason         *string
	idleDeadline        time.Time
	closedAt            time.Time
}

type consumedGroup struct {
	sessionID      string
	contractID     string
	revision       string
	leaderPresence string
	leaderAccount  string
	leaderDevice   string
}

type negotiationErrorWire struct {
	Code       string  `json:"code"`
	Capability *string `json:"capability"`
}

type groupMemberWire struct {
	Seat        int             `json:"seat"`
	Participant participantWire `json:"participant"`
}

type rejectionWire struct {
	ParticipantID string `json:"participant_id"`
	Reason        string `json:"reason"`
}

type groupSnapshotWire struct {
	GroupID          string                `json:"group_id"`
	Facility         string                `json:"facility"`
	Kind             string                `json:"kind"`
	Format           string                `json:"format"`
	Visibility       string                `json:"visibility"`
	LeaderID         string                `json:"leader_id"`
	Revision         string                `json:"revision"`
	Members          []groupMemberWire     `json:"members"`
	Acks             []string              `json:"acks"`
	Rejections       []rejectionWire       `json:"rejections"`
	Candidate        *sessionContract      `json:"candidate"`
	NegotiationError *negotiationErrorWire `json:"negotiation_error"`
}

type compactParticipantWire struct {
	ParticipantID string          `json:"participant_id"`
	Profile       presenceProfile `json:"profile"`
	ReportRef     string          `json:"report_ref"`
	Status        string          `json:"status"`
}

type requestActivityWire struct {
	Kind   string `json:"kind"`
	Format string `json:"format"`
}

type requestViewWire struct {
	RequestID string                 `json:"request_id"`
	GroupID   string                 `json:"group_id"`
	Kind      string                 `json:"kind"`
	From      compactParticipantWire `json:"from"`
	To        compactParticipantWire `json:"to"`
	Activity  requestActivityWire    `json:"activity"`
	ExpiresAt string                 `json:"expires_at"`
}

type requestsWire struct {
	Incoming []requestViewWire `json:"incoming"`
	Outgoing []requestViewWire `json:"outgoing"`
}

type sessionViewWire struct {
	SessionID   string          `json:"session_id"`
	BootID      string          `json:"boot_id"`
	State       string          `json:"state"`
	Contract    sessionContract `json:"contract"`
	OperationID *string         `json:"operation_id"`
	CloseReason *string         `json:"close_reason"`
}

func grpMemberCount(grp *group) int {
	count := 0
	for _, seat := range grp.seats {
		if seat != nil {
			count++
		}
	}
	return count
}

func grpSeatOf(grp *group, presenceID string) int {
	for i, seat := range grp.seats {
		if seat != nil && seat.id == presenceID {
			return i
		}
	}
	return -1
}

func (m *onlineManager) groupChangedLocked(grp *group) {
	payload, err := encodeOnline(struct {
		GroupID string `json:"group_id"`
	}{GroupID: grp.id})
	if err != nil {
		return
	}
	for _, seat := range grp.seats {
		if seat != nil {
			m.appendEventLocked(seat, "group_changed", payload)
		}
	}
}

// rebuildCandidateLocked regenerates the candidate for a full group
// (or clears it) and always resets acknowledgements and rejections.
func (m *onlineManager) rebuildCandidateLocked(grp *group) {
	grp.candidate = nil
	grp.negotiationError = nil
	grp.acks = map[string]bool{}
	grp.rejections = map[string]string{}
	if grpMemberCount(grp) < grp.capacity {
		return
	}
	ads := make([]advertisement, 0, grp.capacity)
	ordered := make([]*presence, 0, grp.capacity)
	for _, seat := range grp.seats {
		if seat == nil {
			return
		}
		ads = append(ads, cloneAdvertisement(seat.advertisement))
		ordered = append(ordered, seat)
	}
	agreement, err := negotiateSession(string(grp.facility), grp.kind, grp.format, ads)
	if err != nil {
		apiErr := asAPIError(err)
		negErr := &negotiationErrorWire{Code: apiErr.Code}
		if capability := apiErr.Details["capability"]; capability != "" {
			copied := capability
			negErr.Capability = &copied
		}
		grp.negotiationError = negErr
		return
	}
	participants := make([]contractParticipant, len(agreement.Participants))
	for i, seat := range agreement.Participants {
		var side *int
		if seat.Side != nil {
			side = intPtr(*seat.Side)
		}
		participants[i] = contractParticipant{
			Seat:          seat.Seat,
			ParticipantID: ordered[i].id,
			Side:          side,
			Battlers:      append([]int{}, seat.Battlers...),
		}
		if participants[i].Battlers == nil {
			participants[i].Battlers = []int{}
		}
	}
	caps := agreement.Capabilities
	if caps == nil {
		caps = map[string]string{}
	}
	grp.candidate = &sessionContract{
		ID:           uuid.New().String(),
		Revision:     strconv.FormatInt(grp.revision, 10),
		Facility:     string(grp.facility),
		Kind:         grp.kind,
		Format:       grp.format,
		Engine:       agreement.Engine,
		Ruleset:      agreement.Ruleset,
		Capabilities: caps,
		Participants: participants,
	}
}

// removeMemberLocked clears one seat and invalidates the candidate.
// The caller handles group_changed notification for survivors.
func (m *onlineManager) removeMemberLocked(grp *group, member *presence) {
	seat := grpSeatOf(grp, member.id)
	if seat < 0 {
		return
	}
	grp.seats[seat] = nil
	member.groupID = ""
	grp.revision++
	m.rebuildCandidateLocked(grp)
	for _, affected := range m.cancelRequestsWhereLocked(func(req *invitation) bool {
		return req.fromID == member.id || req.toID == member.id
	}) {
		if other := m.byPresence[affected]; other != nil && grpSeatOf(grp, other.id) < 0 {
			m.appendInvalidationLocked(other)
		}
	}
	if grpMemberCount(grp) > 0 {
		m.groupChangedLocked(grp)
	}
}

func (m *onlineManager) disbandGroupLocked(grp *group) {
	members := make([]*presence, 0, len(grp.seats))
	for _, seat := range grp.seats {
		if seat != nil {
			seat.groupID = ""
			members = append(members, seat)
		}
	}
	for _, affected := range m.cancelRequestsWhereLocked(func(req *invitation) bool {
		return req.groupID == grp.id
	}) {
		if other := m.byPresence[affected]; other != nil {
			m.appendInvalidationLocked(other)
		}
	}
	delete(m.groups, grp.id)
	for _, member := range members {
		m.appendInvalidationLocked(member)
	}
}

// cancelRequestsWhereLocked deletes matching requests and returns
// the counterpart presence ids worth an invalidation.
func (m *onlineManager) cancelRequestsWhereLocked(match func(*invitation) bool) []string {
	var affected []string
	for id, req := range m.requests {
		if !match(req) {
			continue
		}
		delete(m.requests, id)
		affected = append(affected, req.fromID, req.toID)
	}
	return affected
}

// findPendingLocked returns the first request matching match, or nil.
// Callers include the strict expiry predicate (now.Before(expiresAt))
// in match.
func (m *onlineManager) findPendingLocked(match func(*invitation) bool) *invitation {
	for _, pending := range m.requests {
		if match(pending) {
			return pending
		}
	}
	return nil
}

// pendingCounts tallies unexpired requests in one pass: incoming to
// presenceID, outgoing from presenceID, and for groupID. An empty
// presenceID or groupID disables that tally.
type pendingCounts struct {
	incoming int
	outgoing int
	forGroup int
}

func (m *onlineManager) pendingCountsLocked(now time.Time, presenceID, groupID string) pendingCounts {
	var counts pendingCounts
	for _, req := range m.requests {
		if !now.Before(req.expiresAt) {
			continue
		}
		if presenceID != "" {
			if req.toID == presenceID {
				counts.incoming++
			}
			if req.fromID == presenceID {
				counts.outgoing++
			}
		}
		if groupID != "" && req.groupID == groupID {
			counts.forGroup++
		}
	}
	return counts
}

func (m *onlineManager) groupSnapshotLocked(viewer *presence, grp *group) groupSnapshotWire {
	snapshot := groupSnapshotWire{
		GroupID:    grp.id,
		Facility:   string(grp.facility),
		Kind:       grp.kind,
		Format:     grp.format,
		Visibility: grp.visibility,
		LeaderID:   grp.leaderID,
		Revision:   strconv.FormatInt(grp.revision, 10),
		Members:    []groupMemberWire{},
		Acks:       []string{},
		Rejections: []rejectionWire{},
	}
	for i, seat := range grp.seats {
		if seat == nil {
			continue
		}
		snapshot.Members = append(snapshot.Members, groupMemberWire{
			Seat:        i,
			Participant: m.participantViewLocked(viewer, seat, nil),
		})
		if grp.acks[seat.id] {
			snapshot.Acks = append(snapshot.Acks, seat.id)
		}
		if reason, rejected := grp.rejections[seat.id]; rejected {
			snapshot.Rejections = append(snapshot.Rejections, rejectionWire{
				ParticipantID: seat.id,
				Reason:        reason,
			})
		}
	}
	if grp.candidate != nil {
		candidate := cloneContract(*grp.candidate)
		snapshot.Candidate = &candidate
	}
	if grp.negotiationError != nil {
		negErr := *grp.negotiationError
		if negErr.Capability != nil {
			capability := *negErr.Capability
			negErr.Capability = &capability
		}
		snapshot.NegotiationError = &negErr
	}
	return snapshot
}

func (m *onlineManager) sessionViewLocked(sess *session) sessionViewWire {
	view := sessionViewWire{
		SessionID: sess.id,
		BootID:    m.srv.bootID,
		State:     string(sess.state),
		Contract:  cloneContract(sess.contract),
	}
	if sess.reservation != nil {
		view.OperationID = strPtr(sess.reservation.OperationID)
	}
	if sess.closeReason != nil {
		view.CloseReason = strPtr(*sess.closeReason)
	}
	return view
}

// --- group HTTP handlers ---

// requireMutualFriend reports notFound when accountB is not a mutual
// friend of accountA, and unavailable when the lookup itself fails.
// Callers copy both account IDs out under m.mu and call this without
// holding it.
func (s *Server) requireMutualFriend(ctx context.Context, accountA, accountB string) error {
	mutuals, err := s.mutualFriends(ctx, accountA)
	if err != nil {
		return unavailableError()
	}
	for _, row := range mutuals {
		if row.accountID == accountB {
			return nil
		}
	}
	return notFoundError()
}

type createGroupWire struct {
	Kind       *string `json:"kind"`
	Format     *string `json:"format"`
	Visibility *string `json:"visibility"`
	TargetID   *string `json:"target_id"`
}

func (s *Server) createGroup(w http.ResponseWriter, r *http.Request, presenceID string) {
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req createGroupWire
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Kind == nil || req.Format == nil || req.Visibility == nil {
		s.writeError(w, r, invalidRequest("kind, format, and visibility are required"))
		return
	}
	capacity := formatCapacity(string(presenceFacilityHint(*req.Kind, *req.Format)), *req.Kind, *req.Format)
	if capacity == 0 {
		s.writeError(w, r, invalidRequest("unsupported facility, kind, and format combination"))
		return
	}
	if *req.Visibility != "public" && *req.Visibility != "private" {
		s.writeError(w, r, invalidRequest("visibility must be public or private"))
		return
	}
	if req.TargetID != nil && !canonicalUUID(*req.TargetID) {
		s.writeError(w, r, invalidRequest("target_id must be a canonical UUID"))
		return
	}
	// The facility-specific visibility rules need the leader's
	// facility, resolved inside the gate; the matrix itself only
	// depends on kind/format pairs that are unambiguous, so the
	// handler rechecks it there.

	s.runOnlineWriteCollected(w, r, http.MethodPost, rawBody, func(p principal, works *[]closeWork) (onlineReply, error) {
		m := s.online
		now := m.now()
		m.mu.Lock()
		*works = append(*works, m.sweepLocked(now)...)
		leader := m.boundPresenceLocked(p, presenceID)
		if leader == nil {
			m.mu.Unlock()
			return onlineReply{}, notFoundError()
		}
		facility := facility(leader.facility)
		capacity := formatCapacity(string(facility), *req.Kind, *req.Format)
		if capacity == 0 {
			m.mu.Unlock()
			return onlineReply{}, invalidRequest("unsupported facility, kind, and format combination")
		}
		switch facility {
		case facilityUnionRoom:
			if *req.Visibility != "private" || req.TargetID == nil {
				m.mu.Unlock()
				return onlineReply{}, invalidRequest("Union Room groups are private pairs")
			}
		case facilityWifiClub:
			if *req.Visibility == "private" && req.TargetID == nil {
				m.mu.Unlock()
				return onlineReply{}, invalidRequest("private Wi-Fi groups require a target")
			}
			if *req.Visibility == "public" && req.TargetID != nil {
				m.mu.Unlock()
				return onlineReply{}, invalidRequest("public Wi-Fi groups take no target")
			}
		case facilityColosseum:
			if req.TargetID != nil {
				m.mu.Unlock()
				return onlineReply{}, invalidRequest("Colosseum targets use invitations")
			}
		}
		if leader.groupID != "" || leader.sessionID != "" {
			m.mu.Unlock()
			return onlineReply{}, conflictError("presence_busy", "presence is already grouped or in a session")
		}
		if len(m.groups) >= maxGroups {
			m.mu.Unlock()
			return onlineReply{}, newAPIError(http.StatusServiceUnavailable, "online_full", "online capacity reached", true)
		}
		var target *presence
		if req.TargetID != nil {
			candidate, ok := m.byPresence[*req.TargetID]
			if !ok || !m.visibleToLocked(leader, candidate) {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			target = candidate
			targetCounts := m.pendingCountsLocked(now, target.id, "")
			leaderCounts := m.pendingCountsLocked(now, leader.id, "")
			if len(m.requests) >= maxPendingRequests ||
				targetCounts.incoming >= maxPendingPerDst ||
				leaderCounts.outgoing >= maxPendingPerGrp {
				m.mu.Unlock()
				return onlineReply{}, conflictError("request_limit", "pending request limit reached")
			}
		}
		targetAccount := ""
		if target != nil {
			targetAccount = target.accountID
		}
		m.touchLocked(leader, now)
		m.mu.Unlock()

		if facility == facilityWifiClub && target != nil {
			if err := s.requireMutualFriend(r.Context(), p.accountID, targetAccount); err != nil {
				return onlineReply{}, err
			}
		}

		m.mu.Lock()
		*works = append(*works, m.sweepLocked(m.now())...)
		leader = m.boundPresenceLocked(p, presenceID)
		if leader == nil || leader.groupID != "" || leader.sessionID != "" {
			m.mu.Unlock()
			if leader == nil {
				return onlineReply{}, notFoundError()
			}
			return onlineReply{}, conflictError("presence_busy", "presence is already grouped or in a session")
		}
		if target != nil {
			candidate, ok := m.byPresence[target.id]
			if !ok || !m.visibleToLocked(leader, candidate) {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			target = candidate
		}
		grp := &group{
			id:         uuid.New().String(),
			facility:   facility,
			kind:       *req.Kind,
			format:     *req.Format,
			visibility: *req.Visibility,
			leaderID:   leader.id,
			capacity:   capacity,
			revision:   1,
			seats:      make([]*presence, capacity),
			acks:       map[string]bool{},
			rejections: map[string]string{},
			deadline:   m.now().Add(groupLifetime),
		}
		grp.seats[0] = leader
		leader.groupID = grp.id
		m.groups[grp.id] = grp
		if target != nil {
			reqID := uuid.New().String()
			m.requests[reqID] = &invitation{
				id:        reqID,
				groupID:   grp.id,
				kind:      invitationInvite,
				fromID:    leader.id,
				toID:      target.id,
				expiresAt: m.now().Add(invitationLifetime),
			}
			m.appendInvalidationLocked(target)
		}
		m.groupChangedLocked(grp)
		if grp.visibility == "public" {
			m.invalidateFacilityLocked(string(facility), leader.id)
		}
		body, encErr := encodeOnline(struct {
			GroupID  string `json:"group_id"`
			Revision string `json:"revision"`
		}{GroupID: grp.id, Revision: strconv.FormatInt(grp.revision, 10)})
		m.mu.Unlock()
		if encErr != nil {
			return onlineReply{}, encErr
		}
		return onlineReply{status: http.StatusCreated, body: body}, nil
	})
}

// presenceFacilityHint is only a pre-gate matrix sanity check helper;
// the authoritative check uses the leader's facility inside the gate.
func presenceFacilityHint(kind, format string) facility {
	for _, hinted := range []facility{facilityUnionRoom, facilityWifiClub, facilityColosseum, facilityBattleFrontier} {
		if formatCapacity(string(hinted), kind, format) > 0 {
			return hinted
		}
	}
	return ""
}

func (s *Server) getGroup(w http.ResponseWriter, r *http.Request, groupID string) {
	s.runOnlineRead(w, r, func(p principal) (onlineReply, error) {
		m := s.online
		m.mu.Lock()
		works := m.sweepLocked(m.now())
		grp, ok := m.groups[groupID]
		if !ok {
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineReply{}, notFoundError()
		}
		seat := -1
		var viewer *presence
		for i, member := range grp.seats {
			if member != nil && member.accountID == p.accountID && member.deviceID == p.deviceID && !member.closing {
				seat = i
				viewer = member
				break
			}
		}
		if seat < 0 || viewer == nil {
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineReply{}, notFoundError()
		}
		m.touchLocked(viewer, m.now())
		snapshot := m.groupSnapshotLocked(viewer, grp)
		m.mu.Unlock()
		s.dispatchCloseWorks(works)
		body, encErr := encodeOnline(snapshot)
		if encErr != nil {
			return onlineReply{}, encErr
		}
		return onlineReply{status: http.StatusOK, body: body}, nil
	})
}

func (s *Server) deleteGroupMember(w http.ResponseWriter, r *http.Request, groupID, participantID string) {
	if r.ContentLength > 0 {
		s.writeError(w, r, invalidRequest("DELETE requests must not carry a body"))
		return
	}
	s.runOnlineWrite(w, r, http.MethodDelete, []byte{}, func(p principal) (onlineReply, error) {
		m := s.online
		m.mu.Lock()
		works := m.sweepLocked(m.now())
		grp, ok := m.groups[groupID]
		if !ok {
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineReply{}, notFoundError()
		}
		var actor, target *presence
		for _, member := range grp.seats {
			if member == nil {
				continue
			}
			if member.accountID == p.accountID && member.deviceID == p.deviceID && !member.closing {
				actor = member
			}
			if member.id == participantID {
				target = member
			}
		}
		if actor == nil || target == nil {
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineReply{}, notFoundError()
		}
		m.touchLocked(actor, m.now())
		if actor.id == target.id && actor.id == grp.leaderID {
			m.disbandGroupLocked(grp)
			m.invalidateFacilityLocked(string(grp.facility), "")
		} else if actor.id == target.id || actor.id == grp.leaderID {
			m.removeMemberLocked(grp, target)
			m.appendInvalidationLocked(target)
			m.invalidateFacilityLocked(string(grp.facility), target.id)
		} else {
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineReply{}, notFoundError()
		}
		m.mu.Unlock()
		s.dispatchCloseWorks(works)
		return onlineReply{status: http.StatusNoContent, body: []byte{}}, nil
	})
}
