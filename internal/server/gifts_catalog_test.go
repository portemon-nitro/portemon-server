package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mustGiftCatalog(t *testing.T) *giftCatalog {
	t.Helper()
	catalog, err := loadGiftCatalog()
	if err != nil {
		t.Fatalf("embedded catalog must validate: %v", err)
	}
	return catalog
}

func catalogVariant(t *testing.T, catalog *giftCatalog, giftID, variantID string) giftRuntimeVariant {
	t.Helper()
	gift, ok := catalog.gifts[giftID]
	if !ok {
		t.Fatalf("catalog has no gift %q", giftID)
	}
	runtimeVariant, ok := gift.snapshotByVariant[variantID]
	if !ok {
		t.Fatalf("gift %q has no variant %q", giftID, variantID)
	}
	return runtimeVariant
}

func intPtrValue(t *testing.T, v *int) int {
	t.Helper()
	if v == nil {
		t.Fatal("expected a non-nil integer field")
	}
	return *v
}

// Sentinel policies pinned against the decoded catalog: random PID
// gifts are anti-shiny with recipient-correlated nature, fixed-PID
// shiny gifts carry their exact PID, and item/course templates carry
// their decoded ids.
func TestGiftTemplateSentinelPolicies(t *testing.T) {
	catalog := mustGiftCatalog(t)

	jirachi := catalogVariant(t, catalog, "night-sky-jirachi-385", "eng").variant.Template
	if got := intPtrValue(t, jirachi.SpeciesID); got != 385 {
		t.Errorf("Jirachi species = %d, want 385", got)
	}
	if jirachi.PIDPolicy == nil || jirachi.PIDPolicy.Mode != "random_anti_shiny" {
		t.Errorf("Jirachi pid policy = %+v, want random_anti_shiny sentinel", jirachi.PIDPolicy)
	}
	if jirachi.ShinyPolicy == nil || jirachi.ShinyPolicy.Mode != "never" {
		t.Errorf("Jirachi shiny policy = %+v, want never (sentinel PID 1)", jirachi.ShinyPolicy)
	}
	if jirachi.IVPolicy == nil || jirachi.IVPolicy.Mode != "random" {
		t.Errorf("Jirachi iv policy = %+v, want random (zero sentinel)", jirachi.IVPolicy)
	}
	if jirachi.OTPolicy == nil || jirachi.OTPolicy.Mode != "fixed" || jirachi.OTPolicy.OriginalTrainer != "SMR2010" {
		t.Errorf("Jirachi trainer policy = %+v, want fixed SMR2010", jirachi.OTPolicy)
	}
	if jirachi.MetLocationEffective == nil || jirachi.EggLocationSource == nil ||
		*jirachi.MetLocationEffective != *jirachi.EggLocationSource+3000 {
		t.Errorf("Jirachi met location policy = %v, want source+3000", jirachi.MetLocationEffective)
	}
	if len(jirachi.Moves) == 0 {
		t.Error("Jirachi template carries no moves")
	}

	beast := catalogVariant(t, catalog, "gamestop-raikou-243", "eng").variant.Template
	if beast.PIDPolicy == nil || beast.PIDPolicy.Mode != "fixed" || beast.PIDPolicy.Value == nil || *beast.PIDPolicy.Value <= 1 {
		t.Fatalf("GameStop Raikou pid policy = %+v, want a fixed sentinel PID", beast.PIDPolicy)
	}
	if beast.ShinyPolicy == nil || beast.ShinyPolicy.Mode != "always" {
		t.Errorf("GameStop Raikou shiny policy = %+v, want always", beast.ShinyPolicy)
	}
	if beast.NaturePolicy == nil || beast.NaturePolicy.Value == nil ||
		*beast.NaturePolicy.Value != int(*beast.PIDPolicy.Value%25) {
		t.Errorf("GameStop Raikou nature policy = %+v, want pid%%25", beast.NaturePolicy)
	}

	pichu := catalogVariant(t, catalog, "pikachu-colored-pichu-172-6", "eng").variant.Template
	if got := intPtrValue(t, pichu.SpeciesID); got != 172 {
		t.Errorf("colored Pichu species = %d, want 172", got)
	}
	if pichu.PIDPolicy == nil || pichu.PIDPolicy.Mode != "fixed" {
		t.Errorf("colored Pichu pid policy = %+v, want fixed (adapter keeps its exact PID)", pichu.PIDPolicy)
	}

	enigma := catalogVariant(t, catalog, "item-enigma-stone-536", "eng").variant.Template
	if got := intPtrValue(t, enigma.ItemID); got != 536 {
		t.Errorf("Enigma Stone item id = %d, want 536", got)
	}

	course := catalogVariant(t, catalog, "item-yellow-forest-course-course", "eng").variant.Template
	if got := intPtrValue(t, course.PokewalkerCourseID); got != 22 {
		t.Errorf("Yellow Forest course id = %d, want 22", got)
	}
	winner := catalogVariant(t, catalog, "item-winner-s-path-course-course", "eng").variant.Template
	if got := intPtrValue(t, winner.PokewalkerCourseID); got != 25 {
		t.Errorf("Winner's Path course id = %d, want 25", got)
	}
}

