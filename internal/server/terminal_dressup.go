package server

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
	AssetID qualifiedRef `json:"asset_id"`
	X       int          `json:"x"`
	Y       int          `json:"y"`
	Z       int          `json:"z"`
}

type terminalMessage struct {
	BankID    qualifiedRef   `json:"bank_id"`
	MessageID qualifiedRef   `json:"message_id"`
	WordIDs   []qualifiedRef `json:"word_ids"`
}

type terminalComposition struct {
	Species         qualifiedRef        `json:"species"`
	Form            qualifiedRef        `json:"form"`
	Shiny           bool                `json:"shiny"`
	Gender          string              `json:"gender"`
	PokemonName     string              `json:"pokemon_name"`
	OTName          string              `json:"ot_name"`
	PokemonPosition terminalPosition    `json:"pokemon_position"`
	Backdrop        qualifiedRef        `json:"backdrop"`
	Accessories     []terminalAccessory `json:"accessories"`
	Message         *terminalMessage    `json:"message"`
}

type terminalDressUpPayload struct {
	Schema               string               `json:"schema"`
	Profile              publicTrainerProfile `json:"profile"`
	Composition          terminalComposition  `json:"composition"`
	RequiredCapabilities []string             `json:"required_capabilities"`
}

type terminalPositionIn struct {
	X *int `json:"x"`
	Y *int `json:"y"`
	Z *int `json:"z"`
}

type terminalAccessoryIn struct {
	AssetID *qualifiedRefInput `json:"asset_id"`
	X       *int               `json:"x"`
	Y       *int               `json:"y"`
	Z       *int               `json:"z"`
}

type terminalMessageIn struct {
	BankID    *qualifiedRefInput   `json:"bank_id"`
	MessageID *qualifiedRefInput   `json:"message_id"`
	WordIDs   []*qualifiedRefInput `json:"word_ids"`
}

type terminalCompositionIn struct {
	Species         *qualifiedRefInput     `json:"species"`
	Form            *qualifiedRefInput     `json:"form"`
	Shiny           *bool                  `json:"shiny"`
	Gender          *string                `json:"gender"`
	PokemonName     *string                `json:"pokemon_name"`
	OTName          *string                `json:"ot_name"`
	PokemonPosition *terminalPositionIn    `json:"pokemon_position"`
	Backdrop        *qualifiedRefInput     `json:"backdrop"`
	Accessories     []*terminalAccessoryIn `json:"accessories"`
	Message         *terminalMessageIn     `json:"message"`
}

