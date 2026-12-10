package uuid_test

import (
	"testing"

	"github.com/portemon-nitro/portemon-server/internal/uuid"
)

func TestRoundTrip(t *testing.T) {
	for range 64 {
		u := uuid.New()
		if u.IsZero() {
			t.Fatal("New returned zero UUID")
		}
		if u[6]>>4 != 4 {
			t.Fatalf("version nibble = %d, want 4", u[6]>>4)
		}
		if u[8]>>6 != 2 {
			t.Fatalf("variant bits = %d, want 2", u[8]>>6)
		}
		parsed, err := uuid.Parse(u.String())
		if err != nil {
			t.Fatalf("Parse(%q): %v", u.String(), err)
		}
		if parsed != u {
			t.Fatalf("round trip mismatch: %v != %v", parsed, u)
		}
	}
	if a, b := uuid.New(), uuid.New(); a == b {
		t.Fatal("two New values collided")
	}
}

func TestParseRejectsNonCanonical(t *testing.T) {
	valid := uuid.New().String()
	cases := map[string]string{
		"uppercase":  "AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA",
		"no hyphens": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"braces":     "{" + valid + "}",
		"short":      valid[:35],
		"long":       valid + "0",
		"empty":      "",
		"bad hex":    "gggggggg-gggg-4ggg-8ggg-gggggggggggg",
		"spaces":     " " + valid,
	}
	for name, in := range cases {
		if _, err := uuid.Parse(in); err == nil {
			t.Errorf("%s: Parse(%q) succeeded, want error", name, in)
		}
	}
}
