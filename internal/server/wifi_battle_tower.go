package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"sort"

	"github.com/portemon-nitro/portemon-server/internal/uuid"
)

// Asynchronous Wi-Fi Battle Tower rooms. A challenge is one
// frozen, ordered snapshot of seven opponents downloaded ahead of
// local play: other accounts' published teams where eligible
// teams exist, and retail sample-room references (sample_index
// 0..6 against the client's local sample data) for the rest. The
// server never fabricates a human team, never simulates a battle,
// and never exposes a publisher's account or device identity;
// publishers appear only through their public trainer profile.

const (
	towerRankChargeBytes    = 1024
	towerRowChargeBytes     = 4096
	towerResultReserveBytes = 8192
	towerTeamReserveBytes   = 16384
	towerChallengeReserve   = towerResultReserveBytes + towerTeamReserveBytes
	towerMaxActiveTeams     = 20
	// towerMaxActiveChallenges bounds simultaneously open
	// challenges per account across all playthroughs (ranked,
	// practice, and old-epoch indeterminate alike), separately
	// from the per-playthrough single-open rule and the
	// retained-row cap below.
	towerMaxActiveChallenges = 20
	towerMaxRetained         = 256
	towerCandidateBound      = 100
	towerSnapshotMaxBytes    = 128 << 10
	towerTeamMaxBytes        = 16 << 10
	towerChallengeLifetime   = 30 * 86400
	towerTeamLifetime        = 90 * 86400
	towerSnapshotRetention   = 30 * 86400
	towerChallengeRetention  = 90 * 86400
)

const towerTeamSchema = "gen4-tower-team-v1"

var towerGenders = map[string]bool{"male": true, "female": true, "genderless": true}

// towerMonRecord is the canonical typed team record for one opponent.
// Every field needed to reconstruct the local tower record is
// carried explicitly; there are no opaque payload bytes.
type towerMonRecord struct {
	Species       int    `json:"species"`
	Form          int    `json:"form"`
	Level         int    `json:"level"`
	Moves         []int  `json:"moves"`
	HeldItem      int    `json:"held_item"`
	Nature        int    `json:"nature"`
	IVs           []int  `json:"ivs"`
	EVs           []int  `json:"evs"`
	AbilitySlot   int    `json:"ability_slot"`
	Gender        string `json:"gender"`
	Shiny         bool   `json:"shiny"`
	Friendship    int    `json:"friendship"`
	Nickname      string `json:"nickname"`
	OTName        string `json:"ot_name"`
	PID           int64  `json:"pid"`
	TrainerID     int64  `json:"trainer_id"`
	IntroPhraseID *int   `json:"intro_phrase_id,omitempty"`
	WinPhraseID   *int   `json:"win_phrase_id,omitempty"`
	LossPhraseID  *int   `json:"loss_phrase_id,omitempty"`
}

type towerTeamRecord struct {
	Schema string           `json:"schema"`
	Mons   []towerMonRecord `json:"mons"`
}

type towerMonInput struct {
	Species       *int    `json:"species"`
	Form          *int    `json:"form"`
	Level         *int    `json:"level"`
	Moves         *[]int  `json:"moves"`
	HeldItem      *int    `json:"held_item"`
	Nature        *int    `json:"nature"`
	IVs           *[]int  `json:"ivs"`
	EVs           *[]int  `json:"evs"`
	AbilitySlot   *int    `json:"ability_slot"`
	Gender        *string `json:"gender"`
	Shiny         *bool   `json:"shiny"`
	Friendship    *int    `json:"friendship"`
	Nickname      *string `json:"nickname"`
	OTName        *string `json:"ot_name"`
	PID           *int64  `json:"pid"`
	TrainerID     *int64  `json:"trainer_id"`
	IntroPhraseID *int    `json:"intro_phrase_id,omitempty"`
	WinPhraseID   *int    `json:"win_phrase_id,omitempty"`
	LossPhraseID  *int    `json:"loss_phrase_id,omitempty"`
}

type towerTeamInput struct {
	Schema *string          `json:"schema"`
	Mons   []*towerMonInput `json:"mons"`
}

