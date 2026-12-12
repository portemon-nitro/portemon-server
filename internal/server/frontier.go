package server

import (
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

// advanceFrontierAfterBattleLocked folds a finished child battle
// into the challenge: it records the result, moves the agreed
// reports to the previous barrier, and opens the next barrier.
// The caller holds onlineManager.mu. It reports whether it handled
// the battle, including the frontier_battle_finished publish; a
// non-finished result or terminal phase is left for the caller's
// closing fallback.
func (m *onlineManager) advanceFrontierAfterBattleLocked(sess *session, ch *frontierChallenge, battleID string, result battleResult) bool {
	// The typed result and battle id come straight from the
	// producer that encoded payload; no decode round-trip.
	result = cloneBattleResult(result)
	ch.lastBattleResult = &result
	if result.Status != "finished" || ch.phase == frontierPhaseTerminal {
		return false
	}
	indexText := ""
	if ch.agreedNext != nil && ch.agreedNext.Kind == "battle" {
		indexText = ch.agreedNext.BattleIndex
	}
	// A normal child releases the reservation and the challenge
	// advances; the session stays active for the next facility
	// barrier or child.
	oldBarrier := ch.barrier
	finishedPayload, encErr := encodeOnline(frontierBattleFinishedEvent{
		ChallengeID: ch.id, SessionID: sess.id, BattleID: battleID,
		BattleIndex: indexText, Result: cloneBattleResult(result),
	})
	ch.prevReports = ch.agreedReports
	ch.prevBarrierNo = oldBarrier
	ch.hasPrevReports = ch.agreedReports != nil
	ch.prevBatch = nil
	ch.agreedReports = nil
	ch.agreedNext = nil
	ch.awaitingChoices = false
	ch.pendingChoices = map[int]battleChoiceSlotWire{}
	ch.reports = make([]*frontierBoundaryReport, len(sess.bindings))
	ch.activeBattleID = ""
	ch.phase = frontierPhaseBarrier
	ch.barrier++
	ch.battleCount++
	ch.nonbattleSinceChild = 0
	m.resetFrontierProgressLocked(sess, ch, m.now())
	if encErr == nil {
		m.publishLocked(sess, "frontier_battle_finished", finishedPayload)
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
	if sess.state == sessionActive {
		member := sess.bindings[seat]
		pres, ok := m.byPresence[member.PresenceID]
		if !ok || pres.closing || pres.accountID != p.accountID || pres.deviceID != p.deviceID ||
			pres.sessionID == "" || pres.sessionID != sess.id {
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
