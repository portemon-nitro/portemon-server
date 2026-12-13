package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/store"
)

// --- terminal transitions inside a caller transaction ---

func clearTradeReservationsTx(ctx context.Context, tx *sql.Tx, t tradeRow) error {
	for _, p := range t.participants {
		if _, err := tx.ExecContext(ctx,
			`UPDATE playthroughs SET active_trade_id = NULL
			 WHERE account_id = ? AND playthrough_id = ? AND active_trade_id = ?`,
			p.accountID, p.playthroughID, t.id); err != nil {
			return err
		}
	}
	return nil
}

// abortTradeTx durably aborts a nonterminal row and clears only
// reservations naming this trade. The caller reloads for display.
func abortTradeTx(ctx context.Context, tx *sql.Tx, tradeID, reason string, now int64) error {
	t, err := loadTradeWith(ctx, tx, tradeID)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE trades SET state = 'aborted', terminal_reason = ?, terminal_at = ?, revision = revision + 1
		 WHERE id = ? AND state IN ('negotiating', 'prepared')`, reason, now, tradeID)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected != 1 {
		return conflictError("trade_conflict", "trade is no longer pending")
	}
	return clearTradeReservationsTx(ctx, tx, t)
}

// loadTradeForCaller resolves a trade and its caller seat, mapping
// absence and non-participation to the same privacy-safe 404.
func (s *Server) loadTradeForCaller(ctx context.Context, tradeID, accountID string) (tradeRow, *tradeParticipantRow, int, *apiError) {
	t, err := s.loadTrade(ctx, tradeID)
	if errors.Is(err, sql.ErrNoRows) {
		return tradeRow{}, nil, -1, tradeNotFoundError()
	}
	if err != nil {
		s.log.Error("load trade failed", slog.String("request_id", tradeRequestID(ctx)), slog.String("error", err.Error()))
		return tradeRow{}, nil, -1, unavailableError()
	}
	own, seat := t.participantByAccount(accountID)
	if own == nil {
		return tradeRow{}, nil, -1, tradeNotFoundError()
	}
	return t, own, seat, nil
}

func tradeRequestID(ctx context.Context) string {
	if id, ok := ctx.Value(requestIDKey).(string); ok {
		return id
	}
	return ""
}

// --- create ---

type createTradeRequestWire struct {
	TradeID    *string `json:"trade_id"`
	ContractID *string `json:"contract_id"`
	Revision   *string `json:"revision"`
}

// createTrade starts one durable round. An existing durable ID is
// resolved before any session lookup, so an exact retry succeeds
// even after the session (or boot) is gone.
func (s *Server) createTrade(w http.ResponseWriter, r *http.Request, sessionID string) {
	var req createTradeRequestWire
	if err := decodeRequest(w, r, 0, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.TradeID == nil || req.ContractID == nil || req.Revision == nil ||
		!canonicalUUID(*req.TradeID) || !canonicalUUID(*req.ContractID) {
		s.writeError(w, r, invalidRequest("trade_id, contract_id, and revision are required"))
		return
	}
	if _, ok := parseDecimalString(*req.Revision); !ok {
		s.writeError(w, r, invalidRequest("revision must be a canonical decimal string"))
		return
	}
	tradeID := *req.TradeID
	if r.Header.Get("Idempotency-Key") != tradeID {
		s.writeError(w, r, invalidRequest("Idempotency-Key must equal trade_id"))
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		ctx := r.Context()
		// Durable identity first: no boot receipt is consulted.
		if existing, loadErr := s.loadTrade(ctx, tradeID); loadErr == nil {
			own, _ := existing.participantByAccount(p.accountID)
			if own == nil {
				return onlineOutcome{err: tradeNotFoundError()}
			}
			if existing.contractID != *req.ContractID || existing.sessionID != sessionID {
				return onlineOutcome{err: conflictError("trade_conflict", "trade_id is bound to a different contract")}
			}
			s.projectAndNotifyTrade(existing)
			body, encErr := s.tradeSummaryBody(existing, p.accountID)
			if encErr != nil {
				return onlineOutcome{err: encErr}
			}
			return onlineOutcome{status: http.StatusOK, body: body}
		} else if !errors.Is(loadErr, sql.ErrNoRows) {
			s.log.Error("load trade for create failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", loadErr.Error()))
			return onlineOutcome{err: unavailableError()}
		}

		binding, liveErr := s.liveTradeBinding(p, sessionID)
		if liveErr != nil {
			return onlineOutcome{err: liveErr}
		}
		if binding.Contract.ID != *req.ContractID || binding.Contract.Revision != *req.Revision {
			return onlineOutcome{err: conflictError("contract_conflict", "session contract does not match")}
		}
		browse, ok := s.browseForSession(sessionID)
		if !ok {
			return onlineOutcome{err: conflictError("parties_pending", "both parties must be submitted before a round starts")}
		}
		snapshots, activeID, phaseErr := browse.frozenSnapshots()
		if phaseErr != nil {
			return onlineOutcome{err: phaseErr}
		}
		if activeID != nil {
			return onlineOutcome{err: conflictError("trade_conflict", "a round is already active in this session")}
		}
		reservation, reserveErr := s.reserveSessionOperation(p, sessionID, *req.ContractID, *req.Revision, tradeID)
		if reserveErr != nil {
			return onlineOutcome{err: reserveErr}
		}
		contractJSON, encErr := json.Marshal(binding.Contract)
		if encErr != nil {
			return onlineOutcome{err: encErr}
		}
		now := s.now().Unix()
		expiresAt := now + int64(tradeNegotiationLifetime/time.Second)
		budget := itemBudget(s.cfg.StorageBudgetItems)
		writeErr := store.Write(ctx, s.db, func(tx *sql.Tx) error {
			if err := s.checkPhysicalReserveFor(1); err != nil {
				return err
			}
			var existingCount int
			if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM trades WHERE id = ?", tradeID).Scan(&existingCount); err != nil {
				return err
			}
			if existingCount > 0 {
				return conflictError("trade_exists", "trade_id already exists")
			}
			var activeGlobal int
			if err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM trades WHERE creation_epoch = ? AND state IN ('negotiating', 'prepared')`,
				s.meta.RecoveryEpoch).Scan(&activeGlobal); err != nil {
				return err
			}
			if activeGlobal >= maxCurrentTradesGlobal {
				return quotaError("active trade limit reached")
			}
			for _, member := range binding.Members {
				var activeAccount int
				if err := tx.QueryRowContext(ctx,
					`SELECT COUNT(*) FROM trade_participants p JOIN trades t ON t.id = p.trade_id
					 WHERE p.account_id = ? AND t.creation_epoch = ? AND t.state IN ('negotiating', 'prepared')`,
					member.AccountID, s.meta.RecoveryEpoch).Scan(&activeAccount); err != nil {
					return err
				}
				if activeAccount > 0 {
					return conflictError("trade_pending", "account already has an active trade")
				}
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO trades (id, service_id, creation_epoch, session_id, contract_id, contract_json,
					revision, state, created_at, expires_at)
				 VALUES (?, ?, ?, ?, ?, ?, 0, 'negotiating', ?, ?)`,
				tradeID, s.meta.ServiceID, s.meta.RecoveryEpoch, sessionID, binding.Contract.ID,
				contractJSON, now, expiresAt); err != nil {
				return err
			}
			for seat, member := range binding.Members {
				snap := snapshots[seat]
				participantID := binding.Contract.Participants[seat].ParticipantID
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO trade_participants (trade_id, seat, account_id, device_id, playthrough_id,
						participant_id, party_revision, local_save_sha256, expected_trade_seq, confirmed)
					 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0)`,
					tradeID, seat, member.AccountID, member.DeviceID, member.PlaythroughID,
					participantID, snap.revision, snap.localSaveSHA[:], snap.tradeSeq); err != nil {
					return err
				}
				head, headErr := tradeHeadTx(ctx, tx, member.AccountID, member.PlaythroughID)
				if headErr != nil {
					return headErr
				}
				if head.activeTradeID != nil {
					return conflictError("trade_pending", "playthrough already has an active trade")
				}
				if head.tradeSeq != snap.tradeSeq {
					return tradeHistoryConflictError(head)
				}
				if err := s.requireNoGTSIndeterminateTx(ctx, tx, member.AccountID, member.PlaythroughID); err != nil {
					return err
				}
				var deleted int
				headRowErr := tx.QueryRowContext(ctx,
					"SELECT deleted FROM save_heads WHERE account_id = ? AND save_id = ?",
					member.AccountID, member.PlaythroughID).Scan(&deleted)
				if headRowErr == nil && deleted == 1 {
					return conflictError("save_deleted", "save has been deleted")
				}
				if headRowErr != nil && !errors.Is(headRowErr, sql.ErrNoRows) {
					return headRowErr
				}
				res, execErr := tx.ExecContext(ctx,
					`UPDATE playthroughs SET active_trade_id = ?
					 WHERE account_id = ? AND playthrough_id = ? AND trade_seq = ? AND active_trade_id IS NULL`,
					tradeID, member.AccountID, member.PlaythroughID, snap.tradeSeq)
				if execErr != nil {
					return execErr
				}
				affected, _ := res.RowsAffected()
				if affected != 1 {
					return conflictError("trade_pending", "playthrough already has an active trade")
				}
			}
			// A round charges both bound seats, so both accounts
			// must pass quota admission in this transaction.
			for _, member := range binding.Members {
				if err := s.checkQuotasTx(ctx, tx, member.AccountID, budget); err != nil {
					return err
				}
			}
			return nil
		})
		if writeErr != nil {
			// A definitively rejected create frees the reservation;
			// an ambiguous one retains it for outcome recovery.
			var apiErr *apiError
			if errors.As(writeErr, &apiErr) {
				if existing, loadErr := s.loadTrade(ctx, tradeID); loadErr == nil {
					if _, seat := existing.participantByAccount(p.accountID); seat >= 0 &&
						existing.contractID == *req.ContractID && existing.sessionID == sessionID {
						s.projectAndNotifyTrade(existing)
						body, encErr := s.tradeSummaryBody(existing, p.accountID)
						if encErr == nil {
							return onlineOutcome{status: http.StatusOK, body: body}
						}
					}
				}
				if releaseErr := s.releaseSessionReservation(reservation); releaseErr != nil {
					s.log.Debug("trade create reservation release skipped", slog.String("error", releaseErr.Error()))
				}
				return onlineOutcome{err: writeErr}
			}
			s.log.Error("create trade failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", writeErr.Error()))
			return onlineOutcome{err: tradeOutcomeUnknownError(tradeID)}
		}
		// Normal creation and maintenance/retry repair share the
		// one project-and-publish owner: load under the bounded
		// cleanup context, then project (binds the round and
		// publishes trade_created exactly once).
		_, body, reloadErr := s.reloadAndPublishTrade(ctx, tradeID, p.accountID)
		if reloadErr != nil {
			return onlineOutcome{err: reloadErr}
		}
		return onlineOutcome{status: http.StatusCreated, body: body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

// --- offer/confirm prologue ---

// tradeMutationPrologue is the pre-transaction state shared by
// putTradeOffer and confirmTrade: the authenticated principal,
// the caller's durable trade row and seat, any live binding,
// browse, and frozen snapshot resolved for a live mutation, and
// whether the request is an exact replay answered from durable
// state. Replay resolution stays before the live-binding lookup:
// when replayOK is set, binding, browse, and snapshot are unset
// and the caller answers the recorded decision without touching
// live session state.
type tradeMutationPrologue struct {
	p        principal
	trade    tradeRow
	own      *tradeParticipantRow
	seat     int
	binding  sessionBinding
	browse   *tradeBrowse
	snapshot *partySnapshot
	replayOK bool
}

// tradeMutationPrologue resolves the shared prologue under the
// caller's identity gate. replay reports the caller-specific
// immediate-replay predicate (offer: the exact last accepted
// offer, at any state; confirm: a terminal confirmation replay).
// The bound-device requirement is bypassed only for a terminal
// replay, so an offer replay from a replacement device requires
// exactReplay && terminal while a same-device nonterminal exact
// replay still answers from durable state; the confirm predicate
// already implies terminal. needSnapshot selects the offer-only
// browse/snapshot resolution. terminalConflict is the confirm
// variant: a terminal row that is not an exact replay conflicts
// here, before any live lookup, instead of proceeding to the
// transaction as an offer does. All in-transaction rechecks in
// the callers are untouched.
func (s *Server) tradeMutationPrologue(r *http.Request, tradeID string, replay func(tradeRow, *tradeParticipantRow) bool, needSnapshot, terminalConflict bool) (tradeMutationPrologue, *apiError, int) {
	p, gateErr, retry := s.gateCheck(r, true)
	if gateErr != nil {
		return tradeMutationPrologue{}, gateErr, retry
	}
	ctx := r.Context()
	trade, own, seat, loadAPI := s.loadTradeForCaller(ctx, tradeID, p.accountID)
	if loadAPI != nil {
		return tradeMutationPrologue{}, loadAPI, 0
	}
	if trade.effectiveState(s.meta.RecoveryEpoch) == "indeterminate" {
		return tradeMutationPrologue{}, tradeIndeterminateError(), 0
	}
	prologue := tradeMutationPrologue{p: p, trade: trade, own: own, seat: seat, replayOK: replay(trade, own)}
	// Exact terminal replay is account-authorized (a replacement
	// device after pairing/recovery may replay the accepted
	// bytes); every live mutation stays bound to the original
	// device. Indeterminate rows refuse both above.
	if p.deviceID != own.deviceID && !(prologue.replayOK && tradeIsTerminal(trade.state)) {
		return tradeMutationPrologue{}, wrongDeviceTradeError(), 0
	}
	// Replay resolution before any live-binding lookup: an exact
	// replay is durable state, not live browse state, so the
	// caller answers it before snapshot or session checks.
	if prologue.replayOK {
		return prologue, nil, 0
	}
	if terminalConflict && tradeIsTerminal(trade.state) {
		return tradeMutationPrologue{}, conflictError("trade_conflict", "trade is already decided at a different revision"), 0
	}
	binding, liveErr := s.liveTradeBinding(p, trade.sessionID)
	if liveErr != nil {
		return tradeMutationPrologue{}, liveErr, 0
	}
	if binding.CallerSeat != seat {
		return tradeMutationPrologue{}, wrongDeviceTradeError(), 0
	}
	prologue.binding = binding
	if needSnapshot {
		browse, ok := s.browseForSession(trade.sessionID)
		if !ok {
			return tradeMutationPrologue{}, conflictError("trade_conflict", "no live browse round"), 0
		}
		snapshot, snapErr := browse.visibleSnapshotCopy(seat)
		if snapErr != nil {
			var apiErr *apiError
			if errors.As(snapErr, &apiErr) {
				return tradeMutationPrologue{}, apiErr, 0
			}
			return tradeMutationPrologue{}, unavailableError(), 0
		}
		prologue.browse = browse
		prologue.snapshot = snapshot
	}
	return prologue, nil, 0
}

// --- offer ---

type tradeOfferWireIn struct {
	PartyRevision *string `json:"party_revision"`
	PartySlot     *int    `json:"party_slot"`
	SHA256        *string `json:"sha256"`
}

type tradeOfferRequestWire struct {
	ExpectedRevision *string           `json:"expected_revision"`
	Offer            *tradeOfferWireIn `json:"offer"`
}

type parsedTradeOffer struct {
	expectedRevision int64
	partyRevision    int64
	partySlot        int
	shaHex           string
	requestHash      [32]byte
}

func validateTradeOfferRequest(req tradeOfferRequestWire) (parsedTradeOffer, error) {
	var out parsedTradeOffer
	if req.ExpectedRevision == nil || req.Offer == nil || req.Offer.PartyRevision == nil ||
		req.Offer.PartySlot == nil || req.Offer.SHA256 == nil {
		return out, invalidRequest("expected_revision and a complete offer are required")
	}
	expected, ok := parseDecimalString(*req.ExpectedRevision)
	if !ok {
		return out, invalidRequest("expected_revision must be a canonical decimal string")
	}
	partyRevision, ok := parseDecimalString(*req.Offer.PartyRevision)
	if !ok {
		return out, invalidRequest("party_revision must be a canonical decimal string")
	}
	if *req.Offer.PartySlot < 0 || *req.Offer.PartySlot > 5 {
		return out, invalidRequest("party_slot must be between 0 and 5")
	}
	if !validSHA256Hex(*req.Offer.SHA256) {
		return out, invalidRequest("sha256 must be lowercase hex")
	}
	out = parsedTradeOffer{
		expectedRevision: expected,
		partyRevision:    partyRevision,
		partySlot:        *req.Offer.PartySlot,
		shaHex:           *req.Offer.SHA256,
	}
	out.requestHash = sha256.Sum256([]byte(fmt.Sprintf("offer-v1|%d|%d|%s",
		out.partyRevision, out.partySlot, out.shaHex)))
	return out, nil
}

func (s *Server) putTradeOffer(w http.ResponseWriter, r *http.Request, tradeID string) {
	if !canonicalUUID(tradeID) {
		s.writeError(w, r, tradeNotFoundError())
		return
	}
	var req tradeOfferRequestWire
	if err := decodeRequest(w, r, 0, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	parsed, parseErr := validateTradeOfferRequest(req)
	if parseErr != nil {
		s.writeError(w, r, parseErr)
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		prologue, gateErr, retry := s.tradeMutationPrologue(r, tradeID, func(trade tradeRow, own *tradeParticipantRow) bool {
			return own.offerRequestHash != nil && own.offerBaseRevision != nil &&
				slices.Equal(own.offerRequestHash, parsed.requestHash[:]) &&
				parsed.expectedRevision == *own.offerBaseRevision
		}, true, false)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		p := prologue.p
		ctx := r.Context()
		trade, own, seat, snapshot := prologue.trade, prologue.own, prologue.seat, prologue.snapshot
		// An exact replay of the last accepted offer is durable
		// state, not live browse state: answer it before any
		// snapshot or session checks so a lost response after
		// settlement or closure still replays the summary. It
		// also repairs discoverability and any lost offer/confirm
		// publication through the single project-and-publish owner.
		if prologue.replayOK {
			s.projectAndNotifyTrade(trade)
			body, encErr := s.tradeSummaryBody(trade, p.accountID)
			if encErr != nil {
				return onlineOutcome{err: encErr}
			}
			return onlineOutcome{status: http.StatusOK, body: body}
		}
		if parsed.partyRevision != own.partyRevision || parsed.partyRevision != snapshot.revision {
			return onlineOutcome{err: conflictError("trade_conflict", "party revision does not match the frozen snapshot")}
		}
		if parsed.partySlot >= len(snapshot.records) {
			return onlineOutcome{err: conflictError("trade_conflict", "party slot is outside the frozen snapshot")}
		}
		selected := snapshot.records[parsed.partySlot]
		record := selected.blob
		recordSum := sha256.Sum256(record)
		if hex.EncodeToString(recordSum[:]) != parsed.shaHex {
			return onlineOutcome{err: conflictError("trade_conflict", "offer digest does not match the frozen record")}
		}
		budget := itemBudget(s.cfg.StorageBudgetItems)
		var expiredAbort bool
		writeErr := store.Write(ctx, s.db, func(tx *sql.Tx) error {
			expiredAbort = false
			current, loadErr := loadTradeWith(ctx, tx, tradeID)
			if loadErr != nil {
				return loadErr
			}
			if current.effectiveState(s.meta.RecoveryEpoch) == "indeterminate" {
				return tradeIndeterminateError()
			}
			ownNow, _ := current.participantByAccount(p.accountID)
			if ownNow == nil {
				return tradeNotFoundError()
			}
			exactReplay := ownNow.offerRequestHash != nil && slices.Equal(ownNow.offerRequestHash, parsed.requestHash[:])
			if tradeIsTerminal(current.state) {
				if exactReplay {
					return nil
				}
				return conflictError("trade_frozen", "trade is already decided")
			}
			if exactReplay {
				// An exact replay of the last accepted offer is
				// current-state idempotent.
				return nil
			}
			if current.participants[0].confirmed || current.participants[1].confirmed {
				return conflictError("trade_frozen", "offers are frozen after confirmation")
			}
			if parsed.expectedRevision != current.revision {
				return revisionConflictError()
			}
			if s.now().Unix() > current.expiresAt {
				if abortErr := abortTradeTx(ctx, tx, tradeID, "expired", s.now().Unix()); abortErr != nil {
					return abortErr
				}
				expiredAbort = true
				return nil
			}
			ownHead, headErr := tradeHeadTx(ctx, tx, ownNow.accountID, ownNow.playthroughID)
			if headErr != nil {
				return headErr
			}
			if ownHead.activeTradeID == nil || *ownHead.activeTradeID != tradeID || ownHead.tradeSeq != ownNow.expectedTradeSeq {
				return conflictError("trade_pending", "playthrough trade head has moved")
			}
			// A newly selected record must fit the frozen
			// negotiated set: every declared requirement has to
			// be a selected active or required capability. This
			// runs after the exact-replay, state, and revision
			// guards above, so a replayed or stale offer keeps
			// its established answer and nothing is written.
			contract, contractErr := contractFromJSON(current.contractJSON)
			if contractErr != nil {
				return contractErr
			}
			for _, required := range selected.requiredCapabilities {
				state, selectedCap := contract.Capabilities[required]
				if !selectedCap || (state != "active" && state != "required") {
					return contentCapabilityIncompatibleError()
				}
			}
			requirementsJSON, encErr := json.Marshal(selected.requiredCapabilities)
			if encErr != nil {
				return encErr
			}
			if err := s.checkPhysicalReserveFor(int64(len(record)) + int64(len(requirementsJSON)) + 1); err != nil {
				return err
			}
			if _, execErr := tx.ExecContext(ctx,
				`UPDATE trade_participants
				 SET party_slot = ?, mon_schema = ?, mon_blob = ?, mon_sha256 = ?, mon_requirements_json = ?,
				     offer_request_hash = ?, offer_base_revision = ?
				 WHERE trade_id = ? AND seat = ?`,
				parsed.partySlot, snapshot.schema, record, recordSum[:], string(requirementsJSON), parsed.requestHash[:],
				parsed.expectedRevision, tradeID, seat); execErr != nil {
				return execErr
			}
			newRevision := current.revision + 1
			// Synthesize the post-update row from current plus the
			// written offer fields: no other writer can interleave
			// in this transaction, and the trades CAS below still
			// guards the revision.
			updated := current
			updated.revision = newRevision
			partySlot := parsed.partySlot
			monSchema := snapshot.schema
			offerBaseRevision := parsed.expectedRevision
			ownUpdated := &updated.participants[seat]
			ownUpdated.partySlot = &partySlot
			ownUpdated.monSchema = &monSchema
			ownUpdated.monBlob = record
			ownUpdated.monSHA = recordSum[:]
			ownUpdated.monRequirements = append([]string{}, selected.requiredCapabilities...)
			ownUpdated.offerRequestHash = parsed.requestHash[:]
			ownUpdated.offerBaseRevision = &offerBaseRevision
			state := "negotiating"
			var manifestBody []byte
			var manifestHash []byte
			if updated.participants[0].partySlot != nil && updated.participants[1].partySlot != nil {
				contract, contractErr := contractFromJSON(updated.contractJSON)
				if contractErr != nil {
					return contractErr
				}
				inputs := make([]manifestOfferInput, 2)
				for i, participant := range updated.participants {
					inputs[i] = manifestOfferInput{
						Seat:                 participant.seat,
						PartyRevision:        participant.partyRevision,
						PartySlot:            *participant.partySlot,
						MonSchema:            *participant.monSchema,
						MonBlob:              participant.monBlob,
						RequiredCapabilities: participant.monRequirements,
					}
				}
				body, hash, encErr := encodeTradeManifest(s.meta.ServiceID, updated.creationEpoch, tradeID,
					newRevision, formatUnix(updated.expiresAt), contract, inputs)
				if encErr != nil {
					return encErr
				}
				manifestBody = body
				manifestHash = hash[:]
				state = "prepared"
			}
			res, execErr := tx.ExecContext(ctx,
				`UPDATE trades SET revision = ?, state = ?, manifest = ?, manifest_sha256 = ?
				 WHERE id = ? AND revision = ? AND state IN ('negotiating', 'prepared')`,
				newRevision, state, manifestBody, manifestHash, tradeID, current.revision)
			if execErr != nil {
				return execErr
			}
			affected, _ := res.RowsAffected()
			if affected != 1 {
				return revisionConflictError()
			}
			// The first accepted offer reserves manifest bytes
			// against both seats; validate both accounts.
			for _, participant := range current.participants {
				if err := s.checkQuotasTx(ctx, tx, participant.accountID, budget); err != nil {
					return err
				}
			}
			return nil
		})
		if writeErr != nil {
			var apiErr *apiError
			if errors.As(writeErr, &apiErr) {
				return onlineOutcome{err: writeErr}
			}
			s.log.Error("put trade offer failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", writeErr.Error()))
			return onlineOutcome{err: tradeOutcomeUnknownError(tradeID)}
		}
		if expiredAbort {
			// The expiry outcome is authoritative; the reload only
			// publishes the abort, so its result is discarded.
			_, _, _ = s.reloadAndPublishTrade(ctx, tradeID, p.accountID)
			return onlineOutcome{err: conflictError("trade_expired", "trade negotiation has expired")}
		}
		// Postcommit reload under the bounded cleanup context:
		// a canceled request must not lose the publication of a
		// durable commit (an exact retry can still repair it).
		_, body, reloadErr := s.reloadAndPublishTrade(ctx, tradeID, p.accountID)
		if reloadErr != nil {
			return onlineOutcome{err: reloadErr}
		}
		return onlineOutcome{status: http.StatusOK, body: body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

func contractFromJSON(data []byte) (sessionContract, error) {
	var contract sessionContract
	if err := json.Unmarshal(data, &contract, json.RejectUnknownMembers(true)); err != nil {
		return sessionContract{}, fmt.Errorf("decode stored contract: %w", err)
	}
	return cloneContract(contract), nil
}

// --- confirm ---

type confirmTradeRequestWire struct {
	Revision       *string `json:"revision"`
	ManifestSHA256 *string `json:"manifest_sha256"`
}

func (s *Server) confirmTrade(w http.ResponseWriter, r *http.Request, tradeID string) {
	if !canonicalUUID(tradeID) {
		s.writeError(w, r, tradeNotFoundError())
		return
	}
	var req confirmTradeRequestWire
	if err := decodeRequest(w, r, 0, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Revision == nil || req.ManifestSHA256 == nil || !validSHA256Hex(*req.ManifestSHA256) {
		s.writeError(w, r, invalidRequest("revision and manifest_sha256 are required"))
		return
	}
	requestRevision, ok := parseDecimalString(*req.Revision)
	if !ok {
		s.writeError(w, r, invalidRequest("revision must be a canonical decimal string"))
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		// Confirm variant: a terminal row that is not an exact
		// replay conflicts in the prologue, before any live
		// lookup; no browse snapshot is resolved.
		prologue, gateErr, retry := s.tradeMutationPrologue(r, tradeID, func(trade tradeRow, own *tradeParticipantRow) bool {
			return tradeIsTerminal(trade.state) &&
				confirmReplayMatches(trade, requestRevision, *req.ManifestSHA256)
		}, false, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		p, trade, seat := prologue.p, prologue.trade, prologue.seat
		ctx := r.Context()
		// Exact terminal confirm replay is account-authorized
		// independently of the live session and bound device;
		// nonterminal confirmation requires the bound device.
		if prologue.replayOK {
			// Repair a projection missed after commit (stable
			// settlement deadline, one notification), then return
			// the recorded decision unchanged.
			s.projectAndNotifyTrade(trade)
			body, encErr := s.tradeSummaryBody(trade, p.accountID)
			if encErr != nil {
				return onlineOutcome{err: encErr}
			}
			return onlineOutcome{status: http.StatusOK, body: body}
		}
		now := s.now().Unix()
		expiredAbort := false
		writeErr := store.Write(ctx, s.db, func(tx *sql.Tx) error {
			expiredAbort = false
			current, loadErr := loadTradeWith(ctx, tx, tradeID)
			if loadErr != nil {
				return loadErr
			}
			if current.effectiveState(s.meta.RecoveryEpoch) == "indeterminate" {
				return tradeIndeterminateError()
			}
			ownNow, _ := current.participantByAccount(p.accountID)
			if ownNow == nil {
				return tradeNotFoundError()
			}
			currentSHA := ""
			if current.manifestSHA != nil {
				currentSHA = hex.EncodeToString(current.manifestSHA)
			}
			if tradeIsTerminal(current.state) {
				if confirmReplayMatches(current, requestRevision, *req.ManifestSHA256) {
					return nil
				}
				return conflictError("trade_conflict", "trade is already decided at a different revision")
			}
			if now > current.expiresAt {
				if abortErr := abortTradeTx(ctx, tx, tradeID, "expired", now); abortErr != nil {
					return abortErr
				}
				expiredAbort = true
				return nil
			}
			if current.state != "prepared" || current.manifestSHA == nil {
				return conflictError("trade_conflict", "trade is not prepared")
			}
			if requestRevision != current.revision || *req.ManifestSHA256 != currentSHA {
				return conflictError("trade_conflict", "confirmation does not bind the current manifest revision")
			}
			head, headErr := tradeHeadTx(ctx, tx, ownNow.accountID, ownNow.playthroughID)
			if headErr != nil {
				return headErr
			}
			if head.activeTradeID == nil || *head.activeTradeID != tradeID || head.tradeSeq != ownNow.expectedTradeSeq {
				return conflictError("trade_pending", "playthrough trade head has moved")
			}
			if ownNow.confirmed {
				return nil
			}
			if _, execErr := tx.ExecContext(ctx,
				"UPDATE trade_participants SET confirmed = 1 WHERE trade_id = ? AND seat = ?",
				tradeID, seat); execErr != nil {
				return execErr
			}
			other := current.participants[1-seat]
			if !other.confirmed {
				return nil
			}
			// Second confirmation: the atomic terminal commit.
			for _, participant := range current.participants {
				resulting := participant.expectedTradeSeq + 1
				res, execErr := tx.ExecContext(ctx,
					`UPDATE playthroughs SET trade_seq = ?, active_trade_id = NULL
					 WHERE account_id = ? AND playthrough_id = ? AND trade_seq = ? AND active_trade_id = ?`,
					resulting, participant.accountID, participant.playthroughID,
					participant.expectedTradeSeq, tradeID)
				if execErr != nil {
					return execErr
				}
				affected, _ := res.RowsAffected()
				if affected != 1 {
					return conflictError("trade_pending", "playthrough trade head has moved")
				}
				if _, execErr := tx.ExecContext(ctx,
					"UPDATE trade_participants SET resulting_trade_seq = ? WHERE trade_id = ? AND seat = ?",
					resulting, tradeID, participant.seat); execErr != nil {
					return execErr
				}
			}
			res, execErr := tx.ExecContext(ctx,
				`UPDATE trades SET state = 'committed', terminal_reason = 'confirmed', terminal_at = ?,
					revision = revision + 1
				 WHERE id = ? AND revision = ? AND state = 'prepared'`,
				now, tradeID, current.revision)
			if execErr != nil {
				return execErr
			}
			affected, _ := res.RowsAffected()
			if affected != 1 {
				return conflictError("trade_conflict", "trade revision has moved")
			}
			return nil
		})
		if writeErr != nil {
			var apiErr *apiError
			if errors.As(writeErr, &apiErr) {
				return onlineOutcome{err: writeErr}
			}
			s.log.Error("confirm trade failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", writeErr.Error()))
			return onlineOutcome{err: tradeOutcomeUnknownError(tradeID)}
		}
		if expiredAbort {
			// The expiry outcome is authoritative; the reload only
			// publishes the abort, so its result is discarded.
			_, _, _ = s.reloadAndPublishTrade(ctx, tradeID, p.accountID)
			return onlineOutcome{err: conflictError("trade_expired", "trade negotiation has expired")}
		}
		// The single project-and-publish owner announces a first
		// confirmation or the terminal decision exactly once;
		// retries neither re-notify nor move the deadline.
		_, body, reloadErr := s.reloadAndPublishTrade(ctx, tradeID, p.accountID)
		if reloadErr != nil {
			return onlineOutcome{err: reloadErr}
		}
		return onlineOutcome{status: http.StatusOK, body: body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

// --- abort ---

type abortTradeRequestWire struct {
	Reason *string `json:"reason"`
}

func (s *Server) abortTrade(w http.ResponseWriter, r *http.Request, tradeID string) {
	if !canonicalUUID(tradeID) {
		s.writeError(w, r, tradeNotFoundError())
		return
	}
	var req abortTradeRequestWire
	if err := decodeRequest(w, r, 0, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Reason == nil || *req.Reason != "user_cancel" {
		s.writeError(w, r, invalidRequest("reason must be user_cancel"))
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		return s.abortTradeOutcome(r, p, tradeID)
	}()
	unlock()
	s.finishOnline(w, r, out)
}

// abortTradeOutcome performs the participant abort; the caller owns
// the identity gate and the HTTP envelope.
func (s *Server) abortTradeOutcome(r *http.Request, p principal, tradeID string) onlineOutcome {
	ctx := r.Context()
	trade, _, _, loadAPI := s.loadTradeForCaller(ctx, tradeID, p.accountID)
	if loadAPI != nil {
		return onlineOutcome{err: loadAPI}
	}
	if trade.effectiveState(s.meta.RecoveryEpoch) == "indeterminate" {
		return onlineOutcome{err: tradeIndeterminateError()}
	}
	if tradeIsTerminal(trade.state) {
		s.projectAndNotifyTrade(trade)
		body, encErr := s.tradeSummaryBody(trade, p.accountID)
		if encErr != nil {
			return onlineOutcome{err: encErr}
		}
		return onlineOutcome{status: http.StatusOK, body: body}
	}
	now := s.now().Unix()
	writeErr := store.Write(ctx, s.db, func(tx *sql.Tx) error {
		return abortTradeTx(ctx, tx, tradeID, "user_cancel", now)
	})
	if writeErr != nil {
		var apiErr *apiError
		if errors.As(writeErr, &apiErr) {
			return onlineOutcome{err: writeErr}
		}
		s.log.Error("abort trade failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", writeErr.Error()))
		return onlineOutcome{err: tradeOutcomeUnknownError(tradeID)}
	}
	_, body, reloadErr := s.reloadAndPublishTrade(ctx, tradeID, p.accountID)
	if reloadErr != nil {
		return onlineOutcome{err: reloadErr}
	}
	return onlineOutcome{status: http.StatusOK, body: body}
}

// --- outcome reads ---

func (s *Server) readTradeOutcome(w http.ResponseWriter, r *http.Request, tradeID string) {
	if !canonicalUUID(tradeID) {
		s.writeError(w, r, tradeNotFoundError())
		return
	}
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	// Outcome reads are recovery-critical but not free: they charge
	// the ordinary authenticated read bucket and hold shared
	// download admission from load through delivery, so a burst of
	// outcome polls cannot starve live traffic. Durable outcomes
	// stay queryable after the retry interval.
	if !s.normalAllowed(w, r, p) {
		return
	}
	if !s.acquireDownloadSlot(w, r) {
		return
	}
	defer s.releaseDownloadSlot()
	trade, _, _, loadAPI := s.loadTradeForCaller(r.Context(), tradeID, p.accountID)
	if loadAPI != nil {
		s.writeError(w, r, loadAPI)
		return
	}
	s.writeJSON(w, r, http.StatusOK, buildTradeSummary(trade, p.accountID, s.meta.RecoveryEpoch))
}

// --- application acknowledgement ---

type appliedTradeRequestWire struct {
	ManifestSHA256           *string `json:"manifest_sha256"`
	TradeSeq                 *string `json:"trade_seq"`
	ResultingLocalSaveSHA256 *string `json:"resulting_local_save_sha256"`
}

type appliedTradeReceiptWire struct {
	TradeID                  string `json:"trade_id"`
	ManifestSHA256           string `json:"manifest_sha256"`
	TradeSeq                 string `json:"trade_seq"`
	ResultingLocalSaveSHA256 string `json:"resulting_local_save_sha256"`
	AppliedAt                string `json:"applied_at"`
}

func (s *Server) acknowledgeTradeApplication(w http.ResponseWriter, r *http.Request, tradeID string) {
	if !canonicalUUID(tradeID) {
		s.writeError(w, r, tradeNotFoundError())
		return
	}
	var req appliedTradeRequestWire
	if err := decodeRequest(w, r, 0, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.ManifestSHA256 == nil || req.TradeSeq == nil || req.ResultingLocalSaveSHA256 == nil ||
		!validSHA256Hex(*req.ManifestSHA256) || !validSHA256Hex(*req.ResultingLocalSaveSHA256) {
		s.writeError(w, r, invalidRequest("manifest_sha256, trade_seq, and resulting_local_save_sha256 are required"))
		return
	}
	resultingSeq, ok := parseDecimalString(*req.TradeSeq)
	if !ok {
		s.writeError(w, r, invalidRequest("trade_seq must be a canonical decimal string"))
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		ctx := r.Context()
		resultingDigest, _ := hex.DecodeString(*req.ResultingLocalSaveSHA256)
		var receipt appliedTradeReceiptWire
		writeErr := store.Write(ctx, s.db, func(tx *sql.Tx) error {
			current, loadErr := loadTradeWith(ctx, tx, tradeID)
			if loadErr != nil {
				if errors.Is(loadErr, sql.ErrNoRows) {
					return tradeNotFoundError()
				}
				return loadErr
			}
			own, _ := current.participantByAccount(p.accountID)
			if own == nil {
				return tradeNotFoundError()
			}
			if current.state != "committed" || current.manifestSHA == nil {
				return conflictError("trade_conflict", "trade is not a committed trade")
			}
			if hex.EncodeToString(current.manifestSHA) != *req.ManifestSHA256 {
				return conflictError("trade_conflict", "manifest digest does not match the committed trade")
			}
			if own.resultingTradeSeq == nil || *own.resultingTradeSeq != resultingSeq {
				return conflictError("trade_conflict", "trade_seq does not match the committed resulting sequence")
			}
			now := s.now().Unix()
			if own.appliedAt != nil {
				if slices.Equal(own.appliedSaveSHA, resultingDigest) {
					receipt = appliedTradeReceiptWire{
						TradeID: tradeID, ManifestSHA256: *req.ManifestSHA256,
						TradeSeq:                 strconv.FormatInt(resultingSeq, 10),
						ResultingLocalSaveSHA256: *req.ResultingLocalSaveSHA256,
						AppliedAt:                formatUnix(*own.appliedAt),
					}
					return nil
				}
				return conflictError("trade_conflict", "application already acknowledged with a different save")
			}
			res, execErr := tx.ExecContext(ctx,
				`UPDATE trade_participants SET applied_at = ?, applied_save_sha256 = ?
				 WHERE trade_id = ? AND account_id = ? AND applied_at IS NULL`,
				now, resultingDigest, tradeID, p.accountID)
			if execErr != nil {
				return execErr
			}
			affected, _ := res.RowsAffected()
			if affected != 1 {
				return conflictError("trade_conflict", "application acknowledgement conflict")
			}
			receipt = appliedTradeReceiptWire{
				TradeID: tradeID, ManifestSHA256: *req.ManifestSHA256,
				TradeSeq:                 strconv.FormatInt(resultingSeq, 10),
				ResultingLocalSaveSHA256: *req.ResultingLocalSaveSHA256,
				AppliedAt:                formatUnix(now),
			}
			return nil
		})
		if writeErr != nil {
			var apiErr *apiError
			if errors.As(writeErr, &apiErr) {
				return onlineOutcome{err: writeErr}
			}
			s.log.Error("acknowledge trade application failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", writeErr.Error()))
			return onlineOutcome{err: tradeOutcomeUnknownError(tradeID)}
		}
		body, encErr := encodeReply(receipt)
		if encErr != nil {
			return onlineOutcome{err: encErr}
		}
		return onlineOutcome{status: http.StatusOK, body: body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}
