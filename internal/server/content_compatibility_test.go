package server

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// TestContentCompatibilitySQLiteSubsetMatching proves, against a real
// SQLite file, that the canonical capability-subset query shape
// (json_each anti-join with bound parameters and binary collation)
// admits a record exactly when every required capability is in the
// supported set: no implied generation, prefix, or case-insensitive
// match, and the empty requirement set matches an empty supported set.
func TestContentCompatibilitySQLiteSubsetMatching(t *testing.T) {
	db := initDBAt(t, t.TempDir())
	defer mustClose(t, db)
	ctx := context.Background()

	if _, err := db.ExecContext(ctx, `
		CREATE TABLE capability_probe_rows (
			label TEXT PRIMARY KEY,
			required_capabilities_json TEXT NOT NULL CHECK (
				length(required_capabilities_json) BETWEEN 2 AND 4096
				AND json_valid(required_capabilities_json)
				AND json_type(required_capabilities_json) = 'array'
				AND json_array_length(required_capabilities_json) <= 128)
		)`); err != nil {
		t.Fatalf("create probe table: %v", err)
	}

	rows := []struct {
		label string
		caps  []string
	}{
		{"base-only", []string{}},
		{"gen5-only", []string{"species.gen5@1"}},
		{"gen5-and-custom", []string{"species.aurora@1", "species.gen5@1"}},
		{"gen9-only", []string{"species.gen9@1"}},
		{"gen5-and-gen9", []string{"species.gen5@1", "species.gen9@1"}},
		{"gen5-longer-token", []string{"species.gen5@1x"}},
		{"gen5-different-case", []string{"Species.Gen5@1"}},
		{"aurora-qualified-key", []string{"species.aurora@1:494"}},
	}
	for _, row := range rows {
		encoded, err := json.Marshal(row.caps)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx,
			"INSERT INTO capability_probe_rows (label, required_capabilities_json) VALUES (?, ?)",
			row.label, string(encoded)); err != nil {
			t.Fatalf("insert %s: %v", row.label, err)
		}
	}

	// Stored JSON that is not a bounded array is refused by the
	// same guard shape the schema carries.
	oversized := make([]string, 129)
	for i := range oversized {
		oversized[i] = fmt.Sprintf("cap%03d", i)
	}
	oversizedJSON, err := json.Marshal(oversized)
	if err != nil {
		t.Fatal(err)
	}
	for name, stored := range map[string]string{
		"not json":         `not-json`,
		"object not array": `{"capability":"species.gen5@1"}`,
		"trailing comma":   `["species.gen5@1",]`,
		"too many entries": string(oversizedJSON),
	} {
		if _, err := db.ExecContext(ctx,
			"INSERT INTO capability_probe_rows (label, required_capabilities_json) VALUES (?, ?)",
			"invalid-"+name, stored); err == nil {
			t.Errorf("stored %s (%q) was accepted, want CHECK refusal", name, stored)
		}
	}

	subsetQuery := `
		SELECT label FROM capability_probe_rows AS row
		WHERE NOT EXISTS (
			SELECT 1 FROM json_each(row.required_capabilities_json) AS req
			WHERE NOT EXISTS (
				SELECT 1 FROM json_each(?) AS have
				WHERE have.value = req.value COLLATE BINARY))
		ORDER BY label ASC`
	admitted := func(t *testing.T, supported []string) []string {
		t.Helper()
		if supported == nil {
			supported = []string{}
		}
		encoded, err := json.Marshal(supported)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := db.QueryContext(ctx, subsetQuery, string(encoded))
		if err != nil {
			t.Fatalf("subset query for %s: %v", encoded, err)
		}
		defer func() { _ = rows.Close() }()
		var labels []string
		for rows.Next() {
			var label string
			if err := rows.Scan(&label); err != nil {
				t.Fatal(err)
			}
			labels = append(labels, label)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return labels
	}

	cases := []struct {
		name      string
		supported []string
		want      []string
	}{
		{"empty supported admits base only", []string{}, []string{"base-only"}},
		{"gen5 does not imply gen9 or custom", []string{"species.gen5@1"}, []string{"base-only", "gen5-only"}},
		{"gen5 plus custom", []string{"species.aurora@1", "species.gen5@1"}, []string{"base-only", "gen5-and-custom", "gen5-only"}},
		{"gen5 and gen9", []string{"species.gen5@1", "species.gen9@1"}, []string{"base-only", "gen5-and-gen9", "gen5-only", "gen9-only"}},
		{"all generations and custom", []string{"species.aurora@1", "species.gen5@1", "species.gen9@1"}, []string{"base-only", "gen5-and-custom", "gen5-and-gen9", "gen5-only", "gen9-only"}},
		{"qualified key is not its capability prefix", []string{"species.aurora@1:494"}, []string{"aurora-qualified-key", "base-only"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := admitted(t, tc.supported)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("supported %v admitted %v, want %v", tc.supported, got, tc.want)
			}
		})
	}
}

