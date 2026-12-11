package server

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/uuid"
)

const (
	giftReceiptChargeBase     = 4096
	maxGiftReceiptsPerAccount = 4096
	maxGiftListLimit          = 20
)

// giftChargesTx returns the durable storage charge for gift
// receipts: a fixed per-receipt charge plus the exact stored
// template bytes, for both the account and the aggregate budget.
func giftChargesTx(ctx context.Context, tx *sql.Tx, accountID string) (int64, int64, error) {
	var accountCount, accountBytes int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*), COALESCE(SUM(? + length(template)), 0) FROM gift_receipts WHERE account_id = ?",
		int64(giftReceiptChargeBase), accountID).Scan(&accountCount, &accountBytes); err != nil {
		return 0, 0, err
	}
	var globalBytes int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COALESCE(SUM(? + length(template)), 0) FROM gift_receipts",
		int64(giftReceiptChargeBase)).Scan(&globalBytes); err != nil {
		return 0, 0, err
	}
	return accountBytes, globalBytes, nil
}

type giftActiveResponse struct {
	GiftID           string `json:"gift_id"`
	GameID           string `json:"game_id"`
	Language         string `json:"language"`
	VariantID        string `json:"variant_id"`
	Kind             string `json:"kind"`
	Week             string `json:"week"`
	RotationRevision string `json:"rotation_revision"`
	WeekStart        string `json:"week_start"`
	WeekEnd          string `json:"week_end"`
	TemplateSHA256   string `json:"template_sha256"`
	AlreadyReceived  bool   `json:"already_received"`
}

type giftClaimRequest struct {
	GameID           *string `json:"game_id"`
	Language         *string `json:"language"`
	Week             *string `json:"week"`
	RotationRevision *string `json:"rotation_revision"`
}

// giftReceiptResponse carries the stored template fields inline
// at the receipt level; the nested template member is the schema
// marker identifying those fields as the gen4-gift-v1 template.
type giftTemplateMarker struct {
	GiftSchema string `json:"gift_schema"`
}

type giftReceiptResponse struct {
	GiftID           string `json:"gift_id"`
	PlaythroughID    string `json:"playthrough_id"`
	ReceiptID        string `json:"receipt_id"`
	CreationEpoch    string `json:"creation_epoch"`
	GameID           string `json:"game_id"`
	VariantID        string `json:"variant_id"`
	Week             string `json:"week"`
	RotationRevision string `json:"rotation_revision"`
	CreatedAt        string `json:"created_at"`
	TemplateSHA256   string `json:"template_sha256"`
	giftTemplateSnapshot
	Template giftTemplateMarker `json:"template"`
}

type giftReceiptHeader struct {
	GiftID           string `json:"gift_id"`
	PlaythroughID    string `json:"playthrough_id"`
	VariantID        string `json:"variant_id"`
	Week             string `json:"week"`
	RotationRevision string `json:"rotation_revision"`
	CreatedAt        string `json:"created_at"`
	TemplateSHA256   string `json:"template_sha256"`
}

type giftListResponse struct {
	Gifts     []giftReceiptHeader `json:"gifts"`
	NextAfter *string             `json:"next_after,omitempty"`
}

type storedGiftReceipt struct {
	giftID           string
	playthroughID    string
	receiptID        string
	creationEpoch    string
	gameID           string
	variantID        string
	week             int64
	rotationRevision string
	createdAt        int64
	template         []byte
	digest           []byte
}

func (r storedGiftReceipt) response() (giftReceiptResponse, error) {
	var snapshot giftTemplateSnapshot
	if err := json.Unmarshal(r.template, &snapshot, json.RejectUnknownMembers(true)); err != nil {
		return giftReceiptResponse{}, err
	}
	return giftReceiptResponse{
		GiftID:               r.giftID,
		PlaythroughID:        r.playthroughID,
		ReceiptID:            r.receiptID,
		CreationEpoch:        r.creationEpoch,
		GameID:               r.gameID,
		VariantID:            r.variantID,
		Week:                 strconv.FormatInt(r.week, 10),
		RotationRevision:     r.rotationRevision,
		CreatedAt:            formatUnix(r.createdAt),
		TemplateSHA256:       hex.EncodeToString(r.digest),
		giftTemplateSnapshot: snapshot,
		Template:             giftTemplateMarker{GiftSchema: giftSchemaVersion},
	}, nil
}

