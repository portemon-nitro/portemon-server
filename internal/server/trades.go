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
	"slices"
	"strconv"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/store"
)

// Durable trade rounds. SQLite owns the prepare/commit/abort
// decision and both playthrough trade heads; the in-memory session
// owns only notification. A terminal row, once committed, is
// immutable and survives session loss, restart, and revocation.

const (
	tradeNegotiationLifetime = 15 * time.Minute
	tradeSettlementLifetime  = 5 * time.Minute
	tradeMetadataCharge      = 4096
	tradeManifestReservation = 128 << 10
	maxCurrentTradesGlobal   = 128
	maxPartyBodyLimit        = 160 << 10
	maxOutcomeBodyLimit      = 256 << 10
)

type tradeRecordSlotWire struct {
	Slot      int    `json:"slot"`
	MonBase64 string `json:"mon_base64"`
	SHA256    string `json:"sha256"`
}

type tradeParticipantRow struct {
	seat             int
	accountID        string
	deviceID         string
	playthroughID    string
	participantID    string
	partyRevision    int64
	localSaveSHA     []byte
	expectedTradeSeq int64

	partySlot         *int
	monSchema         *string
	monBlob           []byte
	monSHA            []byte
	offerRequestHash  []byte
	offerBaseRevision *int64

	confirmed         bool
	resultingTradeSeq *int64
	appliedAt         *int64
	appliedSaveSHA    []byte
}

type tradeRow struct {
	id             string
	serviceID      string
	creationEpoch  string
	sessionID      string
	contractID     string
	contractJSON   []byte
	revision       int64
	state          string
	createdAt      int64
	expiresAt      int64
	manifest       []byte
	manifestSHA    []byte
	terminalReason *string
	terminalAt     *int64
	participants   [2]tradeParticipantRow
}

func tradeIsTerminal(state string) bool {
	return state == "committed" || state == "aborted"
}

// preparedRevision is the immutable revision the retained
// manifest binds confirmations to. Terminal transitions advance
// trades.revision past it, so exact confirmation retries compare
// against the manifest, never the mutable row revision.
func preparedRevision(t tradeRow) (int64, bool) {
	if t.manifest == nil {
		return 0, false
	}
	// Stream only to the revision member: the immutable manifest
	// is SHA-bound by confirmReplayMatches, and the large contract
	// and offers tail never needs unmarshalling here. Anything
	// malformed up to and including the revision value, a missing
	// revision, or a non-string revision fails exactly as the
	// previous full unmarshal did.
	dec := jsontext.NewDecoder(bytes.NewReader(t.manifest))
	tok, err := dec.ReadToken()
	if err != nil || tok.Kind() != jsontext.KindBeginObject {
		return 0, false
	}
	var seen []string
	for {
		tok, err := dec.ReadToken()
		if err != nil {
			return 0, false
		}
		if tok.Kind() == jsontext.KindEndObject {
			return 0, false
		}
		if tok.Kind() != jsontext.KindString {
			return 0, false
		}
		name := tok.String()
		if slices.Contains(seen, name) {
			return 0, false
		}
		seen = append(seen, name)
		if name != "revision" {
			if err := dec.SkipValue(); err != nil {
				return 0, false
			}
			continue
		}
		tok, err = dec.ReadToken()
		if err != nil || tok.Kind() != jsontext.KindString {
			return 0, false
		}
		return parseDecimalString(tok.String())
	}
}

func confirmReplayMatches(t tradeRow, requestRevision int64, manifestSHA string) bool {
	rev, ok := preparedRevision(t)
	if !ok || t.manifestSHA == nil {
		return false
	}
	return requestRevision == rev && manifestSHA == hex.EncodeToString(t.manifestSHA)
}

// effectiveState derives the disaster-rollback view: a nonterminal
// row from an older recovery epoch is indeterminate, never aborted.
func (t *tradeRow) effectiveState(currentEpoch string) string {
	if !tradeIsTerminal(t.state) && t.creationEpoch != currentEpoch {
		return "indeterminate"
	}
	return t.state
}

func (t *tradeRow) participantByAccount(accountID string) (*tradeParticipantRow, int) {
	for i := range t.participants {
		if t.participants[i].accountID == accountID {
			return &t.participants[i], i
		}
	}
	return nil, -1
}

func tradeNotFoundError() *apiError {
	return newAPIError(http.StatusNotFound, "trade_unknown", "trade not found", false)
}

func tradeIndeterminateError() *apiError {
	return conflictError("trade_indeterminate", "trade outcome is indeterminate after recovery")
}

func tradeOutcomeUnknownError(tradeID string) *apiError {
	err := newAPIError(http.StatusServiceUnavailable, "trade_outcome_unknown", "trade outcome could not be confirmed; query the trade outcome before acting", true)
	err.Details["trade_id"] = tradeID
	return err
}

func wrongDeviceTradeError() *apiError {
	return newAPIError(http.StatusForbidden, "wrong_device", "request must come from the bound device", false)
}

type tradeQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// scanTradeParticipantCols scans one participant row in the column
// order selected by includeBlobs: with blobs it matches
// tradeParticipantColumns, without them tradeSummaryParticipantColumns
// (which omits mon_blob) and monBlob stays nil.
func scanTradeParticipantCols(rows *sql.Rows, includeBlobs bool) (tradeParticipantRow, error) {
	var p tradeParticipantRow
	var partySlot, offerBaseRevision, resultingTradeSeq, appliedAt sql.NullInt64
	var monSchema sql.NullString
	var confirmed int
	var err error
	if includeBlobs {
		err = rows.Scan(
			&p.seat, &p.accountID, &p.deviceID, &p.playthroughID, &p.participantID,
			&p.partyRevision, &p.localSaveSHA, &p.expectedTradeSeq,
			&partySlot, &monSchema, &p.monBlob, &p.monSHA, &p.offerRequestHash, &offerBaseRevision,
			&confirmed, &resultingTradeSeq, &appliedAt, &p.appliedSaveSHA)
	} else {
		err = rows.Scan(
			&p.seat, &p.accountID, &p.deviceID, &p.playthroughID, &p.participantID,
			&p.partyRevision, &p.localSaveSHA, &p.expectedTradeSeq,
			&partySlot, &monSchema, &p.monSHA, &p.offerRequestHash, &offerBaseRevision,
			&confirmed, &resultingTradeSeq, &appliedAt, &p.appliedSaveSHA)
	}
	if err != nil {
		return p, err
	}
	copyBytes := func(b []byte) []byte {
		if b == nil {
			return nil
		}
		out := make([]byte, len(b))
		copy(out, b)
		return out
	}
	p.localSaveSHA = copyBytes(p.localSaveSHA)
	p.monBlob = copyBytes(p.monBlob)
	p.monSHA = copyBytes(p.monSHA)
	p.offerRequestHash = copyBytes(p.offerRequestHash)
	p.appliedSaveSHA = copyBytes(p.appliedSaveSHA)
	if partySlot.Valid {
		v := int(partySlot.Int64)
		p.partySlot = &v
	}
	if monSchema.Valid {
		v := monSchema.String
		p.monSchema = &v
	}
	if offerBaseRevision.Valid {
		v := offerBaseRevision.Int64
		p.offerBaseRevision = &v
	}
	p.confirmed = confirmed == 1
	if resultingTradeSeq.Valid {
		v := resultingTradeSeq.Int64
		p.resultingTradeSeq = &v
	}
	if appliedAt.Valid {
		v := appliedAt.Int64
		p.appliedAt = &v
	}
	return p, nil
}

const tradeParticipantColumns = `seat, account_id, device_id, playthrough_id, participant_id,
	party_revision, local_save_sha256, expected_trade_seq,
	party_slot, mon_schema, mon_blob, mon_sha256, offer_request_hash, offer_base_revision,
	confirmed, resulting_trade_seq, applied_at, applied_save_sha256`

// tradeSummaryParticipantColumns is tradeParticipantColumns without
// the mon_blob record bytes. It serves history summaries, whose
// retained manifest already carries the offers and whose wire
// shape never reads the participant blobs; every other column
// keeps its relative order so summary projection is unchanged.
const tradeSummaryParticipantColumns = `seat, account_id, device_id, playthrough_id, participant_id,
	party_revision, local_save_sha256, expected_trade_seq,
	party_slot, mon_schema, mon_sha256, offer_request_hash, offer_base_revision,
	confirmed, resulting_trade_seq, applied_at, applied_save_sha256`

func loadTradeWith(ctx context.Context, q tradeQuerier, tradeID string) (tradeRow, error) {
	return loadTradeWithCols(ctx, q, tradeID, true)
}

// loadTradeWithCols loads a trade row and both participants. With
// includeBlobs false it selects tradeSummaryParticipantColumns
// instead of the mon_blob bytes; that narrow path is only for
// summary projection of retained terminal trades, so a missing
// manifest is an internal error there rather than a summary with
// silently empty offers (buildTradeSummary derives offers from
// the blobs only when no manifest is present).
func loadTradeWithCols(ctx context.Context, q tradeQuerier, tradeID string, includeBlobs bool) (tradeRow, error) {
	var t tradeRow
	var manifest, manifestSHA, contractJSON []byte
	var terminalReason sql.NullString
	var terminalAt sql.NullInt64
	err := q.QueryRowContext(ctx,
		`SELECT id, service_id, creation_epoch, session_id, contract_id, contract_json, revision, state,
			created_at, expires_at, manifest, manifest_sha256, terminal_reason, terminal_at
		 FROM trades WHERE id = ?`, tradeID).Scan(
		&t.id, &t.serviceID, &t.creationEpoch, &t.sessionID, &t.contractID, &contractJSON,
		&t.revision, &t.state, &t.createdAt, &t.expiresAt, &manifest, &manifestSHA, &terminalReason, &terminalAt)
	if err != nil {
		return tradeRow{}, err
	}
	if manifest != nil {
		t.manifest = append([]byte(nil), manifest...)
	}
	if !includeBlobs && t.manifest == nil {
		return tradeRow{}, fmt.Errorf("trade %s summary load missing manifest", tradeID)
	}
	if manifestSHA != nil {
		t.manifestSHA = append([]byte(nil), manifestSHA...)
	}
	t.contractJSON = append([]byte(nil), contractJSON...)
	if terminalReason.Valid {
		v := terminalReason.String
		t.terminalReason = &v
	}
	if terminalAt.Valid {
		v := terminalAt.Int64
		t.terminalAt = &v
	}
	participantColumns := tradeParticipantColumns
	if !includeBlobs {
		participantColumns = tradeSummaryParticipantColumns
	}
	rows, err := q.QueryContext(ctx,
		`SELECT `+participantColumns+` FROM trade_participants WHERE trade_id = ? ORDER BY seat ASC`, tradeID)
	if err != nil {
		return tradeRow{}, err
	}
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		if count >= 2 {
			return tradeRow{}, fmt.Errorf("trade %s has more than two participants", tradeID)
		}
		p, scanErr := scanTradeParticipantCols(rows, includeBlobs)
		if scanErr != nil {
			return tradeRow{}, scanErr
		}
		t.participants[count] = p
		count++
	}
	if err := rows.Err(); err != nil {
		return tradeRow{}, err
	}
	if count != 2 {
		return tradeRow{}, fmt.Errorf("trade %s has %d participants, want 2", tradeID, count)
	}
	return t, nil
}

