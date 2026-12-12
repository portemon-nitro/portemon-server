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
	"math"
)

// The asynchronous exchange ledger. A listing holds one escrowed
// record for its owner; each committed operation is an immutable
// outcome row written atomically with the owning playthrough's
// trade-sequence advance. The sequence is the same checkpoint the
// synchronous trade owner advances, so histories merge by that
// sequence and never form a second chain.

const (
	gtsRowChargeBytes = 4096

	// A deposit pre-reserves the worst-case growth its eventual
	// fulfilment and terminal completion can still add: the
	// largest incoming record (with preview/metadata slack) and
	// one largest bounded operation decision. The reserve is an
	// admission projection at deposit time; committed terminal
	// transitions themselves are never quota-refused.
	gtsIncomingReserveBytes          = maxTradeRecordBytes + gtsRowChargeBytes
	gtsFutureOperationReserveBytes   = gtsOperationBodyLimit + gtsRowChargeBytes
	gtsDepositProjectionReserveBytes = gtsIncomingReserveBytes + gtsFutureOperationReserveBytes
	gtsMaxOperationsPerAccount       = 4096
	gtsMaxOutstandingListingsPerAcct = 1024
	gtsOperationBodyLimit            = 96 << 10
	// gtsCancelBodyLimit bounds the cancel envelope: the
	// base64 of a maximal original request plus a small
	// allowance for the canonical envelope members (three
	// UUID/hex fields and their JSON syntax). Derived from
	// the operation limit so the envelope can always carry
	// every original the ownership endpoints admit.
	gtsCancelEnvelopeAllowance = 1024
	gtsCancelBodyLimit         = 4*((gtsOperationBodyLimit+2)/3) + gtsCancelEnvelopeAllowance
)

const (
	gtsKindDeposit  = "deposit"
	gtsKindExchange = "exchange"
	gtsKindWithdraw = "withdraw"
	gtsKindClaim    = "claim"
	gtsKindAbort    = "abort"
)

const (
	gtsStateOpen          = "open"
	gtsStateFulfilled     = "fulfilled"
	gtsStateClaimed       = "claimed"
	gtsStateWithdrawn     = "withdrawn"
	gtsStateCommitted     = "committed"
	gtsStateAborted       = "aborted"
	gtsStateIndeterminate = "indeterminate"
)

// gtsPreviewWire is the bounded, client-asserted projection of one
// record. The server checks its shape and matches on it; the bytes
// stay opaque.
type gtsPreviewWire struct {
	Species  int    `json:"species"`
	Form     int    `json:"form"`
	Level    int    `json:"level"`
	Gender   string `json:"gender"`
	Shiny    bool   `json:"shiny"`
	IsEgg    bool   `json:"is_egg"`
	Nickname string `json:"nickname"`
	OTName   string `json:"ot_name"`
	HeldItem int    `json:"held_item"`
}

type gtsMonWire struct {
	MonSchema string         `json:"mon_schema"`
	MonBase64 string         `json:"mon_base64"`
	SHA256    string         `json:"sha256"`
	Preview   gtsPreviewWire `json:"preview"`
}

type gtsWantedWire struct {
	Species  int    `json:"species"`
	Gender   string `json:"gender"`
	MinLevel int    `json:"min_level"`
	MaxLevel int    `json:"max_level"`
}

// gtsOutcomeWire is the immutable decision returned for one
// operation. The digest binds the canonical encoding with the
// digest member empty; the acknowledgement endpoint later checks
// that digest without ever rewriting the decision.
type gtsOutcomeWire struct {
	OperationID       string  `json:"operation_id"`
	ListingID         *string `json:"listing_id"`
	Kind              string  `json:"kind"`
	State             string  `json:"state"`
	PlaythroughID     string  `json:"playthrough_id"`
	ServiceID         string  `json:"service_id"`
	CreationEpoch     string  `json:"creation_epoch"`
	ExpectedTradeSeq  *string `json:"expected_trade_seq"`
	ResultingTradeSeq *string `json:"resulting_trade_seq"`
	// AttemptGeneration is omitted (not null) in decisions
	// stored before the generation fence existed, so their
	// canonical re-encoding stays byte-identical.
	AttemptGeneration *string     `json:"attempt_generation,omitempty"`
	LocalSaveSHA256   *string     `json:"local_save_sha256"`
	RequestSHA256     string      `json:"request_sha256"`
	DecisionSHA256    string      `json:"decision_sha256"`
	Outgoing          *gtsMonWire `json:"outgoing"`
	Incoming          *gtsMonWire `json:"incoming"`
}

