package server

import (
	"database/sql"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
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
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		s.writeError(w, r, invalidRequest("query is malformed"))
		return
	}
	competitionRuleset, rulesetErr := parseCompetitionRuleset(values)
	if rulesetErr != nil {
		s.writeError(w, r, rulesetErr)
		return
	}
	ctx := r.Context()
	now := s.now().Unix()
	// One coherent statement anchored on the playthrough: rank
	// for the requested pool and the single outstanding
	// challenge across all pools are read from the same
	// snapshot, so a concurrent result committing between
	// statements can never yield a rank/challenge pair that
	// never existed. Discovery uses the same effective-state
	// rule as admission and reads: a current-epoch open
	// challenge counts only before expiry, while an old-epoch
	// open challenge stays current (indeterminate) regardless
	// of expiry, so its owner can always discover the ID that
	// explicit abandon closes. An absent rank defaults to 1;
	// an absent playthrough is the only no-row outcome.
	var rank int
	var current sql.NullString
	var currentRuleset sql.NullString
	err = s.db.QueryRowContext(ctx,
		`SELECT COALESCE(r.rank, 1), c.id, c.competition_ruleset
		 FROM playthroughs p
		 LEFT JOIN tower_ranks r
		   ON r.account_id = p.account_id AND r.playthrough_id = p.playthrough_id
		  AND r.competition_ruleset = ?
		 LEFT JOIN (
		   SELECT id, competition_ruleset FROM tower_challenges
		   WHERE account_id = ? AND playthrough_id = ? AND state = 'open'
		     AND (creation_epoch <> ? OR expires_at > ?)
		   ORDER BY created_at DESC LIMIT 1
		 ) c ON c.id IS NOT NULL
		 WHERE p.account_id = ? AND p.playthrough_id = ?`,
		competitionRuleset, p.accountID, playthroughID, s.meta.RecoveryEpoch, now,
		p.accountID, playthroughID).Scan(&rank, &current, &currentRuleset)
	if errors.Is(err, sql.ErrNoRows) {
		s.writeError(w, r, notFoundError())
		return
	}
	if err != nil {
		s.log.Error("read tower state failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if current.Valid != currentRuleset.Valid {
		s.log.Error("read tower state failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", "challenge id and ruleset disagree"))
		s.writeError(w, r, unavailableError())
		return
	}
	resp := towerStateResponse{PlaythroughID: playthroughID, CompetitionRuleset: competitionRuleset, Rank: rank}
	if current.Valid {
		value := current.String
		resp.CurrentChallengeID = &value
		ruleValue := currentRuleset.String
		resp.CurrentChallengeRuleset = &ruleValue
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// --- rooms and leaders ---

func (s *Server) towerRankQuery(w http.ResponseWriter, r *http.Request, values url.Values) (int, bool) {
	raw := values.Get("rank")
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
	Rank               int                `json:"rank"`
	CompetitionRuleset string             `json:"competition_ruleset"`
	Rooms              []towerRoomSummary `json:"rooms"`
}

func (s *Server) listTowerRooms(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		s.writeError(w, r, invalidRequest("query is malformed"))
		return
	}
	rank, ok := s.towerRankQuery(w, r, values)
	if !ok {
		return
	}
	competitionRuleset, rulesetErr := parseCompetitionRuleset(values)
	if rulesetErr != nil {
		s.writeError(w, r, rulesetErr)
		return
	}
	supported, supportedErr := parseCapabilityQuery(values)
	if supportedErr != nil {
		s.writeError(w, r, supportedErr)
		return
	}
	supportedJSON, jsonErr := json.Marshal(supported)
	if jsonErr != nil {
		s.writeError(w, r, unavailableError())
		return
	}
	now := s.now().Unix()
	rows, err := s.db.QueryContext(r.Context(),
		`SELECT t.room, COUNT(*) FROM tower_teams t
		 JOIN account_moderation m ON m.account_id = t.owner_account_id AND m.banned_at IS NULL
		 WHERE t.competition_ruleset = ? AND t.rank = ? AND t.expires_at > ?
		 AND NOT EXISTS (SELECT 1 FROM json_each(t.required_capabilities_json) AS req
		    WHERE NOT EXISTS (SELECT 1 FROM json_each(?) AS have WHERE have.value = req.value COLLATE BINARY))
		 GROUP BY t.room`,
		competitionRuleset, rank, now, string(supportedJSON))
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
	resp := towerRoomsResponse{Rank: rank, CompetitionRuleset: competitionRuleset, Rooms: make([]towerRoomSummary, 0, 50)}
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
	Species []qualifiedRef       `json:"species"`
}

