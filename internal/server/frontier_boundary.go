package server

import (
	"encoding/json/jsontext"
	"net/http"
	"strconv"
)

// --- boundary reports ---

func validateFrontierSemantics(sess *session, ch *frontierChallenge, next frontierNext) *apiError {
	if ch.barrier >= maxFrontierBarriers {
		return conflictError("frontier_barrier_limit", "frontier challenge barrier limit reached")
	}
	switch next.Kind {
	case "decision":
		if !validFrontierStage(sess.contract.Format, next.Stage) {
			return invalidRequest("next stage is not valid for this facility format")
		}
		if ch.nonbattleSinceChild >= maxFrontierDecisionChain {
			return conflictError("frontier_barrier_limit", "frontier challenge decision limit reached before a battle")
		}
	case "battle":
		index, ok := parseDecimalString(next.BattleIndex)
		if !ok {
			return invalidRequest("next battle_index must be a canonical decimal string")
		}
		if ch.usedChildIDs[next.BattleID] {
			return frontierBattleNotAgreedError()
		}
		if index != ch.battleCount {
			return frontierBattleNotAgreedError()
		}
		if index >= maxFrontierChildBattles || ch.battleCount >= maxFrontierChildBattles {
			return conflictError("frontier_barrier_limit", "frontier challenge battle limit reached")
		}
	case "ended":
		if next.Result == "completed" && ch.battleCount < 1 {
			return invalidRequest("a completed challenge requires a finished battle")
		}
	}
	return nil
}

func (s *Server) acceptFrontierBoundary(p principal, sessionID, challengeID string, barrierNum int64, incoming frontierBoundaryReport) (frontierSnapshotWire, error) {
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
	incoming.Seat = seat
	incoming.Next = cloneFrontierNext(incoming.Next)
	now := m.now()

	// Exact retries of the current agreement and of the
	// immediately previous barrier are acknowledged inertly.
	if barrierNum == ch.barrier {
		if ch.awaitingChoices && ch.agreedReports != nil && seat < len(ch.agreedReports) && ch.agreedReports[seat] != nil {
			if frontierReportsEqual(*ch.agreedReports[seat], incoming) {
				view := m.buildFrontierSnapshotLocked(sess)
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return view, nil
			}
			return fail(submissionConflictError())
		}
		if ch.phase == frontierPhaseAwaitBattle || ch.phase == frontierPhaseBattle {
			if ch.agreedReports != nil && seat < len(ch.agreedReports) && ch.agreedReports[seat] != nil {
				if frontierReportsEqual(*ch.agreedReports[seat], incoming) {
					view := m.buildFrontierSnapshotLocked(sess)
					m.mu.Unlock()
					s.dispatchCloseWorks(works)
					return view, nil
				}
			}
			return fail(submissionConflictError())
		}
	} else if ch.hasPrevReports && barrierNum == ch.prevBarrierNo && seat < len(ch.prevReports) && ch.prevReports[seat] != nil {
		if frontierReportsEqual(*ch.prevReports[seat], incoming) {
			view := m.buildFrontierSnapshotLocked(sess)
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return view, nil
		}
		return fail(submissionConflictError())
	} else {
		return fail(boundaryOutOfOrderError())
	}
	if barrierNum != ch.barrier {
		return fail(boundaryOutOfOrderError())
	}
	if ch.phase != frontierPhaseBarrier || ch.agreedNext != nil {
		return fail(boundaryOutOfOrderError())
	}
	if semErr := validateFrontierSemantics(sess, ch, incoming.Next); semErr != nil {
		return fail(semErr)
	}
	if existing := ch.reports[seat]; existing != nil {
		if frontierReportsEqual(*existing, incoming) {
			view := m.buildFrontierSnapshotLocked(sess)
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return view, nil
		}
		return fail(submissionConflictError())
	}
	reportCopy := incoming
	ch.reports[seat] = &reportCopy
	complete := true
	for _, report := range ch.reports {
		if report == nil {
			complete = false
			break
		}
	}
	if !complete {
		view := m.buildFrontierSnapshotLocked(sess)
		m.mu.Unlock()
		s.dispatchCloseWorks(works)
		return view, nil
	}
	reports := make([]frontierBoundaryReport, 0, len(ch.reports))
	for _, report := range ch.reports {
		copied := *report
		copied.Next = cloneFrontierNext(report.Next)
		reports = append(reports, copied)
	}
	if !frontierReportsEqual(reports[0], reports[1]) {
		m.markFrontierTerminalLocked(sess, frontierResultAborted)
		work := m.closeSessionLocked(sess, "desync")
		view := m.buildFrontierSnapshotLocked(sess)
		m.mu.Unlock()
		s.dispatchCloseWorks(append(works, work))
		return view, nil
	}
	canonical := reports[0]
	agreed := cloneFrontierNext(canonical.Next)
	ch.agreedReports = cloneFrontierReports(ch.reports)
	ch.reports = make([]*frontierBoundaryReport, len(sess.bindings))
	ch.agreedNext = &agreed
	m.resetFrontierProgressLocked(sess, ch, now)
	switch agreed.Kind {
	case "decision":
		ch.awaitingChoices = true
		ch.pendingChoices = map[int]battleChoiceSlotWire{}
		payload, encErr := encodeOnline(frontierBoundaryAgreedEvent{
			ChallengeID: ch.id, SessionID: sess.id,
			Barrier: strconv.FormatInt(barrierNum, 10), Next: cloneFrontierNext(agreed),
		})
		if encErr == nil {
			m.publishLocked(sess, "frontier_boundary_agreed", payload)
		}
		view := m.buildFrontierSnapshotLocked(sess)
		m.mu.Unlock()
		s.dispatchCloseWorks(works)
		return view, nil
	case "battle":
		ch.phase = frontierPhaseAwaitBattle
		ch.usedChildIDs[agreed.BattleID] = true
		payload, encErr := encodeOnline(frontierBoundaryAgreedEvent{
			ChallengeID: ch.id, SessionID: sess.id,
			Barrier: strconv.FormatInt(barrierNum, 10), Next: cloneFrontierNext(agreed),
		})
		if encErr == nil {
			m.publishLocked(sess, "frontier_boundary_agreed", payload)
		}
		view := m.buildFrontierSnapshotLocked(sess)
		m.mu.Unlock()
		s.dispatchCloseWorks(works)
		return view, nil
	case "ended":
		m.markFrontierTerminalLocked(sess, agreed.Result)
		work := m.closeSessionLocked(sess, "user_leave")
		view := m.buildFrontierSnapshotLocked(sess)
		m.mu.Unlock()
		s.dispatchCloseWorks(append(works, work))
		return view, nil
	}
	return fail(invalidRequest("next kind is not supported"))
}

