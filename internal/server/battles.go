package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"
)

// Sealed battle coordination. The server relays opaque team and
// choice payloads between the frozen seats of one battle session,
// supplies one shared seed, and compares client-reported boundary
// commitments. It never simulates gameplay and writes nothing to
// SQLite: live battles and terminal reports are process memory.

const (
	maxLiveBattles             = 64
	maxTerminalBattles         = 128
	maxExpiredBattleTombstones = 128
	battlePhaseWindow          = 120 * time.Second
	battleHardLifetime         = 2 * time.Hour
	battleReportRetention      = 10 * time.Minute
	maxRetainedBoundaries      = 128
	maxRetainedBoundaryBytes   = 64 << 10
	maxRetainedReleasedBatches = 128
	maxRetainedReleasedBytes   = 128 << 10
	battleForfeitBodyLimit     = 64 << 10
)

type battlePhase string

const (
	battlePhaseSetup    battlePhase = "setup"
	battlePhaseBoundary battlePhase = "boundary"
	battlePhaseChoices  battlePhase = "choices"
	battlePhaseTerminal battlePhase = "terminal"
)

// battleSetupSlot is one controller's sealed setup. The decoded
// team bytes are never retained; the canonical encoding is dropped
// at termination.
type battleSetupSlot struct {
	TeamBase64  string
	SHA256      string
	Diagnostics battleDiagnostics
}

type battleBoundaryEntry struct {
	Boundary    string     `json:"boundary"`
	StateSHA256 string     `json:"state_sha256"`
	RNGCalls    string     `json:"rng_calls"`
	Next        battleNext `json:"next"`
}

type battleReleasedEntry struct {
	Boundary string                 `json:"boundary"`
	BatchID  string                 `json:"batch_id"`
	Choices  []battleChoiceSlotWire `json:"choices"`
}

type battleBoundaryHistoryItem struct {
	entry battleBoundaryEntry
	size  int
}

type battleReleasedHistoryItem struct {
	entry battleReleasedEntry
	size  int
}

// battleMismatch is the frozen desync comparison record.
type battleMismatch struct {
	Boundary        string
	DifferingFields []string
	Reports         []battleBoundaryReport
}

type battleParticipantRecord struct {
	Seat        int
	Diagnostics *battleDiagnostics
}

// battle is one volatile coordination record. All mutable fields
// are owned by battleManager.mu; the identity gate serializes
// stage-then-publish sequences around it.
type battle struct {
	id           string
	sessionID    string
	contract     sessionContract
	members      []seatBinding
	binding      sessionBinding
	reservation  sessionReservation
	phase        battlePhase
	boundary     int64
	setups       []*battleSetupSlot
	setupRelease bool
	seed         uint32
	seedReleased bool

	boundaryReports []*battleBoundaryReport
	agreedNext      *battleNext
	pendingChoices  map[int]battleChoiceSlotWire

	prevBoundaryNo int64
	prevReports    []*battleBoundaryReport
	prevBatch      *battleReleasedEntry

	boundaries          []battleBoundaryHistoryItem
	boundaryBytes       int
	boundariesTruncated bool
	released            []battleReleasedHistoryItem
	releasedBytes       int
	releasedTruncated   bool

	staged         *battleResult
	stagedMismatch *battleMismatch
	result         *battleResult
	mismatch       *battleMismatch
	participants   []battleParticipantRecord

	createdAt     time.Time
	phaseDeadline time.Time
	hardDeadline  time.Time
	terminalAt    time.Time
	terminalUntil time.Time
}

// battleManager indexes live battles by battle and session ID and
// retains bounded terminal records for snapshot and report reads.
type battleManager struct {
	srv *Server

	mu            sync.Mutex
	active        map[string]*battle
	bySession     map[string]*battle
	terminal      map[string]*battle
	terminalOrder []string
	expired       map[string][]string
	expiredOrder  []string
}

func newBattleManager(srv *Server) *battleManager {
	return &battleManager{
		srv:       srv,
		active:    map[string]*battle{},
		bySession: map[string]*battle{},
		terminal:  map[string]*battle{},
		expired:   map[string][]string{},
	}
}

func (m *battleManager) now() time.Time { return m.srv.now() }

// --- errors ---

func battleUnknownError() *apiError {
	return newAPIError(http.StatusNotFound, "battle_unknown", "battle not found", false)
}

func battleTerminalError(result battleResult) *apiError {
	err := conflictError("battle_terminal", "battle has terminated")
	err.Details["status"] = result.Status
	err.Details["reason"] = result.Reason
	err.Details["boundary"] = result.Boundary
	if result.WinnerSide != nil {
		err.Details["winner_side"] = strconv.Itoa(*result.WinnerSide)
	} else {
		err.Details["winner_side"] = "null"
	}
	return err
}

func submissionConflictError() *apiError {
	return conflictError("submission_conflict", "a different submission already exists for this identity")
}

func boundaryOutOfOrderError() *apiError {
	return conflictError("boundary_out_of_order", "boundary is not the current boundary")
}

// --- terminal freezing and retention ---

// freezeLocked records the immutable terminal result, drops every
// sealed input, builds the frozen participant declarations, and
// moves the battle into the bounded terminal cache. The caller
// holds m.mu and the battle is not yet terminal.
func (m *battleManager) freezeLocked(b *battle, result battleResult, mismatch *battleMismatch) {
	frozen := cloneBattleResult(result)
	b.result = &frozen
	b.mismatch = mismatch
	b.staged = nil
	b.stagedMismatch = nil
	b.phase = battlePhaseTerminal
	b.participants = nil
	for seat, slot := range b.setups {
		if slot == nil {
			continue
		}
		record := battleParticipantRecord{Seat: seat}
		diag := cloneBattleDiagnostics(slot.Diagnostics)
		record.Diagnostics = &diag
		b.participants = append(b.participants, record)
		slot.TeamBase64 = ""
	}
	b.pendingChoices = nil
	b.boundaryReports = nil
	b.prevReports = nil
	b.prevBatch = nil
	b.agreedNext = nil
	now := m.now()
	b.terminalAt = now
	b.terminalUntil = now.Add(battleReportRetention)
	delete(m.active, b.id)
	delete(m.bySession, b.sessionID)
	m.terminal[b.id] = b
	m.terminalOrder = append(m.terminalOrder, b.id)
	for len(m.terminal) > maxTerminalBattles && len(m.terminalOrder) > 0 {
		oldest := m.terminalOrder[0]
		m.terminalOrder = m.terminalOrder[1:]
		if old, ok := m.terminal[oldest]; ok {
			m.moveToExpiredLocked(old)
		}
	}
}

