package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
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
	OperationID     *string `json:"operation_id"`
	CreationEpoch   *string `json:"creation_epoch"`
	PlaythroughID   *string `json:"playthrough_id"`
	TradeSeq        *string `json:"trade_seq"`
	LocalSaveSHA256 *string `json:"local_save_sha256"`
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

type gtsProfileRequest struct {
	GameID      *string `json:"game_id"`
	TrainerName *string `json:"trainer_name"`
	AvatarID    *string `json:"avatar_id"`
	Language    *string `json:"language"`
	Country     *int    `json:"country"`
	Region      *int    `json:"region"`
}

type gtsWantedRequest struct {
	Species  *int    `json:"species"`
	Gender   *string `json:"gender"`
	MinLevel *int    `json:"min_level"`
	MaxLevel *int    `json:"max_level"`
}

type gtsDepositRequest struct {
	gtsCommonRequest
	ListingID *string            `json:"listing_id"`
	GameID    *string            `json:"game_id"`
	Profile   *gtsProfileRequest `json:"profile"`
	Mon       *gtsMonRequest     `json:"mon"`
	Wanted    *gtsWantedRequest  `json:"wanted"`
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
}

type gtsAppliedRequest struct {
	DecisionSHA256           *string `json:"decision_sha256"`
	TradeSeq                 *string `json:"trade_seq"`
	ResultingLocalSaveSHA256 *string `json:"resulting_local_save_sha256"`
}

type validatedGTSOperation struct {
	operationID     string
	creationEpoch   string
	playthroughID   string
	expectedSeq     int64
	localSaveSHA256 string
}