func (s *Server) loadTrade(ctx context.Context, tradeID string) (tradeRow, error) {
	return loadTradeWith(ctx, s.db, tradeID)
}

// --- wire projections ---

type tradeParticipantWire struct {
	Seat          int    `json:"seat"`
	ParticipantID string `json:"participant_id"`
	Confirmed     bool   `json:"confirmed"`
	Applied       bool   `json:"applied"`
}

type tradeOfferWire struct {
	Seat          int    `json:"seat"`
	PartyRevision string `json:"party_revision"`
	PartySlot     int    `json:"party_slot"`
	MonSchema     string `json:"mon_schema"`
	MonBase64     string `json:"mon_base64"`
	SHA256        string `json:"sha256"`
}

type tradeSummaryCheckpointWire struct {
	PlaythroughID     string  `json:"playthrough_id"`
	LocalSaveSHA256   string  `json:"local_save_sha256"`
	ExpectedTradeSeq  *string `json:"expected_trade_seq"`
	ResultingTradeSeq *string `json:"resulting_trade_seq"`
	AppliedSaveSHA256 *string `json:"applied_save_sha256"`
}

type tradeSummaryWire struct {
	TradeID        string                      `json:"trade_id"`
	SessionID      string                      `json:"session_id"`
	ContractID     string                      `json:"contract_id"`
	State          string                      `json:"state"`
	CreationEpoch  string                      `json:"creation_epoch"`
	Revision       string                      `json:"revision"`
	ExpiresAt      *string                     `json:"expires_at"`
	ManifestSHA256 *string                     `json:"manifest_sha256"`
	TerminalReason *string                     `json:"terminal_reason"`
	Participants   []tradeParticipantWire      `json:"participants"`
	Offers         []tradeOfferWire            `json:"offers"`
	ManifestBase64 *string                     `json:"manifest_base64"`
	OwnCheckpoint  *tradeSummaryCheckpointWire `json:"own_checkpoint"`
}

func decimalStringPtr(v int64) *string {
	text := strconv.FormatInt(v, 10)
	return &text
}

func buildTradeSummary(t tradeRow, callerAccountID, currentEpoch string) tradeSummaryWire {
	out := tradeSummaryWire{
		TradeID:       t.id,
		SessionID:     t.sessionID,
		ContractID:    t.contractID,
		State:         t.effectiveState(currentEpoch),
		CreationEpoch: t.creationEpoch,
		Revision:      strconv.FormatInt(t.revision, 10),
		Participants:  []tradeParticipantWire{},
		Offers:        []tradeOfferWire{},
	}
	expires := formatUnix(t.expiresAt)
	out.ExpiresAt = &expires
	if t.manifestSHA != nil {
		text := hex.EncodeToString(t.manifestSHA)
		out.ManifestSHA256 = &text
	}
	if t.terminalReason != nil {
		v := *t.terminalReason
		out.TerminalReason = &v
	}
	if t.manifest != nil {
		text := base64.StdEncoding.EncodeToString(t.manifest)
		out.ManifestBase64 = &text
	}
	for _, p := range t.participants {
		out.Participants = append(out.Participants, tradeParticipantWire{
			Seat:          p.seat,
			ParticipantID: p.participantID,
			Confirmed:     p.confirmed,
			Applied:       p.appliedAt != nil,
		})
		if t.manifest == nil && p.partySlot != nil && p.monSchema != nil {
			out.Offers = append(out.Offers, tradeOfferWire{
				Seat:          p.seat,
				PartyRevision: strconv.FormatInt(p.partyRevision, 10),
				PartySlot:     *p.partySlot,
				MonSchema:     *p.monSchema,
				MonBase64:     base64.StdEncoding.EncodeToString(p.monBlob),
				SHA256:        hex.EncodeToString(p.monSHA),
			})
		}
	}
	if own, _ := t.participantByAccount(callerAccountID); own != nil {
		checkpoint := &tradeSummaryCheckpointWire{
			PlaythroughID:    own.playthroughID,
			LocalSaveSHA256:  hex.EncodeToString(own.localSaveSHA),
			ExpectedTradeSeq: decimalStringPtr(own.expectedTradeSeq),
		}
		if own.resultingTradeSeq != nil {
			checkpoint.ResultingTradeSeq = decimalStringPtr(*own.resultingTradeSeq)
		}
		if own.appliedSaveSHA != nil {
			text := hex.EncodeToString(own.appliedSaveSHA)
			checkpoint.AppliedSaveSHA256 = &text
		}
		out.OwnCheckpoint = checkpoint
	}
	return out
}

func (s *Server) tradeSummaryBody(t tradeRow, callerAccountID string) ([]byte, error) {
	return encodeReply(buildTradeSummary(t, callerAccountID, s.meta.RecoveryEpoch))
}

// --- quota accounting ---

