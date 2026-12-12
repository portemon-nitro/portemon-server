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
	species, err := reqIntRange(c.Species, terminalSpeciesMin, terminalSpeciesMax, "composition species is out of range")
	if err != nil {
		return "", publicTrainerProfileInput{}, payload, err
	}
	form, err := reqIntRange(c.Form, 0, 31, "composition form is out of range")
	if err != nil {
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
	backdrop, err := reqIntRange(c.Backdrop, 0, terminalMaxBackdrop, "backdrop is not a defined backdrop")
	if err != nil {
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
		assetID, err := reqIntRange(accIn.AssetID, 0, terminalMaxAssetID, "accessory asset_id is not a defined accessory")
		if err != nil {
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
		bankID, err := reqIntRange(m.BankID, 0, terminalMaxMailBank, "message bank_id is not a defined message bank")
		if err != nil {
			return "", publicTrainerProfileInput{}, payload, err
		}
		messageID, err := reqIntRange(m.MessageID, 0, 255, "message_id is out of range")
		if err != nil {
			return "", publicTrainerProfileInput{}, payload, err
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
		composition.Message = &terminalMessage{BankID: bankID, MessageID: messageID, WordIDs: words}
	}
	payload = terminalDressUpPayload{Schema: terminalDressUpSchema, Composition: composition}
	return *req.PublicationID, *req.Profile, payload, nil
}
