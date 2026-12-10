package server

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Pure negotiation tests over detached advertisements. The expected
// outcomes are derived from the compatibility rule directly: a
// capability required by any member must be present in every
// advertisement, a capability present everywhere is selected only
// when at least one member marks it active or required, battle
// engines must agree exactly, and the ruleset is the first entry in
// the leader's list that every member accepts.

func negAd(engineID, version string, caps map[string]string, rulesets ...string) advertisement {
	ad := advertisement{Capabilities: caps, AcceptedRulesets: rulesets}
	if engineID != "" {
		ad.Engine = &engineRef{ID: engineID, Version: version}
	}
	return ad
}

func negError(t *testing.T, err error) *apiError {
	t.Helper()
	if err == nil {
		t.Fatal("negotiation succeeded, want an error")
	}
	return asAPIError(err)
}

func selectedStatus(caps map[string]string, key string) (string, bool) {
	value, ok := caps[key]
	return value, ok
}

func TestNegotiationCapabilityTruthTable(t *testing.T) {
	statuses := []string{"", "supported", "active", "required"}
	capsFor := func(status string) map[string]string {
		if status == "" {
			return map[string]string{}
		}
		return map[string]string{"feat": status}
	}
	for _, a := range statuses {
		for _, b := range statuses {
			ads := []advertisement{
				negAd("engine", "1", capsFor(a), "rule"),
				negAd("engine", "1", capsFor(b), "rule"),
			}
			agreement, err := negotiateSession("colosseum", "battle", "single", ads)
			incompatible := (a == "required" && b == "") || (b == "required" && a == "")
			if incompatible {
				apiErr := negError(t, err)
				if apiErr.Code != "negotiation_incompatible" {
					t.Errorf("%s/%s: code = %q, want negotiation_incompatible", a, b, apiErr.Code)
				}
				if got := apiErr.Details["capability"]; got != "feat" {
					t.Errorf("%s/%s: capability detail = %q, want feat", a, b, got)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s/%s: unexpected error %v", a, b, err)
				continue
			}
			got, present := selectedStatus(agreement.Capabilities, "feat")
			bothPresent := a != "" && b != ""
			anyStrong := a == "active" || a == "required" || b == "active" || b == "required"
			if bothPresent && anyStrong {
				want := "active"
				if a == "required" || b == "required" {
					want = "required"
				}
				if !present || got != want {
					t.Errorf("%s/%s: selected = %q present=%v, want %q", a, b, got, present, want)
				}
			} else if present {
				t.Errorf("%s/%s: capability selected as %q, want it off (absent)", a, b, got)
			}
			if agreement.Ruleset != "rule" || agreement.Engine == nil || agreement.Engine.ID != "engine" {
				t.Errorf("%s/%s: agreement = %+v", a, b, agreement)
			}
		}
	}
}

func TestNegotiationFourMemberPermutations(t *testing.T) {
	base := []advertisement{
		negAd("engine", "1", map[string]string{"feat": "required", "common": "active"}, "rule"),
		negAd("engine", "1", map[string]string{"feat": "supported", "common": "supported"}, "rule"),
		negAd("engine", "1", map[string]string{"feat": "active", "common": "supported"}, "rule"),
		negAd("engine", "1", map[string]string{"feat": "required", "common": "required"}, "rule"),
	}
	// Every member order with the required capability present
	// everywhere selects it as required; member order beyond the
	// leader's ruleset preference changes nothing.
	permutations := [][]int{{0, 1, 2, 3}, {3, 2, 1, 0}, {1, 3, 0, 2}, {2, 0, 3, 1}}
	for _, order := range permutations {
		ads := make([]advertisement, 0, 4)
		for _, idx := range order {
			ads = append(ads, base[idx])
		}
		agreement, err := negotiateSession("colosseum", "battle", "multi", ads)
		if err != nil {
			t.Fatalf("order %v: %v", order, err)
		}
		if got, _ := selectedStatus(agreement.Capabilities, "feat"); got != "required" {
			t.Errorf("order %v: feat = %q, want required", order, got)
		}
		if got, present := selectedStatus(agreement.Capabilities, "common"); !present || got != "required" {
			t.Errorf("order %v: common = %q present=%v, want required (one member requires it)", order, got, present)
		}
	}

	// One absent required capability anywhere poisons every order.
	poison := slices.Clone(base)
	poison[2] = negAd("engine", "1", map[string]string{"common": "supported"}, "rule")
	for _, order := range permutations {
		ads := make([]advertisement, 0, 4)
		for _, idx := range order {
			ads = append(ads, poison[idx])
		}
		if _, err := negotiateSession("colosseum", "battle", "multi", ads); err == nil {
			t.Errorf("order %v: missing required capability negotiated", order)
		}
	}

	// Supported everywhere is off, not selected.
	supported := []advertisement{
		negAd("engine", "1", map[string]string{"feat": "supported"}, "rule"),
		negAd("engine", "1", map[string]string{"feat": "supported"}, "rule"),
	}
	agreement, err := negotiateSession("wifi_club", "battle", "double", supported)
	if err != nil {
		t.Fatal(err)
	}
	if _, present := selectedStatus(agreement.Capabilities, "feat"); present {
		t.Errorf("all-supported capability selected: %v", agreement.Capabilities)
	}
}

func TestNegotiationEngineRulesetAndPriority(t *testing.T) {
	// Battle engines must agree exactly in id and version.
	_, err := negotiateSession("colosseum", "battle", "single", []advertisement{
		negAd("engine", "1", nil, "rule"), negAd("engine", "2", nil, "rule"),
	})
	_ = negError(t, err)
	_, err = negotiateSession("colosseum", "battle", "single", []advertisement{
		negAd("engine", "1", nil, "rule"), negAd("other", "1", nil, "rule"),
	})
	_ = negError(t, err)
	_, err = negotiateSession("colosseum", "battle", "single", []advertisement{
		negAd("engine", "1", nil, "rule"), negAd("", "", nil, "rule"),
	})
	_ = negError(t, err)

	// Trade carries no battle engine: mixed declarations still
	// produce a null-engine agreement.
	agreement, err := negotiateSession("union_room", "trade", "trade", []advertisement{
		negAd("", "", nil, "gen4-trade-v1"), negAd("anything", "9", nil, "gen4-trade-v1"),
	})
	if err != nil {
		t.Fatalf("trade negotiation: %v", err)
	}
	if agreement.Engine != nil {
		t.Fatalf("trade agreement engine = %+v, want null", agreement.Engine)
	}

	// No shared ruleset is its own typed outcome.
	_, err = negotiateSession("wifi_club", "battle", "single", []advertisement{
		negAd("engine", "1", nil, "only-a"), negAd("engine", "1", nil, "only-b"),
	})
	if apiErr := negError(t, err); apiErr.Code != "no_common_ruleset" {
		t.Fatalf("disjoint rulesets code = %q, want no_common_ruleset", apiErr.Code)
	}

	// The leader's ordering breaks ruleset ties; permuting the
	// followers changes nothing, permuting the leader does.
	leaderAb := []advertisement{
		negAd("engine", "1", nil, "alpha", "beta"),
		negAd("engine", "1", nil, "beta", "alpha"),
	}
	agreement, err = negotiateSession("wifi_club", "battle", "single", leaderAb)
	if err != nil || agreement.Ruleset != "alpha" {
		t.Fatalf("leader-ordered ruleset = %q err=%v, want alpha", agreement.Ruleset, err)
	}
	swapped := []advertisement{leaderAb[1], leaderAb[0]}
	agreement, err = negotiateSession("wifi_club", "battle", "single", swapped)
	if err != nil || agreement.Ruleset != "beta" {
		t.Fatalf("swapped-leader ruleset = %q err=%v, want beta", agreement.Ruleset, err)
	}

	// Deterministic priority: engine before capabilities before
	// rulesets, and the lexically first missing required
	// capability is the one reported.
	_, err = negotiateSession("colosseum", "battle", "single", []advertisement{
		negAd("engine", "1", map[string]string{"zeta": "required", "alpha": "required"}, "only-a"),
		negAd("other", "9", map[string]string{}, "only-b"),
	})
	apiErr := negError(t, err)
	if apiErr.Details["capability"] != "" {
		t.Fatalf("engine failure carried capability %q, want none (engine wins)", apiErr.Details["capability"])
	}
	_, err = negotiateSession("colosseum", "battle", "single", []advertisement{
		negAd("engine", "1", map[string]string{"zeta": "required", "alpha": "required"}, "only-a"),
		negAd("engine", "1", map[string]string{}, "only-b"),
	})
	apiErr = negError(t, err)
	if apiErr.Details["capability"] != "alpha" {
		t.Fatalf("capability detail = %q, want lexically first missing required (alpha)", apiErr.Details["capability"])
	}
}

func TestNegotiationMatrixAndAdvertisementValidation(t *testing.T) {
	pair := []advertisement{negAd("engine", "1", nil, "rule"), negAd("engine", "1", nil, "rule")}
	illegal := []struct{ facility, kind, format string }{
		{"union_room", "battle", "double"},
		{"union_room", "battle", "multi"},
		{"union_room", "trade", "single"},
		{"wifi_club", "battle", "multi"},
		{"wifi_club", "battle", "mix"},
		{"wifi_club", "trade", "single"},
		{"colosseum", "trade", "trade"},
		{"colosseum", "battle", "trade"},
		{"nowhere", "battle", "single"},
		{"colosseum", "dance", "single"},
	}
	for _, tc := range illegal {
		if _, err := negotiateSession(tc.facility, tc.kind, tc.format, pair); err == nil {
			t.Errorf("%s %s %s negotiated, want rejection", tc.facility, tc.kind, tc.format)
		}
	}
	// Controller counts are exact: two ads cannot form a
	// four-controller session and four cannot form a pair.
	four := []advertisement{pair[0], pair[1], pair[0], pair[1]}
	if _, err := negotiateSession("colosseum", "battle", "multi", pair); err == nil {
		t.Error("pair ads formed a multi agreement")
	}
	if _, err := negotiateSession("colosseum", "battle", "single", four); err == nil {
		t.Error("four ads formed a single agreement")
	}

	badAds := map[string][]advertisement{
		"duplicate rulesets": {
			negAd("engine", "1", nil, "rule", "rule"), negAd("engine", "1", nil, "rule"),
		},
		"no rulesets": {
			negAd("engine", "1", nil), negAd("engine", "1", nil, "rule"),
		},
		"unknown capability status": {
			negAd("engine", "1", map[string]string{"feat": "enabled"}, "rule"), negAd("engine", "1", nil, "rule"),
		},
		"bad capability identifier": {
			negAd("engine", "1", map[string]string{"bad cap!": "supported"}, "rule"), negAd("engine", "1", nil, "rule"),
		},
		"bad ruleset identifier": {
			negAd("engine", "1", nil, "bad rule!"), negAd("engine", "1", nil, "rule"),
		},
		"empty engine version": {
			negAd("engine", "", nil, "rule"), negAd("engine", "", nil, "rule"),
		},
	}
	for name, ads := range badAds {
		if _, err := negotiateSession("colosseum", "battle", "single", ads); err == nil {
			t.Errorf("%s negotiated, want rejection", name)
		}
	}
	tooManyCaps := map[string]string{}
	for i := 0; i < 129; i++ {
		tooManyCaps["cap-"+strings.Repeat("0", i/10)+strings.Repeat("a", i%10)] = "supported"
	}
	if _, err := negotiateSession("colosseum", "battle", "single", []advertisement{
		negAd("engine", "1", tooManyCaps, "rule"), negAd("engine", "1", nil, "rule"),
	}); err == nil {
		t.Error("129 capabilities negotiated, want rejection at the bound")
	}
	tooManyRules := make([]string, 0, 17)
	for i := 0; i < 17; i++ {
		tooManyRules = append(tooManyRules, "rule-"+strings.Repeat("r", i+1))
	}
	if _, err := negotiateSession("colosseum", "battle", "single", []advertisement{
		negAd("engine", "1", nil, tooManyRules...), negAd("engine", "1", nil, "rule-1"),
	}); err == nil {
		t.Error("17 rulesets negotiated, want rejection at the bound")
	}
}

func TestNegotiationTopologyEveryFormat(t *testing.T) {
	topologyData, err := os.ReadFile(filepath.Join("..", "..", "testdata", "protocol", "online", "topology.json")) // #nosec G304 -- test-only fixture path
	if err != nil {
		t.Fatal(err)
	}
	var fixtures map[string][]struct {
		Seat     int   `json:"seat"`
		Side     *int  `json:"side"`
		Battlers []int `json:"battlers"`
	}
	decodeInto(t, topologyData, &fixtures)

	cases := []struct {
		facility, kind, format string
		ads                    []advertisement
	}{
		{"union_room", "battle", "single", pairAds("engine", "gen4-union-single")},
		{"wifi_club", "battle", "single", pairAds("engine", "gen4-wifi-single-free")},
		{"wifi_club", "battle", "double", pairAds("engine", "gen4-wifi-double-free")},
		{"colosseum", "battle", "single", pairAds("engine", "rule")},
		{"colosseum", "battle", "double", pairAds("engine", "rule")},
		{"colosseum", "battle", "mix", pairAds("engine", "rule")},
		{"colosseum", "battle", "flat_single", pairAds("engine", "rule")},
		{"colosseum", "battle", "flat_double", pairAds("engine", "rule")},
		{"colosseum", "battle", "multi", fourAds("engine", "rule")},
		{"union_room", "trade", "trade", pairAds("", "gen4-trade-v1")},
	}
	for _, tc := range cases {
		agreement, err := negotiateSession(tc.facility, tc.kind, tc.format, tc.ads)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.kind, tc.format, err)
			continue
		}
		want := fixtures[tc.format]
		if len(agreement.Participants) != len(want) {
			t.Fatalf("%s: seats = %+v, want %d", tc.format, agreement.Participants, len(want))
		}
		for i, seat := range agreement.Participants {
			w := want[i]
			if seat.Seat != w.Seat || !sameSide(seat.Side, w.Side) || !sameInts(seat.Battlers, w.Battlers) {
				t.Errorf("%s seat %d = %+v, want seat %d side %v battlers %v (fixture)",
					tc.format, i, seat, w.Seat, w.Side, w.Battlers)
			}
		}
	}
}

