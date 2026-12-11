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
	}
	for _, item := range b.released {
		entry := item.entry
		entry.Choices = slices.Clone(item.entry.Choices)
		report.ReleasedChoices = append(report.ReleasedChoices, entry)
	}
	report.Truncation = battleTruncationWire{
		Boundaries:      b.boundariesTruncated,
		ReleasedChoices: b.releasedTruncated,
	}
	return report
}

// encodeBattleReport trims oldest history until the encoded
// report fits the 256 KiB bound, flagging each trimmed class.
func encodeBattleReport(report battleReportWire) ([]byte, error) {
	for {
		body, err := encodeOnline(report)
		if err != nil {
			return nil, err
		}
		if len(body) <= maxBattleSnapshot {
			return body, nil
		}
		if len(report.Boundaries) == 0 && len(report.ReleasedChoices) == 0 {
			return body, nil
		}
		boundaryBytes := 0
		for _, entry := range report.Boundaries {
			boundaryBytes += battleEntrySize(entry)
		}
		releasedBytes := 0
		for _, entry := range report.ReleasedChoices {
			releasedBytes += battleEntrySize(entry)
		}
		if len(report.Boundaries) > 0 && (len(report.ReleasedChoices) == 0 || boundaryBytes >= releasedBytes) {
			report.Boundaries = report.Boundaries[1:]
			report.Truncation.Boundaries = true
			continue
		}
		report.ReleasedChoices = report.ReleasedChoices[1:]
		report.Truncation.ReleasedChoices = true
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
		m.mu.Lock()
		m.purgeExpiredLocked(m.now())
		if term, ok := m.terminal[battleID]; ok && !participantAccount(term, p.accountID) {
			m.mu.Unlock()
			return onlineOutcome{err: battleUnknownError()}
		}
		m.mu.Unlock()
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
