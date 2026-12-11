package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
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

// validTerminalName bounds a display name by Unicode scalars and
// rejects control and bidirectional-control code points. Names
// are preserved verbatim after validation and are never case
// normalized; clients must escape them when rendering.
func validTerminalName(value string, minimum, maximum int) bool {
	if !utf8.ValidString(value) {
		return false
	}
	count := utf8.RuneCountInString(value)
	if count < minimum || count > maximum {
		return false
	}
	for _, ch := range value {
		if unicode.IsControl(ch) {
			return false
		}
		switch ch {
		case '؜', '‭', '‮', '‫', '‬', '⁦', '⁧', '⁨', '⁩', '‎', '‏':
			return false
		}
	}
	return true
}

// publicTrainerProfile is the public trainer projection copied
// into every publication. The report reference is the immutable
// pseudonymous attribution minted for the account; it is filled
// by the server and never supplied by a client.
type publicTrainerProfile struct {
	GameID      string `json:"game_id"`
	TrainerName string `json:"trainer_name"`
	AvatarID    string `json:"avatar_id"`
	Language    string `json:"language"`
	Country     int    `json:"country"`
	Region      int    `json:"region"`
	ReportRef   string `json:"report_ref"`
}

// publicTrainerProfileInput is the client-supplied counterpart of
// publicTrainerProfile, without the server-derived report
// reference.
type publicTrainerProfileInput struct {
	GameID      *string `json:"game_id"`
	TrainerName *string `json:"trainer_name"`
	AvatarID    *string `json:"avatar_id"`
	Language    *string `json:"language"`
	Country     *int    `json:"country"`
	Region      *int    `json:"region"`
}

func validatePublicTrainerProfileInput(req *publicTrainerProfileInput) (publicTrainerProfile, error) {
	var out publicTrainerProfile
	if req == nil || req.GameID == nil || req.TrainerName == nil || req.AvatarID == nil ||
		req.Language == nil || req.Country == nil || req.Region == nil {
		return out, invalidRequest("all profile fields are required")
	}
	if !giftGames[*req.GameID] {
		return out, invalidRequest("profile game_id is not supported")
	}
	if !validTerminalName(*req.TrainerName, 1, 32) {
		return out, invalidRequest("profile trainer_name is malformed")
	}
	if !validOnlineIdentifier(*req.AvatarID) {
		return out, invalidRequest("profile avatar_id is malformed")
	}
	if !giftLanguages[*req.Language] {
		return out, invalidRequest("profile language is not supported")
	}
	if *req.Country < 0 || *req.Country > 255 || *req.Region < 0 || *req.Region > 255 {
		return out, invalidRequest("profile country and region are out of range")
	}
	if *req.Region != 0 && *req.Country == 0 {
		return out, invalidRequest("a region requires a country")
	}
	out = publicTrainerProfile{
		GameID:      *req.GameID,
		TrainerName: *req.TrainerName,
		AvatarID:    *req.AvatarID,
		Language:    *req.Language,
		Country:     *req.Country,
		Region:      *req.Region,
	}
	return out, nil
}

// publicTrainerProfileTx validates one profile input and fills
// the report reference from the account's moderation row inside
// the caller's transaction. A missing row or a banned account
// fails closed.
func publicTrainerProfileTx(ctx context.Context, tx *sql.Tx, accountID string, input publicTrainerProfileInput) (publicTrainerProfile, error) {
	profile, err := validatePublicTrainerProfileInput(&input)
	if err != nil {
		return publicTrainerProfile{}, err
	}
	var reportRef string
	var bannedAt sql.NullInt64
	err = tx.QueryRowContext(ctx,
		"SELECT report_ref, banned_at FROM account_moderation WHERE account_id = ?", accountID).
		Scan(&reportRef, &bannedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return publicTrainerProfile{}, invalidCredentialsError()
	}
	if err != nil {
		return publicTrainerProfile{}, err
	}
	if bannedAt.Valid {
		return publicTrainerProfile{}, invalidCredentialsError()
	}
	profile.ReportRef = reportRef
	return profile, nil
}

// terminalChargesTx returns the durable storage charge for
// terminal publications, distinct views and saves, weekly
// ranking rows, and the voluntary location row: a fixed charge
// per publication plus its exact profile and payload bytes, a
// fixed charge per view row charged to the viewer, and fixed
// per-row charges for rankings and location. Both the account
// and the aggregate budget consume the same charge.
func terminalChargesTx(ctx context.Context, tx *sql.Tx, accountID string) (int64, int64, error) {
	const pubCharge = "COALESCE(SUM(? + length(payload) + length(CAST(profile_json AS BLOB))), 0)"
	var accountPub, globalPub int64
	if err := tx.QueryRowContext(ctx,
		"SELECT "+pubCharge+" FROM terminal_publications WHERE owner_account_id = ?",
		int64(terminalPublicationChargeBase), accountID).Scan(&accountPub); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT "+pubCharge+" FROM terminal_publications",
		int64(terminalPublicationChargeBase)).Scan(&globalPub); err != nil {
		return 0, 0, err
	}
	var accountViews, globalViews int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COALESCE(SUM(?), 0) FROM terminal_views WHERE viewer_account_id = ?",
		int64(terminalViewChargeBytes), accountID).Scan(&accountViews); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT COALESCE(SUM(?), 0) FROM terminal_views",
		int64(terminalViewChargeBytes)).Scan(&globalViews); err != nil {
		return 0, 0, err
	}
	var accountRank, globalRank int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COALESCE(SUM(?), 0) FROM terminal_rankings WHERE account_id = ?",
		int64(terminalRankingChargeBytes), accountID).Scan(&accountRank); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT COALESCE(SUM(?), 0) FROM terminal_rankings",
		int64(terminalRankingChargeBytes)).Scan(&globalRank); err != nil {
		return 0, 0, err
	}
	var accountGeo, globalGeo int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COALESCE(SUM(?), 0) FROM terminal_geonet WHERE account_id = ?",
		int64(terminalGeonetChargeBytes), accountID).Scan(&accountGeo); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT COALESCE(SUM(?), 0) FROM terminal_geonet",
		int64(terminalGeonetChargeBytes)).Scan(&globalGeo); err != nil {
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
	pub.payload = append([]byte(nil), pub.payload...)
	pub.payloadSHA = append([]byte(nil), pub.payloadSHA...)
	pub.requestSHA = append([]byte(nil), pub.requestSHA...)
	return pub, nil
}

func (pub terminalPublicationRow) profile() (publicTrainerProfile, error) {
	var profile publicTrainerProfile
	err := json.Unmarshal([]byte(pub.profileJSON), &profile, json.RejectUnknownMembers(true))
	return profile, err
}

// --- box snapshots ---

