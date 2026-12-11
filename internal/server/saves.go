package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/portemon-nitro/portemon-server/internal/store"
)

const (
	maxPayloadBytes      = 8 << 20
	maxAccountPayload    = 64 << 20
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
	BaseRevision  *string         `json:"base_revision"`
	TradeSeq      *string         `json:"trade_seq"`
	GameID        *string         `json:"game_id"`
	SaveSchema    *string         `json:"save_schema"`
	PayloadCodec  *string         `json:"payload_codec"`
	PayloadBase64 *string         `json:"payload_base64"`
	SHA256        *string         `json:"sha256"`
	Metadata      *saveMetadataIn `json:"metadata"`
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

func parseDecimalString(value string) (int64, bool) {
	if value == "" {
		return 0, false
	}
	if len(value) > 1 && value[0] == '0' {
		return 0, false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return 0, false
		}
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, false
	}
	return parsed, true
}

func validOpaqueIdentifier(value string) bool {
	if len(value) < 1 || len(value) > 96 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		isAlnum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if i == 0 {
			if !isAlnum {
				return false
			}
			continue
		}
		if isAlnum || c == ':' || c == '.' || c == '_' || c == '/' || c == '@' || c == '-' {
			continue
		}
		return false
	}
	return true
}

func validSHA256Hex(value string) bool {
	if len(value) != 64 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// tradeHeadTx reads the trade checkpoint inside the caller's
// transaction. The trade owner alone advances or reserves it.
func tradeHeadTx(ctx context.Context, tx *sql.Tx, accountID, playthroughID string) (tradeHead, error) {
	var head tradeHead
	var active sql.NullString
	err := tx.QueryRowContext(ctx,
		"SELECT trade_seq, active_trade_id FROM playthroughs WHERE account_id = ? AND playthrough_id = ?",
		accountID, playthroughID).Scan(&head.tradeSeq, &active)
	if err != nil {
		return tradeHead{}, err
	}
	if active.Valid {
		value := active.String
		head.activeTradeID = &value
	}
	return head, nil
}

// ensurePlaythroughTx creates an absent playthrough identity at
// trade head zero when the account identity cap permits it. New
// rows are persistent growth, so they pass physical admission.
func (s *Server) ensurePlaythroughTx(ctx context.Context, tx *sql.Tx, accountID, playthroughID string) error {
	var count int
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM playthroughs WHERE account_id = ?", accountID).Scan(&count); err != nil {
		return err
	}
	var exists int
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM playthroughs WHERE account_id = ? AND playthrough_id = ?",
		accountID, playthroughID).Scan(&exists); err != nil {
		return err
	}
	if exists > 0 {
		return nil
	}
	if count >= maxPlaythroughIDs {
		return quotaError("playthrough identity limit reached")
	}
	if err := s.checkPhysicalReserveFor(metadataGrowthHeadroom); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx,
		"INSERT INTO playthroughs (account_id, playthrough_id, trade_seq, active_trade_id) VALUES (?, ?, 0, NULL)",
		accountID, playthroughID)
	return err
}

