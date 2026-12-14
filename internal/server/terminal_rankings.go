package server

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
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
	terminalSpeciesTopCount = 20
	terminalRetainedWeeks   = 4
)

// Cached read-only universes shared by every rankings request;
// callers must not mutate them.
var terminalCachedSupportedRecordIDs = terminalComputeSupportedRecordIDs()

var terminalTrainerTypeUniverse = []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}

var terminalBirthMonthUniverse = []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}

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

// terminalComputeSupportedRecordIDs returns the supported record
// identifiers in ascending order.
func terminalComputeSupportedRecordIDs() []int {
	ids := make([]int, 0, len(terminalRankedGameStats))
	for index, gameStat := range terminalRankedGameStats {
		if gameStat >= 0 {
			ids = append(ids, index+1)
		}
	}
	return ids
}

// terminalSupportedRecordIDs returns the cached supported record
// identifiers in ascending order.
func terminalSupportedRecordIDs() []int {
	return terminalCachedSupportedRecordIDs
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
	FavoriteSpecies qualifiedRef `json:"favorite_species"`
	Rank            int          `json:"rank"`
	Score           string       `json:"score"`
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
	CompetitionRuleset string                `json:"competition_ruleset"`
	Week               string                `json:"week"`
	WeekStart          string                `json:"week_start"`
	WeekEnd            string                `json:"week_end"`
	SelectedRecordIDs  []int                 `json:"selected_record_ids"`
	Standings          terminalWeekStandings `json:"standings"`
	PreviousWeek       terminalWeekStandings `json:"previous_week"`
}

type terminalRankingRecordIn struct {
	RecordID *int    `json:"record_id"`
	Value    *string `json:"value"`
}

