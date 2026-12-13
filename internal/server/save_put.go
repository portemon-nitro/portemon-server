package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxPayloadBytes      = 8 << 20
	maxLiveHeads         = 20
	maxPlaythroughIDs    = 1024
	retainedRevisions    = 5
	savePUTBodyLimit     = 12 << 20
	defaultSaveListLimit = 100
)

// tradeHead is the durable per-playthrough trade checkpoint.
type tradeHead struct {
	tradeSeq      int64
	activeTradeID *string
}

type saveMetadataIn struct {
	Title           *string `json:"title"`
	PlayerName      *string `json:"player_name"`
	PlayTimeSeconds *string `json:"play_time_seconds"`
}

type storedSaveMetadata struct {
	Title           string `json:"title"`
	PlayerName      string `json:"player_name"`
	PlayTimeSeconds string `json:"play_time_seconds"`
}

type savePutRequest struct {
	BaseRevision         *string         `json:"base_revision"`
	TradeSeq             *string         `json:"trade_seq"`
	GameID               *string         `json:"game_id"`
	SaveSchema           *string         `json:"save_schema"`
	PayloadCodec         *string         `json:"payload_codec"`
	PayloadBase64        *string         `json:"payload_base64"`
	SHA256               *string         `json:"sha256"`
	Metadata             *saveMetadataIn `json:"metadata"`
	RequiredCapabilities *[]string       `json:"required_capabilities"`
}

type saveDeleteRequest struct {
	BaseRevision *string `json:"base_revision"`
	TradeSeq     *string `json:"trade_seq"`
}

type savePutResponseBody struct {
	SaveID   string `json:"save_id"`
	Revision string `json:"revision"`
	SHA256   string `json:"sha256,omitempty"`
	TradeSeq string `json:"trade_seq,omitempty"`
	Deleted  bool   `json:"deleted,omitempty"`
}

type onlineStateResponse struct {
	PlaythroughID string        `json:"playthrough_id"`
	TradeSeq      string        `json:"trade_seq"`
	ActiveTradeID *string       `json:"active_trade_id"`
	GTSState      *gtsStateWire `json:"gts_state"`
	// AttemptGeneration is the playthrough's current GTS
	// attempt generation: the value a journaled operation
	// must carry, read alongside the trade head before escrow.
	AttemptGeneration string `json:"attempt_generation"`
	RecoveryEpoch     string `json:"recovery_epoch"`
}

type saveRecordResponse struct {
	SaveID       string              `json:"save_id"`
	Revision     string              `json:"revision"`
	Deleted      bool                `json:"deleted"`
	GameID       *string             `json:"game_id,omitempty"`
	SaveSchema   *string             `json:"save_schema,omitempty"`
	PayloadCodec *string             `json:"payload_codec,omitempty"`
	SHA256       *string             `json:"sha256,omitempty"`
	Metadata     *storedSaveMetadata `json:"metadata,omitempty"`
	TradeSeq     *string             `json:"trade_seq,omitempty"`
	UpdatedAt    string              `json:"updated_at"`
	DeviceID     *string             `json:"device_id,omitempty"`
	// RequiredCapabilities is the revision's own validated set;
	// a present empty set encodes as an explicit [] while a
	// tombstone's nil set omits the member entirely.
	RequiredCapabilities capabilityList `json:"required_capabilities,omitzero"`
}

type saveViewResponse struct {
	saveRecordResponse
	PayloadBase64 string               `json:"payload_base64"`
	OnlineState   *onlineStateResponse `json:"online_state"`
}

type saveListResponse struct {
	Saves         []saveRecordResponse `json:"saves"`
	NextAfter     *string              `json:"next_after"`
	RecoveryEpoch string               `json:"recovery_epoch"`
}

type saveVersionsResponse struct {
	Versions []saveRecordResponse `json:"versions"`
}

type validatedSavePut struct {
	baseRevision int64
	tradeSeq     int64
	gameID       string
	saveSchema   string
	payloadCodec string
	payload      []byte
	shaHex       string
	digest       []byte
	metadata     storedSaveMetadata
	// requiredCapabilities is the detached validated set for this
	// revision; capabilitiesJSON is its canonical compact encoding
	// stored with the version row.
	requiredCapabilities []string
	capabilitiesJSON     []byte
}