// ensureOnlinePlaythrough registers an unsynced playthrough identity
// for online use without creating cloud payload bytes. Refusals are
// side-effect free.
func (s *Server) ensureOnlinePlaythrough(ctx context.Context, p principal, playthroughID string, expectedTradeSeq int64) error {
	if !canonicalUUID(playthroughID) {
		return invalidRequest("playthrough_id must be a canonical UUID")
	}
	if expectedTradeSeq < 0 {
		return invalidRequest("expected trade sequence must not be negative")
	}
	return store.Write(ctx, s.db, func(tx *sql.Tx) error {
		var accountExists int
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM accounts WHERE id = ?", p.accountID).Scan(&accountExists); err != nil {
			return err
		}
		if accountExists == 0 {
			return notFoundError()
		}
		var deleted int
		var headExists bool
		err := tx.QueryRowContext(ctx,
			"SELECT deleted FROM save_heads WHERE account_id = ? AND save_id = ?",
			p.accountID, playthroughID).Scan(&deleted)
		if err == nil {
			headExists = true
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if headExists && deleted == 1 {
			return conflictError("save_deleted", "save has been deleted")
		}
		head, headErr := tradeHeadTx(ctx, tx, p.accountID, playthroughID)
		if errors.Is(headErr, sql.ErrNoRows) {
			if expectedTradeSeq != 0 {
				errConflict := conflictError("trade_history_conflict", "trade sequence does not match the current trade head")
				errConflict.Details["trade_seq"] = "0"
				return errConflict
			}
			return s.ensurePlaythroughTx(ctx, tx, p.accountID, playthroughID)
		}
		if headErr != nil {
			return headErr
		}
		if head.activeTradeID != nil {
			return conflictError("trade_pending", "a trade is pending for this playthrough")
		}
		gtsState, gtsFound, gtsErr := gtsStateTx(ctx, tx, p.accountID, playthroughID, s.meta.RecoveryEpoch)
		if gtsErr != nil {
			return gtsErr
		}
		if gtsFound && gtsState.State == gtsStateIndeterminate {
			return gtsIndeterminateError()
		}
		if head.tradeSeq != expectedTradeSeq {
			errConflict := conflictError("trade_history_conflict", "trade sequence does not match the current trade head")
			errConflict.Details["trade_seq"] = strconv.FormatInt(head.tradeSeq, 10)
			return errConflict
		}
		return nil
	})
}

func (s *Server) saveUploadAllowed(w http.ResponseWriter, r *http.Request, p principal) bool {
	allowed, retry := s.limiter.allowKeys([]rateKey{
		{key: "save-upload:device:" + p.deviceID, burst: 3, perMinute: 12},
	})
	if !allowed {
		s.writeRateLimited(w, r, retry)
		return false
	}
	return true
}

func revisionConflictError() *apiError {
	return conflictError("revision_conflict", "base revision does not match the current revision")
}

func tradeHistoryConflictError(head tradeHead) *apiError {
	errConflict := conflictError("trade_history_conflict", "trade sequence does not match the current trade head")
	errConflict.Details["trade_seq"] = strconv.FormatInt(head.tradeSeq, 10)
	return errConflict
}

// physicalReserveBytes is kept free on the data filesystem for
// WAL growth, small terminal transactions, and recovery work.
// It is a floor, not a disk-size assumption: logical budgets
// must still be sized against the measured filesystem, and
// backup staging/cache/restore headroom is budgeted outside the
// application (see docs/deployment.md and docs/backup-and-recovery.md).
const physicalReserveBytes = 32 << 20

// emergencyReserveBytes is the smaller floor account recovery
// (which revokes every old device and issues one new row) may
// dip into. Essential revocation and terminal trade transitions
// are never reserve-gated at all.
const emergencyReserveBytes = 4 << 20

// metadataGrowthHeadroom is the conservative worst-case growth
// of one small identity/metadata row set (account+device,
// pairing, friend edge, playthrough) including index and WAL
// slack, charged on top of the reserve for discretionary growth.
const metadataGrowthHeadroom = 1 << 20

func spaceWithinReserve(freeBytes, reserveBytes int64) bool {
	return freeBytes >= reserveBytes
}