type terminalBoxSlotIn struct {
	Species  *int    `json:"species"`
	Form     *int    `json:"form"`
	Shiny    *bool   `json:"shiny"`
	IsEgg    *bool   `json:"is_egg"`
	Nickname *string `json:"nickname"`
	OTName   *string `json:"ot_name"`
	Gender   *string `json:"gender"`
}

type terminalBoxSlot struct {
	Species  int    `json:"species"`
	Form     int    `json:"form"`
	Shiny    bool   `json:"shiny"`
	IsEgg    bool   `json:"is_egg"`
	Nickname string `json:"nickname"`
	OTName   string `json:"ot_name"`
	Gender   string `json:"gender"`
}

type terminalBoxPayload struct {
	Schema    string               `json:"schema"`
	Profile   publicTrainerProfile `json:"profile"`
	BoxName   string               `json:"box_name"`
	Category  int                  `json:"category"`
	Wallpaper int                  `json:"wallpaper"`
	Slots     []*terminalBoxSlot   `json:"slots"`
}

type terminalBoxRequest struct {
	PublicationID *string                    `json:"publication_id"`
	Profile       *publicTrainerProfileInput `json:"profile"`
	BoxName       *string                    `json:"box_name"`
	Category      *int                       `json:"category"`
	Wallpaper     *int                       `json:"wallpaper"`
	Slots         []*terminalBoxSlotIn       `json:"slots"`
}

type terminalBoxResponse struct {
	terminalBoxPayload
	PublicationID string `json:"publication_id"`
	Views         string `json:"views"`
	Saved         string `json:"saved"`
	CreatedAt     string `json:"created_at"`
	ExpiresAt     string `json:"expires_at"`
}

// The box category choices are the six display categories of the
// box screen; wallpaper choices are the default wallpaper set
// (0-15) and the bonus set (32-39) the storage defines.
func validTerminalWallpaper(wallpaper int) bool {
	return (wallpaper >= 0 && wallpaper <= 15) || (wallpaper >= 32 && wallpaper <= 39)
}

func validateTerminalBox(req *terminalBoxRequest) (string, publicTrainerProfileInput, terminalBoxPayload, error) {
	var payload terminalBoxPayload
	if req == nil || req.PublicationID == nil || req.Profile == nil || req.BoxName == nil ||
		req.Category == nil || req.Wallpaper == nil || req.Slots == nil {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("publication_id, profile, box_name, category, wallpaper, and slots are required")
	}
	if !canonicalUUID(*req.PublicationID) {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("publication_id must be a canonical UUID")
	}
	if _, err := validatePublicTrainerProfileInput(req.Profile); err != nil {
		return "", publicTrainerProfileInput{}, payload, err
	}
	if !validTerminalName(*req.BoxName, 1, 20) {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("box_name is malformed")
	}
	if *req.Category < 0 || *req.Category > 5 {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("category is not a box display category")
	}
	if !validTerminalWallpaper(*req.Wallpaper) {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("wallpaper is not a defined wallpaper")
	}
	if len(req.Slots) != 30 {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("slots must hold exactly thirty entries")
	}
	payload = terminalBoxPayload{
		Schema:    terminalBoxSchema,
		BoxName:   *req.BoxName,
		Category:  *req.Category,
		Wallpaper: *req.Wallpaper,
	}
	for _, slotIn := range req.Slots {
		if slotIn == nil {
			payload.Slots = append(payload.Slots, nil)
			continue
		}
		if slotIn.Species == nil || slotIn.Form == nil || slotIn.Shiny == nil || slotIn.IsEgg == nil ||
			slotIn.Nickname == nil || slotIn.OTName == nil || slotIn.Gender == nil {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("all slot fields are required")
		}
		if *slotIn.Species < 1 || *slotIn.Species > 493 {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("slot species is out of range")
		}
		if *slotIn.Form < 0 || *slotIn.Form > 31 {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("slot form is out of range")
		}
		if !validTerminalName(*slotIn.Nickname, 0, 32) || !validTerminalName(*slotIn.OTName, 0, 32) {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("slot names are malformed")
		}
		if !gtsPreviewGenders[*slotIn.Gender] {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("slot gender is not supported")
		}
		payload.Slots = append(payload.Slots, &terminalBoxSlot{
			Species:  *slotIn.Species,
			Form:     *slotIn.Form,
			Shiny:    *slotIn.Shiny,
			IsEgg:    *slotIn.IsEgg,
			Nickname: *slotIn.Nickname,
			OTName:   *slotIn.OTName,
			Gender:   *slotIn.Gender,
		})
	}
	return *req.PublicationID, *req.Profile, payload, nil
}

// --- Dress-Up compositions ---

const (
	terminalMaxAccessories = 10
	terminalMaxBackdrop    = 17
	terminalMaxAssetID     = 99
	terminalMaxMailBank    = 4
	terminalMaxMailWords   = 2
)

type terminalPosition struct {
	X int `json:"x"`
	Y int `json:"y"`
	Z int `json:"z"`
}

type terminalAccessory struct {
	AssetID int `json:"asset_id"`
	X       int `json:"x"`
	Y       int `json:"y"`
	Z       int `json:"z"`
}

type terminalMessage struct {
	BankID    int   `json:"bank_id"`
	MessageID int   `json:"message_id"`
	WordIDs   []int `json:"word_ids"`
}

type terminalComposition struct {
	Species         int                 `json:"species"`
	Form            int                 `json:"form"`
	Shiny           bool                `json:"shiny"`
	Gender          string              `json:"gender"`
	PokemonName     string              `json:"pokemon_name"`
	OTName          string              `json:"ot_name"`
	PokemonPosition terminalPosition    `json:"pokemon_position"`
	Backdrop        int                 `json:"backdrop"`
	Accessories     []terminalAccessory `json:"accessories"`
	Message         *terminalMessage    `json:"message"`
}

type terminalDressUpPayload struct {
	Schema      string               `json:"schema"`
	Profile     publicTrainerProfile `json:"profile"`
	Composition terminalComposition  `json:"composition"`
}

type terminalPositionIn struct {
	X *int `json:"x"`
	Y *int `json:"y"`
	Z *int `json:"z"`
}

type terminalAccessoryIn struct {
	AssetID *int `json:"asset_id"`
	X       *int `json:"x"`
	Y       *int `json:"y"`
	Z       *int `json:"z"`
}

type terminalMessageIn struct {
	BankID    *int  `json:"bank_id"`
	MessageID *int  `json:"message_id"`
	WordIDs   []int `json:"word_ids"`
}

type terminalCompositionIn struct {
	Species         *int                   `json:"species"`
	Form            *int                   `json:"form"`
	Shiny           *bool                  `json:"shiny"`
	Gender          *string                `json:"gender"`
	PokemonName     *string                `json:"pokemon_name"`
	OTName          *string                `json:"ot_name"`
	PokemonPosition *terminalPositionIn    `json:"pokemon_position"`
	Backdrop        *int                   `json:"backdrop"`
	Accessories     []*terminalAccessoryIn `json:"accessories"`
	Message         *terminalMessageIn     `json:"message"`
}

