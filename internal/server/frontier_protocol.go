package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
)

// Wire envelopes for the cooperative challenge barrier. The server
// validates the closed tagged descriptor shapes and compares the
// client-reported commitments; it never interprets the sealed
// facility decision bytes clients exchange through the release
// event.

const frontierChoiceSchemaName = "gen4-frontier-choice-v1"

var frontierCommonStages = map[string]bool{
	"lobby_party": true, "setup": true, "between_battles": true,
	"retire": true, "finish_round": true,
}

var frontierFacilityStages = map[string]map[string]bool{
	"tower":        {"tower_opponents": true},
	"factory_lv50": {"factory_rentals": true, "factory_swap": true},
	"factory_open": {"factory_rentals": true, "factory_swap": true},
	"hall":         {"hall_type": true},
	"castle":       {"castle_service": true},
	"arcade":       {"arcade_roulette": true},
}

func validFrontierStage(format, stage string) bool {
	if frontierCommonStages[stage] {
		return true
	}
	return frontierFacilityStages[format][stage]
}

func knownFrontierStage(stage string) bool {
	if frontierCommonStages[stage] {
		return true
	}
	for _, stages := range frontierFacilityStages {
		if stages[stage] {
			return true
		}
	}
	return false
}

// frontierNext is the canonical parsed form of one challenge
// barrier descriptor. Exactly one tagged variant is populated.
type frontierNext struct {
	Kind             string
	BatchID          string
	Stage            string
	RequiredSlots    []int
	ChoiceSchema     string
	DescriptorSHA256 string
	BattleID         string
	BattleIndex      string
	Result           string
}

func (n frontierNext) MarshalJSON() ([]byte, error) {
	switch n.Kind {
	case "decision":
		return json.Marshal(struct {
			Kind             string `json:"kind"`
			BatchID          string `json:"batch_id"`
			Stage            string `json:"stage"`
			RequiredSlots    []int  `json:"required_slots"`
			ChoiceSchema     string `json:"choice_schema"`
			DescriptorSHA256 string `json:"descriptor_sha256"`
		}{
			Kind:             n.Kind,
			BatchID:          n.BatchID,
			Stage:            n.Stage,
			RequiredSlots:    n.RequiredSlots,
			ChoiceSchema:     n.ChoiceSchema,
			DescriptorSHA256: n.DescriptorSHA256,
		})
	case "battle":
		return json.Marshal(struct {
			Kind             string `json:"kind"`
			BattleID         string `json:"battle_id"`
			BattleIndex      string `json:"battle_index"`
			DescriptorSHA256 string `json:"descriptor_sha256"`
		}{
			Kind:             n.Kind,
			BattleID:         n.BattleID,
			BattleIndex:      n.BattleIndex,
			DescriptorSHA256: n.DescriptorSHA256,
		})
	case "ended":
		return json.Marshal(struct {
			Kind             string `json:"kind"`
			Result           string `json:"result"`
			DescriptorSHA256 string `json:"descriptor_sha256"`
		}{
			Kind:             n.Kind,
			Result:           n.Result,
			DescriptorSHA256: n.DescriptorSHA256,
		})
	}
	return json.Marshal(struct {
		Kind string `json:"kind"`
	}{n.Kind})
}

func cloneFrontierNext(in frontierNext) frontierNext {
	out := in
	out.RequiredSlots = slices.Clone(in.RequiredSlots)
	return out
}

func frontierNextEqual(a, b frontierNext) bool {
	return a.Kind == b.Kind && a.BatchID == b.BatchID && a.Stage == b.Stage &&
		slices.Equal(a.RequiredSlots, b.RequiredSlots) &&
		a.ChoiceSchema == b.ChoiceSchema && a.DescriptorSHA256 == b.DescriptorSHA256 &&
		a.BattleID == b.BattleID && a.BattleIndex == b.BattleIndex && a.Result == b.Result
}

