package server

import (
	"net/http"
	"slices"
)

// engineRef identifies one explicit battle engine implementation and
// version. It is a compatibility declaration, never a capability.
type engineRef struct {
	ID      string `json:"id"`
	Version string `json:"version"`
}

// advertisement is one participant's declared compatibility posture.
type advertisement struct {
	Engine           *engineRef        `json:"engine"`
	Capabilities     map[string]string `json:"capabilities"`
	AcceptedRulesets []string          `json:"accepted_rulesets"`
}

// agreementParticipant is one seat's negotiated topology lane.
type agreementParticipant struct {
	Seat     int   `json:"seat"`
	Side     *int  `json:"side"`
	Battlers []int `json:"battlers"`
}

// agreement is the negotiated outcome shared by every controller.
type agreement struct {
	Engine       *engineRef             `json:"engine"`
	Ruleset      string                 `json:"ruleset"`
	Capabilities map[string]string      `json:"capabilities"`
	Participants []agreementParticipant `json:"participants"`
}

const (
	maxCapabilities    = 128
	maxAcceptedRuleset = 16
)

var capabilityStates = map[string]bool{
	"supported": true,
	"active":    true,
	"required":  true,
}

// validOnlineIdentifier accepts the shared opaque identifier grammar:
// an alphanumeric first character followed by alphanumerics and
// . _ : @ / - up to 96 characters.
func validOnlineIdentifier(value string) bool {
	if len(value) < 1 || len(value) > 96 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		isAlnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if i == 0 {
			if !isAlnum {
				return false
			}
			continue
		}
		if isAlnum || c == ':' || c == '.' || c == '_' || c == '/' || c == '@' || c == '-' {
			continue
		}
		return false
	}
	return true
}

// validateAdvertisement checks one detached advertisement without
// interpreting any identifier.
func validateAdvertisement(ad advertisement) error {
	if ad.Engine != nil {
		if !validOnlineIdentifier(ad.Engine.ID) || !validOnlineIdentifier(ad.Engine.Version) {
			return invalidRequest("engine id and version must be valid identifiers")
		}
	}
	if len(ad.Capabilities) > maxCapabilities {
		return invalidRequest("too many capabilities")
	}
	for name, state := range ad.Capabilities {
		if !validOnlineIdentifier(name) {
			return invalidRequest("capability names must be valid identifiers")
		}
		if !capabilityStates[state] {
			return invalidRequest("capability state must be supported, active, or required")
		}
	}
	if len(ad.AcceptedRulesets) < 1 || len(ad.AcceptedRulesets) > maxAcceptedRuleset {
		return invalidRequest("accepted_rulesets must contain between 1 and 16 identifiers")
	}
	seen := map[string]bool{}
	for _, ruleset := range ad.AcceptedRulesets {
		if !validOnlineIdentifier(ruleset) {
			return invalidRequest("ruleset identifiers are invalid")
		}
		if seen[ruleset] {
			return invalidRequest("accepted_rulesets must be distinct")
		}
		seen[ruleset] = true
	}
	return nil
}

// cloneStringMap copies m, preserving nil.
func cloneStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for key, value := range m {
		out[key] = value
	}
	return out
}

func cloneAdvertisement(ad advertisement) advertisement {
	return advertisement{
		Engine:           cloneEngineRef(ad.Engine),
		Capabilities:     cloneStringMap(ad.Capabilities),
		AcceptedRulesets: slices.Clone(ad.AcceptedRulesets),
	}
}

func cloneEngineRef(engine *engineRef) *engineRef {
	if engine == nil {
		return nil
	}
	copyEngine := *engine
	return &copyEngine
}

// facilityKind identifies one facility/kind pair in the closed
// format matrix.
type facilityKind struct {
	facility string
	kind     string
}

// formatSpec is the single source for one format: whether it is a
// cooperative frontier format, the controller count for each
// supported facility/kind pair, and the fixed topology template.
// A dynamic format (trade) instead generates one no-side
// participant per requested seat.
type formatSpec struct {
	frontier   bool
	capacities map[facilityKind]int
	topology   []agreementParticipant
	dynamic    bool
}

