package server

import (
	"crypto/rand"
	"net/http"
)

// --- challenge start ---

type frontierStartRequestWire struct {
	ChallengeID *string `json:"challenge_id"`
	ContractID  *string `json:"contract_id"`
	Revision    *string `json:"revision"`
}

func (s *Server) startFrontierChallenge(p principal, sessionID, challengeID, contractID, revision string) (int, frontierSnapshotWire, error) {
	seed, seedErr := newBattleSeed(rand.Reader)
	if seedErr != nil {
		return 0, frontierSnapshotWire{}, unavailableError()
	}
	m := s.online
	m.mu.Lock()
	works := m.sweepLocked(m.now())
	fail := func(err error) (int, frontierSnapshotWire, error) {
		m.mu.Unlock()
		s.dispatchCloseWorks(works)
		return 0, frontierSnapshotWire{}, err
	}
	sess, ok := m.sessions[sessionID]
	if !ok || sess.state != sessionActive {
		return fail(notFoundError())
	}
	if _, err := m.bindingForLocked(p, sess); err != nil {
		return fail(err)
	}
	if sess.contract.Kind != "frontier" {
		return fail(conflictError("session_kind_mismatch", "frontier challenge requires a frontier session"))
	}
	if sess.contract.ID != contractID || sess.contract.Revision != revision {
		return fail(conflictError("contract_conflict", "session contract does not match"))
	}
	if sess.frontier != nil {
		if sess.frontier.id != challengeID {
			return fail(conflictError("frontier_challenge_exists", "frontier session already has a challenge"))
		}
		view := m.buildFrontierSnapshotLocked(sess)
		m.mu.Unlock()
		s.dispatchCloseWorks(works)
		return http.StatusOK, view, nil
	}
	now := m.now()
	ch := &frontierChallenge{
		id: challengeID, seed: seed, phase: frontierPhaseBarrier,
		reports:          make([]*frontierBoundaryReport, len(sess.bindings)),
		pendingChoices:   map[int]battleChoiceSlotWire{},
		usedChildIDs:     map[string]bool{},
		progressDeadline: now.Add(frontierProgressWindow),
		hardDeadline:     now.Add(frontierHardLifetime),
	}
	sess.frontier = ch
	sess.idleDeadline = now.Add(sessionIdleTimeout)
	payload, encErr := encodeOnline(frontierStartedEvent{
		ChallengeID: challengeID, SessionID: sess.id, ContractID: sess.contract.ID,
		Format: sess.contract.Format, Seed: seed,
	})
	if encErr == nil {
		m.publishLocked(sess, "frontier_started", payload)
	}
	view := m.buildFrontierSnapshotLocked(sess)
	m.mu.Unlock()
	s.dispatchCloseWorks(works)
	if encErr != nil {
		return 0, frontierSnapshotWire{}, encErr
	}
	return http.StatusCreated, view, nil
}

func (s *Server) startFrontierChallengeHandler(w http.ResponseWriter, r *http.Request, sessionID string) {
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req frontierStartRequestWire
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.ChallengeID == nil || req.ContractID == nil || req.Revision == nil ||
		!canonicalUUID(*req.ChallengeID) || !canonicalUUID(*req.ContractID) {
		s.writeError(w, r, invalidRequest("challenge_id, contract_id, and revision are required"))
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
		if key != *req.ChallengeID {
			return onlineOutcome{err: invalidRequest("Idempotency-Key must equal challenge_id")}
		}
		status, view, startErr := s.startFrontierChallenge(p, sessionID, *req.ChallengeID, *req.ContractID, *req.Revision)
		if startErr != nil {
			return onlineOutcome{err: startErr}
		}
		body, encErr := encodeOnline(view)
		if encErr != nil {
			return onlineOutcome{err: encErr}
		}
		return onlineOutcome{status: status, body: body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

// --- snapshot read ---

func (s *Server) frontierSnapshotFor(p principal, sessionID string) (frontierSnapshotWire, error) {
	m := s.online
	m.mu.Lock()
	works := m.sweepLocked(m.now())
	fail := func(err error) (frontierSnapshotWire, error) {
		m.mu.Unlock()
		s.dispatchCloseWorks(works)
		return frontierSnapshotWire{}, err
	}
	sess, ok := m.sessions[sessionID]
	if !ok || sess.frontier == nil {
		return fail(notFoundError())
	}
	seat := frontierCallerSeatLocked(m, p, sess)
	if seat < 0 {
		return fail(notFoundError())
	}
	if pres := m.boundPresenceLocked(p, sess.bindings[seat].PresenceID); pres != nil && pres.sessionID != "" && pres.sessionID == sess.id {
		m.touchLocked(pres, m.now())
	}
	view := m.buildFrontierSnapshotLocked(sess)
	m.mu.Unlock()
	s.dispatchCloseWorks(works)
	return view, nil
}

func (s *Server) getFrontierChallenge(w http.ResponseWriter, r *http.Request, sessionID string) {
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, false)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		view, snapErr := s.frontierSnapshotFor(p, sessionID)
		if snapErr != nil {
			return onlineOutcome{err: snapErr}
		}
		body, encErr := encodeOnline(view)
		if encErr != nil {
			return onlineOutcome{err: encErr}
		}
		return onlineOutcome{status: http.StatusOK, body: body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}
