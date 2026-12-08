package httpauth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

const (
	// Argon2id KDF parameters sized to <=32 MiB per hash so a 2-slot semaphore caps KDF RAM at <=64 MiB.
	ArgonMemoryKiB uint32 = 32768
	ArgonTime      uint32 = 2
	ArgonThreads   uint8  = 1
	ArgonSaltLen          = 16
	ArgonKeyLen           = 32

	DefaultMaxConcurrentHashes = 2
	DefaultSemaphoreWait       = 250 * time.Millisecond

	minPasswordBytes = 12
	maxPasswordBytes = 128
)

var (
	ErrTooBusy          = errors.New("authentication service busy")
	ErrInvalidLoginName = errors.New("login_name must be 3-64 characters matching [a-z0-9._-]")
	ErrInvalidPassword  = errors.New("password must be 12-128 UTF-8 bytes without NUL or control characters")
)

var loginNamePattern = regexp.MustCompile(`^[a-z0-9._-]{3,64}$`)

// ValidateLoginName trims whitespace, lowercases raw, and verifies the PostgreSQL login_name format.
func ValidateLoginName(raw string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(raw))
	if !loginNamePattern.MatchString(norm) {
		return "", ErrInvalidLoginName
	}
	return norm, nil
}

// ValidatePassword enforces UTF-8, byte-length, and control-character constraints on web passwords.
func ValidatePassword(password string) error {
	if len(password) < minPasswordBytes || len(password) > maxPasswordBytes || !utf8.ValidString(password) {
		return ErrInvalidPassword
	}
	for i := range len(password) {
		b := password[i]
		if b < 0x20 || b == 0x7f {
			return ErrInvalidPassword
		}
	}
	return nil
}

// HashPassword generates a salted Argon2id PHC hash string.
func HashPassword(password string) (string, error) {
	salt := make([]byte, ArgonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate argon2 salt: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt, ArgonTime, ArgonMemoryKiB, ArgonThreads, ArgonKeyLen)
	return fmt.Sprintf(
		"$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version,
		ArgonMemoryKiB,
		ArgonTime,
		ArgonThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key),
	), nil
}

// VerifyPassword verifies password against a PHC-encoded Argon2id hash using constant-time comparison.
func VerifyPassword(password, phc string) (bool, error) {
	parts := strings.Split(phc, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return false, errors.New("invalid argon2id PHC format")
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return false, errors.New("unsupported argon2id version")
	}
	memKiB, timeCost, threads, err := parseArgonParams(parts[3])
	if err != nil {
		return false, err
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) < 8 || len(salt) > 64 {
		return false, errors.New("invalid argon2id salt")
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(expected) < 16 || len(expected) > 64 {
		return false, errors.New("invalid argon2id digest")
	}
	got := argon2.IDKey([]byte(password), salt, timeCost, memKiB, threads, uint32(len(expected)))
	return subtle.ConstantTimeCompare(got, expected) == 1, nil
}

func parseArgonParams(raw string) (memKiB uint32, timeCost uint32, threads uint8, err error) {
	fields := strings.Split(raw, ",")
	if len(fields) != 3 {
		return 0, 0, 0, errors.New("invalid argon2id parameters")
	}
	var mSet, tSet, pSet bool
	for _, f := range fields {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			return 0, 0, 0, errors.New("invalid argon2id parameter")
		}
		n, convErr := strconv.ParseUint(v, 10, 32)
		if convErr != nil {
			return 0, 0, 0, errors.New("invalid argon2id parameter value")
		}
		switch k {
		case "m":
			if n < 1024 || n > 65536 {
				return 0, 0, 0, errors.New("argon2id memory out of bounds")
			}
			memKiB = uint32(n)
			mSet = true
		case "t":
			if n < 1 || n > 10 {
				return 0, 0, 0, errors.New("argon2id iterations out of bounds")
			}
			timeCost = uint32(n)
			tSet = true
		case "p":
			if n < 1 || n > 4 {
				return 0, 0, 0, errors.New("argon2id parallelism out of bounds")
			}
			threads = uint8(n)
			pSet = true
		default:
			return 0, 0, 0, errors.New("unknown argon2id parameter")
		}
	}
	if !mSet || !tSet || !pSet {
		return 0, 0, 0, errors.New("missing argon2id parameter")
	}
	return memKiB, timeCost, threads, nil
}

// KDFSemaphore bounds concurrent Argon2id evaluations to protect container memory.
type KDFSemaphore struct {
	sem  chan struct{}
	wait time.Duration
}

// NewKDFSemaphore constructs a bounded concurrency semaphore for Argon2id verification.
func NewKDFSemaphore(slots int, wait time.Duration) *KDFSemaphore {
	if slots <= 0 {
		slots = DefaultMaxConcurrentHashes
	}
	if wait <= 0 {
		wait = DefaultSemaphoreWait
	}
	return &KDFSemaphore{
		sem:  make(chan struct{}, slots),
		wait: wait,
	}
}

// Acquire claims a KDF slot or returns ErrTooBusy after wait.
func (s *KDFSemaphore) Acquire(ctx context.Context) error {
	select {
	case s.sem <- struct{}{}:
		return nil
	default:
	}
	timer := time.NewTimer(s.wait)
	defer timer.Stop()
	select {
	case s.sem <- struct{}{}:
		return nil
	case <-timer.C:
		return ErrTooBusy
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Release frees one KDF slot.
func (s *KDFSemaphore) Release() {
	<-s.sem
}
