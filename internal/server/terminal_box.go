package server

// --- box snapshots ---

type terminalBoxSlotIn struct {
	Species  *qualifiedRefInput `json:"species"`
	Form     *qualifiedRefInput `json:"form"`
	Shiny    *bool              `json:"shiny"`
	IsEgg    *bool              `json:"is_egg"`
	Nickname *string            `json:"nickname"`
	OTName   *string            `json:"ot_name"`
	Gender   *string            `json:"gender"`
}

type terminalBoxSlot struct {
	Species  qualifiedRef `json:"species"`
	Form     qualifiedRef `json:"form"`
	Shiny    bool         `json:"shiny"`
	IsEgg    bool         `json:"is_egg"`
	Nickname string       `json:"nickname"`
	OTName   string       `json:"ot_name"`
	Gender   string       `json:"gender"`
}

type terminalBoxPayload struct {
	Schema               string               `json:"schema"`
	Profile              publicTrainerProfile `json:"profile"`
	BoxName              string               `json:"box_name"`
	Category             int                  `json:"category"`
	Wallpaper            qualifiedRef         `json:"wallpaper"`
	Slots                []*terminalBoxSlot   `json:"slots"`
	RequiredCapabilities []string             `json:"required_capabilities"`
}

type terminalBoxRequest struct {
	PublicationID        *string                    `json:"publication_id"`
	Profile              *publicTrainerProfileInput `json:"profile"`
	BoxName              *string                    `json:"box_name"`
	Category             *int                       `json:"category"`
	Wallpaper            *qualifiedRefInput         `json:"wallpaper"`
	Slots                []*terminalBoxSlotIn       `json:"slots"`
	RequiredCapabilities []string                   `json:"required_capabilities"`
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

// checkBaseWallpaper applies the base wallpaper gap to a
// validated reference; non-base namespaces carry no gap rule.
func checkBaseWallpaper(ref qualifiedRef) error {
	if ref.Namespace != "gen4" {
		return nil
	}
	value, ok := parseDecimalString(ref.ID)
	if !ok || !validTerminalWallpaper(int(value)) {
		return invalidRequest("wallpaper is not a defined wallpaper")
	}
	return nil
}

// validateTerminalWallpaperRef validates a wallpaper reference,
// applying the base wallpaper gap only to the base namespace.
func validateTerminalWallpaperRef(in *qualifiedRefInput) (qualifiedRef, error) {
	ref, err := validateQualifiedRef(in, 0, 39, true)
	if err != nil {
		return ref, err
	}
	if err := checkBaseWallpaper(ref); err != nil {
		return qualifiedRef{}, err
	}
	return ref, nil
}

// parseTerminalWallpaperKey validates one stored or queried
// wallpaper key with the same base gap rule.
func parseTerminalWallpaperKey(value string) (qualifiedRef, error) {
	ref, err := parseQualifiedRefKey(value, 0, 39, true)
	if err != nil {
		return ref, err
	}
	if err := checkBaseWallpaper(ref); err != nil {
		return qualifiedRef{}, err
	}
	return ref, nil
}

func validateTerminalBox(req *terminalBoxRequest) (string, publicTrainerProfileInput, terminalBoxPayload, error) {
	var payload terminalBoxPayload
	if req == nil || req.PublicationID == nil || req.Profile == nil || req.BoxName == nil ||
		req.Category == nil || req.Wallpaper == nil || req.Slots == nil || req.RequiredCapabilities == nil {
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
	required, reqErr := validateCapabilitySet(req.RequiredCapabilities, maxCapabilities)
	if reqErr != nil {
		return "", publicTrainerProfileInput{}, payload, reqErr
	}
	wallpaper, wallpaperErr := validateTerminalWallpaperRef(req.Wallpaper)
	if wallpaperErr != nil {
		return "", publicTrainerProfileInput{}, payload, wallpaperErr
	}
	if err := requireRefCapability(wallpaper, required); err != nil {
		return "", publicTrainerProfileInput{}, payload, err
	}
	if len(req.Slots) != 30 {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("slots must hold exactly thirty entries")
	}
	payload = terminalBoxPayload{
		Schema:               terminalBoxSchema,
		BoxName:              *req.BoxName,
		Category:             category,
		Wallpaper:            wallpaper,
		RequiredCapabilities: required,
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
		species, speciesErr := validateQualifiedRef(slotIn.Species, terminalSpeciesMin, terminalSpeciesMax, false)
		if speciesErr != nil {
			return "", publicTrainerProfileInput{}, payload, speciesErr
		}
		if err := requireRefCapability(species, required); err != nil {
			return "", publicTrainerProfileInput{}, payload, err
		}
		form, formErr := validateQualifiedRef(slotIn.Form, 1, 31, true)
		if formErr != nil {
			return "", publicTrainerProfileInput{}, payload, formErr
		}
		if err := requireRefCapability(form, required); err != nil {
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