type terminalDressUpRequest struct {
	PublicationID        *string                    `json:"publication_id"`
	Profile              *publicTrainerProfileInput `json:"profile"`
	Composition          *terminalCompositionIn     `json:"composition"`
	RequiredCapabilities []string                   `json:"required_capabilities"`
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
	if req == nil || req.PublicationID == nil || req.Profile == nil || req.Composition == nil || req.RequiredCapabilities == nil {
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
	required, reqErr := validateCapabilitySet(req.RequiredCapabilities, maxCapabilities)
	if reqErr != nil {
		return "", publicTrainerProfileInput{}, payload, reqErr
	}
	require := func(ref qualifiedRef) error {
		return requireRefCapability(ref, required)
	}
	species, speciesErr := validateQualifiedRef(c.Species, terminalSpeciesMin, terminalSpeciesMax, false)
	if speciesErr != nil {
		return "", publicTrainerProfileInput{}, payload, speciesErr
	}
	if err := require(species); err != nil {
		return "", publicTrainerProfileInput{}, payload, err
	}
	form, formErr := validateQualifiedRef(c.Form, 1, 31, true)
	if formErr != nil {
		return "", publicTrainerProfileInput{}, payload, formErr
	}
	if err := require(form); err != nil {
		return "", publicTrainerProfileInput{}, payload, err
	}
	gender, err := reqString(c.Gender, "composition gender is not supported")
	if err != nil {
		return "", publicTrainerProfileInput{}, payload, err
	}
	if !gtsPreviewGenders[gender] {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("composition gender is not supported")
	}
	pokemonName, err := reqString(c.PokemonName, "composition names are malformed")
	if err != nil {
		return "", publicTrainerProfileInput{}, payload, err
	}
	otName, err := reqString(c.OTName, "composition names are malformed")
	if err != nil {
		return "", publicTrainerProfileInput{}, payload, err
	}
	if !validTerminalName(pokemonName, 0, 32) || !validTerminalName(otName, 0, 32) {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("composition names are malformed")
	}
	if c.PokemonPosition.X == nil || c.PokemonPosition.Y == nil || c.PokemonPosition.Z == nil ||
		!validTerminalPosition(*c.PokemonPosition.X, *c.PokemonPosition.Y, *c.PokemonPosition.Z) {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("pokemon_position is out of range")
	}
	backdrop, backdropErr := validateQualifiedRef(c.Backdrop, 1, terminalMaxBackdrop, true)
	if backdropErr != nil {
		return "", publicTrainerProfileInput{}, payload, backdropErr
	}
	if err := require(backdrop); err != nil {
		return "", publicTrainerProfileInput{}, payload, err
	}
	if len(c.Accessories) > terminalMaxAccessories {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("accessories exceed the fashion case limit")
	}
	composition := terminalComposition{
		Species:     species,
		Form:        form,
		Shiny:       *c.Shiny,
		Gender:      gender,
		PokemonName: pokemonName,
		OTName:      otName,
		PokemonPosition: terminalPosition{
			X: *c.PokemonPosition.X, Y: *c.PokemonPosition.Y, Z: *c.PokemonPosition.Z,
		},
		Backdrop:    backdrop,
		Accessories: []terminalAccessory{},
	}
	for _, accIn := range c.Accessories {
		if accIn == nil || accIn.AssetID == nil || accIn.X == nil || accIn.Y == nil || accIn.Z == nil {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("all accessory fields are required")
		}
		assetID, assetErr := validateQualifiedRef(accIn.AssetID, 1, terminalMaxAssetID, true)
		if assetErr != nil {
			return "", publicTrainerProfileInput{}, payload, assetErr
		}
		if err := require(assetID); err != nil {
			return "", publicTrainerProfileInput{}, payload, err
		}
		if !validTerminalPosition(*accIn.X, *accIn.Y, *accIn.Z) {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("accessory position is out of range")
		}
		composition.Accessories = append(composition.Accessories, terminalAccessory{
			AssetID: assetID, X: *accIn.X, Y: *accIn.Y, Z: *accIn.Z,
		})
	}
	if c.Message != nil {
		m := c.Message
		if m.BankID == nil || m.MessageID == nil || m.WordIDs == nil {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("all message fields are required")
		}
		bankID, bankErr := validateQualifiedRef(m.BankID, 1, terminalMaxMailBank, true)
		if bankErr != nil {
			return "", publicTrainerProfileInput{}, payload, bankErr
		}
		if err := require(bankID); err != nil {
			return "", publicTrainerProfileInput{}, payload, err
		}
		messageID, messageErr := validateQualifiedRef(m.MessageID, 1, 255, true)
		if messageErr != nil {
			return "", publicTrainerProfileInput{}, payload, messageErr
		}
		if err := require(messageID); err != nil {
			return "", publicTrainerProfileInput{}, payload, err
		}
		if len(m.WordIDs) > terminalMaxMailWords {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("a message holds at most two words")
		}
		words := make([]qualifiedRef, 0, len(m.WordIDs))
		for _, wordIn := range m.WordIDs {
			word, wordErr := validateQualifiedRef(wordIn, 1, 65535, true)
			if wordErr != nil {
				return "", publicTrainerProfileInput{}, payload, wordErr
			}
			if err := require(word); err != nil {
				return "", publicTrainerProfileInput{}, payload, err
			}
			words = append(words, word)
		}
		composition.Message = &terminalMessage{BankID: bankID, MessageID: messageID, WordIDs: words}
	}
	payload = terminalDressUpPayload{Schema: terminalDressUpSchema, Composition: composition, RequiredCapabilities: required}
	return *req.PublicationID, *req.Profile, payload, nil
}
