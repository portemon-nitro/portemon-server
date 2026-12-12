package server

import (
	"crypto/sha256"
	"fmt"
	"strconv"
)

// --- termination ---

// freezeAborted freezes a battle as aborted without touching the
// session owner. It is the session-close path: no event publish,
// no finish call, and no recursion back into the session owner.
func (s *Server) freezeAborted(b *battle, reason string) {
	m := s.battles
	m.mu.Lock()
	defer m.mu.Unlock()
	if b.result != nil {
		return
	}
	m.freezeLocked(b, battleResult{
		Status:   "aborted",
		Reason:   reason,
		Boundary: strconv.FormatInt(b.boundary, 10),
	}, nil)
}

// publishBattleTerminal is the single linearization point for a
// battle terminal decision: expiry is swept first, and if the
// session is closing the closure wins before any terminal event
// exists. Otherwise battle_terminal and operation_finished are
// appended and the operation finishes in the same manager-lock
// transition, so no participant stream can disagree with the
// result frozen immediately afterwards.
func (s *Server) publishBattleTerminal(binding sessionBinding, reservation sessionReservation, payload []byte, battleID string, result battleResult) error {
	if !validEventPayload(payload) {
		return invalidRequest("event payload must be a bounded JSON object")
	}
	m := s.online
	m.mu.Lock()
	works := m.sweepLocked(m.now())
	sess, ok := m.sessions[reservation.SessionID]
	fail := func(err error) error {
		m.mu.Unlock()
		s.dispatchCloseWorks(works)
		return err
	}
	if !ok || sess.state == sessionClosed {
		return fail(notFoundError())
	}
	if sess.state != sessionActive {
		return fail(conflictError("session_busy", "session is closing"))
	}
	if !contractsEqual(binding.Contract, sess.contract) || !sameSeatIdentities(binding.Members, sess.bindings) ||
		binding.CallerSeat < 0 || binding.CallerSeat >= len(sess.bindings) {
		return fail(conflictError("contract_conflict", "session binding does not match the frozen session"))
	}
	if sess.reservation == nil || !sameReservation(sess.reservation, &reservation) {
		return fail(conflictError("session_busy", "session reservation does not match"))
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(payload))
	m.publishLocked(sess, "battle_terminal", payload)
	m.publishLocked(sess, "operation_finished", payload)
	reservationCopy := cloneReservation(sess.reservation)
	sess.finishedReservation = reservationCopy
	sess.finishedHash = hash
	sess.finishedViaFinish = true
	sess.reservation = nil
	if sess.contract.Kind == "frontier" && sess.frontier != nil {
		if m.advanceFrontierAfterBattleLocked(sess, sess.frontier, battleID, result) {
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return nil
		}
		m.markFrontierTerminalLocked(sess, frontierResultAborted)
	}
	sess.state = sessionClosing
	m.finalizeSessionCloseLocked(sess, m.now())
	m.mu.Unlock()
	s.dispatchCloseWorks(works)
	return nil
}

// winnerSideForSeat returns the side opposing the caller's seat.
// The caller holds the manager mutex.
func winnerSideForSeat(b *battle, seat int) *int {
	if b.contract.Participants == nil || seat < 0 || seat >= len(b.contract.Participants) {
		return nil
	}
	side := b.contract.Participants[seat].Side
	if side == nil {
		return nil
	}
	opposite := 1 - *side
	return &opposite
}