// The archive contains no fixed-IV pokemon template (every decoded
// template carries the zero IV sentinel), so the fixed-IV and egg
// policy combinations are pinned with synthetic fixtures validated
// through the same catalog validator the embedded data passes. The
// egg fixture follows the Manaphy-egg generation semantics:
// synthesized species, recipient trainer policy, random shiny.
func TestGiftTemplateSyntheticEggAndFixedIVFixtures(t *testing.T) {
	eggGift := syntheticEggGift()
	if err := validateGiftDefinition(eggGift); err != nil {
		t.Fatalf("synthetic egg fixture must validate: %v", err)
	}
	runtimeVariant := eggGift.snapshotByVariant["eng"]
	template := runtimeVariant.variant.Template
	if got := intPtrValue(t, template.SpeciesID); got != 490 {
		t.Errorf("egg fixture species = %d, want Manaphy 490", got)
	}
	if template.OTPolicy.Mode != "recipient" {
		t.Errorf("egg fixture trainer policy = %q, want recipient", template.OTPolicy.Mode)
	}
	if template.ShinyPolicy.Mode != "random" || template.IVPolicy.Mode != "random" {
		t.Errorf("egg fixture shiny/iv policies = %q/%q, want random/random", template.ShinyPolicy.Mode, template.IVPolicy.Mode)
	}

	broken := syntheticEggGift()
	broken.Variants[0].Template.ShinyPolicy.Mode = "always"
	if err := validateGiftDefinition(broken); err == nil {
		t.Error("egg fixture with an always-shiny policy must be rejected")
	}

	fixed := syntheticEggGift()
	fixed.Kind = "pokemon"
	fixed.GiftTypeDetail = "Pokemon"
	fixed.Variants[0].Template.IsEgg = boolPtr(false)
	fixed.Variants[0].Template.SpeciesID = intPtr(243)
	fixed.Variants[0].Template.PIDPolicy = &giftPIDPolicy{Mode: "fixed", Value: uint32Ptr(0x7AE975F0)}
	fixed.Variants[0].Template.NaturePolicy = &giftFixedValuePolicy{Mode: "fixed", Value: intPtr(int(0x7AE975F0 % 25))}
	fixed.Variants[0].Template.ShinyPolicy = &giftShinyPolicy{Mode: "never"}
	fixed.Variants[0].Template.AbilityPolicy = &giftAbilityPolicy{Mode: "only_first", AbilityID: intPtr(46)}
	fixed.Variants[0].Template.IVPolicy = &giftIVPolicy{
		Mode: "fixed",
		HP:   intPtr(31), Attack: intPtr(31), Defense: intPtr(31),
		Speed: intPtr(31), SpecialAttack: intPtr(31), SpecialDefense: intPtr(31),
	}
	fixed.Variants[0].Template.OTPolicy = &giftOTPolicy{
		Mode:      "fixed",
		TrainerID: intPtr(2071), SecretID: intPtr(53596), OriginalTrainer: "WIN2011",
		OriginalTrainerGender: intPtr(0),
	}
	fixed.Variants[0].Template.MetLocationEffective = intPtr(*fixed.Variants[0].Template.EggLocationSource + 3000)
	fixed.Variants[0].Template.EggLocationEffective = nil
	// The fixed PID above is not shiny against this trainer pair;
	// validation derives the same answer and must accept it.
	if err := validateGiftDefinition(fixed); err != nil {
		t.Fatalf("synthetic fixed-PID/fixed-IV fixture must validate: %v", err)
	}
	fixed.Variants[0].Template.ShinyPolicy.Mode = "always"
	if err := validateGiftDefinition(fixed); err == nil {
		t.Error("fixed-PID fixture with a contradictory shiny policy must be rejected")
	}
}

