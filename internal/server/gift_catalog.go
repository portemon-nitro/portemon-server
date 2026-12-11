package server

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"regexp"
	"strconv"
	"time"
)

// The embedded weekly gift catalog: immutable factual generation
// templates plus the editable rotation schedule. The catalog is
// validated in full at startup; an invalid catalog prevents serving
// rather than offering a partial or fabricated gift.

//go:embed gift_catalog/hgss/rotation.json gift_catalog/hgss/templates.json gift_catalog/hgss/manifest.json
var giftCatalogFS embed.FS

const giftSchemaVersion = "gen4-gift-v1"

var giftEpochStart = time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC)

var giftIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,95}$`)

var giftLanguages = map[string]bool{
	"eng": true, "jpn": true, "kor": true, "fre": true,
	"ger": true, "ita": true, "spa": true,
}

var giftGames = map[string]bool{
	"heartgold": true, "soulsilver": true,
}

var giftKinds = map[string]bool{
	"pokemon": true, "egg": true, "item": true, "pokewalker_course": true,
}

var giftTypeDetails = map[string]bool{
	"None": true, "Pokemon": true, "PokemonEgg": true, "Item": true,
	"Rule": true, "Goods": true, "HasSubType": true, "ManaphyEgg": true,
	"MemberCard": true, "OaksLetter": true, "AzureFlute": true,
	"PoketchApp": true, "SecretKey": true, "PokemonMovie": true,
	"PokewalkerCourse": true, "MemorialPhoto": true,
}

type giftRotationFile struct {
	Epoch     string         `json:"epoch"`
	Revisions []giftRevision `json:"revisions"`
}

type giftRevision struct {
	EffectiveWeek  int64    `json:"effective_week"`
	OrderedGiftIDs []string `json:"ordered_gift_ids"`
}

type giftTemplatesFile struct {
	GiftSchema string           `json:"gift_schema"`
	Gifts      []giftDefinition `json:"gifts"`
}

type giftDefinition struct {
	GiftID             string        `json:"gift_id"`
	Kind               string        `json:"kind"`
	GiftTypeDetail     string        `json:"gift_type_detail"`
	Campaign           string        `json:"campaign"`
	CanonicalVariantID string        `json:"canonical_variant_id"`
	Variants           []giftVariant `json:"variants"`
	snapshotByVariant  map[string]giftRuntimeVariant
}

type giftVariant struct {
	VariantID          string       `json:"variant_id"`
	Language           string       `json:"language"`
	SourceCardID       int          `json:"source_card_id"`
	OriginalCardID     int          `json:"original_card_id"`
	Compatibility      int          `json:"compatibility"`
	FilenameGameMask   *string      `json:"filename_game_mask"`
	TemplateGameFamily string       `json:"template_game_family"`
	SourceRegion       string       `json:"source_region"`
	Provenance         string       `json:"provenance"`
	GiftTypeDetail     string       `json:"gift_type_detail"`
	TemplateSHA256     string       `json:"template_sha256"`
	Template           giftTemplate `json:"template"`
}

type giftPIDPolicy struct {
	Mode  string  `json:"mode"`
	Value *uint32 `json:"value,omitempty"`
}

type giftShinyPolicy struct {
	Mode string `json:"mode"`
}

type giftIVPolicy struct {
	Mode           string `json:"mode"`
	HP             *int   `json:"hp,omitempty"`
	Attack         *int   `json:"attack,omitempty"`
	Defense        *int   `json:"defense,omitempty"`
	Speed          *int   `json:"speed,omitempty"`
	SpecialAttack  *int   `json:"special_attack,omitempty"`
	SpecialDefense *int   `json:"special_defense,omitempty"`
}

type giftFixedValuePolicy struct {
	Mode  string `json:"mode"`
	Value *int   `json:"value,omitempty"`
}

// giftAbilityPolicy separates the raw historical ability id stored
// in the source template from the derived slot permission. The
// raw ability_id is authoritative for ordinary historical mon
// conversion: the pinned HGSS conversion selects the PID and
// recalculates gender without re-deriving the ability, and the
// pinned PKHeX PGT conversion likewise retains the forced
// ability when generating a new PID. The mode is derived
// metadata describing which slot that raw id occupies for a
// fixed PID (or, for a generated PID, the nominal slot
// permission); a generator must not override ability_id from
// the mode. The Ranger Manaphy egg takes either slot of its
// single-ability species.
type giftAbilityPolicy struct {
	Mode      string `json:"mode"`
	AbilityID *int   `json:"ability_id,omitempty"`
}

type giftOTPolicy struct {
	Mode                  string `json:"mode"`
	TrainerID             *int   `json:"trainer_id,omitempty"`
	SecretID              *int   `json:"secret_id,omitempty"`
	OriginalTrainer       string `json:"original_trainer,omitempty"`
	OriginalTrainerGender *int   `json:"original_trainer_gender,omitempty"`
}

type giftLanguagePolicy struct {
	Mode  string `json:"mode"`
	Value string `json:"value,omitempty"`
}

type giftNicknamePolicy struct {
	Mode        string `json:"mode"`
	Value       string `json:"value,omitempty"`
	IsNicknamed bool   `json:"is_nicknamed"`
}

type giftMove struct {
	MoveID int `json:"move_id"`
	PP     int `json:"pp"`
	PPUps  int `json:"pp_ups"`
}

type giftStats struct {
	Cool           int `json:"cool,omitempty"`
	Beauty         int `json:"beauty,omitempty"`
	Cute           int `json:"cute,omitempty"`
	Smart          int `json:"smart,omitempty"`
	Tough          int `json:"tough,omitempty"`
	Sheen          int `json:"sheen,omitempty"`
	HP             int `json:"hp,omitempty"`
	Attack         int `json:"attack,omitempty"`
	Defense        int `json:"defense,omitempty"`
	Speed          int `json:"speed,omitempty"`
	SpecialAttack  int `json:"special_attack,omitempty"`
	SpecialDefense int `json:"special_defense,omitempty"`
}

// giftTemplate carries factual decoded generation fields. Policies
// are explicit tagged values; absence of a field never means a
// random policy by convention.
type giftTemplate struct {
	SpeciesID            *int                  `json:"species_id,omitempty"`
	Form                 *int                  `json:"form,omitempty"`
	IsEgg                *bool                 `json:"is_egg,omitempty"`
	FatefulEncounter     *bool                 `json:"fateful_encounter,omitempty"`
	GenderPolicy         *giftFixedValuePolicy `json:"gender_policy,omitempty"`
	AbilityPolicy        *giftAbilityPolicy    `json:"ability_policy,omitempty"`
	NaturePolicy         *giftFixedValuePolicy `json:"nature_policy,omitempty"`
	PIDPolicy            *giftPIDPolicy        `json:"pid_policy,omitempty"`
	ShinyPolicy          *giftShinyPolicy      `json:"shiny_policy,omitempty"`
	IVPolicy             *giftIVPolicy         `json:"iv_policy,omitempty"`
	OTPolicy             *giftOTPolicy         `json:"original_trainer_policy,omitempty"`
	LanguagePolicy       *giftLanguagePolicy   `json:"language_policy,omitempty"`
	NicknamePolicy       *giftNicknamePolicy   `json:"nickname_policy,omitempty"`
	Friendship           *int                  `json:"friendship,omitempty"`
	HeldItemID           *int                  `json:"held_item_id,omitempty"`
	BallID               *int                  `json:"ball_id,omitempty"`
	BallDPPT             *int                  `json:"ball_dppt,omitempty"`
	BallHGSS             *int                  `json:"ball_hgss,omitempty"`
	MetLevel             *int                  `json:"met_level,omitempty"`
	Level                *int                  `json:"level,omitempty"`
	OriginVersionID      *int                  `json:"origin_version_id,omitempty"`
	OriginVersion        *string               `json:"origin_version,omitempty"`
	EggLocationSource    *int                  `json:"egg_location_source,omitempty"`
	MetLocationSource    *int                  `json:"met_location_source,omitempty"`
	MetLocationEffective *int                  `json:"met_location_effective,omitempty"`
	EggLocationEffective *int                  `json:"egg_location_effective,omitempty"`
	Contest              *giftStats            `json:"contest,omitempty"`
	EVs                  *giftStats            `json:"evs,omitempty"`
	Moves                []giftMove            `json:"moves,omitempty"`
	Ribbons              []string              `json:"ribbons,omitempty"`
	ItemID               *int                  `json:"item_id,omitempty"`
	ItemSubID            *int                  `json:"item_sub_id,omitempty"`
	PokewalkerCourseID   *int                  `json:"pokewalker_course_id,omitempty"`
}

// giftTemplateSnapshot is the immutable per-variant template stored
// with each receipt. Its canonical encoding is the receipt blob and
// the digest input.
type giftTemplateSnapshot struct {
	GiftSchema string `json:"gift_schema"`
	GiftID     string `json:"gift_id"`
	VariantID  string `json:"variant_id"`
	Kind       string `json:"kind"`
	giftTemplate
}

type giftRuntimeVariant struct {
	variant  giftVariant
	snapshot []byte
	digest   []byte
}

type giftCatalog struct {
	revisions []giftRevision
	gifts     map[string]*giftDefinition
}

type giftSelection struct {
	gift          *giftDefinition
	variant       *giftRuntimeVariant
	week          int64
	revisionStart int64
	weekStart     time.Time
	weekEnd       time.Time
	revisionToken string
}

func loadGiftCatalog() (*giftCatalog, error) {
	rotationRaw, err := giftCatalogFS.ReadFile("gift_catalog/hgss/rotation.json")
	if err != nil {
		return nil, fmt.Errorf("gift catalog: %w", err)
	}
	templatesRaw, err := giftCatalogFS.ReadFile("gift_catalog/hgss/templates.json")
	if err != nil {
		return nil, fmt.Errorf("gift catalog: %w", err)
	}
	manifestRaw, err := giftCatalogFS.ReadFile("gift_catalog/hgss/manifest.json")
	if err != nil {
		return nil, fmt.Errorf("gift catalog: %w", err)
	}
	if len(manifestRaw) == 0 {
		return nil, fmt.Errorf("gift catalog: empty source manifest")
	}
	return parseGiftCatalog(rotationRaw, templatesRaw)
}

func decodeCatalogJSON(raw []byte, dst any) error {
	if err := json.Unmarshal(raw, dst, json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	return nil
}

func parseGiftCatalog(rotationRaw, templatesRaw []byte) (*giftCatalog, error) {
	var rotation giftRotationFile
	if err := decodeCatalogJSON(rotationRaw, &rotation); err != nil {
		return nil, fmt.Errorf("gift catalog rotation: %w", err)
	}
	var templates giftTemplatesFile
	if err := decodeCatalogJSON(templatesRaw, &templates); err != nil {
		return nil, fmt.Errorf("gift catalog templates: %w", err)
	}
	if templates.GiftSchema != giftSchemaVersion {
		return nil, fmt.Errorf("gift catalog: schema %q", templates.GiftSchema)
	}
	epoch, err := time.Parse(time.RFC3339, rotation.Epoch)
	if err != nil || !epoch.Equal(giftEpochStart) {
		return nil, fmt.Errorf("gift catalog: rotation epoch %q", rotation.Epoch)
	}
	if len(rotation.Revisions) == 0 {
		return nil, fmt.Errorf("gift catalog: no revisions")
	}
	catalog := &giftCatalog{
		gifts: make(map[string]*giftDefinition, len(templates.Gifts)),
	}
	for i := range templates.Gifts {
		gift := &templates.Gifts[i]
		if err := validateGiftDefinition(gift); err != nil {
			return nil, err
		}
		if _, dup := catalog.gifts[gift.GiftID]; dup {
			return nil, fmt.Errorf("gift catalog: duplicate gift id %q", gift.GiftID)
		}
		catalog.gifts[gift.GiftID] = gift
	}
	if len(catalog.gifts) == 0 {
		return nil, fmt.Errorf("gift catalog: no gifts")
	}
	servedBefore := map[string]bool{}
	previousEffective := int64(-1)
	for ri, revision := range rotation.Revisions {
		if revision.EffectiveWeek <= previousEffective {
			return nil, fmt.Errorf("gift catalog: revision effective weeks not increasing at %d", ri)
		}
		previousEffective = revision.EffectiveWeek
		if ri == 0 && revision.EffectiveWeek != 0 {
			return nil, fmt.Errorf("gift catalog: first revision effective week %d, want 0", revision.EffectiveWeek)
		}
		if len(revision.OrderedGiftIDs) == 0 {
			return nil, fmt.Errorf("gift catalog: empty revision at week %d", revision.EffectiveWeek)
		}
		inRevision := map[string]bool{}
		for _, id := range revision.OrderedGiftIDs {
			if inRevision[id] {
				return nil, fmt.Errorf("gift catalog: duplicate gift %q in revision", id)
			}
			inRevision[id] = true
			if _, known := catalog.gifts[id]; !known {
				return nil, fmt.Errorf("gift catalog: unknown gift %q in revision", id)
			}
		}
		for id := range servedBefore {
			if !inRevision[id] {
				return nil, fmt.Errorf("gift catalog: gift %q removed by later revision", id)
			}
		}
		for id := range inRevision {
			servedBefore[id] = true
		}
	}
	for id := range catalog.gifts {
		if !servedBefore[id] {
			return nil, fmt.Errorf("gift catalog: gift %q is never scheduled", id)
		}
	}
	last := rotation.Revisions[len(rotation.Revisions)-1]
	for id := range catalog.gifts {
		found := false
		for _, scheduled := range last.OrderedGiftIDs {
			if scheduled == id {
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("gift catalog: gift %q missing from latest revision", id)
		}
	}
	catalog.revisions = rotation.Revisions
	return catalog, nil
}

func validateGiftDefinition(gift *giftDefinition) error {
	if !giftIDPattern.MatchString(gift.GiftID) {
		return fmt.Errorf("gift catalog: invalid gift id %q", gift.GiftID)
	}
	if !giftKinds[gift.Kind] {
		return fmt.Errorf("gift catalog: gift %q kind %q", gift.GiftID, gift.Kind)
	}
	if !giftTypeDetails[gift.GiftTypeDetail] {
		return fmt.Errorf("gift catalog: gift %q type detail %q", gift.GiftID, gift.GiftTypeDetail)
	}
	if len(gift.Variants) == 0 {
		return fmt.Errorf("gift catalog: gift %q has no variants", gift.GiftID)
	}
	gift.snapshotByVariant = map[string]giftRuntimeVariant{}
	canonicalFound := false
	for i := range gift.Variants {
		variant := &gift.Variants[i]
		if !giftLanguages[variant.Language] || variant.VariantID != variant.Language {
			return fmt.Errorf("gift catalog: gift %q variant %q", gift.GiftID, variant.VariantID)
		}
		if !validSHA256Hex(variant.TemplateSHA256) {
			return fmt.Errorf("gift catalog: gift %q variant %q source template digest is malformed", gift.GiftID, variant.VariantID)
		}
		if variant.VariantID == gift.CanonicalVariantID {
			canonicalFound = true
		}
		if _, dup := gift.snapshotByVariant[variant.VariantID]; dup {
			return fmt.Errorf("gift catalog: gift %q duplicate variant %q", gift.GiftID, variant.VariantID)
		}
		if err := validateGiftTemplate(gift, variant); err != nil {
			return err
		}
		snapshot := giftTemplateSnapshot{
			GiftSchema:   giftSchemaVersion,
			GiftID:       gift.GiftID,
			VariantID:    variant.VariantID,
			Kind:         gift.Kind,
			giftTemplate: variant.Template,
		}
		encoded, err := json.Marshal(snapshot)
		if err != nil {
			return fmt.Errorf("gift catalog: gift %q snapshot: %w", gift.GiftID, err)
		}
		if len(encoded) > 16384 {
			return fmt.Errorf("gift catalog: gift %q template exceeds 16 KiB", gift.GiftID)
		}
		digest := sha256.Sum256(encoded)
		gift.snapshotByVariant[variant.VariantID] = giftRuntimeVariant{
			variant: *variant, snapshot: encoded, digest: digest[:],
		}
	}
	if !canonicalFound {
		return fmt.Errorf("gift catalog: gift %q canonical variant missing", gift.GiftID)
	}
	return nil
}

func intInRange(v *int, lo, hi int) bool {
	return v != nil && *v >= lo && *v <= hi
}

func validateGiftTemplate(gift *giftDefinition, variant *giftVariant) error {
	t := &variant.Template
	fail := func(format string, args ...any) error {
		return fmt.Errorf("gift catalog: gift %q variant %q: %s", gift.GiftID, variant.VariantID, fmt.Sprintf(format, args...))
	}
	if gift.Kind == "item" || gift.Kind == "pokewalker_course" {
		if t.SpeciesID != nil || t.PIDPolicy != nil {
			return fail("item template carries pokemon fields")
		}
		if gift.Kind == "item" {
			if !intInRange(t.ItemID, 0, 65535) || !intInRange(t.ItemSubID, 0, 65535) {
				return fail("item ids out of range")
			}
		} else if !intInRange(t.PokewalkerCourseID, 0, 255) {
			return fail("course id out of range")
		}
		return nil
	}
	// Pokemon and egg templates.
	required := []*int{
		t.SpeciesID, t.Form, t.Friendship, t.HeldItemID, t.BallID,
		t.BallDPPT, t.BallHGSS, t.MetLevel, t.Level, t.OriginVersionID,
		t.EggLocationSource, t.MetLocationSource,
	}
	for _, field := range required {
		if field == nil {
			return fail("pokemon template missing a required field")
		}
	}
	if t.IsEgg == nil || t.FatefulEncounter == nil || t.GenderPolicy == nil ||
		t.AbilityPolicy == nil || t.NaturePolicy == nil || t.PIDPolicy == nil ||
		t.ShinyPolicy == nil || t.IVPolicy == nil || t.OTPolicy == nil ||
		t.LanguagePolicy == nil || t.NicknamePolicy == nil || t.OriginVersion == nil ||
		t.Contest == nil || t.EVs == nil {
		return fail("pokemon template missing a required policy")
	}
	if !intInRange(t.SpeciesID, 1, 493) || !intInRange(t.Form, 0, 31) {
		return fail("species or form out of range")
	}
	if gift.Kind == "egg" && !*t.IsEgg {
		return fail("egg gift without egg state")
	}
	if !intInRange(t.Level, 0, 100) || !intInRange(t.MetLevel, 0, 100) {
		return fail("level out of range")
	}
	if !intInRange(t.BallID, 0, 255) || !intInRange(t.BallDPPT, 0, 255) || !intInRange(t.BallHGSS, 0, 255) {
		return fail("ball out of range")
	}
	if *t.BallID != max(*t.BallDPPT, *t.BallHGSS) {
		return fail("ball mismatch")
	}
	if !intInRange(t.Friendship, 0, 255) || !intInRange(t.HeldItemID, 0, 65535) {
		return fail("friendship or held item out of range")
	}
	if !intInRange(t.GenderPolicy.Value, 0, 3) || t.GenderPolicy.Mode != "fixed" {
		return fail("gender policy")
	}
	if !intInRange(t.AbilityPolicy.AbilityID, 0, 255) {
		return fail("ability policy id")
	}
	switch t.AbilityPolicy.Mode {
	case "only_first", "only_second", "pid_low_bit", "any_12":
	default:
		return fail("ability policy mode")
	}
	if gift.GiftTypeDetail == "ManaphyEgg" && t.AbilityPolicy.Mode != "any_12" {
		return fail("manaphy egg ability policy")
	}
	if gift.GiftTypeDetail == "ManaphyEgg" && *t.AbilityPolicy.AbilityID != 93 {
		// Manaphy's only ability is Hydration, ability 93 in the
		// pinned HGSS constants (67 is Torrent); the pinned PKHeX
		// ManaphyEgg conversion synthesizes exactly that ability.
		return fail("manaphy egg ability id")
	}
	pidMode := t.PIDPolicy.Mode
	switch pidMode {
	case "fixed":
		if t.PIDPolicy.Value == nil || *t.PIDPolicy.Value <= 1 {
			return fail("fixed pid")
		}
	case "random_anti_shiny", "random":
		if t.PIDPolicy.Value != nil {
			return fail("random pid carries a value")
		}
	default:
		return fail("pid policy mode")
	}
	switch t.ShinyPolicy.Mode {
	case "always", "never", "random":
	default:
		return fail("shiny policy mode")
	}
	if *t.IsEgg && t.ShinyPolicy.Mode != "random" && gift.Kind == "egg" {
		return fail("egg shiny policy")
	}
	if pidMode == "random_anti_shiny" && !*t.IsEgg && t.ShinyPolicy.Mode != "never" {
		return fail("anti-shiny pid policy")
	}
	switch t.IVPolicy.Mode {
	case "random":
		if t.IVPolicy.HP != nil || t.IVPolicy.Attack != nil || t.IVPolicy.Defense != nil ||
			t.IVPolicy.Speed != nil || t.IVPolicy.SpecialAttack != nil || t.IVPolicy.SpecialDefense != nil {
			return fail("random iv carries values")
		}
	case "fixed":
		for _, v := range []*int{
			t.IVPolicy.HP, t.IVPolicy.Attack, t.IVPolicy.Defense,
			t.IVPolicy.Speed, t.IVPolicy.SpecialAttack, t.IVPolicy.SpecialDefense,
		} {
			if !intInRange(v, 0, 31) {
				return fail("fixed iv out of range")
			}
		}
	default:
		return fail("iv policy mode")
	}
	switch t.OTPolicy.Mode {
	case "fixed":
		if t.OTPolicy.TrainerID == nil || t.OTPolicy.SecretID == nil || t.OTPolicy.OriginalTrainer == "" ||
			t.OTPolicy.OriginalTrainerGender == nil {
			return fail("fixed trainer policy incomplete")
		}
		if !intInRange(t.OTPolicy.TrainerID, 0, 65535) || !intInRange(t.OTPolicy.SecretID, 0, 65535) ||
			!intInRange(t.OTPolicy.OriginalTrainerGender, 0, 1) {
			return fail("fixed trainer policy range")
		}
	case "recipient":
		if t.OTPolicy.TrainerID != nil || t.OTPolicy.SecretID != nil || t.OTPolicy.OriginalTrainer != "" {
			return fail("recipient trainer policy carries fixed fields")
		}
	default:
		return fail("trainer policy mode")
	}
	if t.LanguagePolicy.Mode != "fixed" || (!giftLanguages[t.LanguagePolicy.Value] && t.LanguagePolicy.Value != "recipient") {
		return fail("language policy")
	}
	if t.NicknamePolicy.Mode != "template" {
		return fail("nickname policy")
	}
	if t.NaturePolicy.Mode == "fixed" {
		if !intInRange(t.NaturePolicy.Value, 0, 24) {
			return fail("nature value")
		}
		if pidMode == "fixed" && *t.NaturePolicy.Value != int(*t.PIDPolicy.Value%25) {
			return fail("nature does not match fixed pid")
		}
	} else if t.NaturePolicy.Mode != pidMode {
		return fail("nature policy does not match pid policy")
	}
	if pidMode == "fixed" && gift.GiftTypeDetail != "ManaphyEgg" {
		pid := *t.PIDPolicy.Value
		wantAbility := "only_first"
		if pid&1 == 1 {
			wantAbility = "only_second"
		}
		if t.AbilityPolicy.Mode != wantAbility {
			return fail("ability policy does not match fixed pid parity")
		}
	}
	if pidMode != "fixed" && gift.GiftTypeDetail != "ManaphyEgg" && t.AbilityPolicy.Mode != "pid_low_bit" {
		return fail("generated pid ability policy")
	}
	if pidMode == "fixed" && t.OTPolicy.Mode == "fixed" && !*t.IsEgg {
		// Gen IV shininess compares the full 16-bit XOR of the
		// trainer ids and both PID halves: shiny exactly when
		// TID ^ SID ^ PID-high ^ PID-low is below 8. Masking the
		// shifted values to five bits would accept false shinies.
		pid := *t.PIDPolicy.Value
		xor := uint32(*t.OTPolicy.TrainerID^*t.OTPolicy.SecretID) ^ (pid >> 16) ^ (pid & 0xFFFF)
		want := "never"
		if xor < 8 {
			want = "always"
		}
		if t.ShinyPolicy.Mode != want {
			return fail("shiny policy does not match fixed pid and trainer ids")
		}
	}
	if len(t.Moves) > 4 {
		return fail("too many moves")
	}
	for _, move := range t.Moves {
		if move.MoveID < 1 || move.MoveID > 65535 || move.PP < 0 || move.PP > 255 || move.PPUps < 0 || move.PPUps > 3 {
			return fail("move out of range")
		}
	}
	seenRibbons := map[string]bool{}
	for _, ribbon := range t.Ribbons {
		if !giftIDPattern.MatchString(ribbon) || seenRibbons[ribbon] {
			return fail("ribbon %q", ribbon)
		}
		seenRibbons[ribbon] = true
	}
	if gift.Kind == "egg" {
		if t.EggLocationEffective == nil || t.MetLocationEffective != nil {
			return fail("egg location policy")
		}
		if *t.EggLocationEffective != *t.EggLocationSource+3000 {
			return fail("egg location mismatch")
		}
	} else {
		if t.MetLocationEffective == nil || t.EggLocationEffective != nil {
			return fail("met location policy")
		}
		if *t.MetLocationEffective != *t.EggLocationSource+3000 {
			return fail("met location mismatch")
		}
	}
	return nil
}

func (c *giftCatalog) active(gameID, language string, now time.Time) (giftSelection, error) {
	var selection giftSelection
	if !giftGames[gameID] {
		return selection, invalidRequest("game_id must be heartgold or soulsilver")
	}
	if !giftLanguages[language] {
		return selection, invalidRequest("language must be a supported language")
	}
	utc := now.UTC()
	if utc.Before(giftEpochStart) {
		return selection, notFoundError()
	}
	week := int64(utc.Sub(giftEpochStart) / (7 * 24 * time.Hour))
	var revision *giftRevision
	for i := range c.revisions {
		if c.revisions[i].EffectiveWeek <= week {
			revision = &c.revisions[i]
		}
	}
	if revision == nil || len(revision.OrderedGiftIDs) == 0 {
		return selection, notFoundError()
	}
	offset := (week - revision.EffectiveWeek) % int64(len(revision.OrderedGiftIDs))
	giftID := revision.OrderedGiftIDs[offset]
	gift := c.gifts[giftID]
	variantID := language
	runtimeVariant, ok := gift.snapshotByVariant[variantID]
	if !ok {
		variantID = gift.CanonicalVariantID
		runtimeVariant = gift.snapshotByVariant[variantID]
	}
	selection = giftSelection{
		gift:          gift,
		variant:       &runtimeVariant,
		week:          week,
		revisionStart: revision.EffectiveWeek,
		weekStart:     giftEpochStart.Add(time.Duration(week) * 7 * 24 * time.Hour),
		weekEnd:       giftEpochStart.Add(time.Duration(week+1) * 7 * 24 * time.Hour),
		revisionToken: strconv.FormatInt(revision.EffectiveWeek, 10),
	}
	return selection, nil
}

func (v *giftRuntimeVariant) digestHex() string {
	return hex.EncodeToString(v.digest)
}