type terminalRankingSubmitRequest struct {
	Profile            *publicTrainerProfileInput `json:"profile"`
	TrainerType        *int                       `json:"trainer_type"`
	BirthMonth         *int                       `json:"birth_month"`
	CompetitionRuleset *string                    `json:"competition_ruleset"`
	FavoriteSpecies    *qualifiedRefInput         `json:"favorite_species"`
	Records            []*terminalRankingRecordIn `json:"records"`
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

// terminalGroupSumsTx sums one grouped dimension for one
// record within one competition pool over the accounts
// eligible to be displayed. Banned contributors are excluded,
// so a ban changes visible totals retroactively. The trainer
// and month dimensions are closed universes: callers zero-fill
// them from those universes. The species dimension is open
// (arbitrary qualified namespaces), so its bounded top-N
// selection is done in SQL (see terminalRecordStandings)
// instead of accumulating every observed species in Go.
func terminalGroupSumsTx(ctx context.Context, tx *sql.Tx, week int64, recordID int, competitionRuleset, groupColumn string) (map[int]int64, error) {
	sums := map[int]int64{}
	rows, err := tx.QueryContext(ctx,
		`SELECT r.`+groupColumn+`, COALESCE(SUM(r.value), 0)
		 FROM terminal_rankings r
		 JOIN account_moderation m ON m.account_id = r.account_id AND m.banned_at IS NULL
		 WHERE r.week = ? AND r.record_id = ? AND r.competition_ruleset = ?
		 GROUP BY r.`+groupColumn, week, recordID, competitionRuleset)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int
		var total int64
		if err := rows.Scan(&id, &total); err != nil {
			return nil, err
		}
		sums[id] = total
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return sums, nil
}

// terminalSpeciesSumsTx returns only the bounded top species
// groups for one record and pool, excluding the gen4:0
// sentinel, ordered by descending total with ties by
// ascending canonical key (binary collation). SQLite owns
// the aggregation and selection, so Go memory stays bounded
// by the returned rows regardless of how many distinct
// qualified species the pool holds.
func terminalSpeciesSumsTx(ctx context.Context, tx *sql.Tx, week int64, recordID int, competitionRuleset string) ([]terminalRankedGroup, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT r.favorite_species, COALESCE(SUM(r.value), 0)
		 FROM terminal_rankings r
		 JOIN account_moderation m ON m.account_id = r.account_id AND m.banned_at IS NULL
		 WHERE r.week = ? AND r.record_id = ? AND r.competition_ruleset = ?
		   AND r.favorite_species <> 'gen4:0'
		 GROUP BY r.favorite_species
		 ORDER BY SUM(r.value) DESC, r.favorite_species COLLATE BINARY ASC
		 LIMIT ?`, week, recordID, competitionRuleset, terminalSpeciesTopCount)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	groups := []terminalRankedGroup{}
	for rows.Next() {
		var key string
		var total int64
		if err := rows.Scan(&key, &total); err != nil {
			return nil, err
		}
		groups = append(groups, terminalRankedGroup{speciesKey: key, score: total})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return groups, nil
}

type terminalRankedGroup struct {
	id         int
	speciesKey string
	score      int64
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

func (s *Server) terminalWeekStandings(ctx context.Context, week int64, competitionRuleset string, selectedRecordIDs []int) (terminalWeekStandings, error) {
	out := terminalWeekStandings{Week: strconv.FormatInt(week, 10), Records: []terminalRecordStandings{}}
	for _, recordID := range selectedRecordIDs {
		record, err := s.terminalRecordStandings(ctx, week, recordID, competitionRuleset)
		if err != nil {
			return out, err
		}
		out.Records = append(out.Records, record)
	}
	return out, nil
}

func (s *Server) terminalRecordStandings(ctx context.Context, week int64, recordID int, competitionRuleset string) (terminalRecordStandings, error) {
	out := terminalRecordStandings{RecordID: recordID}
	trainerUniverse := terminalTrainerTypeUniverse
	monthUniverse := terminalBirthMonthUniverse
	// All three projections read in one read transaction, so
	// they describe one snapshot. Trainer and month sums are
	// zero-filled from their fixed universes by
	// terminalOrderGroups; the species top-20 is selected in
	// SQL at the database owner.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()
	trainerSums, err := terminalGroupSumsTx(ctx, tx, week, recordID, competitionRuleset, "trainer_type")
	if err != nil {
		return out, err
	}
	monthSums, err := terminalGroupSumsTx(ctx, tx, week, recordID, competitionRuleset, "birth_month")
	if err != nil {
		return out, err
	}
	ordered, err := terminalSpeciesSumsTx(ctx, tx, week, recordID, competitionRuleset)
	if err != nil {
		return out, err
	}
	for rank, group := range terminalOrderGroups(trainerSums, trainerUniverse, 0) {
		out.TrainerTypes = append(out.TrainerTypes, terminalTrainerTypeEntry{
			TrainerType: group.id, Rank: rank + 1, Score: strconv.FormatInt(group.score, 10),
		})
	}
	for rank, group := range terminalOrderGroups(monthSums, monthUniverse, 0) {
		out.BirthMonths = append(out.BirthMonths, terminalBirthMonthEntry{
			BirthMonth: group.id, Rank: rank + 1, Score: strconv.FormatInt(group.score, 10),
		})
	}
	// Species groups arrive already bounded and ordered by
	// descending score, ties by ascending canonical key, so
	// the same token in two namespaces never conflates.
	for rank, group := range ordered {
		ref, refErr := parseQualifiedRefKey(group.speciesKey, 0, terminalSpeciesMax, true)
		if refErr != nil {
			return out, fmt.Errorf("stored ranking species is invalid: %v", refErr)
		}
		out.FavoriteSpecies = append(out.FavoriteSpecies, terminalSpeciesEntry{
			FavoriteSpecies: ref, Rank: rank + 1, Score: strconv.FormatInt(group.score, 10),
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
	week, hasWeek := terminalWeekFor(s.now())
	if !hasWeek {
		week = 0
	}
	selectedRecordIDs := terminalSelectedWeekRecordIDs(week)
	current, err := s.terminalWeekStandings(r.Context(), week, competitionRuleset, selectedRecordIDs)
	if err != nil {
		s.log.Error("read terminal rankings failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	previous, err := s.terminalWeekStandings(r.Context(), week-1, competitionRuleset, terminalSelectedWeekRecordIDs(week-1))
	if err != nil {
		s.log.Error("read terminal previous rankings failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	start, end := terminalWeekBounds(week)
	s.writeJSON(w, r, http.StatusOK, terminalRankingsResponse{
		CompetitionRuleset: competitionRuleset,
		Week:               strconv.FormatInt(week, 10),
		WeekStart:          start.Format(time.RFC3339),
		WeekEnd:            end.Format(time.RFC3339),
		SelectedRecordIDs:  selectedRecordIDs,
		Standings:          current,
		PreviousWeek:       previous,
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
		req.CompetitionRuleset == nil || req.FavoriteSpecies == nil || req.Records == nil {
		s.writeError(w, r, invalidRequest("profile, trainer_type, birth_month, competition_ruleset, favorite_species, and records are required"))
		return
	}
	if !validOnlineIdentifier(*req.CompetitionRuleset) {
		s.writeError(w, r, invalidRequest("competition_ruleset is invalid"))
		return
	}
	competitionRuleset := *req.CompetitionRuleset
	favoriteSpecies, favoriteErr := validateQualifiedRef(req.FavoriteSpecies, 0, terminalSpeciesMax, true)
	if favoriteErr != nil {
		s.writeError(w, r, favoriteErr)
		return
	}
	favoriteSpeciesKey := favoriteSpecies.key()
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
		var existingTrainer, existingMonth int
		var existingSpecies string
		err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*), COALESCE(MAX(trainer_type), 0), COALESCE(MAX(birth_month), 0), COALESCE(MAX(favorite_species), '')
			 FROM terminal_rankings WHERE account_id = ? AND week = ? AND competition_ruleset = ?`,
			p.accountID, week, competitionRuleset).Scan(&memberships, &existingTrainer, &existingMonth, &existingSpecies)
		if err != nil {
			return mutationReply{}, err
		}
		if memberships > 0 && (existingTrainer != *req.TrainerType || existingMonth != *req.BirthMonth || existingSpecies != favoriteSpeciesKey) {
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
				 (account_id, week, competition_ruleset, record_id, trainer_type, birth_month, favorite_species, value, profile_json, updated_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				 ON CONFLICT (account_id, week, competition_ruleset, record_id) DO UPDATE SET
				   value = MAX(terminal_rankings.value, excluded.value),
				   profile_json = excluded.profile_json,
				   updated_at = excluded.updated_at`,
				p.accountID, week, competitionRuleset, record.recordID, *req.TrainerType, *req.BirthMonth,
				favoriteSpeciesKey, record.value, string(profileJSON), now); execErr != nil {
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
	// Clearing is a withdrawal: the location row is one item
	// and its clear receipt is one item, so the clear (delete
	// row + full receipt) never increases the item count and
	// is admitted under the emergency reserve via
	// receiptReclamation, even at exhausted budgets.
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
		// pass (the deleted row offsets the receipt item); setting a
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
	entries, scanErr, rowErr := collectRows(rows, func(scanRows *sql.Rows) (terminalGeonetLocationCount, error) {
		var entry terminalGeonetLocationCount
		var count int64
		if err := scanRows.Scan(&entry.Country, &entry.Region, &count); err != nil {
			return terminalGeonetLocationCount{}, err
		}
		entry.Count = strconv.FormatInt(count, 10)
		return entry, nil
	})
	if scanErr != nil {
		s.log.Error("read terminal geonet counts scan failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", scanErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if rowErr != nil {
		s.log.Error("read terminal geonet counts failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", rowErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	out := terminalGeonetResponse{
		Country:   ownCountry,
		Region:    ownRegion,
		Locations: []terminalGeonetLocationCount{},
	}
	out.Locations = append(out.Locations, entries...)
	s.writeJSON(w, r, http.StatusOK, out)
}
