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
)

func metadataFromJSON(text string) (storedSaveMetadata, error) {
	var meta storedSaveMetadata
	if err := json.Unmarshal([]byte(text), &meta, json.RejectUnknownMembers(true)); err != nil {
		return meta, err
	}
	return meta, nil
}

// saveVersionRow is the scanned form of a save_versions row (or, for
// listSaves, the LEFT JOINed current version). The nullable fields
// stay sql.Null* so the same row serves both NOT NULL version scans
// and the nullable join; createdAt carries the timestamp rendered
// as UpdatedAt (the version's created_at, or the head's updated_at
// in listSaves). hasMetadata is metadataJSON's Valid equivalent for
// the plain-string metadata scan destinations.
type saveVersionRow struct {
	revision     int64
	gameID       sql.NullString
	saveSchema   sql.NullString
	payloadCodec sql.NullString
	digest       []byte
	metadataJSON string
	hasMetadata  bool
	tradeSeq     sql.NullInt64
	deviceID     sql.NullString
	createdAt    int64
	// capabilitiesJSON and hasCapabilities mirror the metadata pair
	// for the revision's required-capability projection.
	capabilitiesJSON string
	hasCapabilities  bool
}

// record converts the row to its wire form, doing the hex,
// metadata decode, decimal, and pointer conversions once for all
// callers. A deleted record returns before any metadata decode.
func (row saveVersionRow) record(saveID string, deleted bool) (saveRecordResponse, error) {
	record := saveRecordResponse{
		SaveID:    saveID,
		Revision:  strconv.FormatInt(row.revision, 10),
		Deleted:   deleted,
		UpdatedAt: formatUnix(row.createdAt),
	}
	if deleted {
		return record, nil
	}
	if row.gameID.Valid {
		record.GameID = strPtr(row.gameID.String)
	}
	if row.saveSchema.Valid {
		record.SaveSchema = strPtr(row.saveSchema.String)
	}
	if row.payloadCodec.Valid {
		record.PayloadCodec = strPtr(row.payloadCodec.String)
	}
	if row.digest != nil {
		record.SHA256 = strPtr(hex.EncodeToString(row.digest))
	}
	if row.hasMetadata {
		meta, metaErr := metadataFromJSON(row.metadataJSON)
		if metaErr != nil {
			return record, metaErr
		}
		record.Metadata = &meta
	}
	if row.tradeSeq.Valid {
		record.TradeSeq = strPtr(strconv.FormatInt(row.tradeSeq.Int64, 10))
	}
	if row.deviceID.Valid {
		record.DeviceID = strPtr(row.deviceID.String)
	}
	if !row.hasCapabilities {
		return record, errors.New("save version is missing its capability set")
	}
	capabilities, capsErr := decodeStoredCapabilitySet(row.capabilitiesJSON, maxCapabilities)
	if capsErr != nil {
		return record, capsErr
	}
	record.RequiredCapabilities = capabilityList(capabilities)
	return record, nil
}

// saveHeadForRead loads the head fields both read endpoints
// pre-check. found is false when no head row exists; callers keep
// their own log messages and deleted responses.
func (s *Server) saveHeadForRead(ctx context.Context, accountID, saveID string) (revision int64, deleted int, updatedAt int64, found bool, err error) {
	err = s.db.QueryRowContext(ctx,
		"SELECT revision, deleted, updated_at FROM save_heads WHERE account_id = ? AND save_id = ?",
		accountID, saveID).Scan(&revision, &deleted, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, 0, false, err
	}
	return revision, deleted, updatedAt, true, nil
}

func (s *Server) loadSaveVersion(ctx context.Context, accountID, saveID string, revision int64) (saveViewResponse, bool, error) {
	var view saveViewResponse
	var payload []byte
	row := saveVersionRow{revision: revision}
	err := s.db.QueryRowContext(ctx,
		`SELECT v.payload, v.sha256, v.game_id, v.save_schema, v.payload_codec, v.metadata_json, v.trade_seq, v.device_id, v.created_at, v.required_capabilities_json
		 FROM save_versions v JOIN save_heads h ON h.account_id = v.account_id AND h.save_id = v.save_id
		 WHERE v.account_id = ? AND v.save_id = ? AND v.revision = ?`,
		accountID, saveID, revision).Scan(
		&payload, &row.digest, &row.gameID, &row.saveSchema, &row.payloadCodec, &row.metadataJSON,
		&row.tradeSeq, &row.deviceID, &row.createdAt, &row.capabilitiesJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return view, false, nil
	}
	if err != nil {
		return view, false, err
	}
	row.hasMetadata = true
	row.hasCapabilities = true
	record, recordErr := row.record(saveID, false)
	if recordErr != nil {
		return view, false, recordErr
	}
	view.saveRecordResponse = record
	view.PayloadBase64 = base64.StdEncoding.EncodeToString(payload)
	return view, true, nil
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
	headRevision, deleted, _, found, err := s.saveHeadForRead(r.Context(), p.accountID, saveID)
	if err != nil {
		s.log.Error("get save failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if !found {
		s.writeError(w, r, notFoundError())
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
	_, deleted, _, found, err := s.saveHeadForRead(r.Context(), p.accountID, saveID)
	if err != nil {
		s.log.Error("list versions failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if !found {
		s.writeError(w, r, notFoundError())
		return
	}
	if deleted == 1 {
		s.writeError(w, r, newAPIError(http.StatusGone, "save_deleted", "save has been deleted", false))
		return
	}
	rows, err := s.db.QueryContext(r.Context(),
		`SELECT revision, game_id, save_schema, payload_codec, sha256, metadata_json, trade_seq, device_id, created_at, required_capabilities_json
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
		var row saveVersionRow
		if scanErr := rows.Scan(&row.revision, &row.gameID, &row.saveSchema, &row.payloadCodec, &row.digest, &row.metadataJSON, &row.tradeSeq, &row.deviceID, &row.createdAt, &row.capabilitiesJSON); scanErr != nil {
			s.log.Error("list versions scan failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", scanErr.Error()))
			s.writeError(w, r, unavailableError())
			return
		}
		row.hasMetadata = true
		row.hasCapabilities = true
		record, metaErr := row.record("", false)
		if metaErr != nil {
			s.log.Error("list versions metadata decode failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", metaErr.Error()))
			s.writeError(w, r, unavailableError())
			return
		}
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
		        v.game_id, v.save_schema, v.payload_codec, v.sha256, v.metadata_json, v.trade_seq, v.device_id, v.required_capabilities_json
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
	var row saveVersionRow
	var saveID string
	var deletedInt int
	var metadataJSON sql.NullString
	var capabilitiesJSON sql.NullString
	scanErr := rows.Scan(&saveID, &row.revision, &deletedInt, &row.createdAt,
		&row.gameID, &row.saveSchema, &row.payloadCodec, &row.digest, &metadataJSON, &row.tradeSeq, &row.deviceID, &capabilitiesJSON)
	if scanErr != nil {
		return saveRecordResponse{SaveID: saveID}, scanErr
	}
	row.metadataJSON = metadataJSON.String
	row.hasMetadata = metadataJSON.Valid
	row.capabilitiesJSON = capabilitiesJSON.String
	row.hasCapabilities = capabilitiesJSON.Valid
	return row.record(saveID, deletedInt == 1)
}
