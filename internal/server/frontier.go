package server

import (
	"crypto/rand"
	"encoding/json/jsontext"
	"net/http"
	"slices"
	"strconv"
	"time"
)

// Cooperative challenge coordination. One frozen frontier session
// owns one boot-scoped challenge: a shared seed, sealed facility
// decision barriers, and successive child battles through the
// existing battle relay. The challenge state lives on the session
// under onlineManager.mu; nothing here persists gameplay state.

const (
	frontierProgressWindow   = 120 * time.Second
	frontierHardLifetime     = 2 * time.Hour
	maxFrontierDecisionChain = 64
	maxFrontierChildBattles  = 32
	maxFrontierBarriers      = 512
	frontierPhaseBarrier     = "barrier"
	frontierPhaseAwaitBattle = "await_battle"
	frontierPhaseBattle      = "battle"
	frontierPhaseTerminal    = "terminal"
	frontierResultAborted    = "aborted"
)

type frontierChallenge struct {
	id                  string
	seed                uint32
	phase               string
	barrier             int64
	battleCount         int64
	nonbattleSinceChild int64

	reports         []*frontierBoundaryReport
	agreedReports   []*frontierBoundaryReport
	agreedNext      *frontierNext
	awaitingChoices bool
	pendingChoices  map[int]battleChoiceSlotWire

	prevReports    []*frontierBoundaryReport
	prevBarrierNo  int64
	hasPrevReports bool
	prevBatch      *frontierReleasedBatch

	activeBattleID   string
	usedChildIDs     map[string]bool
	lastBattleResult *battleResult
	result           string

	progressDeadline time.Time
	hardDeadline     time.Time
}

type frontierSnapshotWire struct {
	ChallengeID      string        `json:"challenge_id"`
	SessionID        string        `json:"session_id"`
	ContractID       string        `json:"contract_id"`
	Format           string        `json:"format"`
	Phase            string        `json:"phase"`
	Barrier          string        `json:"barrier"`
	Seed             uint32        `json:"seed"`
	AgreedNext       *frontierNext `json:"agreed_next"`
	SubmittedSlots   []int         `json:"submitted_slots"`
	BattleCount      string        `json:"battle_count"`
	ActiveBattleID   *string       `json:"active_battle_id"`
	LastBattleResult *battleResult `json:"last_battle_result"`
	Result           *string       `json:"result"`
}

type frontierStartedEvent struct {
	ChallengeID string `json:"challenge_id"`
	SessionID   string `json:"session_id"`
	ContractID  string `json:"contract_id"`
	Format      string `json:"format"`
	Seed        uint32 `json:"seed"`
}

type frontierBoundaryAgreedEvent struct {
	ChallengeID string       `json:"challenge_id"`
	SessionID   string       `json:"session_id"`
	Barrier     string       `json:"barrier"`
	Next        frontierNext `json:"next"`
}

type frontierChoicesEvent struct {
	ChallengeID string                 `json:"challenge_id"`
	SessionID   string                 `json:"session_id"`
	Barrier     string                 `json:"barrier"`
	BatchID     string                 `json:"batch_id"`
	Choices     []battleChoiceSlotWire `json:"choices"`
}

type frontierBattleFinishedEvent struct {
	ChallengeID string       `json:"challenge_id"`
	SessionID   string       `json:"session_id"`
	BattleID    string       `json:"battle_id"`
	BattleIndex string       `json:"battle_index"`
	Result      battleResult `json:"result"`
}

type frontierTerminalEvent struct {
	ChallengeID string `json:"challenge_id"`
	SessionID   string `json:"session_id"`
	Result      string `json:"result"`
}

func frontierTerminalError(ch *frontierChallenge) *apiError {
	err := conflictError("frontier_terminal", "frontier challenge has terminated")
	if ch != nil && ch.result != "" {
		err.Details["result"] = ch.result
	}
	return err
}