func validateSavePut(req savePutRequest) (validatedSavePut, error) {
	var out validatedSavePut
	if req.BaseRevision == nil || req.TradeSeq == nil || req.GameID == nil || req.SaveSchema == nil ||
		req.PayloadCodec == nil || req.PayloadBase64 == nil || req.SHA256 == nil || req.Metadata == nil ||
		req.RequiredCapabilities == nil {
		return out, invalidRequest("all save fields are required")
	}
	capabilities, capsErr := validateCapabilitySet(*req.RequiredCapabilities, maxCapabilities)
	if capsErr != nil {
		return out, capsErr
	}
	capabilitiesJSON, capsErr := json.Marshal(capabilities)
	if capsErr != nil {
		return out, capsErr
	}
	base, ok := parseDecimalString(*req.BaseRevision)
	if !ok {
		return out, invalidRequest("base_revision must be a canonical decimal string")
	}
	tradeSeq, ok := parseDecimalString(*req.TradeSeq)
	if !ok {
		return out, invalidRequest("trade_seq must be a canonical decimal string")
	}
	if !validOpaqueIdentifier(*req.GameID) || !validOpaqueIdentifier(*req.SaveSchema) || !validOpaqueIdentifier(*req.PayloadCodec) {
		return out, invalidRequest("identifiers must be 1-96 characters from the permitted set")
	}
	if !validSHA256Hex(*req.SHA256) {
		return out, invalidRequest("sha256 must be lowercase hex")
	}
	// Strict still ignores CR/LF like StdEncoding; reject them explicitly
	// to preserve the old canonical re-encode equality check.
	if strings.ContainsAny(*req.PayloadBase64, "\r\n") {
		return out, invalidRequest("payload_base64 must be canonical padded base64")
	}
	payload, err := base64.StdEncoding.Strict().DecodeString(*req.PayloadBase64)
	if err != nil {
		return out, invalidRequest("payload_base64 must be canonical padded base64")
	}
	if len(payload) > maxPayloadBytes {
		return out, payloadTooLargeError()
	}
	sum := sha256.Sum256(payload)
	if hex.EncodeToString(sum[:]) != *req.SHA256 {
		return out, newAPIError(http.StatusUnprocessableEntity, "hash_mismatch", "payload digest does not match sha256", false)
	}
	digest, err := hex.DecodeString(*req.SHA256)
	if err != nil {
		return out, invalidRequest("sha256 must be lowercase hex")
	}
	meta := req.Metadata
	if meta.Title == nil || meta.PlayerName == nil || meta.PlayTimeSeconds == nil {
		return out, invalidRequest("all metadata fields are required")
	}
	if !utf8.ValidString(*meta.Title) || utf8.RuneCountInString(*meta.Title) > 64 {
		return out, invalidRequest("metadata title is too long")
	}
	if !utf8.ValidString(*meta.PlayerName) || utf8.RuneCountInString(*meta.PlayerName) > 32 {
		return out, invalidRequest("metadata player_name is too long")
	}
	if _, ok := parseDecimalString(*meta.PlayTimeSeconds); !ok {
		return out, invalidRequest("play_time_seconds must be a canonical decimal string")
	}
	out = validatedSavePut{
		baseRevision: base,
		tradeSeq:     tradeSeq,
		gameID:       *req.GameID,
		saveSchema:   *req.SaveSchema,
		payloadCodec: *req.PayloadCodec,
		payload:      payload,
		shaHex:       *req.SHA256,
		digest:       digest,
		metadata: storedSaveMetadata{
			Title:           *meta.Title,
			PlayerName:      *meta.PlayerName,
			PlayTimeSeconds: *meta.PlayTimeSeconds,
		},
		requiredCapabilities: capabilities,
		capabilitiesJSON:     capabilitiesJSON,
	}
	return out, nil
}

