package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
)

// SessionTokenBytes is the entropy length (256 bits) of opaque random session tokens.
const SessionTokenBytes = 32

// GenerateSessionToken generates a cryptographically random opaque session token (32 bytes
// from crypto/rand, base64url encoded) along with its SHA-256 hex digest for storage at rest.
// Never store or log rawToken; persist only tokenHash.
func GenerateSessionToken() (rawToken string, tokenHash string, err error) {
	buf := make([]byte, SessionTokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", "", fmt.Errorf("generate session token: %w", err)
	}
	rawToken = base64.RawURLEncoding.EncodeToString(buf)
	return rawToken, HashSessionToken(rawToken), nil
}

// HashSessionToken computes the lowercase hex SHA-256 digest of a raw session token.
func HashSessionToken(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}
