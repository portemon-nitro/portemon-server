package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
)

func (s *Server) createGTSListing(w http.ResponseWriter, r *http.Request) {
	p, rawBody, releaseUpload, ok := s.gtsMutationPreamble(w, r, gtsOperationBodyLimit)
	if !ok {
		return
	}
	defer releaseUpload()
	var req gtsDepositRequest
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	common, err := validateGTSCommon(req.gtsCommonRequest)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if r.Header.Get("Idempotency-Key") != common.operationID {
		s.writeError(w, r, invalidRequest("Idempotency-Key must equal operation_id"))
		return
	}
	if req.ListingID == nil || !canonicalUUID(*req.ListingID) {
		s.writeError(w, r, invalidRequest("listing_id must be a canonical UUID"))
		return
	}
	if req.GameID == nil || !supportedGames[*req.GameID] {
		s.writeError(w, r, invalidRequest("game_id is not supported"))
		return
	}
	// The GTS profile is the shared public trainer profile
	// (profile.go): same wire shape, same validation, same
	// region-requires-country rule as Terminal and Tower. The
	// report reference is filled from the moderation row below.
	profile, err := validatePublicTrainerProfileInput(req.Profile)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if profile.GameID != *req.GameID {
		s.writeError(w, r, invalidRequest("profile game_id must match game_id"))
		return
	}
	mon, rawMon, previewJSON, monDigest, err := validateGTSMonFull(req.Mon)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	wanted, err := validateGTSWanted(req.Wanted)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	supported, err := validateCapabilitySet(req.SupportedCapabilities, maxCapabilities)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	requestSum := sha256.Sum256(rawBody)
	requestHash := requestSum[:]
	listingID := *req.ListingID
	budget := itemBudget(s.cfg.StorageBudgetItems)
	s.runGTSMutation(w, r, p, func(ctx context.Context, tx *sql.Tx) (int, []byte, error) {
		existing, found, loadErr := loadGTSOperationTx(ctx, tx, common.operationID)
		if loadErr != nil {
			return 0, nil, loadErr
		}
		if status, body, handled, handledErr := gtsExistingOutcome(existing, found, p, requestHash, gtsKindDeposit, &listingID, common.playthroughID); handled {
			return status, body, handledErr
		}
		if common.creationEpoch != s.meta.RecoveryEpoch {
			return 0, nil, gtsUnknownError()
		}
		if status, body, handled, guardErr := s.gtsGenerationGuard(ctx, tx, p.accountID, common, requestHash); handled {
			return status, body, guardErr
		}
		// A new deposit snapshots the seller's accepted set: the
		// outgoing record's requirements and any non-base wanted
		// namespace must both be inside it, before any listing or
		// head mutation. Exact replays returned above never
		// re-check the current set.
		if !capabilitiesContain(supported, mon.RequiredCapabilities) {
			return 0, nil, contentCapabilityIncompatibleError()
		}
		if wanted.Species.Namespace != "gen4" && !slices.Contains(supported, wanted.Species.Namespace) {
			return 0, nil, contentCapabilityIncompatibleError()
		}
		if err := requireSaveNotDeletedTx(ctx, tx, p.accountID, common.playthroughID); err != nil {
			return 0, nil, err
		}
		if err := s.requireNoGTSIndeterminateTx(ctx, tx, p.accountID, common.playthroughID); err != nil {
			return 0, nil, err
		}
		if _, err := s.gtsHeadForMutationTx(ctx, tx, p.accountID, common.playthroughID, common.expectedSeq); err != nil {
			return 0, nil, err
		}
		var outstandingState, outstandingEpoch string
		outErr := tx.QueryRowContext(ctx,
			`SELECT state, creation_epoch FROM gts_listings
			 WHERE owner_account_id = ? AND owner_playthrough_id = ? AND state IN ('open', 'fulfilled') LIMIT 1`,
			p.accountID, common.playthroughID).Scan(&outstandingState, &outstandingEpoch)
		if outErr == nil {
			if outstandingEpoch != s.meta.RecoveryEpoch {
				return 0, nil, gtsIndeterminateError()
			}
			return 0, nil, conflictError("gts_deposit_exists", "an outstanding listing already exists for this playthrough")
		} else if !errors.Is(outErr, sql.ErrNoRows) {
			return 0, nil, outErr
		}
		var collisions int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM gts_listings WHERE id = ?", listingID).Scan(&collisions); err != nil {
			return 0, nil, err
		}
		if collisions > 0 {
			return 0, nil, gtsListingChangedError()
		}
		// The deposit row plus its listing's reserved completion
		// row must both fit under the operation cap.
		if err := s.gtsOperationSlotAvailableTx(ctx, tx, p.accountID, 2); err != nil {
			return 0, nil, err
		}
		outstanding, err := s.gtsOutstandingCountTx(ctx, tx, p.accountID)
		if err != nil {
			return 0, nil, err
		}
		if outstanding >= gtsMaxOutstandingListingsPerAcct {
			return 0, nil, quotaError("outstanding listing limit reached")
		}
		moderation, err := loadModerationTx(ctx, tx, p.accountID)
		if err != nil {
			return 0, nil, err
		}
		offeredRequirementsJSON, capsErr := canonicalCapabilityJSON(mon.RequiredCapabilities)
		if capsErr != nil {
			return 0, nil, capsErr
		}
		sellerCapabilitiesJSON, capsErr := canonicalCapabilityJSON(supported)
		if capsErr != nil {
			return 0, nil, capsErr
		}
		growth := metadataGrowthHeadroom + int64(len(previewJSON)) + int64(len(offeredRequirementsJSON)) + int64(len(sellerCapabilitiesJSON)) + 1
		if err := s.checkPhysicalReserveFor(growth); err != nil {
			return 0, nil, err
		}
		now := s.now().Unix()
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO gts_listings (id, owner_account_id, owner_playthrough_id, creation_epoch, game_id, state,
				offered_blob, offered_sha256, offered_preview_json, offered_species, offered_gender, offered_level,
				wanted_species, wanted_gender, wanted_min_level, wanted_max_level,
				trainer_name, avatar_id, language, country, region, report_ref, created_at,
				offered_requirements_json, seller_capabilities_json)
			 VALUES (?, ?, ?, ?, ?, 'open', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			listingID, p.accountID, common.playthroughID, s.meta.RecoveryEpoch, *req.GameID,
			rawMon, monDigest, string(previewJSON), mon.Preview.Species.key(), mon.Preview.Gender, mon.Preview.Level,
			wanted.Species.key(), wanted.Gender, wanted.MinLevel, wanted.MaxLevel,
			profile.TrainerName, profile.AvatarID, profile.Language, profile.Country, profile.Region,
			moderation.reportRef, now, offeredRequirementsJSON, sellerCapabilitiesJSON); err != nil {
			// The partial unique index is the backstop for the
			// outstanding-listing check above.
			if strings.Contains(err.Error(), "gts_listings_one_outstanding") {
				return 0, nil, conflictError("gts_deposit_exists", "an outstanding listing already exists for this playthrough")
			}
			return 0, nil, err
		}
		if err := advanceGTSHeadTx(ctx, tx, p.accountID, common.playthroughID, common.expectedSeq); err != nil {
			return 0, nil, err
		}
		decision, err := s.commitGTSOperationTx(ctx, tx, p.accountID, common, requestHash, gtsKindDeposit, listingID, &mon, nil, now)
		if err != nil {
			return 0, nil, err
		}
		if err := s.checkQuotasTx(ctx, tx, p.accountID, budget); err != nil {
			return 0, nil, err
		}
		// The quota check above charges this listing and its
		// deposit operation as items (see gtsItemCountsTx).
		return http.StatusCreated, decision, nil
	})
}

