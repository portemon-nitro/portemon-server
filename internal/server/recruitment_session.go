package server

import (
	"net/http"
	"strconv"
	"unicode/utf8"

	"github.com/portemon-nitro/portemon-server/internal/uuid"
)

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
	s.runOnlineWrite(w, r, http.MethodPost, rawBody, func(p principal) (onlineReply, error) {
		m := s.online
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
	s.runOnlineWrite(w, r, http.MethodPost, rawBody, func(p principal) (onlineReply, error) {
		m := s.online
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
	s.runOnlineWrite(w, r, http.MethodPost, rawBody, func(p principal) (onlineReply, error) {
		m := s.online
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
			seat.groupID = ""
			seat.sessionID = sessionID
		}
		sess := &session{
			id:           sessionID,
			contract:     contract,
			bindings:     bindings,
			state:        sessionActive,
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
				if other := m.byPresence[affectedID]; other != nil && other.sessionID == "" && other.id != leader.id {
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
		m.invalidateFacilityLocked(string(grp.facility), leader.id)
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
}

func (s *Server) getSession(w http.ResponseWriter, r *http.Request, sessionID string) {
	s.runOnlineRead(w, r, func(p principal) (onlineReply, error) {
		m := s.online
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
			return onlineReply{}, encErr
		}
		return onlineReply{status: http.StatusOK, body: body}, nil
	})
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
	s.runOnlineWrite(w, r, http.MethodDelete, []byte{}, func(p principal) (onlineReply, error) {
		m := s.online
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
		if sess.state == sessionActive {
			works = append(works, m.closeSessionLocked(sess, "user_leave"))
		}
		m.mu.Unlock()
		s.dispatchCloseWorks(works)
		return onlineReply{status: http.StatusNoContent, body: []byte{}}, nil
	})
}