var formatSpecs = map[string]formatSpec{
	"trade": {
		capacities: map[facilityKind]int{
			{facility: "union_room", kind: "trade"}: 2,
			{facility: "wifi_club", kind: "trade"}:  2,
		},
		dynamic: true,
	},
	"single": {
		capacities: map[facilityKind]int{
			{facility: "union_room", kind: "battle"}: 2,
			{facility: "wifi_club", kind: "battle"}:  2,
			{facility: "colosseum", kind: "battle"}:  2,
		},
		topology: []agreementParticipant{
			{Seat: 0, Side: intPtr(0), Battlers: []int{0}},
			{Seat: 1, Side: intPtr(1), Battlers: []int{1}},
		},
	},
	"double": {
		capacities: map[facilityKind]int{
			{facility: "wifi_club", kind: "battle"}: 2,
			{facility: "colosseum", kind: "battle"}: 2,
		},
		topology: []agreementParticipant{
			{Seat: 0, Side: intPtr(0), Battlers: []int{0, 2}},
			{Seat: 1, Side: intPtr(1), Battlers: []int{1, 3}},
		},
	},
	"mix": {
		capacities: map[facilityKind]int{
			{facility: "colosseum", kind: "battle"}: 2,
		},
		topology: []agreementParticipant{
			{Seat: 0, Side: intPtr(0), Battlers: []int{0}},
			{Seat: 1, Side: intPtr(1), Battlers: []int{1}},
		},
	},
	"flat_single": {
		capacities: map[facilityKind]int{
			{facility: "colosseum", kind: "battle"}: 2,
		},
		topology: []agreementParticipant{
			{Seat: 0, Side: intPtr(0), Battlers: []int{0}},
			{Seat: 1, Side: intPtr(1), Battlers: []int{1}},
		},
	},
	"flat_double": {
		capacities: map[facilityKind]int{
			{facility: "colosseum", kind: "battle"}: 2,
		},
		topology: []agreementParticipant{
			{Seat: 0, Side: intPtr(0), Battlers: []int{0, 2}},
			{Seat: 1, Side: intPtr(1), Battlers: []int{1, 3}},
		},
	},
	"multi": {
		capacities: map[facilityKind]int{
			{facility: "colosseum", kind: "battle"}: 4,
		},
		topology: []agreementParticipant{
			{Seat: 0, Side: intPtr(0), Battlers: []int{0}},
			{Seat: 1, Side: intPtr(1), Battlers: []int{1}},
			{Seat: 2, Side: intPtr(0), Battlers: []int{2}},
			{Seat: 3, Side: intPtr(1), Battlers: []int{3}},
		},
	},
	"tower": {
		frontier: true,
		capacities: map[facilityKind]int{
			{facility: "wifi_club", kind: "frontier"}:       2,
			{facility: "battle_frontier", kind: "frontier"}: 2,
		},
		topology: []agreementParticipant{
			{Seat: 0, Side: intPtr(0), Battlers: []int{0}},
			{Seat: 1, Side: intPtr(0), Battlers: []int{2}},
		},
	},
	"factory_lv50": {
		frontier: true,
		capacities: map[facilityKind]int{
			{facility: "wifi_club", kind: "frontier"}:       2,
			{facility: "battle_frontier", kind: "frontier"}: 2,
		},
		topology: []agreementParticipant{
			{Seat: 0, Side: intPtr(0), Battlers: []int{0}},
			{Seat: 1, Side: intPtr(0), Battlers: []int{2}},
		},
	},
	"factory_open": {
		frontier: true,
		capacities: map[facilityKind]int{
			{facility: "wifi_club", kind: "frontier"}:       2,
			{facility: "battle_frontier", kind: "frontier"}: 2,
		},
		topology: []agreementParticipant{
			{Seat: 0, Side: intPtr(0), Battlers: []int{0}},
			{Seat: 1, Side: intPtr(0), Battlers: []int{2}},
		},
	},
	"hall": {
		frontier: true,
		capacities: map[facilityKind]int{
			{facility: "wifi_club", kind: "frontier"}:       2,
			{facility: "battle_frontier", kind: "frontier"}: 2,
		},
		topology: []agreementParticipant{
			{Seat: 0, Side: intPtr(0), Battlers: []int{0}},
			{Seat: 1, Side: intPtr(0), Battlers: []int{2}},
		},
	},
	"castle": {
		frontier: true,
		capacities: map[facilityKind]int{
			{facility: "wifi_club", kind: "frontier"}:       2,
			{facility: "battle_frontier", kind: "frontier"}: 2,
		},
		topology: []agreementParticipant{
			{Seat: 0, Side: intPtr(0), Battlers: []int{0}},
			{Seat: 1, Side: intPtr(0), Battlers: []int{2}},
		},
	},
	"arcade": {
		frontier: true,
		capacities: map[facilityKind]int{
			{facility: "wifi_club", kind: "frontier"}:       2,
			{facility: "battle_frontier", kind: "frontier"}: 2,
		},
		topology: []agreementParticipant{
			{Seat: 0, Side: intPtr(0), Battlers: []int{0}},
			{Seat: 1, Side: intPtr(0), Battlers: []int{2}},
		},
	},
}

// frontierFormats are the cooperative formats: every format has
// exactly two human controllers on the same side. It is derived
// from formatSpecs.
var frontierFormats = frontierFormatSet()

func frontierFormatSet() map[string]bool {
	out := map[string]bool{}
	for format, spec := range formatSpecs {
		if spec.frontier {
			out[format] = true
		}
	}
	return out
}

// formatCapacity is the closed facility/kind/format matrix. It
// returns the exact controller count or 0 for an unsupported
// combination.
func formatCapacity(facility, kind, format string) int {
	spec, ok := formatSpecs[format]
	if !ok {
		return 0
	}
	return spec.capacities[facilityKind{facility: facility, kind: kind}]
}