func (s *Server) physicalFreeBytes() (int64, error) {
	if s.freeSpace != nil {
		return s.freeSpace()
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(s.cfg.DataDir, &stat); err != nil {
		return 0, err
	}
	return int64(stat.Bavail) * int64(stat.Bsize), nil
}

// checkPhysicalReserveFor refuses discretionary persistent growth
// unless the data filesystem holds the reserve plus the given
// worst-case growth headroom for this operation. It is the common
// admission predicate for new accounts/devices/pairings, friend
// edges, playthrough identities, save versions, and trade
// reservations/offers.
func (s *Server) checkPhysicalReserveFor(headroom int64) error {
	if s == nil || (s.freeSpace == nil && s.cfg.DataDir == "") {
		return nil
	}
	free, err := s.physicalFreeBytes()
	if err != nil {
		return err
	}
	if !spaceWithinReserve(free, physicalReserveBytes+headroom) {
		return quotaError("storage reserve reached")
	}
	return nil
}

func (s *Server) checkPhysicalReserve() error {
	return s.checkPhysicalReserveFor(0)
}

// checkEmergencyReserve applies only the small emergency floor.
// Account recovery uses it deliberately: replacing credentials
// must stay possible below the discretionary reserve, but never
// on a filesystem with effectively nothing left.
func (s *Server) checkEmergencyReserve() error {
	if s == nil || (s.freeSpace == nil && s.cfg.DataDir == "") {
		return nil
	}
	free, err := s.physicalFreeBytes()
	if err != nil {
		return err
	}
	if !spaceWithinReserve(free, emergencyReserveBytes) {
		return quotaError("storage reserve reached")
	}
	return nil
}

// domainChargesTx sums the logical storage charge of every
// charged domain for one account and globally: save payloads,
// synchronous trades, gift receipts, exchange rows (including
// held listing reserves), terminal publications and views,
// tower ranks, challenges, and teams, and mutation receipts
// (fixed charge per row plus any stored response bytes). It is
// the single aggregate the quota check and admission
// projections compare with the account cap and the configured
// budget.
func domainChargesTx(ctx context.Context, tx *sql.Tx, accountID string) (int64, int64, error) {
	var accountBytes, globalBytes int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COALESCE(SUM(length(payload)), 0) FROM save_versions WHERE account_id = ?", accountID).Scan(&accountBytes); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT COALESCE(SUM(length(payload)), 0) FROM save_versions").Scan(&globalBytes); err != nil {
		return 0, 0, err
	}
	charges := []func(context.Context, *sql.Tx, string) (int64, int64, error){
		tradeChargesTx,
		giftChargesTx,
		gtsChargesTx,
		terminalChargesTx,
		towerChargesTx,
		mutationReceiptChargesTx,
	}
	for _, charge := range charges {
		account, global, err := charge(ctx, tx, accountID)
		if err != nil {
			return 0, 0, err
		}
		accountBytes += account
		globalBytes += global
	}
	return accountBytes, globalBytes, nil
}

func (s *Server) checkQuotasTx(ctx context.Context, tx *sql.Tx, accountID string, budget int64) error {
	// Physical admission: never let logical charges consume the
	// reserve needed for WAL, terminal transactions, and
	// recovery on a small shared filesystem.
	if err := s.checkPhysicalReserve(); err != nil {
		return err
	}
	accountBytes, globalBytes, err := domainChargesTx(ctx, tx, accountID)
	if err != nil {
		return err
	}
	if accountBytes > maxAccountPayload {
		return quotaError("account save payload limit reached")
	}
	if globalBytes > budget {
		return quotaError("storage budget reached")
	}
	return nil
}

type validatedSavePut struct {
	baseRevision int64
	tradeSeq     int64
	gameID       string
	saveSchema   string
	payloadCodec string
	payload      []byte
	shaHex       string
	metadata     storedSaveMetadata
}

