package server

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
	category, err := reqIntRange(req.Category, 0, 5, "category is not a box display category")
	if err != nil {
		return "", publicTrainerProfileInput{}, payload, err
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
		Category:  category,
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
		species, err := reqIntRange(slotIn.Species, terminalSpeciesMin, terminalSpeciesMax, "slot species is out of range")
		if err != nil {
			return "", publicTrainerProfileInput{}, payload, err
		}
		form, err := reqIntRange(slotIn.Form, 0, 31, "slot form is out of range")
		if err != nil {
			return "", publicTrainerProfileInput{}, payload, err
		}
		nickname, err := reqString(slotIn.Nickname, "slot names are malformed")
		if err != nil {
			return "", publicTrainerProfileInput{}, payload, err
		}
		otName, err := reqString(slotIn.OTName, "slot names are malformed")
		if err != nil {
			return "", publicTrainerProfileInput{}, payload, err
		}
		if !validTerminalName(nickname, 0, 32) || !validTerminalName(otName, 0, 32) {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("slot names are malformed")
		}
		gender, err := reqString(slotIn.Gender, "slot gender is not supported")
		if err != nil {
			return "", publicTrainerProfileInput{}, payload, err
		}
		if !gtsPreviewGenders[gender] {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("slot gender is not supported")
		}
		payload.Slots = append(payload.Slots, &terminalBoxSlot{
			Species:  species,
			Form:     form,
			Shiny:    *slotIn.Shiny,
			IsEgg:    *slotIn.IsEgg,
			Nickname: nickname,
			OTName:   otName,
			Gender:   gender,
		})
	}
	return *req.PublicationID, *req.Profile, payload, nil
}
