package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
)

// towerRoomEntry is one frozen opponent: a published team copied
// at download time, or a sample-room reference the client resolves
// against its local retail sample data.
type towerRoomEntry struct {
	Kind        string                `json:"kind"`
	TeamID      *string               `json:"team_id,omitempty"`
	Profile     *publicTrainerProfile `json:"profile,omitempty"`
	Team        *towerTeamRecord      `json:"team,omitempty"`
	TeamSHA256  *string               `json:"team_sha256,omitempty"`
	SampleIndex *int                  `json:"sample_index,omitempty"`
}

type towerSnapshot struct {
	ChallengeID           string           `json:"challenge_id"`
	Rank                  int              `json:"rank"`
	Room                  int              `json:"room"`
	Mode                  string           `json:"mode"`
	CompetitionRuleset    string           `json:"competition_ruleset"`
	SupportedCapabilities []string         `json:"supported_capabilities"`
	Entries               []towerRoomEntry `json:"entries"`
}

// towerFrozenEntries is the canonical compatibility-bound
// snapshot object stored on the challenge row: the pool, the
// support set frozen at download, and the ordered entries.
// Its exact compact encoding is what the snapshot digest
// commits to.
type towerFrozenEntries struct {
	CompetitionRuleset    string           `json:"competition_ruleset"`
	SupportedCapabilities []string         `json:"supported_capabilities"`
	Entries               []towerRoomEntry `json:"entries"`
}

type towerChallengeResponse struct {
	ChallengeID           string           `json:"challenge_id"`
	PlaythroughID         string           `json:"playthrough_id"`
	Rank                  int              `json:"rank"`
	Room                  int              `json:"room"`
	Mode                  string           `json:"mode"`
	CompetitionRuleset    string           `json:"competition_ruleset"`
	SupportedCapabilities capabilityList   `json:"supported_capabilities,omitzero"`
	State                 string           `json:"state"`
	SnapshotSHA256        string           `json:"snapshot_sha256"`
	Entries               []towerRoomEntry `json:"entries"`
	CreatedAt             string           `json:"created_at"`
	ExpiresAt             string           `json:"expires_at"`
	CreationEpoch         string           `json:"creation_epoch"`
	SnapshotExpired       bool             `json:"snapshot_expired,omitempty"`
}

type towerChallengeRow struct {
	id                 string
	accountID          string
	playthroughID      string
	creationEpoch      string
	rank               int
	room               int
	mode               string
	state              string
	requestHash        []byte
	snapshot           []byte
	snapshotSHA256     string
	createdAt          int64
	expiresAt          int64
	terminalAt         sql.NullInt64
	resultJSON         sql.NullString
	resultSHA256       sql.NullString
	resultHash         []byte
	resultKey          sql.NullString
	publishedTeamID    sql.NullString
	competitionRuleset string
}

const towerChallengeColumns = `id, account_id, playthrough_id, creation_epoch, rank, room, mode, state,
	request_hash, snapshot, snapshot_sha256, created_at, expires_at, terminal_at,
	result_json, result_sha256, result_hash, result_key, published_team_id, competition_ruleset`

func scanTowerChallenge(row interface{ Scan(dest ...any) error }) (towerChallengeRow, error) {
	var ch towerChallengeRow
	err := row.Scan(
		&ch.id, &ch.accountID, &ch.playthroughID, &ch.creationEpoch, &ch.rank, &ch.room, &ch.mode, &ch.state,
		&ch.requestHash, &ch.snapshot, &ch.snapshotSHA256, &ch.createdAt, &ch.expiresAt, &ch.terminalAt,
		&ch.resultJSON, &ch.resultSHA256, &ch.resultHash, &ch.resultKey, &ch.publishedTeamID, &ch.competitionRuleset)
	if err != nil {
		return towerChallengeRow{}, err
	}
	ch.requestHash = slices.Clone(ch.requestHash)
	ch.snapshot = slices.Clone(ch.snapshot)
	ch.resultHash = slices.Clone(ch.resultHash)
	return ch, nil
}