func (s *Server) putSave(w http.ResponseWriter, r *http.Request, saveID string) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.requireEpoch(w, r) {
		return
	}
	if !canonicalUUID(saveID) {
		s.writeError(w, r, invalidRequest("save_id must be a canonical UUID"))
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if !canonicalUUID(key) {
		s.writeError(w, r, invalidRequest("Idempotency-Key must be a canonical UUID"))
		return
	}
	if !s.saveUploadAllowed(w, r, p) {
		return
	}
	select {
	case s.uploadSem <- struct{}{}:
		defer func() { <-s.uploadSem }()
	default:
		w.Header().Set("Retry-After", "5")
		s.writeError(w, r, newAPIError(http.StatusServiceUnavailable, "upload_busy", "too many uploads are in flight", true))
		return
	}
	rawBody, err := readRawBody(w, r, savePUTBodyLimit)
	if err != nil {
		// Read errors after admission are reported before any state
		// change; typed transport errors pass through unchanged.
		var apiErr *apiError
		if errors.As(err, &apiErr) {
			s.writeError(w, r, err)
		} else {
			s.writeError(w, r, invalidRequest("request body could not be read"))
		}
		return
	}
	var req savePutRequest
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := validateSavePut(req)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	metadataJSON, err := json.Marshal(env.metadata)
	if err != nil {
		s.writeMutationReply(w, r, mutationReply{}, err)
		return
	}
	reply, writeErr := s.writeOnce(r.Context(), p, http.MethodPut, r.URL.Path, key, rawBody, receiptFull, func(tx *sql.Tx) (mutationReply, error) {
		ctx := r.Context()
		// A new version grows the files by up to the payload plus
		// its capability metadata; charge that worst case against
		// the reserve before any insert (the in-transaction quota
		// check below re-checks against the live filesystem as the
		// WAL grows).
		if err := s.checkPhysicalReserveFor(int64(len(env.payload) + len(env.capabilitiesJSON))); err != nil {
			return mutationReply{}, err
		}
		if err := s.ensurePlaythroughTx(ctx, tx, p.accountID, saveID); err != nil {
			return mutationReply{}, err
		}
		currentRevision, deleted, headErr := s.checkSaveMutationHeadTx(ctx, tx, p, saveID, env.tradeSeq)
		now := time.Now().Unix()
		// The reply is returned to writeOnce, whose single
		// admission pass covers the final save growth plus the
		// pending full receipt together.
		finish := func(revisionText string) (mutationReply, error) {
			body, encErr := encodeReply(savePutResponseBody{
				SaveID:   saveID,
				Revision: revisionText,
				SHA256:   env.shaHex,
				TradeSeq: strconv.FormatInt(env.tradeSeq, 10),
			})
			if encErr != nil {
				return mutationReply{}, encErr
			}
			return mutationReply{status: http.StatusOK, body: body}, nil
		}
		if errors.Is(headErr, sql.ErrNoRows) {
			if env.baseRevision != 0 {
				return mutationReply{}, revisionConflictError()
			}
			var liveHeads int
			if err := tx.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM save_heads WHERE account_id = ? AND deleted = 0", p.accountID).Scan(&liveHeads); err != nil {
				return mutationReply{}, err
			}
			if liveHeads >= maxLiveHeads {
				return mutationReply{}, quotaError("live save limit reached")
			}
			if _, execErr := tx.ExecContext(ctx,
				"INSERT INTO save_heads (account_id, save_id, revision, deleted, updated_at) VALUES (?, ?, 1, 0, ?)",
				p.accountID, saveID, now); execErr != nil {
				return mutationReply{}, execErr
			}
			if err := insertSaveVersionTx(ctx, tx, p.accountID, saveID, 1, env, metadataJSON, p.deviceID, now); err != nil {
				return mutationReply{}, err
			}
			if err := pruneSaveVersionsTx(ctx, tx, p.accountID, saveID, 1); err != nil {
				return mutationReply{}, err
			}
			return finish("1")
		}
		if headErr != nil {
			return mutationReply{}, headErr
		}
		if deleted == 1 {
			return mutationReply{}, conflictError("save_deleted", "save has been deleted")
		}
		if env.baseRevision != currentRevision {
			return mutationReply{}, revisionConflictError()
		}
		if currentRevision == math.MaxInt64 {
			return mutationReply{}, revisionConflictError()
		}
		newRevision := currentRevision + 1
		if err := insertSaveVersionTx(ctx, tx, p.accountID, saveID, newRevision, env, metadataJSON, p.deviceID, now); err != nil {
			return mutationReply{}, err
		}
		if err := pruneSaveVersionsTx(ctx, tx, p.accountID, saveID, newRevision); err != nil {
			return mutationReply{}, err
		}
		if err := advanceSaveHeadTx(ctx, tx, p.accountID, saveID, currentRevision, newRevision, false, now); err != nil {
			return mutationReply{}, err
		}
		return finish(strconv.FormatInt(newRevision, 10))
	})
	s.writeMutationReply(w, r, reply, writeErr)
}