// moveToExpiredLocked replaces a terminal record with an account
// tombstone so report reads can still answer report_expired.
func (m *battleManager) moveToExpiredLocked(b *battle) {
	delete(m.terminal, b.id)
	accounts := []string{}
	for _, member := range b.members {
		if !slices.Contains(accounts, member.AccountID) {
			accounts = append(accounts, member.AccountID)
		}
	}
	m.expired[b.id] = accounts
	m.expiredOrder = append(m.expiredOrder, b.id)
	for len(m.expired) > maxExpiredBattleTombstones && len(m.expiredOrder) > 0 {
		oldest := m.expiredOrder[0]
		m.expiredOrder = m.expiredOrder[1:]
		delete(m.expired, oldest)
	}
}

// purgeExpiredLocked expires terminal records whose retention
// window has closed. The caller holds m.mu.
func (m *battleManager) purgeExpiredLocked(now time.Time) {
	if len(m.terminalOrder) == 0 {
		return
	}
	kept := m.terminalOrder[:0]
	for _, id := range m.terminalOrder {
		b, ok := m.terminal[id]
		if !ok {
			continue
		}
		if !now.Before(b.terminalUntil) {
			m.moveToExpiredLocked(b)
			continue
		}
		kept = append(kept, id)
	}
	m.terminalOrder = kept
}

func participantAccount(b *battle, accountID string) bool {
	for _, member := range b.members {
		if member.AccountID == accountID {
			return true
		}
	}
	return false
}

// --- diagnostics history retention ---

func battleEntrySize(entry any) int {
	body, err := json.Marshal(entry)
	if err != nil {
		return 0
	}
	return len(body) + 1
}

func (b *battle) appendBoundaryHistoryLocked(entry battleBoundaryEntry) {
	b.boundaries = append(b.boundaries, battleBoundaryHistoryItem{entry: entry, size: battleEntrySize(entry)})
	b.boundaryBytes += b.boundaries[len(b.boundaries)-1].size
	for len(b.boundaries) > maxRetainedBoundaries || b.boundaryBytes > maxRetainedBoundaryBytes {
		if len(b.boundaries) == 0 {
			break
		}
		b.boundaryBytes -= b.boundaries[0].size
		b.boundaries[0] = battleBoundaryHistoryItem{}
		b.boundaries = b.boundaries[1:]
		b.boundariesTruncated = true
	}
}

func (b *battle) appendReleasedHistoryLocked(entry battleReleasedEntry) {
	b.released = append(b.released, battleReleasedHistoryItem{entry: entry, size: battleEntrySize(entry)})
	b.releasedBytes += b.released[len(b.released)-1].size
	for len(b.released) > maxRetainedReleasedBatches || b.releasedBytes > maxRetainedReleasedBytes {
		if len(b.released) == 0 {
			break
		}
		b.releasedBytes -= b.released[0].size
		b.released[0] = battleReleasedHistoryItem{}
		b.released = b.released[1:]
		b.releasedTruncated = true
	}
}

func (b *battle) resetPhaseDeadlineLocked(now time.Time) {
	b.phaseDeadline = now.Add(battlePhaseWindow)
}

// --- safe snapshot projection ---

type battleTeamWire struct {
	Seat        int               `json:"seat"`
	TeamSchema  string            `json:"team_schema"`
	SHA256      string            `json:"sha256"`
	Diagnostics battleDiagnostics `json:"diagnostics"`
}

type battleSetupWire struct {
	TeamSchema string           `json:"team_schema"`
	Teams      []battleTeamWire `json:"teams"`
	RNG        battleRNGWire    `json:"rng"`
}

type battleSnapshotWire struct {
	BattleID       string           `json:"battle_id"`
	SessionID      string           `json:"session_id"`
	BootID         string           `json:"boot_id"`
	Contract       sessionContract  `json:"contract"`
	Phase          string           `json:"phase"`
	Boundary       string           `json:"boundary"`
	SubmittedSlots []int            `json:"submitted_slots"`
	Setup          *battleSetupWire `json:"setup"`
	AgreedNext     *battleNext      `json:"agreed_next"`
	Result         *battleResult    `json:"result"`
}

// buildBattleSnapshotLocked projects the sealed-input-safe snapshot.
// The caller holds the manager mutex (and the identity gate).
func (m *battleManager) buildBattleSnapshotLocked(b *battle) battleSnapshotWire {
	view := battleSnapshotWire{
		BattleID:       b.id,
		SessionID:      b.sessionID,
		BootID:         m.srv.bootID,
		Contract:       cloneContract(b.contract),
		Phase:          string(b.phase),
		Boundary:       strconv.FormatInt(b.boundary, 10),
		SubmittedSlots: []int{},
	}
	switch b.phase {
	case battlePhaseSetup:
		for seat, slot := range b.setups {
			if slot != nil {
				view.SubmittedSlots = append(view.SubmittedSlots, seat)
			}
		}
	case battlePhaseBoundary:
		for seat, report := range b.boundaryReports {
			if report != nil {
				view.SubmittedSlots = append(view.SubmittedSlots, seat)
			}
		}
	case battlePhaseChoices:
		for seat := range b.pendingChoices {
			view.SubmittedSlots = append(view.SubmittedSlots, seat)
		}
		slices.Sort(view.SubmittedSlots)
	}
	if b.setupRelease && b.phase != battlePhaseTerminal {
		setup := &battleSetupWire{
			TeamSchema: battleTeamSchema,
			RNG:        battleRNGWire{Algorithm: battleRNGAlgorithm, Seed: b.seed},
		}
		for seat, slot := range b.setups {
			if slot == nil {
				continue
			}
			setup.Teams = append(setup.Teams, battleTeamWire{
				Seat:        seat,
				TeamSchema:  battleTeamSchema,
				SHA256:      slot.SHA256,
				Diagnostics: cloneBattleDiagnostics(slot.Diagnostics),
			})
		}
		view.Setup = setup
	}
	if b.phase == battlePhaseChoices && b.agreedNext != nil {
		next := cloneBattleNext(*b.agreedNext)
		view.AgreedNext = &next
	}
	if b.result != nil {
		result := cloneBattleResult(*b.result)
		view.Result = &result
		view.Boundary = result.Boundary
	}
	return view
}

