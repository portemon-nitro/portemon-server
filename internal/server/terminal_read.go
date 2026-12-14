package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

func terminalResponseCounts(pub terminalPublicationRow) (string, string) {
	return strconv.FormatInt(pub.views, 10), strconv.FormatInt(pub.saves, 10)
}

func terminalBoxResponseFromRow(pub terminalPublicationRow) (terminalBoxResponse, error) {
	var payload terminalBoxPayload
	if err := json.Unmarshal(pub.payload, &payload, json.RejectUnknownMembers(true)); err != nil {
		return terminalBoxResponse{}, err
	}
	views, saved := terminalResponseCounts(pub)
	return terminalBoxResponse{
		terminalBoxPayload: payload,
		PublicationID:      pub.id,
		Views:              views,
		Saved:              saved,
		CreatedAt:          formatUnix(pub.createdAt),
		ExpiresAt:          formatUnix(pub.expiresAt),
	}, nil
}

func terminalDressUpResponseFromRow(pub terminalPublicationRow) (terminalDressUpResponse, error) {
	var payload terminalDressUpPayload
	if err := json.Unmarshal(pub.payload, &payload, json.RejectUnknownMembers(true)); err != nil {
		return terminalDressUpResponse{}, err
	}
	views, saved := terminalResponseCounts(pub)
	return terminalDressUpResponse{
		terminalDressUpPayload: payload,
		PublicationID:          pub.id,
		Views:                  views,
		Saved:                  saved,
		CreatedAt:              formatUnix(pub.createdAt),
		ExpiresAt:              formatUnix(pub.expiresAt),
	}, nil
}

func terminalVideoResponseFromRow(pub terminalPublicationRow) (terminalVideoResponse, error) {
	var payload terminalVideoPayload
	if err := json.Unmarshal(pub.payload, &payload, json.RejectUnknownMembers(true)); err != nil {
		return terminalVideoResponse{}, err
	}
	views, saved := terminalResponseCounts(pub)
	return terminalVideoResponse{
		terminalVideoPayload: payload,
		PublicationID:        pub.id,
		VideoNumber:          pub.videoNumber.String,
		Views:                views,
		Saved:                saved,
		CreatedAt:            formatUnix(pub.createdAt),
		ExpiresAt:            formatUnix(pub.expiresAt),
	}, nil
}

// --- public reads ---

type terminalHeader struct {
	PublicationID          string               `json:"publication_id"`
	Kind                   string               `json:"kind"`
	Schema                 string               `json:"schema"`
	Profile                publicTrainerProfile `json:"profile"`
	VideoNumber            *string              `json:"video_number,omitempty"`
	BoxName                *string              `json:"box_name,omitempty"`
	Category               *int                 `json:"category,omitempty"`
	Wallpaper              *qualifiedRef        `json:"wallpaper,omitempty"`
	Species                []qualifiedRef       `json:"species,omitempty"`
	Backdrop               *qualifiedRef        `json:"backdrop,omitempty"`
	Facility               *string              `json:"facility,omitempty"`
	RequiredCapabilities   []string             `json:"required_capabilities"`
	SimulationCapabilities capabilityList       `json:"simulation_capabilities,omitzero"`
	Engine                 *engineRef           `json:"engine,omitempty"`
	Ruleset                *string              `json:"ruleset,omitempty"`
	Views                  string               `json:"views"`
	Saved                  string               `json:"saved"`
	CreatedAt              string               `json:"created_at"`
}

type terminalListResponse struct {
	Entries   []terminalHeader `json:"entries"`
	NextAfter *string          `json:"next_after"`
}

// terminalSchemaForKind returns the payload schema label a
// header for the kind carries.
func terminalSchemaForKind(kind string) string {
	switch kind {
	case terminalKindBox:
		return terminalBoxSchema
	case terminalKindDressUp:
		return terminalDressUpSchema
	case terminalKindVideo:
		return terminalReplaySchema
	default:
		return ""
	}
}

