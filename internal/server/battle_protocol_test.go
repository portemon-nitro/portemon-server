package server

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"testing"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

func assertStatusIn(t *testing.T, what string, got int, body []byte, want ...int) {
	t.Helper()
	for _, candidate := range want {
		if got == candidate {
			return
		}
	}
	t.Fatalf("%s: status = %d, want one of %v (body: %s)", what, got, want, body)
}

func assertContainsString(t *testing.T, what string, values []string, want string) {
	t.Helper()
	for _, value := range values {
		if value == want {
			return
		}
	}
	t.Fatalf("%s: %v does not contain %q", what, values, want)
}

// Malformed relay envelopes are refused before any state moves:
// digest and canonical-encoding checks, size bounds on every
// payload class, strict tagged descriptors, and canonical slot
// subsets. A refused input leaves the battle exactly as it was.
func TestBattleProtocolValidationBoundaries(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "proto-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "bob-proto-phone", "Bobby")
	mustJoinPresence(t, h, alice, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "union_room", defaultBattleAdvertisement())
	frozen := startFrozenPair(t, h, alice, bob, "union_room", "battle", "single", "private")

	battleID := uuidpkg.New().String()
	mustBattleCreate(t, h, alice, frozen, battleID)
	team0 := loadBattleTeam(t, 0)

	setupWith := func(p *onlinePlayer, body []byte) (int, []byte) {
		t.Helper()
		return battleSetupRaw(t, h, p, battleID, body, randomKey(t))
	}
	marshalSetup := func(schema, teamB64, hash string, diagnostics any) []byte {
		t.Helper()
		body, err := json.Marshal(map[string]any{
			"team_schema": schema, "team_base64": teamB64, "sha256": hash, "diagnostics": diagnostics,
		})
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	goodDiagnostics := map[string]any{
		"client_version": "synthetic-client-0",
		"client_commit":  nil,
		"mods":           []any{map[string]string{"id": "synthetic-mod-0", "version": "1.0"}},
	}

	// Digest mismatch, non-canonical Base64, wrong opaque schema,
	// oversized decoded team, and malformed diagnostics all fail
	// without recording a setup.
	otherHash := sha256Hex([]byte("not the submitted team"))
	status, data := setupWith(alice, marshalSetup("gen4-team-v1", team0.TeamBase64, otherHash, goodDiagnostics))
	assertStatusIn(t, "setup digest mismatch", status, data, http.StatusBadRequest, http.StatusConflict)

	unpadded := strings.TrimRight(team0.TeamBase64, "=")
	status, data = setupWith(alice, marshalSetup("gen4-team-v1", unpadded, team0.SHA256, goodDiagnostics))
	if unpadded != team0.TeamBase64 {
		expectStatus(t, "setup unpadded base64", status, http.StatusBadRequest, data)
	}
	withNewline := team0.TeamBase64[:8] + "\n" + team0.TeamBase64[8:]
	status, data = setupWith(alice, marshalSetup("gen4-team-v1", withNewline, team0.SHA256, goodDiagnostics))
	assertStatusIn(t, "setup base64 with whitespace", status, data, http.StatusBadRequest, http.StatusConflict)

	status, data = setupWith(alice, marshalSetup("other-team-v9", team0.TeamBase64, team0.SHA256, goodDiagnostics))
	expectStatus(t, "setup wrong schema", status, http.StatusBadRequest, data)

	oversize := battlePayload("synthetic-oversize-team-", (64<<10)+1)
	oversizeB64, oversizeHash := battleChoiceParts(oversize)
	status, data = setupWith(alice, marshalSetup("gen4-team-v1", oversizeB64, oversizeHash, goodDiagnostics))
	expectStatus(t, "setup oversized team", status, http.StatusRequestEntityTooLarge, data)

	dupMods := map[string]any{
		"client_version": "synthetic-client-0", "client_commit": nil,
		"mods": []any{
			map[string]string{"id": "dup-mod", "version": "1"},
			map[string]string{"id": "dup-mod", "version": "2"},
		},
	}
	status, data = setupWith(alice, marshalSetup("gen4-team-v1", team0.TeamBase64, team0.SHA256, dupMods))
	expectStatus(t, "setup duplicate mods", status, http.StatusBadRequest, data)

	badCommit := map[string]any{
		"client_version": "synthetic-client-0",
		"client_commit":  strings.Repeat("AB", 20),
		"mods":           []any{},
	}
	status, data = setupWith(alice, marshalSetup("gen4-team-v1", team0.TeamBase64, team0.SHA256, badCommit))
	expectStatus(t, "setup uppercase commit", status, http.StatusBadRequest, data)

	view, _ := mustBattleSnapshot(t, h, alice, battleID)
	if len(view.SubmittedSlots) != 0 || view.Phase != "setup" {
		t.Fatalf("refused setups mutated state: %+v", view)
	}

	// Valid setups still land; the released seed is a bare uint32
	// JSON number under the frozen algorithm name.
	mustBattleSetup(t, h, alice, battleID, 0)
	mustBattleSetup(t, h, bob, battleID, 1)
	view, _ = mustBattleSnapshot(t, h, alice, battleID)
	if view.Setup == nil || view.Setup.RNG == nil {
		t.Fatalf("released setup = %+v", view.Setup)
	}
	assertSeedIsUint32(t, view.Setup.RNG.Seed)
	if view.Setup.RNG.Algorithm != "gen4-lcrng" {
		t.Fatalf("rng algorithm = %q", view.Setup.RNG.Algorithm)
	}

	// Boundary envelope validation: canonical decimals, lowercase
	// digest shape, closed tagged variants, canonical required
	// slots, and the descriptor commitment.
	goodNext := battleDecisionNext("proto-batch-0", []int{0, 1})
	goodHash := battleStateHash("proto-boundary-0")
	badNext := func(mutate func(map[string]any)) map[string]any {
		next := battleDecisionNext("proto-batch-0", []int{0, 1})
		mutate(next)
		return next
	}
	boundaryCases := []struct {
		name     string
		boundary string
		hash     string
		rngCalls string
		next     map[string]any
	}{
		{"noncanonical boundary", "00", goodHash, "3", goodNext},
		{"noncanonical rng calls", "0", goodHash, "007", goodNext},
		{"uppercase state hash", "0", strings.Repeat("AB", 32), "3", goodNext},
		{"short state hash", "0", "abcd", "3", goodNext},
		{"unknown next field", "0", goodHash, "3", badNext(func(m map[string]any) { m["winner_slot"] = 0 })},
		{"winner_slot alias", "0", goodHash, "3", map[string]any{"kind": "ended", "winner_slot": 0, "reason": "win"}},
		{"unknown next kind", "0", goodHash, "3", map[string]any{"kind": "mystery"}},
		{"empty required slots", "0", goodHash, "3", battleDecisionNext("proto-batch-0", []int{})},
		{"descending required slots", "0", goodHash, "3", func() map[string]any {
			m := battleDecisionNext("proto-batch-0", []int{1, 0})
			m["descriptor_sha256"] = battleDescriptorHash("proto-batch-0", "gen4-choice-batch-v1", []int{1, 0})
			return m
		}()},
		{"duplicate required slots", "0", goodHash, "3", func() map[string]any {
			m := battleDecisionNext("proto-batch-0", []int{0, 0})
			m["descriptor_sha256"] = battleDescriptorHash("proto-batch-0", "gen4-choice-batch-v1", []int{0, 0})
			return m
		}()},
		{"out of range required slot", "0", goodHash, "3", func() map[string]any {
			m := battleDecisionNext("proto-batch-0", []int{0, 2})
			m["descriptor_sha256"] = battleDescriptorHash("proto-batch-0", "gen4-choice-batch-v1", []int{0, 2})
			return m
		}()},
		{"wrong choice schema", "0", goodHash, "3", func() map[string]any {
			return map[string]any{
				"kind": "decision", "batch_id": "proto-batch-0", "required_slots": []int{0, 1},
				"choice_schema":     "other-choice-v9",
				"descriptor_sha256": battleDescriptorHash("proto-batch-0", "other-choice-v9", []int{0, 1}),
			}
		}()},
		{"empty batch id", "0", goodHash, "3", func() map[string]any {
			m := battleDecisionNext("", []int{0, 1})
			m["descriptor_sha256"] = battleDescriptorHash("", "gen4-choice-batch-v1", []int{0, 1})
			return m
		}()},
		{"bad descriptor hash", "0", goodHash, "3", badNext(func(m map[string]any) {
			hash := m["descriptor_sha256"].(string)
			replacement := "0"
			if hash[0] == '0' {
				replacement = "1"
			}
			m["descriptor_sha256"] = replacement + hash[1:]
		})},
	}
	for _, tc := range boundaryCases {
		status, data = battleBoundaryRaw(t, h, alice, battleID, tc.boundary, tc.hash, tc.rngCalls, tc.next)
		expectStatus(t, "boundary case "+tc.name, status, http.StatusBadRequest, data)
	}
	view, _ = mustBattleSnapshot(t, h, alice, battleID)
	if view.Phase != "boundary" || len(view.SubmittedSlots) != 0 {
		t.Fatalf("refused boundary reports mutated state: %+v", view)
	}

	// Agreed boundary, then choice-level validation.
	players := []*onlinePlayer{alice, bob}
	mustBattleBoundaries(t, h, players, battleID, "0", goodHash, "3", goodNext)

	oversizeChoiceB64, oversizeChoiceHash := battleChoiceParts(battlePayload("synthetic-oversize-choice-", (8<<10)+1))
	status, data = battleChoiceRaw(t, h, alice, battleID, "0", "proto-batch-0", oversizeChoiceB64, oversizeChoiceHash)
	expectStatus(t, "oversized choice", status, http.StatusRequestEntityTooLarge, data)

	choiceB64, _ := battleChoiceParts(battlePayload("synthetic-proto-choice-seat0-", 256))
	status, data = battleChoiceRaw(t, h, alice, battleID, "0", "proto-batch-0", choiceB64, sha256Hex([]byte("different bytes")))
	assertStatusIn(t, "choice digest mismatch", status, data, http.StatusBadRequest, http.StatusConflict)

	status, data = battleChoiceRaw(t, h, alice, battleID, "0", "wrong-batch", choiceB64, sha256Hex(battlePayload("synthetic-proto-choice-seat0-", 256)))
	expectStatus(t, "choice wrong batch", status, http.StatusConflict, data)

	status, data = battleChoiceRaw(t, h, alice, battleID, "7", "proto-batch-0", choiceB64, sha256Hex(battlePayload("synthetic-proto-choice-seat0-", 256)))
	expectStatus(t, "choice future boundary", status, http.StatusConflict, data)
	assertErrorCode(t, "choice future boundary", data, status, "boundary_out_of_order")

	view, _ = mustBattleSnapshot(t, h, alice, battleID)
	if view.Phase != "choices" || len(view.SubmittedSlots) != 0 {
		t.Fatalf("refused choices mutated state: %+v", view)
	}

	mustBattleChoice(t, h, alice, battleID, "0", "proto-batch-0", battlePayload("synthetic-proto-choice-seat0-", 256))
	mustBattleChoice(t, h, bob, battleID, "0", "proto-batch-0", battlePayload("synthetic-proto-choice-seat1-", 256))
	mustBattleBoundaries(t, h, players, battleID, "1", battleStateHash("proto-boundary-1"), "6", battleEndedNext(nil, "draw"))
	view, _ = mustBattleSnapshot(t, h, bob, battleID)
	assertBattleResult(t, view, "finished", "draw", nil)
}

type desyncCase struct {
	name         string
	canonical    func() (string, string, map[string]any)
	variant      func() (string, string, map[string]any)
	wantField    string
	variantFirst bool
}

// Every compared field is enforced independently against the
// canonical seat-0 report: one differing report from any seat
// ends the battle as a desync with no winner, and the report
// preserves all compared reports verbatim with the closed name of
// the differing field.
func TestBattleDesyncComparisonFields(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "desync-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "bob-desync-phone", "Bobby")
	mustJoinPresence(t, h, alice, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "union_room", defaultBattleAdvertisement())

	decision := func(batch string, required []int) map[string]any {
		return battleDecisionNext(batch, required)
	}
	cases := []desyncCase{
		{
			name: "state hash differs",
			canonical: func() (string, string, map[string]any) {
				return battleStateHash("canonical"), "7", decision("ds-batch", []int{0, 1})
			},
			variant: func() (string, string, map[string]any) {
				return battleStateHash("divergent"), "7", decision("ds-batch", []int{0, 1})
			},
			wantField: "state_sha256",
		},
		{
			name: "rng calls differ",
			canonical: func() (string, string, map[string]any) {
				return battleStateHash("canonical"), "7", decision("ds-batch", []int{0, 1})
			},
			variant: func() (string, string, map[string]any) {
				return battleStateHash("canonical"), "8", decision("ds-batch", []int{0, 1})
			},
			wantField:    "rng_calls",
			variantFirst: true,
		},
		{
			name: "batch id differs",
			canonical: func() (string, string, map[string]any) {
				return battleStateHash("canonical"), "7", decision("ds-batch", []int{0, 1})
			},
			variant: func() (string, string, map[string]any) {
				return battleStateHash("canonical"), "7", decision("ds-other-batch", []int{0, 1})
			},
			wantField: "next.batch_id",
		},
		{
			name: "required slots differ",
			canonical: func() (string, string, map[string]any) {
				return battleStateHash("canonical"), "7", decision("ds-batch", []int{0, 1})
			},
			variant: func() (string, string, map[string]any) {
				return battleStateHash("canonical"), "7", decision("ds-batch", []int{1})
			},
			wantField: "next.required_slots",
		},
		{
			name: "winner side differs",
			canonical: func() (string, string, map[string]any) {
				return battleStateHash("canonical"), "7", battleEndedNext(sidePtr(0), "win")
			},
			variant: func() (string, string, map[string]any) {
				return battleStateHash("canonical"), "7", battleEndedNext(sidePtr(1), "win")
			},
			wantField:    "next.winner_side",
			variantFirst: true,
		},
		{
			name: "end reason differs",
			canonical: func() (string, string, map[string]any) {
				return battleStateHash("canonical"), "7", battleEndedNext(sidePtr(0), "win")
			},
			variant: func() (string, string, map[string]any) {
				return battleStateHash("canonical"), "7", battleEndedNext(nil, "draw")
			},
			wantField: "next.reason",
		},
	}

	for _, tc := range cases {
		frozen := startBattlePair(t, h, alice, bob, "union_room", "single", "gen4-union-single")
		battleID := uuidpkg.New().String()
		mustBattleCreate(t, h, alice, frozen, battleID)
		mustBattleSetup(t, h, alice, battleID, 0)
		mustBattleSetup(t, h, bob, battleID, 1)

		cHash, cRng, cNext := tc.canonical()
		vHash, vRng, vNext := tc.variant()
		order := []struct {
			p    *onlinePlayer
			hash string
			rng  string
			next map[string]any
		}{{alice, cHash, cRng, cNext}, {bob, vHash, vRng, vNext}}
		if tc.variantFirst {
			order[0], order[1] = order[1], order[0]
		}
		for _, step := range order {
			status, data := battleBoundaryRaw(t, h, step.p, battleID, "0", step.hash, step.rng, step.next)
			expectStatus(t, tc.name+" report", status, http.StatusOK, data)
		}

		view, _ := mustBattleSnapshot(t, h, alice, battleID)
		assertBattleResult(t, view, "desync", "desync", nil)

		status, data, report := battleReportGet(t, h, bob, battleID)
		expectStatus(t, tc.name+" report fetch", status, http.StatusOK, data)
		if len(data) > 256<<10 {
			t.Fatalf("%s report = %d bytes, want within 256 KiB", tc.name, len(data))
		}
		if report.Result == nil || report.Result.Status != "desync" || report.Result.WinnerSide != nil {
			t.Fatalf("%s report result = %+v", tc.name, report.Result)
		}
		if report.Mismatch == nil {
			t.Fatalf("%s report carries no mismatch: %s", tc.name, data)
		}
		if report.Mismatch.Boundary != "0" {
			t.Errorf("%s mismatch boundary = %q, want 0", tc.name, report.Mismatch.Boundary)
		}
		assertContainsString(t, tc.name+" differing fields", report.Mismatch.DifferingFields, tc.wantField)
		if len(report.Mismatch.Reports) != 2 || report.Mismatch.Reports[0].Seat != 0 || report.Mismatch.Reports[1].Seat != 1 {
			t.Fatalf("%s mismatch reports = %+v, want both seats ascending", tc.name, report.Mismatch.Reports)
		}
		if report.Mismatch.Reports[0].StateSHA256 != cHash || report.Mismatch.Reports[1].StateSHA256 != vHash {
			t.Errorf("%s mismatch state hashes = %+v, want canonical %s variant %s", tc.name, report.Mismatch.Reports, cHash, vHash)
		}
		if report.Mismatch.Reports[0].RNGCalls != cRng || report.Mismatch.Reports[1].RNGCalls != vRng {
			t.Errorf("%s mismatch rng calls = %+v", tc.name, report.Mismatch.Reports)
		}
		if report.RNG == nil || report.RNG.Algorithm != "gen4-lcrng" {
			t.Fatalf("%s report rng = %+v, want released seed preserved", tc.name, report.RNG)
		}
		assertSeedIsUint32(t, report.RNG.Seed)
		if report.Contract.ID != frozen.contract.ID || report.Contract.Revision != frozen.contract.Revision {
			t.Errorf("%s report contract = %+v, want frozen contract", tc.name, report.Contract)
		}
		if len(report.Participants) != 2 {
			t.Fatalf("%s report participants = %+v, want both setups", tc.name, report.Participants)
		}
		for seat, participant := range report.Participants {
			if participant.Seat != seat || participant.Diagnostics == nil {
				t.Errorf("%s report participant %d = %+v, want declarations preserved", tc.name, seat, participant)
			}
		}
		if report.Truncation.Boundaries || report.Truncation.ReleasedChoices {
			t.Errorf("%s report truncation = %+v, want false on a short battle", tc.name, report.Truncation)
		}
		// The report names no culprit: both declarations are
		// preserved equally and no seat is marked faulty.
		if strings.Contains(string(data), fmt.Sprintf("%q", "faulty")) || strings.Contains(string(data), "culprit") {
			t.Errorf("%s report attributes fault: %s", tc.name, data)
		}
	}
}

// The seed decoder accepts every uint32 bit pattern, including
// zero and the maximum, and refuses a short random source.
func TestBattleSeedDecoding(t *testing.T) {
	t.Parallel()
	cases := []struct {
		raw  [4]byte
		want uint32
	}{
		{[4]byte{0, 0, 0, 0}, 0},
		{[4]byte{0xff, 0xff, 0xff, 0xff}, 4294967295},
		{[4]byte{0, 0, 0, 1}, 1},
		{[4]byte{0x01, 0x02, 0x03, 0x04}, 16909060},
		{[4]byte{0x80, 0, 0, 0}, 2147483648},
	}
	for _, tc := range cases {
		if got := battleSeedFromBytes(tc.raw); got != tc.want {
			t.Errorf("seed from %v = %d, want %d", tc.raw, got, tc.want)
		}
		got, err := newBattleSeed(bytes.NewReader(tc.raw[:]))
		if err != nil || got != tc.want {
			t.Errorf("newBattleSeed(%v) = %d, %v; want %d", tc.raw, got, err, tc.want)
		}
	}
	if _, err := newBattleSeed(bytes.NewReader([]byte{1, 2, 3})); err == nil {
		t.Error("newBattleSeed with a short source succeeded, want error")
	}
}