func (s *Server) deleteSave(w http.ResponseWriter, r *http.Request, saveID string) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.requireEpoch(w, r) {
		return
	}
	if !canonicalUUID(saveID) {
		s.writeError(w, r, invalidRequest("save_id must be a canonical UUID"))
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if !canonicalUUID(key) {
		s.writeError(w, r, invalidRequest("Idempotency-Key must be a canonical UUID"))
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req saveDeleteRequest
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.BaseRevision == nil || req.TradeSeq == nil {
		s.writeError(w, r, invalidRequest("base_revision and trade_seq are required"))
		return
	}
	baseRevision, ok := parseDecimalString(*req.BaseRevision)
	if !ok {
		s.writeError(w, r, invalidRequest("base_revision must be a canonical decimal string"))
		return
	}
	tradeSeq, ok := parseDecimalString(*req.TradeSeq)
	if !ok {
		s.writeError(w, r, invalidRequest("trade_seq must be a canonical decimal string"))
		return
	}
	reply, writeErr := s.writeOnce(r.Context(), p, http.MethodDelete, r.URL.Path, key, rawBody, receiptReclamation, func(tx *sql.Tx) (mutationReply, error) {
		ctx := r.Context()
		if err := s.checkSaveTradeHeadTx(ctx, tx, p, saveID, tradeSeq); errors.Is(err, sql.ErrNoRows) {
			return mutationReply{}, notFoundError()
		} else if err != nil {
			return mutationReply{}, err
		}
		var outstandingListings int
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM gts_listings WHERE owner_account_id = ? AND owner_playthrough_id = ? AND state IN ('open', 'fulfilled')",
			p.accountID, saveID).Scan(&outstandingListings); err != nil {
			return mutationReply{}, err
		}
		if outstandingListings > 0 {
			return mutationReply{}, conflictError("gts_deposit_exists", "an outstanding listing blocks save deletion")
		}
		currentRevision, deleted, err := saveHeadTx(ctx, tx, p.accountID, saveID)
		if errors.Is(err, sql.ErrNoRows) {
			return mutationReply{}, notFoundError()
		}
		if err != nil {
			return mutationReply{}, err
		}
		if deleted == 1 {
			return mutationReply{}, conflictError("save_deleted", "save has been deleted")
		}
		if baseRevision != currentRevision || currentRevision == math.MaxInt64 {
			return mutationReply{}, revisionConflictError()
		}
		newRevision := currentRevision + 1
		now := time.Now().Unix()
		if _, execErr := tx.ExecContext(ctx,
			"DELETE FROM save_versions WHERE account_id = ? AND save_id = ?", p.accountID, saveID); execErr != nil {
			return mutationReply{}, execErr
		}
		if err := advanceSaveHeadTx(ctx, tx, p.accountID, saveID, currentRevision, newRevision, true, now); err != nil {
			return mutationReply{}, err
		}
		body, encErr := encodeReply(savePutResponseBody{
			SaveID:   saveID,
			Revision: strconv.FormatInt(newRevision, 10),
			Deleted:  true,
		})
		if encErr != nil {
			return mutationReply{}, encErr
		}
		return mutationReply{status: http.StatusOK, body: body}, nil
	})
	s.writeMutationReply(w, r, reply, writeErr)
}