type terminalDressUpRequest struct {
	PublicationID *string                    `json:"publication_id"`
	Profile       *publicTrainerProfileInput `json:"profile"`
	Composition   *terminalCompositionIn     `json:"composition"`
}

type terminalDressUpResponse struct {
	terminalDressUpPayload
	PublicationID string `json:"publication_id"`
	Views         string `json:"views"`
	Saved         string `json:"saved"`
	CreatedAt     string `json:"created_at"`
	ExpiresAt     string `json:"expires_at"`
}

func validTerminalPosition(x, y, z int) bool {
	return x >= 0 && x <= 255 && y >= 0 && y <= 255 && z >= -128 && z <= 127
}

func validateTerminalDressUp(req *terminalDressUpRequest) (string, publicTrainerProfileInput, terminalDressUpPayload, error) {
	var payload terminalDressUpPayload
	if req == nil || req.PublicationID == nil || req.Profile == nil || req.Composition == nil {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("publication_id, profile, and composition are required")
	}
	if !canonicalUUID(*req.PublicationID) {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("publication_id must be a canonical UUID")
	}
	if _, err := validatePublicTrainerProfileInput(req.Profile); err != nil {
		return "", publicTrainerProfileInput{}, payload, err
	}
	c := req.Composition
	if c.Species == nil || c.Form == nil || c.Shiny == nil || c.Gender == nil || c.PokemonName == nil ||
		c.OTName == nil || c.PokemonPosition == nil || c.Backdrop == nil || c.Accessories == nil {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("all composition fields are required")
	}
	if *c.Species < 1 || *c.Species > 493 {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("composition species is out of range")
	}
	if *c.Form < 0 || *c.Form > 31 {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("composition form is out of range")
	}
	if !gtsPreviewGenders[*c.Gender] {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("composition gender is not supported")
	}
	if !validTerminalName(*c.PokemonName, 0, 32) || !validTerminalName(*c.OTName, 0, 32) {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("composition names are malformed")
	}
	if c.PokemonPosition.X == nil || c.PokemonPosition.Y == nil || c.PokemonPosition.Z == nil ||
		!validTerminalPosition(*c.PokemonPosition.X, *c.PokemonPosition.Y, *c.PokemonPosition.Z) {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("pokemon_position is out of range")
	}
	if *c.Backdrop < 0 || *c.Backdrop > terminalMaxBackdrop {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("backdrop is not a defined backdrop")
	}
	if len(c.Accessories) > terminalMaxAccessories {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("accessories exceed the fashion case limit")
	}
	composition := terminalComposition{
		Species:     *c.Species,
		Form:        *c.Form,
		Shiny:       *c.Shiny,
		Gender:      *c.Gender,
		PokemonName: *c.PokemonName,
		OTName:      *c.OTName,
		PokemonPosition: terminalPosition{
			X: *c.PokemonPosition.X, Y: *c.PokemonPosition.Y, Z: *c.PokemonPosition.Z,
		},
		Backdrop:    *c.Backdrop,
		Accessories: []terminalAccessory{},
	}
	for _, accIn := range c.Accessories {
		if accIn == nil || accIn.AssetID == nil || accIn.X == nil || accIn.Y == nil || accIn.Z == nil {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("all accessory fields are required")
		}
		if *accIn.AssetID < 0 || *accIn.AssetID > terminalMaxAssetID {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("accessory asset_id is not a defined accessory")
		}
		if !validTerminalPosition(*accIn.X, *accIn.Y, *accIn.Z) {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("accessory position is out of range")
		}
		composition.Accessories = append(composition.Accessories, terminalAccessory{
			AssetID: *accIn.AssetID, X: *accIn.X, Y: *accIn.Y, Z: *accIn.Z,
		})
	}
	if c.Message != nil {
		m := c.Message
		if m.BankID == nil || m.MessageID == nil || m.WordIDs == nil {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("all message fields are required")
		}
		if *m.BankID < 0 || *m.BankID > terminalMaxMailBank {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("message bank_id is not a defined message bank")
		}
		if *m.MessageID < 0 || *m.MessageID > 255 {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("message_id is out of range")
		}
		if len(m.WordIDs) > terminalMaxMailWords {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("a message holds at most two words")
		}
		for _, word := range m.WordIDs {
			if word < 0 || word > 65535 {
				return "", publicTrainerProfileInput{}, payload, invalidRequest("message word_ids are out of range")
			}
		}
		words := append([]int(nil), m.WordIDs...)
		composition.Message = &terminalMessage{BankID: *m.BankID, MessageID: *m.MessageID, WordIDs: words}
	}
	payload = terminalDressUpPayload{Schema: terminalDressUpSchema, Composition: composition}
	return *req.PublicationID, *req.Profile, payload, nil
}

// --- battle videos ---

type terminalParticipant struct {
	TrainerName string `json:"trainer_name"`
	AvatarID    string `json:"avatar_id"`
	Side        int    `json:"side"`
}

type terminalParticipantIn struct {
	TrainerName *string `json:"trainer_name"`
	AvatarID    *string `json:"avatar_id"`
	Side        *int    `json:"side"`
}

type terminalReplayChoice struct {
	Seat         int    `json:"seat"`
	ChoiceBase64 string `json:"choice_base64"`
	SHA256       string `json:"sha256"`
}

type terminalReplayBatch struct {
	Boundary      int                    `json:"boundary"`
	RequiredSlots []int                  `json:"required_slots"`
	Choices       []terminalReplayChoice `json:"choices"`
	StateSHA256   string                 `json:"state_sha256"`
}

type terminalReplayRNG struct {
	Algorithm string `json:"algorithm"`
	Seed      uint32 `json:"seed"`
}

type terminalReplayEnd struct {
	WinnerSide       *int   `json:"winner_side"`
	Reason           string `json:"reason"`
	FinalStateSHA256 string `json:"final_state_sha256"`
}

type terminalStoredReplay struct {
	Schema             string                `json:"schema"`
	InitialStateBase64 string                `json:"initial_state_base64"`
	InitialStateSHA256 string                `json:"initial_state_sha256"`
	RNG                terminalReplayRNG     `json:"rng"`
	Batches            []terminalReplayBatch `json:"batches"`
	End                terminalReplayEnd     `json:"end"`
}

type terminalVideoPayload struct {
	Schema       string                `json:"schema"`
	Profile      publicTrainerProfile  `json:"profile"`
	Facility     string                `json:"facility"`
	Format       string                `json:"format"`
	Engine       engineRef             `json:"engine"`
	Ruleset      string                `json:"ruleset"`
	Participants []terminalParticipant `json:"participants"`
	Species      []int                 `json:"species"`
	Replay       terminalStoredReplay  `json:"replay"`
}