// tradeChargesTx returns the retained-storage charge for trade rows:
// a fixed per-round metadata charge from creation, actual selected
// record bytes, actual manifest bytes once terminal, and the
// worst-case manifest reservation while offers are being accepted.
// Account charges split the manifest by seat (seat 0 rounds up).
func tradeChargesTx(ctx context.Context, tx *sql.Tx, accountID string) (int64, int64, error) {
	// The three per-trade global quantities (rows, terminal
	// manifests, open reservations) share one trades scan. The
	// participant blob total stays a separate scan: joining the
	// tables would charge each trade once per seat.
	tradeCharge := fmt.Sprintf(`COALESCE(SUM(%d
		+ CASE WHEN manifest IS NOT NULL AND state IN ('committed', 'aborted') THEN length(manifest) ELSE 0 END
		+ CASE WHEN state IN ('negotiating', 'prepared') AND EXISTS (SELECT 1 FROM trade_participants p WHERE p.trade_id = trades.id AND p.mon_blob IS NOT NULL) THEN %d ELSE 0 END), 0)`,
		int64(tradeMetadataCharge), int64(tradeManifestReservation))
	var global, monTotal int64
	if err := tx.QueryRowContext(ctx, "SELECT "+tradeCharge+" FROM trades").Scan(&global); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT COALESCE(SUM(length(mon_blob)), 0) FROM trade_participants").Scan(&monTotal); err != nil {
		return 0, 0, err
	}
	global += monTotal

	// The un-joined participant base stays separate from the
	// joined seat splits below, so it still counts exactly the
	// account's participant rows.
	participantCharge := fmt.Sprintf(`COALESCE(SUM(%d + COALESCE(length(mon_blob), 0)), 0)`, int64(tradeMetadataCharge/2))
	var account int64
	if err := tx.QueryRowContext(ctx,
		"SELECT "+participantCharge+" FROM trade_participants WHERE account_id = ?", accountID).Scan(&account); err != nil {
		return 0, 0, err
	}
	var manifestAccount int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(CASE WHEN p.seat = 0 THEN (length(t.manifest) + 1) / 2 ELSE length(t.manifest) / 2 END), 0)
		 FROM trade_participants p JOIN trades t ON t.id = p.trade_id
		 WHERE p.account_id = ? AND t.manifest IS NOT NULL AND t.state IN ('committed', 'aborted')`, accountID).Scan(&manifestAccount); err != nil {
		return 0, 0, err
	}
	account += manifestAccount
	reservationCharge := fmt.Sprintf(`COALESCE(SUM(CASE WHEN p.seat = 0 THEN %d ELSE %d END), 0)`,
		int64((tradeManifestReservation+1)/2), int64(tradeManifestReservation/2))
	var reservationAccount int64
	if err := tx.QueryRowContext(ctx,
		`SELECT `+reservationCharge+` FROM trade_participants p JOIN trades t ON t.id = p.trade_id
		 WHERE p.account_id = ? AND t.state IN ('negotiating', 'prepared')
		 AND EXISTS (SELECT 1 FROM trade_participants q WHERE q.trade_id = t.id AND q.mon_blob IS NOT NULL)`, accountID).Scan(&reservationAccount); err != nil {
		return 0, 0, err
	}
	account += reservationAccount
	return account, global, nil
}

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

// settlementDeadlineFor derives the settlement deadline from the
// recorded terminal decision: five minutes from the decision,
// never extended by retries, heartbeats, or repair passes.
func (s *Server) settlementDeadlineFor(t tradeRow) time.Time {
	if t.terminalAt != nil {
		return time.Unix(*t.terminalAt, 0).Add(tradeSettlementLifetime)
	}
	return s.now().Add(tradeSettlementLifetime)
}

// tradeSubmittedMatches reports whether both submitted snapshots
// name the same accounts, devices, playthroughs, and party
// revisions the durable row froze, seat for seat.
func tradeSubmittedMatches(members [2]seatBinding, submitted [2]*partySnapshot, participants [2]tradeParticipantRow) bool {
	if submitted[0] == nil || submitted[1] == nil {
		return false
	}
	for seat, participant := range participants {
		if members[seat].AccountID != participant.accountID || members[seat].DeviceID != participant.deviceID ||
			members[seat].PlaythroughID != participant.playthroughID ||
			submitted[seat].revision != participant.partyRevision {
			return false
		}
	}
	return true
}

// tradeBindingMatches reports whether the reservation's frozen
// seat binding and the live members both name the same accounts,
// devices, and playthroughs the durable row froze, seat for seat.
func tradeBindingMatches(members [2]seatBinding, boundMembers []seatBinding, participants [2]tradeParticipantRow) bool {
	if len(boundMembers) != 2 {
		return false
	}
	for seat, participant := range participants {
		bound := boundMembers[seat]
		if bound.AccountID != participant.accountID || bound.DeviceID != participant.deviceID ||
			bound.PlaythroughID != participant.playthroughID ||
			members[seat].AccountID != participant.accountID || members[seat].DeviceID != participant.deviceID ||
			members[seat].PlaythroughID != participant.playthroughID {
			return false
		}
	}
	return true
}

// reconcileTradeProjection is the single idempotent transition
// from a durable trade row to the live browse projection. It is
// used by create, offer, confirmation, abort, expiry, retries,
// and maintenance repair: a terminal row marks the round
// settling once with the stable recorded-decision deadline, a
// live row (re)acquires its exact active binding, and a row that
// no longer matches the browse (settled and refreshed, or
// superseded) is left alone. It reports whether the projection
// changed, so callers can notify participants exactly once when
// a decision first becomes visible live. The caller holds
// identityMu and no browse lock.
func (s *Server) reconcileTradeProjection(t tradeRow) bool {
	browse, ok := s.browseForSession(t.sessionID)
	if !ok {
		return false
	}
	if t.effectiveState(s.meta.RecoveryEpoch) == "indeterminate" {
		return false
	}
	browse.mu.Lock()
	if browse.activeTradeID != nil {
		if *browse.activeTradeID != t.id {
			browse.mu.Unlock()
			return false
		}
		changed := false
		if tradeIsTerminal(t.state) && !browse.roundTerminal {
			browse.roundTerminal = true
			browse.terminalState = t.state
			browse.settleDeadline = s.settlementDeadlineFor(t)
			changed = true
		}
		browse.mu.Unlock()
		return changed
	}
	// No active binding yet: evaluate exact-restore candidates
	// under the browse lock, then act on copies outside it.
	members := browse.members
	submittedMatches := tradeSubmittedMatches(members, browse.submitted, t.participants)
	reservation := cloneReservation(browse.reservation)
	browse.mu.Unlock()
	if reservation == nil || reservation.OperationID != t.id {
		if found, foundOK := s.sessionReservationFor(t.sessionID, t.id); foundOK {
			reservation = found
		}
	}
	if reservation == nil || reservation.OperationID != t.id {
		return false
	}
	if !submittedMatches {
		// Fall back to the reservation's frozen seat binding: it
		// must name the same accounts/devices/playthroughs the
		// durable row froze, seat for seat.
		if len(reservation.Binding.Members) != 2 {
			return false
		}
		if !tradeBindingMatches(members, reservation.Binding.Members, t.participants) {
			return false
		}
	}
	browse.mu.Lock()
	defer browse.mu.Unlock()
	if browse.activeTradeID != nil {
		return false
	}
	id := t.id
	browse.activeTradeID = &id
	browse.reservation = cloneReservation(reservation)
	browse.resetTradeNotificationsLocked()
	if tradeIsTerminal(t.state) {
		browse.roundTerminal = true
		browse.terminalState = t.state
		browse.settleDeadline = s.settlementDeadlineFor(t)
	} else {
		browse.roundTerminal = false
		browse.terminalState = ""
		browse.settleDeadline = time.Time{}
	}
	return true
}

// projectAndNotifyTrade is the single owner that reconciles one
// durable row into the live browse projection and publishes
// whatever the peer has not yet successfully been announced:
// a recovered live round emits trade_created (the peer cannot
// query an undisclosed trade ID), a newly terminal decision
// emits trade_decided once, and a matching nonterminal round
// emits trade_offer_changed / trade_confirmed whenever the
// durable revision or first confirmation is newer than the last
// successfully published state — whether the caller is the
// successful mutation, an exact replay, or maintenance repair
// after the caller recovered via the outcome GET. Terminal
// rows publish only the decision, never intermediate offer or
// confirmation history. The caller holds identityMu.
func (s *Server) projectAndNotifyTrade(t tradeRow) {
	browse, ok := s.browseForSession(t.sessionID)
	if !ok {
		return
	}
	if t.effectiveState(s.meta.RecoveryEpoch) == "indeterminate" {
		return
	}
	changed := s.reconcileTradeProjection(t)
	browse.mu.Lock()
	bound := browse.activeTradeID != nil && *browse.activeTradeID == t.id
	browse.mu.Unlock()
	if !bound {
		return
	}
	if tradeIsTerminal(t.state) {
		if changed {
			s.publishTradeDecided(browse, t)
		}
		return
	}
	if changed {
		s.publishTradeCreated(browse, t)
	}
	s.publishTradeOfferChanged(browse, t)
	for _, participant := range t.participants {
		if participant.confirmed {
			s.publishTradeConfirmed(browse, t, participant.seat)
			break
		}
	}
}

func (s *Server) publishTradeCreated(browse *tradeBrowse, t tradeRow) {
	if browse == nil {
		return
	}
	payload, err := encodeOnline(struct {
		SessionID string `json:"session_id"`
		TradeID   string `json:"trade_id"`
		Revision  string `json:"revision"`
	}{SessionID: t.sessionID, TradeID: t.id, Revision: strconv.FormatInt(t.revision, 10)})
	if err != nil {
		return
	}
	s.publishTradeEvent(browse, nil, "trade_created", payload)
}

// manifestSHAText is the hex manifest digest as a newly allocated
// string, or nil when the row carries no manifest digest yet.
func manifestSHAText(t tradeRow) *string {
	if t.manifestSHA == nil {
		return nil
	}
	text := hex.EncodeToString(t.manifestSHA)
	return &text
}

// publishTradeOnce publishes payload when guard allows it and
// runs mark only after a successful publish. The caller holds
// identityMu (which serializes the guard against the publish),
// and neither guard nor mark is ever invoked under browse.mu
// during publication: each takes browse.mu itself, and the
// payload is published with no browse lock held.
func (s *Server) publishTradeOnce(browse *tradeBrowse, guard func() bool, mark func(), eventType string, payload []byte) {
	if browse == nil || guard == nil || !guard() {
		return
	}
	if s.publishTradeEvent(browse, nil, eventType, payload) && mark != nil {
		mark()
	}
}

// publishTradeOfferChanged emits trade_offer_changed for the
// durable revision unless this round already published it. The
// caller holds identityMu, which serializes the check against
// the publish, so an exact-replay retry after a lost first
// publication repairs the peer's stream exactly once and
// repeated retries stay silent.
func (s *Server) publishTradeOfferChanged(browse *tradeBrowse, t tradeRow) {
	if browse == nil || t.revision == 0 {
		return
	}
	payload, err := encodeOnline(struct {
		SessionID      string  `json:"session_id"`
		TradeID        string  `json:"trade_id"`
		Revision       string  `json:"revision"`
		State          string  `json:"state"`
		ManifestSHA256 *string `json:"manifest_sha256"`
	}{
		SessionID: t.sessionID, TradeID: t.id,
		Revision: strconv.FormatInt(t.revision, 10), State: t.state, ManifestSHA256: manifestSHAText(t),
	})
	if err != nil {
		return
	}
	s.publishTradeOnce(browse, func() bool {
		browse.mu.Lock()
		defer browse.mu.Unlock()
		return browse.activeTradeID != nil && *browse.activeTradeID == t.id && browse.offerNotifiedRevision < t.revision
	}, func() {
		browse.mu.Lock()
		defer browse.mu.Unlock()
		if browse.offerNotifiedRevision < t.revision {
			browse.offerNotifiedRevision = t.revision
		}
	}, "trade_offer_changed", payload)
}

// publishTradeConfirmed emits trade_confirmed for the first
// confirmation by seat unless this round already published it;
// an exact confirm retry therefore repairs a lost first
// publication exactly once. The caller holds identityMu.
func (s *Server) publishTradeConfirmed(browse *tradeBrowse, t tradeRow, seat int) {
	if browse == nil {
		return
	}
	payload, err := encodeOnline(struct {
		SessionID string `json:"session_id"`
		TradeID   string `json:"trade_id"`
		Revision  string `json:"revision"`
		Seat      int    `json:"seat"`
	}{
		SessionID: t.sessionID, TradeID: t.id,
		Revision: strconv.FormatInt(t.revision, 10), Seat: seat,
	})
	if err != nil {
		return
	}
	s.publishTradeOnce(browse, func() bool {
		browse.mu.Lock()
		defer browse.mu.Unlock()
		return browse.activeTradeID != nil && *browse.activeTradeID == t.id &&
			!(browse.confirmNotified && browse.confirmNotifiedSeat == seat)
	}, func() {
		browse.mu.Lock()
		defer browse.mu.Unlock()
		browse.confirmNotified = true
		browse.confirmNotifiedSeat = seat
	}, "trade_confirmed", payload)
}

// detachedTradeReservations copies the exact trade-operation
// reservations currently held by live sessions. This is the
// session manager's existing reservation authority, enumerated
// for maintenance recovery; no separate index is maintained.
func (s *Server) detachedTradeReservations() []*sessionReservation {
	m := s.online
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*sessionReservation
	for _, sess := range m.sessions {
		if sess.contract.Kind == "trade" && sess.reservation != nil {
			out = append(out, cloneReservation(sess.reservation))
		}
	}
	return out
}

// reconcileTradeByID loads one trade under a bounded cleanup
// context (never a possibly-canceled request context) and
// reconciles its projection.
func (s *Server) reconcileTradeByID(tradeID string) error {
	ctx, cancel := s.cleanupContext()
	defer cancel()
	t, err := s.loadTrade(ctx, tradeID)
	if err != nil {
		return err
	}
	s.projectAndNotifyTrade(t)
	return nil
}

// reloadAndPublishTrade reloads one committed trade under a
// bounded cleanup context (never the possibly-canceled ctx,
// which only supplies the request ID for an encode-failure log),
// reconciles by ID and reports the outcome unknown when that
// reload fails, then projects/notifies and encodes the summary.
// The caller holds identityMu.
func (s *Server) reloadAndPublishTrade(ctx context.Context, tradeID, accountID string) (tradeRow, []byte, *apiError) {
	cleanupCtx, cleanupCancel := s.cleanupContext()
	updated, loadErr := s.loadTrade(cleanupCtx, tradeID)
	cleanupCancel()
	if loadErr != nil {
		_ = s.reconcileTradeByID(tradeID)
		return tradeRow{}, nil, tradeOutcomeUnknownError(tradeID)
	}
	s.projectAndNotifyTrade(updated)
	body, encErr := s.tradeSummaryBody(updated, accountID)
	if encErr != nil {
		s.log.Error("online request failed", slog.String("request_id", tradeRequestID(ctx)), slog.String("error", encErr.Error()))
		return updated, nil, unavailableError()
	}
	return updated, body, nil
}

func (s *Server) sessionReservationFor(sessionID, operationID string) (*sessionReservation, bool) {
	m := s.online
	if m == nil {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	sess, ok := m.sessions[sessionID]
	if !ok || sess.reservation == nil || sess.reservation.OperationID != operationID {
		return nil, false
	}
	return cloneReservation(sess.reservation), true
}

func (s *Server) publishTradeEvent(browse *tradeBrowse, reservation *sessionReservation, eventType string, payload []byte) bool {
	if browse == nil {
		return false
	}
	var resPtr *sessionReservation
	if reservation != nil {
		copied := cloneReservation(reservation)
		resPtr = copied
	} else if browse != nil {
		browse.mu.Lock()
		resPtr = cloneReservation(browse.reservation)
		browse.mu.Unlock()
	}
	binding := browse.binding
	if err := s.publishSessionEvent(binding, resPtr, eventType, payload); err != nil {
		s.log.Debug("trade event publish skipped", slog.String("error", err.Error()))
		return false
	}
	return true
}

type tradeDecidedPayload struct {
	SessionID      string  `json:"session_id"`
	TradeID        string  `json:"trade_id"`
	State          string  `json:"state"`
	Revision       string  `json:"revision"`
	ManifestSHA256 *string `json:"manifest_sha256"`
	TerminalReason string  `json:"terminal_reason"`
}

func (s *Server) publishTradeDecided(browse *tradeBrowse, t tradeRow) {
	if browse == nil {
		return
	}
	manifestSHA := manifestSHAText(t)
	reason := ""
	if t.terminalReason != nil {
		reason = *t.terminalReason
	}
	payload, err := encodeOnline(tradeDecidedPayload{
		SessionID: t.sessionID, TradeID: t.id, State: t.state,
		Revision: strconv.FormatInt(t.revision, 10), ManifestSHA256: manifestSHA, TerminalReason: reason,
	})
	if err != nil {
		return
	}
	s.publishTradeEvent(browse, nil, "trade_decided", payload)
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
		budget := storageBudget(s.cfg.StorageBudgetBytes)
		writeErr := store.Write(ctx, s.db, func(tx *sql.Tx) error {
			if err := s.checkPhysicalReserveFor(tradeManifestReservation); err != nil {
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
		record := snapshot.records[parsed.partySlot]
		recordSum := sha256.Sum256(record)
		if hex.EncodeToString(recordSum[:]) != parsed.shaHex {
			return onlineOutcome{err: conflictError("trade_conflict", "offer digest does not match the frozen record")}
		}
		budget := storageBudget(s.cfg.StorageBudgetBytes)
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
			if err := s.checkPhysicalReserveFor(int64(len(record)) + tradeManifestReservation); err != nil {
				return err
			}
			if _, execErr := tx.ExecContext(ctx,
				`UPDATE trade_participants
				 SET party_slot = ?, mon_schema = ?, mon_blob = ?, mon_sha256 = ?,
				     offer_request_hash = ?, offer_base_revision = ?
				 WHERE trade_id = ? AND seat = ?`,
				parsed.partySlot, snapshot.schema, record, recordSum[:], parsed.requestHash[:],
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
						Seat:          participant.seat,
						PartyRevision: participant.partyRevision,
						PartySlot:     *participant.partySlot,
						MonSchema:     *participant.monSchema,
						MonBlob:       participant.monBlob,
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
	if err := json.Unmarshal(data, &contract); err != nil {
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

// --- history ---

type tradeHistoryWire struct {
	Trades          []tradeSummaryWire `json:"trades"`
	CurrentTradeSeq string             `json:"current_trade_seq"`
	ActiveTradeID   *string            `json:"active_trade_id"`
	NextAfter       *string            `json:"next_after"`
}

func (s *Server) listTradeHistory(w http.ResponseWriter, r *http.Request, playthroughID string) {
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
	// One coherent read snapshot: the head, the GTS
	// compatibility fence, the page identities, and every loaded
	// summary describe the same committed state. A first GTS
	// commit therefore yields either the complete pre-GTS page
	// or the explicit protocol-required refusal, never a page
	// whose head straddles the commit. The transaction ends
	// before any response bytes are written.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		s.log.Error("list trade history failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	out, apiErr := func() (tradeHistoryWire, *apiError) {
		defer func() { _ = tx.Rollback() }()
		unavailable := func(op string, cause error) (tradeHistoryWire, *apiError) {
			s.log.Error("list trade history failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", op+": "+cause.Error()))
			return tradeHistoryWire{}, unavailableError()
		}
		var currentSeq int64
		var active sql.NullString
		err := tx.QueryRowContext(ctx,
			"SELECT trade_seq, active_trade_id FROM playthroughs WHERE account_id = ? AND playthrough_id = ?",
			p.accountID, playthroughID).Scan(&currentSeq, &active)
		if errors.Is(err, sql.ErrNoRows) {
			return tradeHistoryWire{}, notFoundError()
		}
		if err != nil {
			return unavailable("read trade head", err)
		}
		// The legacy view can only speak for synchronous history. Once
		// this playthrough has committed asynchronous operations (or
		// an indeterminate listing awaiting reconciliation), the
		// unified transfer history is the complete record.
		var gtsOps int
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM gts_operations WHERE account_id = ? AND playthrough_id = ? AND resulting_seq IS NOT NULL",
			p.accountID, playthroughID).Scan(&gtsOps); err != nil {
			return unavailable("check exchange operations", err)
		}
		gtsState, gtsFound, gtsStateErr := gtsStateTx(ctx, tx, p.accountID, playthroughID, s.meta.RecoveryEpoch)
		if gtsStateErr != nil {
			return unavailable("check exchange state", gtsStateErr)
		}
		if gtsOps > 0 || (gtsFound && gtsState.State == gtsStateIndeterminate) {
			return tradeHistoryWire{}, conflictError("transfer_protocol_required", "transfer history requires the unified transfer protocol")
		}
		rows, err := tx.QueryContext(ctx,
			`SELECT p.trade_id FROM trade_participants p
			 WHERE p.account_id = ? AND p.playthrough_id = ? AND p.resulting_trade_seq IS NOT NULL AND p.resulting_trade_seq > ?
			 ORDER BY p.resulting_trade_seq ASC LIMIT ?`,
			p.accountID, playthroughID, after, limit+1)
		if err != nil {
			return unavailable("query trade history", err)
		}
		var ids []string
		for rows.Next() {
			var id string
			if scanErr := rows.Scan(&id); scanErr != nil {
				_ = rows.Close()
				return unavailable("scan trade history", scanErr)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return unavailable("query trade history", err)
		}
		if err := rows.Close(); err != nil {
			return unavailable("query trade history", err)
		}
		out := tradeHistoryWire{
			Trades:          []tradeSummaryWire{},
			CurrentTradeSeq: strconv.FormatInt(currentSeq, 10),
		}
		if active.Valid {
			v := active.String
			out.ActiveTradeID = &v
		}
		// Empty-page envelopes are measured once, with and without
		// a reserved cursor. A cursor is reserved in the accounting
		// whenever further entries remain beyond the candidate, so
		// the byte cap holds for the final body including next_after.
		// Each entry is encoded once for its size; the page itself is
		// encoded only by the final writeJSON below.
		withCursor := out
		withCursor.NextAfter = decimalStringPtr(9223372036854775807)
		accumulator := pageEntryAccumulator{envelopes: measurePageEnvelopes(out, withCursor)}
		hasMore := len(ids) > int(limit)
		var lastIncludedSeq *int64
		for idx, id := range ids {
			if int64(len(out.Trades)) >= limit {
				break
			}
			trade, loadErr := loadTradeWithCols(ctx, tx, id, false)
			if loadErr != nil {
				return unavailable("load trade", loadErr)
			}
			summary := buildTradeSummary(trade, p.accountID, s.meta.RecoveryEpoch)
			entrySize := encodedEntrySize(summary)
			if !accumulator.accepts(entrySize, idx < len(ids)-1) {
				hasMore = true
				break
			}
			out.Trades = append(out.Trades, summary)
			accumulator.add(entrySize)
			// The cursor comes from the checkpoint already loaded for
			// this page; do not reload the last trade to rediscover it.
			if own, _ := trade.participantByAccount(p.accountID); own != nil && own.resultingTradeSeq != nil {
				seq := *own.resultingTradeSeq
				lastIncludedSeq = &seq
			}
		}
		if len(out.Trades) < len(ids) && int64(len(out.Trades)) < limit {
			// Trimmed by the encoded-size bound.
			hasMore = true
		}
		if hasMore && len(out.Trades) > 0 && lastIncludedSeq != nil {
			out.NextAfter = decimalStringPtr(*lastIncludedSeq)
		}
		return out, nil
	}()
	if apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	s.writeJSON(w, r, http.StatusOK, out)
}

// --- capped page accounting ---

// pageEnvelopeSizes holds the encoded lengths (including the
// trailing newline added by encodeReply) of an empty history
// page, with and without a reserved next_after cursor. Measuring
// the envelope once lets a page's exact encoded size be derived
// by summing the entries already accepted into it plus the
// separating commas, instead of re-encoding the whole candidate
// page for every entry.
type pageEnvelopeSizes struct {
	withoutCursor int
	withCursor    int
}

// measurePageEnvelopes encodes each empty-page envelope once. An
// encoding failure leaves the over-limit sentinel, matching the
// former per-candidate measurement failure for every entry past
// the first.
func measurePageEnvelopes(withoutCursor, withCursor any) pageEnvelopeSizes {
	sizes := pageEnvelopeSizes{
		withoutCursor: int(maxOutcomeBodyLimit) + 1,
		withCursor:    int(maxOutcomeBodyLimit) + 1,
	}
	if body, err := encodeReply(withoutCursor); err == nil {
		sizes.withoutCursor = len(body)
	}
	if body, err := encodeReply(withCursor); err == nil {
		sizes.withCursor = len(body)
	}
	return sizes
}

// encodedEntrySize returns the encoded length of one entry as it
// appears embedded in a page array: encodeReply's trailing newline
// is not part of the embedded entry. An encoding failure returns
// the over-limit sentinel, matching the former measurement.
func encodedEntrySize(v any) int {
	body, err := encodeReply(v)
	if err != nil {
		return int(maxOutcomeBodyLimit) + 1
	}
	return len(body) - 1
}

// pageEntryAccumulator tracks the accepted entries of one capped
// page so the next candidate's exact encoded size is the envelope
// plus every accepted entry plus this candidate, plus the commas
// between entries.
type pageEntryAccumulator struct {
	envelopes  pageEnvelopeSizes
	entryBytes int
	included   int
}

func (a *pageEntryAccumulator) candidateSize(entryBytes int, includeCursor bool) int {
	envelope := a.envelopes.withoutCursor
	if includeCursor {
		envelope = a.envelopes.withCursor
	}
	// The envelope already holds the array brackets and trailing
	// newline; a candidate of included+1 entries adds included
	// separating commas.
	return envelope + a.entryBytes + entryBytes + a.included
}

// accepts reports whether the candidate fits under the body cap.
// The first entry is always accepted, as the former measurement
// checks only applied once a page already held an entry.
func (a *pageEntryAccumulator) accepts(entryBytes int, includeCursor bool) bool {
	return a.included == 0 || a.candidateSize(entryBytes, includeCursor) <= int(maxOutcomeBodyLimit)
}

func (a *pageEntryAccumulator) add(entryBytes int) {
	a.entryBytes += entryBytes
	a.included++
}
