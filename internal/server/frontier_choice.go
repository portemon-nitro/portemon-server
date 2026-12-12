package server

import (
	"net/http"
	"slices"
	"strconv"
)

// --- sealed facility decisions ---

func (s *Server) acceptFrontierChoice(p principal, sessionID, challengeID string, barrierNum int64, batchID, choicesBase64, hash string) (frontierSnapshotWire, error) {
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
	ch := sess.frontier
	seat := frontierCallerSeatLocked(m, p, sess)
	if seat < 0 {
		return fail(notFoundError())
	}
	if ch.id != challengeID {
		return fail(conflictError("frontier_challenge_conflict", "challenge_id does not match the session challenge"))
	}
	if ch.phase == frontierPhaseTerminal {
		return fail(frontierTerminalError(ch))
	}
	if barrierNum != ch.barrier {
		if ch.prevBatch != nil && barrierNum == ch.prevBatch.Barrier {
			for _, prevSlot := range ch.prevBatch.Choices {
				if prevSlot.Seat == seat {
					if prevSlot.ChoicesBase64 == choicesBase64 && prevSlot.SHA256 == hash && ch.prevBatch.BatchID == batchID {
						view := m.buildFrontierSnapshotLocked(sess)
						m.mu.Unlock()
						s.dispatchCloseWorks(works)
						return view, nil
					}
					return fail(submissionConflictError())
				}
			}
		}
		return fail(boundaryOutOfOrderError())
	}
	if ch.phase != frontierPhaseBarrier || !ch.awaitingChoices || ch.agreedNext == nil || ch.agreedNext.Kind != "decision" {
		return fail(boundaryOutOfOrderError())
	}
	if batchID != ch.agreedNext.BatchID {
		return fail(conflictError("batch_mismatch", "batch_id does not match the agreed descriptor"))
	}
	if !slices.Contains(ch.agreedNext.RequiredSlots, seat) {
		return fail(conflictError("not_required", "this seat is not required to submit a choice"))
	}
	slot := battleChoiceSlotWire{Seat: seat, ChoicesBase64: choicesBase64, SHA256: hash}
	if existing, ok := ch.pendingChoices[seat]; ok {
		if existing.ChoicesBase64 == choicesBase64 && existing.SHA256 == hash {
			view := m.buildFrontierSnapshotLocked(sess)
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return view, nil
		}
		return fail(submissionConflictError())
	}
	required := slices.Clone(ch.agreedNext.RequiredSlots)
	pending := make(map[int]battleChoiceSlotWire, len(ch.pendingChoices)+1)
	for key, value := range ch.pendingChoices {
		pending[key] = value
	}
	pending[seat] = slot
	if len(pending) != len(required) {
		ch.pendingChoices = pending
		view := m.buildFrontierSnapshotLocked(sess)
		m.mu.Unlock()
		s.dispatchCloseWorks(works)
		return view, nil
	}
	choices := make([]battleChoiceSlotWire, 0, len(required))
	for _, requiredSeat := range required {
		choices = append(choices, pending[requiredSeat])
	}
	payload, encErr := encodeOnline(frontierChoicesEvent{
		ChallengeID: ch.id, SessionID: sess.id,
		Barrier: strconv.FormatInt(barrierNum, 10), BatchID: batchID, Choices: choices,
	})
	if encErr != nil {
		return fail(encErr)
	}
	if len(payload) > maxEventBytes-1024 {
		return fail(payloadTooLargeError())
	}
	m.publishLocked(sess, "frontier_choices", payload)
	ch.prevBatch = &frontierReleasedBatch{Barrier: barrierNum, BatchID: batchID, Choices: choices}
	if ch.agreedReports != nil {
		ch.prevReports = ch.agreedReports
		ch.prevBarrierNo = barrierNum
		ch.hasPrevReports = true
	}
	ch.barrier++
	ch.nonbattleSinceChild++
	ch.agreedReports = nil
	ch.agreedNext = nil
	ch.awaitingChoices = false
	ch.pendingChoices = map[int]battleChoiceSlotWire{}
	ch.reports = make([]*frontierBoundaryReport, len(sess.bindings))
	m.resetFrontierProgressLocked(sess, ch, m.now())
	view := m.buildFrontierSnapshotLocked(sess)
	m.mu.Unlock()
	s.dispatchCloseWorks(works)
	return view, nil
}