func loadTowerChallengeTx(ctx context.Context, tx *sql.Tx, id string) (towerChallengeRow, bool, error) {
	row := tx.QueryRowContext(ctx, "SELECT "+towerChallengeColumns+" FROM tower_challenges WHERE id = ?", id)
	ch, err := scanTowerChallenge(row)
	if errors.Is(err, sql.ErrNoRows) {
		return towerChallengeRow{}, false, nil
	}
	if err != nil {
		return towerChallengeRow{}, false, err
	}
	return ch, true, nil
}

func towerResponseFromSnapshot(playthroughID string, snap towerSnapshot, digest, state, epoch string, createdAt, expiresAt int64, pruned bool) towerChallengeResponse {
	entries := snap.Entries
	if entries == nil {
		entries = []towerRoomEntry{}
	}
	resp := towerChallengeResponse{
		ChallengeID: snap.ChallengeID, PlaythroughID: playthroughID,
		Rank: snap.Rank, Room: snap.Room, Mode: snap.Mode,
		CompetitionRuleset: snap.CompetitionRuleset, State: state,
		SnapshotSHA256: digest, Entries: entries,
		CreatedAt: formatUnix(createdAt), ExpiresAt: formatUnix(expiresAt),
		CreationEpoch: epoch, SnapshotExpired: pruned,
	}
	if !pruned {
		supported := snap.SupportedCapabilities
		if supported == nil {
			supported = []string{}
		}
		resp.SupportedCapabilities = capabilityList(supported)
	}
	return resp
}

// decodeTowerFrozenEntries strictly decodes one stored frozen
// snapshot object and verifies it against the row's digest and
// pool. A mismatch fails closed: the frozen environment is
// never regenerated or defaulted.
func decodeTowerFrozenEntries(snapshot []byte, wantDigest, wantRuleset string) (towerFrozenEntries, error) {
	var frozen towerFrozenEntries
	if err := json.Unmarshal(snapshot, &frozen, json.RejectUnknownMembers(true)); err != nil {
		return frozen, err
	}
	sum := sha256.Sum256(snapshot)
	if hex.EncodeToString(sum[:]) != wantDigest {
		return frozen, fmt.Errorf("tower snapshot digest mismatch")
	}
	if frozen.CompetitionRuleset != wantRuleset {
		return frozen, fmt.Errorf("tower snapshot ruleset mismatch")
	}
	supported, err := validateCapabilitySet(frozen.SupportedCapabilities, maxCapabilities)
	if err != nil {
		return frozen, fmt.Errorf("stored tower snapshot capabilities are invalid: %v", err)
	}
	frozen.SupportedCapabilities = supported
	if frozen.Entries == nil {
		frozen.Entries = []towerRoomEntry{}
	}
	return frozen, nil
}

// towerResponseFromRow projects one challenge row to its wire
// state using the single effective-state rule shared by create
// replay, reads, result admission, and expiry: an open challenge
// from another recovery epoch is indeterminate (never silently
// expired), a current-epoch open challenge past its lifetime is
// expired, and terminal states project as stored.
func towerResponseFromRow(ch towerChallengeRow, now int64, currentEpoch string) (towerChallengeResponse, error) {
	state := ch.state
	if state == "open" {
		if ch.creationEpoch != currentEpoch {
			state = "indeterminate"
		} else if ch.expiresAt <= now {
			state = "expired"
		}
	}
	if len(ch.snapshot) == 0 {
		snap := towerSnapshot{ChallengeID: ch.id, Rank: ch.rank, Room: ch.room, Mode: ch.mode, CompetitionRuleset: ch.competitionRuleset, Entries: []towerRoomEntry{}}
		return towerResponseFromSnapshot(ch.playthroughID, snap, ch.snapshotSHA256, state, ch.creationEpoch, ch.createdAt, ch.expiresAt, true), nil
	}
	frozen, err := decodeTowerFrozenEntries(ch.snapshot, ch.snapshotSHA256, ch.competitionRuleset)
	if err != nil {
		return towerChallengeResponse{}, err
	}
	snap := towerSnapshot{ChallengeID: ch.id, Rank: ch.rank, Room: ch.room, Mode: ch.mode, CompetitionRuleset: frozen.CompetitionRuleset, SupportedCapabilities: frozen.SupportedCapabilities, Entries: frozen.Entries}
	return towerResponseFromSnapshot(ch.playthroughID, snap, ch.snapshotSHA256, state, ch.creationEpoch, ch.createdAt, ch.expiresAt, false), nil
}

