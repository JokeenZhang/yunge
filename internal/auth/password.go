package auth

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	// MinPasswordLength is the minimum accepted plaintext password length.
	MinPasswordLength = 8
	// MaxPasswordLength prevents pathological CPU usage during PBKDF2 derivation.
	MaxPasswordLength = 128

	pbkdf2Iterations = 600000
	pbkdf2SaltBytes  = 16
	pbkdf2KeyBytes   = 32
	pbkdf2Scheme     = "pbkdf2-sha256"
)

var (
	usernameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{1,31}$`)

	// ErrInvalidUsername is returned when a username fails format rules.
	ErrInvalidUsername = errors.New("用户名需为 2-32 位字母、数字、点、下划线或连字符，且以字母或数字开头")
	// ErrInvalidPassword is returned when a password fails length rules.
	ErrInvalidPassword = errors.New("密码长度需在 8 到 128 个字符之间")
)

// ValidateUsername checks username syntax (2-32 chars, ASCII identifier).
func ValidateUsername(raw string) (string, error) {
	u := strings.TrimSpace(raw)
	if !usernameRE.MatchString(u) {
		return "", ErrInvalidUsername
	}
	return u, nil
}

// ValidatePassword checks plaintext password length bounds.
func ValidatePassword(plain string) error {
	if len(plain) < MinPasswordLength || len(plain) > MaxPasswordLength {
		return ErrInvalidPassword
	}
	return nil
}

// HashPassword derives a salted PBKDF2-SHA256 hash encoded as:
// pbkdf2-sha256$<iterations>$<salt_hex>$<hash_hex>.
func HashPassword(plain string) (string, error) {
	if err := ValidatePassword(plain); err != nil {
		return "", err
	}
	salt := make([]byte, pbkdf2SaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate password salt: %w", err)
	}
	dk, err := pbkdf2.Key(sha256.New, plain, salt, pbkdf2Iterations, pbkdf2KeyBytes)
	if err != nil {
		return "", fmt.Errorf("derive password key: %w", err)
	}
	return fmt.Sprintf("%s$%d$%s$%s", pbkdf2Scheme, pbkdf2Iterations, hex.EncodeToString(salt), hex.EncodeToString(dk)), nil
}

// VerifyPassword checks plain against a stored HashPassword encoding in constant time.
func VerifyPassword(plain, encoded string) bool {
	if len(plain) == 0 || len(plain) > MaxPasswordLength {
		return false
	}
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != pbkdf2Scheme {
		return false
	}
	iters, err := strconv.Atoi(parts[1])
	if err != nil || iters < 10000 || iters > 2000000 {
		return false
	}
	salt, err := hex.DecodeString(parts[2])
	if err != nil || len(salt) == 0 {
		return false
	}
	want, err := hex.DecodeString(parts[3])
	if err != nil || len(want) == 0 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, plain, salt, iters, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}
