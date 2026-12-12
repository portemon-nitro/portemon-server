package server

import (
	"encoding/json/jsontext"
	"net/http"
	"strconv"
)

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
	if b.result != nil {
		result := *b.result
		m.mu.Unlock()
		return battleSnapshotWire{}, battleTerminalError(result)
	}
	if rangeErr := validateBattleNextSlots(incoming.Next, len(b.setups)); rangeErr != nil {
		m.mu.Unlock()
		return battleSnapshotWire{}, rangeErr
	}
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
	savedReports := cloneBoundaryReports(b.boundaryReports)
	agreed := cloneBattleNext(canonical.Next)
	entry := battleBoundaryEntry{
		Boundary:    boundaryText,
		StateSHA256: canonical.StateSHA256,
		RNGCalls:    canonical.RNGCalls,
		Next:        cloneBattleNext(canonical.Next),
	}
	view, pubErr := s.publishBattleTransitionLocked(m, b, "battle_boundary", eventPayload, func(b *battle) {
		b.prevReports = savedReports
		b.prevBoundaryNo = req.BoundaryNum
		b.boundaryReports = nil
		agreedCopy := agreed
		b.agreedNext = &agreedCopy
		b.phase = battlePhaseChoices
		b.pendingChoices = map[int]battleChoiceSlotWire{}
		b.appendBoundaryHistoryLocked(entry)
		b.resetPhaseDeadlineLocked(m.now())
	})
	if pubErr != nil {
		return battleSnapshotWire{}, pubErr
	}
	return view, nil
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
