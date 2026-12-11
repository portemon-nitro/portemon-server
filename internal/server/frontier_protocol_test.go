package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// The closed negotiation matrix gains the cooperative formats
// in exactly the two eligible facilities: capacity two, explicit
// engine agreement, and the pinned same-side topology from the
// protocol fixture. Every other facility, kind, or format
// pairing stays refused.
func TestFrontierNegotiationTopology(t *testing.T) {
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

	formats := []string{"tower", "factory_lv50", "factory_open", "hall", "castle", "arcade"}
	for _, facility := range []string{"battle_frontier", "wifi_club"} {
		for _, format := range formats {
			rule := "frontier-" + format
			agreement, err := negotiateSession(facility, "frontier", format, pairAds("engine", rule))
			if err != nil {
				t.Fatalf("%s frontier %s: %v", facility, format, err)
			}
			if agreement.Engine == nil || agreement.Engine.ID != "engine" || agreement.Engine.Version != "1" {
				t.Fatalf("%s %s engine = %+v, want the agreed explicit engine", facility, format, agreement.Engine)
			}
			if agreement.Ruleset != rule {
				t.Fatalf("%s %s ruleset = %q, want %q", facility, format, agreement.Ruleset, rule)
			}
			want := fixtures[format]
			if len(agreement.Participants) != len(want) {
				t.Fatalf("%s %s seats = %+v, want %d", facility, format, agreement.Participants, len(want))
			}
			for i, seat := range agreement.Participants {
				w := want[i]
				if seat.Seat != w.Seat || !sameSide(seat.Side, w.Side) || !sameInts(seat.Battlers, w.Battlers) {
					t.Errorf("%s %s seat %d = %+v, want seat %d side %v battlers %v (fixture)",
						facility, format, i, seat, w.Seat, w.Side, w.Battlers)
				}
			}
		}
	}

	for _, tc := range []struct{ facility, kind, format string }{
		{"union_room", "frontier", "tower"},
		{"colosseum", "frontier", "tower"},
		{"battle_frontier", "battle", "tower"},
		{"battle_frontier", "trade", "tower"},
		{"battle_frontier", "frontier", "single"},
		{"battle_frontier", "frontier", "multi"},
		{"wifi_club", "frontier", "single"},
		{"wifi_club", "battle", "tower"},
	} {
		if _, err := negotiateSession(tc.facility, tc.kind, tc.format, pairAds("engine", "frontier-tower")); err == nil {
			t.Errorf("%s %s %s negotiated, want rejection", tc.facility, tc.kind, tc.format)
		}
	}

	divergent := []advertisement{
		negAd("engine-a", "1", nil, "frontier-tower"),
		negAd("engine-b", "1", nil, "frontier-tower"),
	}
	if _, err := negotiateSession("battle_frontier", "frontier", "tower", divergent); err == nil {
		t.Error("divergent engines negotiated, want rejection")
	}
	if !validFacility("battle_frontier") {
		t.Error("battle_frontier is not a valid facility")
	}
}