type gtsListingRow struct {
	id                  string
	ownerAccountID      string
	ownerPlaythroughID  string
	creationEpoch       string
	gameID              string
	state               string
	offeredBlob         []byte
	offeredSHA          []byte
	offeredPreviewJSON  string
	offeredSpecies      int
	offeredGender       string
	offeredLevel        int
	wantedSpecies       int
	wantedGender        string
	wantedMinLevel      int
	wantedMaxLevel      int
	trainerName         string
	avatarID            string
	language            string
	country             int
	region              int
	reportRef           string
	createdAt           int64
	fulfilledAt         sql.NullInt64
	withdrawnAt         sql.NullInt64
	claimedAt           sql.NullInt64
	buyerAccountID      sql.NullString
	buyerPlaythroughID  sql.NullString
	buyerOperationID    sql.NullString
	incomingBlob        []byte
	incomingSHA         []byte
	incomingPreviewJSON sql.NullString
}

// profile projects the stored public trainer profile columns
// verbatim: rows stored under earlier validation rules remain
// readable exactly as written (see profile.go for the shared
// input contract new deposits are validated against).
func (l gtsListingRow) profile() publicTrainerProfile {
	return publicTrainerProfile{
		GameID:      l.gameID,
		TrainerName: l.trainerName,
		AvatarID:    l.avatarID,
		Language:    l.language,
		Country:     l.country,
		Region:      l.region,
		ReportRef:   l.reportRef,
	}
}

func (l gtsListingRow) wanted() gtsWantedWire {
	return gtsWantedWire{
		Species:  l.wantedSpecies,
		Gender:   l.wantedGender,
		MinLevel: l.wantedMinLevel,
		MaxLevel: l.wantedMaxLevel,
	}
}

func (l gtsListingRow) offeredPreview() (gtsPreviewWire, error) {
	var preview gtsPreviewWire
	err := json.Unmarshal([]byte(l.offeredPreviewJSON), &preview, json.RejectUnknownMembers(true))
	return preview, err
}

func gtsMonWireFromParts(blob, digest []byte, previewJSON string) (gtsMonWire, error) {
	var preview gtsPreviewWire
	if err := json.Unmarshal([]byte(previewJSON), &preview, json.RejectUnknownMembers(true)); err != nil {
		return gtsMonWire{}, err
	}
	return gtsMonWire{
		MonSchema: tradeRecordSchema,
		MonBase64: base64.StdEncoding.EncodeToString(blob),
		SHA256:    hex.EncodeToString(digest),
		Preview:   preview,
	}, nil
}

func (l gtsListingRow) offeredMon() (gtsMonWire, error) {
	return gtsMonWireFromParts(l.offeredBlob, l.offeredSHA, l.offeredPreviewJSON)
}

func (l gtsListingRow) incomingMon() (*gtsMonWire, error) {
	if l.incomingBlob == nil {
		return nil, nil
	}
	mon, err := gtsMonWireFromParts(l.incomingBlob, l.incomingSHA, l.incomingPreviewJSON.String)
	if err != nil {
		return nil, err
	}
	return &mon, nil
}

// effectiveListingState projects a nonterminal listing created in
// another recovery epoch as indeterminate: it is never reopened,
// matched, claimed, or withdrawn automatically.
func (l gtsListingRow) effectiveState(currentEpoch string) string {
	if (l.state == gtsStateOpen || l.state == gtsStateFulfilled) && l.creationEpoch != currentEpoch {
		return gtsStateIndeterminate
	}
	return l.state
}

type gtsOperationRow struct {
	id            string
	accountID     string
	playthroughID string
	creationEpoch string
	kind          string
	listingID     sql.NullString
	requestSHA    []byte
	state         string
	expectedSeq   sql.NullInt64
	resultingSeq  sql.NullInt64
	decision      []byte
	decisionSHA   []byte
	createdAt     int64
	appliedAt     sql.NullInt64
	appliedSHA    []byte
}

