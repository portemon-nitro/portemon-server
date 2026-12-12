package server

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"slices"
	"strings"
)

// Wire envelopes for the sealed battle relay. The server validates
// shapes, sizes, and digests of opaque client payloads; it never
// interprets team or choice bytes.

const (
	battleTeamSchema     = "gen4-team-v1"
	battleChoiceSchema   = "gen4-choice-batch-v1"
	battleRNGAlgorithm   = "gen4-lcrng"
	maxBattleTeamBytes   = 64 << 10
	maxBattleChoiceBytes = 8 << 10
	maxBattleSetupBody   = 96 << 10
	maxBattleSnapshot    = 256 << 10
)

// --- diagnostics declarations ---

type battleMod struct {
	ID      string `json:"id"`
	Version string `json:"version"`
}

// battleDiagnostics is the client-sent declaration block carried by
// one setup. It is opaque claim data: the server validates its
// shape and reports it back, but never contacts or interprets it.
type battleDiagnostics struct {
	ClientVersion string      `json:"client_version"`
	ClientCommit  *string     `json:"client_commit"`
	Mods          []battleMod `json:"mods"`
}

type battleModWire struct {
	ID      *string `json:"id"`
	Version *string `json:"version"`
}

type battleDiagnosticsWire struct {
	ClientVersion *string         `json:"client_version"`
	ClientCommit  *string         `json:"client_commit"`
	Mods          []battleModWire `json:"mods"`
}

func printableASCIIVisible(value string, maxLen int) bool {
	if len(value) < 1 || len(value) > maxLen {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 33 || value[i] > 126 {
			return false
		}
	}
	return true
}

// validateBattleDiagnostics converts the strict wire shape into the
// canonical stored form, rejecting malformed declarations.
func validateBattleDiagnostics(wire *battleDiagnosticsWire) (battleDiagnostics, *apiError) {
	if wire == nil || wire.ClientVersion == nil || wire.Mods == nil {
		return battleDiagnostics{}, invalidRequest("diagnostics requires client_version, client_commit, and mods")
	}
	if !validOnlineIdentifier(*wire.ClientVersion) {
		return battleDiagnostics{}, invalidRequest("diagnostics client_version is invalid")
	}
	if wire.ClientCommit != nil {
		commit := *wire.ClientCommit
		if len(commit) != 40 || !validLowerHex(commit) {
			return battleDiagnostics{}, invalidRequest("diagnostics client_commit must be null or a lowercase 40-character commit")
		}
	}
	if len(wire.Mods) > 32 {
		return battleDiagnostics{}, invalidRequest("diagnostics mods exceeds 32 entries")
	}
	mods := make([]battleMod, 0, len(wire.Mods))
	seen := map[string]bool{}
	for _, mod := range wire.Mods {
		if mod.ID == nil || mod.Version == nil {
			return battleDiagnostics{}, invalidRequest("diagnostics mods require id and version")
		}
		if !validOnlineIdentifier(*mod.ID) {
			return battleDiagnostics{}, invalidRequest("diagnostics mod id is invalid")
		}
		if !printableASCIIVisible(*mod.Version, 64) {
			return battleDiagnostics{}, invalidRequest("diagnostics mod version is invalid")
		}
		if seen[*mod.ID] {
			return battleDiagnostics{}, invalidRequest("diagnostics mod ids must be distinct")
		}
		seen[*mod.ID] = true
		mods = append(mods, battleMod{ID: *mod.ID, Version: *mod.Version})
	}
	var commit *string
	if wire.ClientCommit != nil {
		value := *wire.ClientCommit
		commit = &value
	}
	return battleDiagnostics{
		ClientVersion: *wire.ClientVersion,
		ClientCommit:  commit,
		Mods:          mods,
	}, nil
}

func cloneBattleDiagnostics(in battleDiagnostics) battleDiagnostics {
	out := in
	out.Mods = slices.Clone(in.Mods)
	if in.ClientCommit != nil {
		value := *in.ClientCommit
		out.ClientCommit = &value
	}
	return out
}

func battleDiagnosticsEqual(a, b battleDiagnostics) bool {
	if a.ClientVersion != b.ClientVersion {
		return false
	}
	if (a.ClientCommit == nil) != (b.ClientCommit == nil) {
		return false
	}
	if a.ClientCommit != nil && *a.ClientCommit != *b.ClientCommit {
		return false
	}
	return slices.Equal(a.Mods, b.Mods)
}