type terminalChoiceIn struct {
	Seat         *int    `json:"seat"`
	ChoiceBase64 *string `json:"choice_base64"`
	SHA256       *string `json:"sha256"`
}

type terminalBatchIn struct {
	Boundary      *int                `json:"boundary"`
	RequiredSlots []int               `json:"required_slots"`
	Choices       []*terminalChoiceIn `json:"choices"`
	StateSHA256   *string             `json:"state_sha256"`
}

type terminalRNGIn struct {
	Algorithm *string `json:"algorithm"`
	Seed      *uint32 `json:"seed"`
}

type terminalEndIn struct {
	WinnerSide       *int    `json:"winner_side"`
	Reason           *string `json:"reason"`
	FinalStateSHA256 *string `json:"final_state_sha256"`
}

type terminalReplayIn struct {
	Schema             *string            `json:"schema"`
	InitialStateBase64 *string            `json:"initial_state_base64"`
	InitialStateSHA256 *string            `json:"initial_state_sha256"`
	RNG                *terminalRNGIn     `json:"rng"`
	Batches            []*terminalBatchIn `json:"batches"`
	End                *terminalEndIn     `json:"end"`
}

type terminalEngineIn struct {
	ID      *string `json:"id"`
	Version *string `json:"version"`
}

type terminalVideoRequest struct {
	PublicationID *string                    `json:"publication_id"`
	Profile       *publicTrainerProfileInput `json:"profile"`
	Facility      *string                    `json:"facility"`
	Format        *string                    `json:"format"`
	Engine        *terminalEngineIn          `json:"engine"`
	Ruleset       *string                    `json:"ruleset"`
	Participants  []*terminalParticipantIn   `json:"participants"`
	Species       []int                      `json:"species"`
	Replay        *terminalReplayIn          `json:"replay"`
}

type terminalVideoResponse struct {
	terminalVideoPayload
	PublicationID string `json:"publication_id"`
	VideoNumber   string `json:"video_number"`
	Views         string `json:"views"`
	Saved         string `json:"saved"`
	CreatedAt     string `json:"created_at"`
	ExpiresAt     string `json:"expires_at"`
}

const (
	terminalMaxReplayBatches = 4096
	terminalMaxParticipants  = 4
	terminalMaxVideoSpecies  = 24
	terminalInitialStateMax  = 64 << 10
	terminalChoiceMaxBytes   = 8 << 10
)

func validateTerminalReplay(in *terminalReplayIn) (terminalStoredReplay, error) {
	var replay terminalStoredReplay
	if in == nil || in.Schema == nil || in.InitialStateBase64 == nil || in.InitialStateSHA256 == nil ||
		in.RNG == nil || in.Batches == nil || in.End == nil {
		return replay, invalidRequest("all replay fields are required")
	}
	if *in.Schema != terminalReplaySchema {
		return replay, invalidRequest("replay schema is not supported")
	}
	initial, apiErr := decodeCanonicalBase64(*in.InitialStateBase64, terminalInitialStateMax)
	if apiErr != nil {
		return replay, apiErr
	}
	if err := checkBlobDigest(initial, *in.InitialStateSHA256); err != nil {
		return replay, err
	}
	if in.RNG.Algorithm == nil || in.RNG.Seed == nil || *in.RNG.Algorithm != battleRNGAlgorithm {
		return replay, invalidRequest("replay rng algorithm is not supported")
	}
	if len(in.Batches) < 1 || len(in.Batches) > terminalMaxReplayBatches {
		return replay, invalidRequest("replay batch count is out of range")
	}
	replay = terminalStoredReplay{
		Schema:             *in.Schema,
		InitialStateBase64: *in.InitialStateBase64,
		InitialStateSHA256: *in.InitialStateSHA256,
		RNG:                terminalReplayRNG{Algorithm: *in.RNG.Algorithm, Seed: *in.RNG.Seed},
	}
	for index, batchIn := range in.Batches {
		if batchIn == nil || batchIn.Boundary == nil || batchIn.RequiredSlots == nil ||
			batchIn.Choices == nil || batchIn.StateSHA256 == nil {
			return replay, invalidRequest("all batch fields are required")
		}
		if *batchIn.Boundary != index {
			return replay, invalidRequest("batch boundaries must increase contiguously from zero")
		}
		if !validSHA256Hex(*batchIn.StateSHA256) {
			return replay, invalidRequest("batch state_sha256 must be lowercase hex")
		}
		if len(batchIn.RequiredSlots) < 1 || len(batchIn.RequiredSlots) > 4 {
			return replay, invalidRequest("batch required_slots are out of range")
		}
		for i, seat := range batchIn.RequiredSlots {
			if seat < 0 || seat > 3 {
				return replay, invalidRequest("batch required_slots are out of range")
			}
			if i > 0 && seat <= batchIn.RequiredSlots[i-1] {
				return replay, invalidRequest("batch required_slots must be ordered and unique")
			}
		}
		if len(batchIn.Choices) != len(batchIn.RequiredSlots) {
			return replay, invalidRequest("batch choices must match required_slots exactly")
		}
		batch := terminalReplayBatch{
			Boundary:      *batchIn.Boundary,
			RequiredSlots: append([]int(nil), batchIn.RequiredSlots...),
			StateSHA256:   *batchIn.StateSHA256,
		}
		for i, choiceIn := range batchIn.Choices {
			if choiceIn == nil || choiceIn.Seat == nil || choiceIn.ChoiceBase64 == nil || choiceIn.SHA256 == nil {
				return replay, invalidRequest("all choice fields are required")
			}
			if *choiceIn.Seat != batchIn.RequiredSlots[i] {
				return replay, invalidRequest("batch choices must be ordered by required slot")
			}
			decoded, choiceErr := decodeCanonicalBase64(*choiceIn.ChoiceBase64, terminalChoiceMaxBytes)
			if choiceErr != nil {
				return replay, choiceErr
			}
			if err := checkBlobDigest(decoded, *choiceIn.SHA256); err != nil {
				return replay, err
			}
			batch.Choices = append(batch.Choices, terminalReplayChoice{
				Seat: *choiceIn.Seat, ChoiceBase64: *choiceIn.ChoiceBase64, SHA256: *choiceIn.SHA256,
			})
		}
		replay.Batches = append(replay.Batches, batch)
	}
	end := in.End
	if end.Reason == nil || end.FinalStateSHA256 == nil {
		return replay, invalidRequest("all replay end fields are required")
	}
	if !validSHA256Hex(*end.FinalStateSHA256) {
		return replay, invalidRequest("replay final_state_sha256 must be lowercase hex")
	}
	switch *end.Reason {
	case "win":
		if end.WinnerSide == nil || (*end.WinnerSide != 0 && *end.WinnerSide != 1) {
			return replay, invalidRequest("a win requires winner_side 0 or 1")
		}
	case "draw":
		if end.WinnerSide != nil {
			return replay, invalidRequest("a draw carries no winner_side")
		}
	default:
		return replay, invalidRequest("replay end reason is not supported")
	}
	var winner *int
	if end.WinnerSide != nil {
		value := *end.WinnerSide
		winner = &value
	}
	replay.End = terminalReplayEnd{WinnerSide: winner, Reason: *end.Reason, FinalStateSHA256: *end.FinalStateSHA256}
	canonical, err := json.Marshal(replay)
	if err != nil {
		return replay, err
	}
	if len(canonical) > terminalPayloadMaxBytes {
		return replay, payloadTooLargeError()
	}
	return replay, nil
}

