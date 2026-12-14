package auth

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestValidatePasswordCountsCharactersAndRespectsBcryptLimit(t *testing.T) {
	cases := []struct {
		name     string
		password string
		want     error
	}{
		{"empty", "", ErrPasswordTooShort},
		{"seven ASCII", strings.Repeat("a", 7), ErrPasswordTooShort},
		{"eight ASCII", strings.Repeat("a", 8), nil},
		{"eight CJK characters", strings.Repeat("密", 8), nil},
		{"seven CJK characters", strings.Repeat("密", 7), ErrPasswordTooShort},
		{"sixty-four ASCII", strings.Repeat("a", 64), nil},
		{"sixty-five ASCII", strings.Repeat("a", 65), ErrPasswordTooLong},
		{"over bcrypt bytes", strings.Repeat("密", 25), ErrPasswordTooLong},
	}
	for _, tc := range cases {
		if err := ValidatePassword(tc.password); !errors.Is(err, tc.want) {
			t.Errorf("%s: ValidatePassword() = %v, want %v", tc.name, err, tc.want)
		}
	}
}

type passwordEntropyFailure struct{ err error }

func (r passwordEntropyFailure) Read([]byte) (int, error) { return 0, r.err }

func TestGeneratePasswordPolicyAndEntropyFailure(t *testing.T) {
	seen := make(map[string]bool)
	for range 100 {
		password, err := GeneratePassword()
		if err != nil {
			t.Fatal(err)
		}
		if len(password) != 12 {
			t.Fatalf("length=%d", len(password))
		}
		var upper, lower, digit bool
		for _, ch := range password {
			switch {
			case ch >= 'A' && ch <= 'Z':
				upper = true
			case ch >= 'a' && ch <= 'z':
				lower = true
			case ch >= '0' && ch <= '9':
				digit = true
			default:
				t.Fatal("password contains a non-alphanumeric character")
			}
		}
		if !upper || !lower || !digit {
			t.Fatal("password is missing a required character class")
		}
		if seen[password] {
			t.Fatal("generator repeated a password")
		}
		seen[password] = true
	}

	// Deterministic entropy stream verifies missing-class candidate rejection.
	entropy := append(bytes.Repeat([]byte{0}, 12), []byte{0, 26, 52, 1, 27, 53, 2, 28, 54, 3, 29, 55}...)
	if password, err := generatePassword(bytes.NewReader(entropy)); err != nil || password != "Aa0Bb1Cc2Dd3" {
		t.Fatalf("generatePassword = %q, %v; want Aa0Bb1Cc2Dd3", password, err)
	}

	failure := errors.New("entropy unavailable")
	if password, err := generatePassword(passwordEntropyFailure{failure}); password != "" || !errors.Is(err, failure) {
		t.Fatalf("entropy failure: generated=%v err=%v", password != "", err)
	}
}
