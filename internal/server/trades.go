package server

import (
	"context"
	"database/sql"
	"net/http"
	"time"
)

// Durable trade rounds. SQLite owns the prepare/commit/abort
// decision and both playthrough trade heads; the in-memory session
// owns only notification. A terminal row, once committed, is
// immutable and survives session loss, restart, and revocation.

const (
	tradeNegotiationLifetime = 15 * time.Minute
	tradeSettlementLifetime  = 5 * time.Minute
	maxCurrentTradesGlobal   = 128
	maxPartyBodyLimit        = 160 << 10
	maxOutcomeBodyLimit      = 256 << 10
)

type tradeRecordSlotWire struct {
	Slot                 int      `json:"slot"`
	MonBase64            string   `json:"mon_base64"`
	SHA256               string   `json:"sha256"`
	RequiredCapabilities []string `json:"required_capabilities"`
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
	monRequirements   []string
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

// contentCapabilityIncompatibleError refuses a new selected
// offer or exchange whose record requirements are not admitted
// by the applicable supported set. It never gates replays or
// terminal recovery.
func contentCapabilityIncompatibleError() *apiError {
	return newAPIError(http.StatusConflict, "content_capability_incompatible", "content capabilities are incompatible", false)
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

// --- quota accounting ---

// tradeItemCountsTx returns the item count for trade rows: one item
// per trade_participants row, for the account and globally.
func tradeItemCountsTx(ctx context.Context, tx *sql.Tx, accountID string) (int64, int64, error) {
	var account, global int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM trade_participants WHERE account_id = ?", accountID).Scan(&account); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM trade_participants").Scan(&global); err != nil {
		return 0, 0, err
	}
	return account, global, nil
}
