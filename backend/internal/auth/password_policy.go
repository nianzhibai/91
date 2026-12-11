package auth

import (
	"errors"
	"unicode/utf8"
)

// Password rules for every endpoint that sets a password (first-run setup,
// user creation, password reset). Login never applies them, so accounts
// created under older rules keep working. Frontends mirror these bounds.
const (
	MinPasswordLength = 8
	MaxPasswordLength = 64
	// bcrypt only accepts 72 bytes; a password of up to 64 characters can
	// exceed that when it contains multi-byte characters.
	maxPasswordBytes = 72
)

var (
	ErrPasswordTooShort = errors.New("password must be at least 8 characters")
	ErrPasswordTooLong  = errors.New("password is too long")
)

// ValidatePassword checks a new password. Length counts characters, not bytes.
func ValidatePassword(password string) error {
	length := utf8.RuneCountInString(password)
	if length < MinPasswordLength {
		return ErrPasswordTooShort
	}
	if length > MaxPasswordLength || len(password) > maxPasswordBytes {
		return ErrPasswordTooLong
	}
	return nil
}