func validateTerminalVideo(req *terminalVideoRequest) (string, publicTrainerProfileInput, terminalVideoPayload, error) {
	var payload terminalVideoPayload
	if req == nil || req.PublicationID == nil || req.Profile == nil || req.Facility == nil ||
		req.Format == nil || req.Engine == nil || req.Ruleset == nil || req.Participants == nil ||
		req.Species == nil || req.Replay == nil {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("all video fields are required")
	}
	if !canonicalUUID(*req.PublicationID) {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("publication_id must be a canonical UUID")
	}
	if _, err := validatePublicTrainerProfileInput(req.Profile); err != nil {
		return "", publicTrainerProfileInput{}, payload, err
	}
	if !terminalVideoFacilities[*req.Facility] {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("facility is not supported")
	}
	if !terminalVideoFormats[*req.Format] {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("format is not supported")
	}
	if req.Engine.ID == nil || req.Engine.Version == nil ||
		!validOnlineIdentifier(*req.Engine.ID) || !validOnlineIdentifier(*req.Engine.Version) {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("engine id and version must be valid identifiers")
	}
	if !validOnlineIdentifier(*req.Ruleset) {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("ruleset is malformed")
	}
	if len(req.Participants) < 1 || len(req.Participants) > terminalMaxParticipants {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("participants must hold between one and four records")
	}
	participants := make([]terminalParticipant, 0, len(req.Participants))
	for _, part := range req.Participants {
		if part == nil || part.TrainerName == nil || part.AvatarID == nil || part.Side == nil {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("all participant fields are required")
		}
		if !validTerminalName(*part.TrainerName, 1, 32) {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("participant trainer_name is malformed")
		}
		if !validOnlineIdentifier(*part.AvatarID) {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("participant avatar_id is malformed")
		}
		if *part.Side != 0 && *part.Side != 1 {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("participant side must be 0 or 1")
		}
		participants = append(participants, terminalParticipant{
			TrainerName: *part.TrainerName, AvatarID: *part.AvatarID, Side: *part.Side,
		})
	}
	if len(req.Species) < 1 || len(req.Species) > terminalMaxVideoSpecies {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("species must hold between one and twenty-four entries")
	}
	seen := map[int]bool{}
	species := append([]int(nil), req.Species...)
	for _, value := range species {
		if value < 1 || value > 493 {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("species entries are out of range")
		}
		if seen[value] {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("species entries must be distinct")
		}
		seen[value] = true
	}
	replay, err := validateTerminalReplay(req.Replay)
	if err != nil {
		return "", publicTrainerProfileInput{}, payload, err
	}
	payload = terminalVideoPayload{
		Schema:       terminalReplaySchema,
		Facility:     *req.Facility,
		Format:       *req.Format,
		Engine:       engineRef{ID: *req.Engine.ID, Version: *req.Engine.Version},
		Ruleset:      *req.Ruleset,
		Participants: participants,
		Species:      species,
		Replay:       replay,
	}
	return *req.PublicationID, *req.Profile, payload, nil
}

// --- publication storage ---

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

func (s *Server) terminalPublishPreamble(w http.ResponseWriter, r *http.Request, bodyLimit int64, upload bool) (principal, []byte, func(), bool) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return principal{}, nil, nil, false
	}
	if !s.requireEpoch(w, r) {
		return principal{}, nil, nil, false
	}
	if !s.normalAllowed(w, r, p) {
		return principal{}, nil, nil, false
	}
	release := func() {}
	if upload {
		select {
		case s.uploadSem <- struct{}{}:
		default:
			w.Header().Set("Retry-After", "5")
			s.writeError(w, r, newAPIError(http.StatusServiceUnavailable, "upload_busy", "too many uploads are in flight", true))
			return principal{}, nil, nil, false
		}
		release = func() { <-s.uploadSem }
	}
	rawBody, err := readRawBody(w, r, bodyLimit)
	if err != nil {
		release()
		s.writeError(w, r, err)
		return principal{}, nil, nil, false
	}
	return p, rawBody, release, true
}

func (s *Server) publishTerminalBox(w http.ResponseWriter, r *http.Request) {
	p, rawBody, release, ok := s.terminalPublishPreamble(w, r, defaultBodyLimit, false)
	if !ok {
		return
	}
	defer release()
	var req terminalBoxRequest
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	publicationID, profileInput, payload, err := validateTerminalBox(&req)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	budget := storageBudget(s.cfg.StorageBudgetBytes)
	requestHash := sha256.Sum256(rawBody)
	reply, writeErr := s.writeOnce(r.Context(), p, http.MethodPost, r.URL.Path, key, rawBody, receiptDomainOwned, func(tx *sql.Tx) (mutationReply, error) {
		ctx := r.Context()
		profile, profileErr := publicTrainerProfileTx(ctx, tx, p.accountID, profileInput)
		if profileErr != nil {
			return mutationReply{}, profileErr
		}
		existing, found, loadErr := loadTerminalPublicationTx(ctx, tx, publicationID)
		if loadErr != nil {
			return mutationReply{}, loadErr
		}
		if found {
			replayReply, handled, existErr := terminalExistingReply(existing, p, requestHash[:])
			if existErr != nil {
				return mutationReply{}, existErr
			}
			if handled {
				return replayReply, nil
			}
		}
		payload.Profile = profile
		canonical, encErr := json.Marshal(payload)
		if encErr != nil {
			return mutationReply{}, encErr
		}
		if len(canonical) > terminalPayloadMaxBytes {
			return mutationReply{}, payloadTooLargeError()
		}
		pub, insertErr := s.terminalInsertPublicationTx(ctx, tx, p, terminalKindBox, profile, canonical, requestHash[:], publicationID, terminalProjections{
			boxName:   payload.BoxName,
			category:  &payload.Category,
			wallpaper: &payload.Wallpaper,
		})
		if insertErr != nil {
			return mutationReply{}, insertErr
		}
		if quotaErr := s.checkQuotasTx(ctx, tx, p.accountID, budget); quotaErr != nil {
			return mutationReply{}, quotaErr
		}
		resp, respErr := terminalBoxResponseFromRow(pub)
		if respErr != nil {
			return mutationReply{}, respErr
		}
		body, encErr := encodeReply(resp)
		if encErr != nil {
			return mutationReply{}, encErr
		}
		return mutationReply{status: http.StatusCreated, body: body}, nil
	})
	s.writeMutationReply(w, r, reply, writeErr)
}

