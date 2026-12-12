package server

import (
	"net/http"
	"slices"
)

// Bounded, disclosure-safe battle diagnostics. Reports carry only
// released choices and jointly compared boundary records; pending
// or aborted inputs and team bytes never enter the projection.

type battleReportParticipantWire struct {
	Seat        int                `json:"seat"`
	Diagnostics *battleDiagnostics `json:"diagnostics"`
}

type battleMismatchReportWire struct {
	Seat        int        `json:"seat"`
	StateSHA256 string     `json:"state_sha256"`
	RNGCalls    string     `json:"rng_calls"`
	Next        battleNext `json:"next"`
}

type battleMismatchWire struct {
	Boundary        string                     `json:"boundary"`
	DifferingFields []string                   `json:"differing_fields"`
	Reports         []battleMismatchReportWire `json:"reports"`
}

type battleTruncationWire struct {
	Boundaries      bool `json:"boundaries"`
	ReleasedChoices bool `json:"released_choices"`
}

type battleReportWire struct {
	BattleID        string                        `json:"battle_id"`
	SessionID       string                        `json:"session_id"`
	BootID          string                        `json:"boot_id"`
	Contract        sessionContract               `json:"contract"`
	Participants    []battleReportParticipantWire `json:"participants"`
	RNG             *battleRNGWire                `json:"rng"`
	Result          *battleResult                 `json:"result"`
	Mismatch        *battleMismatchWire           `json:"mismatch"`
	Boundaries      []battleBoundaryEntry         `json:"boundaries"`
	ReleasedChoices []battleReleasedEntry         `json:"released_choices"`
	Truncation      battleTruncationWire          `json:"truncation"`

	// boundarySizes and releasedSizes carry the per-entry encoded
	// sizes recorded in history at append time, aligned with
	// Boundaries and ReleasedChoices. They are not wire fields;
	// encodeBattleReport uses them to size trimming without
	// re-encoding each entry.
	boundarySizes []int
	releasedSizes []int
}

// buildBattleReportLocked projects the report for one battle. The
// caller holds the manager mutex. Live battles expose only
// submitted setup declarations; terminal battles additionally
// expose the frozen result and mismatch record.
func (m *battleManager) buildBattleReportLocked(b *battle) battleReportWire {
	report := battleReportWire{
		BattleID:        b.id,
		SessionID:       b.sessionID,
		BootID:          m.srv.bootID,
		Contract:        cloneContract(b.contract),
		Participants:    []battleReportParticipantWire{},
		Boundaries:      []battleBoundaryEntry{},
		ReleasedChoices: []battleReleasedEntry{},
	}
	if b.result != nil {
		for _, participant := range b.participants {
			wire := battleReportParticipantWire{Seat: participant.Seat}
			if participant.Diagnostics != nil {
				diag := cloneBattleDiagnostics(*participant.Diagnostics)
				wire.Diagnostics = &diag
			}
			report.Participants = append(report.Participants, wire)
		}
		result := cloneBattleResult(*b.result)
		report.Result = &result
	} else {
		for seat, slot := range b.setups {
			if slot == nil {
				continue
			}
			diag := cloneBattleDiagnostics(slot.Diagnostics)
			report.Participants = append(report.Participants, battleReportParticipantWire{
				Seat: seat, Diagnostics: &diag,
			})
		}
	}
	if b.seedReleased {
		report.RNG = &battleRNGWire{Algorithm: battleRNGAlgorithm, Seed: b.seed}
	}
	if b.mismatch != nil {
		mismatch := &battleMismatchWire{
			Boundary:        b.mismatch.Boundary,
			DifferingFields: slices.Clone(b.mismatch.DifferingFields),
			Reports:         []battleMismatchReportWire{},
		}
		for _, entry := range b.mismatch.Reports {
			mismatch.Reports = append(mismatch.Reports, battleMismatchReportWire{
				Seat:        entry.Seat,
				StateSHA256: entry.StateSHA256,
				RNGCalls:    entry.RNGCalls,
				Next:        cloneBattleNext(entry.Next),
			})
		}
		report.Mismatch = mismatch
	}
	for _, item := range b.boundaries {
		entry := item.entry
		entry.Next = cloneBattleNext(item.entry.Next)
		report.Boundaries = append(report.Boundaries, entry)
		report.boundarySizes = append(report.boundarySizes, item.size)
	}
	for _, item := range b.released {
		entry := item.entry
		entry.Choices = slices.Clone(item.entry.Choices)
		report.ReleasedChoices = append(report.ReleasedChoices, entry)
		report.releasedSizes = append(report.releasedSizes, item.size)
	}
	report.Truncation = battleTruncationWire{
		Boundaries:      b.boundariesTruncated,
		ReleasedChoices: b.releasedTruncated,
	}
	return report
}

