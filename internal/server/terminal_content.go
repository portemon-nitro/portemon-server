package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
)

// Public display publications: typed box, Dress-Up and battle
// video snapshots attributed to the uploading account. Published
// data is for display and replay by other clients only; it never
// transfers ownership of any record and carries no account,
// device, or playthrough identifier.

const (
	terminalPublicationChargeBase = 4096
	terminalViewChargeBytes       = 512
	terminalRankingChargeBytes    = 1024
	terminalGeonetChargeBytes     = 1024
	// A location row pre-funds the full receipt its later
	// {country:0,region:0} clear must store (the clear body is
	// the constant 24-byte `{"country":0,"region":0}` reply;
	// 32 bytes leaves slack): clearing therefore always reduces
	// the logical charge and stays admissible at exhausted
	// budgets under the emergency reserve (receiptReclamation).
	terminalGeonetClearReserveBytes = mutationReceiptChargeBytes + 32

	terminalMaxActivePerKind  = 20
	terminalMaxRowsPerAccount = 256
	terminalMaxViewsPerItem   = 1000
	terminalMaxViewerRows     = 4096
	terminalPayloadMaxBytes   = 256 << 10
	terminalVideoBodyMaxBytes = 512 << 10
	terminalRetentionDays     = 90
	terminalMaxCursorBytes    = 256
	maxTerminalListLimit      = 20
	defaultTerminalListLimit  = 10
)

const (
	terminalKindBox     = "box"
	terminalKindDressUp = "dress_up"
	terminalKindVideo   = "video"
)

const (
	terminalBoxSchema     = "gen4-box-v1"
	terminalDressUpSchema = "gen4-dress-up-v1"
	terminalReplaySchema  = "gen4-replay-v1"
)

// terminalVideoFacilities is the closed facility vocabulary for
// published battle videos; the frontier facilities share the
// popularity scope named frontier, and the colosseum scope holds
// colosseum videos alone.
var terminalVideoFacilities = map[string]bool{
	"colosseum": true, "union_room": true, "wifi_club": true,
	"tower": true, "factory": true, "hall": true, "castle": true, "arcade": true,
}

var terminalFrontierFacilities = []string{"tower", "factory", "hall", "castle", "arcade"}

// terminalVideoFormats are the battle formats the live relay
// already negotiates; published videos reuse the same vocabulary.
var terminalVideoFormats = map[string]bool{
	"single": true, "double": true, "mix": true,
	"flat_single": true, "flat_double": true, "multi": true,
}

// terminalChargesTx returns the durable storage charge for
// terminal publications, distinct views and saves, weekly
// ranking rows, and the voluntary location row: a fixed charge
// per publication plus its exact profile and payload bytes, a
// fixed charge per view row charged to the viewer, and fixed
// per-row charges for rankings and location. Both the account
// and the aggregate budget consume the same charge.
func terminalChargesTx(ctx context.Context, tx *sql.Tx, accountID string) (int64, int64, error) {
	accountPub, err := sumChargeTx(ctx, tx, "? + length(payload) + length(CAST(profile_json AS BLOB))", int64(terminalPublicationChargeBase), "terminal_publications", "WHERE owner_account_id = ?", accountID)
	if err != nil {
		return 0, 0, err
	}
	globalPub, err := sumChargeTx(ctx, tx, "? + length(payload) + length(CAST(profile_json AS BLOB))", int64(terminalPublicationChargeBase), "terminal_publications", "")
	if err != nil {
		return 0, 0, err
	}
	accountViews, err := countChargeTx(ctx, tx, int64(terminalViewChargeBytes), "terminal_views", "WHERE viewer_account_id = ?", accountID)
	if err != nil {
		return 0, 0, err
	}
	globalViews, err := countChargeTx(ctx, tx, int64(terminalViewChargeBytes), "terminal_views", "")
	if err != nil {
		return 0, 0, err
	}
	accountRank, err := countChargeTx(ctx, tx, int64(terminalRankingChargeBytes), "terminal_rankings", "WHERE account_id = ?", accountID)
	if err != nil {
		return 0, 0, err
	}
	globalRank, err := countChargeTx(ctx, tx, int64(terminalRankingChargeBytes), "terminal_rankings", "")
	if err != nil {
		return 0, 0, err
	}
	// Each location row also carries its clear-receipt reserve,
	// so the pre-funded withdrawal charge is visible to every
	// admission in both budgets from opt-in time onward.
	geonetRowCharge := int64(terminalGeonetChargeBytes) + int64(terminalGeonetClearReserveBytes)
	accountGeo, err := countChargeTx(ctx, tx, geonetRowCharge, "terminal_geonet", "WHERE account_id = ?", accountID)
	if err != nil {
		return 0, 0, err
	}
	globalGeo, err := countChargeTx(ctx, tx, geonetRowCharge, "terminal_geonet", "")
	if err != nil {
		return 0, 0, err
	}
	return accountPub + accountViews + accountRank + accountGeo,
		globalPub + globalViews + globalRank + globalGeo, nil
}

// --- stored publication row ---