// --- opaque blob helpers ---

func validLowerHex(value string) bool {
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// decodeCanonicalBase64 accepts only the exact padded standard
// encoding of the decoded bytes, bounded by maxDecoded.
func decodeCanonicalBase64(value string, maxDecoded int) ([]byte, *apiError) {
	decoded, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		return nil, invalidRequest("payload is not canonical base64")
	}
	if base64.StdEncoding.EncodeToString(decoded) != value {
		return nil, invalidRequest("payload is not canonical base64")
	}
	if len(decoded) > maxDecoded {
		return nil, payloadTooLargeError()
	}
	return decoded, nil
}

func checkBlobDigest(decoded []byte, want string) *apiError {
	if !validSHA256Hex(want) {
		return invalidRequest("sha256 must be lowercase hexadecimal")
	}
	sum := sha256.Sum256(decoded)
	if hex.EncodeToString(sum[:]) != want {
		return invalidRequest("sha256 does not match the decoded payload")
	}
	return nil
}

// --- seed ---

// battleSeedFromBytes decodes four random bytes as a big-endian
// uint32. Zero is a valid seed.
func battleSeedFromBytes(raw [4]byte) uint32 {
	return binary.BigEndian.Uint32(raw[:])
}

// newBattleSeed reads exactly four bytes from a random source and
// decodes them without rejecting zero or any other value.
func newBattleSeed(source io.Reader) (uint32, error) {
	var raw [4]byte
	if _, err := io.ReadFull(source, raw[:]); err != nil {
		return 0, err
	}
	return battleSeedFromBytes(raw), nil
}

type battleRNGWire struct {
	Algorithm string `json:"algorithm"`
	Seed      uint32 `json:"seed"`
}

// --- decision / ended descriptors ---

// battleNext is the canonical parsed form of a boundary descriptor.
// Exactly one tagged variant is populated.
type battleNext struct {
	Kind             string
	BatchID          string
	RequiredSlots    []int
	ChoiceSchema     string
	DescriptorSHA256 string
	WinnerSide       *int
	Reason           string
}

// MarshalJSON emits exactly the fields of the tagged variant.
func (n battleNext) MarshalJSON() ([]byte, error) {
	if n.Kind == "ended" {
		return json.Marshal(struct {
			Kind       string `json:"kind"`
			WinnerSide *int   `json:"winner_side"`
			Reason     string `json:"reason"`
		}{Kind: n.Kind, WinnerSide: n.WinnerSide, Reason: n.Reason})
	}
	return json.Marshal(struct {
		Kind             string `json:"kind"`
		BatchID          string `json:"batch_id"`
		RequiredSlots    []int  `json:"required_slots"`
		ChoiceSchema     string `json:"choice_schema"`
		DescriptorSHA256 string `json:"descriptor_sha256"`
	}{
		Kind:             n.Kind,
		BatchID:          n.BatchID,
		RequiredSlots:    n.RequiredSlots,
		ChoiceSchema:     n.ChoiceSchema,
		DescriptorSHA256: n.DescriptorSHA256,
	})
}

func cloneBattleNext(in battleNext) battleNext {
	out := in
	out.RequiredSlots = slices.Clone(in.RequiredSlots)
	if in.WinnerSide != nil {
		value := *in.WinnerSide
		out.WinnerSide = &value
	}
	return out
}

// nextFieldDiffs returns the closed-schema names of the battleNext
// fields that differ between a and b, in differingBattleFields
// order. choice_schema is deliberately not diffable: parseBattleNext
// forces the constant for decision and empty for ended, and the
// descriptor digest commits to the schema, so equality over this
// diff set is equivalent under every parseable input.
func nextFieldDiffs(a, b battleNext) []string {
	fields := []struct {
		name    string
		differs bool
	}{
		{"next.kind", a.Kind != b.Kind},
		{"next.batch_id", a.BatchID != b.BatchID},
		{"next.required_slots", !slices.Equal(a.RequiredSlots, b.RequiredSlots)},
		{"next.descriptor_sha256", a.DescriptorSHA256 != b.DescriptorSHA256},
		{"next.winner_side", !sameSideValue(a.WinnerSide, b.WinnerSide)},
		{"next.reason", a.Reason != b.Reason},
	}
	var diffs []string
	for _, field := range fields {
		if field.differs {
			diffs = append(diffs, field.name)
		}
	}
	return diffs
}