func scanGiftReceipt(row interface {
	Scan(dest ...any) error
},
) (storedGiftReceipt, error) {
	var receipt storedGiftReceipt
	err := row.Scan(
		&receipt.giftID, &receipt.playthroughID, &receipt.receiptID,
		&receipt.creationEpoch, &receipt.gameID, &receipt.variantID,
		&receipt.week, &receipt.rotationRevision, &receipt.createdAt,
		&receipt.template, &receipt.digest)
	return receipt, err
}

const giftReceiptColumns = `gift_id, playthrough_id, receipt_id, creation_epoch, game_id, variant_id, week, rotation_revision, created_at, template, template_sha256`

func giftReceiptByIDTx(ctx context.Context, tx *sql.Tx, accountID, playthroughID, giftID string) (storedGiftReceipt, bool, error) {
	row := tx.QueryRowContext(ctx,
		"SELECT "+giftReceiptColumns+" FROM gift_receipts WHERE account_id = ? AND playthrough_id = ? AND gift_id = ?",
		accountID, playthroughID, giftID)
	receipt, err := scanGiftReceipt(row)
	if errors.Is(err, sql.ErrNoRows) {
		return storedGiftReceipt{}, false, nil
	}
	if err != nil {
		return storedGiftReceipt{}, false, err
	}
	return receipt, true, nil
}

func giftNotActiveError() *apiError {
	return conflictError("gift_not_active", "gift is not the currently offered gift")
}