func pairAds(engineID, rule string) []advertisement {
	return []advertisement{
		negAd(engineID, engineVersion(engineID), nil, rule),
		negAd(engineID, engineVersion(engineID), nil, rule),
	}
}

func fourAds(engineID, rule string) []advertisement {
	out := make([]advertisement, 0, 4)
	for i := 0; i < 4; i++ {
		out = append(out, negAd(engineID, engineVersion(engineID), nil, rule))
	}
	return out
}

func engineVersion(engineID string) string {
	if engineID == "" {
		return ""
	}
	return "1"
}

func TestNegotiationAdvertisementFixtures(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "protocol", "online", "advertisements.json")) // #nosec G304 -- test-only fixture path
	if err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"ptd_", "ptr_", "ptp_"} {
		if strings.Contains(string(data), prefix) {
			t.Fatal("advertisement fixture contains credential-shaped material")
		}
	}
	var fixture struct {
		Pair      []advertisement `json:"pair"`
		Four      []advertisement `json:"four"`
		TradePair []advertisement `json:"trade_pair"`
	}
	decodeInto(t, data, &fixture)
	if len(fixture.Pair) != 2 || len(fixture.Four) != 4 || len(fixture.TradePair) != 2 {
		t.Fatalf("fixture sizes pair=%d four=%d trade=%d", len(fixture.Pair), len(fixture.Four), len(fixture.TradePair))
	}
	agreement, err := negotiateSession("wifi_club", "battle", "double", fixture.Pair)
	if err != nil {
		t.Fatal(err)
	}
	if agreement.Ruleset != "gen4-wifi-double-free" {
		t.Fatalf("fixture ruleset = %q, want the leader's first common rule", agreement.Ruleset)
	}
	if got, _ := selectedStatus(agreement.Capabilities, "hardcore"); got != "required" {
		t.Errorf("fixture hardcore = %q, want required", got)
	}
	if got, _ := selectedStatus(agreement.Capabilities, "voice"); got != "active" {
		t.Errorf("fixture voice = %q, want active (present everywhere, active somewhere)", got)
	}
	agreement, err = negotiateSession("colosseum", "battle", "multi", fixture.Four)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := selectedStatus(agreement.Capabilities, "hardcore"); got != "required" {
		t.Errorf("four-player hardcore = %q, want required", got)
	}
	agreement, err = negotiateSession("union_room", "trade", "trade", fixture.TradePair)
	if err != nil {
		t.Fatal(err)
	}
	if agreement.Engine != nil || agreement.Ruleset != "gen4-trade-v1" {
		t.Fatalf("trade fixture agreement = %+v", agreement)
	}
	var raw []any
	decoded, marshalErr := json.Marshal(fixture.Pair)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	decodeInto(t, decoded, &raw)
}