// topologyFor assigns ordered seats to fixed sides and battler
// lanes for one supported format.
func topologyFor(format string, count int) []agreementParticipant {
	spec, ok := formatSpecs[format]
	if !ok {
		return nil
	}
	if spec.dynamic {
		out := make([]agreementParticipant, count)
		for i := range out {
			out[i] = agreementParticipant{Seat: i, Battlers: []int{}}
		}
		return out
	}
	out := make([]agreementParticipant, len(spec.topology))
	for i, participant := range spec.topology {
		copied := agreementParticipant{Seat: participant.Seat, Battlers: slices.Clone(participant.Battlers)}
		if participant.Side != nil {
			copied.Side = intPtr(*participant.Side)
		}
		out[i] = copied
	}
	return out
}

func negotiationIncompatible(capability string) *apiError {
	err := newAPIError(http.StatusConflict, "negotiation_incompatible", "advertisements are incompatible", false)
	if capability != "" {
		err.Details["capability"] = capability
	}
	return err
}

// agreeEngine returns the shared battle engine. Battle engines
// must agree exactly; trade carries no engine.
func agreeEngine(kind string, ads []advertisement) (*engineRef, error) {
	if !kindIsBattleLike(kind) {
		return nil, nil
	}
	leader := ads[0].Engine
	if leader == nil {
		return nil, negotiationIncompatible("")
	}
	for _, ad := range ads[1:] {
		if ad.Engine == nil || ad.Engine.ID != leader.ID || ad.Engine.Version != leader.Version {
			return nil, negotiationIncompatible("")
		}
	}
	return cloneEngineRef(leader), nil
}

// negotiateCapabilities applies the capability truth table
// generalized to every member: a required capability must be
// present everywhere and is then selected as required; otherwise
// a capability present everywhere is selected only when some
// member marks it active or required. Keys are scanned in sorted
// order, so the first failing key is reported.
func negotiateCapabilities(ads []advertisement) (map[string]string, error) {
	keySet := map[string]bool{}
	for _, ad := range ads {
		for key := range ad.Capabilities {
			keySet[key] = true
		}
	}
	keys := make([]string, 0, len(keySet))
	for key := range keySet {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	selected := map[string]string{}
	for _, key := range keys {
		anyRequired := false
		anyActiveOrRequired := false
		missing := false
		for _, ad := range ads {
			state, present := ad.Capabilities[key]
			if !present {
				missing = true
				continue
			}
			if state == "required" {
				anyRequired = true
				anyActiveOrRequired = true
			} else if state == "active" {
				anyActiveOrRequired = true
			}
		}
		if anyRequired && missing {
			return nil, negotiationIncompatible(key)
		}
		if missing || !anyActiveOrRequired {
			continue
		}
		if anyRequired {
			selected[key] = "required"
		} else {
			selected[key] = "active"
		}
	}
	return selected, nil
}

// chooseRuleset returns the first ruleset in the leader's
// ordering that every participant accepts.
func chooseRuleset(ads []advertisement) (string, error) {
	for _, candidate := range ads[0].AcceptedRulesets {
		shared := true
		for _, ad := range ads[1:] {
			if !slices.Contains(ad.AcceptedRulesets, candidate) {
				shared = false
				break
			}
		}
		if shared {
			return candidate, nil
		}
	}
	return "", newAPIError(http.StatusConflict, "no_common_ruleset", "no accepted ruleset is common to every participant", false)
}

// negotiateSession is a pure function over detached advertisements.
// Error priority is engine agreement, then capabilities, then
// ruleset choice.
func negotiateSession(facility, kind, format string, ads []advertisement) (agreement, error) {
	capacity := formatCapacity(facility, kind, format)
	if capacity == 0 {
		return agreement{}, invalidRequest("unsupported facility, kind, and format combination")
	}
	if len(ads) != capacity {
		return agreement{}, invalidRequest("advertisement count does not match the format")
	}
	for _, ad := range ads {
		if err := validateAdvertisement(ad); err != nil {
			return agreement{}, err
		}
	}

	engine, err := agreeEngine(kind, ads)
	if err != nil {
		return agreement{}, err
	}

	selected, err := negotiateCapabilities(ads)
	if err != nil {
		return agreement{}, err
	}

	ruleset, err := chooseRuleset(ads)
	if err != nil {
		return agreement{}, err
	}

	participants := topologyFor(format, capacity)
	if len(participants) != capacity {
		return agreement{}, invalidRequest("unsupported format")
	}
	return agreement{
		Engine:       engine,
		Ruleset:      ruleset,
		Capabilities: selected,
		Participants: participants,
	}, nil
}

// validFacility reports whether the facility identifier is one of
// the supported facilities.
func validFacility(facility string) bool {
	return facility == "union_room" || facility == "wifi_club" || facility == "colosseum" || facility == "battle_frontier"
}
