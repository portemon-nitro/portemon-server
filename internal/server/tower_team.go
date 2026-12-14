package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
)

// decodeStoredTowerTeam is the single stored-team decoder for
// the campaign paths: it strictly decodes one persisted team,
// revalidates it, verifies its digest, and checks its
// canonical requirement projection against the stored
// sidecar. When supported is non-nil it also rechecks the
// subset predicate the SQL filter applied. Every failure is
// a plain (non-client) error: the bytes describe durable
// state, not the caller's request, so corruption surfaces as
// an internal failure (with rollback in a mutation) rather
// than a 400/409.
func decodeStoredTowerTeam(teamJSON, teamSHA, requiredJSON string, supported []string) (towerTeamRecord, error) {
	var in towerTeamInput
	if err := json.Unmarshal([]byte(teamJSON), &in, json.RejectUnknownMembers(true)); err != nil {
		return towerTeamRecord{}, fmt.Errorf("stored tower team is invalid: %v", err)
	}
	team, err := validateTowerTeam(&in)
	if err != nil {
		return towerTeamRecord{}, fmt.Errorf("stored tower team is invalid: %v", err)
	}
	sum := sha256.Sum256([]byte(teamJSON))
	if hex.EncodeToString(sum[:]) != teamSHA {
		return towerTeamRecord{}, fmt.Errorf("stored tower team digest mismatch")
	}
	canonical, err := json.Marshal(team.RequiredCapabilities)
	if err != nil {
		return towerTeamRecord{}, fmt.Errorf("stored tower team is invalid: %v", err)
	}
	if string(canonical) != requiredJSON {
		return towerTeamRecord{}, fmt.Errorf("stored tower team capability projection mismatch")
	}
	if supported != nil && !capabilitiesContain(supported, team.RequiredCapabilities) {
		return towerTeamRecord{}, fmt.Errorf("stored tower team violates its capability projection")
	}
	return team, nil
}

func isBaseZeroRef(ref qualifiedRef) bool {
	return ref.Namespace == "gen4" && ref.ID == "0"
}