func gtsMonSatisfies(wanted gtsWantedWire, preview gtsPreviewWire) bool {
	if preview.Species.key() != wanted.Species.key() {
		return false
	}
	if wanted.Gender != "any" && preview.Gender != wanted.Gender {
		return false
	}
	return preview.Level >= wanted.MinLevel && preview.Level <= wanted.MaxLevel
}

func (s *Server) exchangeGTSListing(w http.ResponseWriter, r *http.Request, listingID string) {
	if !canonicalUUID(listingID) {
		s.writeError(w, r, notFoundError())
		return
	}
	p, rawBody, releaseUpload, ok := s.gtsMutationPreamble(w, r, gtsOperationBodyLimit)
	if !ok {
		return
	}
	defer releaseUpload()
	var req gtsExchangeRequest
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	common, err := validateGTSCommon(req.gtsCommonRequest)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if r.Header.Get("Idempotency-Key") != common.operationID {
		s.writeError(w, r, invalidRequest("Idempotency-Key must equal operation_id"))
		return
	}
	mon, rawMon, previewJSON, monDigest, err := validateGTSMonFull(req.Mon)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	supported, err := validateCapabilitySet(req.SupportedCapabilities, maxCapabilities)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.OfferedSHA256 == nil || !validSHA256Hex(*req.OfferedSHA256) {
		s.writeError(w, r, invalidRequest("offered_sha256 must be lowercase hex"))
		return
	}
	requestSum := sha256.Sum256(rawBody)
	requestHash := requestSum[:]
	budget := itemBudget(s.cfg.StorageBudgetItems)
	s.runGTSMutation(w, r, p, func(ctx context.Context, tx *sql.Tx) (int, []byte, error) {
		existing, found, loadErr := loadGTSOperationTx(ctx, tx, common.operationID)
		if loadErr != nil {
			return 0, nil, loadErr
		}
		if status, body, handled, handledErr := gtsExistingOutcome(existing, found, p, requestHash, gtsKindExchange, &listingID, common.playthroughID); handled {
			return status, body, handledErr
		}
		if common.creationEpoch != s.meta.RecoveryEpoch {
			return 0, nil, gtsUnknownError()
		}
		if status, body, handled, guardErr := s.gtsGenerationGuard(ctx, tx, p.accountID, common, requestHash); handled {
			return status, body, guardErr
		}
		listing, err := loadGTSListingTx(ctx, tx, listingID)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil, notFoundError()
		}
		if err != nil {
			return 0, nil, err
		}
		if listing.ownerAccountID == p.accountID {
			return 0, nil, gtsListingChangedError()
		}
		var bannedAt sql.NullInt64
		modErr := tx.QueryRowContext(ctx,
			"SELECT banned_at FROM account_moderation WHERE account_id = ?", listing.ownerAccountID).Scan(&bannedAt)
		if errors.Is(modErr, sql.ErrNoRows) || (modErr == nil && bannedAt.Valid) {
			return 0, nil, notFoundError()
		}
		if modErr != nil {
			return 0, nil, modErr
		}
		if listing.state != gtsStateOpen {
			return 0, nil, gtsListingChangedError()
		}
		if listing.creationEpoch != s.meta.RecoveryEpoch {
			return 0, nil, gtsIndeterminateError()
		}
		if hex.EncodeToString(listing.offeredSHA) != *req.OfferedSHA256 {
			return 0, nil, gtsListingChangedError()
		}
		wantedRef, wantedErr := listing.wanted()
		if wantedErr != nil {
			return 0, nil, wantedErr
		}
		if !gtsMonSatisfies(wantedRef, mon.Preview) {
			return 0, nil, gtsMismatchError()
		}
		if err := requireSaveNotDeletedTx(ctx, tx, p.accountID, common.playthroughID); err != nil {
			return 0, nil, err
		}
		if err := s.requireNoGTSIndeterminateTx(ctx, tx, p.accountID, common.playthroughID); err != nil {
			return 0, nil, err
		}
		if _, err := s.gtsHeadForMutationTx(ctx, tx, p.accountID, common.playthroughID, common.expectedSeq); err != nil {
			return 0, nil, err
		}
		if err := s.gtsOperationSlotAvailableTx(ctx, tx, p.accountID, 1); err != nil {
			return 0, nil, err
		}
		offeredMon, err := listing.offeredMon()
		if err != nil {
			return 0, nil, err
		}
		// Reciprocal admission, still before any ownership
		// write: the buyer's own record must fit the buyer's
		// advertised set, the offered record must fit it too,
		// and the incoming record must fit the seller's
		// immutable accepted set snapshot. Exact replays
		// returned above never re-check any of these.
		sellerCaps, capsErr := listing.sellerCapabilities()
		if capsErr != nil {
			return 0, nil, capsErr
		}
		if !capabilitiesContain(supported, mon.RequiredCapabilities) ||
			!capabilitiesContain(supported, offeredMon.RequiredCapabilities) ||
			!capabilitiesContain(sellerCaps, mon.RequiredCapabilities) {
			return 0, nil, contentCapabilityIncompatibleError()
		}
		incomingRequirementsJSON, capsErr := canonicalCapabilityJSON(mon.RequiredCapabilities)
		if capsErr != nil {
			return 0, nil, capsErr
		}
		now := s.now().Unix()
		growth := metadataGrowthHeadroom + int64(len(previewJSON)) + int64(len(incomingRequirementsJSON)) + int64(len(listing.offeredRequirementsJSON)) + int64(len(listing.sellerCapabilitiesJSON)) + 1
		if err := s.checkPhysicalReserveFor(growth); err != nil {
			return 0, nil, err
		}
		// The operation and listing transition are one atomic
		// conditional step: exactly one racer moves the listing
		// out of open, and the loser's transaction rolls back.
		decision, err := s.commitGTSOperationTx(ctx, tx, p.accountID, common, requestHash, gtsKindExchange, listingID, &mon, &offeredMon, now)
		if err != nil {
			return 0, nil, err
		}
		res, err := tx.ExecContext(ctx,
			`UPDATE gts_listings SET state = 'fulfilled', fulfilled_at = ?,
				buyer_account_id = ?, buyer_playthrough_id = ?, buyer_operation_id = ?,
				incoming_blob = ?, incoming_sha256 = ?, incoming_preview_json = ?, incoming_requirements_json = ?
			 WHERE id = ? AND state = 'open' AND creation_epoch = ?`,
			now, p.accountID, common.playthroughID, common.operationID,
			rawMon, monDigest, string(previewJSON), incomingRequirementsJSON, listingID, s.meta.RecoveryEpoch)
		if err != nil {
			return 0, nil, err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return 0, nil, err
		}
		if affected != 1 {
			return 0, nil, gtsListingChangedError()
		}
		if err := advanceGTSHeadTx(ctx, tx, p.accountID, common.playthroughID, common.expectedSeq); err != nil {
			return 0, nil, err
		}
		if err := s.checkQuotasTx(ctx, tx, p.accountID, budget); err != nil {
			return 0, nil, err
		}
		return http.StatusCreated, decision, nil
	})
}

