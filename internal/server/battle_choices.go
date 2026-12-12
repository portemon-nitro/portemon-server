package server

import (
	"net/http"
	"slices"
	"strconv"
)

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
	view, pubErr := s.publishBattleTransitionLocked(m, b, "battle_choices", eventPayload, func(b *battle) {
		b.appendReleasedHistoryLocked(releaseEntry)
		entryCopy := releaseEntry
		b.prevBatch = &entryCopy
		b.pendingChoices = nil
		b.agreedNext = nil
		b.boundaryReports = make([]*battleBoundaryReport, len(b.setups))
		b.phase = battlePhaseBoundary
		b.boundary++
		b.resetPhaseDeadlineLocked(m.now())
	})
	if pubErr != nil {
		return battleSnapshotWire{}, pubErr
	}
	return view, nil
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
		view, termErr := s.terminateFromHandler(p, battleID, "forfeit", "forfeit", nil)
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