func validateTowerTeam(in *towerTeamInput) (towerTeamRecord, error) {
	var out towerTeamRecord
	if in == nil {
		return out, invalidRequest("team schema is not supported")
	}
	schema, err := reqString(in.Schema, "team schema is not supported")
	if err != nil {
		return out, err
	}
	if schema != towerTeamSchema {
		return out, invalidRequest("team schema is not supported")
	}
	required, err := validateCapabilitySet(in.RequiredCapabilities, maxCapabilities)
	if err != nil {
		return out, err
	}
	if len(in.Mons) != 3 {
		return out, invalidRequest("a tower team holds exactly three monsters")
	}
	out.Schema = towerTeamSchema
	out.RequiredCapabilities = required
	seenSpecies := map[string]bool{}
	seenItems := map[string]bool{}
	for _, mon := range in.Mons {
		if mon == nil || mon.Species == nil || mon.Form == nil || mon.Level == nil || mon.Moves == nil ||
			mon.HeldItem == nil || mon.Nature == nil || mon.IVs == nil || mon.EVs == nil ||
			mon.Ability == nil || mon.AbilitySlot == nil || mon.Gender == nil || mon.Shiny == nil || mon.Friendship == nil ||
			mon.Nickname == nil || mon.OTName == nil || mon.PID == nil || mon.TrainerID == nil {
			return out, invalidRequest("all tower monster fields are required")
		}
		species, err := validateQualifiedRef(mon.Species, terminalSpeciesMin, terminalSpeciesMax, false)
		if err != nil {
			return out, err
		}
		if err := requireRefCapability(species, required); err != nil {
			return out, err
		}
		if seenSpecies[species.key()] {
			return out, invalidRequest("tower species are duplicated")
		}
		seenSpecies[species.key()] = true
		form, err := validateQualifiedRef(mon.Form, 0, 31, true)
		if err != nil {
			return out, err
		}
		if err := requireRefCapability(form, required); err != nil {
			return out, err
		}
		level, err := reqIntRange(mon.Level, 50, 50, "tower monsters are level 50")
		if err != nil {
			return out, err
		}
		moveInputs := *mon.Moves
		if len(moveInputs) != 4 {
			return out, invalidRequest("a tower monster holds exactly four move slots")
		}
		moves := make([]qualifiedRef, 0, 4)
		seenUnused := false
		nonzeroMoves := 0
		for _, moveIn := range moveInputs {
			move, moveErr := validateQualifiedRef(moveIn, 0, 65535, true)
			if moveErr != nil {
				return out, moveErr
			}
			if err := requireRefCapability(move, required); err != nil {
				return out, err
			}
			if isBaseZeroRef(move) {
				seenUnused = true
				moves = append(moves, move)
				continue
			}
			if seenUnused {
				return out, invalidRequest("tower moves after an unused slot are malformed")
			}
			nonzeroMoves++
			moves = append(moves, move)
		}
		if nonzeroMoves == 0 {
			return out, invalidRequest("a tower monster knows at least one move")
		}
		heldItem, err := validateQualifiedRef(mon.HeldItem, 0, 65535, true)
		if err != nil {
			return out, err
		}
		if err := requireRefCapability(heldItem, required); err != nil {
			return out, err
		}
		if !isBaseZeroRef(heldItem) {
			if seenItems[heldItem.key()] {
				return out, invalidRequest("tower held items are duplicated")
			}
			seenItems[heldItem.key()] = true
		}
		ability, err := validateQualifiedRef(mon.Ability, 1, 65535, false)
		if err != nil {
			return out, err
		}
		if err := requireRefCapability(ability, required); err != nil {
			return out, err
		}
		nature, err := reqIntRange(mon.Nature, 0, 24, "tower nature is out of range")
		if err != nil {
			return out, err
		}
		ivs := *mon.IVs
		if len(ivs) != 6 {
			return out, invalidRequest("a tower monster holds exactly six IVs")
		}
		for _, iv := range ivs {
			if iv < 0 || iv > 31 {
				return out, invalidRequest("tower IV is out of range")
			}
		}
		evs := *mon.EVs
		if len(evs) != 6 {
			return out, invalidRequest("a tower monster holds exactly six EVs")
		}
		evSum := 0
		for _, ev := range evs {
			if ev < 0 || ev > 255 {
				return out, invalidRequest("tower EV is out of range")
			}
			evSum += ev
		}
		if evSum > 510 {
			return out, invalidRequest("tower EV total exceeds 510")
		}
		abilitySlot, err := reqIntRange(mon.AbilitySlot, 0, 255, "tower ability slot is out of range")
		if err != nil {
			return out, err
		}
		gender, err := reqString(mon.Gender, "tower gender is not supported")
		if err != nil {
			return out, err
		}
		if !towerGenders[gender] {
			return out, invalidRequest("tower gender is not supported")
		}
		friendship, err := reqIntRange(mon.Friendship, 0, 255, "tower friendship is out of range")
		if err != nil {
			return out, err
		}
		nickname, err := reqString(mon.Nickname, "tower names are malformed")
		if err != nil {
			return out, err
		}
		otName, err := reqString(mon.OTName, "tower names are malformed")
		if err != nil {
			return out, err
		}
		if !validTerminalName(nickname, 0, 32) || !validTerminalName(otName, 0, 32) {
			return out, invalidRequest("tower names are malformed")
		}
		if *mon.PID < 0 || *mon.PID > 4294967295 || *mon.TrainerID < 0 || *mon.TrainerID > 4294967295 {
			return out, invalidRequest("tower identifiers are out of range")
		}
		clonePhrase := func(in *qualifiedRefInput) (*qualifiedRef, error) {
			if in == nil {
				return nil, nil
			}
			ref, refErr := validateQualifiedRef(in, 0, 65535, true)
			if refErr != nil {
				return nil, refErr
			}
			if err := requireRefCapability(ref, required); err != nil {
				return nil, err
			}
			return &ref, nil
		}
		introPhrase, err := clonePhrase(mon.IntroPhraseID)
		if err != nil {
			return out, err
		}
		winPhrase, err := clonePhrase(mon.WinPhraseID)
		if err != nil {
			return out, err
		}
		lossPhrase, err := clonePhrase(mon.LossPhraseID)
		if err != nil {
			return out, err
		}
		out.Mons = append(out.Mons, towerMonRecord{
			Species: species, Form: form, Level: level,
			Moves: moves, HeldItem: heldItem,
			Nature: nature, IVs: append([]int(nil), ivs...), EVs: append([]int(nil), evs...),
			Ability: ability, AbilitySlot: abilitySlot, Gender: gender, Shiny: *mon.Shiny,
			Friendship: friendship, Nickname: nickname, OTName: otName,
			PID: *mon.PID, TrainerID: *mon.TrainerID,
			IntroPhraseID: introPhrase, WinPhraseID: winPhrase, LossPhraseID: lossPhrase,
		})
	}
	return out, nil
}