func (s *Server) getActiveGift(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	if s.gifts == nil {
		s.writeError(w, r, unavailableError())
		return
	}
	values := r.URL.Query()
	gameID := values.Get("game_id")
	language := values.Get("language")
	playthroughID := values.Get("playthrough_id")
	if !supportedGames[gameID] || !supportedLanguages[language] || !canonicalUUID(playthroughID) {
		s.writeError(w, r, invalidRequest("game_id, language, and a canonical playthrough_id are required"))
		return
	}
	selection, err := s.gifts.active(gameID, language, s.now())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var received int
	receiptErr := s.db.QueryRowContext(r.Context(),
		"SELECT COUNT(*) FROM gift_receipts WHERE account_id = ? AND playthrough_id = ? AND gift_id = ?",
		p.accountID, playthroughID, selection.gift.GiftID).Scan(&received)
	if receiptErr != nil {
		s.log.Error("active gift receipt lookup failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", receiptErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	s.writeJSON(w, r, http.StatusOK, giftActiveResponse{
		GiftID:           selection.gift.GiftID,
		GameID:           gameID,
		Language:         language,
		VariantID:        selection.variant.variant.VariantID,
		Kind:             selection.gift.Kind,
		Week:             strconv.FormatInt(selection.week, 10),
		RotationRevision: selection.revisionToken,
		WeekStart:        selection.weekStart.Format(time.RFC3339),
		WeekEnd:          selection.weekEnd.Format(time.RFC3339),
		TemplateSHA256:   selection.variant.digestHex(),
		AlreadyReceived:  received > 0,
	})
}

func (s *Server) claimGift(w http.ResponseWriter, r *http.Request, playthroughID, giftID string) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.requireEpoch(w, r) {
		return
	}
	if s.gifts == nil {
		s.writeError(w, r, unavailableError())
		return
	}
	if !canonicalUUID(playthroughID) {
		s.writeError(w, r, invalidRequest("playthrough_id must be a canonical UUID"))
		return
	}
	if !validOpaqueIdentifier(giftID) {
		s.writeError(w, r, invalidRequest("gift_id is malformed"))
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
	var req giftClaimRequest
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.GameID == nil || req.Language == nil || req.Week == nil || req.RotationRevision == nil {
		s.writeError(w, r, invalidRequest("game_id, language, week, and rotation_revision are required"))
		return
	}
	if !supportedGames[*req.GameID] || !supportedLanguages[*req.Language] {
		s.writeError(w, r, invalidRequest("game_id or language is not supported"))
		return
	}
	claimWeek, weekOK := parseDecimalString(*req.Week)
	if !weekOK {
		s.writeError(w, r, invalidRequest("week must be a canonical decimal string"))
		return
	}
	if _, revisionOK := parseDecimalString(*req.RotationRevision); !revisionOK {
		s.writeError(w, r, invalidRequest("rotation_revision must be a canonical decimal string"))
		return
	}
	budget := storageBudget(s.cfg.StorageBudgetBytes)
	// The entitlement (account, playthrough, gift) is the
	// idempotency contract, not this claim's key or bytes: the
	// entitlement row carries no request-key binding, so the
	// claim runs under receiptResourceIdentity and fn resolves
	// an existing entitlement before any schedule, quota,
	// reserve, or deleted-save check. Lost-response recovery
	// reads the entitlement GET.
	reply, writeErr := s.writeOnce(r.Context(), p, http.MethodPost, r.URL.Path, key, rawBody, receiptResourceIdentity, func(tx *sql.Tx) (mutationReply, error) {
		ctx := r.Context()
		// An existing entitlement wins over every later check.
		existing, found, lookupErr := giftReceiptByIDTx(ctx, tx, p.accountID, playthroughID, giftID)
		if lookupErr != nil {
			return mutationReply{}, lookupErr
		}
		if found {
			resp, respErr := existing.response()
			if respErr != nil {
				return mutationReply{}, respErr
			}
			body, encErr := encodeReply(resp)
			if encErr != nil {
				return mutationReply{}, encErr
			}
			return mutationReply{status: http.StatusOK, body: body}, nil
		}
		// A playthrough registered to another account is not
		// visible here, matching the private-resource convention.
		var ownPlaythroughs, otherPlaythroughs int
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM playthroughs WHERE playthrough_id = ? AND account_id = ?",
			playthroughID, p.accountID).Scan(&ownPlaythroughs); err != nil {
			return mutationReply{}, err
		}
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM playthroughs WHERE playthrough_id = ? AND account_id <> ?",
			playthroughID, p.accountID).Scan(&otherPlaythroughs); err != nil {
			return mutationReply{}, err
		}
		if ownPlaythroughs == 0 && otherPlaythroughs > 0 {
			return mutationReply{}, notFoundError()
		}
		_, known := s.gifts.gifts[giftID]
		if !known {
			return mutationReply{}, invalidRequest("gift_id is not in the catalog")
		}
		var deleted int
		headErr := tx.QueryRowContext(ctx,
			"SELECT deleted FROM save_heads WHERE account_id = ? AND save_id = ?",
			p.accountID, playthroughID).Scan(&deleted)
		if headErr != nil && !errors.Is(headErr, sql.ErrNoRows) {
			return mutationReply{}, headErr
		}
		if headErr == nil && deleted == 1 {
			return mutationReply{}, conflictError("save_deleted", "save has been deleted")
		}
		now := s.now()
		selection, activeErr := s.gifts.active(*req.GameID, *req.Language, now)
		if activeErr != nil {
			return mutationReply{}, giftNotActiveError()
		}
		if selection.gift.GiftID != giftID || selection.week != claimWeek ||
			selection.revisionToken != *req.RotationRevision {
			return mutationReply{}, giftNotActiveError()
		}
		if err := s.ensurePlaythroughTx(ctx, tx, p.accountID, playthroughID); err != nil {
			return mutationReply{}, err
		}
		if err := s.checkPhysicalReserveFor(metadataGrowthHeadroom + int64(len(selection.variant.snapshot))); err != nil {
			return mutationReply{}, err
		}
		var receiptCount int64
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM gift_receipts WHERE account_id = ?", p.accountID).Scan(&receiptCount); err != nil {
			return mutationReply{}, err
		}
		if receiptCount >= maxGiftReceiptsPerAccount {
			return mutationReply{}, quotaError("gift receipt limit reached")
		}
		receipt := storedGiftReceipt{
			giftID:           giftID,
			playthroughID:    playthroughID,
			receiptID:        uuid.New().String(),
			creationEpoch:    s.meta.RecoveryEpoch,
			gameID:           *req.GameID,
			variantID:        selection.variant.variant.VariantID,
			week:             claimWeek,
			rotationRevision: *req.RotationRevision,
			createdAt:        now.Unix(),
			template:         selection.variant.snapshot,
			digest:           selection.variant.digest,
		}
		if _, execErr := tx.ExecContext(ctx,
			`INSERT INTO gift_receipts
			 (account_id, playthrough_id, gift_id, receipt_id, service_id, creation_epoch, game_id, variant_id, week, rotation_revision, created_at, template, template_sha256, catalog_version)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			p.accountID, receipt.playthroughID, receipt.giftID, receipt.receiptID,
			s.meta.ServiceID, receipt.creationEpoch, receipt.gameID, receipt.variantID,
			receipt.week, receipt.rotationRevision, receipt.createdAt,
			receipt.template, receipt.digest, giftSchemaVersion); execErr != nil {
			return mutationReply{}, execErr
		}
		if err := s.checkQuotasTx(ctx, tx, p.accountID, budget); err != nil {
			return mutationReply{}, err
		}
		resp, respErr := receipt.response()
		if respErr != nil {
			return mutationReply{}, respErr
		}
		body, encErr := encodeReply(resp)
		if encErr != nil {
			return mutationReply{}, encErr
		}
		return mutationReply{status: http.StatusCreated, body: body}, nil
	})
	s.writeMutationReply(w, r, reply, writeErr)
}

func (s *Server) getGiftReceipt(w http.ResponseWriter, r *http.Request, playthroughID, giftID string) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	if !canonicalUUID(playthroughID) || !validOpaqueIdentifier(giftID) {
		s.writeError(w, r, invalidRequest("playthrough_id and gift_id are malformed"))
		return
	}
	row := s.db.QueryRowContext(r.Context(),
		"SELECT "+giftReceiptColumns+" FROM gift_receipts WHERE account_id = ? AND playthrough_id = ? AND gift_id = ?",
		p.accountID, playthroughID, giftID)
	receipt, err := scanGiftReceipt(row)
	if errors.Is(err, sql.ErrNoRows) {
		s.writeError(w, r, notFoundError())
		return
	}
	if err != nil {
		s.log.Error("get gift receipt failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	resp, respErr := receipt.response()
	if respErr != nil {
		s.log.Error("get gift receipt decode failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", respErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

func encodeGiftCursor(createdAt, week int64, giftID string) string {
	raw := strconv.FormatInt(createdAt, 10) + "|" + strconv.FormatInt(week, 10) + "|" + giftID
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeGiftCursor(cursor string) (int64, int64, string, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, 0, "", false
	}
	parts := strings.Split(string(raw), "|")
	if len(parts) != 3 {
		return 0, 0, "", false
	}
	createdAt, ok1 := parseDecimalString(parts[0])
	week, ok2 := parseDecimalString(parts[1])
	if !ok1 || !ok2 || !validOpaqueIdentifier(parts[2]) {
		return 0, 0, "", false
	}
	return createdAt, week, parts[2], true
}

func (s *Server) listGiftReceipts(w http.ResponseWriter, r *http.Request, playthroughID string) {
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
	values := r.URL.Query()
	limit := int64(maxGiftListLimit)
	if _, present := values["limit"]; present {
		parsed, valid := parseDecimalString(values.Get("limit"))
		if !valid || parsed < 1 || parsed > maxGiftListLimit {
			s.writeError(w, r, invalidRequest("limit must be between 1 and 20"))
			return
		}
		limit = parsed
	}
	var cursorCreated, cursorWeek int64
	var cursorGift string
	hasCursor := false
	if _, present := values["after"]; present {
		c, wk, gid, valid := decodeGiftCursor(values.Get("after"))
		if !valid {
			s.writeError(w, r, invalidRequest("after is not a valid cursor"))
			return
		}
		cursorCreated, cursorWeek, cursorGift, hasCursor = c, wk, gid, true
	}
	// Ownership: another account's playthrough is invisible here.
	var ownPlaythroughs, otherPlaythroughs int
	if err := s.db.QueryRowContext(r.Context(),
		"SELECT COUNT(*) FROM playthroughs WHERE playthrough_id = ? AND account_id = ?",
		playthroughID, p.accountID).Scan(&ownPlaythroughs); err != nil {
		s.log.Error("list gift receipts ownership failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if err := s.db.QueryRowContext(r.Context(),
		"SELECT COUNT(*) FROM playthroughs WHERE playthrough_id = ? AND account_id <> ?",
		playthroughID, p.accountID).Scan(&otherPlaythroughs); err != nil {
		s.log.Error("list gift receipts ownership failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if ownPlaythroughs == 0 && otherPlaythroughs > 0 {
		s.writeError(w, r, notFoundError())
		return
	}
	query := `SELECT gift_id, playthrough_id, variant_id, week, rotation_revision, created_at, template_sha256
		FROM gift_receipts WHERE account_id = ? AND playthrough_id = ?`
	args := []any{p.accountID, playthroughID}
	if hasCursor {
		query += ` AND (created_at > ? OR (created_at = ? AND week > ?)
			OR (created_at = ? AND week = ? AND gift_id > ?))`
		args = append(args, cursorCreated, cursorCreated, cursorWeek, cursorCreated, cursorWeek, cursorGift)
	}
	query += " ORDER BY created_at ASC, week ASC, gift_id ASC LIMIT ?"
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(r.Context(), query, args...)
	if err != nil {
		s.log.Error("list gift receipts failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	// Consume the whole bounded result set and close it before
	// any response is written: the single SQLite connection must
	// never be held across network delivery, including on error
	// paths. The cursor is derived from the last emitted row,
	// never from the lookahead row.
	type giftRow struct {
		header    giftReceiptHeader
		week      int64
		createdAt int64
	}
	var fetched []giftRow
	var scanErr error
	for rows.Next() {
		var row giftRow
		var digest []byte
		if err := rows.Scan(&row.header.GiftID, &row.header.PlaythroughID, &row.header.VariantID,
			&row.week, &row.header.RotationRevision, &row.createdAt, &digest); err != nil {
			scanErr = err
			break
		}
		row.header.Week = strconv.FormatInt(row.week, 10)
		row.header.CreatedAt = formatUnix(row.createdAt)
		row.header.TemplateSHA256 = hex.EncodeToString(digest)
		fetched = append(fetched, row)
	}
	rowErr := rows.Err()
	_ = rows.Close()
	if scanErr != nil {
		s.log.Error("list gift receipts scan failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", scanErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if rowErr != nil {
		s.log.Error("list gift receipts failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", rowErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	out := giftListResponse{Gifts: []giftReceiptHeader{}}
	hasMore := int64(len(fetched)) > limit
	if hasMore {
		fetched = fetched[:limit]
	}
	for _, row := range fetched {
		out.Gifts = append(out.Gifts, row.header)
	}
	if hasMore && len(fetched) > 0 {
		last := fetched[len(fetched)-1]
		cursor := encodeGiftCursor(last.createdAt, last.week, last.header.GiftID)
		out.NextAfter = &cursor
	}
	s.writeJSON(w, r, http.StatusOK, out)
}
