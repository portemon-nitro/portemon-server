package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/portemon-nitro/portemon-server/internal/store"
)

// Asynchronous exchange endpoints. Handlers validate the strict
// request shape, authenticate before taking shared upload
// admission, and run one ledger transaction per operation. A
// committed operation is replayed from its stored outcome by any
// current device of the same account with the exact original
// bytes; it is never re-executed.

type gtsCommonRequest struct {
	OperationID       *string `json:"operation_id"`
	CreationEpoch     *string `json:"creation_epoch"`
	PlaythroughID     *string `json:"playthrough_id"`
	TradeSeq          *string `json:"trade_seq"`
	AttemptGeneration *string `json:"attempt_generation"`
	LocalSaveSHA256   *string `json:"local_save_sha256"`
}

type gtsPreviewRequest struct {
	Species  *int    `json:"species"`
	Form     *int    `json:"form"`
	Level    *int    `json:"level"`
	Gender   *string `json:"gender"`
	Shiny    *bool   `json:"shiny"`
	IsEgg    *bool   `json:"is_egg"`
	Nickname *string `json:"nickname"`
	OTName   *string `json:"ot_name"`
	HeldItem *int    `json:"held_item"`
}

type gtsMonRequest struct {
	MonSchema *string            `json:"mon_schema"`
	MonBase64 *string            `json:"mon_base64"`
	SHA256    *string            `json:"sha256"`
	Preview   *gtsPreviewRequest `json:"preview"`
}

type gtsWantedRequest struct {
	Species  *int    `json:"species"`
	Gender   *string `json:"gender"`
	MinLevel *int    `json:"min_level"`
	MaxLevel *int    `json:"max_level"`
}

type gtsDepositRequest struct {
	gtsCommonRequest
	ListingID *string                    `json:"listing_id"`
	GameID    *string                    `json:"game_id"`
	Profile   *publicTrainerProfileInput `json:"profile"`
	Mon       *gtsMonRequest             `json:"mon"`
	Wanted    *gtsWantedRequest          `json:"wanted"`
}

type gtsExchangeRequest struct {
	gtsCommonRequest
	Mon           *gtsMonRequest `json:"mon"`
	OfferedSHA256 *string        `json:"offered_sha256"`
}

type gtsCancelRequest struct {
	CreationEpoch *string `json:"creation_epoch"`
	PlaythroughID *string `json:"playthrough_id"`
	RequestSHA256 *string `json:"request_sha256"`
	// OriginalRequestBase64 carries the exact original request
	// bytes (canonical base64, bounded by the operation body
	// limit). The server recomputes their digest, verifies it
	// against RequestSHA256, and extracts the operation,
	// playthrough, epoch, trade sequence and attempt generation
	// from those verified bytes -- every fenced field is bound
	// by the hash, never asserted separately.
	OriginalRequestBase64 *string `json:"original_request_base64"`
}

type gtsAppliedRequest struct {
	DecisionSHA256           *string `json:"decision_sha256"`
	TradeSeq                 *string `json:"trade_seq"`
	ResultingLocalSaveSHA256 *string `json:"resulting_local_save_sha256"`
}

type validatedGTSOperation struct {
	operationID       string
	creationEpoch     string
	playthroughID     string
	expectedSeq       int64
	attemptGeneration int64
	localSaveSHA256   string
}

func validateGTSCommon(common gtsCommonRequest) (validatedGTSOperation, error) {
	var out validatedGTSOperation
	if common.OperationID == nil || common.CreationEpoch == nil || common.PlaythroughID == nil ||
		common.TradeSeq == nil || common.AttemptGeneration == nil || common.LocalSaveSHA256 == nil {
		return out, invalidRequest("operation_id, creation_epoch, playthrough_id, trade_seq, attempt_generation, and local_save_sha256 are required")
	}
	if !canonicalUUID(*common.OperationID) {
		return out, invalidRequest("operation_id must be a canonical UUID")
	}
	if !canonicalUUID(*common.CreationEpoch) {
		return out, invalidRequest("creation_epoch must be a canonical UUID")
	}
	if !canonicalUUID(*common.PlaythroughID) {
		return out, invalidRequest("playthrough_id must be a canonical UUID")
	}
	seq, ok := parseDecimalString(*common.TradeSeq)
	if !ok {
		return out, invalidRequest("trade_seq must be a canonical decimal string")
	}
	generation, ok := parseDecimalString(*common.AttemptGeneration)
	if !ok {
		return out, invalidRequest("attempt_generation must be a canonical decimal string")
	}
	if !validSHA256Hex(*common.LocalSaveSHA256) {
		return out, invalidRequest("local_save_sha256 must be lowercase hex")
	}
	out = validatedGTSOperation{
		operationID:       *common.OperationID,
		creationEpoch:     *common.CreationEpoch,
		playthroughID:     *common.PlaythroughID,
		expectedSeq:       seq,
		attemptGeneration: generation,
		localSaveSHA256:   *common.LocalSaveSHA256,
	}
	return out, nil
}

var (
	gtsPreviewGenders = map[string]bool{"male": true, "female": true, "genderless": true}
	gtsWantedGenders  = map[string]bool{"any": true, "male": true, "female": true, "genderless": true}
)

func validateGTSPreviewName(value string) bool {
	if len(value) > 128 {
		return false
	}
	for _, ch := range value {
		if ch < 0x20 || ch == 0x7f {
			return false
		}
	}
	return true
}