func (s *Server) publishTerminalDressUp(w http.ResponseWriter, r *http.Request) {
	p, rawBody, release, ok := s.terminalPublishPreamble(w, r, defaultBodyLimit, false)
	if !ok {
		return
	}
	defer release()
	var req terminalDressUpRequest
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	publicationID, profileInput, payload, err := validateTerminalDressUp(&req)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	budget := storageBudget(s.cfg.StorageBudgetBytes)
	requestHash := sha256.Sum256(rawBody)
	reply, writeErr := s.writeOnce(r.Context(), p, http.MethodPost, r.URL.Path, key, rawBody, receiptDomainOwned, func(tx *sql.Tx) (mutationReply, error) {
		ctx := r.Context()
		profile, profileErr := publicTrainerProfileTx(ctx, tx, p.accountID, profileInput)
		if profileErr != nil {
			return mutationReply{}, profileErr
		}
		existing, found, loadErr := loadTerminalPublicationTx(ctx, tx, publicationID)
		if loadErr != nil {
			return mutationReply{}, loadErr
		}
		if found {
			replayReply, handled, existErr := terminalExistingReply(existing, p, requestHash[:])
			if existErr != nil {
				return mutationReply{}, existErr
			}
			if handled {
				return replayReply, nil
			}
		}
		payload.Profile = profile
		canonical, encErr := json.Marshal(payload)
		if encErr != nil {
			return mutationReply{}, encErr
		}
		if len(canonical) > terminalPayloadMaxBytes {
			return mutationReply{}, payloadTooLargeError()
		}
		pub, insertErr := s.terminalInsertPublicationTx(ctx, tx, p, terminalKindDressUp, profile, canonical, requestHash[:], publicationID, terminalProjections{
			species:  &payload.Composition.Species,
			backdrop: &payload.Composition.Backdrop,
		})
		if insertErr != nil {
			return mutationReply{}, insertErr
		}
		if quotaErr := s.checkQuotasTx(ctx, tx, p.accountID, budget); quotaErr != nil {
			return mutationReply{}, quotaErr
		}
		resp, respErr := terminalDressUpResponseFromRow(pub)
		if respErr != nil {
			return mutationReply{}, respErr
		}
		body, encErr := encodeReply(resp)
		if encErr != nil {
			return mutationReply{}, encErr
		}
		return mutationReply{status: http.StatusCreated, body: body}, nil
	})
	s.writeMutationReply(w, r, reply, writeErr)
}

func (s *Server) publishTerminalVideo(w http.ResponseWriter, r *http.Request) {
	p, rawBody, release, ok := s.terminalPublishPreamble(w, r, terminalVideoBodyMaxBytes, true)
	if !ok {
		return
	}
	defer release()
	var req terminalVideoRequest
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	publicationID, profileInput, payload, err := validateTerminalVideo(&req)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	budget := storageBudget(s.cfg.StorageBudgetBytes)
	requestHash := sha256.Sum256(rawBody)
	reply, writeErr := s.writeOnce(r.Context(), p, http.MethodPost, r.URL.Path, key, rawBody, receiptDomainOwned, func(tx *sql.Tx) (mutationReply, error) {
		ctx := r.Context()
		profile, profileErr := publicTrainerProfileTx(ctx, tx, p.accountID, profileInput)
		if profileErr != nil {
			return mutationReply{}, profileErr
		}
		existing, found, loadErr := loadTerminalPublicationTx(ctx, tx, publicationID)
		if loadErr != nil {
			return mutationReply{}, loadErr
		}
		if found {
			replayReply, handled, existErr := terminalExistingReply(existing, p, requestHash[:])
			if existErr != nil {
				return mutationReply{}, existErr
			}
			if handled {
				return replayReply, nil
			}
		}
		payload.Profile = profile
		canonical, encErr := json.Marshal(payload)
		if encErr != nil {
			return mutationReply{}, encErr
		}
		if len(canonical) > terminalPayloadMaxBytes {
			return mutationReply{}, payloadTooLargeError()
		}
		var pub terminalPublicationRow
		var insertErr error
		for attempt := 0; attempt < 8; attempt++ {
			number, numErr := newTerminalVideoNumber()
			if numErr != nil {
				return mutationReply{}, numErr
			}
			// A colliding insert fails only that statement; the
			// retry keeps the whole publication in this one
			// transaction with a fresh number.
			pub, insertErr = s.terminalInsertPublicationTx(ctx, tx, p, terminalKindVideo, profile, canonical, requestHash[:], publicationID, terminalProjections{
				videoNumber:  number,
				facility:     payload.Facility,
				videoSpecies: payload.Species,
			})
			if insertErr == nil {
				break
			}
			if !isTerminalVideoNumberCollision(insertErr) {
				return mutationReply{}, insertErr
			}
		}
		if insertErr != nil {
			return mutationReply{}, insertErr
		}
		if quotaErr := s.checkQuotasTx(ctx, tx, p.accountID, budget); quotaErr != nil {
			return mutationReply{}, quotaErr
		}
		resp, respErr := terminalVideoResponseFromRow(pub)
		if respErr != nil {
			return mutationReply{}, respErr
		}
		body, encErr := encodeReply(resp)
		if encErr != nil {
			return mutationReply{}, encErr
		}
		return mutationReply{status: http.StatusCreated, body: body}, nil
	})
	s.writeMutationReply(w, r, reply, writeErr)
}

// --- public reads ---

type terminalHeader struct {
	PublicationID string               `json:"publication_id"`
	Kind          string               `json:"kind"`
	Profile       publicTrainerProfile `json:"profile"`
	VideoNumber   *string              `json:"video_number,omitempty"`
	BoxName       *string              `json:"box_name,omitempty"`
	Category      *int                 `json:"category,omitempty"`
	Wallpaper     *int                 `json:"wallpaper,omitempty"`
	Species       []int                `json:"species,omitempty"`
	Backdrop      *int                 `json:"backdrop,omitempty"`
	Facility      *string              `json:"facility,omitempty"`
	Views         string               `json:"views"`
	Saved         string               `json:"saved"`
	CreatedAt     string               `json:"created_at"`
}

type terminalListResponse struct {
	Entries   []terminalHeader `json:"entries"`
	NextAfter *string          `json:"next_after"`
}

