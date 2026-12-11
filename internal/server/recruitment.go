package server

import (
	"net/http"
	"sort"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/portemon-nitro/portemon-server/internal/uuid"
)

// group is one unstarted recruitment: a leader-owned set of seats
// that becomes a frozen session only on unanimous acknowledgement.
type group struct {
	id         string
	facility   string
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
	kind      string // invite | application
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
	state               string // active | closing | closed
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
	agreement, err := negotiateSession(grp.facility, grp.kind, grp.format, ads)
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
		Facility:     grp.facility,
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
	member.groupID = nil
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
			seat.groupID = nil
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

func (m *onlineManager) pendingIncomingLocked(presenceID string, now time.Time) int {
	count := 0
	for _, req := range m.requests {
		if req.toID == presenceID && now.Before(req.expiresAt) {
			count++
		}
	}
	return count
}

func (m *onlineManager) pendingOutgoingForPresenceLocked(presenceID string, now time.Time) int {
	count := 0
	for _, req := range m.requests {
		if req.fromID == presenceID && now.Before(req.expiresAt) {
			count++
		}
	}
	return count
}

func (m *onlineManager) pendingForGroupLocked(groupID string, now time.Time) int {
	count := 0
	for _, req := range m.requests {
		if req.groupID == groupID && now.Before(req.expiresAt) {
			count++
		}
	}
	return count
}

func (m *onlineManager) groupSnapshotLocked(viewer *presence, grp *group) groupSnapshotWire {
	snapshot := groupSnapshotWire{
		GroupID:    grp.id,
		Facility:   grp.facility,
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
		State:     sess.state,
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
	capacity := formatCapacity(presenceFacilityHint(*req.Kind, *req.Format), *req.Kind, *req.Format)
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

	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		key, keyErr := onlineKey(r)
		if keyErr != nil {
			return onlineOutcome{err: keyErr}
		}
		m := s.online
		var callbackWorks []closeWork
		reply, receiptErr := m.withReceipt(p, http.MethodPost, r.URL.Path, key, rawBody, func() (onlineReply, error) {
			now := m.now()
			m.mu.Lock()
			callbackWorks = append(callbackWorks, m.sweepLocked(now)...)
			leader := m.boundPresenceLocked(p, presenceID)
			if leader == nil {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			facility := leader.facility
			capacity := formatCapacity(facility, *req.Kind, *req.Format)
			if capacity == 0 {
				m.mu.Unlock()
				return onlineReply{}, invalidRequest("unsupported facility, kind, and format combination")
			}
			switch facility {
			case "union_room":
				if *req.Visibility != "private" || req.TargetID == nil {
					m.mu.Unlock()
					return onlineReply{}, invalidRequest("Union Room groups are private pairs")
				}
			case "wifi_club":
				if *req.Visibility == "private" && req.TargetID == nil {
					m.mu.Unlock()
					return onlineReply{}, invalidRequest("private Wi-Fi groups require a target")
				}
				if *req.Visibility == "public" && req.TargetID != nil {
					m.mu.Unlock()
					return onlineReply{}, invalidRequest("public Wi-Fi groups take no target")
				}
			case "colosseum":
				if req.TargetID != nil {
					m.mu.Unlock()
					return onlineReply{}, invalidRequest("Colosseum targets use invitations")
				}
			}
			if leader.groupID != nil || leader.sessionID != nil {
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
				if len(m.requests) >= maxPendingRequests ||
					m.pendingIncomingLocked(target.id, now) >= maxPendingPerDst ||
					m.pendingOutgoingForPresenceLocked(leader.id, now) >= maxPendingPerGrp {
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

			if facility == "wifi_club" && target != nil {
				mutuals, err := s.mutualFriends(r.Context(), p.accountID)
				if err != nil {
					return onlineReply{}, unavailableError()
				}
				found := false
				for _, row := range mutuals {
					if row.accountID == targetAccount {
						found = true
						break
					}
				}
				if !found {
					return onlineReply{}, notFoundError()
				}
			}

			m.mu.Lock()
			callbackWorks = append(callbackWorks, m.sweepLocked(m.now())...)
			leader = m.boundPresenceLocked(p, presenceID)
			if leader == nil || leader.groupID != nil || leader.sessionID != nil {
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
			leader.groupID = strPtr(grp.id)
			m.groups[grp.id] = grp
			if target != nil {
				reqID := uuid.New().String()
				m.requests[reqID] = &invitation{
					id:        reqID,
					groupID:   grp.id,
					kind:      "invite",
					fromID:    leader.id,
					toID:      target.id,
					expiresAt: m.now().Add(invitationLifetime),
				}
				m.appendInvalidationLocked(target)
			}
			m.groupChangedLocked(grp)
			if grp.visibility == "public" {
				m.invalidateFacilityLocked(facility, leader.id)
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
		s.dispatchCloseWorks(callbackWorks)
		if receiptErr != nil {
			return onlineOutcome{err: receiptErr}
		}
		return onlineOutcome{status: reply.status, body: reply.body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

// presenceFacilityHint is only a pre-gate matrix sanity check helper;
// the authoritative check uses the leader's facility inside the gate.
func presenceFacilityHint(kind, format string) string {
	for _, facility := range []string{"union_room", "wifi_club", "colosseum", "battle_frontier"} {
		if formatCapacity(facility, kind, format) > 0 {
			return facility
		}
	}
	return ""
}

func (s *Server) getGroup(w http.ResponseWriter, r *http.Request, groupID string) {
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, false)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		m := s.online
		m.mu.Lock()
		works := m.sweepLocked(m.now())
		grp, ok := m.groups[groupID]
		if !ok {
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineOutcome{err: notFoundError()}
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
			return onlineOutcome{err: notFoundError()}
		}
		m.touchLocked(viewer, m.now())
		snapshot := m.groupSnapshotLocked(viewer, grp)
		m.mu.Unlock()
		s.dispatchCloseWorks(works)
		body, encErr := encodeOnline(snapshot)
		if encErr != nil {
			return onlineOutcome{err: encErr}
		}
		return onlineOutcome{status: http.StatusOK, body: body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

type inviteWire struct {
	RecipientID *string `json:"recipient_id"`
	Revision    *string `json:"revision"`
}

func (s *Server) createInvitation(w http.ResponseWriter, r *http.Request, groupID string) {
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req inviteWire
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.RecipientID == nil || req.Revision == nil || !canonicalUUID(*req.RecipientID) {
		s.writeError(w, r, invalidRequest("recipient_id and revision are required"))
		return
	}
	if _, ok := parseDecimalString(*req.Revision); !ok {
		s.writeError(w, r, invalidRequest("revision must be a canonical decimal string"))
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		key, keyErr := onlineKey(r)
		if keyErr != nil {
			return onlineOutcome{err: keyErr}
		}
		m := s.online
		var callbackWorks []closeWork
		reply, receiptErr := m.withReceipt(p, http.MethodPost, r.URL.Path, key, rawBody, func() (onlineReply, error) {
			now := m.now()
			m.mu.Lock()
			callbackWorks = append(callbackWorks, m.sweepLocked(now)...)
			grp, ok := m.groups[groupID]
			if !ok {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			leader := grp.seats[0]
			if leader == nil || leader.accountID != p.accountID || leader.deviceID != p.deviceID || leader.closing {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			if strconv.FormatInt(grp.revision, 10) != *req.Revision {
				m.mu.Unlock()
				return onlineReply{}, conflictError("group_revision_conflict", "group revision does not match")
			}
			if grpMemberCount(grp) >= grp.capacity {
				m.mu.Unlock()
				return onlineReply{}, conflictError("group_full", "group has no open seat")
			}
			recipient, ok := m.byPresence[*req.RecipientID]
			if !ok || !m.visibleToLocked(leader, recipient) || grpSeatOf(grp, recipient.id) >= 0 {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			recipientAccount := recipient.accountID
			m.touchLocked(leader, now)
			m.mu.Unlock()

			if grp.facility == "wifi_club" {
				mutuals, err := s.mutualFriends(r.Context(), p.accountID)
				if err != nil {
					return onlineReply{}, unavailableError()
				}
				found := false
				for _, row := range mutuals {
					if row.accountID == recipientAccount {
						found = true
						break
					}
				}
				if !found {
					return onlineReply{}, notFoundError()
				}
			}

			m.mu.Lock()
			callbackWorks = append(callbackWorks, m.sweepLocked(m.now())...)
			grp, ok = m.groups[groupID]
			if !ok {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			leader = grp.seats[0]
			if leader == nil || leader.accountID != p.accountID || leader.deviceID != p.deviceID || leader.closing {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			if strconv.FormatInt(grp.revision, 10) != *req.Revision {
				m.mu.Unlock()
				return onlineReply{}, conflictError("group_revision_conflict", "group revision does not match")
			}
			if grpMemberCount(grp) >= grp.capacity {
				m.mu.Unlock()
				return onlineReply{}, conflictError("group_full", "group has no open seat")
			}
			recipient, ok = m.byPresence[*req.RecipientID]
			if !ok || !m.visibleToLocked(leader, recipient) || grpSeatOf(grp, recipient.id) >= 0 {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			nowLocked := m.now()
			for _, pending := range m.requests {
				if pending.kind == "invite" && pending.groupID == grp.id && pending.toID == recipient.id &&
					nowLocked.Before(pending.expiresAt) {
					body, encErr := encodeOnline(struct {
						RequestID string `json:"request_id"`
						ExpiresAt string `json:"expires_at"`
					}{RequestID: pending.id, ExpiresAt: formatUnix(pending.expiresAt.Unix())})
					m.mu.Unlock()
					if encErr != nil {
						return onlineReply{}, encErr
					}
					return onlineReply{status: http.StatusCreated, body: body}, nil
				}
			}
			if len(m.requests) >= maxPendingRequests ||
				m.pendingIncomingLocked(recipient.id, nowLocked) >= maxPendingPerDst ||
				m.pendingForGroupLocked(grp.id, nowLocked) >= maxPendingPerGrp {
				m.mu.Unlock()
				return onlineReply{}, conflictError("request_limit", "pending request limit reached")
			}
			reqID := uuid.New().String()
			expiresAt := nowLocked.Add(invitationLifetime)
			m.requests[reqID] = &invitation{
				id:        reqID,
				groupID:   grp.id,
				kind:      "invite",
				fromID:    leader.id,
				toID:      recipient.id,
				expiresAt: expiresAt,
			}
			m.appendInvalidationLocked(recipient)
			body, encErr := encodeOnline(struct {
				RequestID string `json:"request_id"`
				ExpiresAt string `json:"expires_at"`
			}{RequestID: reqID, ExpiresAt: formatUnix(expiresAt.Unix())})
			m.mu.Unlock()
			if encErr != nil {
				return onlineReply{}, encErr
			}
			return onlineReply{status: http.StatusCreated, body: body}, nil
		})
		s.dispatchCloseWorks(callbackWorks)
		if receiptErr != nil {
			return onlineOutcome{err: receiptErr}
		}
		return onlineOutcome{status: reply.status, body: reply.body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

type applicationWire struct {
	Revision *string `json:"revision"`
}

func (s *Server) createApplication(w http.ResponseWriter, r *http.Request, groupID string) {
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req applicationWire
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Revision == nil {
		s.writeError(w, r, invalidRequest("revision is required"))
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		key, keyErr := onlineKey(r)
		if keyErr != nil {
			return onlineOutcome{err: keyErr}
		}
		m := s.online
		var callbackWorks []closeWork
		reply, receiptErr := m.withReceipt(p, http.MethodPost, r.URL.Path, key, rawBody, func() (onlineReply, error) {
			now := m.now()
			m.mu.Lock()
			callbackWorks = append(callbackWorks, m.sweepLocked(now)...)
			grp, ok := m.groups[groupID]
			if !ok || grp.visibility != "public" {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			leader := grp.seats[0]
			if leader == nil || leader.closing {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			// The applicant is identified by its live presence on
			// this device; find it through the account index.
			applicantBind := func() *presence {
				for _, candidate := range m.byPresence {
					if candidate.accountID == p.accountID && candidate.deviceID == p.deviceID && !candidate.closing {
						return candidate
					}
				}
				return nil
			}
			applicant := applicantBind()
			if applicant == nil || applicant.facility != grp.facility || grpSeatOf(grp, applicant.id) >= 0 {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			if applicant.groupID != nil || applicant.sessionID != nil {
				m.mu.Unlock()
				return onlineReply{}, conflictError("presence_busy", "applicant is already grouped or in a session")
			}
			// The revision is revalidated after the mutual-friend
			// check below: a group the applicant cannot see reads
			// as missing (404) before any revision refusal.
			if grpMemberCount(grp) >= grp.capacity {
				m.mu.Unlock()
				return onlineReply{}, conflictError("group_full", "group has no open seat")
			}
			leaderAccount := leader.accountID
			applicantID := applicant.id
			m.touchLocked(applicant, now)
			m.mu.Unlock()

			if grp.facility == "wifi_club" {
				mutuals, err := s.mutualFriends(r.Context(), leaderAccount)
				if err != nil {
					return onlineReply{}, unavailableError()
				}
				found := false
				for _, row := range mutuals {
					if row.accountID == p.accountID {
						found = true
						break
					}
				}
				if !found {
					return onlineReply{}, notFoundError()
				}
			}

			m.mu.Lock()
			callbackWorks = append(callbackWorks, m.sweepLocked(m.now())...)
			grp, ok = m.groups[groupID]
			if !ok || grp.visibility != "public" {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			leader = grp.seats[0]
			applicant = m.byPresence[applicantID]
			if leader == nil || leader.closing || applicant == nil || applicant.closing ||
				applicant.facility != grp.facility || grpSeatOf(grp, applicant.id) >= 0 {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			if applicant.groupID != nil || applicant.sessionID != nil {
				m.mu.Unlock()
				return onlineReply{}, conflictError("presence_busy", "applicant is already grouped or in a session")
			}
			if strconv.FormatInt(grp.revision, 10) != *req.Revision {
				m.mu.Unlock()
				return onlineReply{}, conflictError("group_revision_conflict", "group revision does not match")
			}
			if grpMemberCount(grp) >= grp.capacity {
				m.mu.Unlock()
				return onlineReply{}, conflictError("group_full", "group has no open seat")
			}
			nowLocked := m.now()
			for _, pending := range m.requests {
				if pending.kind == "application" && pending.groupID == grp.id && pending.fromID == applicant.id &&
					nowLocked.Before(pending.expiresAt) {
					body, encErr := encodeOnline(struct {
						RequestID string `json:"request_id"`
						ExpiresAt string `json:"expires_at"`
					}{RequestID: pending.id, ExpiresAt: formatUnix(pending.expiresAt.Unix())})
					m.mu.Unlock()
					if encErr != nil {
						return onlineReply{}, encErr
					}
					return onlineReply{status: http.StatusCreated, body: body}, nil
				}
			}
			if len(m.requests) >= maxPendingRequests ||
				m.pendingOutgoingForPresenceLocked(applicant.id, nowLocked) >= maxPendingPerGrp ||
				m.pendingIncomingLocked(leader.id, nowLocked) >= maxPendingPerDst {
				m.mu.Unlock()
				return onlineReply{}, conflictError("request_limit", "pending request limit reached")
			}
			reqID := uuid.New().String()
			expiresAt := nowLocked.Add(invitationLifetime)
			m.requests[reqID] = &invitation{
				id:        reqID,
				groupID:   grp.id,
				kind:      "application",
				fromID:    applicant.id,
				toID:      leader.id,
				expiresAt: expiresAt,
			}
			m.appendInvalidationLocked(leader)
			body, encErr := encodeOnline(struct {
				RequestID string `json:"request_id"`
				ExpiresAt string `json:"expires_at"`
			}{RequestID: reqID, ExpiresAt: formatUnix(expiresAt.Unix())})
			m.mu.Unlock()
			if encErr != nil {
				return onlineReply{}, encErr
			}
			return onlineReply{status: http.StatusCreated, body: body}, nil
		})
		s.dispatchCloseWorks(callbackWorks)
		if receiptErr != nil {
			return onlineOutcome{err: receiptErr}
		}
		return onlineOutcome{status: reply.status, body: reply.body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

func (m *onlineManager) compactLocked(pres *presence) compactParticipantWire {
	return compactParticipantWire{
		ParticipantID: pres.id,
		Profile:       pres.profile,
		ReportRef:     pres.reportRef,
		Status:        m.statusOfLocked(pres),
	}
}

func (s *Server) listRequests(w http.ResponseWriter, r *http.Request, presenceID string) {
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, false)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		m := s.online
		m.mu.Lock()
		works := m.sweepLocked(m.now())
		viewer := m.boundPresenceLocked(p, presenceID)
		if viewer == nil {
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineOutcome{err: notFoundError()}
		}
		m.touchLocked(viewer, m.now())
		now := m.now()
		for id, req := range m.requests {
			if !now.Before(req.expiresAt) && (req.fromID == viewer.id || req.toID == viewer.id) {
				delete(m.requests, id)
			}
		}
		result := requestsWire{Incoming: []requestViewWire{}, Outgoing: []requestViewWire{}}
		var ordered []*invitation
		for _, req := range m.requests {
			if req.fromID == viewer.id || req.toID == viewer.id {
				ordered = append(ordered, req)
			}
		}
		sort.Slice(ordered, func(i, j int) bool { return ordered[i].id < ordered[j].id })
		for _, req := range ordered {
			from := m.byPresence[req.fromID]
			to := m.byPresence[req.toID]
			grp := m.groups[req.groupID]
			if from == nil || to == nil || grp == nil {
				continue
			}
			view := requestViewWire{
				RequestID: req.id,
				GroupID:   req.groupID,
				Kind:      req.kind,
				From:      m.compactLocked(from),
				To:        m.compactLocked(to),
				Activity:  requestActivityWire{Kind: grp.kind, Format: grp.format},
				ExpiresAt: formatUnix(req.expiresAt.Unix()),
			}
			if req.toID == viewer.id {
				result.Incoming = append(result.Incoming, view)
			} else {
				result.Outgoing = append(result.Outgoing, view)
			}
		}
		m.mu.Unlock()
		s.dispatchCloseWorks(works)
		body, encErr := encodeOnline(result)
		if encErr != nil {
			return onlineOutcome{err: encErr}
		}
		return onlineOutcome{status: http.StatusOK, body: body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

type replyWire struct {
	Accept *bool `json:"accept"`
}

func (s *Server) replyRequest(w http.ResponseWriter, r *http.Request, requestID string) {
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req replyWire
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Accept == nil {
		s.writeError(w, r, invalidRequest("accept is required"))
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		key, keyErr := onlineKey(r)
		if keyErr != nil {
			return onlineOutcome{err: keyErr}
		}
		m := s.online
		var callbackWorks []closeWork
		reply, receiptErr := m.withReceipt(p, http.MethodPost, r.URL.Path, key, rawBody, func() (onlineReply, error) {
			now := m.now()
			m.mu.Lock()
			callbackWorks = append(callbackWorks, m.sweepLocked(now)...)
			pending, ok := m.requests[requestID]
			if !ok {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			if !now.Before(pending.expiresAt) {
				delete(m.requests, requestID)
				if sender := m.byPresence[pending.fromID]; sender != nil {
					m.appendInvalidationLocked(sender)
				}
				m.mu.Unlock()
				return onlineReply{}, conflictError("invite_expired", "invitation has expired")
			}
			actor, ok := m.byPresence[pending.toID]
			if !ok || actor.accountID != p.accountID || actor.deviceID != p.deviceID || actor.closing {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			if !*req.Accept {
				delete(m.requests, requestID)
				m.touchLocked(actor, now)
				if sender := m.byPresence[pending.fromID]; sender != nil {
					m.appendInvalidationLocked(sender)
				}
				body, encErr := encodeOnline(struct {
					RequestID string `json:"request_id"`
					GroupID   string `json:"group_id"`
					Accepted  bool   `json:"accepted"`
				}{RequestID: pending.id, GroupID: pending.groupID, Accepted: false})
				m.mu.Unlock()
				if encErr != nil {
					return onlineReply{}, encErr
				}
				return onlineReply{status: http.StatusOK, body: body}, nil
			}
			grp, ok := m.groups[pending.groupID]
			if !ok {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			admitteeID := pending.toID
			if pending.kind == "application" {
				admitteeID = pending.fromID
			}
			admittee := m.byPresence[admitteeID]
			leader := grp.seats[0]
			if admittee == nil || admittee.closing || leader == nil || leader.closing {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			if admittee.groupID != nil || admittee.sessionID != nil || grpSeatOf(grp, admittee.id) >= 0 {
				m.mu.Unlock()
				return onlineReply{}, conflictError("presence_busy", "admittee is not available")
			}
			if grpMemberCount(grp) >= grp.capacity {
				m.mu.Unlock()
				return onlineReply{}, conflictError("group_full", "group has no open seat")
			}
			if !m.visibleToLocked(leader, admittee) && grp.facility == "union_room" {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			leaderAccount := leader.accountID
			admitteeAccount := admittee.accountID
			m.touchLocked(actor, now)
			m.mu.Unlock()

			if grp.facility == "wifi_club" {
				mutuals, err := s.mutualFriends(r.Context(), leaderAccount)
				if err != nil {
					return onlineReply{}, unavailableError()
				}
				found := false
				for _, row := range mutuals {
					if row.accountID == admitteeAccount {
						found = true
						break
					}
				}
				if !found {
					return onlineReply{}, notFoundError()
				}
			}

			m.mu.Lock()
			callbackWorks = append(callbackWorks, m.sweepLocked(m.now())...)
			pending, ok = m.requests[requestID]
			if !ok {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			if !m.now().Before(pending.expiresAt) {
				delete(m.requests, requestID)
				m.mu.Unlock()
				return onlineReply{}, conflictError("invite_expired", "invitation has expired")
			}
			grp, ok = m.groups[pending.groupID]
			if !ok {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			admitteeID = pending.toID
			if pending.kind == "application" {
				admitteeID = pending.fromID
			}
			admittee = m.byPresence[admitteeID]
			leader = grp.seats[0]
			if admittee == nil || admittee.closing || leader == nil || leader.closing {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			if admittee.groupID != nil || admittee.sessionID != nil || grpSeatOf(grp, admittee.id) >= 0 {
				m.mu.Unlock()
				return onlineReply{}, conflictError("presence_busy", "admittee is not available")
			}
			if grpMemberCount(grp) >= grp.capacity {
				m.mu.Unlock()
				return onlineReply{}, conflictError("group_full", "group has no open seat")
			}
			seatIndex := -1
			for i := 1; i < len(grp.seats); i++ {
				if grp.seats[i] == nil {
					seatIndex = i
					break
				}
			}
			if seatIndex < 0 {
				m.mu.Unlock()
				return onlineReply{}, conflictError("group_full", "group has no open seat")
			}
			grp.seats[seatIndex] = admittee
			admittee.groupID = strPtr(grp.id)
			groupIDCopy := grp.id
			delete(m.requests, requestID)
			for _, affected := range m.cancelRequestsWhereLocked(func(other *invitation) bool {
				return other.fromID == admittee.id || other.toID == admittee.id
			}) {
				if otherPres := m.byPresence[affected]; otherPres != nil && grpSeatOf(grp, otherPres.id) < 0 {
					m.appendInvalidationLocked(otherPres)
				}
			}
			grp.revision++
			m.rebuildCandidateLocked(grp)
			m.groupChangedLocked(grp)
			m.invalidateFacilityLocked(grp.facility, admittee.id)
			body, encErr := encodeOnline(struct {
				RequestID string `json:"request_id"`
				GroupID   string `json:"group_id"`
				Accepted  bool   `json:"accepted"`
			}{RequestID: pending.id, GroupID: groupIDCopy, Accepted: true})
			m.mu.Unlock()
			if encErr != nil {
				return onlineReply{}, encErr
			}
			return onlineReply{status: http.StatusOK, body: body}, nil
		})
		s.dispatchCloseWorks(callbackWorks)
		if receiptErr != nil {
			return onlineOutcome{err: receiptErr}
		}
		return onlineOutcome{status: reply.status, body: reply.body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

func (s *Server) deleteRequest(w http.ResponseWriter, r *http.Request, requestID string) {
	if r.ContentLength > 0 {
		s.writeError(w, r, invalidRequest("DELETE requests must not carry a body"))
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		key, keyErr := onlineKey(r)
		if keyErr != nil {
			return onlineOutcome{err: keyErr}
		}
		m := s.online
		reply, receiptErr := m.withReceipt(p, http.MethodDelete, r.URL.Path, key, []byte{}, func() (onlineReply, error) {
			m.mu.Lock()
			works := m.sweepLocked(m.now())
			pending, ok := m.requests[requestID]
			if !ok {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, notFoundError()
			}
			sender, ok := m.byPresence[pending.fromID]
			if !ok || sender.accountID != p.accountID || sender.deviceID != p.deviceID || sender.closing {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, notFoundError()
			}
			delete(m.requests, requestID)
			m.touchLocked(sender, m.now())
			if recipient := m.byPresence[pending.toID]; recipient != nil {
				m.appendInvalidationLocked(recipient)
			}
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineReply{status: http.StatusNoContent, body: []byte{}}, nil
		})
		if receiptErr != nil {
			return onlineOutcome{err: receiptErr}
		}
		return onlineOutcome{status: reply.status, body: reply.body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

func (s *Server) deleteGroupMember(w http.ResponseWriter, r *http.Request, groupID, participantID string) {
	if r.ContentLength > 0 {
		s.writeError(w, r, invalidRequest("DELETE requests must not carry a body"))
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		key, keyErr := onlineKey(r)
		if keyErr != nil {
			return onlineOutcome{err: keyErr}
		}
		m := s.online
		reply, receiptErr := m.withReceipt(p, http.MethodDelete, r.URL.Path, key, []byte{}, func() (onlineReply, error) {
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
				m.invalidateFacilityLocked(grp.facility, "")
			} else if actor.id == target.id || actor.id == grp.leaderID {
				m.removeMemberLocked(grp, target)
				m.appendInvalidationLocked(target)
				m.invalidateFacilityLocked(grp.facility, target.id)
			} else {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, notFoundError()
			}
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineReply{status: http.StatusNoContent, body: []byte{}}, nil
		})
		if receiptErr != nil {
			return onlineOutcome{err: receiptErr}
		}
		return onlineOutcome{status: reply.status, body: reply.body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

type revisionWire struct {
	Revision *string `json:"revision"`
}

func (s *Server) renegotiateGroup(w http.ResponseWriter, r *http.Request, groupID string) {
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req revisionWire
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Revision == nil {
		s.writeError(w, r, invalidRequest("revision is required"))
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		key, keyErr := onlineKey(r)
		if keyErr != nil {
			return onlineOutcome{err: keyErr}
		}
		m := s.online
		reply, receiptErr := m.withReceipt(p, http.MethodPost, r.URL.Path, key, rawBody, func() (onlineReply, error) {
			m.mu.Lock()
			works := m.sweepLocked(m.now())
			grp, ok := m.groups[groupID]
			if !ok {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, notFoundError()
			}
			leader := grp.seats[0]
			if leader == nil || leader.accountID != p.accountID || leader.deviceID != p.deviceID || leader.closing {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, notFoundError()
			}
			if strconv.FormatInt(grp.revision, 10) != *req.Revision {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, conflictError("group_revision_conflict", "group revision does not match")
			}
			m.touchLocked(leader, m.now())
			grp.revision++
			m.rebuildCandidateLocked(grp)
			m.groupChangedLocked(grp)
			body, encErr := encodeOnline(struct {
				GroupID  string `json:"group_id"`
				Revision string `json:"revision"`
			}{GroupID: grp.id, Revision: strconv.FormatInt(grp.revision, 10)})
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			if encErr != nil {
				return onlineReply{}, encErr
			}
			return onlineReply{status: http.StatusOK, body: body}, nil
		})
		if receiptErr != nil {
			return onlineOutcome{err: receiptErr}
		}
		return onlineOutcome{status: reply.status, body: reply.body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

type ackWire struct {
	Revision   *string `json:"revision"`
	ContractID *string `json:"contract_id"`
	Accept     *bool   `json:"accept"`
	Reason     *string `json:"reason"`
}

func (s *Server) ackGroup(w http.ResponseWriter, r *http.Request, groupID string) {
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req ackWire
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Revision == nil || req.ContractID == nil || req.Accept == nil {
		s.writeError(w, r, invalidRequest("revision, contract_id, and accept are required"))
		return
	}
	if *req.Accept && req.Reason != nil {
		s.writeError(w, r, invalidRequest("reason must be null on acceptance"))
		return
	}
	if !*req.Accept {
		if req.Reason == nil || len(*req.Reason) < 1 || len(*req.Reason) > 256 || !utf8.ValidString(*req.Reason) {
			s.writeError(w, r, invalidRequest("reason must be 1-256 bytes on rejection"))
			return
		}
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		key, keyErr := onlineKey(r)
		if keyErr != nil {
			return onlineOutcome{err: keyErr}
		}
		m := s.online
		reply, receiptErr := m.withReceipt(p, http.MethodPost, r.URL.Path, key, rawBody, func() (onlineReply, error) {
			m.mu.Lock()
			works := m.sweepLocked(m.now())
			grp, ok := m.groups[groupID]
			if !ok {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, notFoundError()
			}
			var member *presence
			for _, candidate := range grp.seats {
				if candidate != nil && candidate.accountID == p.accountID && candidate.deviceID == p.deviceID && !candidate.closing {
					member = candidate
					break
				}
			}
			if member == nil {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, notFoundError()
			}
			if strconv.FormatInt(grp.revision, 10) != *req.Revision {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, conflictError("group_revision_conflict", "group revision does not match")
			}
			if grp.candidate == nil || grp.candidate.ID != *req.ContractID {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, conflictError("contract_conflict", "candidate contract does not match")
			}
			m.touchLocked(member, m.now())
			if grp.acks == nil {
				grp.acks = map[string]bool{}
			}
			if grp.rejections == nil {
				grp.rejections = map[string]string{}
			}
			if *req.Accept {
				grp.acks[member.id] = true
				delete(grp.rejections, member.id)
			} else {
				delete(grp.acks, member.id)
				grp.rejections[member.id] = *req.Reason
			}
			m.groupChangedLocked(grp)
			body, encErr := encodeOnline(struct {
				GroupID  string `json:"group_id"`
				Revision string `json:"revision"`
			}{GroupID: grp.id, Revision: strconv.FormatInt(grp.revision, 10)})
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			if encErr != nil {
				return onlineReply{}, encErr
			}
			return onlineReply{status: http.StatusOK, body: body}, nil
		})
		if receiptErr != nil {
			return onlineOutcome{err: receiptErr}
		}
		return onlineOutcome{status: reply.status, body: reply.body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

type startWire struct {
	Revision   *string `json:"revision"`
	ContractID *string `json:"contract_id"`
}

func (s *Server) startGroup(w http.ResponseWriter, r *http.Request, groupID string) {
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req startWire
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Revision == nil || req.ContractID == nil {
		s.writeError(w, r, invalidRequest("revision and contract_id are required"))
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		key, keyErr := onlineKey(r)
		if keyErr != nil {
			return onlineOutcome{err: keyErr}
		}
		m := s.online
		reply, receiptErr := m.withReceipt(p, http.MethodPost, r.URL.Path, key, rawBody, func() (onlineReply, error) {
			m.mu.Lock()
			works := m.sweepLocked(m.now())
			if consumed, ok := m.consumedGroups[groupID]; ok {
				if consumed.leaderAccount != p.accountID || consumed.leaderDevice != p.deviceID {
					m.mu.Unlock()
					s.dispatchCloseWorks(works)
					return onlineReply{}, notFoundError()
				}
				if *req.Revision != consumed.revision || *req.ContractID != consumed.contractID {
					m.mu.Unlock()
					s.dispatchCloseWorks(works)
					return onlineReply{}, conflictError("contract_conflict", "start does not match the consumed group")
				}
				body, encErr := encodeOnline(struct {
					SessionID  string `json:"session_id"`
					ContractID string `json:"contract_id"`
				}{SessionID: consumed.sessionID, ContractID: consumed.contractID})
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				if encErr != nil {
					return onlineReply{}, encErr
				}
				return onlineReply{status: http.StatusCreated, body: body}, nil
			}
			grp, ok := m.groups[groupID]
			if !ok {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, notFoundError()
			}
			leader := grp.seats[0]
			if leader == nil || leader.accountID != p.accountID || leader.deviceID != p.deviceID || leader.closing {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, notFoundError()
			}
			if strconv.FormatInt(grp.revision, 10) != *req.Revision {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, conflictError("group_revision_conflict", "group revision does not match")
			}
			if grp.candidate == nil || grp.candidate.ID != *req.ContractID {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, conflictError("contract_conflict", "candidate contract does not match")
			}
			if grpMemberCount(grp) < grp.capacity || len(grp.rejections) > 0 {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, conflictError("contract_conflict", "group is not ready to start")
			}
			for _, seat := range grp.seats {
				if seat == nil || seat.closing || !grp.acks[seat.id] {
					m.mu.Unlock()
					s.dispatchCloseWorks(works)
					return onlineReply{}, conflictError("contract_conflict", "group is not ready to start")
				}
			}
			if len(m.sessions) >= maxSessions {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, newAPIError(http.StatusServiceUnavailable, "online_full", "session capacity reached", true)
			}
			m.touchLocked(leader, m.now())
			contract := cloneContract(*grp.candidate)
			sessionID := uuid.New().String()
			bindings := make([]seatBinding, 0, grp.capacity)
			for i, seat := range grp.seats {
				bindings = append(bindings, seatBinding{
					Seat:          i,
					AccountID:     seat.accountID,
					DeviceID:      seat.deviceID,
					PlaythroughID: seat.playthroughID,
					PresenceID:    seat.id,
				})
				seat.groupID = nil
				seat.sessionID = strPtr(sessionID)
			}
			sess := &session{
				id:           sessionID,
				contract:     contract,
				bindings:     bindings,
				state:        "active",
				idleDeadline: m.now().Add(sessionIdleTimeout),
			}
			m.sessions[sessionID] = sess
			m.consumedGroups[grp.id] = consumedGroup{
				sessionID:      sessionID,
				contractID:     contract.ID,
				revision:       strconv.FormatInt(grp.revision, 10),
				leaderPresence: leader.id,
				leaderAccount:  leader.accountID,
				leaderDevice:   leader.deviceID,
			}
			groupIDCopy := grp.id
			if affected := m.cancelRequestsWhereLocked(func(pending *invitation) bool {
				return pending.groupID == groupIDCopy
			}); len(affected) > 0 {
				for _, affectedID := range affected {
					if other := m.byPresence[affectedID]; other != nil && other.sessionID == nil && other.id != leader.id {
						m.appendInvalidationLocked(other)
					}
				}
			}
			delete(m.groups, grp.id)
			payload, encErr := encodeOnline(struct {
				SessionID  string `json:"session_id"`
				ContractID string `json:"contract_id"`
			}{SessionID: sessionID, ContractID: contract.ID})
			if encErr == nil {
				for _, seat := range bindings {
					if pres, ok := m.byPresence[seat.PresenceID]; ok {
						m.appendEventLocked(pres, "session_started", payload)
					}
				}
			}
			m.invalidateFacilityLocked(grp.facility, leader.id)
			body, encErr2 := encodeOnline(struct {
				SessionID  string `json:"session_id"`
				ContractID string `json:"contract_id"`
			}{SessionID: sessionID, ContractID: contract.ID})
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			if encErr2 != nil {
				return onlineReply{}, encErr2
			}
			return onlineReply{status: http.StatusCreated, body: body}, nil
		})
		if receiptErr != nil {
			return onlineOutcome{err: receiptErr}
		}
		return onlineOutcome{status: reply.status, body: reply.body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

func (s *Server) getSession(w http.ResponseWriter, r *http.Request, sessionID string) {
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, false)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		m := s.online
		m.mu.Lock()
		works := m.sweepLocked(m.now())
		sess, ok := m.sessions[sessionID]
		if !ok {
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineOutcome{err: notFoundError()}
		}
		member := false
		for _, binding := range sess.bindings {
			if binding.AccountID == p.accountID && binding.DeviceID == p.deviceID {
				member = true
				break
			}
		}
		if !member {
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineOutcome{err: notFoundError()}
		}
		if pres := m.boundPresenceLocked(p, sess.bindings[callerSeatOf(sess, p)].PresenceID); pres != nil {
			m.touchLocked(pres, m.now())
		} else {
			// Closed retained sessions remain readable by their
			// exact bound device.
			for _, binding := range sess.bindings {
				if binding.AccountID == p.accountID && binding.DeviceID == p.deviceID {
					if pres, live := m.byPresence[binding.PresenceID]; live && pres.deviceID == p.deviceID && !pres.closing {
						m.touchLocked(pres, m.now())
					}
					break
				}
			}
		}
		view := m.sessionViewLocked(sess)
		m.mu.Unlock()
		s.dispatchCloseWorks(works)
		body, encErr := encodeOnline(view)
		if encErr != nil {
			return onlineOutcome{err: encErr}
		}
		return onlineOutcome{status: http.StatusOK, body: body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

func callerSeatOf(sess *session, p principal) int {
	for i, binding := range sess.bindings {
		if binding.AccountID == p.accountID && binding.DeviceID == p.deviceID {
			return i
		}
	}
	return -1
}

func (s *Server) deleteSession(w http.ResponseWriter, r *http.Request, sessionID string) {
	if r.ContentLength > 0 {
		s.writeError(w, r, invalidRequest("DELETE requests must not carry a body"))
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		key, keyErr := onlineKey(r)
		if keyErr != nil {
			return onlineOutcome{err: keyErr}
		}
		m := s.online
		reply, receiptErr := m.withReceipt(p, http.MethodDelete, r.URL.Path, key, []byte{}, func() (onlineReply, error) {
			m.mu.Lock()
			works := m.sweepLocked(m.now())
			sess, ok := m.sessions[sessionID]
			if !ok {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, notFoundError()
			}
			member := false
			for _, binding := range sess.bindings {
				if binding.AccountID == p.accountID && binding.DeviceID == p.deviceID {
					member = true
					break
				}
			}
			if !member {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, notFoundError()
			}
			if sess.state == "active" {
				works = append(works, m.closeSessionLocked(sess, "user_leave"))
			}
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineReply{status: http.StatusNoContent, body: []byte{}}, nil
		})
		if receiptErr != nil {
			return onlineOutcome{err: receiptErr}
		}
		return onlineOutcome{status: reply.status, body: reply.body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}
