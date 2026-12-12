package server

import (
	"database/sql"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
)

type gtsSearchResponse struct {
	Listings   []gtsPublicListingWire `json:"listings"`
	NextCursor *string                `json:"next_cursor,omitempty"`
}

func encodeGTSCursor(listingID string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(listingID))
}

func decodeGTSCursor(cursor string) (string, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil || !canonicalUUID(string(raw)) {
		return "", false
	}
	return string(raw), true
}

func (s *Server) searchGTSListings(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	values := r.URL.Query()
	allowed := map[string]bool{
		"species": true, "gender": true, "min_level": true, "max_level": true,
		"country": true, "region": true, "wanted_species": true, "cursor": true, "limit": true,
	}
	for key := range values {
		if !allowed[key] {
			s.writeError(w, r, invalidRequest("unknown search parameter"))
			return
		}
	}
	intParam := func(name string, min, max int64, required bool) (int64, bool, *apiError) {
		if _, present := values[name]; !present {
			if required {
				return 0, false, invalidRequest(name + " is required")
			}
			return 0, false, nil
		}
		parsed, valid := parseDecimalString(values.Get(name))
		if !valid || parsed < min || parsed > max {
			return 0, true, invalidRequest(name + " is out of range")
		}
		return parsed, true, nil
	}
	species, _, speciesErr := intParam("species", 1, 493, true)
	if speciesErr != nil {
		s.writeError(w, r, speciesErr)
		return
	}
	gender := "any"
	if _, present := values["gender"]; present {
		gender = values.Get("gender")
		if !gtsWantedGenders[gender] {
			s.writeError(w, r, invalidRequest("gender is not supported"))
			return
		}
	}
	var minLevel, maxLevel int64 = 1, 100
	if parsed, present, paramErr := intParam("min_level", 1, 100, false); paramErr != nil {
		s.writeError(w, r, paramErr)
		return
	} else if present {
		minLevel = parsed
	}
	if parsed, present, paramErr := intParam("max_level", 1, 100, false); paramErr != nil {
		s.writeError(w, r, paramErr)
		return
	} else if present {
		maxLevel = parsed
	}
	if minLevel > maxLevel {
		s.writeError(w, r, invalidRequest("level range is impossible"))
		return
	}
	country, hasCountry, paramErr := intParam("country", 0, 255, false)
	if paramErr != nil {
		s.writeError(w, r, paramErr)
		return
	}
	region, hasRegion, paramErr := intParam("region", 0, 255, false)
	if paramErr != nil {
		s.writeError(w, r, paramErr)
		return
	}
	wantedSpecies, hasWanted, paramErr := intParam("wanted_species", 1, 493, false)
	if paramErr != nil {
		s.writeError(w, r, paramErr)
		return
	}
	limit := int64(10)
	if _, present := values["limit"]; present {
		parsed, parsedOK := parseDecimalString(values.Get("limit"))
		if !parsedOK || parsed < 1 || parsed > 20 {
			s.writeError(w, r, invalidRequest("limit must be between 1 and 20"))
			return
		}
		limit = parsed
	}
	cursor := ""
	if _, present := values["cursor"]; present {
		decoded, decodedOK := decodeGTSCursor(values.Get("cursor"))
		if !decodedOK {
			s.writeError(w, r, invalidRequest("cursor is malformed"))
			return
		}
		cursor = decoded
	}
	query := `SELECT ` + gtsPublicListingColumns + ` FROM gts_listings l
		JOIN account_moderation m ON m.account_id = l.owner_account_id
		WHERE l.state = 'open' AND l.creation_epoch = ? AND m.banned_at IS NULL
		AND l.offered_species = ? AND l.offered_level >= ? AND l.offered_level <= ?
		AND (? = 'any' OR l.offered_gender = ?)
		AND (? = 0 OR l.country = ?) AND (? = 0 OR l.region = ?)
		AND (? = 0 OR l.wanted_species = ?)
		AND (? = '' OR l.id > ?)
		ORDER BY l.id ASC LIMIT ?`
	// The boolean flags travel as arguments so absent filters stay
	// structural rather than string-built.
	countryFlag, regionFlag, wantedArg := int64(0), int64(0), int64(0)
	if hasCountry {
		countryFlag = 1
	}
	if hasRegion {
		regionFlag = 1
	}
	if hasWanted {
		wantedArg = wantedSpecies
	}
	rows, err := s.db.QueryContext(r.Context(), query,
		s.meta.RecoveryEpoch, species, minLevel, maxLevel, gender, gender,
		countryFlag, country, regionFlag, region, wantedArg, wantedArg,
		cursor, cursor, limit+1)
	if err != nil {
		s.log.Error("search exchanges failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	var listings []gtsListingRow
	for rows.Next() {
		listing, scanErr := scanGTSListingPublic(rows)
		if scanErr != nil {
			_ = rows.Close()
			s.log.Error("search exchanges scan failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", scanErr.Error()))
			s.writeError(w, r, unavailableError())
			return
		}
		listings = append(listings, listing)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		s.log.Error("search exchanges failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	_ = rows.Close()
	out := gtsSearchResponse{Listings: []gtsPublicListingWire{}}
	for _, listing := range listings {
		if int64(len(out.Listings)) >= limit {
			break
		}
		pub, pubErr := s.gtsPublicListing(listing)
		if pubErr != nil {
			s.log.Error("search exchanges projection failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", pubErr.Error()))
			s.writeError(w, r, unavailableError())
			return
		}
		out.Listings = append(out.Listings, pub)
	}
	if int64(len(listings)) > limit && len(out.Listings) > 0 {
		cursorText := encodeGTSCursor(out.Listings[len(out.Listings)-1].ListingID)
		out.NextCursor = &cursorText
	}
	s.writeJSON(w, r, http.StatusOK, out)
}

func (s *Server) readGTSListing(w http.ResponseWriter, r *http.Request, listingID string) {
	if !canonicalUUID(listingID) {
		s.writeError(w, r, notFoundError())
		return
	}
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	var listing gtsListingRow
	row := s.db.QueryRowContext(r.Context(),
		`SELECT `+gtsPublicListingColumns+` FROM gts_listings l
		 JOIN account_moderation m ON m.account_id = l.owner_account_id
		 WHERE l.id = ? AND l.state = 'open' AND l.creation_epoch = ? AND m.banned_at IS NULL`,
		listingID, s.meta.RecoveryEpoch)
	listing, err := scanGTSListingPublic(row)
	if errors.Is(err, sql.ErrNoRows) {
		s.writeError(w, r, notFoundError())
		return
	}
	if err != nil {
		s.log.Error("read exchange listing failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	pub, pubErr := s.gtsPublicListing(listing)
	if pubErr != nil {
		s.log.Error("read exchange listing projection failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", pubErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	s.writeJSON(w, r, http.StatusOK, pub)
}
