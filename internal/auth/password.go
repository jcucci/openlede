package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/crypto/argon2"
)

const (
	// MinPasswordLength is the minimum accepted password length for local accounts.
	MinPasswordLength = 8
	// MaxPasswordLength bounds password length to prevent memory/CPU DoS during hashing.
	MaxPasswordLength = 1024

	// Default Argon2id parameters following OWASP / RFC 9106 guidance (64 MiB, 3 iterations, 1 thread).
	defaultArgon2Memory      uint32 = 64 * 1024 // 64 MiB (in KiB)
	defaultArgon2Iterations  uint32 = 3
	defaultArgon2Parallelism uint8  = 1
	defaultArgon2SaltLength  uint32 = 16
	defaultArgon2KeyLength   uint32 = 32

	// Upper bounds enforced when verifying stored PHC strings to prevent DoS via malformed hashes.
	maxVerifyMemory      uint32 = 512 * 1024 // 512 MiB
	maxVerifyIterations  uint32 = 20
	maxVerifyParallelism uint8  = 16
)

var (
	// ErrInvalidPassword is returned when a password fails length/character validation.
	ErrInvalidPassword = errors.New("invalid password")
	// ErrInvalidUsername is returned when a local username fails validation.
	ErrInvalidUsername = errors.New("invalid username")
	// ErrInvalidPasswordHash is returned when a stored PHC password hash is malformed.
	ErrInvalidPasswordHash = errors.New("invalid password hash format")
)

// Argon2Params configures Argon2id key derivation parameters.
type Argon2Params struct {
	Memory      uint32 // KiB
	Iterations  uint32
	Parallelism uint8
	SaltLength  uint32
	KeyLength   uint32
}

// DefaultArgon2Params returns strong, homelab-friendly Argon2id parameters
// (64 MiB memory, 3 iterations, 1 thread, 16-byte random salt, 32-byte key).
func DefaultArgon2Params() Argon2Params {
	return Argon2Params{
		Memory:      defaultArgon2Memory,
		Iterations:  defaultArgon2Iterations,
		Parallelism: defaultArgon2Parallelism,
		SaltLength:  defaultArgon2SaltLength,
		KeyLength:   defaultArgon2KeyLength,
	}
}

// ValidatePassword checks that password meets minimum safety requirements.
func ValidatePassword(password string) error {
	if len(password) < MinPasswordLength {
		return fmt.Errorf("%w: must be at least %d characters", ErrInvalidPassword, MinPasswordLength)
	}
	if len(password) > MaxPasswordLength {
		return fmt.Errorf("%w: must be at most %d bytes", ErrInvalidPassword, MaxPasswordLength)
	}
	if strings.ContainsRune(password, '\x00') {
		return fmt.Errorf("%w: must not contain NUL characters", ErrInvalidPassword)
	}
	return nil
}

// NormalizeUsername trims and lowercases a local username and validates that it contains
// only safe identifier characters ([a-z0-9._@-], starting with an ASCII letter or digit, 1..64 chars).
func NormalizeUsername(raw string) (string, error) {
	u := strings.ToLower(strings.TrimSpace(raw))
	if u == "" {
		return "", fmt.Errorf("%w: username is required", ErrInvalidUsername)
	}
	if len(u) > 64 {
		return "", fmt.Errorf("%w: username must be at most 64 characters", ErrInvalidUsername)
	}
	for i := 0; i < len(u); i++ {
		c := u[i]
		isAlnum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		isAllowedPunct := c == '.' || c == '_' || c == '-' || c == '@'
		if i == 0 && !isAlnum {
			return "", fmt.Errorf("%w: username must start with a letter or digit", ErrInvalidUsername)
		}
		if !isAlnum && !isAllowedPunct {
			return "", fmt.Errorf("%w: username may only contain letters, digits, '.', '_', '-', and '@'", ErrInvalidUsername)
		}
	}
	return u, nil
}

// HashPassword hashes password with Argon2id using DefaultArgon2Params and a unique
// cryptographically random 16-byte salt from crypto/rand, returning a standard PHC string.
func HashPassword(password string) (string, error) {
	return HashPasswordWithParams(password, DefaultArgon2Params())
}

// HashPasswordWithParams hashes password with Argon2id using the supplied parameters
// and a fresh cryptographically random salt from crypto/rand.
func HashPasswordWithParams(password string, params Argon2Params) (string, error) {
	if err := ValidatePassword(password); err != nil {
		return "", err
	}
	if params.Memory == 0 || params.Iterations == 0 || params.Parallelism == 0 || params.SaltLength < 16 || params.KeyLength < 16 {
		return "", errors.New("invalid Argon2id parameters")
	}

	salt := make([]byte, params.SaltLength)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate password salt: %w", err)
	}

	hash := argon2.IDKey([]byte(password), salt, params.Iterations, params.Memory, params.Parallelism, params.KeyLength)
	b64Salt := base64.RawStdEncoding.EncodeToString(salt)
	b64Hash := base64.RawStdEncoding.EncodeToString(hash)

	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, params.Memory, params.Iterations, params.Parallelism, b64Salt, b64Hash), nil
}