// gtsTerminalOperation is the shared owner-side settlement for
// withdrawal (open) and claim (fulfilled).
func (s *Server) gtsTerminalOperation(w http.ResponseWriter, r *http.Request, listingID, kind string) {
	if !canonicalUUID(listingID) {
		s.writeError(w, r, notFoundError())
		return
	}
	p, rawBody, releaseUpload, ok := s.gtsMutationPreamble(w, r, gtsOperationBodyLimit)
	if !ok {
		return
	}
	defer releaseUpload()
	var req gtsCommonRequest
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	common, err := validateGTSCommon(req)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if r.Header.Get("Idempotency-Key") != common.operationID {
		s.writeError(w, r, invalidRequest("Idempotency-Key must equal operation_id"))
		return
	}
	requestSum := sha256.Sum256(rawBody)
	requestHash := requestSum[:]
	s.runGTSMutation(w, r, p, func(ctx context.Context, tx *sql.Tx) (int, []byte, error) {
		existing, found, loadErr := loadGTSOperationTx(ctx, tx, common.operationID)
		if loadErr != nil {
			return 0, nil, loadErr
		}
		if status, body, handled, handledErr := gtsExistingOutcome(existing, found, p, requestHash, kind, &listingID, common.playthroughID); handled {
			return status, body, handledErr
		}
		if common.creationEpoch != s.meta.RecoveryEpoch {
			return 0, nil, gtsUnknownError()
		}
		if status, body, handled, guardErr := s.gtsGenerationGuard(ctx, tx, p.accountID, common, requestHash); handled {
			return status, body, guardErr
		}
		listing, err := loadGTSListingTx(ctx, tx, listingID)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil, notFoundError()
		}
		if err != nil {
			return 0, nil, err
		}
		if listing.ownerAccountID != p.accountID || listing.ownerPlaythroughID != common.playthroughID {
			return 0, nil, notFoundError()
		}
		wantState := gtsStateOpen
		if kind == gtsKindClaim {
			wantState = gtsStateFulfilled
		}
		if listing.state != wantState {
			return 0, nil, gtsListingChangedError()
		}
		if listing.creationEpoch != s.meta.RecoveryEpoch {
			return 0, nil, gtsIndeterminateError()
		}
		if err := s.requireNoGTSIndeterminateTx(ctx, tx, p.accountID, common.playthroughID); err != nil {
			return 0, nil, err
		}
		if _, err := s.gtsHeadForMutationTx(ctx, tx, p.accountID, common.playthroughID, common.expectedSeq); err != nil {
			return 0, nil, err
		}
		var incoming *gtsMonWire
		var outgoing *gtsMonWire
		if kind == gtsKindWithdraw {
			mon, err := listing.offeredMon()
			if err != nil {
				return 0, nil, err
			}
			incoming = &mon
		} else {
			mon, err := listing.incomingMon()
			if err != nil {
				return 0, nil, err
			}
			incoming = mon
		}
		now := s.now().Unix()
		decision, err := s.commitGTSOperationTx(ctx, tx, p.accountID, common, requestHash, kind, listingID, outgoing, incoming, now)
		if err != nil {
			return 0, nil, err
		}
		var res sql.Result
		if kind == gtsKindWithdraw {
			res, err = tx.ExecContext(ctx,
				`UPDATE gts_listings SET state = 'withdrawn', withdrawn_at = ?
				 WHERE id = ? AND state = 'open' AND creation_epoch = ?`, now, listingID, s.meta.RecoveryEpoch)
		} else {
			res, err = tx.ExecContext(ctx,
				`UPDATE gts_listings SET state = 'claimed', claimed_at = ?
				 WHERE id = ? AND state = 'fulfilled' AND creation_epoch = ?`, now, listingID, s.meta.RecoveryEpoch)
		}
		if err != nil {
			return 0, nil, err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return 0, nil, err
		}
		if affected != 1 {
			return 0, nil, gtsListingChangedError()
		}
		if err := advanceGTSHeadTx(ctx, tx, p.accountID, common.playthroughID, common.expectedSeq); err != nil {
			return 0, nil, err
		}
		// Terminal completion was reserved at deposit time: no
		// discretionary quota or reserve gate applies here.
		return http.StatusCreated, decision, nil
	})
}