func assertInvalidRequest(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("error = nil, want invalid_request")
	}
	apiErr, ok := err.(*apiError)
	if !ok {
		t.Fatalf("error = %T (%v), want *apiError invalid_request", err, err)
	}
	if apiErr.Code != "invalid_request" || apiErr.Status != 400 {
		t.Fatalf("error = %s/%d, want invalid_request/400", apiErr.Code, apiErr.Status)
	}
}

func qualifiedRefInputOf(t *testing.T, namespace, id string) *qualifiedRefInput {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"namespace": namespace, "id": id})
	if err != nil {
		t.Fatal(err)
	}
	var in qualifiedRefInput
	if err := json.Unmarshal(raw, &in, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	return &in
}

// TestContentCompatibilityQualifiedRefGrammar covers the
// qualified-reference token grammar, the contextual base range,
// the zero sentinel, and the canonical last-colon storage key.
func TestContentCompatibilityQualifiedRefGrammar(t *testing.T) {
	valid := []struct {
		name      string
		namespace string
		id        string
		baseMin   int
		baseMax   int
		allowZero bool
	}{
		{"base species token", "gen4", "25", 1, 493, false},
		{"base form token", "gen4", "31", 0, 31, false},
		{"base zero sentinel", "gen4", "0", 0, 493, true},
		{"base zero sentinel above base range", "gen4", "0", 1, 493, true},
		{"gen5 numeric token", "species.gen5@1", "494", 1, 493, false},
		{"gen9 numeric token", "species.gen9@1", "906", 1, 493, false},
		{"custom numeric token", "species.aurora@1", "494", 1, 493, false},
		{"named custom token", "species.aurora@1", "glimmer", 1, 493, false},
		{"named token punctuation", "species.aurora@1", "form_9-A.x", 1, 493, false},
		{"non-base max decimal", "species.aurora@1", "65535", 1, 493, false},
		{"non-base single decimal", "species.aurora@1", "7", 1, 493, false},
		{"namespace with colon", "ns:extra", "25", 1, 493, false},
		{"unknown namespace admitted", "totally.new_vocab@9", "thing", 1, 493, false},
		{"max length token", "species.aurora@1", strings.Repeat("a", 64), 1, 493, false},
		{"max length key", strings.Repeat("n", 96), strings.Repeat("a", 64), 1, 493, false},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			ref, err := validateQualifiedRef(qualifiedRefInputOf(t, tc.namespace, tc.id), tc.baseMin, tc.baseMax, tc.allowZero)
			if err != nil {
				t.Fatalf("validateQualifiedRef: %v", err)
			}
			if ref.Namespace != tc.namespace || ref.ID != tc.id {
				t.Fatalf("ref = %+v, want {%q %q}", ref, tc.namespace, tc.id)
			}
			wantKey := tc.namespace + ":" + tc.id
			if ref.key() != wantKey {
				t.Fatalf("key = %q, want %q", ref.key(), wantKey)
			}
			parsed, err := parseQualifiedRefKey(wantKey, tc.baseMin, tc.baseMax, tc.allowZero)
			if err != nil {
				t.Fatalf("parseQualifiedRefKey(%q): %v", wantKey, err)
			}
			if parsed != ref {
				t.Fatalf("round trip = %+v, want %+v", parsed, ref)
			}
		})
	}

	invalid := []struct {
		name      string
		namespace string
		id        string
		baseMin   int
		baseMax   int
		allowZero bool
	}{
		{"base zero without sentinel", "gen4", "0", 0, 493, false},
		{"base zero sentinel disallowed", "gen4", "0", 1, 493, false},
		{"base below range", "gen4", "25", 26, 493, false},
		{"base above range", "gen4", "494", 1, 493, false},
		{"base named token", "gen4", "glimmer", 0, 65535, true},
		{"base leading zero", "gen4", "025", 1, 493, false},
		{"non-base zero", "species.aurora@1", "0", 1, 493, true},
		{"non-base leading zero", "species.aurora@1", "007", 1, 493, false},
		{"non-base above decimal bound", "species.aurora@1", "65536", 1, 493, false},
		{"colon in id", "species.aurora@1", "a:b", 1, 493, false},
		{"unicode id", "species.aurora@1", "caf\u00e9", 1, 493, false},
		{"unicode namespace", "species.caf\u00e9", "25", 1, 493, false},
		{"empty namespace", "", "25", 1, 493, false},
		{"empty id", "species.gen5@1", "", 1, 493, false},
		{"namespace leading symbol", "-species.gen5@1", "25", 1, 493, false},
		{"id leading symbol", "species.gen5@1", "-25", 1, 493, false},
		{"id too long", "species.gen5@1", strings.Repeat("a", 65), 1, 493, false},
		{"namespace too long", strings.Repeat("n", 97), "25", 1, 493, false},
		{"space in id", "species.gen5@1", "bad id", 1, 493, false},
		{"slash in id", "species.gen5@1", "a/b", 1, 493, false},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			_, err := validateQualifiedRef(qualifiedRefInputOf(t, tc.namespace, tc.id), tc.baseMin, tc.baseMax, tc.allowZero)
			assertInvalidRequest(t, err)
		})
	}

	// A nil input and inputs with a missing member are invalid.
	if _, err := validateQualifiedRef(nil, 0, 493, true); err == nil {
		t.Error("nil input was accepted")
	} else {
		assertInvalidRequest(t, err)
	}
	missingNamespace := &qualifiedRefInput{ID: strPtr("25")}
	if _, err := validateQualifiedRef(missingNamespace, 1, 493, false); err == nil {
		t.Error("input without namespace was accepted")
	}
	missingID := &qualifiedRefInput{Namespace: strPtr("gen4")}
	if _, err := validateQualifiedRef(missingID, 1, 493, false); err == nil {
		t.Error("input without id was accepted")
	}

	// Keys without a colon, or whose halves do not validate under
	// the caller's bounds, are refused.
	for _, key := range []string{"", "nokey", ":25", "gen4:", "gen4:99999", "species.aurora@1:0", "species.aurora@1:65536"} {
		if _, err := parseQualifiedRefKey(key, 1, 493, false); err == nil {
			t.Errorf("parseQualifiedRefKey(%q) succeeded, want refusal", key)
		} else {
			assertInvalidRequest(t, err)
		}
	}
	// The storage key splits at the last colon, so a colon-bearing
	// namespace round-trips.
	colonRef, err := parseQualifiedRefKey("ns:extra:494", 1, 493, false)
	if err != nil {
		t.Fatalf("colon namespace key: %v", err)
	}
	if colonRef.Namespace != "ns:extra" || colonRef.ID != "494" {
		t.Fatalf("colon namespace ref = %+v", colonRef)
	}

	// The same token in different namespaces is a different
	// resource; neither implies the other.
	gen5, err := validateQualifiedRef(qualifiedRefInputOf(t, "species.gen5@1", "494"), 1, 493, false)
	if err != nil {
		t.Fatal(err)
	}
	gen9, err := validateQualifiedRef(qualifiedRefInputOf(t, "species.gen9@1", "906"), 1, 493, false)
	if err != nil {
		t.Fatal(err)
	}
	aurora, err := validateQualifiedRef(qualifiedRefInputOf(t, "species.aurora@1", "494"), 1, 493, false)
	if err != nil {
		t.Fatal(err)
	}
	if gen5 == gen9 || gen5 == aurora || gen5.key() == aurora.key() {
		t.Fatalf("references collided: %+v %+v %+v", gen5, gen9, aurora)
	}

	// Wire form is exactly the two-member object and round-trips
	// through the strict input shape.
	raw, err := json.Marshal(gen5)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"namespace":"species.gen5@1","id":"494"}` {
		t.Fatalf("wire form = %s", raw)
	}
	var decoded qualifiedRefInput
	if err := json.Unmarshal(raw, &decoded, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	roundTrip, err := validateQualifiedRef(&decoded, 1, 493, false)
	if err != nil {
		t.Fatal(err)
	}
	if roundTrip != gen5 {
		t.Fatalf("wire round trip = %+v, want %+v", roundTrip, gen5)
	}
}

// TestContentCompatibilityCapabilitySetValidation covers the
// canonical set contract: required array, sorted distinct
// identifiers, the implicit base label forbidden explicitly, the
// count and canonical-byte bounds, and the detached copy.
func TestContentCompatibilityCapabilitySetValidation(t *testing.T) {
	if _, err := validateCapabilitySet(nil, maxCapabilities); err == nil {
		t.Error("nil set was accepted")
	} else {
		assertInvalidRequest(t, err)
	}

	empty, err := validateCapabilitySet([]string{}, maxCapabilities)
	if err != nil {
		t.Fatalf("empty set: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("empty set = %#v, want non-nil empty", empty)
	}
	encoded, err := json.Marshal(empty)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != "[]" {
		t.Fatalf("empty set encodes as %s, want []", encoded)
	}

	input := []string{"species.aurora@1", "species.gen5@1"}
	validated, err := validateCapabilitySet(input, maxCapabilities)
	if err != nil {
		t.Fatal(err)
	}
	input[0] = "mutated@1"
	if validated[0] != "species.aurora@1" {
		t.Fatalf("validated set aliases its input: %v", validated)
	}
	validated[1] = "mutated@2"
	if input[1] != "species.gen5@1" {
		t.Fatalf("input aliases the validated set: %v", input)
	}

	invalid := []struct {
		name   string
		values []string
	}{
		{"unsorted", []string{"species.gen5@1", "species.aurora@1"}},
		{"duplicate", []string{"species.aurora@1", "species.aurora@1"}},
		{"explicit base label", []string{"gen4"}},
		{"explicit base label among others", []string{"gen4", "species.gen5@1"}},
		{"empty token", []string{""}},
		{"space token", []string{"bad cap"}},
		{"unicode token", []string{"caf\u00e9@1"}},
		{"token too long", []string{strings.Repeat("a", 97)}},
		{"leading symbol", []string{"-leading@1"}},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			if _, err := validateCapabilitySet(tc.values, maxCapabilities); err == nil {
				t.Fatalf("set %v was accepted", tc.values)
			} else {
				assertInvalidRequest(t, err)
			}
		})
	}

	// Case is exact: differently-cased labels are distinct valid
	// identifiers, and neither requires the other.
	cased, err := validateCapabilitySet([]string{"Species.Gen5@1", "species.gen5@1"}, maxCapabilities)
	if err != nil {
		t.Fatalf("case-distinct set: %v", err)
	}
	if len(cased) != 2 {
		t.Fatalf("case-distinct set = %v", cased)
	}

	// The count bound admits exactly maxCapabilities entries.
	full := make([]string, maxCapabilities)
	for i := range full {
		full[i] = fmt.Sprintf("cap%03d", i)
	}
	if _, err := validateCapabilitySet(full, maxCapabilities); err != nil {
		t.Fatalf("128-entry set: %v", err)
	}
	if _, err := validateCapabilitySet(append(slices.Clone(full), "cap128"), maxCapabilities); err == nil {
		t.Error("129-entry set was accepted at the shared bound")
	} else {
		assertInvalidRequest(t, err)
	}
	// A narrower caller bound applies the same way.
	recordSet := make([]string, maxRecordCapabilities)
	for i := range recordSet {
		recordSet[i] = fmt.Sprintf("cap%03d", i)
	}
	if _, err := validateCapabilitySet(recordSet, maxRecordCapabilities); err != nil {
		t.Fatalf("32-entry record set: %v", err)
	}
	if _, err := validateCapabilitySet(append(slices.Clone(recordSet), "cap032"), maxRecordCapabilities); err == nil {
		t.Error("33-entry set was accepted at the record bound")
	}

	// The canonical-byte bound admits exactly 4096 bytes.
	longTokens := make([]string, 0, 42)
	for i := 0; i < 41; i++ {
		longTokens = append(longTokens, fmt.Sprintf("c%03d", i)+strings.Repeat("a", 92))
	}
	longTokens = append(longTokens, "c041"+strings.Repeat("a", 29))
	canonical, err := json.Marshal(longTokens)
	if err != nil {
		t.Fatal(err)
	}
	if len(canonical) != maxCapabilitySetBytes {
		t.Fatalf("test fixture canonical length = %d, want %d", len(canonical), maxCapabilitySetBytes)
	}
	if _, err := validateCapabilitySet(longTokens, maxCapabilities); err != nil {
		t.Fatalf("4096-byte set: %v", err)
	}
	overBytes := slices.Clone(longTokens)
	overBytes[len(overBytes)-1] += "a"
	if _, err := validateCapabilitySet(overBytes, maxCapabilities); err == nil {
		t.Error("4097-byte set was accepted")
	} else {
		assertInvalidRequest(t, err)
	}
}

// TestContentCompatibilitySubsetAndRefRequirement covers exact
// subset matching and the per-reference declaration check.
func TestContentCompatibilitySubsetAndRefRequirement(t *testing.T) {
	cases := []struct {
		name     string
		have     []string
		required []string
		want     bool
	}{
		{"both empty", []string{}, []string{}, true},
		{"empty requirement", []string{"species.gen5@1"}, []string{}, true},
		{"exact", []string{"species.gen5@1"}, []string{"species.gen5@1"}, true},
		{"superset", []string{"species.aurora@1", "species.gen5@1", "species.gen9@1"}, []string{"species.gen5@1", "species.gen9@1"}, true},
		{"missing one", []string{"species.gen5@1"}, []string{"species.gen5@1", "species.gen9@1"}, false},
		{"empty have", []string{}, []string{"species.gen5@1"}, false},
		{"generation does not imply another", []string{"species.gen9@1"}, []string{"species.gen5@1"}, false},
		{"prefix does not imply", []string{"species.gen5@1x"}, []string{"species.gen5@1"}, false},
		{"case differs", []string{"Species.Gen5@1"}, []string{"species.gen5@1"}, false},
		{"qualified key is not a capability", []string{"species.aurora@1:494"}, []string{"species.aurora@1"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := capabilitiesContain(tc.have, tc.required); got != tc.want {
				t.Fatalf("capabilitiesContain(%v, %v) = %v, want %v", tc.have, tc.required, got, tc.want)
			}
		})
	}

	base, err := validateQualifiedRef(qualifiedRefInputOf(t, "gen4", "25"), 1, 493, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := requireRefCapability(base, nil); err != nil {
		t.Fatalf("base ref without declaration: %v", err)
	}
	if err := requireRefCapability(base, []string{}); err != nil {
		t.Fatalf("base ref with empty declaration: %v", err)
	}
	custom, err := validateQualifiedRef(qualifiedRefInputOf(t, "species.aurora@1", "glimmer"), 1, 493, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := requireRefCapability(custom, []string{"species.aurora@1", "species.gen5@1"}); err != nil {
		t.Fatalf("declared custom ref: %v", err)
	}
	for _, required := range [][]string{nil, {}, {"species.gen5@1"}, {"species.aurora@2"}, {"Species.Aurora@1"}} {
		if err := requireRefCapability(custom, required); err == nil {
			t.Errorf("requireRefCapability(custom, %v) succeeded, want refusal", required)
		} else {
			assertInvalidRequest(t, err)
		}
	}
}

// TestContentCompatibilityCapabilityQueryParsing covers the one
// supported-capabilities query parameter: missing, duplicated,
// empty, malformed, and oversized values.
func TestContentCompatibilityCapabilityQueryParsing(t *testing.T) {
	parse := func(raw string) ([]string, error) {
		t.Helper()
		values, err := url.ParseQuery(raw)
		if err != nil {
			return nil, err
		}
		return parseCapabilityQuery(values)
	}

	empty, err := parse("capabilities=")
	if err != nil {
		t.Fatalf("empty capabilities: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("empty capabilities = %#v, want non-nil empty", empty)
	}
	got, err := parse("capabilities=species.aurora@1,species.gen5@1")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"species.aurora@1", "species.gen5@1"}) {
		t.Fatalf("capabilities = %v", got)
	}

	invalid := []string{
		"",                     // missing parameter
		"other=species.gen5@1", // missing parameter
		"capabilities=a.cap@1&capabilities=b.cap@1",    // duplicate key
		"capabilities=species.gen5@1,species.aurora@1", // unsorted
		"capabilities=species.gen5@1,species.gen5@1",   // duplicate token
		"capabilities=species.gen5@1,,species.gen9@1",  // empty element
		"capabilities=species.gen5@1,",                 // trailing comma
		"capabilities=,species.gen5@1",                 // leading comma
		"capabilities=gen4",                            // explicit base label
		"capabilities=bad cap",                         // invalid token
		"capabilities=" + strings.Repeat("a", 97),      // oversized token
	}
	for _, raw := range invalid {
		if _, err := parse(raw); err == nil {
			t.Errorf("query %q was accepted", raw)
		} else {
			assertInvalidRequest(t, err)
		}
	}

	// A malformed percent escape is refused by url.ParseQuery at
	// the leaf, before the helper ever runs.
	if _, err := url.ParseQuery("capabilities=%zz"); err == nil {
		t.Error("malformed percent escape was accepted by url.ParseQuery")
	}
	if _, err := parse("capabilities=%zz"); err == nil {
		t.Error("malformed percent escape was accepted")
	}

	// The shared count bound applies to the query form too.
	tokens := make([]string, 0, 129)
	for i := 0; i < 129; i++ {
		tokens = append(tokens, fmt.Sprintf("cap%03d", i))
	}
	if _, err := parse("capabilities=" + strings.Join(tokens, ",")); err == nil {
		t.Error("129-token query was accepted")
	} else {
		assertInvalidRequest(t, err)
	}
}

// TestContentCompatibilityCompetitionRulesetQuery covers the one
// competition ruleset query parameter.
func TestContentCompatibilityCompetitionRulesetQuery(t *testing.T) {
	parse := func(raw string) (string, error) {
		t.Helper()
		values, err := url.ParseQuery(raw)
		if err != nil {
			return "", err
		}
		return parseCompetitionRuleset(values)
	}
	got, err := parse("competition_ruleset=gen4-retail@1")
	if err != nil {
		t.Fatal(err)
	}
	if got != "gen4-retail@1" {
		t.Fatalf("ruleset = %q", got)
	}
	for _, raw := range []string{
		"",
		"other=gen4-retail@1",
		"competition_ruleset=",
		"competition_ruleset=a.cap@1&competition_ruleset=b.cap@1",
		"competition_ruleset=bad cap",
		"competition_ruleset=" + strings.Repeat("a", 97),
	} {
		if _, err := parse(raw); err == nil {
			t.Errorf("query %q was accepted", raw)
		} else {
			assertInvalidRequest(t, err)
		}
	}
}