func boolPtr(v bool) *bool       { return &v }
func uint32Ptr(v uint32) *uint32 { return &v }

func syntheticEggGift() *giftDefinition {
	return &giftDefinition{
		GiftID:             "synthetic-manaphy-egg",
		Kind:               "egg",
		GiftTypeDetail:     "ManaphyEgg",
		Campaign:           "synthetic manaphy egg",
		CanonicalVariantID: "eng",
		Variants: []giftVariant{{
			VariantID:          "eng",
			Language:           "eng",
			TemplateGameFamily: "hgss",
			GiftTypeDetail:     "ManaphyEgg",
			TemplateSHA256:     strings.Repeat("0", 64),
			Template: giftTemplate{
				SpeciesID:            intPtr(490),
				Form:                 intPtr(0),
				IsEgg:                boolPtr(true),
				FatefulEncounter:     boolPtr(true),
				GenderPolicy:         &giftFixedValuePolicy{Mode: "fixed", Value: intPtr(2)},
				AbilityPolicy:        &giftAbilityPolicy{Mode: "any_12", AbilityID: intPtr(93)},
				NaturePolicy:         &giftFixedValuePolicy{Mode: "random_anti_shiny"},
				PIDPolicy:            &giftPIDPolicy{Mode: "random_anti_shiny"},
				ShinyPolicy:          &giftShinyPolicy{Mode: "random"},
				IVPolicy:             &giftIVPolicy{Mode: "random"},
				OTPolicy:             &giftOTPolicy{Mode: "recipient"},
				LanguagePolicy:       &giftLanguagePolicy{Mode: "fixed", Value: "recipient"},
				NicknamePolicy:       &giftNicknamePolicy{Mode: "template"},
				Friendship:           intPtr(120),
				HeldItemID:           intPtr(0),
				BallID:               intPtr(4),
				BallDPPT:             intPtr(4),
				BallHGSS:             intPtr(0),
				MetLevel:             intPtr(0),
				Level:                intPtr(1),
				OriginVersionID:      intPtr(0),
				OriginVersion:        strPtr("unspecified"),
				EggLocationSource:    intPtr(201),
				MetLocationSource:    intPtr(0),
				EggLocationEffective: intPtr(201 + 3000),
				Contest:              &giftStats{},
				EVs:                  &giftStats{},
			},
		}},
	}
}

func TestGiftCatalogRejectsMalformedDefinitions(t *testing.T) {
	rotationRaw, err := giftCatalogFS.ReadFile("gift_catalog/hgss/rotation.json")
	if err != nil {
		t.Fatal(err)
	}
	templatesRaw, err := giftCatalogFS.ReadFile("gift_catalog/hgss/templates.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseGiftCatalog(rotationRaw, templatesRaw); err != nil {
		t.Fatalf("embedded catalog must parse: %v", err)
	}

	var templates giftTemplatesFile
	if err := decodeCatalogJSON(templatesRaw, &templates); err != nil {
		t.Fatal(err)
	}
	duplicated := templates
	duplicated.Gifts = append(append([]giftDefinition{}, templates.Gifts...), templates.Gifts[0])
	raw, err := marshalCatalogForTest(duplicated)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseGiftCatalog(rotationRaw, raw); err == nil {
		t.Error("duplicate gift id must be rejected")
	}

	var rotation giftRotationFile
	if err := decodeCatalogJSON(rotationRaw, &rotation); err != nil {
		t.Fatal(err)
	}
	unknown := giftRotationFile{Epoch: rotation.Epoch, Revisions: []giftRevision{
		{EffectiveWeek: 0, OrderedGiftIDs: []string{"no-such-gift"}},
	}}
	rawRotation, err := marshalCatalogForTest(unknown)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseGiftCatalog(rawRotation, templatesRaw); err == nil {
		t.Error("rotation naming an unknown gift must be rejected")
	}

	empty := giftRotationFile{Epoch: rotation.Epoch, Revisions: []giftRevision{
		{EffectiveWeek: 0, OrderedGiftIDs: []string{}},
	}}
	rawRotation, err = marshalCatalogForTest(empty)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseGiftCatalog(rawRotation, templatesRaw); err == nil {
		t.Error("empty rotation revision must be rejected")
	}

	dropped := giftRotationFile{Epoch: rotation.Epoch, Revisions: []giftRevision{
		rotation.Revisions[0],
		{EffectiveWeek: 1, OrderedGiftIDs: rotation.Revisions[0].OrderedGiftIDs[1:]},
	}}
	rawRotation, err = marshalCatalogForTest(dropped)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseGiftCatalog(rawRotation, templatesRaw); err == nil {
		t.Error("later revision dropping a served gift must be rejected")
	}
}