// parseGTSOriginalCommon extracts the common operation fields
// from exact original request bytes for cancel verification.
// Members beyond the common shape (mon payloads, listing ids)
// are ignored here: the SHA-256 over the exact bytes, verified
// by the caller, binds them, and the mutation handlers' strict
// decoders remain the shape authority for execution.
func parseGTSOriginalCommon(raw []byte) (validatedGTSOperation, error) {
	var common gtsCommonRequest
	if err := json.Unmarshal(raw, &common); err != nil {
		return validatedGTSOperation{}, invalidRequest("original request is malformed")
	}
	return validateGTSCommon(common)
}

func (s *Server) cancelGTSOperation(w http.ResponseWriter, r *http.Request, operationID string) {
	if !canonicalUUID(operationID) {
		s.writeError(w, r, notFoundError())
		return
	}
	// The envelope carries the exact original request in
	// base64, so its bound derives from the operation limit
	// (gtsCancelBodyLimit), not the plain operation limit;
	// the inner original keeps the operation limit unchanged.
	p, rawBody, releaseUpload, ok := s.gtsMutationPreamble(w, r, gtsCancelBodyLimit)
	if !ok {
		return
	}
	defer releaseUpload()
	var req gtsCancelRequest
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.CreationEpoch == nil || req.PlaythroughID == nil || req.RequestSHA256 == nil ||
		req.OriginalRequestBase64 == nil ||
		!canonicalUUID(*req.CreationEpoch) || !canonicalUUID(*req.PlaythroughID) || !validSHA256Hex(*req.RequestSHA256) {
		s.writeError(w, r, invalidRequest("creation_epoch, playthrough_id, request_sha256, and original_request_base64 are required"))
		return
	}
	originalRaw, apiErr := decodeCanonicalBase64(*req.OriginalRequestBase64, gtsOperationBodyLimit)
	if apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	if len(originalRaw) == 0 {
		s.writeError(w, r, invalidRequest("original_request_base64 must not decode to empty bytes"))
		return
	}
	originalSum := sha256.Sum256(originalRaw)
	if hex.EncodeToString(originalSum[:]) != *req.RequestSHA256 {
		s.writeError(w, r, invalidRequest("original request does not match request_sha256"))
		return
	}
	original, parseErr := parseGTSOriginalCommon(originalRaw)
	if parseErr != nil {
		s.writeError(w, r, parseErr)
		return
	}
	if original.operationID != operationID || original.playthroughID != *req.PlaythroughID ||
		original.creationEpoch != *req.CreationEpoch {
		s.writeError(w, r, invalidRequest("original request does not match the cancel request"))
		return
	}
	if r.Header.Get("Idempotency-Key") != operationID {
		s.writeError(w, r, invalidRequest("Idempotency-Key must equal the operation id"))
		return
	}
	requestHash := originalSum[:]
	s.runGTSMutation(w, r, p, func(ctx context.Context, tx *sql.Tx) (int, []byte, error) {
		existing, found, loadErr := loadGTSOperationTx(ctx, tx, operationID)
		if loadErr != nil {
			return 0, nil, loadErr
		}
		if found {
			if existing.accountID != p.accountID {
				return 0, nil, notFoundError()
			}
			if !bytes.Equal(existing.requestSHA, requestHash) || existing.playthroughID != *req.PlaythroughID {
				return 0, nil, conflictError("idempotency_conflict", "operation_id was used with different request bytes")
			}
			return http.StatusOK, existing.decision, nil
		}
		if *req.CreationEpoch != s.meta.RecoveryEpoch {
			return 0, nil, gtsUnknownError()
		}
		// The fence is the playthrough's monotonic attempt
		// generation, advanced in place on its existing row:
		// no new operation row, no discretionary charge, and
		// no bounded pool to exhaust. Arbitrarily many
		// journaled attempts can be fenced at an unchanged
		// trade head, each at the cost of one counter
		// increment, admitted under the emergency physical
		// reserve like every other recovery transition. The
		// identity was admitted by the pre-escrow preflight
		// before the client journaled the attempt, so an
		// absent row has no generation to advance and the
		// fence refuses (404): nothing was ever escrowed
		// against an unadmitted identity.
		current, genFound, genErr := gtsAttemptGenerationTx(ctx, tx, p.accountID, *req.PlaythroughID)
		if genErr != nil {
			return 0, nil, genErr
		}
		if !genFound {
			return 0, nil, notFoundError()
		}
		if original.attemptGeneration > current {
			return 0, nil, conflictError("gts_attempt_unknown", "attempt generation does not match the current generation for this playthrough")
		}
		if original.attemptGeneration == current {
			if err := s.checkEmergencyReserve(); err != nil {
				return 0, nil, err
			}
			res, execErr := tx.ExecContext(ctx,
				`UPDATE playthroughs SET gts_attempt_generation = ?
				 WHERE account_id = ? AND playthrough_id = ? AND gts_attempt_generation = ?`,
				current+1, p.accountID, *req.PlaythroughID, current)
			if execErr != nil {
				return 0, nil, execErr
			}
			affected, err := res.RowsAffected()
			if err != nil {
				return 0, nil, err
			}
			if affected != 1 {
				return 0, nil, conflictError("gts_attempt_unknown", "attempt generation does not match the current generation for this playthrough")
			}
		}
		// Already behind the current generation: a previous
		// cancel (possibly this same retry after a lost
		// response) fenced the attempt; re-derive the identical
		// abort decision without another bump.
		decision, err := s.gtsAbortDecision(original, requestHash)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, decision, nil
	})
}

