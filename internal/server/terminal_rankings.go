package server

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"time"
)

// Weekly group standings and the voluntary location preference.
// Standings aggregate one contribution per account, group, and
// record for the week; there is no individual leaderboard. A
// submission freezes its group memberships for that week and
// keeps only the largest value seen per record.

const (
	terminalTrainerTypeCount = 16
	terminalBirthMonthCount  = 12
	terminalSpeciesTopCount  = 20
	terminalRetainedWeeks    = 4
)

// terminalWeekFor returns the week index of t on the same
// Monday-anchored weekly clock the gift rotation uses.
func terminalWeekFor(t time.Time) (int64, bool) {
	utc := t.UTC()
	if utc.Before(giftEpochStart) {
		return 0, false
	}
	return int64(utc.Sub(giftEpochStart) / (7 * 24 * time.Hour)), true
}

func terminalWeekBounds(week int64) (time.Time, time.Time) {
	start := giftEpochStart.Add(time.Duration(week) * 7 * 24 * time.Hour)
	return start, start.Add(7 * 24 * time.Hour)
}

// terminalSupportedRecordIDs returns the supported record
// identifiers in ascending order.
func terminalSupportedRecordIDs() []int {
	ids := make([]int, 0, len(terminalRankedRecords))
	for _, record := range terminalRankedRecords {
		if record.supported {
			ids = append(ids, record.recordID)
		}
	}
	sort.Ints(ids)
	return ids
}

// terminalSelectedRecordIDs picks three distinct supported
// records per week by a deterministic round robin over the
// sorted identifiers, wrapping at the end of the list.
func terminalSelectedWeekRecordIDs(week int64) []int {
	ids := terminalSupportedRecordIDs()
	if len(ids) == 0 {
		return nil
	}
	count := int64(len(ids))
	start := ((week*3)%count + count) % count
	selected := make([]int, 0, 3)
	for i := int64(0); i < 3; i++ {
		selected = append(selected, ids[(start+i)%count])
	}
	return selected
}

type terminalTrainerTypeEntry struct {
	TrainerType int    `json:"trainer_type"`
	Rank        int    `json:"rank"`
	Score       string `json:"score"`
}

type terminalBirthMonthEntry struct {
	BirthMonth int    `json:"birth_month"`
	Rank       int    `json:"rank"`
	Score      string `json:"score"`
}

type terminalSpeciesEntry struct {
	FavoriteSpecies int    `json:"favorite_species"`
	Rank            int    `json:"rank"`
	Score           string `json:"score"`
}

type terminalRecordStandings struct {
	RecordID        int                        `json:"record_id"`
	TrainerTypes    []terminalTrainerTypeEntry `json:"trainer_types"`
	BirthMonths     []terminalBirthMonthEntry  `json:"birth_months"`
	FavoriteSpecies []terminalSpeciesEntry     `json:"favorite_species"`
}

type terminalWeekStandings struct {
	Week    string                    `json:"week"`
	Records []terminalRecordStandings `json:"records"`
}

type terminalRankingsResponse struct {
	Week              string                `json:"week"`
	WeekStart         string                `json:"week_start"`
	WeekEnd           string                `json:"week_end"`
	SelectedRecordIDs []int                 `json:"selected_record_ids"`
	Standings         terminalWeekStandings `json:"standings"`
	PreviousWeek      terminalWeekStandings `json:"previous_week"`
}

type terminalRankingRecordIn struct {
	RecordID *int    `json:"record_id"`
	Value    *string `json:"value"`
}

type terminalRankingSubmitRequest struct {
	Profile         *publicTrainerProfileInput `json:"profile"`
	TrainerType     *int                       `json:"trainer_type"`
	BirthMonth      *int                       `json:"birth_month"`
	FavoriteSpecies *int                       `json:"favorite_species"`
	Records         []*terminalRankingRecordIn `json:"records"`
}

type terminalGeonetRequest struct {
	Country *int `json:"country"`
	Region  *int `json:"region"`
}

