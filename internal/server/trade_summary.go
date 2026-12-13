package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"strconv"
)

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
	var monSchema, monRequirementsJSON sql.NullString
	var confirmed int
	var err error
	if includeBlobs {
		err = rows.Scan(
			&p.seat, &p.accountID, &p.deviceID, &p.playthroughID, &p.participantID,
			&p.partyRevision, &p.localSaveSHA, &p.expectedTradeSeq,
			&partySlot, &monSchema, &p.monBlob, &p.monSHA, &monRequirementsJSON, &p.offerRequestHash, &offerBaseRevision,
			&confirmed, &resultingTradeSeq, &appliedAt, &p.appliedSaveSHA)
	} else {
		err = rows.Scan(
			&p.seat, &p.accountID, &p.deviceID, &p.playthroughID, &p.participantID,
			&p.partyRevision, &p.localSaveSHA, &p.expectedTradeSeq,
			&partySlot, &monSchema, &p.monSHA, &monRequirementsJSON, &p.offerRequestHash, &offerBaseRevision,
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
	// The requirement sidecar is paired with the selected slot:
	// present and valid exactly when an offer exists, absent
	// otherwise. A malformed stored set fails the load closed
	// instead of being coerced to an empty list.
	if partySlot.Valid {
		if !monRequirementsJSON.Valid {
			return p, fmt.Errorf("trade participant %d is missing its requirement sidecar", p.seat)
		}
		required, capsErr := decodeStoredCapabilitySet(monRequirementsJSON.String, maxRecordCapabilities)
		if capsErr != nil {
			return p, capsErr
		}
		p.monRequirements = required
	} else if monRequirementsJSON.Valid {
		return p, fmt.Errorf("trade participant %d carries a requirement sidecar without an offer", p.seat)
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
	party_slot, mon_schema, mon_blob, mon_sha256, mon_requirements_json, offer_request_hash, offer_base_revision,
	confirmed, resulting_trade_seq, applied_at, applied_save_sha256`

// tradeSummaryParticipantColumns is tradeParticipantColumns without
// the mon_blob record bytes. It serves history summaries, whose
// retained manifest already carries the offers and whose wire
// shape never reads the participant blobs; every other column
// keeps its relative order so summary projection is unchanged.
const tradeSummaryParticipantColumns = `seat, account_id, device_id, playthrough_id, participant_id,
	party_revision, local_save_sha256, expected_trade_seq,
	party_slot, mon_schema, mon_sha256, mon_requirements_json, offer_request_hash, offer_base_revision,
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
	Seat                 int      `json:"seat"`
	PartyRevision        string   `json:"party_revision"`
	PartySlot            int      `json:"party_slot"`
	MonSchema            string   `json:"mon_schema"`
	MonBase64            string   `json:"mon_base64"`
	SHA256               string   `json:"sha256"`
	RequiredCapabilities []string `json:"required_capabilities"`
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
				Seat:                 p.seat,
				PartyRevision:        strconv.FormatInt(p.partyRevision, 10),
				PartySlot:            *p.partySlot,
				MonSchema:            *p.monSchema,
				MonBase64:            base64.StdEncoding.EncodeToString(p.monBlob),
				SHA256:               hex.EncodeToString(p.monSHA),
				RequiredCapabilities: append([]string{}, p.monRequirements...),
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