func terminalHeaderFromRow(pub terminalPublicationRow, species []qualifiedRef) (terminalHeader, error) {
	profile, err := pub.profile()
	if err != nil {
		return terminalHeader{}, err
	}
	compat, err := decodeTerminalCompatibility(pub.compatibilityJSON, pub.kind)
	if err != nil {
		return terminalHeader{}, err
	}
	header := terminalHeader{
		PublicationID:          pub.id,
		Kind:                   pub.kind,
		Schema:                 terminalSchemaForKind(pub.kind),
		Profile:                profile,
		RequiredCapabilities:   compat.RequiredCapabilities,
		SimulationCapabilities: compat.SimulationCapabilities,
		Engine:                 compat.Engine,
		Ruleset:                compat.Ruleset,
		Views:                  strconv.FormatInt(pub.views, 10),
		Saved:                  strconv.FormatInt(pub.saves, 10),
		CreatedAt:              formatUnix(pub.createdAt),
	}
	if pub.videoNumber.Valid {
		value := pub.videoNumber.String
		header.VideoNumber = &value
	}
	if pub.boxName.Valid {
		value := pub.boxName.String
		header.BoxName = &value
	}
	if pub.category.Valid {
		value := int(pub.category.Int64)
		header.Category = &value
	}
	// Visible qualified keys must be covered by the stored
	// requirement set (base references are implicit). A
	// mismatch is corrupt stored state, reported as a plain
	// failure so callers surface unavailable, never a client
	// error and never a header built from an under-declared
	// projection.
	requireVisible := func(ref qualifiedRef) error {
		if err := requireRefCapability(ref, compat.RequiredCapabilities); err != nil {
			return fmt.Errorf("stored terminal projection is invalid: %v", err)
		}
		return nil
	}
	if pub.wallpaper.Valid {
		ref, parseErr := parseTerminalWallpaperKey(pub.wallpaper.String)
		if parseErr != nil {
			return terminalHeader{}, fmt.Errorf("stored terminal projection is invalid: %v", parseErr)
		}
		if reqErr := requireVisible(ref); reqErr != nil {
			return terminalHeader{}, reqErr
		}
		header.Wallpaper = &ref
	}
	if pub.backdrop.Valid {
		ref, parseErr := parseQualifiedRefKey(pub.backdrop.String, 1, terminalMaxBackdrop, true)
		if parseErr != nil {
			return terminalHeader{}, fmt.Errorf("stored terminal projection is invalid: %v", parseErr)
		}
		if reqErr := requireVisible(ref); reqErr != nil {
			return terminalHeader{}, reqErr
		}
		header.Backdrop = &ref
	}
	if pub.facility.Valid {
		value := pub.facility.String
		header.Facility = &value
	}
	if pub.kind == terminalKindVideo {
		for _, ref := range species {
			if reqErr := requireVisible(ref); reqErr != nil {
				return terminalHeader{}, reqErr
			}
		}
		header.Species = species
	} else if pub.kind == terminalKindDressUp && pub.species.Valid {
		ref, parseErr := parseQualifiedRefKey(pub.species.String, terminalSpeciesMin, terminalSpeciesMax, false)
		if parseErr != nil {
			return terminalHeader{}, fmt.Errorf("stored terminal projection is invalid: %v", parseErr)
		}
		if reqErr := requireVisible(ref); reqErr != nil {
			return terminalHeader{}, reqErr
		}
		header.Species = []qualifiedRef{ref}
	}
	return header, nil
}

// terminalHeadersFromPubs projects a fully collected page of
// publications into headers. The species projection is loaded
// only for video publications, and only once the caller has
// fully consumed and closed the rows pubs came from. Species
// and projection failures are returned separately so callers
// keep their own log lines for each stage.
func terminalHeadersFromPubs(s *Server, ctx context.Context, pubs []terminalPublicationRow, kind string) ([]terminalHeader, error, error) {
	speciesByID := map[string][]qualifiedRef{}
	if kind == terminalKindVideo {
		var err error
		speciesByID, err = s.terminalVideoSpeciesByID(ctx, pubs)
		if err != nil {
			return nil, err, nil
		}
	}
	headers := []terminalHeader{}
	for _, pub := range pubs {
		header, err := terminalHeaderFromRow(pub, speciesByID[pub.id])
		if err != nil {
			return nil, nil, err
		}
		headers = append(headers, header)
	}
	return headers, nil, nil
}