func terminalHeaderFromRow(pub terminalPublicationRow, species []int) (terminalHeader, error) {
	profile, err := pub.profile()
	if err != nil {
		return terminalHeader{}, err
	}
	header := terminalHeader{
		PublicationID: pub.id,
		Kind:          pub.kind,
		Profile:       profile,
		Views:         strconv.FormatInt(pub.views, 10),
		Saved:         strconv.FormatInt(pub.saves, 10),
		CreatedAt:     formatUnix(pub.createdAt),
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
	if pub.wallpaper.Valid {
		value := int(pub.wallpaper.Int64)
		header.Wallpaper = &value
	}
	if pub.backdrop.Valid {
		value := int(pub.backdrop.Int64)
		header.Backdrop = &value
	}
	if pub.facility.Valid {
		value := pub.facility.String
		header.Facility = &value
	}
	if pub.kind == terminalKindVideo {
		header.Species = species
	} else if pub.kind == terminalKindDressUp && pub.species.Valid {
		header.Species = []int{int(pub.species.Int64)}
	}
	return header, nil
}

type terminalListQuery struct {
	kind       string
	sortMode   string
	limit      int64
	filterKey  string
	category   *int
	species    *int
	backdrop   *int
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

func (s *Server) parseTerminalListQuery(w http.ResponseWriter, r *http.Request, kind string) (terminalListQuery, bool) {
	values := r.URL.Query()
	query := terminalListQuery{kind: kind, sortMode: "recent", limit: defaultTerminalListLimit}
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
		if query.species, ok = parseIntFilter("species", 1, 493); !ok {
			return query, false
		}
		if query.backdrop, ok = parseIntFilter("backdrop", 0, terminalMaxBackdrop); !ok {
			return query, false
		}
	case terminalKindVideo:
		if query.species, ok = parseIntFilter("species", 1, 493); !ok {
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
	intPart("species", query.species)
	intPart("backdrop", query.backdrop)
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
func (s *Server) terminalVideoSpeciesByID(ctx context.Context, pubs []terminalPublicationRow) (map[string][]int, error) {
	speciesByID := map[string][]int{}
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
		var species int
		if scanErr := rows.Scan(&pubID, &species); scanErr != nil {
			return nil, scanErr
		}
		speciesByID[pubID] = append(speciesByID[pubID], species)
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
			args = append(args, *query.species)
		}
		if query.backdrop != nil {
			sqlQuery += " AND p.backdrop = ?"
			args = append(args, *query.backdrop)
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
			args = append(args, *query.species)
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
	var pubs []terminalPublicationRow
	var scanErr error
	for rows.Next() {
		pub, err := scanTerminalHeader(rows)
		if err != nil {
			scanErr = err
			break
		}
		pubs = append(pubs, pub)
	}
	rowErr := rows.Err()
	_ = rows.Close()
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
	speciesByID := map[string][]int{}
	if kind == terminalKindVideo && len(pubs) > 0 {
		var speciesErr error
		speciesByID, speciesErr = s.terminalVideoSpeciesByID(r.Context(), pubs)
		if speciesErr != nil {
			s.log.Error("list terminal video species failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", speciesErr.Error()))
			s.writeError(w, r, unavailableError())
			return
		}
	}
	out := terminalListResponse{Entries: []terminalHeader{}}
	for _, pub := range pubs {
		header, headerErr := terminalHeaderFromRow(pub, speciesByID[pub.id])
		if headerErr != nil {
			s.log.Error("list terminal publications projection failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", headerErr.Error()))
			s.writeError(w, r, unavailableError())
			return
		}
		out.Entries = append(out.Entries, header)
	}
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

func validTerminalVideoNumber(value string) bool {
	if len(value) != 12 {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

func (s *Server) getTerminalVideo(w http.ResponseWriter, r *http.Request, number string) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	if !validTerminalVideoNumber(number) {
		s.writeError(w, r, invalidRequest("video_number must be twelve decimal digits"))
		return
	}
	if !s.acquireDownloadSlot(w, r) {
		return
	}
	defer s.releaseDownloadSlot()
	pub, found, err := s.terminalVisiblePublication(r.Context(), "video_number", number, terminalKindVideo)
	if err != nil {
		s.log.Error("read terminal video failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if !found {
		s.writeError(w, r, notFoundError())
		return
	}
	resp, respErr := terminalVideoResponseFromRow(pub)
	if respErr != nil {
		s.log.Error("read terminal video decode failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", respErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	body, encErr := encodeReply(resp)
	if encErr != nil {
		s.log.Error("read terminal video encode failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", encErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if _, writeErr := w.Write(body); writeErr != nil {
		s.log.Error("write terminal video failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", writeErr.Error()))
	}
}

func (s *Server) listTerminalTopVideos(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	scope := r.URL.Query().Get("scope")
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
	var pubs []terminalPublicationRow
	var scanErr error
	for rows.Next() {
		pub, err := scanTerminalHeader(rows)
		if err != nil {
			scanErr = err
			break
		}
		pubs = append(pubs, pub)
	}
	rowErr := rows.Err()
	_ = rows.Close()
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
	speciesByID, speciesErr := s.terminalVideoSpeciesByID(r.Context(), pubs)
	if speciesErr != nil {
		s.log.Error("list top terminal video species failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", speciesErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	out := terminalListResponse{Entries: []terminalHeader{}}
	for _, pub := range pubs {
		header, headerErr := terminalHeaderFromRow(pub, speciesByID[pub.id])
		if headerErr != nil {
			s.log.Error("list top terminal videos projection failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", headerErr.Error()))
			s.writeError(w, r, unavailableError())
			return
		}
		out.Entries = append(out.Entries, header)
	}
	s.writeJSON(w, r, http.StatusOK, out)
}

// --- owner deletion, views, and saves ---

func (s *Server) deleteTerminalPublication(w http.ResponseWriter, r *http.Request, kind, column, value string) {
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
	if kind == terminalKindVideo {
		if !validTerminalVideoNumber(value) {
			s.writeError(w, r, invalidRequest("video_number must be twelve decimal digits"))
			return
		}
	} else if !canonicalUUID(value) {
		s.writeError(w, r, invalidRequest("publication_id must be a canonical UUID"))
		return
	}
	key := r.Header.Get("Idempotency-Key")
	reply, writeErr := s.writeOnce(r.Context(), p, http.MethodDelete, r.URL.Path, key, []byte("{}"), receiptFull, func(tx *sql.Tx) (mutationReply, error) {
		ctx := r.Context()
		row := tx.QueryRowContext(ctx,
			"SELECT "+terminalPublicationColumns+" FROM terminal_publications WHERE "+column+" = ? AND kind = ?",
			value, kind)
		pub, err := scanTerminalPublication(row)
		if errors.Is(err, sql.ErrNoRows) {
			return mutationReply{}, notFoundError()
		}
		if err != nil {
			return mutationReply{}, err
		}
		if pub.ownerID != p.accountID {
			return mutationReply{}, notFoundError()
		}
		if !pub.deletedAt.Valid {
			if _, execErr := tx.ExecContext(ctx,
				"UPDATE terminal_publications SET deleted_at = ? WHERE id = ?",
				s.now().Unix(), pub.id); execErr != nil {
				return mutationReply{}, execErr
			}
			pub.deletedAt = sql.NullInt64{Int64: s.now().Unix(), Valid: true}
		}
		body, encErr := encodeReply(map[string]any{
			"publication_id": pub.id,
			"deleted":        true,
		})
		if encErr != nil {
			return mutationReply{}, encErr
		}
		return mutationReply{status: http.StatusOK, body: body}, nil
	})
	s.writeMutationReply(w, r, reply, writeErr)
}

// terminalPublicationVisibleTx reports whether the publication
// is currently publicly visible: not deleted, not expired, and
// owned by an account that is not banned. Missing, deleted,
// expired, and banned-owned rows are indistinguishable to the
// caller and all read as not found.
func (s *Server) terminalPublicationVisibleTx(ctx context.Context, tx *sql.Tx, pub terminalPublicationRow) (bool, error) {
	var visible int
	err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM terminal_publications p
		 JOIN account_moderation m ON m.account_id = p.owner_account_id
		 WHERE p.id = ? AND p.deleted_at IS NULL AND p.expires_at > ? AND m.banned_at IS NULL`,
		pub.id, s.now().Unix()).Scan(&visible)
	if err != nil {
		return false, err
	}
	return visible > 0, nil
}

func (s *Server) recordTerminalMark(w http.ResponseWriter, r *http.Request, kind, column, value, viewKind string) {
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
	if kind == terminalKindVideo {
		if !validTerminalVideoNumber(value) {
			s.writeError(w, r, invalidRequest("video_number must be twelve decimal digits"))
			return
		}
	} else if !canonicalUUID(value) {
		s.writeError(w, r, invalidRequest("publication_id must be a canonical UUID"))
		return
	}
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if len(bytes.TrimSpace(rawBody)) == 0 {
		rawBody = []byte("{}")
	}
	var empty emptyRequest
	if err := decodeJSONBytes(rawBody, &empty); err != nil {
		s.writeError(w, r, err)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	budget := storageBudget(s.cfg.StorageBudgetBytes)
	reply, writeErr := s.writeOnce(r.Context(), p, http.MethodPost, r.URL.Path, key, rawBody, receiptFull, func(tx *sql.Tx) (mutationReply, error) {
		ctx := r.Context()
		row := tx.QueryRowContext(ctx,
			"SELECT "+terminalPublicationColumns+" FROM terminal_publications WHERE "+column+" = ? AND kind = ?",
			value, kind)
		pub, loadErr := scanTerminalPublication(row)
		if errors.Is(loadErr, sql.ErrNoRows) {
			return mutationReply{}, notFoundError()
		}
		if loadErr != nil {
			return mutationReply{}, loadErr
		}
		visible, visErr := s.terminalPublicationVisibleTx(ctx, tx, pub)
		if visErr != nil {
			return mutationReply{}, visErr
		}
		if !visible {
			return mutationReply{}, notFoundError()
		}
		mark := func() (mutationReply, error) {
			body, encErr := encodeReply(map[string]any{
				"publication_id": pub.id,
				"views":          strconv.FormatInt(pub.views, 10),
				"saved":          strconv.FormatInt(pub.saves, 10),
			})
			if encErr != nil {
				return mutationReply{}, encErr
			}
			return mutationReply{status: http.StatusOK, body: body}, nil
		}
		if viewKind == "view" && pub.ownerID == p.accountID {
			return mark()
		}
		var existing int
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM terminal_views WHERE publication_id = ? AND viewer_account_id = ? AND kind = ?",
			pub.id, p.accountID, viewKind).Scan(&existing); err != nil {
			return mutationReply{}, err
		}
		if existing > 0 {
			return mark()
		}
		if viewKind == "view" {
			var itemViews int64
			if err := tx.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM terminal_views WHERE publication_id = ? AND kind = 'view'",
				pub.id).Scan(&itemViews); err != nil {
				return mutationReply{}, err
			}
			if itemViews >= terminalMaxViewsPerItem {
				return mutationReply{}, quotaError("view limit reached for this publication")
			}
		}
		var viewerRows int64
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM terminal_views WHERE viewer_account_id = ?", p.accountID).Scan(&viewerRows); err != nil {
			return mutationReply{}, err
		}
		if viewerRows >= terminalMaxViewerRows {
			return mutationReply{}, quotaError("viewer row limit reached")
		}
		if err := s.checkPhysicalReserveFor(metadataGrowthHeadroom); err != nil {
			return mutationReply{}, err
		}
		if _, execErr := tx.ExecContext(ctx,
			"INSERT INTO terminal_views (publication_id, viewer_account_id, kind, created_at) VALUES (?, ?, ?, ?)",
			pub.id, p.accountID, viewKind, s.now().Unix()); execErr != nil {
			return mutationReply{}, execErr
		}
		counter := "views"
		if viewKind == "saved" {
			counter = "saves"
		}
		if _, execErr := tx.ExecContext(ctx,
			"UPDATE terminal_publications SET "+counter+" = "+counter+" + 1 WHERE id = ?", pub.id); execErr != nil {
			return mutationReply{}, execErr
		}
		if viewKind == "view" {
			pub.views++
		} else {
			pub.saves++
		}
		if quotaErr := s.checkQuotasTx(ctx, tx, p.accountID, budget); quotaErr != nil {
			return mutationReply{}, quotaErr
		}
		return mark()
	})
	s.writeMutationReply(w, r, reply, writeErr)
}

// runTerminalCleanup purges retained publications past their
// tombstone window and ranking rows past the retained weeks, in
// bounded batches. Visibility is decided at read time, so a
// purge only reclaims storage.
func (s *Server) runTerminalCleanup(ctx context.Context) {
	now := s.now().Unix()
	cutoff := now - int64(receiptRetention/time.Second)
	purgeable := `(deleted_at IS NOT NULL AND deleted_at < ?) OR expires_at < ?`
	stmts := []string{
		`DELETE FROM terminal_video_species WHERE publication_id IN
			(SELECT id FROM terminal_publications WHERE ` + purgeable + ` LIMIT 100)`,
		`DELETE FROM terminal_views WHERE publication_id IN
			(SELECT id FROM terminal_publications WHERE ` + purgeable + ` LIMIT 100)`,
		`DELETE FROM terminal_publications WHERE id IN
			(SELECT id FROM terminal_publications WHERE ` + purgeable + ` LIMIT 100)`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt, cutoff, cutoff); err != nil {
			s.log.Debug("terminal cleanup batch failed", slog.String("error", err.Error()))
		}
	}
	week, ok := terminalWeekFor(s.now())
	if !ok {
		return
	}
	oldestRetained := week - 3
	if oldestRetained <= 0 {
		return
	}
	if _, err := s.db.ExecContext(ctx,
		"DELETE FROM terminal_rankings WHERE rowid IN (SELECT rowid FROM terminal_rankings WHERE week < ? LIMIT 100)",
		oldestRetained); err != nil {
		s.log.Debug("terminal ranking cleanup batch failed", slog.String("error", err.Error()))
	}
}
