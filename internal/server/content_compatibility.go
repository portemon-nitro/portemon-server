package server

import (
	"encoding/json/v2"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// qualifiedRef is one resource identity within a typed resource
// kind: the vocabulary namespace that defines the identifier and
// the stable vocabulary-local token. Two references in different
// namespaces are different resources even when their tokens
// coincide; a pair is compared only within its kind.
type qualifiedRef struct {
	Namespace string `json:"namespace"`
	ID        string `json:"id"`
}

// qualifiedRefInput is the strict decoded form of a qualified
// reference. Both members are pointers so a missing member is
// distinguishable from an empty one.
type qualifiedRefInput struct {
	Namespace *string `json:"namespace"`
	ID        *string `json:"id"`
}

// maxRecordCapabilities bounds one record's requirement sidecar.
// The wider bound for a supported-capability set is
// maxCapabilities.
const maxRecordCapabilities = 32

// maxCapabilitySetBytes bounds the canonical compact JSON encoding
// of one capability set.
const maxCapabilitySetBytes = 4096

// maxQualifiedIDBytes bounds one vocabulary-local token.
// maxQualifiedKeyBytes bounds the canonical storage key
// (namespace, colon, token) after the 96-byte namespace bound.
const (
	maxQualifiedIDBytes  = 64
	maxQualifiedKeyBytes = 161
)

// validQualifiedID reports whether token follows the identifier
// grammar: an alphanumeric first byte, then alphanumerics and
// '.', '_', or '-', at most 64 bytes. Colons and non-ASCII bytes
// are rejected, so a canonical key splits unambiguously at its
// last colon.
func validQualifiedID(token string) bool {
	if len(token) < 1 || len(token) > maxQualifiedIDBytes {
		return false
	}
	for i := 0; i < len(token); i++ {
		c := token[i]
		isAlnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if i == 0 {
			if !isAlnum {
				return false
			}
			continue
		}
		if !isAlnum && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// allDecimalToken reports whether the token is digits only.
func allDecimalToken(token string) bool {
	for i := 0; i < len(token); i++ {
		if token[i] < '0' || token[i] > '9' {
			return false
		}
	}
	return len(token) > 0
}

// validateQualifiedRef validates one decoded qualified reference
// against the caller's contextual base range. The reserved "gen4"
// namespace admits only canonical decimal tokens in
// [baseMin, baseMax], with token "0" admitted only when allowZero
// marks a documented base sentinel. Every other namespace is an
// exact capability identifier with no server-side registry: named
// tokens of any spelling are admitted, and all-decimal tokens must
// be canonical values in 1..65535 ("0" is not a non-base token).
func validateQualifiedRef(in *qualifiedRefInput, baseMin, baseMax int, allowZero bool) (qualifiedRef, error) {
	var ref qualifiedRef
	if in == nil || in.Namespace == nil || in.ID == nil {
		return ref, invalidRequest("qualified reference requires namespace and id")
	}
	namespace := *in.Namespace
	token := *in.ID
	if !validOnlineIdentifier(namespace) {
		return ref, invalidRequest("qualified reference namespace is invalid")
	}
	if !validQualifiedID(token) {
		return ref, invalidRequest("qualified reference id is invalid")
	}
	if namespace == "gen4" {
		if !allDecimalToken(token) {
			return ref, invalidRequest("base qualified reference id must be decimal")
		}
		value, decimal := parseDecimalString(token)
		if !decimal {
			return ref, invalidRequest("base qualified reference id must be canonical decimal")
		}
		if value == 0 {
			if !allowZero {
				return ref, invalidRequest("base zero sentinel is not permitted here")
			}
		} else if value < int64(baseMin) || value > int64(baseMax) {
			return ref, invalidRequest("base qualified reference id is out of range")
		}
	} else if allDecimalToken(token) {
		value, decimal := parseDecimalString(token)
		if !decimal || value == 0 || value > 65535 {
			return ref, invalidRequest("qualified reference id is out of range")
		}
	}
	if len(namespace)+1+len(token) > maxQualifiedKeyBytes {
		return ref, invalidRequest("qualified reference is too long")
	}
	return qualifiedRef{Namespace: namespace, ID: token}, nil
}

// key returns the canonical storage and query key
// "namespace:id". The token grammar forbids colons, so splitting
// at the last colon always recovers the pair, including for a
// namespace that itself contains colons.
func (ref qualifiedRef) key() string {
	return ref.Namespace + ":" + ref.ID
}

// parseQualifiedRefKey validates one canonical storage key by
// splitting it at the last colon and applying the same validation
// as validateQualifiedRef. The re-encoded key must match the
// input exactly.
func parseQualifiedRefKey(value string, baseMin, baseMax int, allowZero bool) (qualifiedRef, error) {
	var ref qualifiedRef
	if len(value) > maxQualifiedKeyBytes {
		return ref, invalidRequest("qualified reference key is too long")
	}
	colon := strings.LastIndexByte(value, ':')
	if colon < 0 {
		return ref, invalidRequest("qualified reference key is invalid")
	}
	namespace, token := value[:colon], value[colon+1:]
	ref, err := validateQualifiedRef(&qualifiedRefInput{
		Namespace: &namespace,
		ID:        &token,
	}, baseMin, baseMax, allowZero)
	if err != nil {
		return qualifiedRef{}, err
	}
	if ref.key() != value {
		return qualifiedRef{}, invalidRequest("qualified reference key is not canonical")
	}
	return ref, nil
}

// capabilityList is a validated capability set in wire form. The
// zero value is nil, so a response field of this type tagged
// omitzero is omitted exactly when no set is attached, while a
// present empty set still encodes as an explicit [].
type capabilityList []string

// IsZero reports whether no set is attached.
func (caps capabilityList) IsZero() bool {
	return caps == nil
}

// validateCapabilitySet validates one declared capability set and
// returns a detached, non-nil copy. A nil input is invalid (the
// wire array is required); callers pass at most maxCount entries.
// Entries must be valid identifiers other than the implicit base
// label "gen4", in strictly ascending byte order with no
// duplicates; the set is never silently repaired, and its
// canonical compact JSON encoding must fit maxCapabilitySetBytes.
func validateCapabilitySet(values []string, maxCount int) ([]string, error) {
	if values == nil {
		return nil, invalidRequest("capability set is required")
	}
	if len(values) > maxCount {
		return nil, invalidRequest("capability set has too many entries")
	}
	bytes := 2
	for i, value := range values {
		if value == "gen4" || !validOnlineIdentifier(value) {
			return nil, invalidRequest("capability identifiers are invalid")
		}
		if i > 0 && values[i-1] >= value {
			return nil, invalidRequest("capability set must be sorted and distinct")
		}
		// Identifier bytes never need JSON escaping, so the
		// canonical encoding is quotes, commas, and brackets.
		bytes += len(value) + 2
		if i > 0 {
			bytes++
		}
	}
	if bytes > maxCapabilitySetBytes {
		return nil, invalidRequest("capability set is too large")
	}
	out := make([]string, len(values))
	copy(out, values)
	return out, nil
}

// capabilitiesContain reports whether every required capability
// is present in have. Both sets must already be validated
// (sorted, distinct); matching is exact and case-sensitive, with
// no prefix or generation implication.
func capabilitiesContain(have, required []string) bool {
	haveIndex, requiredIndex := 0, 0
	for requiredIndex < len(required) {
		switch {
		case haveIndex >= len(have):
			return false
		case have[haveIndex] == required[requiredIndex]:
			haveIndex++
			requiredIndex++
		case have[haveIndex] < required[requiredIndex]:
			haveIndex++
		default:
			return false
		}
	}
	return true
}

// requireRefCapability checks that a record's declared
// requirements admit one visible reference. A base reference is
// implicit; any other namespace must appear exactly in required.
func requireRefCapability(ref qualifiedRef, required []string) error {
	if ref.Namespace == "gen4" {
		return nil
	}
	if slices.Contains(required, ref.Namespace) {
		return nil
	}
	return invalidRequest("qualified reference namespace is not in the declared requirements")
}

// decodeStoredCapabilitySet decodes one stored canonical
// capability array and revalidates it against the caller's
// count bound, so a malformed durable projection fails closed
// instead of being coerced to an empty set. Every failure is
// a plain (non-client) error: a semantically invalid stored
// array is durable corruption, never a 400 describing the
// caller's request, so the cause is carried as text only and
// does not unwrap to *apiError.
func decodeStoredCapabilitySet(text string, maxCount int) ([]string, error) {
	var stored []string
	if err := json.Unmarshal([]byte(text), &stored); err != nil {
		return nil, fmt.Errorf("stored capability set is invalid: %v", err)
	}
	validated, err := validateCapabilitySet(stored, maxCount)
	if err != nil {
		return nil, fmt.Errorf("stored capability set is invalid: %v", err)
	}
	canonical, err := json.Marshal(validated)
	if err != nil {
		return nil, fmt.Errorf("stored capability set is invalid: %v", err)
	}
	if string(canonical) != text {
		return nil, fmt.Errorf("stored capability set is not canonical")
	}
	return validated, nil
}

// canonicalCapabilityJSON renders one validated capability set
// in the compact canonical form the sidecar columns store.
func canonicalCapabilityJSON(caps []string) (string, error) {
	body, err := json.Marshal(caps)
	if err != nil {
		return "", err
	}
	return string(body), nil
}

// parseCapabilityQuery reads the one supported-capabilities query
// parameter: a single comma-separated ascending token list.
// Callers parse the raw query with url.ParseQuery first, so a
// malformed percent escape is refused at that leaf before this
// function runs. "capabilities=" is the valid empty set; a
// missing parameter, a duplicated key, an empty element, and any
// token the set validation rejects are all 400.
func parseCapabilityQuery(values url.Values) ([]string, error) {
	rawValues, present := values["capabilities"]
	if !present {
		return nil, invalidRequest("capabilities query parameter is required")
	}
	if len(rawValues) != 1 {
		return nil, invalidRequest("capabilities query parameter must appear once")
	}
	raw := rawValues[0]
	if raw == "" {
		return validateCapabilitySet([]string{}, maxCapabilities)
	}
	return validateCapabilitySet(strings.Split(raw, ","), maxCapabilities)
}

// parseCompetitionRuleset reads the one competition ruleset query
// parameter: exactly one nonempty valid identifier, with no
// silent default.
func parseCompetitionRuleset(values url.Values) (string, error) {
	rawValues, present := values["competition_ruleset"]
	if !present || len(rawValues) != 1 || !validOnlineIdentifier(rawValues[0]) {
		return "", invalidRequest("competition_ruleset query parameter is required")
	}
	return rawValues[0], nil
}