type terminalListQuery struct {
	kind       string
	sortMode   string
	limit      int64
	filterKey  string
	category   *int
	species    *qualifiedRef
	backdrop   *qualifiedRef
	facility   *string
	country    *int
	region     *int
	hasCursor  bool
	cursorPrim string
	cursorID   string
}

func terminalCursorHash(filterKey string) string {
	sum := sha256.Sum256([]byte(filterKey))
	return hex.EncodeToString(sum[:])[:12]
}

func encodeTerminalCursor(sortMode, filterKey, primary, id string) string {
	raw, _ := json.Marshal([]string{sortMode, terminalCursorHash(filterKey), primary, id})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeTerminalCursor(cursor, sortMode, filterKey string) (string, string, bool) {
	if len(cursor) < 1 || len(cursor) > terminalMaxCursorBytes {
		return "", "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil || len(raw) > terminalMaxCursorBytes {
		return "", "", false
	}
	var parts []string
	if err := json.Unmarshal(raw, &parts); err != nil || len(parts) != 4 {
		return "", "", false
	}
	if parts[0] != sortMode || parts[1] != terminalCursorHash(filterKey) || !canonicalUUID(parts[3]) {
		return "", "", false
	}
	return parts[2], parts[3], true
}

// parseQualifiedFilter reads one canonical qualified-key query
// filter with the field's base bounds, refusing bare numbers and
// malformed keys.
func (s *Server) parseQualifiedFilter(w http.ResponseWriter, r *http.Request, values url.Values, name string, baseMin, baseMax int, allowZero bool) (*qualifiedRef, bool) {
	rawValues, present := values[name]
	if !present {
		return nil, true
	}
	if len(rawValues) != 1 {
		s.writeError(w, r, invalidRequest(name+" must appear once"))
		return nil, false
	}
	ref, err := parseQualifiedRefKey(rawValues[0], baseMin, baseMax, allowZero)
	if err != nil {
		s.writeError(w, r, invalidRequest(name+" must be a qualified reference key"))
		return nil, false
	}
	return &ref, true
}

func (s *Server) parseTerminalListQuery(w http.ResponseWriter, r *http.Request, kind string) (terminalListQuery, bool) {
	query := terminalListQuery{kind: kind, sortMode: "recent", limit: defaultTerminalListLimit}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		s.writeError(w, r, invalidRequest("query is malformed"))
		return query, false
	}
	if raw := values.Get("sort"); raw != "" {
		query.sortMode = raw
	}
	allowedSorts := map[string]bool{"recent": true, "popular": true, "name": kind == terminalKindBox}
	if !allowedSorts[query.sortMode] {
		s.writeError(w, r, invalidRequest("sort is not supported for this list"))
		return query, false
	}
	if _, present := values["limit"]; present {
		parsed, valid := parseDecimalString(values.Get("limit"))
		if !valid || parsed < 1 || parsed > maxTerminalListLimit {
			s.writeError(w, r, invalidRequest("limit must be between 1 and 20"))
			return query, false
		}
		query.limit = parsed
	}
	parseIntFilter := func(name string, minimum, maximum int) (*int, bool) {
		if _, present := values[name]; !present {
			return nil, true
		}
		parsed, valid := parseDecimalString(values.Get(name))
		if !valid || parsed < int64(minimum) || parsed > int64(maximum) {
			s.writeError(w, r, invalidRequest(name+" is out of range"))
			return nil, false
		}
		value := int(parsed)
		return &value, true
	}
	var ok bool
	switch kind {
	case terminalKindBox:
		if query.category, ok = parseIntFilter("category", 0, 5); !ok {
			return query, false
		}
	case terminalKindDressUp:
		if query.species, ok = s.parseQualifiedFilter(w, r, values, "species", terminalSpeciesMin, terminalSpeciesMax, false); !ok {
			return query, false
		}
		if query.backdrop, ok = s.parseQualifiedFilter(w, r, values, "backdrop", 1, terminalMaxBackdrop, true); !ok {
			return query, false
		}
	case terminalKindVideo:
		if query.species, ok = s.parseQualifiedFilter(w, r, values, "species", terminalSpeciesMin, terminalSpeciesMax, false); !ok {
			return query, false
		}
		if query.country, ok = parseIntFilter("country", 0, 255); !ok {
			return query, false
		}
		if query.region, ok = parseIntFilter("region", 0, 255); !ok {
			return query, false
		}
		if facility := values.Get("facility"); facility != "" {
			if !terminalVideoFacilities[facility] {
				s.writeError(w, r, invalidRequest("facility is not supported"))
				return query, false
			}
			facilityValue := facility
			query.facility = &facilityValue
		}
	}
	parts := []string{"kind=" + kind, "sort=" + query.sortMode}
	intPart := func(name string, value *int) {
		if value != nil {
			parts = append(parts, name+"="+strconv.Itoa(*value))
		}
	}
	intPart("category", query.category)
	if query.species != nil {
		parts = append(parts, "species="+query.species.key())
	}
	if query.backdrop != nil {
		parts = append(parts, "backdrop="+query.backdrop.key())
	}
	intPart("country", query.country)
	intPart("region", query.region)
	if query.facility != nil {
		parts = append(parts, "facility="+*query.facility)
	}
	query.filterKey = strings.Join(parts, "&")
	if _, present := values["after"]; present {
		primary, id, valid := decodeTerminalCursor(values.Get("after"), query.sortMode, query.filterKey)
		if !valid {
			s.writeError(w, r, invalidRequest("after is not a valid cursor"))
			return query, false
		}
		query.hasCursor = true
		query.cursorPrim = primary
		query.cursorID = id
	}
	return query, true
}