const gtsListingColumns = `id, owner_account_id, owner_playthrough_id, creation_epoch, game_id, state,
	offered_blob, offered_sha256, offered_preview_json, offered_species, offered_gender, offered_level,
	wanted_species, wanted_gender, wanted_min_level, wanted_max_level,
	trainer_name, avatar_id, language, country, region, report_ref, created_at,
	fulfilled_at, withdrawn_at, claimed_at, buyer_account_id, buyer_playthrough_id, buyer_operation_id,
	incoming_blob, incoming_sha256, incoming_preview_json`

// gtsPublicListingColumns is the narrow projection the public
// listing responses consume: identity, state, preview, offered
// digest commitment, wanted constraints, and the public
// profile. The escrowed record blob and owner/settlement
// metadata never leave the database on a public browse path;
// the 32-byte digest is the buyer's exchange commitment
// (offered_sha256), not private seller state.
const gtsPublicListingColumns = `l.id, l.creation_epoch, l.game_id, l.state,
	l.offered_preview_json,
	l.wanted_species, l.wanted_gender, l.wanted_min_level, l.wanted_max_level,
	l.trainer_name, l.avatar_id, l.language, l.country, l.region, l.report_ref, l.created_at,
	l.offered_sha256`

func scanGTSListingPublic(row interface{ Scan(dest ...any) error }) (gtsListingRow, error) {
	var l gtsListingRow
	err := row.Scan(
		&l.id, &l.creationEpoch, &l.gameID, &l.state,
		&l.offeredPreviewJSON,
		&l.wantedSpecies, &l.wantedGender, &l.wantedMinLevel, &l.wantedMaxLevel,
		&l.trainerName, &l.avatarID, &l.language, &l.country, &l.region, &l.reportRef, &l.createdAt,
		&l.offeredSHA)
	if err != nil {
		return l, err
	}
	l.offeredSHA = append([]byte(nil), l.offeredSHA...)
	return l, nil
}

func scanGTSListing(row interface{ Scan(dest ...any) error }) (gtsListingRow, error) {
	var l gtsListingRow
	err := row.Scan(
		&l.id, &l.ownerAccountID, &l.ownerPlaythroughID, &l.creationEpoch, &l.gameID, &l.state,
		&l.offeredBlob, &l.offeredSHA, &l.offeredPreviewJSON, &l.offeredSpecies, &l.offeredGender, &l.offeredLevel,
		&l.wantedSpecies, &l.wantedGender, &l.wantedMinLevel, &l.wantedMaxLevel,
		&l.trainerName, &l.avatarID, &l.language, &l.country, &l.region, &l.reportRef, &l.createdAt,
		&l.fulfilledAt, &l.withdrawnAt, &l.claimedAt, &l.buyerAccountID, &l.buyerPlaythroughID, &l.buyerOperationID,
		&l.incomingBlob, &l.incomingSHA, &l.incomingPreviewJSON)
	if err != nil {
		return gtsListingRow{}, err
	}
	l.offeredBlob = append([]byte(nil), l.offeredBlob...)
	l.offeredSHA = append([]byte(nil), l.offeredSHA...)
	if l.incomingBlob != nil {
		l.incomingBlob = append([]byte(nil), l.incomingBlob...)
	}
	if l.incomingSHA != nil {
		l.incomingSHA = append([]byte(nil), l.incomingSHA...)
	}
	return l, nil
}

func loadGTSListingTx(ctx context.Context, tx *sql.Tx, listingID string) (gtsListingRow, error) {
	row := tx.QueryRowContext(ctx, "SELECT "+gtsListingColumns+" FROM gts_listings WHERE id = ?", listingID)
	return scanGTSListing(row)
}

const gtsOperationColumns = `id, account_id, playthrough_id, creation_epoch, kind, listing_id,
	request_sha256, state, expected_seq, resulting_seq, decision, decision_sha256, created_at,
	applied_at, applied_save_sha256`

func scanGTSOperation(row interface{ Scan(dest ...any) error }) (gtsOperationRow, error) {
	var op gtsOperationRow
	err := row.Scan(
		&op.id, &op.accountID, &op.playthroughID, &op.creationEpoch, &op.kind, &op.listingID,
		&op.requestSHA, &op.state, &op.expectedSeq, &op.resultingSeq, &op.decision, &op.decisionSHA,
		&op.createdAt, &op.appliedAt, &op.appliedSHA)
	if err != nil {
		return gtsOperationRow{}, err
	}
	op.requestSHA = append([]byte(nil), op.requestSHA...)
	op.decision = append([]byte(nil), op.decision...)
	op.decisionSHA = append([]byte(nil), op.decisionSHA...)
	if op.appliedSHA != nil {
		op.appliedSHA = append([]byte(nil), op.appliedSHA...)
	}
	return op, nil
}