func validateSavePut(req savePutRequest) (validatedSavePut, error) {
	var out validatedSavePut
	if req.BaseRevision == nil || req.TradeSeq == nil || req.GameID == nil || req.SaveSchema == nil ||
		req.PayloadCodec == nil || req.PayloadBase64 == nil || req.SHA256 == nil || req.Metadata == nil {
		return out, invalidRequest("all save fields are required")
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
	payload, err := base64.StdEncoding.DecodeString(*req.PayloadBase64)
	if err != nil || base64.StdEncoding.EncodeToString(payload) != *req.PayloadBase64 {
		return out, invalidRequest("payload_base64 must be canonical padded base64")
	}
	if len(payload) > maxPayloadBytes {
		return out, payloadTooLargeError()
	}
	sum := sha256.Sum256(payload)
	if hex.EncodeToString(sum[:]) != *req.SHA256 {
		return out, newAPIError(http.StatusUnprocessableEntity, "hash_mismatch", "payload digest does not match sha256", false)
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
		metadata: storedSaveMetadata{
			Title:           *meta.Title,
			PlayerName:      *meta.PlayerName,
			PlayTimeSeconds: *meta.PlayTimeSeconds,
		},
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
	reply, writeErr := s.writeOnce(r.Context(), p, http.MethodPut, r.URL.Path, key, rawBody, receiptFull, func(tx *sql.Tx) (mutationReply, error) {
		ctx := r.Context()
		// A new version grows the files by up to the payload;
		// charge that worst case against the reserve before any
		// insert (the in-transaction quota check below re-checks
		// against the live filesystem as the WAL grows).
		if err := s.checkPhysicalReserveFor(int64(len(env.payload))); err != nil {
			return mutationReply{}, err
		}
		if err := s.ensurePlaythroughTx(ctx, tx, p.accountID, saveID); err != nil {
			return mutationReply{}, err
		}
		head, err := tradeHeadTx(ctx, tx, p.accountID, saveID)
		if err != nil {
			return mutationReply{}, err
		}
		if head.activeTradeID != nil {
			return mutationReply{}, conflictError("trade_pending", "a trade is pending for this playthrough")
		}
		if head.tradeSeq != env.tradeSeq {
			return mutationReply{}, tradeHistoryConflictError(head)
		}
		if err := s.requireNoGTSIndeterminateTx(ctx, tx, p.accountID, saveID); err != nil {
			return mutationReply{}, err
		}
		var currentRevision int64
		var deleted int
		headErr := tx.QueryRowContext(ctx,
			"SELECT revision, deleted FROM save_heads WHERE account_id = ? AND save_id = ?",
			p.accountID, saveID).Scan(&currentRevision, &deleted)
		now := time.Now().Unix()
		metadataJSON, marshalErr := json.Marshal(env.metadata)
		if marshalErr != nil {
			return mutationReply{}, marshalErr
		}
		digest, _ := hex.DecodeString(env.shaHex)
		insertVersion := func(revision int64) error {
			_, insertErr := tx.ExecContext(ctx,
				`INSERT INTO save_versions (account_id, save_id, revision, payload, sha256, game_id, save_schema, payload_codec, metadata_json, trade_seq, device_id, created_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				p.accountID, saveID, revision, env.payload, digest, env.gameID, env.saveSchema, env.payloadCodec,
				string(metadataJSON), env.tradeSeq, p.deviceID, now)
			return insertErr
		}
		pruneVersions := func(newRevision int64) error {
			cutoff := newRevision - retainedRevisions
			if cutoff > 0 {
				if _, execErr := tx.ExecContext(ctx,
					"DELETE FROM save_versions WHERE account_id = ? AND save_id = ? AND revision <= ?",
					p.accountID, saveID, cutoff); execErr != nil {
					return execErr
				}
			}
			return nil
		}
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
			if err := insertVersion(1); err != nil {
				return mutationReply{}, err
			}
			if err := pruneVersions(1); err != nil {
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
		if err := insertVersion(newRevision); err != nil {
			return mutationReply{}, err
		}
		if err := pruneVersions(newRevision); err != nil {
			return mutationReply{}, err
		}
		res, execErr := tx.ExecContext(ctx,
			"UPDATE save_heads SET revision = ?, updated_at = ? WHERE account_id = ? AND save_id = ? AND revision = ? AND deleted = 0",
			newRevision, now, p.accountID, saveID, currentRevision)
		if execErr != nil {
			return mutationReply{}, execErr
		}
		affected, _ := res.RowsAffected()
		if affected != 1 {
			return mutationReply{}, revisionConflictError()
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
		head, err := tradeHeadTx(ctx, tx, p.accountID, saveID)
		if errors.Is(err, sql.ErrNoRows) {
			return mutationReply{}, notFoundError()
		}
		if err != nil {
			return mutationReply{}, err
		}
		if head.activeTradeID != nil {
			return mutationReply{}, conflictError("trade_pending", "a trade is pending for this playthrough")
		}
		if head.tradeSeq != tradeSeq {
			return mutationReply{}, tradeHistoryConflictError(head)
		}
		if err := s.requireNoGTSIndeterminateTx(ctx, tx, p.accountID, saveID); err != nil {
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
		var currentRevision int64
		var deleted int
		err = tx.QueryRowContext(ctx,
			"SELECT revision, deleted FROM save_heads WHERE account_id = ? AND save_id = ?",
			p.accountID, saveID).Scan(&currentRevision, &deleted)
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
		res, execErr := tx.ExecContext(ctx,
			"UPDATE save_heads SET revision = ?, deleted = 1, updated_at = ? WHERE account_id = ? AND save_id = ? AND revision = ? AND deleted = 0",
			newRevision, now, p.accountID, saveID, currentRevision)
		if execErr != nil {
			return mutationReply{}, execErr
		}
		affected, _ := res.RowsAffected()
		if affected != 1 {
			return mutationReply{}, revisionConflictError()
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

func metadataFromJSON(text string) (storedSaveMetadata, error) {
	var meta storedSaveMetadata
	if err := json.Unmarshal([]byte(text), &meta); err != nil {
		return meta, err
	}
	return meta, nil
}

func (s *Server) loadSaveVersion(ctx context.Context, accountID, saveID string, revision int64) (saveViewResponse, bool, error) {
	var view saveViewResponse
	var payload []byte
	var digest []byte
	var gameID, schema, codec, metadataJSON, deviceID string
	var versionTradeSeq int64
	var createdAt int64
	err := s.db.QueryRowContext(ctx,
		`SELECT v.payload, v.sha256, v.game_id, v.save_schema, v.payload_codec, v.metadata_json, v.trade_seq, v.device_id, v.created_at
		 FROM save_versions v JOIN save_heads h ON h.account_id = v.account_id AND h.save_id = v.save_id
		 WHERE v.account_id = ? AND v.save_id = ? AND v.revision = ?`,
		accountID, saveID, revision).Scan(
		&payload, &digest, &gameID, &schema, &codec, &metadataJSON,
		&versionTradeSeq, &deviceID, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return view, false, nil
	}
	if err != nil {
		return view, false, err
	}
	meta, metaErr := metadataFromJSON(metadataJSON)
	if metaErr != nil {
		return view, false, metaErr
	}
	shaText := hex.EncodeToString(digest)
	tradeText := strconv.FormatInt(versionTradeSeq, 10)
	view.SaveID = saveID
	view.Revision = strconv.FormatInt(revision, 10)
	view.Deleted = false
	view.GameID = &gameID
	view.SaveSchema = &schema
	view.PayloadCodec = &codec
	view.SHA256 = &shaText
	view.Metadata = &meta
	view.TradeSeq = &tradeText
	view.UpdatedAt = formatUnix(createdAt)
	view.DeviceID = &deviceID
	view.PayloadBase64 = base64.StdEncoding.EncodeToString(payload)
	return view, true, nil
}

func (s *Server) onlineState(ctx context.Context, accountID, playthroughID string) (onlineStateResponse, bool, error) {
	var out onlineStateResponse
	var seq, generation int64
	var active sql.NullString
	var listingID, listingState, listingEpoch sql.NullString
	// One statement, one committed snapshot: the trade head and
	// the outstanding listing join under the unique partial
	// index, so the pair can never straddle a deposit, claim,
	// or withdrawal that committed between two queries.
	err := s.db.QueryRowContext(ctx,
		`SELECT p.trade_seq, p.active_trade_id, l.id, l.state, l.creation_epoch, p.gts_attempt_generation
		 FROM playthroughs p
		 LEFT JOIN gts_listings l
		   ON l.owner_account_id = p.account_id AND l.owner_playthrough_id = p.playthrough_id
		  AND l.state IN ('open', 'fulfilled')
		 WHERE p.account_id = ? AND p.playthrough_id = ?`,
		accountID, playthroughID).Scan(&seq, &active, &listingID, &listingState, &listingEpoch, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return out, false, err
	}
	out.PlaythroughID = playthroughID
	out.TradeSeq = strconv.FormatInt(seq, 10)
	if active.Valid {
		value := active.String
		out.ActiveTradeID = &value
	}
	out.AttemptGeneration = strconv.FormatInt(generation, 10)
	out.RecoveryEpoch = s.meta.RecoveryEpoch
	if listingID.Valid {
		state := listingState.String
		if listingEpoch.String != s.meta.RecoveryEpoch {
			state = gtsStateIndeterminate
		}
		out.GTSState = &gtsStateWire{
			ListingID:     listingID.String,
			State:         state,
			CreationEpoch: listingEpoch.String,
		}
	}
	return out, true, nil
}

// acquireDownloadSlot takes one shared large-response admission
// slot for the expensive authenticated reads (save downloads,
// trade outcome/history, battle report/team, party reads). The
// slot is held from before the load through response delivery;
// contention refuses before any expensive work starts.
func (s *Server) acquireDownloadSlot(w http.ResponseWriter, r *http.Request) bool {
	if s.downloadSem == nil {
		return true
	}
	select {
	case s.downloadSem <- struct{}{}:
		return true
	default:
		w.Header().Set("Retry-After", "5")
		s.writeError(w, r, newAPIError(http.StatusServiceUnavailable, "download_busy", "too many downloads are in flight", true))
		return false
	}
}

func (s *Server) releaseDownloadSlot() {
	if s.downloadSem != nil {
		<-s.downloadSem
	}
}

func (s *Server) getSave(w http.ResponseWriter, r *http.Request, saveID string) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	if !canonicalUUID(saveID) {
		s.writeError(w, r, invalidRequest("save_id must be a canonical UUID"))
		return
	}
	// Bound concurrent large-response encodes and deliveries:
	// admission is held from load through the response write.
	if !s.acquireDownloadSlot(w, r) {
		return
	}
	defer s.releaseDownloadSlot()
	values := r.URL.Query()
	_, hasRevision := values["revision"]
	var requestedRevision int64
	if hasRevision {
		parsed, valid := parseDecimalString(values.Get("revision"))
		if !valid {
			s.writeError(w, r, invalidRequest("revision must be a canonical decimal string"))
			return
		}
		requestedRevision = parsed
	}
	var headRevision int64
	var deleted int
	var updatedAt int64
	err := s.db.QueryRowContext(r.Context(),
		"SELECT revision, deleted, updated_at FROM save_heads WHERE account_id = ? AND save_id = ?",
		p.accountID, saveID).Scan(&headRevision, &deleted, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		s.writeError(w, r, notFoundError())
		return
	}
	if err != nil {
		s.log.Error("get save failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if deleted == 1 {
		errDeleted := newAPIError(http.StatusGone, "save_deleted", "save has been deleted", false)
		errDeleted.Details["revision"] = strconv.FormatInt(headRevision, 10)
		s.writeError(w, r, errDeleted)
		return
	}
	revision := headRevision
	if hasRevision {
		revision = requestedRevision
	}
	view, found, loadErr := s.loadSaveVersion(r.Context(), p.accountID, saveID, revision)
	if loadErr != nil {
		s.log.Error("get save version failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", loadErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if !found {
		s.writeError(w, r, notFoundError())
		return
	}
	state, stateFound, stateErr := s.onlineState(r.Context(), p.accountID, saveID)
	if stateErr != nil {
		s.log.Error("get online state failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", stateErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if stateFound {
		view.OnlineState = &state
	} else {
		emptyState := onlineStateResponse{
			PlaythroughID:     saveID,
			TradeSeq:          "0",
			AttemptGeneration: "0",
			RecoveryEpoch:     s.meta.RecoveryEpoch,
		}
		view.OnlineState = &emptyState
	}
	s.writeJSON(w, r, http.StatusOK, view)
}

func (s *Server) listVersions(w http.ResponseWriter, r *http.Request, saveID string) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	if !canonicalUUID(saveID) {
		s.writeError(w, r, invalidRequest("save_id must be a canonical UUID"))
		return
	}
	var deleted int
	err := s.db.QueryRowContext(r.Context(),
		"SELECT deleted FROM save_heads WHERE account_id = ? AND save_id = ?",
		p.accountID, saveID).Scan(&deleted)
	if errors.Is(err, sql.ErrNoRows) {
		s.writeError(w, r, notFoundError())
		return
	}
	if err != nil {
		s.log.Error("list versions failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if deleted == 1 {
		s.writeError(w, r, newAPIError(http.StatusGone, "save_deleted", "save has been deleted", false))
		return
	}
	rows, err := s.db.QueryContext(r.Context(),
		`SELECT revision, game_id, save_schema, payload_codec, sha256, metadata_json, trade_seq, device_id, created_at
		FROM save_versions WHERE account_id = ? AND save_id = ? ORDER BY revision DESC LIMIT ?`,
		p.accountID, saveID, retainedRevisions)
	if err != nil {
		s.log.Error("list versions failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	defer func() { _ = rows.Close() }()
	out := saveVersionsResponse{Versions: []saveRecordResponse{}}
	for rows.Next() {
		var record saveRecordResponse
		var revision int64
		var gameID, schema, codec, metadataJSON, deviceID string
		var digest []byte
		var tradeSeq int64
		var createdAt int64
		if scanErr := rows.Scan(&revision, &gameID, &schema, &codec, &digest, &metadataJSON, &tradeSeq, &deviceID, &createdAt); scanErr != nil {
			s.log.Error("list versions scan failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", scanErr.Error()))
			s.writeError(w, r, unavailableError())
			return
		}
		record.Revision = strconv.FormatInt(revision, 10)
		record.GameID = &gameID
		record.SaveSchema = &schema
		record.PayloadCodec = &codec
		shaText := hex.EncodeToString(digest)
		record.SHA256 = &shaText
		meta, metaErr := metadataFromJSON(metadataJSON)
		if metaErr != nil {
			s.log.Error("list versions metadata decode failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", metaErr.Error()))
			s.writeError(w, r, unavailableError())
			return
		}
		record.Metadata = &meta
		tradeText := strconv.FormatInt(tradeSeq, 10)
		record.TradeSeq = &tradeText
		record.DeviceID = &deviceID
		record.UpdatedAt = formatUnix(createdAt)
		out.Versions = append(out.Versions, record)
	}
	if err := rows.Err(); err != nil {
		s.log.Error("list versions failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	s.writeJSON(w, r, http.StatusOK, out)
}

func (s *Server) listSaves(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	values := r.URL.Query()
	limit := int64(defaultSaveListLimit)
	if _, present := values["limit"]; present {
		parsed, valid := parseDecimalString(values.Get("limit"))
		if !valid || parsed < 1 || parsed > 100 {
			s.writeError(w, r, invalidRequest("limit must be between 1 and 100"))
			return
		}
		limit = parsed
	}
	after := ""
	if _, present := values["after"]; present {
		after = values.Get("after")
		if !canonicalUUID(after) {
			s.writeError(w, r, invalidRequest("after must be a canonical UUID"))
			return
		}
	}
	rows, err := s.db.QueryContext(r.Context(),
		`SELECT h.save_id, h.revision, h.deleted, h.updated_at,
		        v.game_id, v.save_schema, v.payload_codec, v.sha256, v.metadata_json, v.trade_seq, v.device_id
		 FROM save_heads h
		 LEFT JOIN save_versions v
		   ON v.account_id = h.account_id AND v.save_id = h.save_id AND v.revision = h.revision
		 WHERE h.account_id = ? AND (? = '' OR h.save_id > ?)
		 ORDER BY h.save_id ASC LIMIT ?`,
		p.accountID, after, after, limit+1)
	if err != nil {
		s.log.Error("list saves failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	defer func() { _ = rows.Close() }()
	out := saveListResponse{Saves: []saveRecordResponse{}, RecoveryEpoch: s.meta.RecoveryEpoch}
	var lastID string
	fetched := int64(0)
	for rows.Next() {
		fetched++
		if fetched > limit {
			break
		}
		record, recordErr := scanListRecord(rows)
		if recordErr != nil {
			s.log.Error("list saves scan failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", recordErr.Error()))
			s.writeError(w, r, unavailableError())
			return
		}
		lastID = record.SaveID
		out.Saves = append(out.Saves, record)
	}
	if err := rows.Err(); err != nil {
		s.log.Error("list saves failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if fetched > limit && len(out.Saves) > 0 {
		out.NextAfter = &lastID
	}
	s.writeJSON(w, r, http.StatusOK, out)
}

func scanListRecord(rows *sql.Rows) (saveRecordResponse, error) {
	var record saveRecordResponse
	var revision int64
	var deletedInt int
	var updatedAt int64
	var gameID, schema, codec, metadataJSON, deviceID sql.NullString
	var digest []byte
	var tradeSeq sql.NullInt64
	scanErr := rows.Scan(&record.SaveID, &revision, &deletedInt, &updatedAt,
		&gameID, &schema, &codec, &digest, &metadataJSON, &tradeSeq, &deviceID)
	if scanErr != nil {
		return record, scanErr
	}
	record.Revision = strconv.FormatInt(revision, 10)
	record.Deleted = deletedInt == 1
	record.UpdatedAt = formatUnix(updatedAt)
	if record.Deleted {
		return record, nil
	}
	if gameID.Valid {
		value := gameID.String
		record.GameID = &value
	}
	if schema.Valid {
		value := schema.String
		record.SaveSchema = &value
	}
	if codec.Valid {
		value := codec.String
		record.PayloadCodec = &value
	}
	if digest != nil {
		value := hex.EncodeToString(digest)
		record.SHA256 = &value
	}
	if metadataJSON.Valid {
		meta, metaErr := metadataFromJSON(metadataJSON.String)
		if metaErr != nil {
			return record, metaErr
		}
		record.Metadata = &meta
	}
	if tradeSeq.Valid {
		value := strconv.FormatInt(tradeSeq.Int64, 10)
		record.TradeSeq = &value
	}
	if deviceID.Valid {
		value := deviceID.String
		record.DeviceID = &value
	}
	return record, nil
}

// registerOnlineState is the pre-escrow admission step for a
// playthrough identity: POST /v1/playthroughs/{id}/online-state
// with an empty object admits the identity if absent (the
// same creation owner presence and save admission use, under
// the identity cap and the physical reserve) and returns the
// coherent online state -- trade head, attempt generation,
// and recovery epoch -- that a journaled exchange attempt
// must carry. Registration is contracted by resource
// identity, not by request key or bytes: re-registering an
// admitted identity is inert and returns its current state,
// so no receipt row is stored and a retry after a lost
// response simply re-reads the state. A deleted save and an
// old-epoch indeterminate listing refuse admission exactly as
// they refuse new ownership mutations; an active synchronous
// trade does not refuse the read (its id rides in the state)
// but still refuses the mutations themselves.
func (s *Server) registerOnlineState(w http.ResponseWriter, r *http.Request, playthroughID string) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.requireEpoch(w, r) {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	if !canonicalUUID(playthroughID) {
		s.writeError(w, r, invalidRequest("playthrough_id must be a canonical UUID"))
		return
	}
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var empty emptyRequest
	if err := decodeJSONBytes(rawBody, &empty); err != nil {
		s.writeError(w, r, err)
		return
	}
	ctx := r.Context()
	err = store.Write(ctx, s.db, func(tx *sql.Tx) error {
		if err := requireDeviceValidTx(ctx, tx, p, s.meta.RecoveryEpoch); err != nil {
			return err
		}
		if err := requireSaveNotDeletedTx(ctx, tx, p.accountID, playthroughID); err != nil {
			return err
		}
		if _, found, genErr := gtsAttemptGenerationTx(ctx, tx, p.accountID, playthroughID); genErr != nil {
			return genErr
		} else if found {
			return s.requireNoGTSIndeterminateTx(ctx, tx, p.accountID, playthroughID)
		}
		return s.ensurePlaythroughTx(ctx, tx, p.accountID, playthroughID)
	})
	if err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) {
			s.writeError(w, r, err)
		} else {
			s.log.Error("register playthrough failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
			s.writeError(w, r, unavailableError())
		}
		return
	}
	state, found, err := s.onlineState(ctx, p.accountID, playthroughID)
	if err != nil {
		s.log.Error("get online state failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if !found {
		s.writeError(w, r, notFoundError())
		return
	}
	s.writeJSON(w, r, http.StatusOK, state)
}

func (s *Server) getOnlineState(w http.ResponseWriter, r *http.Request, playthroughID string) {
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
	state, found, err := s.onlineState(r.Context(), p.accountID, playthroughID)
	if err != nil {
		s.log.Error("get online state failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if !found {
		s.writeError(w, r, notFoundError())
		return
	}
	s.writeJSON(w, r, http.StatusOK, state)
}