type gtsOwnStatusResponse struct {
	Listing  *gtsOwnerListingWire `json:"listing"`
	GTSState *gtsStateWire        `json:"gts_state"`
}

func (s *Server) readOwnGTSListing(w http.ResponseWriter, r *http.Request, playthroughID string) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	if !canonicalUUID(playthroughID) {
		s.writeError(w, r, invalidRequest("playthrough_id must be a canonical UUID"))
		return
	}
	owned, foreign, visibilityErr := playthroughVisibility(r.Context(), s.db, p.accountID, playthroughID)
	if visibilityErr != nil {
		s.log.Error("read own exchange status failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", visibilityErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if !owned && foreign {
		s.writeError(w, r, notFoundError())
		return
	}
	var listing gtsListingRow
	row := s.db.QueryRowContext(r.Context(),
		`SELECT `+gtsListingColumns+` FROM gts_listings
		 WHERE owner_account_id = ? AND owner_playthrough_id = ? AND state IN ('open', 'fulfilled')
		 ORDER BY created_at DESC, id DESC LIMIT 1`,
		p.accountID, playthroughID)
	listing, err := scanGTSListing(row)
	if errors.Is(err, sql.ErrNoRows) {
		s.writeJSON(w, r, http.StatusOK, gtsOwnStatusResponse{})
		return
	}
	if err != nil {
		s.log.Error("read own exchange status failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	owner, ownerErr := s.gtsOwnerListing(listing)
	if ownerErr != nil {
		s.log.Error("read own exchange status projection failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", ownerErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	state := gtsStateWire{
		ListingID:     listing.id,
		State:         listing.effectiveState(s.meta.RecoveryEpoch),
		CreationEpoch: listing.creationEpoch,
	}
	s.writeJSON(w, r, http.StatusOK, gtsOwnStatusResponse{Listing: &owner, GTSState: &state})
}