func (m *onlineManager) buildFrontierSnapshotLocked(sess *session) frontierSnapshotWire {
	ch := sess.frontier
	view := frontierSnapshotWire{
		ChallengeID:    ch.id,
		SessionID:      sess.id,
		ContractID:     sess.contract.ID,
		Format:         sess.contract.Format,
		Phase:          ch.phase,
		Barrier:        strconv.FormatInt(ch.barrier, 10),
		Seed:           ch.seed,
		SubmittedSlots: []int{},
		BattleCount:    strconv.FormatInt(ch.battleCount, 10),
	}
	if ch.phase != frontierPhaseTerminal {
		if ch.awaitingChoices {
			for seat := range ch.pendingChoices {
				view.SubmittedSlots = append(view.SubmittedSlots, seat)
			}
			slices.Sort(view.SubmittedSlots)
		} else if (ch.phase == frontierPhaseAwaitBattle || ch.phase == frontierPhaseBattle) && ch.agreedReports != nil {
			for seat, report := range ch.agreedReports {
				if report != nil {
					view.SubmittedSlots = append(view.SubmittedSlots, seat)
				}
			}
		} else {
			for seat, report := range ch.reports {
				if report != nil {
					view.SubmittedSlots = append(view.SubmittedSlots, seat)
				}
			}
		}
	}
	if ch.agreedNext != nil && ch.phase != frontierPhaseTerminal {
		next := cloneFrontierNext(*ch.agreedNext)
		view.AgreedNext = &next
	}
	if ch.activeBattleID != "" {
		view.ActiveBattleID = strPtr(ch.activeBattleID)
	}
	if ch.lastBattleResult != nil {
		result := cloneBattleResult(*ch.lastBattleResult)
		view.LastBattleResult = &result
	}
	if ch.result != "" {
		view.Result = strPtr(ch.result)
	}
	return view
}

// markFrontierTerminalLocked freezes the challenge result exactly
// once, clears every sealed pending payload, and publishes the
// terminal event. The caller holds onlineManager.mu, and the
// session close follows through closeSessionLocked.
func (m *onlineManager) markFrontierTerminalLocked(sess *session, result string) bool {
	ch := sess.frontier
	if ch == nil || ch.phase == frontierPhaseTerminal {
		return false
	}
	ch.phase = frontierPhaseTerminal
	ch.result = result
	ch.reports = nil
	ch.agreedReports = nil
	ch.agreedNext = nil
	ch.awaitingChoices = false
	ch.pendingChoices = nil
	ch.prevReports = nil
	ch.hasPrevReports = false
	ch.prevBatch = nil
	ch.activeBattleID = ""
	payload, err := encodeOnline(frontierTerminalEvent{
		ChallengeID: ch.id, SessionID: sess.id, Result: result,
	})
	if err == nil {
		m.publishLocked(sess, "frontier_terminal", payload)
	}
	return true
}

func (m *onlineManager) resetFrontierProgressLocked(sess *session, ch *frontierChallenge, now time.Time) {
	ch.progressDeadline = now.Add(frontierProgressWindow)
	sess.idleDeadline = now.Add(sessionIdleTimeout)
}

// frontierCallerSeatLocked resolves the caller's frozen seat. Live
// sessions require the exact bound live presence; retained closed
// sessions authorize by the frozen binding alone so the terminal
// snapshot stays readable by its participants.
func frontierCallerSeatLocked(m *onlineManager, p principal, sess *session) int {
	seat := callerSeatOf(sess, p)
	if seat < 0 {
		return -1
	}
	if sess.state == "active" {
		member := sess.bindings[seat]
		pres, ok := m.byPresence[member.PresenceID]
		if !ok || pres.closing || pres.accountID != p.accountID || pres.deviceID != p.deviceID ||
			pres.sessionID == nil || *pres.sessionID != sess.id {
			return -1
		}
	}
	return seat
}

func frontierBattleNotAgreedError() *apiError {
	return conflictError("frontier_battle_not_agreed", "battle is not the agreed frontier child")
}

// frontierAgreedBattle reports whether battleID is the child the
// challenge most recently agreed, for the battle owner's guard.
func (s *Server) frontierAgreedBattle(sessionID, battleID string) bool {
	m := s.online
	m.mu.Lock()
	defer m.mu.Unlock()
	sess, ok := m.sessions[sessionID]
	if !ok || sess.frontier == nil {
		return false
	}
	ch := sess.frontier
	if ch.agreedNext == nil || ch.agreedNext.Kind != "battle" {
		return false
	}
	return ch.agreedNext.BattleID == battleID
}

// markFrontierChildStarted records the agreed child as active once
// its battle record exists.
func (s *Server) markFrontierChildStarted(sessionID, battleID string) {
	m := s.online
	m.mu.Lock()
	defer m.mu.Unlock()
	sess, ok := m.sessions[sessionID]
	if !ok || sess.frontier == nil {
		return
	}
	ch := sess.frontier
	if ch.phase != frontierPhaseAwaitBattle || ch.activeBattleID != "" {
		return
	}
	ch.phase = frontierPhaseBattle
	ch.activeBattleID = battleID
	m.resetFrontierProgressLocked(sess, ch, m.now())
}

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
	if !ok || sess.state != "active" {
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
	if pres := m.boundPresenceLocked(p, sess.bindings[seat].PresenceID); pres != nil && pres.sessionID != nil && *pres.sessionID == sess.id {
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