func validateGTSMon(req *gtsMonRequest) (gtsMonWire, []byte, error) {
	var wire gtsMonWire
	if req == nil || req.MonSchema == nil || req.MonBase64 == nil || req.SHA256 == nil || req.Preview == nil {
		return wire, nil, invalidRequest("mon_schema, mon_base64, sha256, and preview are required")
	}
	if *req.MonSchema != tradeRecordSchema {
		return wire, nil, invalidRequest("mon_schema is not supported")
	}
	raw, apiErr := decodeCanonicalBase64(*req.MonBase64, maxTradeRecordBytes)
	if apiErr != nil {
		return wire, nil, apiErr
	}
	if len(raw) == 0 {
		return wire, nil, invalidRequest("mon_base64 must not decode to empty bytes")
	}
	if err := checkBlobDigest(raw, *req.SHA256); err != nil {
		return wire, nil, err
	}
	p := req.Preview
	if p.Species == nil || p.Form == nil || p.Level == nil || p.Gender == nil || p.Shiny == nil ||
		p.IsEgg == nil || p.Nickname == nil || p.OTName == nil || p.HeldItem == nil {
		return wire, nil, invalidRequest("all preview fields are required")
	}
	if *p.Species < 1 || *p.Species > 493 {
		return wire, nil, invalidRequest("preview species is out of range")
	}
	if *p.Form < 0 || *p.Form > 9999 {
		return wire, nil, invalidRequest("preview form is out of range")
	}
	if *p.Level < 1 || *p.Level > 100 {
		return wire, nil, invalidRequest("preview level is out of range")
	}
	if !gtsPreviewGenders[*p.Gender] {
		return wire, nil, invalidRequest("preview gender is not supported")
	}
	if *p.IsEgg {
		return wire, nil, invalidRequest("an egg record cannot be exchanged")
	}
	if !validateGTSPreviewName(*p.Nickname) || !validateGTSPreviewName(*p.OTName) {
		return wire, nil, invalidRequest("preview names are malformed")
	}
	if *p.HeldItem < 0 || *p.HeldItem > 65535 {
		return wire, nil, invalidRequest("preview held_item is out of range")
	}
	wire = gtsMonWire{
		MonSchema: *req.MonSchema,
		MonBase64: *req.MonBase64,
		SHA256:    *req.SHA256,
		Preview: gtsPreviewWire{
			Species:  *p.Species,
			Form:     *p.Form,
			Level:    *p.Level,
			Gender:   *p.Gender,
			Shiny:    *p.Shiny,
			IsEgg:    *p.IsEgg,
			Nickname: *p.Nickname,
			OTName:   *p.OTName,
			HeldItem: *p.HeldItem,
		},
	}
	return wire, raw, nil
}

func validateGTSWanted(req *gtsWantedRequest) (gtsWantedWire, error) {
	var out gtsWantedWire
	if req == nil || req.Species == nil || req.Gender == nil || req.MinLevel == nil || req.MaxLevel == nil {
		return out, invalidRequest("wanted species, gender, min_level, and max_level are required")
	}
	if *req.Species < 1 || *req.Species > 493 {
		return out, invalidRequest("wanted species is out of range")
	}
	if !gtsWantedGenders[*req.Gender] {
		return out, invalidRequest("wanted gender is not supported")
	}
	if *req.MinLevel < 1 || *req.MinLevel > 100 || *req.MaxLevel < 1 || *req.MaxLevel > 100 ||
		*req.MinLevel > *req.MaxLevel {
		return out, invalidRequest("wanted level range is impossible")
	}
	out = gtsWantedWire{Species: *req.Species, Gender: *req.Gender, MinLevel: *req.MinLevel, MaxLevel: *req.MaxLevel}
	return out, nil
}

// gtsMutationPreamble authenticates and admits one bounded
// mutation body, returning the exact bytes for digesting. The
// limit is a parameter because the cancel envelope must carry
// the base64 of a maximal original request (see
// gtsCancelBodyLimit); every other route passes the plain
// operation limit.
func (s *Server) gtsMutationPreamble(w http.ResponseWriter, r *http.Request, limit int64) (principal, []byte, func(), bool) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return principal{}, nil, nil, false
	}
	if !s.requireEpoch(w, r) {
		return principal{}, nil, nil, false
	}
	if !s.normalAllowed(w, r, p) {
		return principal{}, nil, nil, false
	}
	select {
	case s.uploadSem <- struct{}{}:
	default:
		w.Header().Set("Retry-After", "5")
		s.writeError(w, r, newAPIError(http.StatusServiceUnavailable, "upload_busy", "too many uploads are in flight", true))
		return principal{}, nil, nil, false
	}
	release := func() { <-s.uploadSem }
	rawBody, err := readRawBody(w, r, limit)
	if err != nil {
		release()
		s.writeError(w, r, err)
		return principal{}, nil, nil, false
	}
	return p, rawBody, release, true
}

// runGTSMutation runs one ledger transaction under the identity
// gate and writes its typed result. The callback returns the
// HTTP status and stored decision bytes for a commit or replay.
// The gate is released as soon as the transaction commits,
// before any response bytes are written: network delivery never
// extends the shared critical section.
func (s *Server) runGTSMutation(w http.ResponseWriter, r *http.Request, p principal, fn func(ctx context.Context, tx *sql.Tx) (int, []byte, error)) {
	unlock := s.lockIdentity()
	var status int
	var body []byte
	err := store.Write(r.Context(), s.db, func(tx *sql.Tx) error {
		ctx := r.Context()
		if err := requireDeviceValidTx(ctx, tx, p, s.meta.RecoveryEpoch); err != nil {
			return err
		}
		st, b, fnErr := fn(ctx, tx)
		if fnErr != nil {
			return fnErr
		}
		status, body = st, b
		return nil
	})
	unlock()
	if err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) {
			s.writeError(w, r, err)
		} else {
			s.log.Error("exchange mutation failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
			s.writeError(w, r, unavailableError())
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	if _, writeErr := w.Write(body); writeErr != nil {
		s.log.Error("write exchange reply failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", writeErr.Error()))
	}
}

// gtsExistingOutcome resolves an operation identity inside the
// mutation transaction before any new-decision check. A known
// identity for another account is invisible; the same identity
// with different bytes or a different operation conflicts; an
// exact match replays its stored decision without re-execution.
func gtsExistingOutcome(op gtsOperationRow, found bool, p principal, requestHash []byte, kind string, listingID *string, playthroughID string) (int, []byte, bool, error) {
	if !found {
		return 0, nil, false, nil
	}
	if op.accountID != p.accountID {
		return 0, nil, true, notFoundError()
	}
	if !bytes.Equal(op.requestSHA, requestHash) || op.playthroughID != playthroughID {
		return 0, nil, true, conflictError("idempotency_conflict", "operation_id was used with different request bytes")
	}
	if op.kind == gtsKindAbort {
		// A fence recorded for this exact original request wins
		// over its late arrival, whichever kind eventually posts.
		return http.StatusOK, op.decision, true, nil
	}
	if op.kind != kind {
		return 0, nil, true, conflictError("idempotency_conflict", "operation_id was used for a different operation")
	}
	if listingID != nil {
		if op.listingID.Valid && op.listingID.String != *listingID {
			return 0, nil, true, conflictError("idempotency_conflict", "operation_id was used for a different listing")
		}
		if !op.listingID.Valid {
			return 0, nil, true, conflictError("idempotency_conflict", "operation_id was used for a different listing")
		}
	}
	return http.StatusOK, op.decision, true, nil
}