type terminalPublicationRow struct {
	id          string
	ownerID     string
	kind        string
	gameID      string
	profileJSON string
	payload     []byte
	payloadSHA  []byte
	requestSHA  []byte
	createdAt   int64
	expiresAt   int64
	deletedAt   sql.NullInt64
	videoNumber sql.NullString
	boxName     sql.NullString
	category    sql.NullInt64
	wallpaper   sql.NullInt64
	species     sql.NullInt64
	backdrop    sql.NullInt64
	facility    sql.NullString
	country     int
	region      int
	views       int64
	saves       int64
}

const terminalPublicationColumns = `id, owner_account_id, kind, game_id, profile_json, payload,
	payload_sha256, request_sha256, created_at, expires_at, deleted_at, video_number,
	box_name, category, wallpaper, species, backdrop, facility, country, region, views, saves`

const terminalPublicationColumnsP = `p.id, p.owner_account_id, p.kind, p.game_id, p.profile_json,
	p.payload, p.payload_sha256, p.request_sha256, p.created_at, p.expires_at, p.deleted_at,
	p.video_number, p.box_name, p.category, p.wallpaper, p.species, p.backdrop, p.facility,
	p.country, p.region, p.views, p.saves`

// terminalHeaderColumnsP is the narrow projection consumed by
// header browsing (list and top): exactly the scalar/profile
// fields terminalHeaderFromRow and the list cursors read, never
// the payload or digests. Full payload columns are loaded only
// by the authorized detail/receipt paths.
const terminalHeaderColumnsP = `p.id, p.kind, p.profile_json, p.video_number,
	p.box_name, p.category, p.wallpaper, p.species, p.backdrop, p.facility,
	p.views, p.saves, p.created_at`