func loadGTSOperationTx(ctx context.Context, tx *sql.Tx, operationID string) (gtsOperationRow, bool, error) {
	row := tx.QueryRowContext(ctx, "SELECT "+gtsOperationColumns+" FROM gts_operations WHERE id = ?", operationID)
	op, err := scanGTSOperation(row)
	if errors.Is(err, sql.ErrNoRows) {
		return gtsOperationRow{}, false, nil
	}
	if err != nil {
		return gtsOperationRow{}, false, err
	}
	return op, true, nil
}

// gtsChargesTx returns the durable storage charge for exchange
// rows: a fixed charge per listing and operation row plus exact
// stored bytes. A listing charges its held record bytes at raw
// size; an operation charges the full stored decision bytes,
// including the base64 payloads embedded in the decision,
// because those bytes are a second persisted representation —
// charging only the decision bytes outside the embedded
// payloads would discount bytes the database actually retains.
// The fixed per-row charge already covers the application
// acknowledgement columns, so acknowledging an operation never
// adds a new charge. An outstanding listing also holds its
// deposit-time projection reserve in this charge — the
// worst-case incoming record plus one future terminal operation
// while open, and the future operation alone once fulfilled —
// so later admissions in any domain see the reserved growth
// already committed against both budgets. The reserve releases
// at the terminal transition in favour of the actual operation
// charge, which is why claim and withdrawal never face a new
// discretionary charge.
func gtsChargesTx(ctx context.Context, tx *sql.Tx, accountID string) (int64, int64, error) {
	listingCharge := fmt.Sprintf(`COALESCE(SUM(%d + length(offered_blob)
		+ COALESCE(length(incoming_blob), 0) + length(CAST(offered_preview_json AS BLOB))
		+ COALESCE(length(CAST(incoming_preview_json AS BLOB)), 0)
		+ CASE state WHEN 'open' THEN %d WHEN 'fulfilled' THEN %d ELSE 0 END), 0)`,
		int64(gtsRowChargeBytes), int64(gtsDepositProjectionReserveBytes), int64(gtsFutureOperationReserveBytes))
	var accountListings, globalListings int64
	if err := tx.QueryRowContext(ctx,
		"SELECT "+listingCharge+" FROM gts_listings WHERE owner_account_id = ?", accountID).Scan(&accountListings); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT "+listingCharge+" FROM gts_listings").Scan(&globalListings); err != nil {
		return 0, 0, err
	}
	opCharge := fmt.Sprintf(`COALESCE(SUM(%d + length(decision)), 0)`, int64(gtsRowChargeBytes))
	var accountOps, globalOps int64
	if err := tx.QueryRowContext(ctx,
		`SELECT `+opCharge+` FROM gts_operations WHERE account_id = ?`, accountID).Scan(&accountOps); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT `+opCharge+` FROM gts_operations`).Scan(&globalOps); err != nil {
		return 0, 0, err
	}
	return accountListings + accountOps, globalListings + globalOps, nil
}

// gtsStateInfo is the outstanding-listing projection shared by the
// head guard, owner status, and the online state.
type gtsStateInfo struct {
	ListingID     string
	State         string
	CreationEpoch string
}

func gtsStateWith(ctx context.Context, q rowQuerier, accountID, playthroughID, currentEpoch string) (gtsStateInfo, bool, error) {
	row := q.QueryRowContext(ctx,
		`SELECT id, state, creation_epoch, created_at FROM gts_listings
		 WHERE owner_account_id = ? AND owner_playthrough_id = ? AND state IN ('open', 'fulfilled')
		 ORDER BY created_at DESC, id DESC LIMIT 1`,
		accountID, playthroughID)
	var info gtsStateInfo
	var createdAt int64
	err := row.Scan(&info.ListingID, &info.State, &info.CreationEpoch, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return gtsStateInfo{}, false, nil
	}
	if err != nil {
		return gtsStateInfo{}, false, err
	}
	if info.CreationEpoch != currentEpoch {
		info.State = gtsStateIndeterminate
	}
	return info, true, nil
}

func gtsStateTx(ctx context.Context, tx *sql.Tx, accountID, playthroughID, currentEpoch string) (gtsStateInfo, bool, error) {
	return gtsStateWith(ctx, tx, accountID, playthroughID, currentEpoch)
}

func gtsIndeterminateError() *apiError {
	return conflictError("gts_indeterminate", "an outstanding exchange outcome is indeterminate after recovery")
}

func gtsUnknownError() *apiError {
	return conflictError("gts_unknown", "exchange outcome is unknown after recovery")
}

// requireNoGTSIndeterminateTx refuses new adoption, save, or
// transfer admission for a playthrough whose outstanding listing
// survived a restore from another epoch.
func (s *Server) requireNoGTSIndeterminateTx(ctx context.Context, tx *sql.Tx, accountID, playthroughID string) error {
	state, found, err := gtsStateTx(ctx, tx, accountID, playthroughID, s.meta.RecoveryEpoch)
	if err != nil {
		return err
	}
	if found && state.State == gtsStateIndeterminate {
		return gtsIndeterminateError()
	}
	return nil
}

func gtsListingChangedError() *apiError {
	return conflictError("gts_listing_changed", "listing is no longer available in the expected state")
}

func gtsMismatchError() *apiError {
	return conflictError("gts_mismatch", "record does not satisfy the requested criteria")
}

// encodeGTSOutcome renders one immutable decision and returns its
// digest. The digest covers the canonical encoding with the
// digest member empty.
func encodeGTSOutcome(outcome gtsOutcomeWire) ([]byte, string, error) {
	outcome.DecisionSHA256 = ""
	body, err := encodeReply(outcome)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(bytes.TrimSpace(body))
	digest := hex.EncodeToString(sum[:])
	outcome.DecisionSHA256 = digest
	body, err = encodeReply(outcome)
	if err != nil {
		return nil, "", err
	}
	if len(body) > gtsOperationBodyLimit {
		return nil, "", fmt.Errorf("exchange decision exceeds the byte bound")
	}
	return body, digest, nil
}

func insertGTSOperationTx(ctx context.Context, tx *sql.Tx, op gtsOperationRow) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO gts_operations (id, account_id, playthrough_id, creation_epoch, kind, listing_id,
			request_sha256, state, expected_seq, resulting_seq, decision, decision_sha256, created_at,
			applied_at, applied_save_sha256)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		op.id, op.accountID, op.playthroughID, op.creationEpoch, op.kind, op.listingID,
		op.requestSHA, op.state, op.expectedSeq, op.resultingSeq, op.decision, op.decisionSHA,
		op.createdAt, op.appliedAt, op.appliedSHA)
	return err
}

// commitGTSOperationTx renders the committed outcome for one
// operation and inserts its ledger row in the caller's
// transaction, returning the decision bytes. Callers keep
// their own ordering of listing-row writes and head advances
// around this call.
func (s *Server) commitGTSOperationTx(ctx context.Context, tx *sql.Tx, accountID string, common validatedGTSOperation, requestHash []byte, kind string, listingID string, outgoing, incoming *gtsMonWire, now int64) ([]byte, error) {
	decision, digestHex, err := s.gtsNewOutcome(common.operationID, kind, common.playthroughID, &listingID,
		common.expectedSeq, common.attemptGeneration, common.localSaveSHA256, requestHash, outgoing, incoming)
	if err != nil {
		return nil, err
	}
	digestBytes, _ := hex.DecodeString(digestHex)
	if err := insertGTSOperationTx(ctx, tx, gtsOperationRow{
		id: common.operationID, accountID: accountID, playthroughID: common.playthroughID,
		creationEpoch: s.meta.RecoveryEpoch, kind: kind,
		listingID:  sql.NullString{String: listingID, Valid: true},
		requestSHA: requestHash, state: gtsStateCommitted,
		expectedSeq:  sql.NullInt64{Int64: common.expectedSeq, Valid: true},
		resultingSeq: sql.NullInt64{Int64: common.expectedSeq + 1, Valid: true},
		decision:     decision, decisionSHA: digestBytes, createdAt: now,
		appliedAt: sql.NullInt64{}, appliedSHA: nil,
	}); err != nil {
		return nil, err
	}
	return decision, nil
}

// advanceGTSHeadTx compares-and-swaps the shared trade head by
// exactly one sequence inside the caller's transaction.
func advanceGTSHeadTx(ctx context.Context, tx *sql.Tx, accountID, playthroughID string, expected int64) error {
	if expected == math.MaxInt64 {
		return conflictError("trade_history_conflict", "trade sequence cannot advance further")
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE playthroughs SET trade_seq = ?
		 WHERE account_id = ? AND playthrough_id = ? AND trade_seq = ? AND active_trade_id IS NULL`,
		expected+1, accountID, playthroughID, expected)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return conflictError("trade_history_conflict", "trade sequence does not match the current trade head")
	}
	return nil
}