func battleNextEqual(a, b battleNext) bool {
	return len(nextFieldDiffs(a, b)) == 0
}

// battleDescriptorDigest computes the commitment over a decision
// descriptor: sorted keys, no whitespace, Go-quoted identifiers.
func battleDescriptorDigest(batchID, schema string, required []int) string {
	slots := make([]string, len(required))
	for i, seat := range required {
		slots[i] = fmt.Sprintf("%d", seat)
	}
	canonical := fmt.Sprintf(`{"batch_id":%q,"choice_schema":%q,"kind":"decision","required_slots":[%s]}`,
		batchID, schema, strings.Join(slots, ","))
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

func rawStringField(fields map[string]jsontext.Value, name string) (string, *apiError) {
	raw, ok := fields[name]
	if !ok {
		return "", invalidRequest("next descriptor is missing a required field")
	}
	var value string
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return "", invalidRequest("next descriptor field has the wrong type")
	}
	return value, nil
}

func exactNextKeys(fields map[string]jsontext.Value, want ...string) *apiError {
	if len(fields) != len(want) {
		return invalidRequest("next descriptor carries unknown or missing fields")
	}
	for _, key := range want {
		if _, ok := fields[key]; !ok {
			return invalidRequest("next descriptor carries unknown or missing fields")
		}
	}
	return nil
}

// parseBattleNext validates one tagged descriptor syntactically.
// Required-slot range checks need the frozen seat count and happen
// in validateBattleNextSlots.
func parseBattleNext(raw []byte) (battleNext, *apiError) {
	fields := map[string]jsontext.Value{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return battleNext{}, invalidRequest("next must be a JSON object")
	}
	kind, kindErr := rawStringField(fields, "kind")
	if kindErr != nil {
		return battleNext{}, kindErr
	}
	switch kind {
	case "decision":
		if err := exactNextKeys(fields, "kind", "batch_id", "required_slots", "choice_schema", "descriptor_sha256"); err != nil {
			return battleNext{}, err
		}
		batchID, err := rawStringField(fields, "batch_id")
		if err != nil {
			return battleNext{}, err
		}
		if !validOnlineIdentifier(batchID) {
			return battleNext{}, invalidRequest("next batch_id is invalid")
		}
		schema, err := rawStringField(fields, "choice_schema")
		if err != nil {
			return battleNext{}, err
		}
		if schema != battleChoiceSchema {
			return battleNext{}, invalidRequest("next choice_schema is not supported")
		}
		var slots []int
		if err := json.Unmarshal([]byte(fields["required_slots"]), &slots); err != nil {
			return battleNext{}, invalidRequest("next required_slots must be integers")
		}
		if len(slots) == 0 {
			return battleNext{}, invalidRequest("next required_slots must not be empty")
		}
		for i := 1; i < len(slots); i++ {
			if slots[i] <= slots[i-1] {
				return battleNext{}, invalidRequest("next required_slots must be ascending and unique")
			}
		}
		descriptor, err := rawStringField(fields, "descriptor_sha256")
		if err != nil {
			return battleNext{}, err
		}
		if !validSHA256Hex(descriptor) {
			return battleNext{}, invalidRequest("next descriptor_sha256 is invalid")
		}
		if descriptor != battleDescriptorDigest(batchID, schema, slots) {
			return battleNext{}, invalidRequest("next descriptor_sha256 does not commit to the descriptor")
		}
		return battleNext{
			Kind:             kind,
			BatchID:          batchID,
			RequiredSlots:    slots,
			ChoiceSchema:     schema,
			DescriptorSHA256: descriptor,
		}, nil
	case "ended":
		if err := exactNextKeys(fields, "kind", "winner_side", "reason"); err != nil {
			return battleNext{}, err
		}
		reason, err := rawStringField(fields, "reason")
		if err != nil {
			return battleNext{}, err
		}
		if reason != "win" && reason != "draw" {
			return battleNext{}, invalidRequest("ended reason must be win or draw")
		}
		var winner *int
		rawWinner := strings.TrimSpace(string(fields["winner_side"]))
		if rawWinner != "null" {
			var value int
			if err := json.Unmarshal([]byte(fields["winner_side"]), &value); err != nil {
				return battleNext{}, invalidRequest("winner_side must be 0, 1, or null")
			}
			if value != 0 && value != 1 {
				return battleNext{}, invalidRequest("winner_side must be 0, 1, or null")
			}
			winner = &value
		}
		if reason == "win" && winner == nil {
			return battleNext{}, invalidRequest("a win requires a winner_side")
		}
		if reason == "draw" && winner != nil {
			return battleNext{}, invalidRequest("a draw requires a null winner_side")
		}
		return battleNext{Kind: kind, WinnerSide: winner, Reason: reason}, nil
	default:
		return battleNext{}, invalidRequest("next kind is not supported")
	}
}