func marshalCatalogForTest(v any) ([]byte, error) {
	return json.Marshal(v)
}

func TestGiftActiveScheduleArithmetic(t *testing.T) {
	catalog := mustGiftCatalog(t)
	if _, err := catalog.active("heartgold", "eng", giftEpochStart.Add(-time.Second)); err == nil {
		t.Error("no offering before the epoch Monday must be an error")
	}
	first, err := catalog.active("heartgold", "eng", giftEpochStart)
	if err != nil {
		t.Fatal(err)
	}
	if first.week != 0 || first.gift.GiftID != catalog.revisions[0].OrderedGiftIDs[0] {
		t.Errorf("week 0 selection = week %d gift %q", first.week, first.gift.GiftID)
	}
	cycle := int64(len(catalog.revisions[0].OrderedGiftIDs))
	wrapped, err := catalog.active("soulsilver", "eng", giftEpochStart.Add(time.Duration(cycle)*7*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if wrapped.gift.GiftID != first.gift.GiftID || wrapped.variant.variant.Language != first.variant.variant.Language {
		t.Errorf("wrapped selection = %q/%q, want %q/%q", wrapped.gift.GiftID, wrapped.variant.variant.Language,
			first.gift.GiftID, first.variant.variant.Language)
	}

	// A gift archived in one language only falls back to its
	// canonical variant for every requested language.
	nzone := catalog.gifts["nzone-pikachu-25"]
	if nzone == nil {
		t.Fatal("catalog has no GER-only NZone Pikachu gift")
	}
	weekIndex := int64(-1)
	for i, id := range catalog.revisions[0].OrderedGiftIDs {
		if id == "nzone-pikachu-25" {
			weekIndex = int64(i)
		}
	}
	if weekIndex < 0 {
		t.Fatal("NZone Pikachu is not scheduled")
	}
	at := giftEpochStart.Add(time.Duration(weekIndex)*7*24*time.Hour + time.Hour)
	selection, err := catalog.active("heartgold", "eng", at)
	if err != nil {
		t.Fatal(err)
	}
	if selection.variant.variant.VariantID != "ger" {
		t.Errorf("fallback variant = %q, want the archived ger variant", selection.variant.variant.VariantID)
	}
	selection, err = catalog.active("soulsilver", "ger", at)
	if err != nil {
		t.Fatal(err)
	}
	if selection.variant.variant.VariantID != "ger" {
		t.Errorf("matching-language variant = %q, want ger", selection.variant.variant.VariantID)
	}
}

func TestGiftTemplateDigestReproducible(t *testing.T) {
	catalog := mustGiftCatalog(t)
	runtimeVariant := catalogVariant(t, catalog, "night-sky-jirachi-385", "eng")
	first := runtimeVariant.snapshot
	again := catalogVariant(t, mustGiftCatalog(t), "night-sky-jirachi-385", "eng").snapshot
	if !bytes.Equal(first, again) {
		t.Fatal("snapshot bytes are not reproducible across catalog loads")
	}
	sum := sha256.Sum256(first)
	if hex.EncodeToString(runtimeVariant.digest) != hex.EncodeToString(sum[:]) {
		t.Error("stored digest does not match the canonical snapshot bytes")
	}
	if !strings.Contains(string(first), `"gift_schema":"gen4-gift-v1"`) {
		t.Error("snapshot bytes carry no schema marker")
	}
}

func TestGiftProtocolFixtures(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "protocol", "gifts", name)) // #nosec G304 -- fixed fixture path
		if err != nil {
			t.Fatalf("read gift fixture %s: %v", name, err)
		}
		return data
	}
	var claim giftClaimRequest
	if err := decodeJSONBytes(read("claim-request.json"), &claim); err != nil {
		t.Fatalf("claim fixture must decode strictly: %v", err)
	}
	if claim.GameID == nil || *claim.GameID != "heartgold" || claim.Week == nil || *claim.Week != "0" {
		t.Fatalf("claim fixture = %+v", claim)
	}
	var active giftActiveResponse
	if err := json.Unmarshal(read("active-response.json"), &active, json.RejectUnknownMembers(true)); err != nil {
		t.Fatalf("active fixture must decode strictly: %v", err)
	}
	if canonical := giftCanonical(t, read("active-response.json")); !strings.Contains(canonical, `"gift_id":"item-enigma-stone-536"`) {
		t.Fatalf("canonical active fixture = %s", canonical)
	}
	if active.GiftID != "item-enigma-stone-536" || active.AlreadyReceived {
		t.Fatalf("active fixture = %+v", active)
	}
	var receipt giftReceiptResponse
	if err := json.Unmarshal(read("receipt-response.json"), &receipt, json.RejectUnknownMembers(true)); err != nil {
		t.Fatalf("receipt fixture must decode strictly: %v", err)
	}
	if receipt.Template.GiftSchema != giftSchemaVersion {
		t.Fatalf("receipt fixture template marker = %+v", receipt.Template)
	}
	catalog := mustGiftCatalog(t)
	snapshot := catalogVariant(t, catalog, "item-enigma-stone-536", "eng").snapshot
	sum := sha256.Sum256(snapshot)
	if hex.EncodeToString(sum[:]) != active.TemplateSHA256 {
		t.Errorf("active fixture digest %q does not match catalog snapshot digest", active.TemplateSHA256)
	}
}

