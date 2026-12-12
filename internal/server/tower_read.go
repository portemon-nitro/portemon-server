package server

import (
	"database/sql"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
)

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
	summaries, scanErr, rowErr := collectRows(rows, func(scanRows *sql.Rows) (towerRoomSummary, error) {
		var room, count int
		if err := scanRows.Scan(&room, &count); err != nil {
			return towerRoomSummary{}, err
		}
		return towerRoomSummary{Room: room, TeamCount: count}, nil
	})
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
	counts := map[int]int{}
	for _, summary := range summaries {
		counts[summary.Room] = summary.TeamCount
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
	leaderRows, scanErr, rowErr := collectRows(rows, func(scanRows *sql.Rows) (leaderRow, error) {
		var row leaderRow
		if err := scanRows.Scan(&row.room, &row.teamID, &row.wins, &row.profileJSON, &row.teamJSON); err != nil {
			return leaderRow{}, err
		}
		return row, nil
	})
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
