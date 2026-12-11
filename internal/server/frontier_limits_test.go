package server

import (
	"net/http"
	"testing"
	"time"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// The facility stage allowlist is closed: common stages are valid
// everywhere, each facility adds only its own named stages.
func TestFrontierStageAllowlist(t *testing.T) {
	common := []string{"lobby_party", "setup", "between_battles", "retire", "finish_round"}
	specific := map[string]string{
		"tower":        "tower_opponents",
		"factory_lv50": "factory_rentals",
		"factory_open": "factory_swap",
		"hall":         "hall_type",
		"castle":       "castle_service",
		"arcade":       "arcade_roulette",
	}
	for format, stage := range specific {
		for _, commonStage := range common {
			if !validFrontierStage(format, commonStage) {
				t.Errorf("%s rejects common stage %s", format, commonStage)
			}
		}
		if !validFrontierStage(format, stage) {
			t.Errorf("%s rejects its own stage %s", format, stage)
		}
		for otherFormat, otherStage := range specific {
			// The two Factory modes share their named stages.
			if otherFormat == "factory_lv50" && format == "factory_open" ||
				otherFormat == "factory_open" && format == "factory_lv50" {
				continue
			}
			if otherFormat != format && validFrontierStage(format, otherStage) {
				t.Errorf("%s accepts %s stage %s", format, otherFormat, otherStage)
			}
		}
	}
}

// The two-hour hard lifetime closes a challenge even when the
// progress deadline has not been reached. Deadlines are seeded
// directly because reaching the hard bound through live progress
// transitions would need hundreds of rate-limited barriers.
func TestFrontierHardDeadlineClosesChallenge(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "frontier-hard-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "frontier-hard-bob-phone", "Bobby")
	mustJoinPresence(t, h, alice, "battle_frontier", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "battle_frontier", defaultBattleAdvertisement())
	frozen := startFrontierPair(t, h, alice, bob, "battle_frontier", "tower")
	challengeID := uuidpkg.New().String()
	mustFrontierStart(t, h, alice, frozen, challengeID)

	clock := installOnlineClock(h)
	now := clock.Now()
	m := h.srv.online
	m.mu.Lock()
	sess := m.sessions[frozen.sessionID]
	sess.frontier.hardDeadline = now.Add(frontierHardLifetime)
	sess.frontier.progressDeadline = now.Add(3 * frontierHardLifetime)
	for _, pres := range m.byPresence {
		pres.leaseDeadline = now.Add(3 * frontierHardLifetime)
	}
	m.mu.Unlock()

	clock.Advance(frontierHardLifetime + time.Second)
	view := mustFrontierGet(t, h, alice, frozen, challengeID)
	if view.Phase != "terminal" {
		t.Fatalf("hard-expired challenge = %+v, want terminal", view)
	}
	assertFrontierSessionClosed(t, h, alice, frozen.sessionID)
}

// Resource caps refuse new barriers before any report is recorded:
// the decision chain before one child, the child battle count,
// and the total barrier count. State is seeded at each bound
// because driving hundreds of barriers over HTTP is rate-limited.
func TestFrontierBarrierLimitsRefuseBeforeMutation(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "frontier-cap-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "frontier-cap-bob-phone", "Bobby")
	mustJoinPresence(t, h, alice, "battle_frontier", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "battle_frontier", defaultBattleAdvertisement())
	frozen := startFrontierPair(t, h, alice, bob, "battle_frontier", "tower")
	challengeID := uuidpkg.New().String()
	mustFrontierStart(t, h, alice, frozen, challengeID)

	seed := func(mutate func(ch *frontierChallenge)) {
		m := h.srv.online
		m.mu.Lock()
		mutate(m.sessions[frozen.sessionID].frontier)
		m.mu.Unlock()
	}
	assertRefused := func(name, barrier string, next map[string]any) {
		t.Helper()
		status, data := frontierBoundaryRaw(t, h, alice, frozen.sessionID, challengeID, barrier,
			battleStateHash("frontier-cap-"+name), "1", next)
		expectStatus(t, name, status, http.StatusConflict, data)
		assertErrorCode(t, name, data, status, "frontier_barrier_limit")
		view := mustFrontierGet(t, h, alice, frozen, challengeID)
		if len(view.SubmittedSlots) != 0 {
			t.Fatalf("%s recorded a report: %+v", name, view)
		}
	}

	seed(func(ch *frontierChallenge) { ch.nonbattleSinceChild = maxFrontierDecisionChain })
	assertRefused("decision chain limit", "0",
		frontierDecisionNext("cap-decision-0", "lobby_party", []int{0, 1}))

	seed(func(ch *frontierChallenge) {
		ch.nonbattleSinceChild = 0
		ch.battleCount = maxFrontierChildBattles
	})
	assertRefused("child battle limit", "0",
		frontierBattleNext(uuidpkg.New().String(), "32"))

	seed(func(ch *frontierChallenge) {
		ch.battleCount = 0
		ch.barrier = maxFrontierBarriers
	})
	assertRefused("total barrier limit", "512",
		frontierDecisionNext("cap-decision-512", "lobby_party", []int{0, 1}))
}