type towerLeadersResponse struct {
	Rank               int                `json:"rank"`
	CompetitionRuleset string             `json:"competition_ruleset"`
	Leaders            []towerLeaderEntry `json:"leaders"`
}

func (s *Server) listTowerLeaders(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		s.writeError(w, r, invalidRequest("query is malformed"))
		return
	}
	rank, ok := s.towerRankQuery(w, r, values)
	if !ok {
		return
	}
	competitionRuleset, rulesetErr := parseCompetitionRuleset(values)
	if rulesetErr != nil {
		s.writeError(w, r, rulesetErr)
		return
	}
	supported, supportedErr := parseCapabilityQuery(values)
	if supportedErr != nil {
		s.writeError(w, r, supportedErr)
		return
	}
	supportedJSON, jsonErr := json.Marshal(supported)
	if jsonErr != nil {
		s.writeError(w, r, unavailableError())
		return
	}
	now := s.now().Unix()
	// One earliest eligible winner per room, selected in SQL and
	// bounded at 30 rows: losing candidates are never scanned,
	// and the result set is fully consumed and closed before
	// the response is written.
	rows, err := s.db.QueryContext(r.Context(),
		`SELECT room, id, wins, profile_json, team_json, team_sha256, required_capabilities_json FROM (
			SELECT t.room, t.id, t.wins, t.profile_json, t.team_json, t.team_sha256, t.required_capabilities_json,
				ROW_NUMBER() OVER (PARTITION BY t.room ORDER BY t.created_at ASC, t.id ASC) AS rn
			 FROM tower_teams t
			 JOIN account_moderation m ON m.account_id = t.owner_account_id AND m.banned_at IS NULL
			 WHERE t.competition_ruleset = ? AND t.rank = ? AND t.wins = 7 AND t.expires_at > ?
			 AND NOT EXISTS (SELECT 1 FROM json_each(t.required_capabilities_json) AS req
			    WHERE NOT EXISTS (SELECT 1 FROM json_each(?) AS have WHERE have.value = req.value COLLATE BINARY)))
		 WHERE rn = 1 ORDER BY room ASC LIMIT 30`,
		competitionRuleset, rank, now, string(supportedJSON))
	if err != nil {
		s.log.Error("list tower leaders failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	type leaderRow struct {
		room, wins   int
		teamID       string
		profileJSON  string
		teamJSON     string
		teamSHA      string
		requiredJSON string
	}
	leaderRows, scanErr, rowErr := collectRows(rows, func(scanRows *sql.Rows) (leaderRow, error) {
		var row leaderRow
		if err := scanRows.Scan(&row.room, &row.teamID, &row.wins, &row.profileJSON, &row.teamJSON, &row.teamSHA, &row.requiredJSON); err != nil {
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
	resp := towerLeadersResponse{Rank: rank, CompetitionRuleset: competitionRuleset, Leaders: []towerLeaderEntry{}}
	for _, row := range leaderRows {
		var profile publicTrainerProfile
		if profileErr := json.Unmarshal([]byte(row.profileJSON), &profile, json.RejectUnknownMembers(true)); profileErr != nil {
			s.log.Error("list tower leaders profile decode failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", profileErr.Error()))
			s.writeError(w, r, unavailableError())
			return
		}
		team, teamErr := decodeStoredTowerTeam(row.teamJSON, row.teamSHA, row.requiredJSON, supported)
		if teamErr != nil {
			s.log.Error("list tower leaders team decode failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", teamErr.Error()))
			s.writeError(w, r, unavailableError())
			return
		}
		species := make([]qualifiedRef, 0, len(team.Mons))
		for _, mon := range team.Mons {
			species = append(species, mon.Species)
		}
		resp.Leaders = append(resp.Leaders, towerLeaderEntry{
			Room: row.room, Rank: rank, Wins: row.wins, TeamID: row.teamID, Profile: profile, Species: species,
		})
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}
