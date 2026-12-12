package server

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
	if len(in.Mons) != 3 {
		return out, invalidRequest("a tower team holds exactly three monsters")
	}
	out.Schema = towerTeamSchema
	seenSpecies := map[int]bool{}
	seenItems := map[int]bool{}
	for _, mon := range in.Mons {
		if mon == nil || mon.Species == nil || mon.Form == nil || mon.Level == nil || mon.Moves == nil ||
			mon.HeldItem == nil || mon.Nature == nil || mon.IVs == nil || mon.EVs == nil ||
			mon.AbilitySlot == nil || mon.Gender == nil || mon.Shiny == nil || mon.Friendship == nil ||
			mon.Nickname == nil || mon.OTName == nil || mon.PID == nil || mon.TrainerID == nil {
			return out, invalidRequest("all tower monster fields are required")
		}
		species, err := reqIntRange(mon.Species, terminalSpeciesMin, terminalSpeciesMax, "tower species is out of range")
		if err != nil {
			return out, err
		}
		if seenSpecies[species] {
			return out, invalidRequest("tower species are duplicated")
		}
		seenSpecies[species] = true
		form, err := reqIntRange(mon.Form, 0, 9999, "tower form is out of range")
		if err != nil {
			return out, err
		}
		level, err := reqIntRange(mon.Level, 50, 50, "tower monsters are level 50")
		if err != nil {
			return out, err
		}
		moves := *mon.Moves
		if len(moves) != 4 {
			return out, invalidRequest("a tower monster holds exactly four move slots")
		}
		seenUnused := false
		nonzeroMoves := 0
		for _, move := range moves {
			if move < 0 || move > 65535 {
				return out, invalidRequest("tower move id is out of range")
			}
			if move == 0 {
				seenUnused = true
				continue
			}
			if seenUnused {
				return out, invalidRequest("tower moves after an unused slot are malformed")
			}
			nonzeroMoves++
		}
		if nonzeroMoves == 0 {
			return out, invalidRequest("a tower monster knows at least one move")
		}
		heldItem, err := reqIntRange(mon.HeldItem, 0, 65535, "tower held item is out of range")
		if err != nil {
			return out, err
		}
		if heldItem != 0 {
			if seenItems[heldItem] {
				return out, invalidRequest("tower held items are duplicated")
			}
			seenItems[heldItem] = true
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
		abilitySlot, err := reqIntRange(mon.AbilitySlot, 0, 1, "tower ability slot is out of range")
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
		for _, phrase := range []*int{mon.IntroPhraseID, mon.WinPhraseID, mon.LossPhraseID} {
			if phrase != nil && (*phrase < 0 || *phrase > 65535) {
				return out, invalidRequest("tower phrase id is out of range")
			}
		}
		clonePhraseID := func(phrase *int) *int {
			if phrase == nil {
				return nil
			}
			value := *phrase
			return &value
		}
		out.Mons = append(out.Mons, towerMonRecord{
			Species: species, Form: form, Level: level,
			Moves: append([]int(nil), moves...), HeldItem: heldItem,
			Nature: nature, IVs: append([]int(nil), ivs...), EVs: append([]int(nil), evs...),
			AbilitySlot: abilitySlot, Gender: gender, Shiny: *mon.Shiny,
			Friendship: friendship, Nickname: nickname, OTName: otName,
			PID: *mon.PID, TrainerID: *mon.TrainerID,
			IntroPhraseID: clonePhraseID(mon.IntroPhraseID), WinPhraseID: clonePhraseID(mon.WinPhraseID), LossPhraseID: clonePhraseID(mon.LossPhraseID),
		})
	}
	return out, nil
}
