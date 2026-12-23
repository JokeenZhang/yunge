package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

const (
	// APITokenPrefix marks personal API tokens for log/config recognition.
	APITokenPrefix = "yg_"
	tokenRandBytes = 32
)

// GenerateSessionToken creates a random 256-bit hex session cookie value.
func GenerateSessionToken() (string, error) {
	buf := make([]byte, tokenRandBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate session token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// GenerateAPIToken creates a random personal API token and its safe display prefix.
// The raw token MUST only be shown once to the user and never stored or logged.
func GenerateAPIToken() (raw string, prefix string, hash string, err error) {
	buf := make([]byte, tokenRandBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", "", "", fmt.Errorf("generate api token: %w", err)
	}
	hexPart := hex.EncodeToString(buf)
	raw = APITokenPrefix + hexPart
	prefix = APITokenPrefix + hexPart[:8]
	hash = HashToken(raw)
	return raw, prefix, hash, nil
}

// HashToken returns the SHA-256 hex digest used for database lookup and storage.
func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