// terminalVideoSpeciesByID loads the bounded species projection
// rows for a page of video publications in one query. The caller
// must have fully consumed any preceding rows on the single
// connection.
func (s *Server) terminalVideoSpeciesByID(ctx context.Context, pubs []terminalPublicationRow) (map[string][]qualifiedRef, error) {
	speciesByID := map[string][]qualifiedRef{}
	if len(pubs) == 0 {
		return speciesByID, nil
	}
	ids := make([]string, len(pubs))
	for i, pub := range pubs {
		ids[i] = pub.id
	}
	marks := make([]string, len(ids))
	speciesArgs := make([]any, len(ids))
	for i, id := range ids {
		marks[i] = "?"
		speciesArgs[i] = id
	}
	rows, err := s.db.QueryContext(ctx,
		"SELECT publication_id, species FROM terminal_video_species WHERE publication_id IN ("+
			strings.Join(marks, ",")+") ORDER BY publication_id, species", speciesArgs...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var pubID string
		var speciesKey string
		if scanErr := rows.Scan(&pubID, &speciesKey); scanErr != nil {
			return nil, scanErr
		}
		ref, parseErr := parseQualifiedRefKey(speciesKey, terminalSpeciesMin, terminalSpeciesMax, false)
		if parseErr != nil {
			return nil, fmt.Errorf("stored terminal video species is invalid: %v", parseErr)
		}
		speciesByID[pubID] = append(speciesByID[pubID], ref)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return speciesByID, nil
}

func (s *Server) listTerminalPublications(w http.ResponseWriter, r *http.Request, kind string) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	query, ok := s.parseTerminalListQuery(w, r, kind)
	if !ok {
		return
	}
	now := s.now().Unix()
	sqlQuery := `SELECT ` + terminalHeaderColumnsP + `
		FROM terminal_publications p
		JOIN account_moderation m ON m.account_id = p.owner_account_id AND m.banned_at IS NULL
		WHERE p.kind = ? AND p.deleted_at IS NULL AND p.expires_at > ?`
	args := []any{kind, now}
	switch kind {
	case terminalKindBox:
		if query.category != nil {
			sqlQuery += " AND p.category = ?"
			args = append(args, *query.category)
		}
	case terminalKindDressUp:
		if query.species != nil {
			sqlQuery += " AND p.species = ?"
			args = append(args, query.species.key())
		}
		if query.backdrop != nil {
			sqlQuery += " AND p.backdrop = ?"
			args = append(args, query.backdrop.key())
		}
	case terminalKindVideo:
		if query.facility != nil {
			sqlQuery += " AND p.facility = ?"
			args = append(args, *query.facility)
		}
		if query.country != nil {
			sqlQuery += " AND p.country = ?"
			args = append(args, *query.country)
		}
		if query.region != nil {
			sqlQuery += " AND p.region = ?"
			args = append(args, *query.region)
		}
		if query.species != nil {
			sqlQuery += ` AND EXISTS (SELECT 1 FROM terminal_video_species vs
				WHERE vs.publication_id = p.id AND vs.species = ?)`
			args = append(args, query.species.key())
		}
	}
	switch query.sortMode {
	case "recent":
		if query.hasCursor {
			created, valid := parseDecimalString(query.cursorPrim)
			if !valid {
				s.writeError(w, r, invalidRequest("after is not a valid cursor"))
				return
			}
			sqlQuery += " AND (p.created_at < ? OR (p.created_at = ? AND p.id < ?))"
			args = append(args, created, created, query.cursorID)
		}
		sqlQuery += " ORDER BY p.created_at DESC, p.id DESC"
	case "name":
		if query.hasCursor {
			nameBytes, err := hex.DecodeString(query.cursorPrim)
			if err != nil {
				s.writeError(w, r, invalidRequest("after is not a valid cursor"))
				return
			}
			sqlQuery += " AND (p.box_name > ? OR (p.box_name = ? AND p.id > ?))"
			args = append(args, string(nameBytes), string(nameBytes), query.cursorID)
		}
		sqlQuery += " ORDER BY p.box_name ASC, p.id ASC"
	case "popular":
		if query.hasCursor {
			views, valid := parseDecimalString(query.cursorPrim)
			if !valid {
				s.writeError(w, r, invalidRequest("after is not a valid cursor"))
				return
			}
			sqlQuery += " AND (p.views < ? OR (p.views = ? AND p.id < ?))"
			args = append(args, views, views, query.cursorID)
		}
		sqlQuery += " ORDER BY p.views DESC, p.id DESC"
	}
	sqlQuery += " LIMIT ?"
	args = append(args, query.limit+1)
	rows, err := s.db.QueryContext(r.Context(), sqlQuery, args...)
	if err != nil {
		s.log.Error("list terminal publications failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	pubs, scanErr, rowErr := collectRows(rows, func(scanRows *sql.Rows) (terminalPublicationRow, error) {
		return scanTerminalHeader(scanRows)
	})
	if scanErr != nil {
		s.log.Error("list terminal publications scan failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", scanErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if rowErr != nil {
		s.log.Error("list terminal publications failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", rowErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	hasMore := int64(len(pubs)) > query.limit
	if hasMore {
		pubs = pubs[:query.limit]
	}
	headers, speciesErr, headerErr := terminalHeadersFromPubs(s, r.Context(), pubs, kind)
	if speciesErr != nil {
		s.log.Error("list terminal video species failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", speciesErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if headerErr != nil {
		s.log.Error("list terminal publications projection failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", headerErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	out := terminalListResponse{Entries: headers}
	if hasMore && len(pubs) > 0 {
		last := pubs[len(pubs)-1]
		var primary string
		switch query.sortMode {
		case "name":
			primary = hex.EncodeToString([]byte(last.boxName.String))
		case "popular":
			primary = strconv.FormatInt(last.views, 10)
		default:
			primary = strconv.FormatInt(last.createdAt, 10)
		}
		cursor := encodeTerminalCursor(query.sortMode, query.filterKey, primary, last.id)
		out.NextAfter = &cursor
	}
	s.writeJSON(w, r, http.StatusOK, out)
}

// terminalVisiblePublication loads one publication under the
// public visibility predicate: present, not deleted, not
// expired, and owned by an account that is not banned.
func (s *Server) terminalVisiblePublication(ctx context.Context, column, value, kind string) (terminalPublicationRow, bool, error) {
	now := s.now().Unix()
	row := s.db.QueryRowContext(ctx,
		"SELECT "+terminalPublicationColumnsP+`
		 FROM terminal_publications p
		 JOIN account_moderation m ON m.account_id = p.owner_account_id AND m.banned_at IS NULL
		 WHERE p.`+column+` = ? AND p.kind = ? AND p.deleted_at IS NULL AND p.expires_at > ?`,
		value, kind, now)
	pub, err := scanTerminalPublication(row)
	if errors.Is(err, sql.ErrNoRows) {
		return terminalPublicationRow{}, false, nil
	}
	if err != nil {
		return terminalPublicationRow{}, false, err
	}
	return pub, true, nil
}

func (s *Server) getTerminalBox(w http.ResponseWriter, r *http.Request, id string) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	if !canonicalUUID(id) {
		s.writeError(w, r, invalidRequest("publication_id must be a canonical UUID"))
		return
	}
	pub, found, err := s.terminalVisiblePublication(r.Context(), "id", id, terminalKindBox)
	if err != nil {
		s.log.Error("read terminal box failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if !found {
		s.writeError(w, r, notFoundError())
		return
	}
	resp, respErr := terminalBoxResponseFromRow(pub)
	if respErr != nil {
		s.log.Error("read terminal box decode failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", respErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

func (s *Server) getTerminalDressUp(w http.ResponseWriter, r *http.Request, id string) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	if !canonicalUUID(id) {
		s.writeError(w, r, invalidRequest("publication_id must be a canonical UUID"))
		return
	}
	pub, found, err := s.terminalVisiblePublication(r.Context(), "id", id, terminalKindDressUp)
	if err != nil {
		s.log.Error("read terminal dress-up failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if !found {
		s.writeError(w, r, notFoundError())
		return
	}
	resp, respErr := terminalDressUpResponseFromRow(pub)
	if respErr != nil {
		s.log.Error("read terminal dress-up decode failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", respErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

func (s *Server) listTerminalTopVideos(w http.ResponseWriter, r *http.Request) {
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
	scope := values.Get("scope")
	var facilityClause string
	var args []any
	now := s.now().Unix()
	switch scope {
	case "colosseum":
		facilityClause = "AND p.facility = 'colosseum'"
	case "frontier":
		marks := make([]string, len(terminalFrontierFacilities))
		for i, facility := range terminalFrontierFacilities {
			marks[i] = "?"
			args = append(args, facility)
		}
		facilityClause = "AND p.facility IN (" + strings.Join(marks, ",") + ")"
	default:
		s.writeError(w, r, invalidRequest("scope must be colosseum or frontier"))
		return
	}
	queryArgs := append([]any{now}, args...)
	rows, err := s.db.QueryContext(r.Context(),
		`SELECT `+terminalHeaderColumnsP+`
		 FROM terminal_publications p
		 JOIN account_moderation m ON m.account_id = p.owner_account_id AND m.banned_at IS NULL
		 WHERE p.kind = 'video' AND p.deleted_at IS NULL AND p.expires_at > ? `+facilityClause+`
		 ORDER BY p.views DESC, p.created_at DESC, p.id DESC LIMIT 30`, queryArgs...)
	if err != nil {
		s.log.Error("list top terminal videos failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	pubs, scanErr, rowErr := collectRows(rows, func(scanRows *sql.Rows) (terminalPublicationRow, error) {
		return scanTerminalHeader(scanRows)
	})
	if scanErr != nil {
		s.log.Error("list top terminal videos scan failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", scanErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if rowErr != nil {
		s.log.Error("list top terminal videos failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", rowErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	headers, speciesErr, headerErr := terminalHeadersFromPubs(s, r.Context(), pubs, terminalKindVideo)
	if speciesErr != nil {
		s.log.Error("list top terminal video species failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", speciesErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if headerErr != nil {
		s.log.Error("list top terminal videos projection failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", headerErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	out := terminalListResponse{Entries: headers}
	s.writeJSON(w, r, http.StatusOK, out)
}