// requireSaveNotDeletedTx refuses new ownership admission for a
// playthrough whose cloud save was deleted. A playthrough that
// was never synced has no save head and stays admissible; the
// tombstone, not the absence of cloud data, is the boundary.
// Callers invoke it only for new operations, after immutable
// outcome lookup, so committed outcomes and terminal settlement
// of established listings remain recoverable after deletion.
func requireSaveNotDeletedTx(ctx context.Context, tx *sql.Tx, accountID, playthroughID string) error {
	var deleted int
	err := tx.QueryRowContext(ctx,
		"SELECT deleted FROM save_heads WHERE account_id = ? AND save_id = ?",
		accountID, playthroughID).Scan(&deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if deleted == 1 {
		return conflictError("save_deleted", "save has been deleted")
	}
	return nil
}

// gtsHeadForMutationTx loads and guards the shared head for one
// actor playthrough inside a mutation transaction.
func (s *Server) gtsHeadForMutationTx(ctx context.Context, tx *sql.Tx, accountID, playthroughID string, expected int64) (tradeHead, error) {
	head, err := tradeHeadTx(ctx, tx, accountID, playthroughID)
	if err != nil {
		return tradeHead{}, err
	}
	if head.activeTradeID != nil {
		return tradeHead{}, conflictError("trade_pending", "a trade is pending for this playthrough")
	}
	if head.tradeSeq != expected {
		return tradeHead{}, tradeHistoryConflictError(head)
	}
	return head, nil
}

func (s *Server) gtsOperationCountTx(ctx context.Context, tx *sql.Tx, accountID string) (int64, error) {
	var count int64
	err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM gts_operations WHERE account_id = ?", accountID).Scan(&count)
	return count, err
}

// gtsOperationSlotAvailableTx admits new operation rows only
// when the per-account count stays within its cap after
// reserving one future completion row (claim or withdrawal)
// per outstanding listing. Terminal settlement of an already
// committed listing never consults this gate, so its reserved
// slot is always there when needed; a new deposit reserves
// both its own row and its listing's future completion. The
// application acknowledgement is a column update on an existing
// row and needs no slot.
func (s *Server) gtsOperationSlotAvailableTx(ctx context.Context, tx *sql.Tx, accountID string, newRows int64) error {
	opCount, err := s.gtsOperationCountTx(ctx, tx, accountID)
	if err != nil {
		return err
	}
	outstanding, err := s.gtsOutstandingCountTx(ctx, tx, accountID)
	if err != nil {
		return err
	}
	if opCount+outstanding+newRows > gtsMaxOperationsPerAccount {
		return quotaError("exchange operation limit reached")
	}
	return nil
}

func (s *Server) gtsOutstandingCountTx(ctx context.Context, tx *sql.Tx, accountID string) (int64, error) {
	var count int64
	err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM gts_listings WHERE owner_account_id = ? AND state IN ('open', 'fulfilled')",
		accountID).Scan(&count)
	return count, err
}

// gtsAttemptGenerationTx loads the playthrough's current
// attempt generation inside a mutation transaction. An absent
// row reports found=false: no cancel can have fenced it yet.
func gtsAttemptGenerationTx(ctx context.Context, tx *sql.Tx, accountID, playthroughID string) (int64, bool, error) {
	var generation int64
	err := tx.QueryRowContext(ctx,
		"SELECT gts_attempt_generation FROM playthroughs WHERE account_id = ? AND playthrough_id = ?",
		accountID, playthroughID).Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return generation, true, nil
}
