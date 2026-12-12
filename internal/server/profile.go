package server

import (
	"context"
	"database/sql"
)

// The shared public trainer profile: one wire shape, one
// validation owner, and one transaction-local attribution rule
// for every feature that displays a trainer publicly (GTS
// listings, Global Terminal publications and rankings, Battle
// Tower teams). Feature storage models stay separate; the
// profile contract does not. The supported game/language
// vocabularies live here because every profile consumer shares
// them, not because the gift catalog owns them.

var supportedLanguages = map[string]bool{
	"eng": true, "jpn": true, "kor": true, "fre": true,
	"ger": true, "ita": true, "spa": true,
}

var supportedGames = map[string]bool{
	"heartgold": true, "soulsilver": true,
}

// validTerminalName bounds a display name by Unicode scalars and
// rejects control and bidirectional-control code points. Names
// are preserved verbatim after validation and are never case
// normalized; clients must escape them when rendering.
func validTerminalName(value string, minimum, maximum int) bool {
	return validTextRunes(value, minimum, maximum, true)
}

const (
	terminalSpeciesMin = 1
	terminalSpeciesMax = 493
)

// reqIntRange returns the dereferenced value when the pointer is
// present and within [lo, hi], otherwise an invalid-request error
// carrying msg verbatim.
func reqIntRange(p *int, lo, hi int, msg string) (int, error) {
	if p == nil || *p < lo || *p > hi {
		return 0, invalidRequest(msg)
	}
	return *p, nil
}

// reqString returns the dereferenced value when the pointer is
// present, otherwise an invalid-request error carrying msg verbatim.
func reqString(p *string, msg string) (string, error) {
	if p == nil {
		return "", invalidRequest(msg)
	}
	return *p, nil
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
	if !supportedGames[*req.GameID] {
		return out, invalidRequest("profile game_id is not supported")
	}
	if !validTerminalName(*req.TrainerName, 1, 32) {
		return out, invalidRequest("profile trainer_name is malformed")
	}
	if !validOnlineIdentifier(*req.AvatarID) {
		return out, invalidRequest("profile avatar_id is malformed")
	}
	if !supportedLanguages[*req.Language] {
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
	state, err := loadModerationTx(ctx, tx, accountID)
	if err != nil {
		return publicTrainerProfile{}, err
	}
	if state.banned() {
		return publicTrainerProfile{}, invalidCredentialsError()
	}
	profile.ReportRef = state.reportRef
	return profile, nil
}