// Gen IV shininess compares the full 16-bit trainer/personality
// XOR (below 8), and ability policies publish the raw ability id
// separately from the slot permission derived from the PID. The
// 2009 birthday Charmander vector is the independent anchor: its
// full XOR is 7427, so it is not shiny despite sharing the low
// five shifted bits.
func TestGiftCatalogShinyAndAbilitySemantics(t *testing.T) {
	catalog := mustGiftCatalog(t)

	charmander := catalogVariant(t, catalog, "bday-charmander-2009-4", "jpn").variant.Template
	if charmander.ShinyPolicy == nil || charmander.ShinyPolicy.Mode != "never" {
		t.Errorf("2009 Charmander shiny policy = %+v, want never (full XOR 7427)", charmander.ShinyPolicy)
	}
	if testPID, testTID, testSID := uint32(1665328979), 7209, 34107; (testTID ^ testSID ^ int(testPID>>16) ^ int(testPID&0xFFFF)) < 8 {
		t.Fatalf("test vector sanity: full XOR = %d, want >= 8", testTID^testSID^int(testPID>>16)^int(testPID&0xFFFF))
	}

	abilityOf := func(snapshot []byte) map[string]any {
		t.Helper()
		var decoded map[string]any
		if err := json.Unmarshal(snapshot, &decoded); err != nil {
			t.Fatal(err)
		}
		policy, ok := decoded["ability_policy"].(map[string]any)
		if !ok {
			t.Fatalf("snapshot ability_policy = %v, want an object", decoded["ability_policy"])
		}
		return policy
	}

	// Mew's raw ability id is 28 (Synchronize); that is an ability
	// id, not a slot. Its PID is generated anti-shiny, so the slot
	// permission follows the generated PID's low bit.
	mew := catalogVariant(t, catalog, "anniversary-mew-151", "eng")
	if policy := abilityOf(mew.snapshot); policy["mode"] != "pid_low_bit" || policy["ability_id"] != float64(28) {
		t.Errorf("Mew ability policy = %v, want mode pid_low_bit with ability_id 28", policy)
	}

	// Goon's Scizor has a fixed even PID and raw ability id 68:
	// the permission is the first slot, not the number 68.
	scizor := catalogVariant(t, catalog, "goon-s-scizor-212", "jpn")
	if policy := abilityOf(scizor.snapshot); policy["mode"] != "only_first" || policy["ability_id"] != float64(68) {
		t.Errorf("Scizor ability policy = %v, want mode only_first with ability_id 68", policy)
	}

	// The synthetic fixed-PID fixture with the Charmander vector
	// must validate as never-shiny and reject always-shiny.
	fixed := syntheticEggGift()
	fixed.Kind = "pokemon"
	fixed.GiftTypeDetail = "Pokemon"
	fixed.Variants[0].Template.IsEgg = boolPtr(false)
	fixed.Variants[0].Template.SpeciesID = intPtr(4)
	fixed.Variants[0].Template.PIDPolicy = &giftPIDPolicy{Mode: "fixed", Value: uint32Ptr(1665328979)}
	fixed.Variants[0].Template.NaturePolicy = &giftFixedValuePolicy{Mode: "fixed", Value: intPtr(int(1665328979 % 25))}
	fixed.Variants[0].Template.ShinyPolicy = &giftShinyPolicy{Mode: "never"}
	fixed.Variants[0].Template.AbilityPolicy = &giftAbilityPolicy{Mode: "only_second", AbilityID: intPtr(66)}
	fixed.Variants[0].Template.OTPolicy = &giftOTPolicy{
		Mode: "fixed", TrainerID: intPtr(7209), SecretID: intPtr(34107),
		OriginalTrainer: "test", OriginalTrainerGender: intPtr(0),
	}
	fixed.Variants[0].Template.MetLocationEffective = intPtr(*fixed.Variants[0].Template.EggLocationSource + 3000)
	fixed.Variants[0].Template.EggLocationEffective = nil
	if err := validateGiftDefinition(fixed); err != nil {
		t.Fatalf("Charmander-vector fixture must validate as never-shiny: %v", err)
	}
	fixed.Variants[0].Template.ShinyPolicy.Mode = "always"
	if err := validateGiftDefinition(fixed); err == nil {
		t.Error("Charmander-vector fixture with always-shiny policy must be rejected")
	}
}