type terminalGeonetLocationCount struct {
	Country int    `json:"country"`
	Region  int    `json:"region"`
	Count   string `json:"count"`
}

type terminalGeonetResponse struct {
	Country   int                           `json:"country"`
	Region    int                           `json:"region"`
	Locations []terminalGeonetLocationCount `json:"locations"`
}

// The voluntary location uses the game's country enumeration
// (country zero is unset; the named countries run to 233) and
// the 64-wide region space of the Wi-Fi history record. A region
// requires a country.
func validTerminalGeonetPair(country, region int) bool {
	if country < 0 || country > 233 || region < 0 || region > 63 {
		return false
	}
	if region != 0 && country == 0 {
		return false
	}
	return true
}

func rankingWeekChangedError() *apiError {
	return conflictError("ranking_week_changed", "rankings week has changed")
}

// terminalGroupSums sums one record's values per group over the
// accounts eligible to be displayed. Banned contributors are
// excluded, so a ban changes visible totals retroactively.
func terminalGroupSums(ctx context.Context, db interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}, week int64, recordID int, groupColumn string, universe []int,
) (map[int]int64, error) {
	sums := make(map[int]int64, len(universe))
	for _, id := range universe {
		sums[id] = 0
	}
	rows, err := db.QueryContext(ctx,
		`SELECT r.`+groupColumn+`, COALESCE(SUM(r.value), 0)
		 FROM terminal_rankings r
		 JOIN account_moderation m ON m.account_id = r.account_id AND m.banned_at IS NULL
		 WHERE r.week = ? AND r.record_id = ?
		 GROUP BY r.`+groupColumn, week, recordID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var groupID int
		var total int64
		if scanErr := rows.Scan(&groupID, &total); scanErr != nil {
			return nil, scanErr
		}
		sums[groupID] = total
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return sums, nil
}

type terminalRankedGroup struct {
	id    int
	score int64
}

func terminalOrderGroups(sums map[int]int64, universe []int, top int) []terminalRankedGroup {
	groups := make([]terminalRankedGroup, 0, len(universe))
	for _, id := range universe {
		groups = append(groups, terminalRankedGroup{id: id, score: sums[id]})
	}
	sort.Slice(groups, func(i, j int) bool {
		if groups[i].score != groups[j].score {
			return groups[i].score > groups[j].score
		}
		return groups[i].id < groups[j].id
	})
	if top > 0 && len(groups) > top {
		groups = groups[:top]
	}
	return groups
}

func (s *Server) terminalWeekStandings(ctx context.Context, week int64) (terminalWeekStandings, error) {
	out := terminalWeekStandings{Week: strconv.FormatInt(week, 10), Records: []terminalRecordStandings{}}
	for _, recordID := range terminalSelectedWeekRecordIDs(week) {
		record, err := s.terminalRecordStandings(ctx, week, recordID)
		if err != nil {
			return out, err
		}
		out.Records = append(out.Records, record)
	}
	return out, nil
}

func (s *Server) terminalRecordStandings(ctx context.Context, week int64, recordID int) (terminalRecordStandings, error) {
	out := terminalRecordStandings{RecordID: recordID}
	trainerUniverse := make([]int, 0, terminalTrainerTypeCount)
	for i := 0; i < terminalTrainerTypeCount; i++ {
		trainerUniverse = append(trainerUniverse, i)
	}
	monthUniverse := make([]int, 0, terminalBirthMonthCount)
	for month := 1; month <= terminalBirthMonthCount; month++ {
		monthUniverse = append(monthUniverse, month)
	}
	trainerSums, err := terminalGroupSums(ctx, s.db, week, recordID, "trainer_type", trainerUniverse)
	if err != nil {
		return out, err
	}
	for rank, group := range terminalOrderGroups(trainerSums, trainerUniverse, 0) {
		out.TrainerTypes = append(out.TrainerTypes, terminalTrainerTypeEntry{
			TrainerType: group.id, Rank: rank + 1, Score: strconv.FormatInt(group.score, 10),
		})
	}
	monthSums, err := terminalGroupSums(ctx, s.db, week, recordID, "birth_month", monthUniverse)
	if err != nil {
		return out, err
	}
	for rank, group := range terminalOrderGroups(monthSums, monthUniverse, 0) {
		out.BirthMonths = append(out.BirthMonths, terminalBirthMonthEntry{
			BirthMonth: group.id, Rank: rank + 1, Score: strconv.FormatInt(group.score, 10),
		})
	}
	speciesSums, err := terminalGroupSums(ctx, s.db, week, recordID, "favorite_species", nil)
	if err != nil {
		return out, err
	}
	// Species zero is the egg/no-species sentinel and never
	// stands in the species groups.
	delete(speciesSums, 0)
	speciesUniverse := make([]int, 0, len(speciesSums))
	for id := range speciesSums {
		speciesUniverse = append(speciesUniverse, id)
	}
	for rank, group := range terminalOrderGroups(speciesSums, speciesUniverse, terminalSpeciesTopCount) {
		out.FavoriteSpecies = append(out.FavoriteSpecies, terminalSpeciesEntry{
			FavoriteSpecies: group.id, Rank: rank + 1, Score: strconv.FormatInt(group.score, 10),
		})
	}
	if out.FavoriteSpecies == nil {
		out.FavoriteSpecies = []terminalSpeciesEntry{}
	}
	return out, nil
}

func (s *Server) getTerminalRankings(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	week, hasWeek := terminalWeekFor(s.now())
	if !hasWeek {
		week = 0
	}
	current, err := s.terminalWeekStandings(r.Context(), week)
	if err != nil {
		s.log.Error("read terminal rankings failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	previous, err := s.terminalWeekStandings(r.Context(), week-1)
	if err != nil {
		s.log.Error("read terminal previous rankings failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	start, end := terminalWeekBounds(week)
	s.writeJSON(w, r, http.StatusOK, terminalRankingsResponse{
		Week:              strconv.FormatInt(week, 10),
		WeekStart:         start.Format(time.RFC3339),
		WeekEnd:           end.Format(time.RFC3339),
		SelectedRecordIDs: terminalSelectedWeekRecordIDs(week),
		Standings:         current,
		PreviousWeek:      previous,
	})
}

func (s *Server) submitTerminalRankings(w http.ResponseWriter, r *http.Request, weekText string) {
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
	week, valid := parseDecimalString(weekText)
	if !valid {
		s.writeError(w, r, invalidRequest("week must be a canonical decimal string"))
		return
	}
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req terminalRankingSubmitRequest
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	type validatedRecord struct {
		recordID int
		value    int64
	}
	var records []validatedRecord
	if req.Profile == nil || req.TrainerType == nil || req.BirthMonth == nil ||
		req.FavoriteSpecies == nil || req.Records == nil {
		s.writeError(w, r, invalidRequest("profile, trainer_type, birth_month, favorite_species, and records are required"))
		return
	}
	if _, profileErr := validatePublicTrainerProfileInput(req.Profile); profileErr != nil {
		s.writeError(w, r, profileErr)
		return
	}
	if *req.TrainerType < 0 || *req.TrainerType > 15 {
		s.writeError(w, r, invalidRequest("trainer_type is out of range"))
		return
	}
	if *req.BirthMonth < 1 || *req.BirthMonth > 12 {
		s.writeError(w, r, invalidRequest("birth_month is out of range"))
		return
	}
	if *req.FavoriteSpecies < 0 || *req.FavoriteSpecies > 493 {
		s.writeError(w, r, invalidRequest("favorite_species is out of range"))
		return
	}
	if len(req.Records) != 3 {
		s.writeError(w, r, invalidRequest("exactly three records are required"))
		return
	}
	seen := map[int]bool{}
	for _, recordIn := range req.Records {
		if recordIn == nil || recordIn.RecordID == nil || recordIn.Value == nil {
			s.writeError(w, r, invalidRequest("all record fields are required"))
			return
		}
		value, valueOK := parseDecimalString(*recordIn.Value)
		if !valueOK || value < 0 || value > 4294967295 {
			s.writeError(w, r, invalidRequest("record value must be a canonical decimal uint32"))
			return
		}
		if seen[*recordIn.RecordID] {
			s.writeError(w, r, invalidRequest("records must be distinct"))
			return
		}
		seen[*recordIn.RecordID] = true
		records = append(records, validatedRecord{recordID: *recordIn.RecordID, value: value})
	}
	key := r.Header.Get("Idempotency-Key")
	reply, writeErr := s.writeOnce(r.Context(), p, r.Method, r.URL.Path, key, rawBody, receiptFull, func(tx *sql.Tx) (mutationReply, error) {
		ctx := r.Context()
		profile, profileErr := publicTrainerProfileTx(ctx, tx, p.accountID, *req.Profile)
		if profileErr != nil {
			return mutationReply{}, profileErr
		}
		currentWeek, hasWeek := terminalWeekFor(s.now())
		if !hasWeek || week != currentWeek {
			return mutationReply{}, rankingWeekChangedError()
		}
		selected := terminalSelectedWeekRecordIDs(week)
		selectedSet := map[int]bool{}
		for _, id := range selected {
			selectedSet[id] = true
		}
		for _, record := range records {
			if !selectedSet[record.recordID] {
				return mutationReply{}, invalidRequest("records must be the three records selected for the week")
			}
		}
		var memberships int
		var existingTrainer, existingMonth, existingSpecies int
		err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*), COALESCE(MAX(trainer_type), 0), COALESCE(MAX(birth_month), 0), COALESCE(MAX(favorite_species), 0)
			 FROM terminal_rankings WHERE account_id = ? AND week = ?`,
			p.accountID, week).Scan(&memberships, &existingTrainer, &existingMonth, &existingSpecies)
		if err != nil {
			return mutationReply{}, err
		}
		if memberships > 0 && (existingTrainer != *req.TrainerType || existingMonth != *req.BirthMonth || existingSpecies != *req.FavoriteSpecies) {
			return mutationReply{}, conflictError("ranking_group_changed", "ranking group membership is frozen for the week")
		}
		if memberships == 0 {
			if err := s.checkPhysicalReserveFor(metadataGrowthHeadroom); err != nil {
				return mutationReply{}, err
			}
		}
		profileJSON, encErr := json.Marshal(profile)
		if encErr != nil {
			return mutationReply{}, encErr
		}
		now := s.now().Unix()
		for _, record := range records {
			if _, execErr := tx.ExecContext(ctx,
				`INSERT INTO terminal_rankings
				 (account_id, week, record_id, trainer_type, birth_month, favorite_species, value, profile_json, updated_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
				 ON CONFLICT (account_id, week, record_id) DO UPDATE SET
				   value = MAX(terminal_rankings.value, excluded.value),
				   profile_json = excluded.profile_json,
				   updated_at = excluded.updated_at`,
				p.accountID, week, record.recordID, *req.TrainerType, *req.BirthMonth,
				*req.FavoriteSpecies, record.value, string(profileJSON), now); execErr != nil {
				return mutationReply{}, execErr
			}
		}
		body, encErr := encodeReply(statusResponse{Status: "ok"})
		if encErr != nil {
			return mutationReply{}, encErr
		}
		// writeOnce's receipt pass admits the final ranking
		// growth plus this receipt in one aggregate scan.
		return mutationReply{status: http.StatusOK, body: body}, nil
	})
	s.writeMutationReply(w, r, reply, writeErr)
}

func (s *Server) putTerminalGeonet(w http.ResponseWriter, r *http.Request) {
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
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req terminalGeonetRequest
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Country == nil || req.Region == nil {
		s.writeError(w, r, invalidRequest("country and region are required"))
		return
	}
	if !validTerminalGeonetPair(*req.Country, *req.Region) {
		s.writeError(w, r, invalidRequest("country and region pair is not supported"))
		return
	}
	key := r.Header.Get("Idempotency-Key")
	// Clearing is a pre-funded withdrawal: the location row
	// carried its clear-receipt reserve since opt-in, so the
	// clear (delete row + full receipt) always reduces the
	// logical charge and is admitted under the emergency
	// reserve via receiptReclamation, even at exhausted budgets.
	// The full receipt is retained so a delayed retry of an
	// earlier clear cannot undo a newer location. Setting a
	// location is discretionary growth under receiptFull.
	mode := receiptFull
	if *req.Country == 0 {
		mode = receiptReclamation
	}
	reply, writeErr := s.writeOnce(r.Context(), p, http.MethodPut, r.URL.Path, key, rawBody, mode, func(tx *sql.Tx) (mutationReply, error) {
		ctx := r.Context()
		now := s.now().Unix()
		clearing := *req.Country == 0
		if clearing {
			if _, execErr := tx.ExecContext(ctx,
				"DELETE FROM terminal_geonet WHERE account_id = ?", p.accountID); execErr != nil {
				return mutationReply{}, execErr
			}
		} else {
			var exists int
			if err := tx.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM terminal_geonet WHERE account_id = ?", p.accountID).Scan(&exists); err != nil {
				return mutationReply{}, err
			}
			if exists == 0 {
				if err := s.checkPhysicalReserveFor(metadataGrowthHeadroom); err != nil {
					return mutationReply{}, err
				}
			}
			if _, execErr := tx.ExecContext(ctx,
				`INSERT INTO terminal_geonet (account_id, country, region, updated_at)
				 VALUES (?, ?, ?, ?)
				 ON CONFLICT (account_id) DO UPDATE SET
				   country = excluded.country, region = excluded.region, updated_at = excluded.updated_at`,
				p.accountID, *req.Country, *req.Region, now); execErr != nil {
				return mutationReply{}, execErr
			}
		}
		body, encErr := encodeReply(map[string]any{
			"country": *req.Country,
			"region":  *req.Region,
		})
		if encErr != nil {
			return mutationReply{}, encErr
		}
		// Clearing is admitted by writeOnce's reclamation
		// pass against the pre-funded reserve; setting a
		// location is admitted by its ordinary receipt pass
		// over the final state. No discretionary quota gate
		// may stand between the user and withdrawal.
		return mutationReply{status: http.StatusOK, body: body}, nil
	})
	s.writeMutationReply(w, r, reply, writeErr)
}

func (s *Server) getTerminalGeonet(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	var ownCountry, ownRegion int
	err := s.db.QueryRowContext(r.Context(),
		"SELECT country, region FROM terminal_geonet WHERE account_id = ?", p.accountID).
		Scan(&ownCountry, &ownRegion)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.log.Error("read terminal geonet failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	rows, err := s.db.QueryContext(r.Context(),
		`SELECT g.country, g.region, COUNT(*)
		 FROM terminal_geonet g
		 JOIN account_moderation m ON m.account_id = g.account_id AND m.banned_at IS NULL
		 WHERE g.country <> 0
		 GROUP BY g.country, g.region
		 ORDER BY g.country ASC, g.region ASC`)
	if err != nil {
		s.log.Error("read terminal geonet counts failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	defer func() { _ = rows.Close() }()
	out := terminalGeonetResponse{
		Country:   ownCountry,
		Region:    ownRegion,
		Locations: []terminalGeonetLocationCount{},
	}
	for rows.Next() {
		var entry terminalGeonetLocationCount
		var count int64
		if scanErr := rows.Scan(&entry.Country, &entry.Region, &count); scanErr != nil {
			s.log.Error("read terminal geonet counts scan failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", scanErr.Error()))
			s.writeError(w, r, unavailableError())
			return
		}
		entry.Count = strconv.FormatInt(count, 10)
		out.Locations = append(out.Locations, entry)
	}
	if err := rows.Err(); err != nil {
		s.log.Error("read terminal geonet counts failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	s.writeJSON(w, r, http.StatusOK, out)
}