// checkSaveTradeHeadTx guards the trade checkpoint for a save
// mutation: no pending trade, the caller's trade sequence is
// the current head, and no indeterminate GTS operation is
// unresolved for the playthrough.
func (s *Server) checkSaveTradeHeadTx(ctx context.Context, tx *sql.Tx, p principal, saveID string, tradeSeq int64) error {
	head, err := tradeHeadTx(ctx, tx, p.accountID, saveID)
	if err != nil {
		return err
	}
	if head.activeTradeID != nil {
		return conflictError("trade_pending", "a trade is pending for this playthrough")
	}
	if head.tradeSeq != tradeSeq {
		return tradeHistoryConflictError(head)
	}
	return s.requireNoGTSIndeterminateTx(ctx, tx, p.accountID, saveID)
}

// saveHeadTx reads the save head inside the caller's
// transaction. A missing head returns sql.ErrNoRows.
func saveHeadTx(ctx context.Context, tx *sql.Tx, accountID, saveID string) (currentRevision int64, deleted int, err error) {
	err = tx.QueryRowContext(ctx,
		"SELECT revision, deleted FROM save_heads WHERE account_id = ? AND save_id = ?",
		accountID, saveID).Scan(&currentRevision, &deleted)
	return currentRevision, deleted, err
}

// checkSaveMutationHeadTx guards the trade checkpoint and
// reads the save head for a save mutation. Callers keep the
// deleted, base-revision, and MaxInt64 guards (and, for
// deletion, the outstanding-listings check between the trade
// and save head checks) in their original order.
func (s *Server) checkSaveMutationHeadTx(ctx context.Context, tx *sql.Tx, p principal, saveID string, tradeSeq int64) (currentRevision int64, deleted int, err error) {
	if err := s.checkSaveTradeHeadTx(ctx, tx, p, saveID, tradeSeq); err != nil {
		return 0, 0, err
	}
	return saveHeadTx(ctx, tx, p.accountID, saveID)
}

// advanceSaveHeadTx CAS-updates the save head from
// currentRevision to newRevision, optionally marking it
// deleted. A head that no longer matches the expected
// revision is a revision conflict.
func advanceSaveHeadTx(ctx context.Context, tx *sql.Tx, accountID, saveID string, currentRevision, newRevision int64, deleted bool, now int64) error {
	query := "UPDATE save_heads SET revision = ?, updated_at = ? WHERE account_id = ? AND save_id = ? AND revision = ? AND deleted = 0"
	if deleted {
		query = "UPDATE save_heads SET revision = ?, deleted = 1, updated_at = ? WHERE account_id = ? AND save_id = ? AND revision = ? AND deleted = 0"
	}
	res, execErr := tx.ExecContext(ctx, query, newRevision, now, accountID, saveID, currentRevision)
	if execErr != nil {
		return execErr
	}
	affected, _ := res.RowsAffected()
	if affected != 1 {
		return revisionConflictError()
	}
	return nil
}

func insertSaveVersionTx(ctx context.Context, tx *sql.Tx, accountID, saveID string, revision int64, env validatedSavePut, metadataJSON []byte, deviceID string, now int64) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO save_versions (account_id, save_id, revision, payload, sha256, game_id, save_schema, payload_codec, metadata_json, trade_seq, device_id, created_at, required_capabilities_json)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		accountID, saveID, revision, env.payload, env.digest, env.gameID, env.saveSchema, env.payloadCodec,
		string(metadataJSON), env.tradeSeq, deviceID, now, string(env.capabilitiesJSON))
	return err
}

func pruneSaveVersionsTx(ctx context.Context, tx *sql.Tx, accountID, saveID string, newRevision int64) error {
	cutoff := newRevision - retainedRevisions
	if cutoff > 0 {
		_, err := tx.ExecContext(ctx,
			"DELETE FROM save_versions WHERE account_id = ? AND save_id = ? AND revision <= ?",
			accountID, saveID, cutoff)
		return err
	}
	return nil
}