// validateBattleNextSlots checks a decision descriptor against the
// frozen seat count.
func validateBattleNextSlots(next battleNext, seats int) *apiError {
	if next.Kind != "decision" {
		return nil
	}
	for _, seat := range next.RequiredSlots {
		if seat < 0 || seat >= seats {
			return invalidRequest("next required_slots contains an out-of-range seat")
		}
	}
	return nil
}

// --- boundary comparison ---

// battleBoundaryReport is one controller's committed report at a
// comparison boundary.
type battleBoundaryReport struct {
	Seat        int
	StateSHA256 string
	RNGCalls    string
	Next        battleNext
}

func battleReportsEqual(a, b battleBoundaryReport) bool {
	return a.StateSHA256 == b.StateSHA256 && a.RNGCalls == b.RNGCalls &&
		battleNextEqual(a.Next, b.Next)
}

// differingBattleFields compares every report against the canonical
// seat-0 report and returns the closed-schema names that diverge.
func differingBattleFields(reports []battleBoundaryReport) []string {
	if len(reports) == 0 {
		return nil
	}
	canonical := reports[0]
	var fields []string
	add := func(name string, differs bool) {
		if differs && !slices.Contains(fields, name) {
			fields = append(fields, name)
		}
	}
	for _, report := range reports[1:] {
		add("state_sha256", report.StateSHA256 != canonical.StateSHA256)
		add("rng_calls", report.RNGCalls != canonical.RNGCalls)
		for _, name := range nextFieldDiffs(canonical.Next, report.Next) {
			add(name, true)
		}
	}
	return fields
}

// --- event payloads ---

type battleCreatedEvent struct {
	SessionID string `json:"session_id"`
	BattleID  string `json:"battle_id"`
}

type battleTeamMetaWire struct {
	Seat       int    `json:"seat"`
	TeamSchema string `json:"team_schema"`
	SHA256     string `json:"sha256"`
}

type battleSetupEvent struct {
	SessionID string               `json:"session_id"`
	BattleID  string               `json:"battle_id"`
	Contract  sessionContract      `json:"contract"`
	RNG       battleRNGWire        `json:"rng"`
	Teams     []battleTeamMetaWire `json:"teams"`
}

type battleBoundaryEvent struct {
	SessionID   string     `json:"session_id"`
	BattleID    string     `json:"battle_id"`
	Boundary    string     `json:"boundary"`
	StateSHA256 string     `json:"state_sha256"`
	RNGCalls    string     `json:"rng_calls"`
	Next        battleNext `json:"next"`
}

type battleChoiceSlotWire struct {
	Seat          int    `json:"seat"`
	ChoicesBase64 string `json:"choices_base64"`
	SHA256        string `json:"sha256"`
}

type battleChoicesEvent struct {
	SessionID string                 `json:"session_id"`
	BattleID  string                 `json:"battle_id"`
	Boundary  string                 `json:"boundary"`
	BatchID   string                 `json:"batch_id"`
	Choices   []battleChoiceSlotWire `json:"choices"`
}

type battleTerminalEvent struct {
	SessionID       string       `json:"session_id"`
	BattleID        string       `json:"battle_id"`
	Result          battleResult `json:"result"`
	ReportAvailable bool         `json:"report_available"`
}

// battleResult is the frozen terminal outcome. WinnerSide is set
// only for a finished win or an explicit forfeit.
type battleResult struct {
	Status     string `json:"status"`
	Reason     string `json:"reason"`
	WinnerSide *int   `json:"winner_side"`
	Boundary   string `json:"boundary"`
}

func cloneBattleResult(in battleResult) battleResult {
	out := in
	if in.WinnerSide != nil {
		value := *in.WinnerSide
		out.WinnerSide = &value
	}
	return out
}

func sameTerminalIntent(result battleResult, status, reason string, winnerSide *int) bool {
	return result.Status == status && result.Reason == reason &&
		sameSideValue(result.WinnerSide, winnerSide)
}
