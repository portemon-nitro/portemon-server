package server

import (
	"net/http"
	"slices"
	"sort"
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

func cloneAdvertisement(ad advertisement) advertisement {
	out := advertisement{AcceptedRulesets: slices.Clone(ad.AcceptedRulesets)}
	if ad.Engine != nil {
		engine := *ad.Engine
		out.Engine = &engine
	}
	if ad.Capabilities != nil {
		out.Capabilities = make(map[string]string, len(ad.Capabilities))
		for key, value := range ad.Capabilities {
			out.Capabilities[key] = value
		}
	}
	return out
}

func cloneEngineRef(engine *engineRef) *engineRef {
	if engine == nil {
		return nil
	}
	copyEngine := *engine
	return &copyEngine
}

// frontierFormats are the cooperative formats: every format has
// exactly two human controllers on the same side.
var frontierFormats = map[string]bool{
	"tower": true, "factory_lv50": true, "factory_open": true,
	"hall": true, "castle": true, "arcade": true,
}

// formatCapacity is the closed facility/kind/format matrix. It
// returns the exact controller count or 0 for an unsupported
// combination.
func formatCapacity(facility, kind, format string) int {
	switch facility {
	case "union_room":
		if kind == "trade" && format == "trade" {
			return 2
		}
		if kind == "battle" && format == "single" {
			return 2
		}
	case "wifi_club":
		if kind == "trade" && format == "trade" {
			return 2
		}
		if kind == "battle" && (format == "single" || format == "double") {
			return 2
		}
		if kind == "frontier" && frontierFormats[format] {
			return 2
		}
	case "battle_frontier":
		if kind == "frontier" && frontierFormats[format] {
			return 2
		}
	case "colosseum":
		if kind != "battle" {
			return 0
		}
		switch format {
		case "single", "double", "mix", "flat_single", "flat_double":
			return 2
		case "multi":
			return 4
		}
	}
	return 0
}

// topologyFor assigns ordered seats to fixed sides and battler
// lanes for one supported format.
func topologyFor(format string, count int) []agreementParticipant {
	side := func(value int) *int { return &value }
	switch format {
	case "trade":
		out := make([]agreementParticipant, count)
		for i := range out {
			out[i] = agreementParticipant{Seat: i, Battlers: []int{}}
		}
		return out
	case "single", "mix", "flat_single":
		return []agreementParticipant{
			{Seat: 0, Side: side(0), Battlers: []int{0}},
			{Seat: 1, Side: side(1), Battlers: []int{1}},
		}
	case "double", "flat_double":
		return []agreementParticipant{
			{Seat: 0, Side: side(0), Battlers: []int{0, 2}},
			{Seat: 1, Side: side(1), Battlers: []int{1, 3}},
		}
	case "tower", "factory_lv50", "factory_open", "hall", "castle", "arcade":
		return []agreementParticipant{
			{Seat: 0, Side: side(0), Battlers: []int{0}},
			{Seat: 1, Side: side(0), Battlers: []int{2}},
		}
	case "multi":
		return []agreementParticipant{
			{Seat: 0, Side: side(0), Battlers: []int{0}},
			{Seat: 1, Side: side(1), Battlers: []int{1}},
			{Seat: 2, Side: side(0), Battlers: []int{2}},
			{Seat: 3, Side: side(1), Battlers: []int{3}},
		}
	}
	return nil
}

func negotiationIncompatible(capability string) *apiError {
	err := newAPIError(http.StatusConflict, "negotiation_incompatible", "advertisements are incompatible", false)
	if capability != "" {
		err.Details["capability"] = capability
	}
	return err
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

	// Battle engines must agree exactly; trade carries no engine.
	var engine *engineRef
	if kind == "battle" || kind == "frontier" {
		leader := ads[0].Engine
		if leader == nil {
			return agreement{}, negotiationIncompatible("")
		}
		for _, ad := range ads[1:] {
			if ad.Engine == nil || ad.Engine.ID != leader.ID || ad.Engine.Version != leader.Version {
				return agreement{}, negotiationIncompatible("")
			}
		}
		engine = cloneEngineRef(leader)
	}

	// Capability truth table generalized to every member: a
	// required capability must be present everywhere and is then
	// selected as required; otherwise a capability present
	// everywhere is selected only when some member marks it active
	// or required.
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
	sort.Strings(keys)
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
			return agreement{}, negotiationIncompatible(key)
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

	// The leader's ordering chooses among shared rulesets.
	ruleset := ""
	for _, candidate := range ads[0].AcceptedRulesets {
		shared := true
		for _, ad := range ads[1:] {
			if !slices.Contains(ad.AcceptedRulesets, candidate) {
				shared = false
				break
			}
		}
		if shared {
			ruleset = candidate
			break
		}
	}
	if ruleset == "" {
		return agreement{}, newAPIError(http.StatusConflict, "no_common_ruleset", "no accepted ruleset is common to every participant", false)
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