// terminateFromHandler resolves the caller once and applies the
// terminal idempotence path once. A forfeit derives its winner
// side from the caller's seat here; a frontier child forfeit
// aborts the whole challenge and never names the NPC side as
// winner.
func (s *Server) terminateFromHandler(p principal, battleID, status, reason string, winnerSide *int) (battleSnapshotWire, error) {
	res, err := s.resolveBattle(p, battleID)
	if err != nil {
		return battleSnapshotWire{}, err
	}
	b := res.battle
	if status == "forfeit" {
		m := s.battles
		m.mu.Lock()
		winnerSide = winnerSideForSeat(b, res.seat)
		isFrontier := b.contract.Kind == "frontier"
		m.mu.Unlock()
		if winnerSide == nil {
			return battleSnapshotWire{}, invalidRequest("caller seat has no battle side")
		}
		if isFrontier {
			status = "aborted"
			reason = "user_cancel"
			winnerSide = nil
		}
	}
	if res.terminal {
		existing := *b.result
		if sameTerminalIntent(existing, status, reason, winnerSide) {
			return snapshotOf(s.battles, b), nil
		}
		return battleSnapshotWire{}, battleTerminalError(existing)
	}
	if termErr := s.terminateBattle(b, status, reason, winnerSide, nil); termErr != nil {
		s.battles.mu.Lock()
		frozen := b.result != nil
		s.battles.mu.Unlock()
		if !frozen {
			return battleSnapshotWire{}, termErr
		}
	}
	return snapshotOf(s.battles, b), nil
}

// terminateBattle stages one terminal candidate, publishes it
// through the single session-owner transition, then freezes
// exactly that candidate. A battle frozen meanwhile by the
// session-close dispatch keeps its result. The caller holds
// identityMu and no battle lock.
func (s *Server) terminateBattle(b *battle, status, reason string, winnerSide *int, mismatch *battleMismatch) error {
	m := s.battles
	m.mu.Lock()
	if b.result != nil {
		existing := cloneBattleResult(*b.result)
		m.mu.Unlock()
		if sameTerminalIntent(existing, status, reason, winnerSide) {
			return nil
		}
		return battleTerminalError(existing)
	}
	if b.staged != nil {
		m.mu.Unlock()
		return conflictError("battle_terminal", "battle termination is already in progress")
	}
	candidate := battleResult{
		Status:     status,
		Reason:     reason,
		WinnerSide: winnerSide,
		Boundary:   strconv.FormatInt(b.boundary, 10),
	}
	staged := cloneBattleResult(candidate)
	b.staged = &staged
	b.stagedMismatch = mismatch
	binding := cloneBinding(b.binding)
	reservation := b.reservation
	sessionID := b.sessionID
	battleID := b.id
	m.mu.Unlock()

	if winnerSide != nil {
		value := *winnerSide
		candidate.WinnerSide = &value
	}
	payload, err := encodeOnline(battleTerminalEvent{
		SessionID: sessionID, BattleID: battleID, Result: candidate, ReportAvailable: true,
	})
	if err != nil {
		s.freezeAborted(b, "session_closed")
		return err
	}
	if pubErr := s.publishBattleTerminal(binding, reservation, payload, battleID, candidate); pubErr != nil {
		s.freezeAborted(b, "session_closed")
		return pubErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if b.result == nil {
		m.freezeLocked(b, candidate, mismatch)
	} else {
		b.staged = nil
		b.stagedMismatch = nil
	}
	return nil
}

// abortBattleForSession freezes the volatile battle of a closing
// session. Missing or already terminal battles are a no-op. The
// caller holds identityMu, has released the session manager mutex,
// and finalizes the close itself when this returns true.
func (s *Server) abortBattleForSession(work closeWork) bool {
	m := s.battles
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.bySession[work.SessionID]
	if !ok {
		return true
	}
	reason := "session_closed"
	if work.Reason == "history_lost" {
		reason = "battle_history_lost"
	}
	m.freezeLocked(b, battleResult{
		Status:   "aborted",
		Reason:   reason,
		Boundary: strconv.FormatInt(b.boundary, 10),
	}, nil)
	return true
}

// runBattleMaintenance expires phase/hard deadlines and purges
// terminal retention. The caller holds identityMu.
func (s *Server) runBattleMaintenance() {
	m := s.battles
	if m == nil {
		return
	}
	m.mu.Lock()
	m.purgeExpiredLocked(m.now())
	candidates := make([]*battle, 0, len(m.active))
	for _, b := range m.active {
		candidates = append(candidates, b)
	}
	m.mu.Unlock()
	for _, b := range candidates {
		if reason := s.battleDueReason(b); reason != "" {
			_ = s.terminateBattle(b, "aborted", reason, nil, nil)
		}
	}
	m.mu.Lock()
	m.purgeExpiredLocked(m.now())
	m.mu.Unlock()
}