// VerifyPassword verifies a plaintext password against a PHC-encoded Argon2id hash using
// crypto/subtle.ConstantTimeCompare.
func VerifyPassword(password, encodedHash string) (bool, error) {
	if encodedHash == "" {
		return false, ErrInvalidPasswordHash
	}
	if len(password) == 0 || len(password) > MaxPasswordLength {
		return false, nil
	}

	params, salt, expectedHash, err := parseArgon2idPHC(encodedHash)
	if err != nil {
		return false, err
	}

	derived := argon2.IDKey([]byte(password), salt, params.Iterations, params.Memory, params.Parallelism, uint32(len(expectedHash)))
	return subtle.ConstantTimeCompare(derived, expectedHash) == 1, nil
}

func parseArgon2idPHC(encoded string) (Argon2Params, []byte, []byte, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return Argon2Params{}, nil, nil, ErrInvalidPasswordHash
	}

	var version int
	if !strings.HasPrefix(parts[2], "v=") {
		return Argon2Params{}, nil, nil, ErrInvalidPasswordHash
	}
	v, err := strconv.Atoi(strings.TrimPrefix(parts[2], "v="))
	if err != nil || v != argon2.Version {
		return Argon2Params{}, nil, nil, fmt.Errorf("%w: unsupported argon2 version", ErrInvalidPasswordHash)
	}
	version = v
	_ = version

	paramParts := strings.Split(parts[3], ",")
	if len(paramParts) != 3 {
		return Argon2Params{}, nil, nil, ErrInvalidPasswordHash
	}
	var (
		memVal, iterVal, parVal uint64
		hasM, hasT, hasP        bool
	)
	for _, kv := range paramParts {
		k, valStr, ok := strings.Cut(kv, "=")
		if !ok {
			return Argon2Params{}, nil, nil, ErrInvalidPasswordHash
		}
		n, parseErr := strconv.ParseUint(valStr, 10, 32)
		if parseErr != nil {
			return Argon2Params{}, nil, nil, ErrInvalidPasswordHash
		}
		switch k {
		case "m":
			memVal, hasM = n, true
		case "t":
			iterVal, hasT = n, true
		case "p":
			parVal, hasP = n, true
		default:
			return Argon2Params{}, nil, nil, ErrInvalidPasswordHash
		}
	}
	if !hasM || !hasT || !hasP {
		return Argon2Params{}, nil, nil, ErrInvalidPasswordHash
	}
	if memVal == 0 || memVal > uint64(maxVerifyMemory) ||
		iterVal == 0 || iterVal > uint64(maxVerifyIterations) ||
		parVal == 0 || parVal > uint64(maxVerifyParallelism) {
		return Argon2Params{}, nil, nil, fmt.Errorf("%w: parameters out of bounds", ErrInvalidPasswordHash)
	}

	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) < 8 {
		return Argon2Params{}, nil, nil, ErrInvalidPasswordHash
	}
	hash, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(hash) < 16 || len(hash) > 128 {
		return Argon2Params{}, nil, nil, ErrInvalidPasswordHash
	}

	return Argon2Params{
		Memory:      uint32(memVal),
		Iterations:  uint32(iterVal),
		Parallelism: uint8(parVal),
		SaltLength:  uint32(len(salt)),
		KeyLength:   uint32(len(hash)),
	}, salt, hash, nil
}

var (
	dummyHashOnce sync.Once
	dummyHashVal  string
)

// VerifyDummyPassword performs a full Argon2id verification against a dummy hash so login
// latency does not reveal whether a username exists.
func VerifyDummyPassword(password string) {
	dummyHashOnce.Do(func() {
		// Fixed non-secret salt for dummy timing equalization only.
		salt := []byte("openlede-dummy!!")
		hash := argon2.IDKey([]byte("not-a-real-password"), salt, defaultArgon2Iterations, defaultArgon2Memory, defaultArgon2Parallelism, defaultArgon2KeyLength)
		dummyHashVal = fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
			argon2.Version, defaultArgon2Memory, defaultArgon2Iterations, defaultArgon2Parallelism,
			base64.RawStdEncoding.EncodeToString(salt),
			base64.RawStdEncoding.EncodeToString(hash),
		)
	})
	_, _ = VerifyPassword(password, dummyHashVal)
}