type frontierChoiceRequestWire struct {
	ChallengeID   *string `json:"challenge_id"`
	Barrier       *string `json:"barrier"`
	BatchID       *string `json:"batch_id"`
	ChoicesBase64 *string `json:"choices_base64"`
	SHA256        *string `json:"sha256"`
}

func (s *Server) postFrontierChoice(w http.ResponseWriter, r *http.Request, sessionID string) {
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req frontierChoiceRequestWire
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.ChallengeID == nil || req.Barrier == nil || req.BatchID == nil || req.ChoicesBase64 == nil || req.SHA256 == nil {
		s.writeError(w, r, invalidRequest("challenge_id, barrier, batch_id, choices_base64, and sha256 are required"))
		return
	}
	if !canonicalUUID(*req.ChallengeID) {
		s.writeError(w, r, invalidRequest("challenge_id must be a canonical UUID"))
		return
	}
	barrierNum, ok := parseDecimalString(*req.Barrier)
	if !ok {
		s.writeError(w, r, invalidRequest("barrier must be a canonical decimal string"))
		return
	}
	decoded, blobErr := decodeCanonicalBase64(*req.ChoicesBase64, maxBattleChoiceBytes)
	if blobErr != nil {
		s.writeError(w, r, blobErr)
		return
	}
	if digestErr := checkBlobDigest(decoded, *req.SHA256); digestErr != nil {
		s.writeError(w, r, digestErr)
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		if _, keyErr := onlineKey(r); keyErr != nil {
			return onlineOutcome{err: keyErr}
		}
		view, acceptErr := s.acceptFrontierChoice(p, sessionID, *req.ChallengeID, barrierNum, *req.BatchID, *req.ChoicesBase64, *req.SHA256)
		if acceptErr != nil {
			return onlineOutcome{err: acceptErr}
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

// --- challenge abort ---

func (s *Server) abortFrontierChallenge(p principal, sessionID, challengeID, reason string) (frontierSnapshotWire, error) {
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
	ch := sess.frontier
	seat := frontierCallerSeatLocked(m, p, sess)
	if seat < 0 {
		return fail(notFoundError())
	}
	if ch.id != challengeID {
		return fail(conflictError("frontier_challenge_conflict", "challenge_id does not match the session challenge"))
	}
	if ch.phase == frontierPhaseTerminal {
		view := m.buildFrontierSnapshotLocked(sess)
		m.mu.Unlock()
		s.dispatchCloseWorks(works)
		return view, nil
	}
	m.markFrontierTerminalLocked(sess, frontierResultAborted)
	work := m.closeSessionLocked(sess, reason)
	view := m.buildFrontierSnapshotLocked(sess)
	m.mu.Unlock()
	s.dispatchCloseWorks(append(works, work))
	return view, nil
}

type frontierAbortRequestWire struct {
	ChallengeID *string `json:"challenge_id"`
	Reason      *string `json:"reason"`
}

func (s *Server) postFrontierAbort(w http.ResponseWriter, r *http.Request, sessionID string) {
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req frontierAbortRequestWire
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.ChallengeID == nil || req.Reason == nil {
		s.writeError(w, r, invalidRequest("challenge_id and reason are required"))
		return
	}
	if !canonicalUUID(*req.ChallengeID) {
		s.writeError(w, r, invalidRequest("challenge_id must be a canonical UUID"))
		return
	}
	switch *req.Reason {
	case "user_cancel", "client_error":
	default:
		s.writeError(w, r, invalidRequest("reason is not supported"))
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		if _, keyErr := onlineKey(r); keyErr != nil {
			return onlineOutcome{err: keyErr}
		}
		view, abortErr := s.abortFrontierChallenge(p, sessionID, *req.ChallengeID, *req.Reason)
		if abortErr != nil {
			return onlineOutcome{err: abortErr}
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