func validateGTSCommon(common gtsCommonRequest) (validatedGTSOperation, error) {
	var out validatedGTSOperation
	if common.OperationID == nil || common.CreationEpoch == nil || common.PlaythroughID == nil ||
		common.TradeSeq == nil || common.LocalSaveSHA256 == nil {
		return out, invalidRequest("operation_id, creation_epoch, playthrough_id, trade_seq, and local_save_sha256 are required")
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
	if !validSHA256Hex(*common.LocalSaveSHA256) {
		return out, invalidRequest("local_save_sha256 must be lowercase hex")
	}
	out = validatedGTSOperation{
		operationID:     *common.OperationID,
		creationEpoch:   *common.CreationEpoch,
		playthroughID:   *common.PlaythroughID,
		expectedSeq:     seq,
		localSaveSHA256: *common.LocalSaveSHA256,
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

func validateGTSProfile(req *gtsProfileRequest) (gtsProfileWire, error) {
	var out gtsProfileWire
	if req == nil || req.GameID == nil || req.TrainerName == nil || req.AvatarID == nil ||
		req.Language == nil || req.Country == nil || req.Region == nil {
		return out, invalidRequest("all profile fields are required")
	}
	if !giftGames[*req.GameID] {
		return out, invalidRequest("profile game_id is not supported")
	}
	if !validateDisplayName(*req.TrainerName, 1) {
		return out, invalidRequest("profile trainer_name is malformed")
	}
	if !validOnlineIdentifier(*req.AvatarID) {
		return out, invalidRequest("profile avatar_id is malformed")
	}
	if !giftLanguages[*req.Language] {
		return out, invalidRequest("profile language is not supported")
	}
	if *req.Country < 0 || *req.Country > 255 || *req.Region < 0 || *req.Region > 255 {
		return out, invalidRequest("profile country and region are out of range")
	}
	out = gtsProfileWire{
		GameID:      *req.GameID,
		TrainerName: *req.TrainerName,
		AvatarID:    *req.AvatarID,
		Language:    *req.Language,
		Country:     *req.Country,
		Region:      *req.Region,
	}
	return out, nil
}

// gtsMutationPreamble authenticates and admits one bounded
// mutation body, returning the exact bytes for digesting.
func (s *Server) gtsMutationPreamble(w http.ResponseWriter, r *http.Request) (principal, []byte, func(), bool) {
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
	rawBody, err := readRawBody(w, r, gtsOperationBodyLimit)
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

func (s *Server) gtsNewOutcome(operationID, kind, playthroughID string, listingID *string, expected int64, localSaveSHA string, requestHash []byte, outgoing, incoming *gtsMonWire) ([]byte, string, error) {
	resulting := strconv.FormatInt(expected+1, 10)
	expectedText := strconv.FormatInt(expected, 10)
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
		LocalSaveSHA256:   &localSaveSHA,
		RequestSHA256:     hex.EncodeToString(requestHash),
		Outgoing:          outgoing,
		Incoming:          incoming,
	}
	return encodeGTSOutcome(outcome)
}

func (s *Server) createGTSListing(w http.ResponseWriter, r *http.Request) {
	p, rawBody, releaseUpload, ok := s.gtsMutationPreamble(w, r)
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
	if req.GameID == nil || !giftGames[*req.GameID] {
		s.writeError(w, r, invalidRequest("game_id is not supported"))
		return
	}
	profile, err := validateGTSProfile(req.Profile)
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
		if err := s.ensurePlaythroughTx(ctx, tx, p.accountID, common.playthroughID); err != nil {
			return 0, nil, err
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
			common.expectedSeq, common.localSaveSHA256, requestHash, &mon, nil)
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
	p, rawBody, releaseUpload, ok := s.gtsMutationPreamble(w, r)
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
		if err := s.ensurePlaythroughTx(ctx, tx, p.accountID, common.playthroughID); err != nil {
			return 0, nil, err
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
			common.expectedSeq, common.localSaveSHA256, requestHash, &mon, &offeredMon)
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
	p, rawBody, releaseUpload, ok := s.gtsMutationPreamble(w, r)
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
			common.expectedSeq, common.localSaveSHA256, requestHash, outgoing, incoming)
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

func (s *Server) cancelGTSOperation(w http.ResponseWriter, r *http.Request, operationID string) {
	if !canonicalUUID(operationID) {
		s.writeError(w, r, notFoundError())
		return
	}
	p, rawBody, releaseUpload, ok := s.gtsMutationPreamble(w, r)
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
		!canonicalUUID(*req.CreationEpoch) || !canonicalUUID(*req.PlaythroughID) || !validSHA256Hex(*req.RequestSHA256) {
		s.writeError(w, r, invalidRequest("creation_epoch, playthrough_id, and request_sha256 are required"))
		return
	}
	if r.Header.Get("Idempotency-Key") != operationID {
		s.writeError(w, r, invalidRequest("Idempotency-Key must equal the operation id"))
		return
	}
	requestHash, _ := hex.DecodeString(*req.RequestSHA256)
	budget := storageBudget(s.cfg.StorageBudgetBytes)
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
		if err := s.ensurePlaythroughTx(ctx, tx, p.accountID, *req.PlaythroughID); err != nil {
			return 0, nil, err
		}
		if err := s.gtsOperationSlotAvailableTx(ctx, tx, p.accountID, 1); err != nil {
			return 0, nil, err
		}
		outcome := gtsOutcomeWire{
			OperationID:   operationID,
			Kind:          gtsKindAbort,
			State:         gtsStateAborted,
			PlaythroughID: *req.PlaythroughID,
			ServiceID:     s.meta.ServiceID,
			CreationEpoch: s.meta.RecoveryEpoch,
			RequestSHA256: *req.RequestSHA256,
		}
		decision, digestHex, err := encodeGTSOutcome(outcome)
		if err != nil {
			return 0, nil, err
		}
		digestBytes, _ := hex.DecodeString(digestHex)
		now := s.now().Unix()
		if err := insertGTSOperationTx(ctx, tx, gtsOperationRow{
			id: operationID, accountID: p.accountID, playthroughID: *req.PlaythroughID,
			creationEpoch: s.meta.RecoveryEpoch, kind: gtsKindAbort,
			requestSHA: requestHash, state: gtsStateAborted,
			decision: decision, decisionSHA: digestBytes, createdAt: now,
		}); err != nil {
			return 0, nil, err
		}
		if err := s.checkQuotasTx(ctx, tx, p.accountID, budget); err != nil {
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
	p, rawBody, releaseUpload, ok := s.gtsMutationPreamble(w, r)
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
	ListingID     string         `json:"listing_id"`
	State         string         `json:"state"`
	CreationEpoch string         `json:"creation_epoch"`
	GameID        string         `json:"game_id"`
	Preview       gtsPreviewWire `json:"preview"`
	Profile       gtsProfileWire `json:"profile"`
	Wanted        gtsWantedWire  `json:"wanted"`
	CreatedAt     string         `json:"created_at"`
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
	return gtsPublicListingWire{
		ListingID:     listing.id,
		State:         listing.effectiveState(s.meta.RecoveryEpoch),
		CreationEpoch: listing.creationEpoch,
		GameID:        listing.gameID,
		Preview:       preview,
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

func gtsAliasedColumns(alias string) string {
	parts := strings.Split(gtsListingColumns, ",")
	for i := range parts {
		parts[i] = alias + "." + strings.TrimSpace(parts[i])
	}
	return strings.Join(parts, ", ")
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
	query := `SELECT ` + gtsAliasedColumns("l") + ` FROM gts_listings l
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
		listing, scanErr := scanGTSListing(rows)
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
		`SELECT `+gtsAliasedColumns("l")+` FROM gts_listings l
		 JOIN account_moderation m ON m.account_id = l.owner_account_id
		 WHERE l.id = ? AND l.state = 'open' AND l.creation_epoch = ? AND m.banned_at IS NULL`,
		listingID, s.meta.RecoveryEpoch)
	listing, err := scanGTSListing(row)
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

type gtsTransferEntryWire struct {
	Kind              string `json:"kind"`
	ResultingTradeSeq string `json:"resulting_trade_seq"`
	Decision          any    `json:"decision"`
}

type gtsTransfersResponse struct {
	Entries         []gtsTransferEntryWire `json:"entries"`
	CurrentTradeSeq string                 `json:"current_trade_seq"`
	ActiveTradeID   *string                `json:"active_trade_id"`
	GTSState        *gtsStateWire          `json:"gts_state"`
	NextAfter       *string                `json:"next_after"`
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
		var currentSeq int64
		var active sql.NullString
		err = tx.QueryRowContext(ctx,
			"SELECT trade_seq, active_trade_id FROM playthroughs WHERE account_id = ? AND playthrough_id = ?",
			p.accountID, playthroughID).Scan(&currentSeq, &active)
		if errors.Is(err, sql.ErrNoRows) {
			return gtsTransfersResponse{}, notFoundError()
		}
		if err != nil {
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		// Sequence-only scan first: verify the merged history is
		// exactly 1..currentSeq without loading decision blobs for
		// entries outside the requested page. A gap or duplicate is
		// an invariant failure, never a silently shortened history.
		// Rows are fully consumed and closed before any follow-up
		// query on the one connection.
		scanSeqs := func(query string) ([]int64, error) {
			rows, err := tx.QueryContext(ctx, query, p.accountID, playthroughID)
			if err != nil {
				return nil, err
			}
			var seqs []int64
			for rows.Next() {
				var seq int64
				if scanErr := rows.Scan(&seq); scanErr != nil {
					_ = rows.Close()
					return nil, scanErr
				}
				seqs = append(seqs, seq)
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if err := rows.Close(); err != nil {
				return nil, err
			}
			return seqs, nil
		}
		seqFilter := `WHERE account_id = ? AND playthrough_id = ? AND resulting_trade_seq IS NOT NULL`
		directSeqs, seqErr := scanSeqs(`SELECT resulting_trade_seq FROM trade_participants ` + seqFilter + ` ORDER BY resulting_trade_seq ASC`)
		if seqErr != nil {
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", seqErr.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		gtsSeqs, seqErr := scanSeqs(`SELECT resulting_seq FROM gts_operations WHERE account_id = ? AND playthrough_id = ? AND resulting_seq IS NOT NULL ORDER BY resulting_seq ASC`)
		if seqErr != nil {
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", seqErr.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		mergedSeqs := make([]int64, 0, len(directSeqs)+len(gtsSeqs))
		di, gi := 0, 0
		for di < len(directSeqs) || gi < len(gtsSeqs) {
			switch {
			case gi >= len(gtsSeqs) || (di < len(directSeqs) && directSeqs[di] < gtsSeqs[gi]):
				mergedSeqs = append(mergedSeqs, directSeqs[di])
				di++
			case di >= len(directSeqs) || gtsSeqs[gi] < directSeqs[di]:
				mergedSeqs = append(mergedSeqs, gtsSeqs[gi])
				gi++
			default:
				s.log.Error("transfer history sequence conflict",
					slog.String("request_id", requestIDFrom(r)),
					slog.String("error", fmt.Sprintf("duplicate resulting sequence %d", directSeqs[di])))
				return gtsTransfersResponse{}, unavailableError()
			}
		}
		if int64(len(mergedSeqs)) != currentSeq {
			s.log.Error("transfer history sequence conflict",
				slog.String("request_id", requestIDFrom(r)),
				slog.String("error", fmt.Sprintf("history has %d entries for head %d", len(mergedSeqs), currentSeq)))
			return gtsTransfersResponse{}, unavailableError()
		}
		for idx, seq := range mergedSeqs {
			if seq != int64(idx)+1 {
				s.log.Error("transfer history sequence conflict",
					slog.String("request_id", requestIDFrom(r)),
					slog.String("error", fmt.Sprintf("history sequence %d at position %d", seq, idx+1)))
				return gtsTransfersResponse{}, unavailableError()
			}
		}
		// Load full rows only for the (after, hi] window this page
		// can emit; decision blobs outside it stay in the database.
		hi := currentSeq
		if after < currentSeq && limit < currentSeq-after {
			hi = after + limit
		}
		type directRef struct {
			seq     int64
			tradeID string
		}
		var directRefs []directRef
		rows, err := tx.QueryContext(ctx,
			`SELECT resulting_trade_seq, trade_id FROM trade_participants
		 WHERE account_id = ? AND playthrough_id = ? AND resulting_trade_seq IS NOT NULL
		 AND resulting_trade_seq > ? AND resulting_trade_seq <= ?
		 ORDER BY resulting_trade_seq ASC`,
			p.accountID, playthroughID, after, hi)
		if err != nil {
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		for rows.Next() {
			var ref directRef
			if scanErr := rows.Scan(&ref.seq, &ref.tradeID); scanErr != nil {
				_ = rows.Close()
				s.log.Error("list transfer history failed",
					slog.String("request_id", requestIDFrom(r)), slog.String("error", scanErr.Error()))
				return gtsTransfersResponse{}, unavailableError()
			}
			directRefs = append(directRefs, ref)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		if err := rows.Close(); err != nil {
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		type gtsRef struct {
			seq      int64
			kind     string
			decision []byte
		}
		var gtsRefs []gtsRef
		rows, err = tx.QueryContext(ctx,
			`SELECT resulting_seq, kind, decision FROM gts_operations
		 WHERE account_id = ? AND playthrough_id = ? AND resulting_seq IS NOT NULL
		 AND resulting_seq > ? AND resulting_seq <= ?
		 ORDER BY resulting_seq ASC`,
			p.accountID, playthroughID, after, hi)
		if err != nil {
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		for rows.Next() {
			var ref gtsRef
			if scanErr := rows.Scan(&ref.seq, &ref.kind, &ref.decision); scanErr != nil {
				_ = rows.Close()
				s.log.Error("list transfer history failed",
					slog.String("request_id", requestIDFrom(r)), slog.String("error", scanErr.Error()))
				return gtsTransfersResponse{}, unavailableError()
			}
			ref.decision = append([]byte(nil), ref.decision...)
			gtsRefs = append(gtsRefs, ref)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		if err := rows.Close(); err != nil {
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		// The window merge cannot duplicate or gap: the sequence
		// scan above already proved the full merged history.
		type mergedEntry struct {
			seq      int64
			kind     string
			tradeID  string
			decision []byte
		}
		merged := make([]mergedEntry, 0, len(directRefs)+len(gtsRefs))
		di, gi = 0, 0
		for di < len(directRefs) || gi < len(gtsRefs) {
			if gi >= len(gtsRefs) || (di < len(directRefs) && directRefs[di].seq < gtsRefs[gi].seq) {
				merged = append(merged, mergedEntry{seq: directRefs[di].seq, kind: "direct_trade", tradeID: directRefs[di].tradeID})
				di++
			} else {
				merged = append(merged, mergedEntry{seq: gtsRefs[gi].seq, kind: "gts_" + gtsRefs[gi].kind, decision: gtsRefs[gi].decision})
				gi++
			}
		}
		stateInfo, stateFound, stateErr := gtsStateTx(ctx, tx, p.accountID, playthroughID, s.meta.RecoveryEpoch)
		if stateErr != nil {
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", stateErr.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		out := gtsTransfersResponse{
			Entries:         []gtsTransferEntryWire{},
			CurrentTradeSeq: strconv.FormatInt(currentSeq, 10),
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
		for _, entry := range merged {
			if entry.seq <= after {
				continue
			}
			if int64(len(out.Entries)) >= limit {
				hasMore = true
				break
			}
			var decisionValue any
			if entry.kind == "direct_trade" {
				trade, loadErr := loadTradeWith(ctx, tx, entry.tradeID)
				if loadErr != nil {
					s.log.Error("list transfer history failed",
						slog.String("request_id", requestIDFrom(r)), slog.String("error", loadErr.Error()))
					return gtsTransfersResponse{}, unavailableError()
				}
				decisionValue = buildTradeSummary(trade, p.accountID, s.meta.RecoveryEpoch)
			} else {
				if err := json.Unmarshal(entry.decision, &decisionValue); err != nil {
					s.log.Error("list transfer history failed",
						slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
					return gtsTransfersResponse{}, unavailableError()
				}
			}
			candidate := append(append([]gtsTransferEntryWire{}, out.Entries...), gtsTransferEntryWire{
				Kind:              entry.kind,
				ResultingTradeSeq: strconv.FormatInt(entry.seq, 10),
				Decision:          decisionValue,
			})
			if len(out.Entries) > 0 && measure(candidate, entry.seq < currentSeq) > int(maxOutcomeBodyLimit) {
				hasMore = true
				break
			}
			out.Entries = candidate
			seqCopy := entry.seq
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