func (s *Server) gtsNewOutcome(operationID, kind, playthroughID string, listingID *string, expected, generation int64, localSaveSHA string, requestHash []byte, outgoing, incoming *gtsMonWire) ([]byte, string, error) {
	resulting := strconv.FormatInt(expected+1, 10)
	expectedText := strconv.FormatInt(expected, 10)
	generationText := strconv.FormatInt(generation, 10)
	outcome := gtsOutcomeWire{
		OperationID:       operationID,
		ListingID:         listingID,
		Kind:              "gts_" + kind,
		State:             gtsStateCommitted,
		PlaythroughID:     playthroughID,
		ServiceID:         s.meta.ServiceID,
		CreationEpoch:     s.meta.RecoveryEpoch,
		ExpectedTradeSeq:  &expectedText,
		ResultingTradeSeq: &resulting,
		AttemptGeneration: &generationText,
		LocalSaveSHA256:   &localSaveSHA,
		RequestSHA256:     hex.EncodeToString(requestHash),
		Outgoing:          outgoing,
		Incoming:          incoming,
	}
	return encodeGTSOutcome(outcome)
}

// gtsAbortDecision renders the deterministic aborted decision
// for one verified original request. The cancel endpoint and a
// late-arriving fenced original derive byte-identical decisions
// because every field encodes values extracted from the exact
// original bytes (or, for the late original, from the request
// being refused, whose hash is the same).
func (s *Server) gtsAbortDecision(common validatedGTSOperation, requestHash []byte) ([]byte, error) {
	expectedText := strconv.FormatInt(common.expectedSeq, 10)
	generationText := strconv.FormatInt(common.attemptGeneration, 10)
	outcome := gtsOutcomeWire{
		OperationID:       common.operationID,
		Kind:              gtsKindAbort,
		State:             gtsStateAborted,
		PlaythroughID:     common.playthroughID,
		ServiceID:         s.meta.ServiceID,
		CreationEpoch:     s.meta.RecoveryEpoch,
		ExpectedTradeSeq:  &expectedText,
		AttemptGeneration: &generationText,
		RequestSHA256:     hex.EncodeToString(requestHash),
	}
	decision, _, err := encodeGTSOutcome(outcome)
	return decision, err
}

// gtsGenerationGuard resolves the attempt-generation fence for
// one new operation inside its mutation transaction, after the
// immutable-outcome lookup and the epoch check. A generation
// behind the playthrough's current generation was fenced by a
// later cancel: the attempt replays its deterministic abort
// decision and can never commit. A generation ahead was never
// issued by this server for the playthrough and is refused. An
// equal generation proceeds. An absent playthrough row is
// refused: identity admission is the pre-escrow preflight
// (POST /v1/playthroughs/{id}/online-state), never an implicit
// generation-zero creation inside an ownership mutation, so
// the identity whose generation fences the attempt is always
// admitted before the client removes its record.
func (s *Server) gtsGenerationGuard(ctx context.Context, tx *sql.Tx, accountID string, common validatedGTSOperation, requestHash []byte) (int, []byte, bool, error) {
	current, found, loadErr := gtsAttemptGenerationTx(ctx, tx, accountID, common.playthroughID)
	if loadErr != nil {
		return 0, nil, true, loadErr
	}
	if !found {
		return 0, nil, true, notFoundError()
	}
	if common.attemptGeneration < current {
		decision, err := s.gtsAbortDecision(common, requestHash)
		if err != nil {
			return 0, nil, true, err
		}
		return http.StatusOK, decision, true, nil
	}
	if common.attemptGeneration > current {
		return 0, nil, true, conflictError("gts_attempt_unknown", "attempt generation does not match the current generation for this playthrough")
	}
	return 0, nil, false, nil
}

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
	mon, rawMon, err := validateGTSMon(req.Mon)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	wanted, err := validateGTSWanted(req.Wanted)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	requestSum := sha256.Sum256(rawBody)
	requestHash := requestSum[:]
	listingID := *req.ListingID
	budget := storageBudget(s.cfg.StorageBudgetBytes)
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
		if err := s.checkPhysicalReserveFor(metadataGrowthHeadroom + gtsDepositProjectionReserveBytes); err != nil {
			return 0, nil, err
		}
		previewJSON, err := json.Marshal(mon.Preview)
		if err != nil {
			return 0, nil, err
		}
		monDigest, _ := hex.DecodeString(mon.SHA256)
		now := s.now().Unix()
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO gts_listings (id, owner_account_id, owner_playthrough_id, creation_epoch, game_id, state,
				offered_blob, offered_sha256, offered_preview_json, offered_species, offered_gender, offered_level,
				wanted_species, wanted_gender, wanted_min_level, wanted_max_level,
				trainer_name, avatar_id, language, country, region, report_ref, created_at)
			 VALUES (?, ?, ?, ?, ?, 'open', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			listingID, p.accountID, common.playthroughID, s.meta.RecoveryEpoch, *req.GameID,
			rawMon, monDigest, string(previewJSON), mon.Preview.Species, mon.Preview.Gender, mon.Preview.Level,
			wanted.Species, wanted.Gender, wanted.MinLevel, wanted.MaxLevel,
			profile.TrainerName, profile.AvatarID, profile.Language, profile.Country, profile.Region,
			moderation.reportRef, now); err != nil {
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
		decision, digestHex, err := s.gtsNewOutcome(common.operationID, gtsKindDeposit, common.playthroughID, &listingID,
			common.expectedSeq, common.attemptGeneration, common.localSaveSHA256, requestHash, &mon, nil)
		if err != nil {
			return 0, nil, err
		}
		digestBytes, _ := hex.DecodeString(digestHex)
		listingRef := sql.NullString{String: listingID, Valid: true}
		resulting := sql.NullInt64{Int64: common.expectedSeq + 1, Valid: true}
		expected := sql.NullInt64{Int64: common.expectedSeq, Valid: true}
		if err := insertGTSOperationTx(ctx, tx, gtsOperationRow{
			id: common.operationID, accountID: p.accountID, playthroughID: common.playthroughID,
			creationEpoch: s.meta.RecoveryEpoch, kind: gtsKindDeposit, listingID: listingRef,
			requestSHA: requestHash, state: gtsStateCommitted, expectedSeq: expected,
			resultingSeq: resulting, decision: decision, decisionSHA: digestBytes, createdAt: now,
		}); err != nil {
			return 0, nil, err
		}
		if err := s.checkQuotasTx(ctx, tx, p.accountID, budget); err != nil {
			return 0, nil, err
		}
		// The quota check above already charges this listing's
		// held projection reserve (see gtsChargesTx), so the
		// eventual fulfilment and terminal completion fit both
		// budgets from deposit time onward.
		return http.StatusCreated, decision, nil
	})
}

