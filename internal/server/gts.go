package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"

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
	Species  *qualifiedRefInput `json:"species"`
	Form     *qualifiedRefInput `json:"form"`
	Level    *int               `json:"level"`
	Gender   *string            `json:"gender"`
	Shiny    *bool              `json:"shiny"`
	IsEgg    *bool              `json:"is_egg"`
	Nickname *string            `json:"nickname"`
	OTName   *string            `json:"ot_name"`
	HeldItem *qualifiedRefInput `json:"held_item"`
}

type gtsMonRequest struct {
	MonSchema            *string            `json:"mon_schema"`
	MonBase64            *string            `json:"mon_base64"`
	SHA256               *string            `json:"sha256"`
	Preview              *gtsPreviewRequest `json:"preview"`
	RequiredCapabilities []string           `json:"required_capabilities"`
}

type gtsWantedRequest struct {
	Species  *qualifiedRefInput `json:"species"`
	Gender   *string            `json:"gender"`
	MinLevel *int               `json:"min_level"`
	MaxLevel *int               `json:"max_level"`
}

type gtsDepositRequest struct {
	gtsCommonRequest
	ListingID             *string                    `json:"listing_id"`
	GameID                *string                    `json:"game_id"`
	Profile               *publicTrainerProfileInput `json:"profile"`
	Mon                   *gtsMonRequest             `json:"mon"`
	Wanted                *gtsWantedRequest          `json:"wanted"`
	SupportedCapabilities []string                   `json:"supported_capabilities"`
}

