package server

import (
	"crypto/rand"
	"net/http"
	"slices"
)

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
	if !kindIsBattleLike(binding.Contract.Kind) {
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
		view, pubErr := s.publishBattleTransitionLocked(m, b, "battle_setup", eventPayload, func(b *battle) {
			b.phase = battlePhaseBoundary
			b.boundaryReports = make([]*battleBoundaryReport, len(b.setups))
			b.resetPhaseDeadlineLocked(m.now())
		})
		if pubErr != nil {
			return battleSnapshotWire{}, pubErr
		}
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