// towerItemCountsTx returns the item count for tower ranks,
// challenges, and published teams: one item per row in each
// table, plus one reserved future item per open ranked
// challenge (including an indeterminate older-epoch open
// challenge, which still owns its settlement right). The
// reservation prefunds the team row a publishing terminal
// result may insert: settlement consumes it, while
// no-publish completion, abandon, and expiry release it with
// no new row. Reservations are derived from the challenge
// rows themselves, counted across every ruleset pool, for
// the account and globally. It is summed exactly once into
// the shared aggregate in checkQuotasTx.
func towerItemCountsTx(ctx context.Context, tx *sql.Tx, accountID string) (int64, int64, error) {
	var accountRank, globalRank int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM tower_ranks WHERE account_id = ?", accountID).Scan(&accountRank); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM tower_ranks").Scan(&globalRank); err != nil {
		return 0, 0, err
	}
	var accountChallenges, globalChallenges int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM tower_challenges WHERE account_id = ?", accountID).Scan(&accountChallenges); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM tower_challenges").Scan(&globalChallenges); err != nil {
		return 0, 0, err
	}
	var accountTeams, globalTeams int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM tower_teams WHERE owner_account_id = ?", accountID).Scan(&accountTeams); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM tower_teams").Scan(&globalTeams); err != nil {
		return 0, 0, err
	}
	var accountReserved, globalReserved int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM tower_challenges WHERE account_id = ? AND state = 'open' AND mode = 'ranked'", accountID).Scan(&accountReserved); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM tower_challenges WHERE state = 'open' AND mode = 'ranked'").Scan(&globalReserved); err != nil {
		return 0, 0, err
	}
	return accountRank + accountChallenges + accountTeams + accountReserved,
		globalRank + globalChallenges + globalTeams + globalReserved, nil
}

func towerRankTx(ctx context.Context, tx *sql.Tx, accountID, playthroughID, competitionRuleset string) (int, bool, error) {
	var rank int
	err := tx.QueryRowContext(ctx,
		"SELECT rank FROM tower_ranks WHERE account_id = ? AND playthrough_id = ? AND competition_ruleset = ?",
		accountID, playthroughID, competitionRuleset).Scan(&rank)
	if errors.Is(err, sql.ErrNoRows) {
		return 1, false, nil
	}
	if err != nil {
		return 1, false, err
	}
	return rank, true, nil
}

func towerExpireOpenTx(ctx context.Context, tx *sql.Tx, accountID, playthroughID string, now int64, currentEpoch string) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE tower_challenges SET state = 'expired', terminal_at = expires_at
		 WHERE account_id = ? AND playthrough_id = ? AND state = 'open' AND expires_at <= ? AND creation_epoch = ?`,
		accountID, playthroughID, now, currentEpoch)
	return err
}

func towerUnknownError() *apiError {
	return newAPIError(http.StatusNotFound, "tower_unknown", "tower challenge is not recognized", false)
}

func towerIndeterminateError() *apiError {
	return conflictError("tower_indeterminate", "tower challenge predates the current recovery epoch")
}

func towerClosedError() *apiError {
	return conflictError("tower_challenge_closed", "tower challenge is already closed")
}

// --- own state ---

type towerStateResponse struct {
	PlaythroughID           string  `json:"playthrough_id"`
	CompetitionRuleset      string  `json:"competition_ruleset"`
	Rank                    int     `json:"rank"`
	CurrentChallengeID      *string `json:"current_challenge_id"`
	CurrentChallengeRuleset *string `json:"current_challenge_ruleset"`
}
