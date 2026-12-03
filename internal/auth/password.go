package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
)

const (
	argonTime          uint32 = 1
	argonMemory        uint32 = 64 * 1024
	argonThreads       uint8  = 4
	argonKeyLen        uint32 = 32
	argonSaltLen              = 16
	maxHashConcurrency        = 2
)

// PasswordHasher hashes and verifies passwords with Argon2id while bounding
// concurrent computations to avoid CPU exhaustion.
type PasswordHasher struct {
	sem    chan struct{}
	onHash func()
}

// NewPasswordHasher creates a PasswordHasher capped at 2 concurrent Argon2id
// computations. If onHash is non-nil, it is invoked inside the semaphore slot
// immediately before each Argon2id computation.
func NewPasswordHasher(onHash func()) *PasswordHasher {
	return &PasswordHasher{
		sem:    make(chan struct{}, maxHashConcurrency),
		onHash: onHash,
	}
}

// MaxConcurrent reports the maximum number of concurrent Argon2id hashes
// permitted by this hasher.
func (h *PasswordHasher) MaxConcurrent() int {
	if h == nil || h.sem == nil {
		return maxHashConcurrency
	}
	return cap(h.sem)
}

func (h *PasswordHasher) acquire(ctx context.Context) (func(), error) {
	if h == nil || h.sem == nil {
		return nil, errors.New("auth: password hasher is not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case h.sem <- struct{}{}:
		return func() { <-h.sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Hash computes an Argon2id PHC-formatted hash of password, waiting for a
// concurrency slot or returning ctx.Err() if canceled while waiting.
func (h *PasswordHasher) Hash(ctx context.Context, password string) (string, error) {
	release, err := h.acquire(ctx)
	if err != nil {
		return "", err
	}
	defer release()

	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("auth: generate salt: %w", err)
	}

	if h.onHash != nil {
		h.onHash()
	}

	sum := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf(
		"$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version,
		argonMemory,
		argonTime,
		argonThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(sum),
	), nil
}

// Verify checks password against an Argon2id PHC-formatted encoded hash in
// constant time, bounded by the same concurrency semaphore as Hash.
func (h *PasswordHasher) Verify(ctx context.Context, password, encoded string) (bool, error) {
	m, t, p, salt, expected, err := parseArgon2idHash(encoded)
	if err != nil {
		return false, err
	}

	release, err := h.acquire(ctx)
	if err != nil {
		return false, err
	}
	defer release()

	if h.onHash != nil {
		h.onHash()
	}

	computed := argon2.IDKey([]byte(password), salt, t, m, p, uint32(len(expected)))
	return subtle.ConstantTimeCompare(computed, expected) == 1, nil
}

func parseArgon2idHash(encoded string) (memory, timeCost uint32, threads uint8, salt, expected []byte, err error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return 0, 0, 0, nil, nil, errors.New("auth: invalid argon2id hash format")
	}

	var version int
	if !strings.HasPrefix(parts[2], "v=") {
		return 0, 0, 0, nil, nil, errors.New("auth: invalid argon2id version")
	}
	version, err = strconv.Atoi(strings.TrimPrefix(parts[2], "v="))
	if err != nil || version != argon2.Version {
		return 0, 0, 0, nil, nil, errors.New("auth: unsupported argon2id version")
	}

	params := strings.Split(parts[3], ",")
	if len(params) != 3 ||
		!strings.HasPrefix(params[0], "m=") ||
		!strings.HasPrefix(params[1], "t=") ||
		!strings.HasPrefix(params[2], "p=") {
		return 0, 0, 0, nil, nil, errors.New("auth: invalid argon2id parameters")
	}

	m64, err := strconv.ParseUint(strings.TrimPrefix(params[0], "m="), 10, 32)
	if err != nil || m64 == 0 {
		return 0, 0, 0, nil, nil, errors.New("auth: invalid argon2id memory parameter")
	}
	t64, err := strconv.ParseUint(strings.TrimPrefix(params[1], "t="), 10, 32)
	if err != nil || t64 == 0 {
		return 0, 0, 0, nil, nil, errors.New("auth: invalid argon2id time parameter")
	}
	p64, err := strconv.ParseUint(strings.TrimPrefix(params[2], "p="), 10, 8)
	if err != nil || p64 == 0 {
		return 0, 0, 0, nil, nil, errors.New("auth: invalid argon2id threads parameter")
	}

	salt, err = base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) == 0 {
		return 0, 0, 0, nil, nil, errors.New("auth: invalid argon2id salt")
	}
	expected, err = base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(expected) == 0 {
		return 0, 0, 0, nil, nil, errors.New("auth: invalid argon2id digest")
	}

	return uint32(m64), uint32(t64), uint8(p64), salt, expected, nil
}