func commitCanonical(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// frontierDecisionCommitment commits to a decision descriptor over
// sorted keys with no whitespace, as the battle relay does.
func frontierDecisionCommitment(batchID, stage string, required []int) string {
	slots := make([]string, len(required))
	for i, seat := range required {
		slots[i] = fmt.Sprintf("%d", seat)
	}
	canonical := fmt.Sprintf(`{"batch_id":%q,"choice_schema":%q,"kind":"decision","required_slots":[%s],"stage":%q}`,
		batchID, frontierChoiceSchemaName, strings.Join(slots, ","), stage)
	return commitCanonical(canonical)
}

func frontierBattleCommitment(battleID, index string) string {
	canonical := fmt.Sprintf(`{"battle_id":%q,"battle_index":%q,"kind":"battle"}`, battleID, index)
	return commitCanonical(canonical)
}

func frontierEndedCommitment(result string) string {
	canonical := fmt.Sprintf(`{"kind":"ended","result":%q}`, result)
	return commitCanonical(canonical)
}

func descriptorShaField(fields map[string]jsontext.Value) (string, *apiError) {
	descriptor, err := rawStringField(fields, "descriptor_sha256")
	if err != nil {
		return "", err
	}
	if !validSHA256Hex(descriptor) {
		return "", invalidRequest("next descriptor_sha256 is invalid")
	}
	return descriptor, nil
}

func commitmentOK(got, want string) bool {
	return got == want
}

// parseFrontierNext validates one tagged descriptor syntactically.
// Facility-specific stage membership and challenge-bound index
// checks run in the barrier handler, before any mutation.
func parseFrontierNext(raw []byte) (frontierNext, *apiError) {
	fields := map[string]jsontext.Value{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return frontierNext{}, invalidRequest("next must be a JSON object")
	}
	kind, kindErr := rawStringField(fields, "kind")
	if kindErr != nil {
		return frontierNext{}, kindErr
	}
	switch kind {
	case "decision":
		if err := exactNextKeys(fields, "kind", "batch_id", "stage", "required_slots", "choice_schema", "descriptor_sha256"); err != nil {
			return frontierNext{}, err
		}
		batchID, err := rawStringField(fields, "batch_id")
		if err != nil {
			return frontierNext{}, err
		}
		if !validOnlineIdentifier(batchID) {
			return frontierNext{}, invalidRequest("next batch_id is invalid")
		}
		stage, err := rawStringField(fields, "stage")
		if err != nil {
			return frontierNext{}, err
		}
		if !knownFrontierStage(stage) {
			return frontierNext{}, invalidRequest("next stage is not supported")
		}
		schema, err := rawStringField(fields, "choice_schema")
		if err != nil {
			return frontierNext{}, err
		}
		if schema != frontierChoiceSchemaName {
			return frontierNext{}, invalidRequest("next choice_schema is not supported")
		}
		var slots []int
		if err := json.Unmarshal([]byte(fields["required_slots"]), &slots); err != nil {
			return frontierNext{}, invalidRequest("next required_slots must be integers")
		}
		if len(slots) == 0 {
			return frontierNext{}, invalidRequest("next required_slots must not be empty")
		}
		for i, seat := range slots {
			if seat < 0 || seat > 1 {
				return frontierNext{}, invalidRequest("next required_slots contains an out-of-range seat")
			}
			if i > 0 && seat <= slots[i-1] {
				return frontierNext{}, invalidRequest("next required_slots must be ascending and unique")
			}
		}
		descriptor, err := descriptorShaField(fields)
		if err != nil {
			return frontierNext{}, err
		}
		if !commitmentOK(descriptor, frontierDecisionCommitment(batchID, stage, slots)) {
			return frontierNext{}, invalidRequest("next descriptor_sha256 does not commit to the descriptor")
		}
		return frontierNext{
			Kind: kind, BatchID: batchID, Stage: stage, RequiredSlots: slots,
			ChoiceSchema: schema, DescriptorSHA256: descriptor,
		}, nil
	case "battle":
		if err := exactNextKeys(fields, "kind", "battle_id", "battle_index", "descriptor_sha256"); err != nil {
			return frontierNext{}, err
		}
		battleID, err := rawStringField(fields, "battle_id")
		if err != nil {
			return frontierNext{}, err
		}
		if !canonicalUUID(battleID) {
			return frontierNext{}, invalidRequest("next battle_id must be a canonical UUID")
		}
		index, err := rawStringField(fields, "battle_index")
		if err != nil {
			return frontierNext{}, err
		}
		if _, ok := parseDecimalString(index); !ok {
			return frontierNext{}, invalidRequest("next battle_index must be a canonical decimal string")
		}
		descriptor, err := descriptorShaField(fields)
		if err != nil {
			return frontierNext{}, err
		}
		if !commitmentOK(descriptor, frontierBattleCommitment(battleID, index)) {
			return frontierNext{}, invalidRequest("next descriptor_sha256 does not commit to the descriptor")
		}
		return frontierNext{
			Kind: kind, BattleID: battleID, BattleIndex: index, DescriptorSHA256: descriptor,
		}, nil
	case "ended":
		if err := exactNextKeys(fields, "kind", "result", "descriptor_sha256"); err != nil {
			return frontierNext{}, err
		}
		result, err := rawStringField(fields, "result")
		if err != nil {
			return frontierNext{}, err
		}
		if result != "completed" && result != "defeated" && result != "retired" {
			return frontierNext{}, invalidRequest("ended result is not supported")
		}
		descriptor, err := descriptorShaField(fields)
		if err != nil {
			return frontierNext{}, err
		}
		if !commitmentOK(descriptor, frontierEndedCommitment(result)) {
			return frontierNext{}, invalidRequest("next descriptor_sha256 does not commit to the descriptor")
		}
		return frontierNext{Kind: kind, Result: result, DescriptorSHA256: descriptor}, nil
	default:
		return frontierNext{}, invalidRequest("next kind is not supported")
	}
}

// frontierBoundaryReport is one human controller's committed
// report at a challenge barrier.
type frontierBoundaryReport struct {
	Seat        int
	StateSHA256 string
	RNGCalls    string
	Next        frontierNext
}

func frontierReportsEqual(a, b frontierBoundaryReport) bool {
	return a.StateSHA256 == b.StateSHA256 && a.RNGCalls == b.RNGCalls &&
		frontierNextEqual(a.Next, b.Next)
}

func cloneFrontierReports(reports []*frontierBoundaryReport) []*frontierBoundaryReport {
	out := make([]*frontierBoundaryReport, len(reports))
	for i, report := range reports {
		if report == nil {
			continue
		}
		copied := *report
		copied.Next = cloneFrontierNext(report.Next)
		out[i] = &copied
	}
	return out
}

// frontierReleasedBatch is the retained record of the most recent
// released choice batch, held only for exact retry acknowledgement.
type frontierReleasedBatch struct {
	Barrier int64
	BatchID string
	Choices []battleChoiceSlotWire
}