func gtsMonSatisfies(wanted gtsWantedWire, preview gtsPreviewWire) bool {
	if preview.Species != wanted.Species {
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
	mon, rawMon, err := validateGTSMon(req.Mon)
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
	budget := storageBudget(s.cfg.StorageBudgetBytes)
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
		if !gtsMonSatisfies(listing.wanted(), mon.Preview) {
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
		previewJSON, err := json.Marshal(mon.Preview)
		if err != nil {
			return 0, nil, err
		}
		monDigest, _ := hex.DecodeString(mon.SHA256)
		now := s.now().Unix()
		if err := s.checkPhysicalReserveFor(metadataGrowthHeadroom + gtsDepositProjectionReserveBytes); err != nil {
			return 0, nil, err
		}
		// The operation and listing transition are one atomic
		// conditional step: exactly one racer moves the listing
		// out of open, and the loser's transaction rolls back.
		decision, digestHex, err := s.gtsNewOutcome(common.operationID, gtsKindExchange, common.playthroughID, &listingID,
			common.expectedSeq, common.attemptGeneration, common.localSaveSHA256, requestHash, &mon, &offeredMon)
		if err != nil {
			return 0, nil, err
		}
		digestBytes, _ := hex.DecodeString(digestHex)
		listingRef := sql.NullString{String: listingID, Valid: true}
		resulting := sql.NullInt64{Int64: common.expectedSeq + 1, Valid: true}
		expected := sql.NullInt64{Int64: common.expectedSeq, Valid: true}
		if err := insertGTSOperationTx(ctx, tx, gtsOperationRow{
			id: common.operationID, accountID: p.accountID, playthroughID: common.playthroughID,
			creationEpoch: s.meta.RecoveryEpoch, kind: gtsKindExchange, listingID: listingRef,
			requestSHA: requestHash, state: gtsStateCommitted, expectedSeq: expected,
			resultingSeq: resulting, decision: decision, decisionSHA: digestBytes, createdAt: now,
		}); err != nil {
			return 0, nil, err
		}
		res, err := tx.ExecContext(ctx,
			`UPDATE gts_listings SET state = 'fulfilled', fulfilled_at = ?,
				buyer_account_id = ?, buyer_playthrough_id = ?, buyer_operation_id = ?,
				incoming_blob = ?, incoming_sha256 = ?, incoming_preview_json = ?
			 WHERE id = ? AND state = 'open' AND creation_epoch = ?`,
			now, p.accountID, common.playthroughID, common.operationID,
			rawMon, monDigest, string(previewJSON), listingID, s.meta.RecoveryEpoch)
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
		decision, digestHex, err := s.gtsNewOutcome(common.operationID, kind, common.playthroughID, &listingID,
			common.expectedSeq, common.attemptGeneration, common.localSaveSHA256, requestHash, outgoing, incoming)
		if err != nil {
			return 0, nil, err
		}
		digestBytes, _ := hex.DecodeString(digestHex)
		now := s.now().Unix()
		listingRef := sql.NullString{String: listingID, Valid: true}
		resulting := sql.NullInt64{Int64: common.expectedSeq + 1, Valid: true}
		expected := sql.NullInt64{Int64: common.expectedSeq, Valid: true}
		if err := insertGTSOperationTx(ctx, tx, gtsOperationRow{
			id: common.operationID, accountID: p.accountID, playthroughID: common.playthroughID,
			creationEpoch: s.meta.RecoveryEpoch, kind: kind, listingID: listingRef,
			requestSHA: requestHash, state: gtsStateCommitted, expectedSeq: expected,
			resultingSeq: resulting, decision: decision, decisionSHA: digestBytes, createdAt: now,
		}); err != nil {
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

type gtsAppliedResponse struct {
	OperationID              string `json:"operation_id"`
	DecisionSHA256           string `json:"decision_sha256"`
	TradeSeq                 string `json:"trade_seq"`
	ResultingLocalSaveSHA256 string `json:"resulting_local_save_sha256"`
	AppliedAt                string `json:"applied_at"`
}

func (s *Server) applyGTSOperation(w http.ResponseWriter, r *http.Request, operationID string) {
	if !canonicalUUID(operationID) {
		s.writeError(w, r, notFoundError())
		return
	}
	p, rawBody, releaseUpload, ok := s.gtsMutationPreamble(w, r, gtsOperationBodyLimit)
	if !ok {
		return
	}
	defer releaseUpload()
	var req gtsAppliedRequest
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.DecisionSHA256 == nil || req.TradeSeq == nil || req.ResultingLocalSaveSHA256 == nil ||
		!validSHA256Hex(*req.DecisionSHA256) || !validSHA256Hex(*req.ResultingLocalSaveSHA256) {
		s.writeError(w, r, invalidRequest("decision_sha256, trade_seq, and resulting_local_save_sha256 are required"))
		return
	}
	resultingSeq, seqOK := parseDecimalString(*req.TradeSeq)
	if !seqOK {
		s.writeError(w, r, invalidRequest("trade_seq must be a canonical decimal string"))
		return
	}
	if !canonicalUUID(r.Header.Get("Idempotency-Key")) {
		s.writeError(w, r, invalidRequest("Idempotency-Key must be a canonical UUID"))
		return
	}
	s.runGTSMutation(w, r, p, func(ctx context.Context, tx *sql.Tx) (int, []byte, error) {
		op, found, loadErr := loadGTSOperationTx(ctx, tx, operationID)
		if loadErr != nil {
			return 0, nil, loadErr
		}
		if !found || op.accountID != p.accountID {
			return 0, nil, notFoundError()
		}
		if op.state != gtsStateCommitted || !op.resultingSeq.Valid {
			return 0, nil, conflictError("gts_listing_changed", "operation has no committed outcome to acknowledge")
		}
		if hex.EncodeToString(op.decisionSHA) != *req.DecisionSHA256 || op.resultingSeq.Int64 != resultingSeq {
			return 0, nil, conflictError("gts_listing_changed", "acknowledgement does not match the committed outcome")
		}
		resultingDigest, _ := hex.DecodeString(*req.ResultingLocalSaveSHA256)
		now := s.now().Unix()
		appliedAt := now
		if op.appliedAt.Valid {
			if !bytes.Equal(op.appliedSHA, resultingDigest) {
				return 0, nil, conflictError("gts_listing_changed", "application already acknowledged with a different save")
			}
			appliedAt = op.appliedAt.Int64
		} else {
			res, err := tx.ExecContext(ctx,
				`UPDATE gts_operations SET applied_at = ?, applied_save_sha256 = ?
				 WHERE id = ? AND account_id = ? AND applied_at IS NULL`,
				now, resultingDigest, operationID, p.accountID)
			if err != nil {
				return 0, nil, err
			}
			affected, err := res.RowsAffected()
			if err != nil {
				return 0, nil, err
			}
			if affected != 1 {
				return 0, nil, conflictError("gts_listing_changed", "application acknowledgement conflict")
			}
		}
		body, err := encodeReply(gtsAppliedResponse{
			OperationID:              operationID,
			DecisionSHA256:           *req.DecisionSHA256,
			TradeSeq:                 strconv.FormatInt(resultingSeq, 10),
			ResultingLocalSaveSHA256: *req.ResultingLocalSaveSHA256,
			AppliedAt:                formatUnix(appliedAt),
		})
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, body, nil
	})
}

func (s *Server) readGTSOperation(w http.ResponseWriter, r *http.Request, operationID string) {
	if !canonicalUUID(operationID) {
		s.writeError(w, r, notFoundError())
		return
	}
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	if !s.acquireDownloadSlot(w, r) {
		return
	}
	defer s.releaseDownloadSlot()
	var decision []byte
	var accountID string
	err := s.db.QueryRowContext(r.Context(),
		"SELECT account_id, decision FROM gts_operations WHERE id = ?", operationID).Scan(&accountID, &decision)
	if errors.Is(err, sql.ErrNoRows) {
		s.writeError(w, r, notFoundError())
		return
	}
	if err != nil {
		s.log.Error("read exchange outcome failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if accountID != p.accountID {
		s.writeError(w, r, notFoundError())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(decision)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(decision)
}

// --- public and owner projections ---

type gtsPublicListingWire struct {
	ListingID     string               `json:"listing_id"`
	State         string               `json:"state"`
	CreationEpoch string               `json:"creation_epoch"`
	GameID        string               `json:"game_id"`
	Preview       gtsPreviewWire       `json:"preview"`
	OfferedSHA256 string               `json:"offered_sha256"`
	Profile       publicTrainerProfile `json:"profile"`
	Wanted        gtsWantedWire        `json:"wanted"`
	CreatedAt     string               `json:"created_at"`
}

type gtsOwnerListingWire struct {
	gtsPublicListingWire
	Mon      gtsMonWire  `json:"mon"`
	Incoming *gtsMonWire `json:"incoming"`
}

func (s *Server) gtsPublicListing(listing gtsListingRow) (gtsPublicListingWire, error) {
	preview, err := listing.offeredPreview()
	if err != nil {
		return gtsPublicListingWire{}, err
	}
	if len(listing.offeredSHA) != 32 {
		return gtsPublicListingWire{}, fmt.Errorf("exchange listing offered digest is malformed")
	}
	return gtsPublicListingWire{
		ListingID:     listing.id,
		State:         listing.effectiveState(s.meta.RecoveryEpoch),
		CreationEpoch: listing.creationEpoch,
		GameID:        listing.gameID,
		Preview:       preview,
		OfferedSHA256: hex.EncodeToString(listing.offeredSHA),
		Profile:       listing.profile(),
		Wanted:        listing.wanted(),
		CreatedAt:     formatUnix(listing.createdAt),
	}, nil
}

func (s *Server) gtsOwnerListing(listing gtsListingRow) (gtsOwnerListingWire, error) {
	pub, err := s.gtsPublicListing(listing)
	if err != nil {
		return gtsOwnerListingWire{}, err
	}
	mon, err := listing.offeredMon()
	if err != nil {
		return gtsOwnerListingWire{}, err
	}
	incoming, err := listing.incomingMon()
	if err != nil {
		return gtsOwnerListingWire{}, err
	}
	return gtsOwnerListingWire{gtsPublicListingWire: pub, Mon: mon, Incoming: incoming}, nil
}

type gtsSearchResponse struct {
	Listings   []gtsPublicListingWire `json:"listings"`
	NextCursor *string                `json:"next_cursor,omitempty"`
}

func encodeGTSCursor(listingID string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(listingID))
}

func decodeGTSCursor(cursor string) (string, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil || !canonicalUUID(string(raw)) {
		return "", false
	}
	return string(raw), true
}

func (s *Server) searchGTSListings(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	values := r.URL.Query()
	allowed := map[string]bool{
		"species": true, "gender": true, "min_level": true, "max_level": true,
		"country": true, "region": true, "wanted_species": true, "cursor": true, "limit": true,
	}
	for key := range values {
		if !allowed[key] {
			s.writeError(w, r, invalidRequest("unknown search parameter"))
			return
		}
	}
	speciesText, hasSpecies := values["species"]
	if !hasSpecies {
		s.writeError(w, r, invalidRequest("species is required"))
		return
	}
	species, speciesOK := parseDecimalString(speciesText[0])
	if !speciesOK || species < 1 || species > 493 {
		s.writeError(w, r, invalidRequest("species is out of range"))
		return
	}
	gender := "any"
	if _, present := values["gender"]; present {
		gender = values.Get("gender")
		if !gtsWantedGenders[gender] {
			s.writeError(w, r, invalidRequest("gender is not supported"))
			return
		}
	}
	var minLevel, maxLevel int64 = 1, 100
	if _, present := values["min_level"]; present {
		parsed, valid := parseDecimalString(values.Get("min_level"))
		if !valid || parsed < 1 || parsed > 100 {
			s.writeError(w, r, invalidRequest("min_level is out of range"))
			return
		}
		minLevel = parsed
	}
	if _, present := values["max_level"]; present {
		parsed, valid := parseDecimalString(values.Get("max_level"))
		if !valid || parsed < 1 || parsed > 100 {
			s.writeError(w, r, invalidRequest("max_level is out of range"))
			return
		}
		maxLevel = parsed
	}
	if minLevel > maxLevel {
		s.writeError(w, r, invalidRequest("level range is impossible"))
		return
	}
	parseRegionParam := func(name string) (int64, bool, bool) {
		raw, present := values[name]
		if !present {
			return 0, false, true
		}
		parsed, valid := parseDecimalString(raw[0])
		if !valid || parsed < 0 || parsed > 255 {
			return 0, true, false
		}
		return parsed, true, true
	}
	country, hasCountry, valid := parseRegionParam("country")
	if !valid {
		s.writeError(w, r, invalidRequest("country is out of range"))
		return
	}
	region, hasRegion, valid := parseRegionParam("region")
	if !valid {
		s.writeError(w, r, invalidRequest("region is out of range"))
		return
	}
	var wantedSpecies int64
	hasWanted := false
	if _, present := values["wanted_species"]; present {
		parsed, parsedOK := parseDecimalString(values.Get("wanted_species"))
		if !parsedOK || parsed < 1 || parsed > 493 {
			s.writeError(w, r, invalidRequest("wanted_species is out of range"))
			return
		}
		wantedSpecies, hasWanted = parsed, true
	}
	limit := int64(10)
	if _, present := values["limit"]; present {
		parsed, parsedOK := parseDecimalString(values.Get("limit"))
		if !parsedOK || parsed < 1 || parsed > 20 {
			s.writeError(w, r, invalidRequest("limit must be between 1 and 20"))
			return
		}
		limit = parsed
	}
	cursor := ""
	if _, present := values["cursor"]; present {
		decoded, decodedOK := decodeGTSCursor(values.Get("cursor"))
		if !decodedOK {
			s.writeError(w, r, invalidRequest("cursor is malformed"))
			return
		}
		cursor = decoded
	}
	query := `SELECT ` + gtsPublicListingColumns + ` FROM gts_listings l
		JOIN account_moderation m ON m.account_id = l.owner_account_id
		WHERE l.state = 'open' AND l.creation_epoch = ? AND m.banned_at IS NULL
		AND l.offered_species = ? AND l.offered_level >= ? AND l.offered_level <= ?
		AND (? = 'any' OR l.offered_gender = ?)
		AND (? = 0 OR l.country = ?) AND (? = 0 OR l.region = ?)
		AND (? = 0 OR l.wanted_species = ?)
		AND (? = '' OR l.id > ?)
		ORDER BY l.id ASC LIMIT ?`
	// The boolean flags travel as arguments so absent filters stay
	// structural rather than string-built.
	countryFlag, regionFlag, wantedArg := int64(0), int64(0), int64(0)
	if hasCountry {
		countryFlag = 1
	}
	if hasRegion {
		regionFlag = 1
	}
	if hasWanted {
		wantedArg = wantedSpecies
	}
	rows, err := s.db.QueryContext(r.Context(), query,
		s.meta.RecoveryEpoch, species, minLevel, maxLevel, gender, gender,
		countryFlag, country, regionFlag, region, wantedArg, wantedArg,
		cursor, cursor, limit+1)
	if err != nil {
		s.log.Error("search exchanges failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	var listings []gtsListingRow
	for rows.Next() {
		listing, scanErr := scanGTSListingPublic(rows)
		if scanErr != nil {
			_ = rows.Close()
			s.log.Error("search exchanges scan failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", scanErr.Error()))
			s.writeError(w, r, unavailableError())
			return
		}
		listings = append(listings, listing)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		s.log.Error("search exchanges failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	_ = rows.Close()
	out := gtsSearchResponse{Listings: []gtsPublicListingWire{}}
	for _, listing := range listings {
		if int64(len(out.Listings)) >= limit {
			break
		}
		pub, pubErr := s.gtsPublicListing(listing)
		if pubErr != nil {
			s.log.Error("search exchanges projection failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", pubErr.Error()))
			s.writeError(w, r, unavailableError())
			return
		}
		out.Listings = append(out.Listings, pub)
	}
	if int64(len(listings)) > limit && len(out.Listings) > 0 {
		cursorText := encodeGTSCursor(out.Listings[len(out.Listings)-1].ListingID)
		out.NextCursor = &cursorText
	}
	s.writeJSON(w, r, http.StatusOK, out)
}

func (s *Server) readGTSListing(w http.ResponseWriter, r *http.Request, listingID string) {
	if !canonicalUUID(listingID) {
		s.writeError(w, r, notFoundError())
		return
	}
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	var listing gtsListingRow
	row := s.db.QueryRowContext(r.Context(),
		`SELECT `+gtsPublicListingColumns+` FROM gts_listings l
		 JOIN account_moderation m ON m.account_id = l.owner_account_id
		 WHERE l.id = ? AND l.state = 'open' AND l.creation_epoch = ? AND m.banned_at IS NULL`,
		listingID, s.meta.RecoveryEpoch)
	listing, err := scanGTSListingPublic(row)
	if errors.Is(err, sql.ErrNoRows) {
		s.writeError(w, r, notFoundError())
		return
	}
	if err != nil {
		s.log.Error("read exchange listing failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	pub, pubErr := s.gtsPublicListing(listing)
	if pubErr != nil {
		s.log.Error("read exchange listing projection failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", pubErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	s.writeJSON(w, r, http.StatusOK, pub)
}

type gtsStateWire struct {
	ListingID     string `json:"listing_id"`
	State         string `json:"state"`
	CreationEpoch string `json:"creation_epoch"`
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
	var ownCount, otherCount int
	if err := s.db.QueryRowContext(r.Context(),
		"SELECT COUNT(*) FROM playthroughs WHERE playthrough_id = ? AND account_id = ?",
		playthroughID, p.accountID).Scan(&ownCount); err != nil {
		s.log.Error("read own exchange status failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if err := s.db.QueryRowContext(r.Context(),
		"SELECT COUNT(*) FROM playthroughs WHERE playthrough_id = ? AND account_id <> ?",
		playthroughID, p.accountID).Scan(&otherCount); err != nil {
		s.log.Error("read own exchange status failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if ownCount == 0 && otherCount > 0 {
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

// --- unified transfer history ---

// Decision carries the stored bytes verbatim: for GTS entries
// that is the canonical encoded outcome whose digest the
// operation row retains, never a decode/re-encode round trip
// through an untyped tree.
type gtsTransferEntryWire struct {
	Kind              string         `json:"kind"`
	ResultingTradeSeq string         `json:"resulting_trade_seq"`
	Decision          jsontext.Value `json:"decision"`
}

type gtsTransfersResponse struct {
	Entries         []gtsTransferEntryWire `json:"entries"`
	CurrentTradeSeq string                 `json:"current_trade_seq"`
	ActiveTradeID   *string                `json:"active_trade_id"`
	GTSState        *gtsStateWire          `json:"gts_state"`
	// AttemptGeneration is the playthrough's current GTS
	// attempt generation, read with the head before escrow.
	AttemptGeneration string  `json:"attempt_generation"`
	NextAfter         *string `json:"next_after"`
}

func (s *Server) listGTSTransfers(w http.ResponseWriter, r *http.Request, playthroughID string) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	if !s.acquireDownloadSlot(w, r) {
		return
	}
	defer s.releaseDownloadSlot()
	if !canonicalUUID(playthroughID) {
		s.writeError(w, r, invalidRequest("playthrough_id must be a canonical UUID"))
		return
	}
	values := r.URL.Query()
	for key := range values {
		if key != "after" && key != "limit" {
			s.writeError(w, r, invalidRequest("unknown history parameter"))
			return
		}
	}
	after := int64(0)
	if _, present := values["after"]; present {
		parsed, valid := parseDecimalString(values.Get("after"))
		if !valid {
			s.writeError(w, r, invalidRequest("after must be a canonical decimal string"))
			return
		}
		after = parsed
	}
	limit := int64(50)
	if _, present := values["limit"]; present {
		parsed, valid := parseDecimalString(values.Get("limit"))
		if !valid || parsed < 1 || parsed > 50 {
			s.writeError(w, r, invalidRequest("limit must be between 1 and 50"))
			return
		}
		limit = parsed
	}
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		s.log.Error("list transfer history failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	// The history page is computed inside one coherent read
	// transaction and detached from it: the transaction ends
	// before anything is written, so response delivery never
	// extends the single-connection transaction.
	out, apiErr := func() (gtsTransfersResponse, *apiError) {
		defer func() { _ = tx.Rollback() }()
		var currentSeq, generation int64
		var active sql.NullString
		err = tx.QueryRowContext(ctx,
			"SELECT trade_seq, active_trade_id, gts_attempt_generation FROM playthroughs WHERE account_id = ? AND playthrough_id = ?",
			p.accountID, playthroughID).Scan(&currentSeq, &active, &generation)
		if errors.Is(err, sql.ErrNoRows) {
			return gtsTransfersResponse{}, notFoundError()
		}
		if err != nil {
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		// Scalar aggregate over the union proves the merged
		// history is exactly 1..currentSeq (an empty history is
		// valid when the head is 0): both the row count and the
		// distinct-sequence count must equal the head, with min 1
		// and max the head. UNION ALL (never UNION) keeps
		// cross-domain duplicates visible to COUNT DISTINCT
		// instead of collapsing them: a gap, a duplicate with a
		// compensating count, or an entry beyond the head all
		// fail this proof and close the read unavailable.
		var entryCount, distinctCount, minSeq, maxSeq int64
		err = tx.QueryRowContext(ctx,
			`SELECT COUNT(*), COUNT(DISTINCT seq), COALESCE(MIN(seq), 0), COALESCE(MAX(seq), 0)
			 FROM (
				SELECT resulting_trade_seq AS seq FROM trade_participants
				 WHERE account_id = ? AND playthrough_id = ? AND resulting_trade_seq IS NOT NULL
				UNION ALL
				SELECT resulting_seq AS seq FROM gts_operations
				 WHERE account_id = ? AND playthrough_id = ? AND resulting_seq IS NOT NULL)`,
			p.accountID, playthroughID, p.accountID, playthroughID).
			Scan(&entryCount, &distinctCount, &minSeq, &maxSeq)
		if err != nil {
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		if entryCount != currentSeq || distinctCount != currentSeq ||
			(currentSeq > 0 && (minSeq != 1 || maxSeq != currentSeq)) {
			s.log.Error("transfer history sequence conflict",
				slog.String("request_id", requestIDFrom(r)),
				slog.String("error", fmt.Sprintf("history count=%d distinct=%d min=%d max=%d for head %d",
					entryCount, distinctCount, minSeq, maxSeq, currentSeq)))
			return gtsTransfersResponse{}, unavailableError()
		}
		// One ordered, bounded page of identities from the same
		// union: each branch is limited on its indexed sequence
		// (the first `limit` candidates per domain always suffice
		// for the first `limit` merged entries) and the outer
		// LIMIT bounds the page. Decision payloads are fetched
		// below only for entries this page actually emits.
		type transferRef struct {
			seq   int64
			kind  string
			refID string
		}
		rows, err := tx.QueryContext(ctx,
			`SELECT seq, kind, ref_id FROM (
				SELECT seq, kind, ref_id FROM (
					SELECT resulting_trade_seq AS seq, 'direct_trade' AS kind, trade_id AS ref_id
					 FROM trade_participants
					 WHERE account_id = ? AND playthrough_id = ? AND resulting_trade_seq IS NOT NULL AND resulting_trade_seq > ?
					 ORDER BY resulting_trade_seq ASC LIMIT ?)
				UNION ALL
				SELECT seq, kind, ref_id FROM (
					SELECT resulting_seq AS seq, 'gts_' || kind AS kind, id AS ref_id
					 FROM gts_operations
					 WHERE account_id = ? AND playthrough_id = ? AND resulting_seq IS NOT NULL AND resulting_seq > ?
					 ORDER BY resulting_seq ASC LIMIT ?))
			 ORDER BY seq ASC LIMIT ?`,
			p.accountID, playthroughID, after, limit,
			p.accountID, playthroughID, after, limit,
			limit)
		if err != nil {
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		var refs []transferRef
		var scanErr error
		for rows.Next() {
			var ref transferRef
			if scanErr = rows.Scan(&ref.seq, &ref.kind, &ref.refID); scanErr != nil {
				break
			}
			refs = append(refs, ref)
		}
		rowErr := rows.Err()
		_ = rows.Close()
		if scanErr != nil {
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", scanErr.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		if rowErr != nil {
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", rowErr.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		stateInfo, stateFound, stateErr := gtsStateTx(ctx, tx, p.accountID, playthroughID, s.meta.RecoveryEpoch)
		if stateErr != nil {
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", stateErr.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		out := gtsTransfersResponse{
			Entries:           []gtsTransferEntryWire{},
			CurrentTradeSeq:   strconv.FormatInt(currentSeq, 10),
			AttemptGeneration: strconv.FormatInt(generation, 10),
		}
		if active.Valid {
			value := active.String
			out.ActiveTradeID = &value
		}
		if stateFound {
			out.GTSState = &gtsStateWire{ListingID: stateInfo.ListingID, State: stateInfo.State, CreationEpoch: stateInfo.CreationEpoch}
		}
		measure := func(entries []gtsTransferEntryWire, includeCursor bool) int {
			page := out
			page.Entries = entries
			page.NextAfter = nil
			if includeCursor {
				page.NextAfter = decimalStringPtr(9223372036854775807)
			}
			body, encErr := encodeReply(page)
			if encErr != nil {
				return int(maxOutcomeBodyLimit) + 1
			}
			return len(body)
		}
		var lastIncluded *int64
		hasMore := false
		// The aggregate proof above establishes contiguity; the
		// page assertion re-checks it cheaply at the point of
		// emission so a gap or duplicate can never be emitted
		// silently even if the proof is later changed.
		expectedSeq := after + 1
		for _, ref := range refs {
			if ref.seq != expectedSeq {
				s.log.Error("transfer history sequence conflict",
					slog.String("request_id", requestIDFrom(r)),
					slog.String("error", fmt.Sprintf("history page sequence %d, want %d", ref.seq, expectedSeq)))
				return gtsTransfersResponse{}, unavailableError()
			}
			expectedSeq++
			var decisionValue jsontext.Value
			if ref.kind == "direct_trade" {
				trade, loadErr := loadTradeWith(ctx, tx, ref.refID)
				if loadErr != nil {
					s.log.Error("list transfer history failed",
						slog.String("request_id", requestIDFrom(r)), slog.String("error", loadErr.Error()))
					return gtsTransfersResponse{}, unavailableError()
				}
				summaryBody, encErr := encodeReply(buildTradeSummary(trade, p.accountID, s.meta.RecoveryEpoch))
				if encErr != nil {
					s.log.Error("list transfer history failed",
						slog.String("request_id", requestIDFrom(r)), slog.String("error", encErr.Error()))
					return gtsTransfersResponse{}, unavailableError()
				}
				decisionValue = jsontext.Value(bytes.TrimSpace(summaryBody))
			} else {
				// Fetch the decision only for an entry this page
				// may emit, and verify it is the row the identity
				// page named.
				var kind string
				var decision []byte
				var decisionSHA []byte
				loadErr := tx.QueryRowContext(ctx,
					"SELECT kind, decision, decision_sha256 FROM gts_operations WHERE id = ?", ref.refID).Scan(&kind, &decision, &decisionSHA)
				if loadErr != nil {
					s.log.Error("list transfer history failed",
						slog.String("request_id", requestIDFrom(r)), slog.String("error", loadErr.Error()))
					return gtsTransfersResponse{}, unavailableError()
				}
				if "gts_"+kind != ref.kind {
					s.log.Error("transfer history kind conflict",
						slog.String("request_id", requestIDFrom(r)),
						slog.String("error", fmt.Sprintf("operation %s kind %s, want %s", ref.refID, kind, ref.kind)))
					return gtsTransfersResponse{}, unavailableError()
				}
				// Verify the stored bytes are exactly the
				// canonical encoding of the typed decision and
				// match the retained digest, then embed the
				// stored bytes themselves as raw JSON.
				var decoded gtsOutcomeWire
				if err := json.Unmarshal(decision, &decoded, json.RejectUnknownMembers(true)); err != nil {
					s.log.Error("list transfer history failed",
						slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
					return gtsTransfersResponse{}, unavailableError()
				}
				canonical, digestHex, encErr := encodeGTSOutcome(decoded)
				if encErr != nil || !bytes.Equal(bytes.TrimSpace(canonical), bytes.TrimSpace(decision)) || digestHex != hex.EncodeToString(decisionSHA) {
					s.log.Error("transfer history decision digest conflict",
						slog.String("request_id", requestIDFrom(r)),
						slog.String("error", fmt.Sprintf("operation %s decision does not match its canonical encoding/digest", ref.refID)))
					return gtsTransfersResponse{}, unavailableError()
				}
				decisionValue = jsontext.Value(bytes.TrimSpace(decision))
			}
			candidate := append(append([]gtsTransferEntryWire{}, out.Entries...), gtsTransferEntryWire{
				Kind:              ref.kind,
				ResultingTradeSeq: strconv.FormatInt(ref.seq, 10),
				Decision:          decisionValue,
			})
			if len(out.Entries) > 0 && measure(candidate, ref.seq < currentSeq) > int(maxOutcomeBodyLimit) {
				hasMore = true
				break
			}
			out.Entries = candidate
			seqCopy := ref.seq
			lastIncluded = &seqCopy
		}
		if lastIncluded != nil && *lastIncluded < currentSeq {
			hasMore = true
		}
		if hasMore && len(out.Entries) > 0 && lastIncluded != nil {
			out.NextAfter = decimalStringPtr(*lastIncluded)
		}
		return out, nil
	}()
	if apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	s.writeJSON(w, r, http.StatusOK, out)
}