type frontierBoundaryRequestWire struct {
	ChallengeID *string         `json:"challenge_id"`
	Barrier     *string         `json:"barrier"`
	StateSHA256 *string         `json:"state_sha256"`
	RNGCalls    *string         `json:"rng_calls"`
	Next        *jsontext.Value `json:"next"`
}

func (s *Server) postFrontierBoundary(w http.ResponseWriter, r *http.Request, sessionID string) {
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req frontierBoundaryRequestWire
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.ChallengeID == nil || req.Barrier == nil || req.StateSHA256 == nil || req.RNGCalls == nil || req.Next == nil {
		s.writeError(w, r, invalidRequest("challenge_id, barrier, state_sha256, rng_calls, and next are required"))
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
	if _, ok := parseDecimalString(*req.RNGCalls); !ok {
		s.writeError(w, r, invalidRequest("rng_calls must be a canonical decimal string"))
		return
	}
	if !validSHA256Hex(*req.StateSHA256) {
		s.writeError(w, r, invalidRequest("state_sha256 must be lowercase hexadecimal"))
		return
	}
	next, nextErr := parseFrontierNext(*req.Next)
	if nextErr != nil {
		s.writeError(w, r, nextErr)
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
		incoming := frontierBoundaryReport{StateSHA256: *req.StateSHA256, RNGCalls: *req.RNGCalls, Next: next}
		view, acceptErr := s.acceptFrontierBoundary(p, sessionID, *req.ChallengeID, barrierNum, incoming)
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
