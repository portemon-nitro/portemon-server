package server

import (
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
)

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
	Schema                 string                `json:"schema"`
	Profile                publicTrainerProfile  `json:"profile"`
	Facility               string                `json:"facility"`
	Format                 string                `json:"format"`
	Engine                 engineRef             `json:"engine"`
	Ruleset                string                `json:"ruleset"`
	Participants           []terminalParticipant `json:"participants"`
	Species                []qualifiedRef        `json:"species"`
	RequiredCapabilities   []string              `json:"required_capabilities"`
	SimulationCapabilities []string              `json:"simulation_capabilities"`
	Replay                 terminalStoredReplay  `json:"replay"`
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
	PublicationID          *string                    `json:"publication_id"`
	Profile                *publicTrainerProfileInput `json:"profile"`
	Facility               *string                    `json:"facility"`
	Format                 *string                    `json:"format"`
	Engine                 *terminalEngineIn          `json:"engine"`
	Ruleset                *string                    `json:"ruleset"`
	Participants           []*terminalParticipantIn   `json:"participants"`
	Species                []*qualifiedRefInput       `json:"species"`
	RequiredCapabilities   []string                   `json:"required_capabilities"`
	SimulationCapabilities []string                   `json:"simulation_capabilities"`
	Replay                 *terminalReplayIn          `json:"replay"`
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
		stateSHA256, err := reqString(batchIn.StateSHA256, "batch state_sha256 must be lowercase hex")
		if err != nil {
			return replay, err
		}
		if !validSHA256Hex(stateSHA256) {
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
			StateSHA256:   stateSHA256,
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
	finalStateSHA256, err := reqString(end.FinalStateSHA256, "replay final_state_sha256 must be lowercase hex")
	if err != nil {
		return replay, err
	}
	if !validSHA256Hex(finalStateSHA256) {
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
	replay.End = terminalReplayEnd{WinnerSide: winner, Reason: *end.Reason, FinalStateSHA256: finalStateSHA256}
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
		req.Species == nil || req.RequiredCapabilities == nil || req.SimulationCapabilities == nil || req.Replay == nil {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("all video fields are required")
	}
	if !canonicalUUID(*req.PublicationID) {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("publication_id must be a canonical UUID")
	}
	if _, err := validatePublicTrainerProfileInput(req.Profile); err != nil {
		return "", publicTrainerProfileInput{}, payload, err
	}
	facility, err := reqString(req.Facility, "facility is not supported")
	if err != nil {
		return "", publicTrainerProfileInput{}, payload, err
	}
	if !terminalVideoFacilities[facility] {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("facility is not supported")
	}
	format, err := reqString(req.Format, "format is not supported")
	if err != nil {
		return "", publicTrainerProfileInput{}, payload, err
	}
	if !terminalVideoFormats[format] {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("format is not supported")
	}
	engineID, err := reqString(req.Engine.ID, "engine id and version must be valid identifiers")
	if err != nil {
		return "", publicTrainerProfileInput{}, payload, err
	}
	engineVersion, err := reqString(req.Engine.Version, "engine id and version must be valid identifiers")
	if err != nil {
		return "", publicTrainerProfileInput{}, payload, err
	}
	if !validOnlineIdentifier(engineID) || !validOnlineIdentifier(engineVersion) {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("engine id and version must be valid identifiers")
	}
	ruleset, err := reqString(req.Ruleset, "ruleset is malformed")
	if err != nil {
		return "", publicTrainerProfileInput{}, payload, err
	}
	if !validOnlineIdentifier(ruleset) {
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
		trainerName, err := reqString(part.TrainerName, "participant trainer_name is malformed")
		if err != nil {
			return "", publicTrainerProfileInput{}, payload, err
		}
		if !validTerminalName(trainerName, 1, 32) {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("participant trainer_name is malformed")
		}
		avatarID, err := reqString(part.AvatarID, "participant avatar_id is malformed")
		if err != nil {
			return "", publicTrainerProfileInput{}, payload, err
		}
		if !validOnlineIdentifier(avatarID) {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("participant avatar_id is malformed")
		}
		side, err := reqIntRange(part.Side, 0, 1, "participant side must be 0 or 1")
		if err != nil {
			return "", publicTrainerProfileInput{}, payload, err
		}
		participants = append(participants, terminalParticipant{
			TrainerName: trainerName, AvatarID: avatarID, Side: side,
		})
	}
	required, reqErr := validateCapabilitySet(req.RequiredCapabilities, maxCapabilities)
	if reqErr != nil {
		return "", publicTrainerProfileInput{}, payload, reqErr
	}
	simulation, simErr := validateCapabilitySet(req.SimulationCapabilities, maxCapabilities)
	if simErr != nil {
		return "", publicTrainerProfileInput{}, payload, simErr
	}
	if len(req.Species) < 1 || len(req.Species) > terminalMaxVideoSpecies {
		return "", publicTrainerProfileInput{}, payload, invalidRequest("species must hold between one and twenty-four entries")
	}
	seen := map[string]bool{}
	species := make([]qualifiedRef, 0, len(req.Species))
	for _, speciesIn := range req.Species {
		ref, refErr := validateQualifiedRef(speciesIn, terminalSpeciesMin, terminalSpeciesMax, false)
		if refErr != nil {
			return "", publicTrainerProfileInput{}, payload, refErr
		}
		if err := requireRefCapability(ref, required); err != nil {
			return "", publicTrainerProfileInput{}, payload, err
		}
		key := ref.key()
		if seen[key] {
			return "", publicTrainerProfileInput{}, payload, invalidRequest("species entries must be distinct")
		}
		seen[key] = true
		species = append(species, ref)
	}
	sort.Slice(species, func(i, j int) bool { return species[i].key() < species[j].key() })
	replay, err := validateTerminalReplay(req.Replay)
	if err != nil {
		return "", publicTrainerProfileInput{}, payload, err
	}
	payload = terminalVideoPayload{
		Schema:                 terminalReplaySchema,
		Facility:               facility,
		Format:                 format,
		Engine:                 engineRef{ID: engineID, Version: engineVersion},
		Ruleset:                ruleset,
		Participants:           participants,
		Species:                species,
		RequiredCapabilities:   required,
		SimulationCapabilities: simulation,
		Replay:                 replay,
	}
	return *req.PublicationID, *req.Profile, payload, nil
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
