package server

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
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
	ChallengeID string           `json:"challenge_id"`
	Rank        int              `json:"rank"`
	Room        int              `json:"room"`
	Mode        string           `json:"mode"`
	Entries     []towerRoomEntry `json:"entries"`
}

type towerChallengeResponse struct {
	ChallengeID     string           `json:"challenge_id"`
	PlaythroughID   string           `json:"playthrough_id"`
	Rank            int              `json:"rank"`
	Room            int              `json:"room"`
	Mode            string           `json:"mode"`
	State           string           `json:"state"`
	SnapshotSHA256  string           `json:"snapshot_sha256"`
	Entries         []towerRoomEntry `json:"entries"`
	CreatedAt       string           `json:"created_at"`
	ExpiresAt       string           `json:"expires_at"`
	CreationEpoch   string           `json:"creation_epoch"`
	SnapshotExpired bool             `json:"snapshot_expired,omitempty"`
}

type towerChallengeRow struct {
	id              string
	accountID       string
	playthroughID   string
	creationEpoch   string
	rank            int
	room            int
	mode            string
	state           string
	requestHash     []byte
	snapshot        []byte
	snapshotSHA256  string
	createdAt       int64
	expiresAt       int64
	terminalAt      sql.NullInt64
	resultJSON      sql.NullString
	resultSHA256    sql.NullString
	resultHash      []byte
	resultKey       sql.NullString
	publishedTeamID sql.NullString
	// The legacy abandon_hash/abandon_key columns are not
	// selected: abandon is contracted by challenge identity
	// (receiptResourceIdentity), so no key/hash binding is
	// read or written for it. The columns stay in the schema
	// as unused nullable history.
}

const towerChallengeColumns = `id, account_id, playthrough_id, creation_epoch, rank, room, mode, state,
	request_hash, snapshot, snapshot_sha256, created_at, expires_at, terminal_at,
	result_json, result_sha256, result_hash, result_key, published_team_id`

func scanTowerChallenge(row interface{ Scan(dest ...any) error }) (towerChallengeRow, error) {
	var ch towerChallengeRow
	err := row.Scan(
		&ch.id, &ch.accountID, &ch.playthroughID, &ch.creationEpoch, &ch.rank, &ch.room, &ch.mode, &ch.state,
		&ch.requestHash, &ch.snapshot, &ch.snapshotSHA256, &ch.createdAt, &ch.expiresAt, &ch.terminalAt,
		&ch.resultJSON, &ch.resultSHA256, &ch.resultHash, &ch.resultKey, &ch.publishedTeamID)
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
	return towerChallengeResponse{
		ChallengeID: snap.ChallengeID, PlaythroughID: playthroughID,
		Rank: snap.Rank, Room: snap.Room, Mode: snap.Mode, State: state,
		SnapshotSHA256: digest, Entries: entries,
		CreatedAt: formatUnix(createdAt), ExpiresAt: formatUnix(expiresAt),
		CreationEpoch: epoch, SnapshotExpired: pruned,
	}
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
		snap := towerSnapshot{ChallengeID: ch.id, Rank: ch.rank, Room: ch.room, Mode: ch.mode, Entries: []towerRoomEntry{}}
		return towerResponseFromSnapshot(ch.playthroughID, snap, ch.snapshotSHA256, state, ch.creationEpoch, ch.createdAt, ch.expiresAt, true), nil
	}
	var entries []towerRoomEntry
	if err := json.Unmarshal(ch.snapshot, &entries, json.RejectUnknownMembers(true)); err != nil {
		return towerChallengeResponse{}, err
	}
	snap := towerSnapshot{ChallengeID: ch.id, Rank: ch.rank, Room: ch.room, Mode: ch.mode, Entries: entries}
	return towerResponseFromSnapshot(ch.playthroughID, snap, ch.snapshotSHA256, state, ch.creationEpoch, ch.createdAt, ch.expiresAt, false), nil
}

// towerChargesTx returns the durable charge for tower ranks,
// challenges (with the open-challenge reserve for its eventual
// result and optional team), and published teams. It is summed
// exactly once into the shared aggregate in checkQuotasTx.
func towerChargesTx(ctx context.Context, tx *sql.Tx, accountID string) (int64, int64, error) {
	accountRank, err := countChargeTx(ctx, tx, int64(towerRankChargeBytes), "tower_ranks", "WHERE account_id = ?", accountID)
	if err != nil {
		return 0, 0, err
	}
	globalRank, err := countChargeTx(ctx, tx, int64(towerRankChargeBytes), "tower_ranks", "")
	if err != nil {
		return 0, 0, err
	}
	const challengeExpr = "? + length(snapshot) + " +
		"CASE WHEN state = 'open' THEN reserved_charge ELSE length(CAST(COALESCE(result_json, '') AS BLOB)) END"
	accountChallenges, err := sumChargeTx(ctx, tx, challengeExpr, int64(towerRowChargeBytes), "tower_challenges", "WHERE account_id = ?", accountID)
	if err != nil {
		return 0, 0, err
	}
	globalChallenges, err := sumChargeTx(ctx, tx, challengeExpr, int64(towerRowChargeBytes), "tower_challenges", "")
	if err != nil {
		return 0, 0, err
	}
	const teamExpr = "? + length(CAST(team_json AS BLOB)) + length(CAST(profile_json AS BLOB))"
	accountTeams, err := sumChargeTx(ctx, tx, teamExpr, int64(towerRowChargeBytes), "tower_teams", "WHERE owner_account_id = ?", accountID)
	if err != nil {
		return 0, 0, err
	}
	globalTeams, err := sumChargeTx(ctx, tx, teamExpr, int64(towerRowChargeBytes), "tower_teams", "")
	if err != nil {
		return 0, 0, err
	}
	return accountRank + accountChallenges + accountTeams,
		globalRank + globalChallenges + globalTeams, nil
}

func towerRankTx(ctx context.Context, tx *sql.Tx, accountID, playthroughID string) (int, bool, error) {
	var rank int
	err := tx.QueryRowContext(ctx,
		"SELECT rank FROM tower_ranks WHERE account_id = ? AND playthrough_id = ?",
		accountID, playthroughID).Scan(&rank)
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
	PlaythroughID      string  `json:"playthrough_id"`
	Rank               int     `json:"rank"`
	CurrentChallengeID *string `json:"current_challenge_id"`
}