// collectRows drains rows by scanning each row with scanFn and
// closes rows before returning, so callers may issue a following
// query on the single connection. A scanFn failure is returned as
// scanErr; rows.Err after a fully scanned result set is returned
// as err. Callers keep their own logging for each.
func collectRows[T any](rows *sql.Rows, scanFn func(*sql.Rows) (T, error)) ([]T, error, error) {
	defer func() { _ = rows.Close() }()
	var out []T
	for rows.Next() {
		value, scanErr := scanFn(rows)
		if scanErr != nil {
			return nil, scanErr, nil
		}
		out = append(out, value)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return out, nil, nil
}

// scanTerminalHeader scans one terminalHeaderColumnsP row into
// the header subset of terminalPublicationRow.
func scanTerminalHeader(row interface{ Scan(dest ...any) error }) (terminalPublicationRow, error) {
	var pub terminalPublicationRow
	err := row.Scan(
		&pub.id, &pub.kind, &pub.profileJSON, &pub.videoNumber,
		&pub.boxName, &pub.category, &pub.wallpaper, &pub.species,
		&pub.backdrop, &pub.facility, &pub.views, &pub.saves, &pub.createdAt)
	if err != nil {
		return terminalPublicationRow{}, err
	}
	return pub, nil
}

func scanTerminalPublication(row interface{ Scan(dest ...any) error }) (terminalPublicationRow, error) {
	var pub terminalPublicationRow
	err := row.Scan(
		&pub.id, &pub.ownerID, &pub.kind, &pub.gameID, &pub.profileJSON, &pub.payload,
		&pub.payloadSHA, &pub.requestSHA, &pub.createdAt, &pub.expiresAt, &pub.deletedAt,
		&pub.videoNumber, &pub.boxName, &pub.category, &pub.wallpaper, &pub.species,
		&pub.backdrop, &pub.facility, &pub.country, &pub.region, &pub.views, &pub.saves)
	if err != nil {
		return terminalPublicationRow{}, err
	}
	pub.payload = slices.Clone(pub.payload)
	pub.payloadSHA = slices.Clone(pub.payloadSHA)
	pub.requestSHA = slices.Clone(pub.requestSHA)
	return pub, nil
}

func (pub terminalPublicationRow) profile() (publicTrainerProfile, error) {
	var profile publicTrainerProfile
	err := json.Unmarshal([]byte(pub.profileJSON), &profile, json.RejectUnknownMembers(true))
	return profile, err
}

// --- publication storage ---

func loadTerminalPublicationTx(ctx context.Context, tx *sql.Tx, id string) (terminalPublicationRow, bool, error) {
	row := tx.QueryRowContext(ctx,
		"SELECT "+terminalPublicationColumns+" FROM terminal_publications WHERE id = ?", id)
	pub, err := scanTerminalPublication(row)
	if errors.Is(err, sql.ErrNoRows) {
		return terminalPublicationRow{}, false, nil
	}
	if err != nil {
		return terminalPublicationRow{}, false, err
	}
	return pub, true, nil
}

// terminalExistingReply resolves one publication identity before
// any growth check: the same owner with the same request bytes
// replays the stored record, different bytes under the same
// identity conflict.
func terminalExistingReply(existing terminalPublicationRow, p principal, requestHash []byte) (mutationReply, bool, error) {
	if existing.ownerID != p.accountID || !bytes.Equal(existing.requestSHA, requestHash) {
		return mutationReply{}, true, conflictError("idempotency_conflict", "publication_id was already used with different request bytes")
	}
	var resp any
	var err error
	switch existing.kind {
	case terminalKindBox:
		resp, err = terminalBoxResponseFromRow(existing)
	case terminalKindDressUp:
		resp, err = terminalDressUpResponseFromRow(existing)
	case terminalKindVideo:
		resp, err = terminalVideoResponseFromRow(existing)
	default:
		err = fmt.Errorf("unknown terminal publication kind %q", existing.kind)
	}
	if err != nil {
		return mutationReply{}, true, err
	}
	body, encErr := encodeReply(resp)
	if encErr != nil {
		return mutationReply{}, true, encErr
	}
	return mutationReply{status: http.StatusOK, body: body}, true, nil
}

func (s *Server) terminalInsertPublicationTx(ctx context.Context, tx *sql.Tx, p principal, kind string, profile publicTrainerProfile, payload []byte, requestHash []byte, publicationID string, projections terminalProjections) (terminalPublicationRow, error) {
	now := s.now()
	createdAt := now.Unix()
	expiresAt := createdAt + terminalRetentionDays*86400
	profileJSON, err := json.Marshal(profile)
	if err != nil {
		return terminalPublicationRow{}, err
	}
	payloadSum := sha256.Sum256(payload)
	if err := s.checkPhysicalReserveFor(metadataGrowthHeadroom + int64(len(payload)) + int64(len(profileJSON))); err != nil {
		return terminalPublicationRow{}, err
	}
	var activeCount, totalCount int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM terminal_publications
		 WHERE owner_account_id = ? AND kind = ? AND deleted_at IS NULL AND expires_at > ?`,
		p.accountID, kind, createdAt).Scan(&activeCount); err != nil {
		return terminalPublicationRow{}, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM terminal_publications WHERE owner_account_id = ?",
		p.accountID).Scan(&totalCount); err != nil {
		return terminalPublicationRow{}, err
	}
	if activeCount >= terminalMaxActivePerKind {
		return terminalPublicationRow{}, quotaError("publication limit reached for this kind")
	}
	if totalCount >= terminalMaxRowsPerAccount {
		return terminalPublicationRow{}, quotaError("publication retention limit reached")
	}
	pub := terminalPublicationRow{
		id:          publicationID,
		ownerID:     p.accountID,
		kind:        kind,
		gameID:      profile.GameID,
		profileJSON: string(profileJSON),
		payload:     payload,
		payloadSHA:  payloadSum[:],
		requestSHA:  requestHash,
		createdAt:   createdAt,
		expiresAt:   expiresAt,
		country:     profile.Country,
		region:      profile.Region,
	}
	if projections.videoNumber != "" {
		pub.videoNumber = sql.NullString{String: projections.videoNumber, Valid: true}
	}
	if projections.boxName != "" {
		pub.boxName = sql.NullString{String: projections.boxName, Valid: true}
	}
	if projections.category != nil {
		pub.category = sql.NullInt64{Int64: int64(*projections.category), Valid: true}
	}
	if projections.wallpaper != nil {
		pub.wallpaper = sql.NullInt64{Int64: int64(*projections.wallpaper), Valid: true}
	}
	if projections.species != nil {
		pub.species = sql.NullInt64{Int64: int64(*projections.species), Valid: true}
	}
	if projections.backdrop != nil {
		pub.backdrop = sql.NullInt64{Int64: int64(*projections.backdrop), Valid: true}
	}
	if projections.facility != "" {
		pub.facility = sql.NullString{String: projections.facility, Valid: true}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO terminal_publications
		 (id, owner_account_id, kind, game_id, profile_json, payload, payload_sha256, request_sha256,
		  created_at, expires_at, deleted_at, video_number, box_name, category, wallpaper,
		  species, backdrop, facility, country, region, views, saves)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0)`,
		pub.id, pub.ownerID, pub.kind, pub.gameID, pub.profileJSON, pub.payload, pub.payloadSHA,
		pub.requestSHA, pub.createdAt, pub.expiresAt, pub.videoNumber, pub.boxName, pub.category,
		pub.wallpaper, pub.species, pub.backdrop, pub.facility, pub.country, pub.region); err != nil {
		return terminalPublicationRow{}, err
	}
	for _, species := range projections.videoSpecies {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO terminal_video_species (publication_id, species) VALUES (?, ?)",
			pub.id, species); err != nil {
			return terminalPublicationRow{}, err
		}
	}
	return pub, nil
}

type terminalProjections struct {
	videoNumber  string
	boxName      string
	category     *int
	wallpaper    *int
	species      *int
	backdrop     *int
	facility     string
	videoSpecies []int
}

func isTerminalVideoNumberCollision(err error) bool {
	return err != nil && strings.Contains(err.Error(), "terminal_publications.video_number")
}

func newTerminalVideoNumber() (string, error) {
	value, err := rand.Int(rand.Reader, big.NewInt(1000000000000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%012d", value.Int64()), nil
}