// The tagged frontier descriptors are closed shapes: exact keys,
// canonical decimals, lowercase digests that commit to the whole
// descriptor, facility-scoped stages, ascending required-seat
// subsets, and battle or ended variants bound to the challenge
// state. Every refusal leaves the challenge exactly as it was.
func TestFrontierDescriptorValidationBoundaries(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "frontier-proto-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "frontier-proto-bob-phone", "Bobby")
	players := []*onlinePlayer{alice, bob}
	mustJoinPresence(t, h, alice, "battle_frontier", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "battle_frontier", defaultBattleAdvertisement())
	frozen := startFrontierPair(t, h, alice, bob, "battle_frontier", "tower")
	challengeID := uuidpkg.New().String()
	mustFrontierStart(t, h, alice, frozen, challengeID)

	goodHash := battleStateHash("frontier-proto-barrier-0")
	goodNext := frontierDecisionNext("proto-batch-0", "lobby_party", []int{0, 1})
	mutate := func(fn func(map[string]any)) map[string]any {
		next := frontierDecisionNext("proto-batch-0", "lobby_party", []int{0, 1})
		fn(next)
		return next
	}
	flipDigest := func(digest string) string {
		replacement := "0"
		if digest[0] == '0' {
			replacement = "1"
		}
		return replacement + digest[1:]
	}

	cases := []struct {
		name    string
		barrier string
		hash    string
		rng     string
		next    map[string]any
	}{
		{"noncanonical barrier", "00", goodHash, "3", goodNext},
		{"noncanonical rng calls", "0", goodHash, "007", goodNext},
		{"uppercase state hash", "0", strings.Repeat("AB", 32), "3", goodNext},
		{"short state hash", "0", "abcd", "3", goodNext},
		{"decision unknown field", "0", goodHash, "3", mutate(func(m map[string]any) { m["cursor_x"] = 12 })},
		{"decision missing stage", "0", goodHash, "3", mutate(func(m map[string]any) { delete(m, "stage") })},
		{"decision wrong schema", "0", goodHash, "3", func() map[string]any {
			next := frontierDecisionNext("proto-batch-0", "lobby_party", []int{0, 1})
			next["choice_schema"] = "gen4-choice-batch-v1"
			next["descriptor_sha256"] = frontierDecisionDigest("proto-batch-0", "lobby_party", []int{0, 1})
			return next
		}()},
		{"decision bad digest", "0", goodHash, "3", mutate(func(m map[string]any) {
			m["descriptor_sha256"] = flipDigest(m["descriptor_sha256"].(string))
		})},
		{
			"decision stage of another facility", "0", goodHash, "3",
			frontierDecisionNext("proto-batch-0", "factory_rentals", []int{0, 1}),
		},
		{
			"decision unknown stage", "0", goodHash, "3",
			frontierDecisionNext("proto-batch-0", "roulette_spin", []int{0, 1}),
		},
		{
			"decision empty required slots", "0", goodHash, "3",
			frontierDecisionNext("proto-batch-0", "lobby_party", []int{}),
		},
		{"decision descending required slots", "0", goodHash, "3", func() map[string]any {
			next := frontierDecisionNext("proto-batch-0", "lobby_party", []int{1, 0})
			next["descriptor_sha256"] = frontierDecisionDigest("proto-batch-0", "lobby_party", []int{1, 0})
			return next
		}()},
		{"decision duplicate required slots", "0", goodHash, "3", func() map[string]any {
			next := frontierDecisionNext("proto-batch-0", "lobby_party", []int{0, 0})
			next["descriptor_sha256"] = frontierDecisionDigest("proto-batch-0", "lobby_party", []int{0, 0})
			return next
		}()},
		{"decision out of range required slot", "0", goodHash, "3", func() map[string]any {
			next := frontierDecisionNext("proto-batch-0", "lobby_party", []int{0, 2})
			next["descriptor_sha256"] = frontierDecisionDigest("proto-batch-0", "lobby_party", []int{0, 2})
			return next
		}()},
		{"decision empty batch id", "0", goodHash, "3", func() map[string]any {
			next := frontierDecisionNext("", "lobby_party", []int{0})
			next["descriptor_sha256"] = frontierDecisionDigest("", "lobby_party", []int{0})
			return next
		}()},
		{"unknown next kind", "0", goodHash, "3", map[string]any{"kind": "mystery"}},
		{"ended unknown result", "0", goodHash, "3", frontierEndedNext("won")},
		{"ended completed before any child", "0", goodHash, "3", frontierEndedNext("completed")},
		{"ended unknown field", "0", goodHash, "3", func() map[string]any {
			next := frontierEndedNext("retired")
			next["reason"] = "retired"
			return next
		}()},
		{"battle noncanonical index", "0", goodHash, "3", frontierBattleNext(uuidpkg.New().String(), "01")},
		{"battle non-uuid id", "0", goodHash, "3", frontierBattleNext("not-a-battle", "0")},
		{"battle wrong index for count", "0", goodHash, "3", frontierBattleNext(uuidpkg.New().String(), "1")},
		{"battle bad digest", "0", goodHash, "3", func() map[string]any {
			next := frontierBattleNext(uuidpkg.New().String(), "0")
			next["descriptor_sha256"] = flipDigest(next["descriptor_sha256"].(string))
			return next
		}()},
		{"battle unknown field", "0", goodHash, "3", func() map[string]any {
			next := frontierBattleNext(uuidpkg.New().String(), "0")
			next["stage"] = "lobby_party"
			return next
		}()},
	}
	for _, tc := range cases {
		status, data := frontierBoundaryRaw(t, h, alice, frozen.sessionID, challengeID, tc.barrier, tc.hash, tc.rng, tc.next)
		// Semantic refusals may surface as a descriptor refusal or
		// a state conflict; pure shape refusals are 400.
		if tc.name == "ended completed before any child" || tc.name == "battle wrong index for count" {
			assertStatusIn(t, "frontier boundary case "+tc.name, status, data, http.StatusBadRequest, http.StatusConflict)
		} else {
			expectStatus(t, "frontier boundary case "+tc.name, status, http.StatusBadRequest, data)
		}
	}
	view := mustFrontierGet(t, h, alice, frozen, challengeID)
	if view.Phase != "barrier" || view.Barrier != "0" || len(view.SubmittedSlots) != 0 || view.AgreedNext != nil {
		t.Fatalf("refused frontier reports mutated state: %+v", view)
	}

	// The pinned fixture descriptor agrees through the same
	// boundary, and choice-level refusals leave it untouched.
	next0 := loadFrontierDescriptor(t, "tower")
	mustFrontierBoundaries(t, h, players, frozen, challengeID, "0", goodHash, "3", next0)

	payload := battlePayload("synthetic-frontier-proto-choice-", 256)
	b64, hash := battleChoiceParts(payload)
	status, data := frontierChoiceRaw(t, h, alice, frozen.sessionID, challengeID, "0", "wrong-batch", b64, hash)
	expectStatus(t, "frontier choice wrong batch", status, http.StatusConflict, data)
	status, data = frontierChoiceRaw(t, h, alice, frozen.sessionID, challengeID, "9", "tower-batch-0", b64, hash)
	expectStatus(t, "frontier choice future barrier", status, http.StatusConflict, data)
	assertErrorCode(t, "frontier choice future barrier", data, status, "boundary_out_of_order")
	status, data = frontierChoiceRaw(t, h, alice, frozen.sessionID, challengeID, "0", "tower-batch-0", b64, sha256Hex([]byte("different bytes")))
	assertStatusIn(t, "frontier choice digest mismatch", status, data, http.StatusBadRequest, http.StatusConflict)

	view = mustFrontierGet(t, h, alice, frozen, challengeID)
	if len(view.SubmittedSlots) != 0 || view.Barrier != "0" {
		t.Fatalf("refused frontier choices mutated state: %+v", view)
	}

	// A changed submission at the same seat and barrier
	// conflicts; the exact submission stays sealed until the
	// partner completes the batch.
	mustFrontierChoice(t, h, alice, frozen, challengeID, "0", "tower-batch-0", payload)
	changedB64, changedHash := battleChoiceParts(battlePayload("synthetic-frontier-proto-changed-", 256))
	status, data = frontierChoiceRaw(t, h, alice, frozen.sessionID, challengeID, "0", "tower-batch-0", changedB64, changedHash)
	expectStatus(t, "changed frontier choice", status, http.StatusConflict, data)
	assertErrorCode(t, "changed frontier choice", data, status, "submission_conflict")
	mustFrontierChoice(t, h, bob, frozen, challengeID, "0", "tower-batch-0",
		battlePayload("synthetic-frontier-proto-choice-bob-", 256))

	// At barrier 1 a completed end is still meaningless with no
	// finished child, and a battle for the wrong index never
	// agrees; the challenge stays usable afterwards.
	for _, tc := range []struct {
		name string
		next map[string]any
	}{
		{"ended completed with no child", frontierEndedNext("completed")},
		{"battle wrong index", frontierBattleNext(uuidpkg.New().String(), "1")},
	} {
		status, data = frontierBoundaryRaw(t, h, alice, frozen.sessionID, challengeID, "1",
			battleStateHash("frontier-proto-barrier-1"), "6", tc.next)
		assertStatusIn(t, tc.name, status, data, http.StatusBadRequest, http.StatusConflict)
	}
	view = mustFrontierGet(t, h, alice, frozen, challengeID)
	if view.Barrier != "1" || len(view.SubmittedSlots) != 0 || view.AgreedNext != nil || view.Phase != "barrier" {
		t.Fatalf("refused barrier-1 reports mutated state: %+v", view)
	}

	// Agreeing a battle freezes the next step: only the exact
	// agreed boundary retries, choices and other boundaries
	// conflict, and aborting while awaiting the child closes
	// the challenge without ever creating it.
	childID := uuidpkg.New().String()
	next1 := frontierBattleNext(childID, "0")
	mustFrontierBoundaries(t, h, players, frozen, challengeID, "1", battleStateHash("frontier-proto-barrier-1"), "6", next1)
	status, data = frontierBoundaryRaw(t, h, alice, frozen.sessionID, challengeID, "1",
		battleStateHash("frontier-proto-barrier-1"), "6", next1)
	expectStatus(t, "agreed battle boundary retry", status, http.StatusOK, data)
	status, data = frontierBoundaryRaw(t, h, bob, frozen.sessionID, challengeID, "1",
		battleStateHash("frontier-proto-other"), "6", frontierEndedNext("retired"))
	expectStatus(t, "different boundary while awaiting battle", status, http.StatusConflict, data)
	b64, hash = battleChoiceParts(payload)
	status, data = frontierChoiceRaw(t, h, alice, frozen.sessionID, challengeID, "1", "tower-batch-0", b64, hash)
	expectStatus(t, "frontier choice while awaiting battle", status, http.StatusConflict, data)

	status, data, aborted := frontierAbortRaw(t, h, bob, frozen.sessionID, challengeID, "user_cancel")
	expectStatus(t, "abort while awaiting battle", status, http.StatusOK, data)
	if aborted.Phase != "terminal" {
		t.Fatalf("aborted challenge = %+v, want terminal", aborted)
	}
	status, data, _ = battleSnapshot(t, h, alice, childID)
	expectStatus(t, "awaited child never created", status, http.StatusNotFound, data)
}
