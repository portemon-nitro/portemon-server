// Package uuid provides canonical random UUIDs using only the standard
// library. Values are formatted in lowercase hyphenated form.
package uuid

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
)

// UUID is a 16-byte universally unique identifier.
type UUID [16]byte

// ErrInvalid reports a value that is not a canonical lowercase UUID.
var ErrInvalid = errors.New("invalid UUID")

// New returns a random version 4 UUID.
func New() UUID {
	var u UUID
	if _, err := rand.Read(u[:]); err != nil {
		// crypto/rand failures are not recoverable in a useful way;
		// callers that require a UUID cannot proceed with a guess.
		panic(fmt.Errorf("uuid: read randomness: %w", err))
	}
	u[6] = (u[6] & 0x0f) | 0x40
	u[8] = (u[8] & 0x3f) | 0x80
	return u
}

// String returns the canonical lowercase hyphenated form.
func (u UUID) String() string {
	var buf [36]byte
	hex.Encode(buf[0:8], u[0:4])
	buf[8] = '-'
	hex.Encode(buf[9:13], u[4:6])
	buf[13] = '-'
	hex.Encode(buf[14:18], u[6:8])
	buf[18] = '-'
	hex.Encode(buf[19:23], u[8:10])
	buf[23] = '-'
	hex.Encode(buf[24:36], u[10:16])
	return string(buf[:])
}

// IsZero reports whether u is the zero UUID.
func (u UUID) IsZero() bool {
	return u == UUID{}
}

// Parse parses a canonical lowercase hyphenated UUID. Uppercase digits,
// missing hyphens, and surrounding text are rejected.
func Parse(s string) (UUID, error) {
	if len(s) != 36 {
		return UUID{}, fmt.Errorf("%w: %q", ErrInvalid, s)
	}
	var u UUID
	dst := 0
	high := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return UUID{}, fmt.Errorf("%w: %q", ErrInvalid, s)
			}
			continue
		}
		var v byte
		switch {
		case c >= '0' && c <= '9':
			v = c - '0'
		case c >= 'a' && c <= 'f':
			v = c - 'a' + 10
		default:
			return UUID{}, fmt.Errorf("%w: %q", ErrInvalid, s)
		}
		if high {
			u[dst] = v << 4
		} else {
			u[dst] |= v
			dst++
		}
		high = !high
	}
	return u, nil
}