// encodeBattleReport trims oldest history until the encoded
// report fits the 256 KiB bound, flagging each trimmed class.
//
// Per-entry sizes are those recorded in history at append time
// and carried through the projection (battleEntrySize is exactly
// len(encodeOnline(entry)), so a size is the entry's encoded
// length). The envelope (the report with both history classes
// empty) is measured once; a class holding sizes s1..sn encodes
// sum(si)-1 bytes beyond its empty array (the bracket pair stays
// and n-1 separators replace the per-entry trailing byte), and
// flipping a truncation flag from false to true saves one byte.
// Simulating the drops against that estimate makes the same
// boundary-vs-released choices, on the same remaining totals, as
// the previous encode-per-drop loop, so the dropped prefix and
// flags are identical. The trimmed report is then encoded once;
// the old loop survives only as an at-most-once fallback if the
// estimate is ever off.
func encodeBattleReport(report battleReportWire) ([]byte, error) {
	boundarySizes := report.boundarySizes
	if len(boundarySizes) != len(report.Boundaries) {
		boundarySizes = make([]int, len(report.Boundaries))
	}
	for i, entry := range report.Boundaries {
		if boundarySizes[i] <= 0 {
			boundarySizes[i] = battleEntrySize(entry)
		}
	}
	releasedSizes := report.releasedSizes
	if len(releasedSizes) != len(report.ReleasedChoices) {
		releasedSizes = make([]int, len(report.ReleasedChoices))
	}
	for i, entry := range report.ReleasedChoices {
		if releasedSizes[i] <= 0 {
			releasedSizes[i] = battleEntrySize(entry)
		}
	}
	report.boundarySizes = boundarySizes
	report.releasedSizes = releasedSizes

	envelope := report
	envelope.Boundaries = []battleBoundaryEntry{}
	envelope.ReleasedChoices = []battleReleasedEntry{}
	envelopeBody, err := encodeOnline(envelope)
	if err != nil {
		return nil, err
	}
	envelopeLen := len(envelopeBody)

	boundaryBytes := 0
	for _, size := range boundarySizes {
		boundaryBytes += size
	}
	releasedBytes := 0
	for _, size := range releasedSizes {
		releasedBytes += size
	}
	remainingBoundaries := len(report.Boundaries)
	remainingReleased := len(report.ReleasedChoices)
	dropBoundaries := 0
	dropReleased := 0
	boundariesTruncated := report.Truncation.Boundaries
	releasedTruncated := report.Truncation.ReleasedChoices
	estimatedLen := func() int {
		total := envelopeLen
		if remainingBoundaries > 0 {
			total += boundaryBytes - 1
		}
		if remainingReleased > 0 {
			total += releasedBytes - 1
		}
		if dropBoundaries > 0 && !boundariesTruncated {
			total--
		}
		if dropReleased > 0 && !releasedTruncated {
			total--
		}
		return total
	}
	for estimatedLen() > maxBattleSnapshot && (remainingBoundaries > 0 || remainingReleased > 0) {
		if remainingBoundaries > 0 && (remainingReleased == 0 || boundaryBytes >= releasedBytes) {
			boundaryBytes -= boundarySizes[dropBoundaries]
			dropBoundaries++
			remainingBoundaries--
		} else {
			releasedBytes -= releasedSizes[dropReleased]
			dropReleased++
			remainingReleased--
		}
	}
	if dropBoundaries > 0 {
		report.Boundaries = report.Boundaries[dropBoundaries:]
		report.boundarySizes = report.boundarySizes[dropBoundaries:]
		report.Truncation.Boundaries = true
	}
	if dropReleased > 0 {
		report.ReleasedChoices = report.ReleasedChoices[dropReleased:]
		report.releasedSizes = report.releasedSizes[dropReleased:]
		report.Truncation.ReleasedChoices = true
	}
	body, err := encodeOnline(report)
	if err != nil {
		return nil, err
	}
	if len(body) <= maxBattleSnapshot || (len(report.Boundaries) == 0 && len(report.ReleasedChoices) == 0) {
		return body, nil
	}
	// Fallback, entered at most once: continue the old
	// encode-per-drop loop from the trimmed report.
	for {
		if len(report.Boundaries) == 0 && len(report.ReleasedChoices) == 0 {
			return body, nil
		}
		boundaryBytes = 0
		for _, size := range report.boundarySizes {
			boundaryBytes += size
		}
		releasedBytes = 0
		for _, size := range report.releasedSizes {
			releasedBytes += size
		}
		if len(report.Boundaries) > 0 && (len(report.ReleasedChoices) == 0 || boundaryBytes >= releasedBytes) {
			report.Boundaries = report.Boundaries[1:]
			report.boundarySizes = report.boundarySizes[1:]
			report.Truncation.Boundaries = true
		} else {
			report.ReleasedChoices = report.ReleasedChoices[1:]
			report.releasedSizes = report.releasedSizes[1:]
			report.Truncation.ReleasedChoices = true
		}
		body, err = encodeOnline(report)
		if err != nil {
			return nil, err
		}
		if len(body) <= maxBattleSnapshot {
			return body, nil
		}
	}
}

func reportExpiredError() *apiError {
	return newAPIError(http.StatusNotFound, "report_expired", "battle report has expired", false)
}

func (s *Server) getBattleReport(w http.ResponseWriter, r *http.Request, battleID string) {
	// The report can be large: hold shared download admission from
	// load/encode through delivery (the gateCheckBattle bucket
	// still governs request rate inside). Authenticate before
	// taking a slot (no rate debit here; gateCheckBattle
	// revalidates under the identity gate below), so
	// unauthenticated requests cannot monopolize admission.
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
		m := s.battles
		res, resolveErr := s.resolveBattle(p, battleID)
		if resolveErr != nil {
			// A purged terminal record stays answerable for its
			// participant accounts as an expired report.
			m.mu.Lock()
			accounts, expired := m.expired[battleID]
			m.mu.Unlock()
			if expired && slices.Contains(accounts, p.accountID) {
				return onlineOutcome{err: reportExpiredError()}
			}
			return onlineOutcome{err: resolveErr}
		}
		m.mu.Lock()
		report := m.buildBattleReportLocked(res.battle)
		m.mu.Unlock()
		body, encErr := encodeBattleReport(report)
		if encErr != nil {
			return onlineOutcome{err: encErr}
		}
		return onlineOutcome{status: http.StatusOK, body: body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}