func validateTowerTeam(in *towerTeamInput) (towerTeamRecord, error) {
	var out towerTeamRecord
	if in == nil || in.Schema == nil || *in.Schema != towerTeamSchema {
		return out, invalidRequest("team schema is not supported")
	}
	if len(in.Mons) != 3 {
		return out, invalidRequest("a tower team holds exactly three monsters")
	}
	out.Schema = towerTeamSchema
	seenSpecies := map[int]bool{}
	seenItems := map[int]bool{}
	for _, mon := range in.Mons {
		if mon == nil || mon.Species == nil || mon.Form == nil || mon.Level == nil || mon.Moves == nil ||
			mon.HeldItem == nil || mon.Nature == nil || mon.IVs == nil || mon.EVs == nil ||
			mon.AbilitySlot == nil || mon.Gender == nil || mon.Shiny == nil || mon.Friendship == nil ||
			mon.Nickname == nil || mon.OTName == nil || mon.PID == nil || mon.TrainerID == nil {
			return out, invalidRequest("all tower monster fields are required")
		}
		if *mon.Species < 1 || *mon.Species > 493 {
			return out, invalidRequest("tower species is out of range")
		}
		if seenSpecies[*mon.Species] {
			return out, invalidRequest("tower species are duplicated")
		}
		seenSpecies[*mon.Species] = true
		if *mon.Form < 0 || *mon.Form > 9999 {
			return out, invalidRequest("tower form is out of range")
		}
		if *mon.Level != 50 {
			return out, invalidRequest("tower monsters are level 50")
		}
		moves := *mon.Moves
		if len(moves) != 4 {
			return out, invalidRequest("a tower monster holds exactly four move slots")
		}
		seenUnused := false
		nonzeroMoves := 0
		for _, move := range moves {
			if move < 0 || move > 65535 {
				return out, invalidRequest("tower move id is out of range")
			}
			if move == 0 {
				seenUnused = true
				continue
			}
			if seenUnused {
				return out, invalidRequest("tower moves after an unused slot are malformed")
			}
			nonzeroMoves++
		}
		if nonzeroMoves == 0 {
			return out, invalidRequest("a tower monster knows at least one move")
		}
		if *mon.HeldItem < 0 || *mon.HeldItem > 65535 {
			return out, invalidRequest("tower held item is out of range")
		}
		if *mon.HeldItem != 0 {
			if seenItems[*mon.HeldItem] {
				return out, invalidRequest("tower held items are duplicated")
			}
			seenItems[*mon.HeldItem] = true
		}
		if *mon.Nature < 0 || *mon.Nature > 24 {
			return out, invalidRequest("tower nature is out of range")
		}
		ivs := *mon.IVs
		if len(ivs) != 6 {
			return out, invalidRequest("a tower monster holds exactly six IVs")
		}
		for _, iv := range ivs {
			if iv < 0 || iv > 31 {
				return out, invalidRequest("tower IV is out of range")
			}
		}
		evs := *mon.EVs
		if len(evs) != 6 {
			return out, invalidRequest("a tower monster holds exactly six EVs")
		}
		evSum := 0
		for _, ev := range evs {
			if ev < 0 || ev > 255 {
				return out, invalidRequest("tower EV is out of range")
			}
			evSum += ev
		}
		if evSum > 510 {
			return out, invalidRequest("tower EV total exceeds 510")
		}
		if *mon.AbilitySlot < 0 || *mon.AbilitySlot > 1 {
			return out, invalidRequest("tower ability slot is out of range")
		}
		if !towerGenders[*mon.Gender] {
			return out, invalidRequest("tower gender is not supported")
		}
		if *mon.Friendship < 0 || *mon.Friendship > 255 {
			return out, invalidRequest("tower friendship is out of range")
		}
		if !validTerminalName(*mon.Nickname, 0, 32) || !validTerminalName(*mon.OTName, 0, 32) {
			return out, invalidRequest("tower names are malformed")
		}
		if *mon.PID < 0 || *mon.PID > 4294967295 || *mon.TrainerID < 0 || *mon.TrainerID > 4294967295 {
			return out, invalidRequest("tower identifiers are out of range")
		}
		for _, phrase := range []*int{mon.IntroPhraseID, mon.WinPhraseID, mon.LossPhraseID} {
			if phrase != nil && (*phrase < 0 || *phrase > 65535) {
				return out, invalidRequest("tower phrase id is out of range")
			}
		}
		out.Mons = append(out.Mons, towerMonRecord{
			Species: *mon.Species, Form: *mon.Form, Level: *mon.Level,
			Moves: append([]int(nil), moves...), HeldItem: *mon.HeldItem,
			Nature: *mon.Nature, IVs: append([]int(nil), ivs...), EVs: append([]int(nil), evs...),
			AbilitySlot: *mon.AbilitySlot, Gender: *mon.Gender, Shiny: *mon.Shiny,
			Friendship: *mon.Friendship, Nickname: *mon.Nickname, OTName: *mon.OTName,
			PID: *mon.PID, TrainerID: *mon.TrainerID,
			IntroPhraseID: mon.IntroPhraseID, WinPhraseID: mon.WinPhraseID, LossPhraseID: mon.LossPhraseID,
		})
	}
	return out, nil
}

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
	ch.requestHash = append([]byte(nil), ch.requestHash...)
	ch.snapshot = append([]byte(nil), ch.snapshot...)
	ch.resultHash = append([]byte(nil), ch.resultHash...)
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
	var accountRank, globalRank int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COALESCE(SUM(?), 0) FROM tower_ranks WHERE account_id = ?",
		int64(towerRankChargeBytes), accountID).Scan(&accountRank); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT COALESCE(SUM(?), 0) FROM tower_ranks",
		int64(towerRankChargeBytes)).Scan(&globalRank); err != nil {
		return 0, 0, err
	}
	const challengeCharge = "COALESCE(SUM(? + length(snapshot) + " +
		"CASE WHEN state = 'open' THEN reserved_charge ELSE length(CAST(COALESCE(result_json, '') AS BLOB)) END), 0)"
	var accountChallenges, globalChallenges int64
	if err := tx.QueryRowContext(ctx,
		"SELECT "+challengeCharge+" FROM tower_challenges WHERE account_id = ?",
		int64(towerRowChargeBytes), accountID).Scan(&accountChallenges); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT "+challengeCharge+" FROM tower_challenges",
		int64(towerRowChargeBytes)).Scan(&globalChallenges); err != nil {
		return 0, 0, err
	}
	const teamCharge = "COALESCE(SUM(? + length(CAST(team_json AS BLOB)) + length(CAST(profile_json AS BLOB))), 0)"
	var accountTeams, globalTeams int64
	if err := tx.QueryRowContext(ctx,
		"SELECT "+teamCharge+" FROM tower_teams WHERE owner_account_id = ?",
		int64(towerRowChargeBytes), accountID).Scan(&accountTeams); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT "+teamCharge+" FROM tower_teams",
		int64(towerRowChargeBytes)).Scan(&globalTeams); err != nil {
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

func (s *Server) getTowerState(w http.ResponseWriter, r *http.Request, playthroughID string) {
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
	ctx := r.Context()
	var exists int
	err := s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM playthroughs WHERE account_id = ? AND playthrough_id = ?",
		p.accountID, playthroughID).Scan(&exists)
	if err != nil {
		s.log.Error("read tower state failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if exists == 0 {
		s.writeError(w, r, notFoundError())
		return
	}
	rank := 1
	err = s.db.QueryRowContext(ctx,
		"SELECT rank FROM tower_ranks WHERE account_id = ? AND playthrough_id = ?",
		p.accountID, playthroughID).Scan(&rank)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.log.Error("read tower rank failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	now := s.now().Unix()
	// Discovery uses the same effective-state rule as admission
	// and reads: a current-epoch open challenge counts only
	// before expiry, while an old-epoch open challenge stays
	// current (indeterminate) regardless of expiry, so its owner
	// can always discover the ID that explicit abandon closes.
	var current sql.NullString
	err = s.db.QueryRowContext(ctx,
		`SELECT id FROM tower_challenges
		 WHERE account_id = ? AND playthrough_id = ? AND state = 'open'
		   AND (creation_epoch <> ? OR expires_at > ?)
		 ORDER BY created_at DESC LIMIT 1`,
		p.accountID, playthroughID, s.meta.RecoveryEpoch, now).Scan(&current)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.log.Error("read tower current challenge failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	resp := towerStateResponse{PlaythroughID: playthroughID, Rank: rank}
	if current.Valid {
		value := current.String
		resp.CurrentChallengeID = &value
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// --- rooms and leaders ---

func (s *Server) towerRankQuery(w http.ResponseWriter, r *http.Request) (int, bool) {
	raw := r.URL.Query().Get("rank")
	rank, ok := parseDecimalString(raw)
	if !ok || rank < 1 || rank > 10 {
		s.writeError(w, r, invalidRequest("rank must be an integer in 1..10"))
		return 0, false
	}
	return int(rank), true
}

type towerRoomSummary struct {
	Room      int `json:"room"`
	TeamCount int `json:"team_count"`
}

type towerRoomsResponse struct {
	Rank  int                `json:"rank"`
	Rooms []towerRoomSummary `json:"rooms"`
}

func (s *Server) listTowerRooms(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	rank, ok := s.towerRankQuery(w, r)
	if !ok {
		return
	}
	now := s.now().Unix()
	rows, err := s.db.QueryContext(r.Context(),
		`SELECT t.room, COUNT(*) FROM tower_teams t
		 JOIN account_moderation m ON m.account_id = t.owner_account_id AND m.banned_at IS NULL
		 WHERE t.rank = ? AND t.expires_at > ? GROUP BY t.room`,
		rank, now)
	if err != nil {
		s.log.Error("list tower rooms failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	counts := map[int]int{}
	var scanErr error
	for rows.Next() {
		var room, count int
		if err := rows.Scan(&room, &count); err != nil {
			scanErr = err
			break
		}
		counts[room] = count
	}
	rowErr := rows.Err()
	_ = rows.Close()
	if scanErr != nil {
		s.log.Error("list tower rooms scan failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", scanErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if rowErr != nil {
		s.log.Error("list tower rooms failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", rowErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	resp := towerRoomsResponse{Rank: rank, Rooms: make([]towerRoomSummary, 0, 50)}
	for room := 1; room <= 50; room++ {
		resp.Rooms = append(resp.Rooms, towerRoomSummary{Room: room, TeamCount: counts[room]})
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

type towerLeaderEntry struct {
	Room    int                  `json:"room"`
	Rank    int                  `json:"rank"`
	Wins    int                  `json:"wins"`
	TeamID  string               `json:"team_id"`
	Profile publicTrainerProfile `json:"profile"`
	Species []int                `json:"species"`
}

type towerLeadersResponse struct {
	Rank    int                `json:"rank"`
	Leaders []towerLeaderEntry `json:"leaders"`
}

func (s *Server) listTowerLeaders(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	rank, ok := s.towerRankQuery(w, r)
	if !ok {
		return
	}
	now := s.now().Unix()
	// One earliest eligible winner per room, selected in SQL and
	// bounded at 30 rows: losing candidates are never scanned,
	// and the result set is fully consumed and closed before
	// the response is written.
	rows, err := s.db.QueryContext(r.Context(),
		`SELECT room, id, wins, profile_json, team_json FROM (
			SELECT t.room, t.id, t.wins, t.profile_json, t.team_json,
				ROW_NUMBER() OVER (PARTITION BY t.room ORDER BY t.created_at ASC, t.id ASC) AS rn
			 FROM tower_teams t
			 JOIN account_moderation m ON m.account_id = t.owner_account_id AND m.banned_at IS NULL
			 WHERE t.rank = ? AND t.wins = 7 AND t.expires_at > ?)
		 WHERE rn = 1 ORDER BY room ASC LIMIT 30`,
		rank, now)
	if err != nil {
		s.log.Error("list tower leaders failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	type leaderRow struct {
		room, wins  int
		teamID      string
		profileJSON string
		teamJSON    string
	}
	var leaderRows []leaderRow
	var scanErr error
	for rows.Next() {
		var row leaderRow
		if err := rows.Scan(&row.room, &row.teamID, &row.wins, &row.profileJSON, &row.teamJSON); err != nil {
			scanErr = err
			break
		}
		leaderRows = append(leaderRows, row)
	}
	rowErr := rows.Err()
	_ = rows.Close()
	if scanErr != nil {
		s.log.Error("list tower leaders scan failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", scanErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if rowErr != nil {
		s.log.Error("list tower leaders failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", rowErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	resp := towerLeadersResponse{Rank: rank, Leaders: []towerLeaderEntry{}}
	for _, row := range leaderRows {
		var profile publicTrainerProfile
		if profileErr := json.Unmarshal([]byte(row.profileJSON), &profile, json.RejectUnknownMembers(true)); profileErr != nil {
			s.log.Error("list tower leaders profile decode failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", profileErr.Error()))
			s.writeError(w, r, unavailableError())
			return
		}
		var team towerTeamRecord
		if teamErr := json.Unmarshal([]byte(row.teamJSON), &team, json.RejectUnknownMembers(true)); teamErr != nil {
			s.log.Error("list tower leaders team decode failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", teamErr.Error()))
			s.writeError(w, r, unavailableError())
			return
		}
		species := make([]int, 0, len(team.Mons))
		for _, mon := range team.Mons {
			species = append(species, mon.Species)
		}
		resp.Leaders = append(resp.Leaders, towerLeaderEntry{
			Room: row.room, Rank: rank, Wins: row.wins, TeamID: row.teamID, Profile: profile, Species: species,
		})
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// --- challenge creation ---

type towerCreateRequest struct {
	ChallengeID *string `json:"challenge_id"`
	GameID      *string `json:"game_id"`
	Rank        *int    `json:"rank"`
	Room        *int    `json:"room"`
	Mode        *string `json:"mode"`
}

type towerCandidate struct {
	id        string
	ownerID   string
	profile   publicTrainerProfile
	team      towerTeamRecord
	teamSHA   string
	orderHash [32]byte
}

func towerCandidatesTx(ctx context.Context, tx *sql.Tx, challengeID, excludeAccount string, rank, room int, now int64) ([]towerCandidate, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT t.id, t.owner_account_id, t.profile_json, t.team_json, t.team_sha256
		 FROM tower_teams t
		 JOIN account_moderation m ON m.account_id = t.owner_account_id AND m.banned_at IS NULL
		 WHERE t.rank = ? AND t.room = ? AND t.expires_at > ? AND t.owner_account_id <> ?
		 ORDER BY t.created_at DESC, t.id DESC LIMIT ?`,
		rank, room, now, excludeAccount, towerCandidateBound)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var candidates []towerCandidate
	seenOwners := map[string]bool{}
	for rows.Next() {
		var cand towerCandidate
		var profileJSON, teamJSON string
		if scanErr := rows.Scan(&cand.id, &cand.ownerID, &profileJSON, &teamJSON, &cand.teamSHA); scanErr != nil {
			return nil, scanErr
		}
		if seenOwners[cand.ownerID] {
			continue
		}
		seenOwners[cand.ownerID] = true
		if err := json.Unmarshal([]byte(profileJSON), &cand.profile, json.RejectUnknownMembers(true)); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(teamJSON), &cand.team, json.RejectUnknownMembers(true)); err != nil {
			return nil, err
		}
		cand.orderHash = sha256.Sum256([]byte(challengeID + "\x00" + cand.id))
		candidates = append(candidates, cand)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(candidates, func(i, j int) bool {
		if cmp := bytes.Compare(candidates[i].orderHash[:], candidates[j].orderHash[:]); cmp != 0 {
			return cmp < 0
		}
		return candidates[i].id < candidates[j].id
	})
	if len(candidates) > 7 {
		candidates = candidates[:7]
	}
	return candidates, nil
}

func (s *Server) createTowerChallenge(w http.ResponseWriter, r *http.Request, playthroughID string) {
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
	var req towerCreateRequest
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.ChallengeID == nil || req.GameID == nil || req.Rank == nil || req.Room == nil || req.Mode == nil {
		s.writeError(w, r, invalidRequest("all challenge fields are required"))
		return
	}
	if !canonicalUUID(*req.ChallengeID) {
		s.writeError(w, r, invalidRequest("challenge_id must be a canonical UUID"))
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if key != *req.ChallengeID {
		s.writeError(w, r, invalidRequest("challenge_id must equal the idempotency key"))
		return
	}
	if !supportedGames[*req.GameID] {
		s.writeError(w, r, invalidRequest("game_id is not supported"))
		return
	}
	if *req.Rank < 1 || *req.Rank > 10 || *req.Room < 1 || *req.Room > 50 {
		s.writeError(w, r, invalidRequest("rank and room are out of range"))
		return
	}
	if *req.Mode != "ranked" && *req.Mode != "practice" {
		s.writeError(w, r, invalidRequest("mode is not supported"))
		return
	}
	challengeID := *req.ChallengeID
	rank := *req.Rank
	room := *req.Room
	mode := *req.Mode
	// Request identity is the exact original body bytes, as for
	// every other mutation: a retry with reordered JSON members
	// is a different request, not a replay. Canonical encoding is
	// reserved for the frozen snapshot and stored result.
	requestHash := sha256.Sum256(rawBody)
	reply, writeErr := s.writeOnce(r.Context(), p, http.MethodPost, r.URL.Path, key, rawBody, receiptDomainOwned, func(tx *sql.Tx) (mutationReply, error) {
		ctx := r.Context()
		now := s.now().Unix()
		existing, found, loadErr := loadTowerChallengeTx(ctx, tx, challengeID)
		if loadErr != nil {
			return mutationReply{}, loadErr
		}
		if found {
			if existing.accountID != p.accountID {
				return mutationReply{}, notFoundError()
			}
			if existing.playthroughID != playthroughID {
				return mutationReply{}, conflictError("idempotency_conflict", "challenge_id was already used for a different playthrough")
			}
			if !bytes.Equal(existing.requestHash, requestHash[:]) {
				return mutationReply{}, conflictError("idempotency_conflict", "challenge_id was already used with different request bytes")
			}
			if existing.state == "open" && existing.creationEpoch != s.meta.RecoveryEpoch {
				return mutationReply{}, towerIndeterminateError()
			}
			resp, respErr := towerResponseFromRow(existing, now, s.meta.RecoveryEpoch)
			if respErr != nil {
				return mutationReply{}, respErr
			}
			body, encErr := encodeReply(resp)
			if encErr != nil {
				return mutationReply{}, encErr
			}
			return mutationReply{status: http.StatusOK, body: body}, nil
		}
		var deleted int
		deletedErr := tx.QueryRowContext(ctx,
			"SELECT deleted FROM save_heads WHERE account_id = ? AND save_id = ?",
			p.accountID, playthroughID).Scan(&deleted)
		if deletedErr != nil && !errors.Is(deletedErr, sql.ErrNoRows) {
			return mutationReply{}, deletedErr
		}
		if deletedErr == nil && deleted == 1 {
			return mutationReply{}, conflictError("save_deleted", "save has been deleted")
		}
		if ensureErr := s.ensurePlaythroughTx(ctx, tx, p.accountID, playthroughID); ensureErr != nil {
			return mutationReply{}, ensureErr
		}
		if expireErr := towerExpireOpenTx(ctx, tx, p.accountID, playthroughID, now, s.meta.RecoveryEpoch); expireErr != nil {
			return mutationReply{}, expireErr
		}
		var activeCount, retainedCount int
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM tower_challenges WHERE account_id = ? AND playthrough_id = ? AND state = 'open'",
			p.accountID, playthroughID).Scan(&activeCount); err != nil {
			return mutationReply{}, err
		}
		if activeCount > 0 {
			return mutationReply{}, conflictError("tower_challenge_active", "a tower challenge is already open for this playthrough")
		}
		// Per-account active cap across all playthroughs, using
		// the same effective-state rule as discovery: current-
		// epoch open rows count only before expiry; old-epoch
		// open rows always count while indeterminate. Known-ID
		// replay above precedes this check, so it stays possible
		// at the cap.
		var accountActive int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM tower_challenges
			 WHERE account_id = ? AND state = 'open' AND (creation_epoch <> ? OR expires_at > ?)`,
			p.accountID, s.meta.RecoveryEpoch, now).Scan(&accountActive); err != nil {
			return mutationReply{}, err
		}
		if accountActive >= towerMaxActiveChallenges {
			return mutationReply{}, quotaError("active tower challenge limit reached")
		}
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM tower_challenges WHERE account_id = ?",
			p.accountID).Scan(&retainedCount); err != nil {
			return mutationReply{}, err
		}
		if retainedCount >= towerMaxRetained {
			return mutationReply{}, quotaError("tower challenge retention limit reached")
		}
		currentRank, hasRank, rankErr := towerRankTx(ctx, tx, p.accountID, playthroughID)
		if rankErr != nil {
			return mutationReply{}, rankErr
		}
		if mode == "ranked" && rank != currentRank {
			return mutationReply{}, conflictError("tower_rank_changed", "ranked room does not match the current rank")
		}
		candidates, candErr := towerCandidatesTx(ctx, tx, challengeID, p.accountID, rank, room, now)
		if candErr != nil {
			return mutationReply{}, candErr
		}
		snap := towerSnapshot{ChallengeID: challengeID, Rank: rank, Room: room, Mode: mode, Entries: []towerRoomEntry{}}
		for _, cand := range candidates {
			teamID := cand.id
			profile := cand.profile
			team := cand.team
			teamSHA := cand.teamSHA
			snap.Entries = append(snap.Entries, towerRoomEntry{
				Kind: "published", TeamID: &teamID, Profile: &profile, Team: &team, TeamSHA256: &teamSHA,
			})
		}
		for sample := 0; len(snap.Entries) < 7; sample++ {
			index := sample
			snap.Entries = append(snap.Entries, towerRoomEntry{Kind: "sample", SampleIndex: &index})
		}
		snapshotBytes, encErr := json.Marshal(snap.Entries)
		if encErr != nil {
			return mutationReply{}, encErr
		}
		if len(snapshotBytes) > towerSnapshotMaxBytes {
			return mutationReply{}, payloadTooLargeError()
		}
		digestSum := sha256.Sum256(snapshotBytes)
		digest := hex.EncodeToString(digestSum[:])
		headroom := int64(len(snapshotBytes)) + towerChallengeReserve + towerRowChargeBytes + metadataGrowthHeadroom
		if reserveErr := s.checkPhysicalReserveFor(headroom); reserveErr != nil {
			return mutationReply{}, reserveErr
		}
		if !hasRank {
			if _, insertErr := tx.ExecContext(ctx,
				"INSERT INTO tower_ranks (account_id, playthrough_id, rank, updated_at) VALUES (?, ?, 1, ?)",
				p.accountID, playthroughID, now); insertErr != nil {
				return mutationReply{}, insertErr
			}
		}
		expiresAt := now + towerChallengeLifetime
		if _, insertErr := tx.ExecContext(ctx,
			`INSERT INTO tower_challenges
			 (id, account_id, playthrough_id, creation_epoch, rank, room, mode, state, request_hash,
			  snapshot, snapshot_sha256, created_at, expires_at, terminal_at, result_json, result_sha256,
			  result_hash, result_key, published_team_id, reserved_charge)
			 VALUES (?, ?, ?, ?, ?, ?, ?, 'open', ?, ?, ?, ?, ?, NULL, NULL, NULL, NULL, NULL, NULL, ?)`,
			challengeID, p.accountID, playthroughID, s.meta.RecoveryEpoch, rank, room, mode,
			requestHash[:], snapshotBytes, digest, now, expiresAt, int64(towerChallengeReserve)); insertErr != nil {
			return mutationReply{}, insertErr
		}
		resp := towerResponseFromSnapshot(playthroughID, snap, digest, "open", s.meta.RecoveryEpoch, now, expiresAt, false)
		body, encErr := encodeReply(resp)
		if encErr != nil {
			return mutationReply{}, encErr
		}
		// writeOnce owns admission: a newDomainWrite must fit
		// both logical budgets (no receipt row is stored; this
		// domain row is the binding).
		return mutationReply{status: http.StatusCreated, body: body, newDomainWrite: true}, nil
	})
	s.writeMutationReply(w, r, reply, writeErr)
}

// --- challenge read ---

func (s *Server) getTowerChallenge(w http.ResponseWriter, r *http.Request, challengeID string) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	if !canonicalUUID(challengeID) {
		s.writeError(w, r, invalidRequest("challenge_id must be a canonical UUID"))
		return
	}
	if !s.acquireDownloadSlot(w, r) {
		return
	}
	defer s.releaseDownloadSlot()
	var row towerChallengeRow
	err := s.db.QueryRowContext(r.Context(),
		"SELECT "+towerChallengeColumns+" FROM tower_challenges WHERE id = ? AND account_id = ?",
		challengeID, p.accountID).Scan(
		&row.id, &row.accountID, &row.playthroughID, &row.creationEpoch, &row.rank, &row.room, &row.mode, &row.state,
		&row.requestHash, &row.snapshot, &row.snapshotSHA256, &row.createdAt, &row.expiresAt, &row.terminalAt,
		&row.resultJSON, &row.resultSHA256, &row.resultHash, &row.resultKey, &row.publishedTeamID)
	if errors.Is(err, sql.ErrNoRows) {
		s.writeError(w, r, notFoundError())
		return
	}
	if err != nil {
		s.log.Error("read tower challenge failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	now := s.now().Unix()
	if row.state == "open" && row.creationEpoch != s.meta.RecoveryEpoch {
		s.writeError(w, r, towerIndeterminateError())
		return
	}
	resp, respErr := towerResponseFromRow(row, now, s.meta.RecoveryEpoch)
	if respErr != nil {
		s.log.Error("read tower challenge decode failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", respErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// --- result ---

type towerResultRequest struct {
	SnapshotSHA256 *string                    `json:"snapshot_sha256"`
	Wins           *int                       `json:"wins"`
	Completed      *bool                      `json:"completed"`
	Publish        *bool                      `json:"publish"`
	Profile        *publicTrainerProfileInput `json:"profile"`
	Team           *towerTeamInput            `json:"team"`
}

type towerResultResponse struct {
	ChallengeID     string  `json:"challenge_id"`
	Wins            int     `json:"wins"`
	OldRank         int     `json:"old_rank"`
	NewRank         int     `json:"new_rank"`
	PublishedTeamID *string `json:"published_team_id"`
	CompletedAt     string  `json:"completed_at"`
}

func towerRankAfterWins(rank, wins int) int {
	switch {
	case wins == 7:
		if rank+1 > 10 {
			return 10
		}
		return rank + 1
	case wins <= 2:
		if rank-1 < 1 {
			return 1
		}
		return rank - 1
	default:
		return rank
	}
}

func (s *Server) submitTowerResult(w http.ResponseWriter, r *http.Request, challengeID string) {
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
	if !canonicalUUID(challengeID) {
		s.writeError(w, r, invalidRequest("challenge_id must be a canonical UUID"))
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
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req towerResultRequest
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.SnapshotSHA256 == nil || req.Wins == nil || req.Completed == nil || req.Publish == nil {
		s.writeError(w, r, invalidRequest("all result fields are required"))
		return
	}
	if !validSHA256Hex(*req.SnapshotSHA256) {
		s.writeError(w, r, invalidRequest("snapshot_sha256 must be lowercase hex"))
		return
	}
	if *req.Wins < 0 || *req.Wins > 7 {
		s.writeError(w, r, invalidRequest("wins must be in 0..7"))
		return
	}
	if !*req.Completed {
		s.writeError(w, r, invalidRequest("only a completed round can be submitted"))
		return
	}
	var validatedTeam towerTeamRecord
	if *req.Publish {
		if req.Profile == nil || req.Team == nil {
			s.writeError(w, r, invalidRequest("a publishing result requires a profile and a team"))
			return
		}
		team, teamErr := validateTowerTeam(req.Team)
		if teamErr != nil {
			s.writeError(w, r, teamErr)
			return
		}
		teamBytes, encErr := json.Marshal(team)
		if encErr != nil {
			s.writeError(w, r, unavailableError())
			return
		}
		if len(teamBytes) > towerTeamMaxBytes {
			s.writeError(w, r, payloadTooLargeError())
			return
		}
		validatedTeam = team
	} else if req.Profile != nil || req.Team != nil {
		s.writeError(w, r, invalidRequest("a non-publishing result carries no profile or team"))
		return
	}
	key := r.Header.Get("Idempotency-Key")
	snapshotSHA := *req.SnapshotSHA256
	wins := *req.Wins
	publish := *req.Publish
	var profileInput publicTrainerProfileInput
	if req.Profile != nil {
		profileInput = *req.Profile
	}
	// Request identity is the exact original body bytes (see
	// challenge creation); the validated team record is still
	// canonically encoded for storage inside the transaction.
	requestHash := sha256.Sum256(rawBody)
	// A result is hash-bound domain identity: the committing
	// request records its exact key and request hash on the
	// challenge row, fn replays that stored result for the
	// same key and bytes (and conflicts on the same key with
	// different bytes), and the pre-reserved terminal growth
	// needs no new discretionary admission -- so this runs as
	// receiptDomainOwned with no newDomainWrite and no
	// receipt row.
	reply, writeErr := s.writeOnce(r.Context(), p, http.MethodPost, r.URL.Path, key, rawBody, receiptDomainOwned, func(tx *sql.Tx) (mutationReply, error) {
		ctx := r.Context()
		now := s.now().Unix()
		ch, found, loadErr := loadTowerChallengeTx(ctx, tx, challengeID)
		if loadErr != nil {
			return mutationReply{}, loadErr
		}
		if !found || ch.accountID != p.accountID {
			return mutationReply{}, notFoundError()
		}
		if ch.state == "completed" {
			if ch.resultKey.Valid && ch.resultKey.String == key && bytes.Equal(ch.resultHash, requestHash[:]) && ch.resultJSON.Valid {
				return mutationReply{status: http.StatusOK, body: append([]byte(ch.resultJSON.String), '\n')}, nil
			}
			if ch.resultKey.Valid && ch.resultKey.String == key {
				return mutationReply{}, conflictError("idempotency_conflict", "idempotency key was used with different request bytes")
			}
			return mutationReply{}, towerClosedError()
		}
		if ch.state != "open" {
			if ch.state == "expired" {
				return mutationReply{}, towerUnknownError()
			}
			return mutationReply{}, towerClosedError()
		}
		if ch.creationEpoch != s.meta.RecoveryEpoch {
			return mutationReply{}, towerIndeterminateError()
		}
		if ch.expiresAt <= now {
			return mutationReply{}, towerUnknownError()
		}
		if snapshotSHA != ch.snapshotSHA256 {
			return mutationReply{}, invalidRequest("snapshot_sha256 does not match the frozen challenge")
		}
		if publish && ch.mode != "ranked" {
			return mutationReply{}, invalidRequest("only a ranked result can publish a team")
		}
		currentRank, hasRank, rankErr := towerRankTx(ctx, tx, p.accountID, ch.playthroughID)
		if rankErr != nil {
			return mutationReply{}, rankErr
		}
		oldRank := currentRank
		newRank := oldRank
		if ch.mode == "ranked" {
			if ch.rank != currentRank {
				return mutationReply{}, conflictError("tower_rank_changed", "challenge rank no longer matches the current rank")
			}
			newRank = towerRankAfterWins(currentRank, wins)
		}
		var publishedTeamID *string
		if publish {
			profile, profileErr := publicTrainerProfileTx(ctx, tx, p.accountID, profileInput)
			if profileErr != nil {
				return mutationReply{}, profileErr
			}
			teamJSON, encErr := json.Marshal(validatedTeam)
			if encErr != nil {
				return mutationReply{}, encErr
			}
			profileJSON, encErr := json.Marshal(profile)
			if encErr != nil {
				return mutationReply{}, encErr
			}
			teamSum := sha256.Sum256(teamJSON)
			teamID := uuid.New().String()
			// One active team per publisher slot; the account cap
			// replaces the oldest own team in the same transaction.
			if _, delErr := tx.ExecContext(ctx,
				"DELETE FROM tower_teams WHERE owner_account_id = ? AND playthrough_id = ? AND rank = ? AND room = ?",
				p.accountID, ch.playthroughID, ch.rank, ch.room); delErr != nil {
				return mutationReply{}, delErr
			}
			var activeTeams int
			if err := tx.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM tower_teams WHERE owner_account_id = ? AND expires_at > ?",
				p.accountID, now).Scan(&activeTeams); err != nil {
				return mutationReply{}, err
			}
			if activeTeams >= towerMaxActiveTeams {
				var oldest string
				oldestErr := tx.QueryRowContext(ctx,
					`SELECT id FROM tower_teams
					 WHERE owner_account_id = ? AND expires_at > ?
					 ORDER BY created_at ASC, rowid ASC LIMIT 1`,
					p.accountID, now).Scan(&oldest)
				if oldestErr != nil {
					return mutationReply{}, oldestErr
				}
				if _, delErr := tx.ExecContext(ctx, "DELETE FROM tower_teams WHERE id = ?", oldest); delErr != nil {
					return mutationReply{}, delErr
				}
			}
			if _, insertErr := tx.ExecContext(ctx,
				`INSERT INTO tower_teams
				 (id, owner_account_id, playthrough_id, rank, room, profile_json, team_json, team_sha256, wins, created_at, expires_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				teamID, p.accountID, ch.playthroughID, ch.rank, ch.room, string(profileJSON), string(teamJSON),
				hex.EncodeToString(teamSum[:]), wins, now, now+towerTeamLifetime); insertErr != nil {
				return mutationReply{}, insertErr
			}
			publishedTeamID = &teamID
		}
		if ch.mode == "ranked" {
			if !hasRank {
				if _, insertErr := tx.ExecContext(ctx,
					"INSERT INTO tower_ranks (account_id, playthrough_id, rank, updated_at) VALUES (?, ?, ?, ?)",
					p.accountID, ch.playthroughID, newRank, now); insertErr != nil {
					return mutationReply{}, insertErr
				}
			} else if _, updateErr := tx.ExecContext(ctx,
				"UPDATE tower_ranks SET rank = ?, updated_at = ? WHERE account_id = ? AND playthrough_id = ?",
				newRank, now, p.accountID, ch.playthroughID); updateErr != nil {
				return mutationReply{}, updateErr
			}
		}
		result := towerResultResponse{
			ChallengeID: ch.id, Wins: wins, OldRank: oldRank, NewRank: newRank,
			PublishedTeamID: publishedTeamID, CompletedAt: formatUnix(now),
		}
		resultBody, encErr := encodeReply(result)
		if encErr != nil {
			return mutationReply{}, encErr
		}
		resultJSON := string(bytes.TrimSpace(resultBody))
		resultSum := sha256.Sum256([]byte(resultJSON))
		var publishedValue sql.NullString
		if publishedTeamID != nil {
			publishedValue = sql.NullString{String: *publishedTeamID, Valid: true}
		}
		if _, updateErr := tx.ExecContext(ctx,
			`UPDATE tower_challenges
			 SET state = 'completed', terminal_at = ?, result_json = ?, result_sha256 = ?,
			     result_hash = ?, result_key = ?, published_team_id = ?
			 WHERE id = ? AND state = 'open'`,
			now, resultJSON, hex.EncodeToString(resultSum[:]), requestHash[:], key, publishedValue, ch.id); updateErr != nil {
			return mutationReply{}, updateErr
		}
		// Terminal growth was pre-reserved at creation: the result
		// and its optional team commit without a new discretionary
		// quota or physical-reserve refusal.
		return mutationReply{status: http.StatusOK, body: resultBody}, nil
	})
	s.writeMutationReply(w, r, reply, writeErr)
}

// --- abandon ---

func (s *Server) abandonTowerChallenge(w http.ResponseWriter, r *http.Request, challengeID string) {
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
	if !canonicalUUID(challengeID) {
		s.writeError(w, r, invalidRequest("challenge_id must be a canonical UUID"))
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
	key := r.Header.Get("Idempotency-Key")
	// Abandon is contracted by challenge identity
	// (receiptResourceIdentity): any abandon -- fresh key,
	// re-spaced bytes, exhausted quota -- observes or records
	// the challenge's single terminal transition and returns
	// the same terminal response. No key/hash is recorded:
	// a challenge closed by maintenance expiry has no closing
	// key at all, which is exactly why the identity cannot be
	// a key binding.
	reply, writeErr := s.writeOnce(r.Context(), p, http.MethodPost, r.URL.Path, key, rawBody, receiptResourceIdentity, func(tx *sql.Tx) (mutationReply, error) {
		ctx := r.Context()
		now := s.now().Unix()
		ch, found, loadErr := loadTowerChallengeTx(ctx, tx, challengeID)
		if loadErr != nil {
			return mutationReply{}, loadErr
		}
		if !found || ch.accountID != p.accountID {
			return mutationReply{}, notFoundError()
		}
		switch ch.state {
		case "completed":
			return mutationReply{}, towerClosedError()
		case "abandoned", "expired":
			// Terminal by an earlier decision (this request, a
			// peer device, or maintenance expiry, which recorded
			// no key at all): the challenge identity is the whole
			// contract, so every abandon retry returns the same
			// terminal response at every capacity level.
			resp, respErr := towerResponseFromRow(ch, now, s.meta.RecoveryEpoch)
			if respErr != nil {
				return mutationReply{}, respErr
			}
			body, encErr := encodeReply(resp)
			if encErr != nil {
				return mutationReply{}, encErr
			}
			return mutationReply{status: http.StatusOK, body: body}, nil
		}
		// Open. Only a current-epoch challenge past its lifetime
		// closes as automatic expiry at the original deadline.
		// An old-epoch indeterminate challenge — however far past
		// that deadline — closes only through this explicit
		// abandon decision at now, so terminal retention runs
		// from the actual decision. Either way the transition
		// itself is the record: later abandons re-derive the
		// same terminal response from the stored state.
		newState := "abandoned"
		terminalAt := now
		if ch.creationEpoch == s.meta.RecoveryEpoch && ch.expiresAt <= now {
			newState = "expired"
			terminalAt = ch.expiresAt
		}
		if _, updateErr := tx.ExecContext(ctx,
			`UPDATE tower_challenges SET state = ?, terminal_at = ?
			 WHERE id = ? AND state = 'open'`,
			newState, terminalAt, ch.id); updateErr != nil {
			return mutationReply{}, updateErr
		}
		ch.state = newState
		ch.terminalAt = sql.NullInt64{Int64: terminalAt, Valid: true}
		resp, respErr := towerResponseFromRow(ch, now, s.meta.RecoveryEpoch)
		if respErr != nil {
			return mutationReply{}, respErr
		}
		body, encErr := encodeReply(resp)
		if encErr != nil {
			return mutationReply{}, encErr
		}
		return mutationReply{status: http.StatusOK, body: body}, nil
	})
	s.writeMutationReply(w, r, reply, writeErr)
}

// runTowerCleanup expires open challenges, prunes frozen
// snapshots thirty days past terminal, deletes retained terminal
// rows after ninety days, and removes expired teams, in bounded
// batches. A pruned terminal challenge keeps its digest and
// outcome summary; reads report the pruned snapshot explicitly.
func (s *Server) runTowerCleanup(ctx context.Context) {
	now := s.now().Unix()
	stmts := []struct {
		sql  string
		args []any
	}{
		{
			`UPDATE tower_challenges SET state = 'expired', terminal_at = expires_at
		 WHERE rowid IN (SELECT rowid FROM tower_challenges WHERE state = 'open' AND expires_at <= ? AND creation_epoch = ? LIMIT 100)`,
			[]any{now, s.meta.RecoveryEpoch},
		},
		{
			`UPDATE tower_challenges SET snapshot = X''
		 WHERE rowid IN (SELECT rowid FROM tower_challenges
			 WHERE state <> 'open' AND terminal_at IS NOT NULL AND terminal_at < ? AND length(snapshot) > 0 LIMIT 100)`,
			[]any{now - towerSnapshotRetention},
		},
		{
			`DELETE FROM tower_challenges WHERE rowid IN
			(SELECT rowid FROM tower_challenges
			 WHERE state <> 'open' AND terminal_at IS NOT NULL AND terminal_at < ? LIMIT 100)`,
			[]any{now - towerChallengeRetention},
		},
		{
			`DELETE FROM tower_teams WHERE rowid IN
			(SELECT rowid FROM tower_teams WHERE expires_at <= ? LIMIT 100)`,
			[]any{now},
		},
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			s.log.Debug("tower cleanup batch failed", slog.String("error", err.Error()))
		}
	}
}
