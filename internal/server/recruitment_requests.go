package server

import (
	"net/http"
	"sort"
	"strconv"

	"github.com/portemon-nitro/portemon-server/internal/uuid"
)

type inviteWire struct {
	RecipientID *string `json:"recipient_id"`
	Revision    *string `json:"revision"`
}

type inviteTargetSnapshot struct {
	grp              *group
	leader           *presence
	recipient        *presence
	facility         facility
	groupID          string
	recipientID      string
	recipientAccount string
}

// inviteTargetLocked validates an invitation target in the order both
// handler phases use: group and leader existence (404), revision
// (409), open seat (409), then recipient visibility and membership
// (404). grp and recipient are resolved by the caller from the manager
// maps (nil when absent) so that ordering survives a missing recipient.
func (m *onlineManager) inviteTargetLocked(grp *group, recipient *presence, p principal, revision string) (inviteTargetSnapshot, error) {
	if grp == nil {
		return inviteTargetSnapshot{}, notFoundError()
	}
	leader := grp.seats[0]
	if leader == nil || leader.accountID != p.accountID || leader.deviceID != p.deviceID || leader.closing {
		return inviteTargetSnapshot{}, notFoundError()
	}
	if strconv.FormatInt(grp.revision, 10) != revision {
		return inviteTargetSnapshot{}, conflictError("group_revision_conflict", "group revision does not match")
	}
	if grpMemberCount(grp) >= grp.capacity {
		return inviteTargetSnapshot{}, conflictError("group_full", "group has no open seat")
	}
	if recipient == nil || !m.visibleToLocked(leader, recipient) || grpSeatOf(grp, recipient.id) >= 0 {
		return inviteTargetSnapshot{}, notFoundError()
	}
	return inviteTargetSnapshot{
		grp:              grp,
		leader:           leader,
		recipient:        recipient,
		facility:         grp.facility,
		groupID:          grp.id,
		recipientID:      recipient.id,
		recipientAccount: recipient.accountID,
	}, nil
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
	s.runOnlineWriteCollected(w, r, http.MethodPost, rawBody, func(p principal, works *[]closeWork) (onlineReply, error) {
		m := s.online
		now := m.now()
		m.mu.Lock()
		*works = append(*works, m.sweepLocked(now)...)
		grp, _ := m.groups[groupID]
		recipient, _ := m.byPresence[*req.RecipientID]
		target, err := m.inviteTargetLocked(grp, recipient, p, *req.Revision)
		if err != nil {
			m.mu.Unlock()
			return onlineReply{}, err
		}
		facility := target.facility
		groupIDCopy := target.groupID
		recipientID := target.recipientID
		recipientAccount := target.recipientAccount
		m.touchLocked(target.leader, now)
		m.mu.Unlock()

		if facility == facilityWifiClub {
			if err := s.requireMutualFriend(r.Context(), p.accountID, recipientAccount); err != nil {
				return onlineReply{}, err
			}
		}

		m.mu.Lock()
		*works = append(*works, m.sweepLocked(m.now())...)
		grp, _ = m.groups[groupIDCopy]
		recipient, _ = m.byPresence[recipientID]
		target, err = m.inviteTargetLocked(grp, recipient, p, *req.Revision)
		if err != nil {
			m.mu.Unlock()
			return onlineReply{}, err
		}
		grp = target.grp
		leader := target.leader
		recipient = target.recipient
		nowLocked := m.now()
		if pending := m.findPendingLocked(func(pending *invitation) bool {
			return pending.kind == invitationInvite && pending.groupID == grp.id && pending.toID == recipient.id &&
				nowLocked.Before(pending.expiresAt)
		}); pending != nil {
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
		counts := m.pendingCountsLocked(nowLocked, recipient.id, grp.id)
		if len(m.requests) >= maxPendingRequests ||
			counts.incoming >= maxPendingPerDst ||
			counts.forGroup >= maxPendingPerGrp {
			m.mu.Unlock()
			return onlineReply{}, conflictError("request_limit", "pending request limit reached")
		}
		reqID := uuid.New().String()
		expiresAt := nowLocked.Add(invitationLifetime)
		m.requests[reqID] = &invitation{
			id:        reqID,
			groupID:   grp.id,
			kind:      invitationInvite,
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
}

type applicationWire struct {
	Revision *string `json:"revision"`
}

type applicantSnapshot struct {
	grp           *group
	leader        *presence
	applicant     *presence
	facility      facility
	leaderAccount string
	applicantID   string
}

// applicantLocked validates an application to grp. A nil revision
// skips the revision check: phase 1 deliberately defers it until
// after the mutual-friend check, so a group the applicant cannot see
// reads as missing (404) before any revision refusal. grp and
// applicant are resolved by the caller from the manager maps (or, in
// phase 1, by account/device) and may be nil.
func (m *onlineManager) applicantLocked(grp *group, applicant *presence, revision *string) (applicantSnapshot, error) {
	if grp == nil || grp.visibility != "public" {
		return applicantSnapshot{}, notFoundError()
	}
	leader := grp.seats[0]
	if leader == nil || leader.closing || applicant == nil || applicant.closing ||
		applicant.facility != string(grp.facility) || grpSeatOf(grp, applicant.id) >= 0 {
		return applicantSnapshot{}, notFoundError()
	}
	if applicant.groupID != "" || applicant.sessionID != "" {
		return applicantSnapshot{}, conflictError("presence_busy", "applicant is already grouped or in a session")
	}
	if revision != nil && strconv.FormatInt(grp.revision, 10) != *revision {
		return applicantSnapshot{}, conflictError("group_revision_conflict", "group revision does not match")
	}
	if grpMemberCount(grp) >= grp.capacity {
		return applicantSnapshot{}, conflictError("group_full", "group has no open seat")
	}
	return applicantSnapshot{
		grp:           grp,
		leader:        leader,
		applicant:     applicant,
		facility:      grp.facility,
		leaderAccount: leader.accountID,
		applicantID:   applicant.id,
	}, nil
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
	s.runOnlineWriteCollected(w, r, http.MethodPost, rawBody, func(p principal, works *[]closeWork) (onlineReply, error) {
		m := s.online
		now := m.now()
		m.mu.Lock()
		*works = append(*works, m.sweepLocked(now)...)
		grp, _ := m.groups[groupID]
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
		// The revision is revalidated after the mutual-friend
		// check below (nil here): a group the applicant cannot see
		// reads as missing (404) before any revision refusal.
		snap, err := m.applicantLocked(grp, applicant, nil)
		if err != nil {
			m.mu.Unlock()
			return onlineReply{}, err
		}
		facility := snap.facility
		leaderAccount := snap.leaderAccount
		applicantID := snap.applicantID
		m.touchLocked(snap.applicant, now)
		m.mu.Unlock()

		if facility == facilityWifiClub {
			if err := s.requireMutualFriend(r.Context(), leaderAccount, p.accountID); err != nil {
				return onlineReply{}, err
			}
		}

		m.mu.Lock()
		*works = append(*works, m.sweepLocked(m.now())...)
		grp, _ = m.groups[groupID]
		applicant, _ = m.byPresence[applicantID]
		snap, err = m.applicantLocked(grp, applicant, req.Revision)
		if err != nil {
			m.mu.Unlock()
			return onlineReply{}, err
		}
		grp = snap.grp
		leader := snap.leader
		applicant = snap.applicant
		nowLocked := m.now()
		if pending := m.findPendingLocked(func(pending *invitation) bool {
			return pending.kind == invitationApplication && pending.groupID == grp.id && pending.fromID == applicant.id &&
				nowLocked.Before(pending.expiresAt)
		}); pending != nil {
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
		applicantCounts := m.pendingCountsLocked(nowLocked, applicant.id, "")
		leaderCounts := m.pendingCountsLocked(nowLocked, leader.id, "")
		if len(m.requests) >= maxPendingRequests ||
			applicantCounts.outgoing >= maxPendingPerGrp ||
			leaderCounts.incoming >= maxPendingPerDst {
			m.mu.Unlock()
			return onlineReply{}, conflictError("request_limit", "pending request limit reached")
		}
		reqID := uuid.New().String()
		expiresAt := nowLocked.Add(invitationLifetime)
		m.requests[reqID] = &invitation{
			id:        reqID,
			groupID:   grp.id,
			kind:      invitationApplication,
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
	s.runOnlineRead(w, r, func(p principal) (onlineReply, error) {
		m := s.online
		m.mu.Lock()
		works := m.sweepLocked(m.now())
		viewer := m.boundPresenceLocked(p, presenceID)
		if viewer == nil {
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineReply{}, notFoundError()
		}
		m.touchLocked(viewer, m.now())
		now := m.now()
		result := requestsWire{Incoming: []requestViewWire{}, Outgoing: []requestViewWire{}}
		var ordered []*invitation
		for id, req := range m.requests {
			if req.fromID != viewer.id && req.toID != viewer.id {
				continue
			}
			if !now.Before(req.expiresAt) {
				delete(m.requests, id)
				continue
			}
			ordered = append(ordered, req)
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
				Kind:      string(req.kind),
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
			return onlineReply{}, encErr
		}
		return onlineReply{status: http.StatusOK, body: body}, nil
	})
}

type replyWire struct {
	Accept *bool `json:"accept"`
}

type admitteeSnapshot struct {
	grp             *group
	leader          *presence
	admittee        *presence
	facility        facility
	leaderAccount   string
	admitteeAccount string
	admitteeID      string
}

// admitteeLocked validates admitting a presence to grp: group, leader,
// and admittee existence (404), admittee availability (409), then an
// open seat (409). unionVisibility adds the phase-1-only Union Room
// visibility refusal (404); phase 2 deliberately does not repeat it.
// grp and admittee are resolved by the caller from the manager maps
// and may be nil.
func (m *onlineManager) admitteeLocked(grp *group, admittee *presence, unionVisibility bool) (admitteeSnapshot, error) {
	if grp == nil {
		return admitteeSnapshot{}, notFoundError()
	}
	leader := grp.seats[0]
	if admittee == nil || admittee.closing || leader == nil || leader.closing {
		return admitteeSnapshot{}, notFoundError()
	}
	if admittee.groupID != "" || admittee.sessionID != "" || grpSeatOf(grp, admittee.id) >= 0 {
		return admitteeSnapshot{}, conflictError("presence_busy", "admittee is not available")
	}
	if grpMemberCount(grp) >= grp.capacity {
		return admitteeSnapshot{}, conflictError("group_full", "group has no open seat")
	}
	if unionVisibility && !m.visibleToLocked(leader, admittee) && grp.facility == facilityUnionRoom {
		return admitteeSnapshot{}, notFoundError()
	}
	return admitteeSnapshot{
		grp:             grp,
		leader:          leader,
		admittee:        admittee,
		facility:        grp.facility,
		leaderAccount:   leader.accountID,
		admitteeAccount: admittee.accountID,
		admitteeID:      admittee.id,
	}, nil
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
	s.runOnlineWriteCollected(w, r, http.MethodPost, rawBody, func(p principal, works *[]closeWork) (onlineReply, error) {
		m := s.online
		now := m.now()
		m.mu.Lock()
		*works = append(*works, m.sweepLocked(now)...)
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
		grp, _ := m.groups[pending.groupID]
		admitteeID := pending.toID
		if pending.kind == invitationApplication {
			admitteeID = pending.fromID
		}
		admittee, _ := m.byPresence[admitteeID]
		snap, err := m.admitteeLocked(grp, admittee, true)
		if err != nil {
			m.mu.Unlock()
			return onlineReply{}, err
		}
		facility := snap.facility
		leaderAccount := snap.leaderAccount
		admitteeAccount := snap.admitteeAccount
		m.touchLocked(actor, now)
		m.mu.Unlock()

		if facility == facilityWifiClub {
			if err := s.requireMutualFriend(r.Context(), leaderAccount, admitteeAccount); err != nil {
				return onlineReply{}, err
			}
		}

		m.mu.Lock()
		*works = append(*works, m.sweepLocked(m.now())...)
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
		grp, _ = m.groups[pending.groupID]
		admitteeID = pending.toID
		if pending.kind == invitationApplication {
			admitteeID = pending.fromID
		}
		admittee, _ = m.byPresence[admitteeID]
		snap, err = m.admitteeLocked(grp, admittee, false)
		if err != nil {
			m.mu.Unlock()
			return onlineReply{}, err
		}
		grp = snap.grp
		admittee = snap.admittee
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
		admittee.groupID = grp.id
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
		m.invalidateFacilityLocked(string(grp.facility), admittee.id)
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
}

func (s *Server) deleteRequest(w http.ResponseWriter, r *http.Request, requestID string) {
	if r.ContentLength > 0 {
		s.writeError(w, r, invalidRequest("DELETE requests must not carry a body"))
		return
	}
	s.runOnlineWrite(w, r, http.MethodDelete, []byte{}, func(p principal) (onlineReply, error) {
		m := s.online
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
}