func snapshotOf(m *battleManager, b *battle) battleSnapshotWire {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.buildBattleSnapshotLocked(b)
}

// --- resolution under the identity gate ---

type battleResolution struct {
	battle   *battle
	binding  sessionBinding
	seat     int
	terminal bool
}

// battleDueReason reports the abort reason when a live battle has
// crossed its phase window or hard lifetime.
func (s *Server) battleDueReason(b *battle) string {
	m := s.battles
	m.mu.Lock()
	defer m.mu.Unlock()
	if b.result != nil {
		return ""
	}
	now := m.now()
	if !now.Before(b.hardDeadline) {
		return "battle_lifetime_exceeded"
	}
	if !now.Before(b.phaseDeadline) {
		return "battle_timeout"
	}
	return ""
}

// resolveBattle authorizes one caller against a battle. Live access
// requires the exact bound device through the frozen session;
// terminal access requires any current device of a participant
// account. The caller holds identityMu.
func (s *Server) resolveBattle(p principal, battleID string) (battleResolution, error) {
	m := s.battles
	m.mu.Lock()
	m.purgeExpiredLocked(m.now())
	if term, ok := m.terminal[battleID]; ok {
		parts := participantAccount(term, p.accountID)
		m.mu.Unlock()
		if parts {
			return battleResolution{battle: term, terminal: true}, nil
		}
		return battleResolution{}, battleUnknownError()
	}
	b, ok := m.active[battleID]
	sessionID := ""
	if ok {
		sessionID = b.sessionID
	}
	m.mu.Unlock()
	if !ok {
		return battleResolution{}, battleUnknownError()
	}
	binding, err := s.sessionForMember(p, sessionID)
	if err != nil {
		// The session may have closed (and dispatched the battle
		// abort) while resolving; re-read the frozen record.
		m.mu.Lock()
		m.purgeExpiredLocked(m.now())
		if term, isTerm := m.terminal[battleID]; isTerm && participantAccount(term, p.accountID) {
			m.mu.Unlock()
			return battleResolution{battle: term, terminal: true}, nil
		}
		m.mu.Unlock()
		return battleResolution{}, battleUnknownError()
	}
	seat := binding.CallerSeat
	m.mu.Lock()
	memberOK := seat >= 0 && seat < len(b.members) &&
		b.members[seat].AccountID == p.accountID && b.members[seat].DeviceID == p.deviceID &&
		binding.Members[seat].AccountID == p.accountID && binding.Members[seat].DeviceID == p.deviceID
	m.mu.Unlock()
	if !memberOK {
		return battleResolution{}, battleUnknownError()
	}
	if reason := s.battleDueReason(b); reason != "" {
		_ = s.terminateBattle(b, "aborted", reason, nil, nil)
		m.mu.Lock()
		m.purgeExpiredLocked(m.now())
		if term, isTerm := m.terminal[battleID]; isTerm {
			m.mu.Unlock()
			return battleResolution{battle: term, terminal: true}, nil
		}
		m.mu.Unlock()
		return battleResolution{}, battleUnknownError()
	}
	return battleResolution{battle: b, binding: binding, seat: seat}, nil
}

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
	if !ok || sess.state == "closed" {
		return fail(notFoundError())
	}
	if sess.state != "active" {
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
		ch := sess.frontier
		// The typed result and battle id come straight from the
		// producer that encoded payload; no decode round-trip.
		result = cloneBattleResult(result)
		ch.lastBattleResult = &result
		indexText := ""
		if ch.agreedNext != nil && ch.agreedNext.Kind == "battle" {
			indexText = ch.agreedNext.BattleIndex
		}
		if result.Status == "finished" && ch.phase != frontierPhaseTerminal {
			// A normal child releases the reservation and the
			// challenge advances; the session stays active for
			// the next facility barrier or child.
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
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return nil
		}
		m.markFrontierTerminalLocked(sess, frontierResultAborted)
		sess.state = "closing"
		m.finalizeSessionCloseLocked(sess, m.now())
		m.mu.Unlock()
		s.dispatchCloseWorks(works)
		return nil
	}
	sess.state = "closing"
	m.finalizeSessionCloseLocked(sess, m.now())
	m.mu.Unlock()
	s.dispatchCloseWorks(works)
	return nil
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
		candidate := battleResult{Status: status, Reason: reason, WinnerSide: winnerSide}
		if sameBattleResult(existing, candidate) ||
			(existing.Status == status && existing.Reason == reason && sameSideValue(existing.WinnerSide, winnerSide)) {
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

// --- creation ---

type createBattleRequestWire struct {
	BattleID   *string `json:"battle_id"`
	ContractID *string `json:"contract_id"`
	Revision   *string `json:"revision"`
}

type createBattleAckWire struct {
	BattleID  string `json:"battle_id"`
	SessionID string `json:"session_id"`
}

func validBattleContract(contract sessionContract) bool {
	if contract.Engine == nil {
		return false
	}
	if contract.Kind == "frontier" {
		if formatCapacity(contract.Facility, "frontier", contract.Format) != 2 {
			return false
		}
	} else if contract.Kind == "battle" {
		if frontierFormats[contract.Format] || formatCapacity(contract.Facility, "battle", contract.Format) == 0 {
			return false
		}
	} else {
		return false
	}
	count := len(contract.Participants)
	want := topologyFor(contract.Format, count)
	if want == nil || len(want) != count {
		return false
	}
	for i, participant := range contract.Participants {
		if participant.Seat != want[i].Seat ||
			!sameSideValue(participant.Side, want[i].Side) ||
			!slices.Equal(participant.Battlers, want[i].Battlers) {
			return false
		}
	}
	return true
}

// startBattle reserves and installs the single battle of a frozen
// battle session. Same-ID retries by any bound member are
// acknowledged; a different ID conflicts and never displaces the
// installed battle. The caller holds identityMu.
func (s *Server) startBattle(p principal, sessionID, battleID, contractID, revision string) (int, error) {
	m := s.battles
	binding, err := s.sessionForMember(p, sessionID)
	if err != nil {
		return 0, err
	}
	if binding.Contract.Kind != "battle" && binding.Contract.Kind != "frontier" {
		return 0, conflictError("session_kind_mismatch", "battle requires a battle session")
	}
	if binding.Contract.ID != contractID || binding.Contract.Revision != revision {
		return 0, conflictError("contract_conflict", "session contract does not match")
	}
	if !validBattleContract(binding.Contract) {
		return 0, invalidRequest("battle session contract is malformed")
	}

	m.mu.Lock()
	m.purgeExpiredLocked(m.now())
	if existing, ok := m.active[battleID]; ok {
		sameSession := existing.sessionID == sessionID
		if sameSession {
			m.mu.Unlock()
			return http.StatusOK, nil
		}
		m.mu.Unlock()
		return 0, conflictError("battle_conflict", "battle_id is bound to a different session")
	}
	if term, ok := m.terminal[battleID]; ok {
		if term.sessionID == sessionID && participantAccount(term, p.accountID) {
			m.mu.Unlock()
			return http.StatusOK, nil
		}
		m.mu.Unlock()
		return 0, conflictError("battle_conflict", "battle_id is already in use")
	}
	if _, ok := m.bySession[sessionID]; ok {
		m.mu.Unlock()
		return 0, conflictError("battle_conflict", "session already has a battle")
	}
	m.mu.Unlock()
	if binding.Contract.Kind == "frontier" && !s.frontierAgreedBattle(sessionID, battleID) {
		return 0, frontierBattleNotAgreedError()
	}
	m.mu.Lock()
	if len(m.active) >= maxLiveBattles {
		m.mu.Unlock()
		return 0, newAPIError(http.StatusServiceUnavailable, "online_full", "battle capacity reached", true)
	}
	m.mu.Unlock()

	reservation, reserveErr := s.reserveSessionOperation(p, sessionID, contractID, revision, battleID)
	if reserveErr != nil {
		return 0, reserveErr
	}
	now := m.now()
	record := &battle{
		id:           battleID,
		sessionID:    sessionID,
		contract:     cloneContract(binding.Contract),
		members:      slices.Clone(binding.Members),
		binding:      cloneBinding(binding),
		reservation:  reservation,
		phase:        battlePhaseSetup,
		boundary:     0,
		setups:       make([]*battleSetupSlot, len(binding.Members)),
		createdAt:    now,
		hardDeadline: now.Add(battleHardLifetime),
	}
	record.resetPhaseDeadlineLocked(now)
	m.mu.Lock()
	if existing, ok := m.bySession[sessionID]; ok {
		m.mu.Unlock()
		_ = s.releaseSessionReservation(reservation)
		if existing.id == battleID {
			return http.StatusOK, nil
		}
		return 0, conflictError("battle_conflict", "session already has a battle")
	}
	if _, ok := m.active[battleID]; ok {
		m.mu.Unlock()
		_ = s.releaseSessionReservation(reservation)
		return http.StatusOK, nil
	}
	m.active[battleID] = record
	m.bySession[sessionID] = record
	m.mu.Unlock()

	payload, encErr := encodeOnline(battleCreatedEvent{SessionID: sessionID, BattleID: battleID})
	if encErr != nil {
		s.freezeAborted(record, "session_closed")
		return 0, encErr
	}
	reservationCopy := cloneReservation(&reservation)
	if pubErr := s.publishSessionEvent(binding, reservationCopy, "battle_created", payload); pubErr != nil {
		s.freezeAborted(record, "session_closed")
		return 0, pubErr
	}
	if binding.Contract.Kind == "frontier" {
		s.markFrontierChildStarted(sessionID, battleID)
	}
	return http.StatusCreated, nil
}

func (s *Server) createBattle(w http.ResponseWriter, r *http.Request, sessionID string) {
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req createBattleRequestWire
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.BattleID == nil || req.ContractID == nil || req.Revision == nil ||
		!canonicalUUID(*req.BattleID) || !canonicalUUID(*req.ContractID) {
		s.writeError(w, r, invalidRequest("battle_id, contract_id, and revision are required"))
		return
	}
	if _, ok := parseDecimalString(*req.Revision); !ok {
		s.writeError(w, r, invalidRequest("revision must be a canonical decimal string"))
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheckBattle(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		key, keyErr := onlineKey(r)
		if keyErr != nil {
			return onlineOutcome{err: keyErr}
		}
		reply, receiptErr := s.online.withReceipt(p, http.MethodPost, r.URL.Path, key, rawBody, func() (onlineReply, error) {
			status, startErr := s.startBattle(p, sessionID, *req.BattleID, *req.ContractID, *req.Revision)
			if startErr != nil {
				return onlineReply{}, startErr
			}
			body, encErr := encodeOnline(createBattleAckWire{BattleID: *req.BattleID, SessionID: sessionID})
			if encErr != nil {
				return onlineReply{}, encErr
			}
			return onlineReply{status: status, body: body}, nil
		})
		if receiptErr != nil {
			return onlineOutcome{err: receiptErr}
		}
		return onlineOutcome{status: reply.status, body: reply.body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

// --- setup ---

type battleSetupRequestWire struct {
	TeamSchema  *string                `json:"team_schema"`
	TeamBase64  *string                `json:"team_base64"`
	SHA256      *string                `json:"sha256"`
	Diagnostics *battleDiagnosticsWire `json:"diagnostics"`
}

type battleSetupRequest struct {
	TeamBase64  string
	SHA256      string
	Diagnostics battleDiagnostics
}

func (s *Server) acceptBattleSetup(p principal, battleID string, req battleSetupRequest) (battleSnapshotWire, error) {
	m := s.battles
	res, err := s.resolveBattle(p, battleID)
	if err != nil {
		return battleSnapshotWire{}, err
	}
	b := res.battle
	if res.terminal {
		return battleSnapshotWire{}, battleTerminalError(*b.result)
	}
	seat := res.seat
	seed, seedErr := newBattleSeed(rand.Reader)
	if seedErr != nil {
		return battleSnapshotWire{}, seedErr
	}

	m.mu.Lock()
	if existing := b.setups[seat]; existing != nil {
		if existing.TeamBase64 == req.TeamBase64 && existing.SHA256 == req.SHA256 &&
			battleDiagnosticsEqual(existing.Diagnostics, req.Diagnostics) {
			view := m.buildBattleSnapshotLocked(b)
			m.mu.Unlock()
			return view, nil
		}
		m.mu.Unlock()
		return battleSnapshotWire{}, submissionConflictError()
	}
	if b.phase != battlePhaseSetup {
		m.mu.Unlock()
		return battleSnapshotWire{}, submissionConflictError()
	}
	slot := &battleSetupSlot{
		TeamBase64:  req.TeamBase64,
		SHA256:      req.SHA256,
		Diagnostics: cloneBattleDiagnostics(req.Diagnostics),
	}
	b.setups[seat] = slot
	missing := 0
	for _, candidate := range b.setups {
		if candidate == nil {
			missing++
		}
	}
	if missing == 0 {
		// Validate the releasing event and composite snapshot
		// before the completing setup becomes observable.
		event := battleSetupEvent{
			SessionID: b.sessionID,
			BattleID:  b.id,
			Contract:  cloneContract(b.contract),
			RNG:       battleRNGWire{Algorithm: battleRNGAlgorithm, Seed: seed},
		}
		for i, candidate := range b.setups {
			event.Teams = append(event.Teams, battleTeamMetaWire{
				Seat: i, TeamSchema: battleTeamSchema, SHA256: candidate.SHA256,
			})
		}
		eventPayload, encErr := encodeOnline(event)
		if encErr != nil {
			b.setups[seat] = nil
			m.mu.Unlock()
			return battleSnapshotWire{}, encErr
		}
		if len(eventPayload) > maxEventBytes-1024 {
			b.setups[seat] = nil
			m.mu.Unlock()
			return battleSnapshotWire{}, payloadTooLargeError()
		}
		b.seed = seed
		b.seedReleased = true
		b.setupRelease = true
		view := m.buildBattleSnapshotLocked(b)
		viewBody, encErr := encodeOnline(view)
		if encErr != nil || len(viewBody) > maxBattleSnapshot {
			b.setups[seat] = nil
			b.seedReleased = false
			b.setupRelease = false
			m.mu.Unlock()
			if encErr != nil {
				return battleSnapshotWire{}, encErr
			}
			return battleSnapshotWire{}, payloadTooLargeError()
		}
		binding := cloneBinding(b.binding)
		reservation := cloneReservation(&b.reservation)
		m.mu.Unlock()
		if pubErr := s.publishSessionEvent(binding, reservation, "battle_setup", eventPayload); pubErr != nil {
			s.freezeAborted(b, "session_closed")
			return battleSnapshotWire{}, pubErr
		}
		m.mu.Lock()
		if b.result != nil {
			view = m.buildBattleSnapshotLocked(b)
			m.mu.Unlock()
			return view, nil
		}
		b.phase = battlePhaseBoundary
		b.boundaryReports = make([]*battleBoundaryReport, len(b.setups))
		b.resetPhaseDeadlineLocked(m.now())
		view = m.buildBattleSnapshotLocked(b)
		m.mu.Unlock()
		return view, nil
	}
	view := m.buildBattleSnapshotLocked(b)
	m.mu.Unlock()
	return view, nil
}

func (s *Server) putBattleSetup(w http.ResponseWriter, r *http.Request, battleID string) {
	rawBody, err := readRawBody(w, r, maxBattleSetupBody)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req battleSetupRequestWire
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.TeamSchema == nil || req.TeamBase64 == nil || req.SHA256 == nil || req.Diagnostics == nil {
		s.writeError(w, r, invalidRequest("team_schema, team_base64, sha256, and diagnostics are required"))
		return
	}
	if *req.TeamSchema != battleTeamSchema {
		s.writeError(w, r, invalidRequest("team_schema is not supported"))
		return
	}
	decoded, blobErr := decodeCanonicalBase64(*req.TeamBase64, maxBattleTeamBytes)
	if blobErr != nil {
		s.writeError(w, r, blobErr)
		return
	}
	if digestErr := checkBlobDigest(decoded, *req.SHA256); digestErr != nil {
		s.writeError(w, r, digestErr)
		return
	}
	diagnostics, diagErr := validateBattleDiagnostics(req.Diagnostics)
	if diagErr != nil {
		s.writeError(w, r, diagErr)
		return
	}
	prepared := battleSetupRequest{
		TeamBase64:  *req.TeamBase64,
		SHA256:      *req.SHA256,
		Diagnostics: diagnostics,
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheckBattle(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		view, acceptErr := s.acceptBattleSetup(p, battleID, prepared)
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

// --- snapshot and team reads ---

func (s *Server) getBattleSnapshot(w http.ResponseWriter, r *http.Request, battleID string) {
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheckBattle(r, false)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		res, resolveErr := s.resolveBattle(p, battleID)
		if resolveErr != nil {
			return onlineOutcome{err: resolveErr}
		}
		view := snapshotOf(s.battles, res.battle)
		body, encErr := encodeOnline(view)
		if encErr != nil {
			return onlineOutcome{err: encErr}
		}
		if len(body) > maxBattleSnapshot {
			return onlineOutcome{err: payloadTooLargeError()}
		}
		return onlineOutcome{status: http.StatusOK, body: body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

type battleTeamResponseWire struct {
	Seat       int    `json:"seat"`
	TeamSchema string `json:"team_schema"`
	TeamBase64 string `json:"team_base64"`
	SHA256     string `json:"sha256"`
}

func (s *Server) getBattleTeam(w http.ResponseWriter, r *http.Request, battleID, seatText string) {
	// Authenticate before taking a shared download slot (no
	// rate debit here; gateCheckBattle revalidates under the
	// identity gate below), so unauthenticated requests cannot
	// monopolize admission while blocked behind the gate.
	if _, ok := s.requireAuth(w, r); !ok {
		return
	}
	if !s.acquireDownloadSlot(w, r) {
		return
	}
	defer s.releaseDownloadSlot()
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheckBattle(r, false)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		seatValue, ok := parseDecimalString(seatText)
		res, resolveErr := s.resolveBattle(p, battleID)
		if resolveErr != nil {
			return onlineOutcome{err: resolveErr}
		}
		if res.terminal {
			return onlineOutcome{err: battleUnknownError()}
		}
		if !ok || seatValue < 0 {
			return onlineOutcome{err: battleUnknownError()}
		}
		m := s.battles
		m.mu.Lock()
		defer m.mu.Unlock()
		b := res.battle
		if !b.setupRelease {
			return onlineOutcome{err: conflictError("setup_pending", "teams are not released until every setup is accepted")}
		}
		if seatValue >= int64(len(b.setups)) || b.setups[seatValue] == nil {
			return onlineOutcome{err: battleUnknownError()}
		}
		slot := b.setups[seatValue]
		body, encErr := encodeOnline(battleTeamResponseWire{
			Seat:       int(seatValue),
			TeamSchema: battleTeamSchema,
			TeamBase64: slot.TeamBase64,
			SHA256:     slot.SHA256,
		})
		if encErr != nil {
			return onlineOutcome{err: encErr}
		}
		if len(body) > maxBattleSetupBody {
			return onlineOutcome{err: payloadTooLargeError()}
		}
		return onlineOutcome{status: http.StatusOK, body: body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

// --- boundary reports ---

type battleBoundaryRequestWire struct {
	Boundary    *string         `json:"boundary"`
	StateSHA256 *string         `json:"state_sha256"`
	RNGCalls    *string         `json:"rng_calls"`
	Next        *jsontext.Value `json:"next"`
}

type battleBoundaryRequest struct {
	BoundaryNum int64
	Report      battleBoundaryReport
}

func cloneBoundaryReports(reports []*battleBoundaryReport) []*battleBoundaryReport {
	out := make([]*battleBoundaryReport, len(reports))
	for i, report := range reports {
		if report == nil {
			continue
		}
		copied := *report
		copied.Next = cloneBattleNext(report.Next)
		out[i] = &copied
	}
	return out
}

func (s *Server) acceptBattleBoundary(p principal, battleID string, req battleBoundaryRequest) (battleSnapshotWire, error) {
	m := s.battles
	res, err := s.resolveBattle(p, battleID)
	if err != nil {
		return battleSnapshotWire{}, err
	}
	b := res.battle
	if res.terminal {
		return battleSnapshotWire{}, battleTerminalError(*b.result)
	}
	seat := res.seat
	incoming := req.Report
	incoming.Seat = seat
	incoming.Next = cloneBattleNext(req.Report.Next)

	m.mu.Lock()
	// Immediate-previous boundary retries stay inert.
	if req.BoundaryNum != b.boundary {
		if b.prevReports != nil && req.BoundaryNum == b.prevBoundaryNo && seat < len(b.prevReports) && b.prevReports[seat] != nil {
			if battleReportsEqual(*b.prevReports[seat], incoming) {
				view := m.buildBattleSnapshotLocked(b)
				m.mu.Unlock()
				return view, nil
			}
			m.mu.Unlock()
			return battleSnapshotWire{}, submissionConflictError()
		}
		m.mu.Unlock()
		return battleSnapshotWire{}, boundaryOutOfOrderError()
	}
	if b.phase == battlePhaseSetup {
		m.mu.Unlock()
		return battleSnapshotWire{}, boundaryOutOfOrderError()
	}
	if b.phase == battlePhaseChoices {
		if b.prevReports != nil && seat < len(b.prevReports) && b.prevReports[seat] != nil {
			if battleReportsEqual(*b.prevReports[seat], incoming) {
				view := m.buildBattleSnapshotLocked(b)
				m.mu.Unlock()
				return view, nil
			}
			m.mu.Unlock()
			return battleSnapshotWire{}, submissionConflictError()
		}
		m.mu.Unlock()
		return battleSnapshotWire{}, boundaryOutOfOrderError()
	}
	if b.phase != battlePhaseBoundary {
		m.mu.Unlock()
		return battleSnapshotWire{}, boundaryOutOfOrderError()
	}
	if existing := b.boundaryReports[seat]; existing != nil {
		if battleReportsEqual(*existing, incoming) {
			view := m.buildBattleSnapshotLocked(b)
			m.mu.Unlock()
			return view, nil
		}
		m.mu.Unlock()
		return battleSnapshotWire{}, submissionConflictError()
	}
	reportCopy := incoming
	b.boundaryReports[seat] = &reportCopy
	complete := true
	for _, report := range b.boundaryReports {
		if report == nil {
			complete = false
			break
		}
	}
	if !complete {
		view := m.buildBattleSnapshotLocked(b)
		m.mu.Unlock()
		return view, nil
	}
	reports := make([]battleBoundaryReport, 0, len(b.boundaryReports))
	for _, report := range b.boundaryReports {
		copied := *report
		copied.Next = cloneBattleNext(report.Next)
		reports = append(reports, copied)
	}
	differing := differingBattleFields(reports)
	boundaryText := strconv.FormatInt(b.boundary, 10)
	if len(differing) > 0 {
		mismatch := &battleMismatch{
			Boundary:        boundaryText,
			DifferingFields: differing,
			Reports:         reports,
		}
		m.mu.Unlock()
		if termErr := s.terminateBattle(b, "desync", "desync", nil, mismatch); termErr != nil {
			m.mu.Lock()
			if b.result == nil {
				m.mu.Unlock()
				return battleSnapshotWire{}, termErr
			}
			view := m.buildBattleSnapshotLocked(b)
			m.mu.Unlock()
			return view, nil
		}
		return snapshotOf(m, b), nil
	}
	canonical := reports[0]
	if canonical.Next.Kind == "ended" {
		winner := canonical.Next.WinnerSide
		reason := canonical.Next.Reason
		m.mu.Unlock()
		if termErr := s.terminateBattle(b, "finished", reason, winner, nil); termErr != nil {
			m.mu.Lock()
			if b.result == nil {
				m.mu.Unlock()
				return battleSnapshotWire{}, termErr
			}
			view := m.buildBattleSnapshotLocked(b)
			m.mu.Unlock()
			return view, nil
		}
		return snapshotOf(m, b), nil
	}
	// Decision agreement: publish the boundary event, then advance
	// to the choices phase with the agreed descriptor frozen.
	eventPayload, encErr := encodeOnline(battleBoundaryEvent{
		SessionID:   b.sessionID,
		BattleID:    b.id,
		Boundary:    boundaryText,
		StateSHA256: canonical.StateSHA256,
		RNGCalls:    canonical.RNGCalls,
		Next:        cloneBattleNext(canonical.Next),
	})
	if encErr != nil {
		m.mu.Unlock()
		return battleSnapshotWire{}, encErr
	}
	binding := cloneBinding(b.binding)
	reservation := cloneReservation(&b.reservation)
	savedReports := cloneBoundaryReports(b.boundaryReports)
	agreed := cloneBattleNext(canonical.Next)
	entry := battleBoundaryEntry{
		Boundary:    boundaryText,
		StateSHA256: canonical.StateSHA256,
		RNGCalls:    canonical.RNGCalls,
		Next:        cloneBattleNext(canonical.Next),
	}
	m.mu.Unlock()
	if pubErr := s.publishSessionEvent(binding, reservation, "battle_boundary", eventPayload); pubErr != nil {
		s.freezeAborted(b, "session_closed")
		return battleSnapshotWire{}, pubErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if b.result != nil {
		return m.buildBattleSnapshotLocked(b), nil
	}
	b.prevReports = savedReports
	b.prevBoundaryNo = req.BoundaryNum
	b.boundaryReports = nil
	agreedCopy := agreed
	b.agreedNext = &agreedCopy
	b.phase = battlePhaseChoices
	b.pendingChoices = map[int]battleChoiceSlotWire{}
	b.appendBoundaryHistoryLocked(entry)
	b.resetPhaseDeadlineLocked(m.now())
	return m.buildBattleSnapshotLocked(b), nil
}

func (s *Server) postBattleBoundary(w http.ResponseWriter, r *http.Request, battleID string) {
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req battleBoundaryRequestWire
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Boundary == nil || req.StateSHA256 == nil || req.RNGCalls == nil || req.Next == nil {
		s.writeError(w, r, invalidRequest("boundary, state_sha256, rng_calls, and next are required"))
		return
	}
	boundaryNum, ok := parseDecimalString(*req.Boundary)
	if !ok {
		s.writeError(w, r, invalidRequest("boundary must be a canonical decimal string"))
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
	next, nextErr := parseBattleNext(*req.Next)
	if nextErr != nil {
		s.writeError(w, r, nextErr)
		return
	}
	prepared := battleBoundaryRequest{
		BoundaryNum: boundaryNum,
		Report: battleBoundaryReport{
			StateSHA256: *req.StateSHA256,
			RNGCalls:    *req.RNGCalls,
			Next:        next,
		},
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheckBattle(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		// Range validation needs the frozen seat count; it runs
		// before any mutation inside the accept path via resolve.
		res, resolveErr := s.resolveBattle(p, battleID)
		if resolveErr != nil {
			return onlineOutcome{err: resolveErr}
		}
		if res.terminal {
			return onlineOutcome{err: battleTerminalError(*res.battle.result)}
		}
		s.battles.mu.Lock()
		seats := len(res.battle.setups)
		s.battles.mu.Unlock()
		if rangeErr := validateBattleNextSlots(next, seats); rangeErr != nil {
			// A terminal battle raced the resolve above would have
			// been reported as terminal, never as invalid input.
			s.battles.mu.Lock()
			alreadyTerminal := res.battle.result != nil
			var result battleResult
			if alreadyTerminal {
				result = *res.battle.result
			}
			s.battles.mu.Unlock()
			if alreadyTerminal {
				return onlineOutcome{err: battleTerminalError(result)}
			}
			return onlineOutcome{err: rangeErr}
		}
		view, acceptErr := s.acceptBattleBoundary(p, battleID, prepared)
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

// --- choices ---

type battleChoicesRequestWire struct {
	Boundary      *string `json:"boundary"`
	BatchID       *string `json:"batch_id"`
	ChoicesBase64 *string `json:"choices_base64"`
	SHA256        *string `json:"sha256"`
}

type battleChoicesRequest struct {
	BoundaryNum   int64
	BatchID       string
	ChoicesBase64 string
	SHA256        string
}

func (s *Server) acceptBattleChoices(p principal, battleID string, req battleChoicesRequest) (battleSnapshotWire, error) {
	m := s.battles
	res, err := s.resolveBattle(p, battleID)
	if err != nil {
		return battleSnapshotWire{}, err
	}
	b := res.battle
	if res.terminal {
		return battleSnapshotWire{}, battleTerminalError(*b.result)
	}
	seat := res.seat
	slot := battleChoiceSlotWire{
		Seat:          seat,
		ChoicesBase64: req.ChoicesBase64,
		SHA256:        req.SHA256,
	}

	m.mu.Lock()
	if req.BoundaryNum != b.boundary {
		if b.prevBatch != nil && req.BoundaryNum == b.boundary-1 {
			for _, prevSlot := range b.prevBatch.Choices {
				if prevSlot.Seat == seat {
					if prevSlot.ChoicesBase64 == req.ChoicesBase64 && prevSlot.SHA256 == req.SHA256 &&
						b.prevBatch.BatchID == req.BatchID {
						view := m.buildBattleSnapshotLocked(b)
						m.mu.Unlock()
						return view, nil
					}
					m.mu.Unlock()
					return battleSnapshotWire{}, submissionConflictError()
				}
			}
		}
		m.mu.Unlock()
		return battleSnapshotWire{}, boundaryOutOfOrderError()
	}
	if b.phase != battlePhaseChoices || b.agreedNext == nil {
		m.mu.Unlock()
		return battleSnapshotWire{}, boundaryOutOfOrderError()
	}
	if req.BatchID != b.agreedNext.BatchID {
		m.mu.Unlock()
		return battleSnapshotWire{}, conflictError("batch_mismatch", "batch_id does not match the agreed descriptor")
	}
	if !slices.Contains(b.agreedNext.RequiredSlots, seat) {
		m.mu.Unlock()
		return battleSnapshotWire{}, conflictError("not_required", "this seat is not required to submit a choice")
	}
	if existing, ok := b.pendingChoices[seat]; ok {
		if existing.ChoicesBase64 == req.ChoicesBase64 && existing.SHA256 == req.SHA256 {
			view := m.buildBattleSnapshotLocked(b)
			m.mu.Unlock()
			return view, nil
		}
		m.mu.Unlock()
		return battleSnapshotWire{}, submissionConflictError()
	}
	required := slices.Clone(b.agreedNext.RequiredSlots)
	pending := make(map[int]battleChoiceSlotWire, len(b.pendingChoices)+1)
	for key, value := range b.pendingChoices {
		pending[key] = value
	}
	pending[seat] = slot
	completes := len(pending) == len(required)
	var eventPayload []byte
	var releaseEntry battleReleasedEntry
	if completes {
		choices := make([]battleChoiceSlotWire, 0, len(required))
		for _, requiredSeat := range required {
			choices = append(choices, pending[requiredSeat])
		}
		releaseEntry = battleReleasedEntry{
			Boundary: strconv.FormatInt(b.boundary, 10),
			BatchID:  req.BatchID,
			Choices:  choices,
		}
		payload, encErr := encodeOnline(battleChoicesEvent{
			SessionID: b.sessionID,
			BattleID:  b.id,
			Boundary:  releaseEntry.Boundary,
			BatchID:   req.BatchID,
			Choices:   choices,
		})
		if encErr != nil {
			m.mu.Unlock()
			return battleSnapshotWire{}, encErr
		}
		if len(payload) > maxEventBytes-1024 {
			m.mu.Unlock()
			return battleSnapshotWire{}, payloadTooLargeError()
		}
		eventPayload = payload
	}
	b.pendingChoices = pending
	if !completes {
		view := m.buildBattleSnapshotLocked(b)
		m.mu.Unlock()
		return view, nil
	}
	binding := cloneBinding(b.binding)
	reservation := cloneReservation(&b.reservation)
	m.mu.Unlock()
	if pubErr := s.publishSessionEvent(binding, reservation, "battle_choices", eventPayload); pubErr != nil {
		s.freezeAborted(b, "session_closed")
		return battleSnapshotWire{}, pubErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if b.result != nil {
		return m.buildBattleSnapshotLocked(b), nil
	}
	b.appendReleasedHistoryLocked(releaseEntry)
	entryCopy := releaseEntry
	b.prevBatch = &entryCopy
	b.pendingChoices = nil
	b.agreedNext = nil
	b.boundaryReports = make([]*battleBoundaryReport, len(b.setups))
	b.phase = battlePhaseBoundary
	b.boundary++
	b.resetPhaseDeadlineLocked(m.now())
	return m.buildBattleSnapshotLocked(b), nil
}

func (s *Server) postBattleChoices(w http.ResponseWriter, r *http.Request, battleID string) {
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req battleChoicesRequestWire
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Boundary == nil || req.BatchID == nil || req.ChoicesBase64 == nil || req.SHA256 == nil {
		s.writeError(w, r, invalidRequest("boundary, batch_id, choices_base64, and sha256 are required"))
		return
	}
	boundaryNum, ok := parseDecimalString(*req.Boundary)
	if !ok {
		s.writeError(w, r, invalidRequest("boundary must be a canonical decimal string"))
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
	prepared := battleChoicesRequest{
		BoundaryNum:   boundaryNum,
		BatchID:       *req.BatchID,
		ChoicesBase64: *req.ChoicesBase64,
		SHA256:        *req.SHA256,
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheckBattle(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		view, acceptErr := s.acceptBattleChoices(p, battleID, prepared)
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

// --- forfeit and abort ---

type emptyBattleRequestWire struct{}

type abortBattleRequestWire struct {
	Reason *string `json:"reason"`
}

func (s *Server) terminateFromHandler(p principal, battleID, status, reason string, winnerSide *int) (battleSnapshotWire, error) {
	res, err := s.resolveBattle(p, battleID)
	if err != nil {
		return battleSnapshotWire{}, err
	}
	b := res.battle
	if res.terminal {
		existing := *b.result
		if existing.Status == status && existing.Reason == reason && sameSideValue(existing.WinnerSide, winnerSide) {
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

func (s *Server) postBattleForfeit(w http.ResponseWriter, r *http.Request, battleID string) {
	rawBody, err := readRawBody(w, r, battleForfeitBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req emptyBattleRequestWire
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheckBattle(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		res, resolveErr := s.resolveBattle(p, battleID)
		if resolveErr != nil {
			return onlineOutcome{err: resolveErr}
		}
		m := s.battles
		m.mu.Lock()
		var winnerSide *int
		if res.battle.contract.Participants != nil && res.seat >= 0 && res.seat < len(res.battle.contract.Participants) {
			side := res.battle.contract.Participants[res.seat].Side
			if side != nil {
				opposite := 1 - *side
				winnerSide = &opposite
			}
		}
		m.mu.Unlock()
		if winnerSide == nil {
			return onlineOutcome{err: invalidRequest("caller seat has no battle side")}
		}
		m.mu.Lock()
		isFrontier := res.battle.contract.Kind == "frontier"
		m.mu.Unlock()
		if isFrontier {
			// A cooperative child forfeit aborts the whole
			// challenge; it never names the NPC side as winner.
			if res.terminal {
				existing := *res.battle.result
				if existing.Status == "aborted" && existing.Reason == "user_cancel" && existing.WinnerSide == nil {
					view := snapshotOf(m, res.battle)
					body, encErr := encodeOnline(view)
					if encErr != nil {
						return onlineOutcome{err: encErr}
					}
					return onlineOutcome{status: http.StatusOK, body: body}
				}
				return onlineOutcome{err: battleTerminalError(existing)}
			}
			view, termErr := s.terminateFromHandler(p, battleID, "aborted", "user_cancel", nil)
			if termErr != nil {
				return onlineOutcome{err: termErr}
			}
			body, encErr := encodeOnline(view)
			if encErr != nil {
				return onlineOutcome{err: encErr}
			}
			return onlineOutcome{status: http.StatusOK, body: body}
		}
		if res.terminal {
			existing := *res.battle.result
			if existing.Status == "forfeit" && existing.Reason == "forfeit" && sameSideValue(existing.WinnerSide, winnerSide) {
				view := snapshotOf(m, res.battle)
				body, encErr := encodeOnline(view)
				if encErr != nil {
					return onlineOutcome{err: encErr}
				}
				return onlineOutcome{status: http.StatusOK, body: body}
			}
			return onlineOutcome{err: battleTerminalError(existing)}
		}
		view, termErr := s.terminateFromHandler(p, battleID, "forfeit", "forfeit", winnerSide)
		if termErr != nil {
			return onlineOutcome{err: termErr}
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

func (s *Server) postBattleAbort(w http.ResponseWriter, r *http.Request, battleID string) {
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req abortBattleRequestWire
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Reason == nil {
		s.writeError(w, r, invalidRequest("reason is required"))
		return
	}
	switch *req.Reason {
	case "client_error", "desync", "user_cancel":
	default:
		s.writeError(w, r, invalidRequest("reason is not supported"))
		return
	}
	reason := *req.Reason
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheckBattle(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		view, termErr := s.terminateFromHandler(p, battleID, "aborted", reason, nil)
		if termErr != nil {
			return onlineOutcome{err: termErr}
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