type gtsExchangeRequest struct {
	gtsCommonRequest
	Mon                   *gtsMonRequest `json:"mon"`
	OfferedSHA256         *string        `json:"offered_sha256"`
	SupportedCapabilities []string       `json:"supported_capabilities"`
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

// validateGTSMonFull validates a mon request and also returns the
// preview JSON and blob digest the deposit/exchange handlers persist,
// so neither handler re-marshals the preview or re-decodes the digest.
func validateGTSMonFull(req *gtsMonRequest) (gtsMonWire, []byte, []byte, []byte, error) {
	var wire gtsMonWire
	if req == nil || req.MonSchema == nil || req.MonBase64 == nil || req.SHA256 == nil || req.Preview == nil {
		return wire, nil, nil, nil, invalidRequest("mon_schema, mon_base64, sha256, and preview are required")
	}
	if *req.MonSchema != tradeRecordSchema {
		return wire, nil, nil, nil, invalidRequest("mon_schema is not supported")
	}
	raw, apiErr := decodeCanonicalBase64(*req.MonBase64, maxTradeRecordBytes)
	if apiErr != nil {
		return wire, nil, nil, nil, apiErr
	}
	if len(raw) == 0 {
		return wire, nil, nil, nil, invalidRequest("mon_base64 must not decode to empty bytes")
	}
	if err := checkBlobDigest(raw, *req.SHA256); err != nil {
		return wire, nil, nil, nil, err
	}
	required, capsErr := validateCapabilitySet(req.RequiredCapabilities, maxRecordCapabilities)
	if capsErr != nil {
		return wire, nil, nil, nil, capsErr
	}
	p := req.Preview
	if p.Species == nil || p.Form == nil || p.Level == nil || p.Gender == nil || p.Shiny == nil ||
		p.IsEgg == nil || p.Nickname == nil || p.OTName == nil || p.HeldItem == nil {
		return wire, nil, nil, nil, invalidRequest("all preview fields are required")
	}
	species, refErr := validateQualifiedRef(p.Species, 1, 493, false)
	if refErr != nil {
		return wire, nil, nil, nil, refErr
	}
	form, refErr := validateQualifiedRef(p.Form, 0, 31, true)
	if refErr != nil {
		return wire, nil, nil, nil, refErr
	}
	heldItem, refErr := validateQualifiedRef(p.HeldItem, 0, 65535, true)
	if refErr != nil {
		return wire, nil, nil, nil, refErr
	}
	for _, ref := range []qualifiedRef{species, form, heldItem} {
		if err := requireRefCapability(ref, required); err != nil {
			return wire, nil, nil, nil, err
		}
	}
	if *p.Level < 1 || *p.Level > 100 {
		return wire, nil, nil, nil, invalidRequest("preview level is out of range")
	}
	if !gtsPreviewGenders[*p.Gender] {
		return wire, nil, nil, nil, invalidRequest("preview gender is not supported")
	}
	if *p.IsEgg {
		return wire, nil, nil, nil, invalidRequest("an egg record cannot be exchanged")
	}
	if !validateGTSPreviewName(*p.Nickname) || !validateGTSPreviewName(*p.OTName) {
		return wire, nil, nil, nil, invalidRequest("preview names are malformed")
	}
	wire = gtsMonWire{
		MonSchema: *req.MonSchema,
		MonBase64: *req.MonBase64,
		SHA256:    *req.SHA256,
		Preview: gtsPreviewWire{
			Species:  species,
			Form:     form,
			Level:    *p.Level,
			Gender:   *p.Gender,
			Shiny:    *p.Shiny,
			IsEgg:    *p.IsEgg,
			Nickname: *p.Nickname,
			OTName:   *p.OTName,
			HeldItem: heldItem,
		},
		RequiredCapabilities: required,
	}
	previewJSON, err := json.Marshal(wire.Preview)
	if err != nil {
		return wire, nil, nil, nil, err
	}
	digestSum := sha256.Sum256(raw)
	return wire, raw, previewJSON, digestSum[:], nil
}

func validateGTSWanted(req *gtsWantedRequest) (gtsWantedWire, error) {
	var out gtsWantedWire
	if req == nil || req.Species == nil || req.Gender == nil || req.MinLevel == nil || req.MaxLevel == nil {
		return out, invalidRequest("wanted species, gender, min_level, and max_level are required")
	}
	species, refErr := validateQualifiedRef(req.Species, 1, 493, false)
	if refErr != nil {
		return out, refErr
	}
	if !gtsWantedGenders[*req.Gender] {
		return out, invalidRequest("wanted gender is not supported")
	}
	if *req.MinLevel < 1 || *req.MinLevel > 100 || *req.MaxLevel < 1 || *req.MaxLevel > 100 ||
		*req.MinLevel > *req.MaxLevel {
		return out, invalidRequest("wanted level range is impossible")
	}
	out = gtsWantedWire{Species: species, Gender: *req.Gender, MinLevel: *req.MinLevel, MaxLevel: *req.MaxLevel}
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
	ListingID                   string               `json:"listing_id"`
	State                       string               `json:"state"`
	CreationEpoch               string               `json:"creation_epoch"`
	GameID                      string               `json:"game_id"`
	Preview                     gtsPreviewWire       `json:"preview"`
	OfferedSHA256               string               `json:"offered_sha256"`
	OfferedRequiredCapabilities []string             `json:"offered_required_capabilities"`
	SellerCapabilities          []string             `json:"seller_capabilities"`
	Profile                     publicTrainerProfile `json:"profile"`
	Wanted                      gtsWantedWire        `json:"wanted"`
	CreatedAt                   string               `json:"created_at"`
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
	required, err := listing.offeredRequirements()
	if err != nil {
		return gtsPublicListingWire{}, err
	}
	sellerCaps, err := listing.sellerCapabilities()
	if err != nil {
		return gtsPublicListingWire{}, err
	}
	wanted, err := listing.wanted()
	if err != nil {
		return gtsPublicListingWire{}, err
	}
	return gtsPublicListingWire{
		ListingID:                   listing.id,
		State:                       listing.effectiveState(s.meta.RecoveryEpoch),
		CreationEpoch:               listing.creationEpoch,
		GameID:                      listing.gameID,
		Preview:                     preview,
		OfferedSHA256:               hex.EncodeToString(listing.offeredSHA),
		OfferedRequiredCapabilities: required,
		SellerCapabilities:          sellerCaps,
		Profile:                     listing.profile(),
		Wanted:                      wanted,
		CreatedAt:                   formatUnix(listing.createdAt),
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

type gtsStateWire struct {
	ListingID     string `json:"listing_id"`
	State         string `json:"state"`
	CreationEpoch string `json:"creation_epoch"`
}
