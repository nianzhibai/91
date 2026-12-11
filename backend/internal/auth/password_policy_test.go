package auth

import (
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