// The Ranger Manaphy Egg is a real scheduled distribution, not
// only a synthetic fixture: one logical egg gift whose recipient
// determines trainer, language, origin version, PID and IVs.
func TestGiftCatalogIncludesRangerManaphyEgg(t *testing.T) {
	catalog := mustGiftCatalog(t)
	egg := catalogVariant(t, catalog, "ranger-manaphy-egg", "eng")
	gift, ok := catalog.gifts["ranger-manaphy-egg"]
	if !ok {
		t.Fatal("catalog has no ranger-manaphy-egg gift")
	}
	if gift.Kind != "egg" || gift.GiftTypeDetail != "ManaphyEgg" {
		t.Errorf("ranger egg kind/type = %q/%q, want egg/ManaphyEgg", gift.Kind, gift.GiftTypeDetail)
	}
	template := egg.variant.Template
	if got := intPtrValue(t, template.SpeciesID); got != 490 {
		t.Errorf("ranger egg species = %d, want Manaphy 490", got)
	}
	if template.IsEgg == nil || !*template.IsEgg {
		t.Error("ranger egg template is not marked is_egg")
	}
	if template.OTPolicy == nil || template.OTPolicy.Mode != "recipient" {
		t.Errorf("ranger egg trainer policy = %+v, want recipient", template.OTPolicy)
	}
	if template.LanguagePolicy == nil || template.LanguagePolicy.Value != "recipient" {
		t.Errorf("ranger egg language policy = %+v, want recipient", template.LanguagePolicy)
	}
	if template.ShinyPolicy == nil || template.ShinyPolicy.Mode != "random" || template.IVPolicy == nil || template.IVPolicy.Mode != "random" {
		t.Errorf("ranger egg shiny/iv = %+v/%+v, want random/random", template.ShinyPolicy, template.IVPolicy)
	}
	if template.PIDPolicy == nil || template.PIDPolicy.Mode != "random" || template.NaturePolicy == nil || template.NaturePolicy.Mode != "random" {
		t.Errorf("ranger egg pid/nature = %+v/%+v, want random/random", template.PIDPolicy, template.NaturePolicy)
	}
	if template.EggLocationEffective == nil || *template.EggLocationEffective != 3001 {
		t.Errorf("ranger egg location = %v, want 3001 (Ranger)", template.EggLocationEffective)
	}
	var snapshot map[string]any
	if err := json.Unmarshal(egg.snapshot, &snapshot); err != nil {
		t.Fatal(err)
	}
	policy, ok := snapshot["ability_policy"].(map[string]any)
	// Hydration is ability 93 in the pinned HGSS constants
	// (ABILITY_HYDRATION 93; 67 is ABILITY_TORRENT), and it is
	// Manaphy's only ability, synthesized by the pinned PKHeX
	// PGT ManaphyEgg conversion.
	if !ok || policy["mode"] != "any_12" || policy["ability_id"] != float64(93) {
		t.Errorf("ranger egg ability policy = %v, want mode any_12 with ability_id 93 (Hydration)", snapshot["ability_policy"])
	}
	scheduled := false
	for _, id := range catalog.revisions[len(catalog.revisions)-1].OrderedGiftIDs {
		if id == "ranger-manaphy-egg" {
			scheduled = true
		}
	}
	if !scheduled {
		t.Error("ranger-manaphy-egg is not in the active rotation")
	}
}
