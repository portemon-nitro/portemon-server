package server

import (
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

// battleEntrySize is the encoded size of one history entry:
// exactly len(encodeOnline(entry)) (the marshal plus its trailing
// newline), which is what an entry contributes to a report array.
func battleEntrySize(entry any) int {
	body, err := encodeOnline(entry)
	if err != nil {
		return 0
	}
	return len(body)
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

// publishBattleTransitionLocked publishes one pre-encoded battle
// transition event and then applies the site's state mutation.
// The caller must hold m.mu and must have pre-encoded payload;
// site-specific validation and rollback stay at the caller before
// this call. It clones the battle's binding and reservation,
// releases m.mu for the publish, freezes the battle aborted on a
// publish error, then relocks: if the battle terminated during
// the publish window it returns the terminal snapshot, otherwise
// mutate (which runs locked, and may be nil) is applied before
// the snapshot is built. It always returns with m.mu released.
// It must not be called without holding m.mu.
func (s *Server) publishBattleTransitionLocked(m *battleManager, b *battle, event string, payload []byte, mutate func(*battle)) (battleSnapshotWire, error) {
	binding := cloneBinding(b.binding)
	reservation := cloneReservation(&b.reservation)
	m.mu.Unlock()
	if pubErr := s.publishSessionEvent(binding, reservation, event, payload); pubErr != nil {
		s.freezeAborted(b, "session_closed")
		return battleSnapshotWire{}, pubErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if b.result != nil {
		return m.buildBattleSnapshotLocked(b), nil
	}
	if mutate != nil {
		mutate(b)
	}
	return m.buildBattleSnapshotLocked(b), nil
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
