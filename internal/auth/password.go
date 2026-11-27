package auth

import (
	"crypto/rand"
	"crypto/subtle"
	_ "embed" // commonpasswords.txt
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// argon2id parameters (doc 10 §4.1, OWASP baseline). Raise them here; stored
// hashes with weaker parameters are re-hashed at the next successful login.
const (
	ArgonMemoryKiB = 19456
	ArgonTime      = 2
	ArgonThreads   = 1
	ArgonSaltLen   = 16
	ArgonKeyLen    = 32
)

// Password policy (doc 10 §4.1, NIST SP 800-63B style). No composition rules.
const (
	MinPasswordLen = 12  // characters (runes), not bytes
	MaxPasswordLen = 128 // characters (runes)
)

// GeneratedPasswordLen is the length of GeneratePassword's output (doc 10 §4.2).
const GeneratedPasswordLen = 20

// ErrMalformedHash means a stored password hash is not a PHC argon2id string
// this hub can verify.
var ErrMalformedHash = errors.New("malformed password hash")

// Params are argon2id parameters.
type Params struct {
	MemoryKiB uint32
	Time      uint32
	Threads   uint8
	SaltLen   uint32
	KeyLen    uint32
}

// DefaultParams returns the current parameters, from the Argon* constants.
func DefaultParams() Params {
	return Params{MemoryKiB: ArgonMemoryKiB, Time: ArgonTime, Threads: ArgonThreads, SaltLen: ArgonSaltLen, KeyLen: ArgonKeyLen}
}

// weakerThan reports whether p is weaker than cur in any parameter that matters.
func (p Params) weakerThan(cur Params) bool {
	return p.MemoryKiB < cur.MemoryKiB || p.Time < cur.Time || p.SaltLen < cur.SaltLen || p.KeyLen < cur.KeyLen
}

// Hasher hashes and verifies passwords with fixed argon2id parameters.
// Production uses DefaultParams; tests may use cheaper ones.
type Hasher struct {
	params Params
	dummy  func() string // hash of a random password, for unknown users
}

// NewHasher returns a Hasher for p.
func NewHasher(p Params) *Hasher {
	h := &Hasher{params: p}
	h.dummy = sync.OnceValue(func() string {
		s, err := h.Hash(rand.Text())
		if err != nil {
			panic(err) // only fails if crypto/rand fails, which aborts anyway
		}
		return s
	})
	return h
}

// Hash returns the PHC string for password:
// $argon2id$v=19$m=19456,t=2,p=1$<salt>$<key>, base64 without padding.
func (h *Hasher) Hash(password string) (string, error) {
	salt := make([]byte, h.params.SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("auth: salt: %w", err)
	}
	p := h.params
	key := argon2.IDKey([]byte(password), salt, p.Time, p.MemoryKiB, p.Threads, p.KeyLen)
	return encodeHash(p, salt, key), nil
}

// Verify checks password against a stored PHC string, using the parameters in
// that string. needsRehash is true when the password matched and the stored
// parameters are weaker than the Hasher's.
func (h *Hasher) Verify(encoded, password string) (ok, needsRehash bool, err error) {
	p, salt, key, err := decodeHash(encoded)
	if err != nil {
		return false, false, err
	}
	got := argon2.IDKey([]byte(password), salt, p.Time, p.MemoryKiB, p.Threads, p.KeyLen)
	if subtle.ConstantTimeCompare(got, key) != 1 {
		return false, false, nil
	}
	return true, p.weakerThan(h.params), nil
}

// VerifyDummy spends the same time as Verify on a real user, so a login for an
// unknown username takes as long as one with a wrong password (doc 10 §4.1).
func (h *Hasher) VerifyDummy(password string) {
	_, _, _ = h.Verify(h.dummy(), password)
}

var b64 = base64.RawStdEncoding

func encodeHash(p Params, salt, key []byte) string {
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, p.MemoryKiB, p.Time, p.Threads, b64.EncodeToString(salt), b64.EncodeToString(key))
}

// decodeHash parses a PHC argon2id string. The bounds stop a corrupt row from
// making the hub allocate gigabytes or spin for minutes.
func decodeHash(s string) (Params, []byte, []byte, error) {
	parts := strings.Split(s, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != fmt.Sprintf("v=%d", argon2.Version) {
		return Params{}, nil, nil, ErrMalformedHash
	}
	var p Params
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.MemoryKiB, &p.Time, &p.Threads); err != nil ||
		parts[3] != fmt.Sprintf("m=%d,t=%d,p=%d", p.MemoryKiB, p.Time, p.Threads) {
		return Params{}, nil, nil, ErrMalformedHash
	}
	salt, err1 := b64.DecodeString(parts[4])
	key, err2 := b64.DecodeString(parts[5])
	if err1 != nil || err2 != nil {
		return Params{}, nil, nil, ErrMalformedHash
	}
	p.SaltLen, p.KeyLen = uint32(len(salt)), uint32(len(key))
	if p.Threads < 1 || p.Threads > maxDecodeThreads || p.Time < 1 || p.Time > maxDecodeTime ||
		p.MemoryKiB < 8*uint32(p.Threads) || p.MemoryKiB > maxDecodeMemoryKiB ||
		p.SaltLen < 8 || p.SaltLen > 64 || p.KeyLen < 16 || p.KeyLen > 64 {
		return Params{}, nil, nil, ErrMalformedHash
	}
	return p, salt, key, nil
}

// Upper bounds for parameters read from a stored hash. A login against a
// tampered or corrupt row must not make the hub allocate gigabytes or spin for
// minutes; these leave ample headroom above the current parameters.
const (
	maxDecodeMemoryKiB = 256 * 1024 // 256 MiB
	maxDecodeTime      = 10
	maxDecodeThreads   = 16
)

// PolicyError says why a new password is not acceptable. Its message is safe
// to show to the user and never contains the password.
type PolicyError struct {
	Reason string
}

func (e *PolicyError) Error() string { return "password " + e.Reason }

// CheckPassword applies the password policy (doc 10 §4.1) to a new password for username.
func CheckPassword(username, password string) error {
	n := utf8.RuneCountInString(password)
	switch {
	case n < MinPasswordLen:
		return &PolicyError{Reason: fmt.Sprintf("must be at least %d characters", MinPasswordLen)}
	case n > MaxPasswordLen:
		return &PolicyError{Reason: fmt.Sprintf("must be at most %d characters", MaxPasswordLen)}
	case strings.EqualFold(strings.TrimSpace(password), strings.TrimSpace(username)):
		return &PolicyError{Reason: "must not be the same as the username"}
	case isCommonPassword(password):
		return &PolicyError{Reason: "is too common; choose a longer or less predictable one"}
	}
	return nil
}

// GeneratePassword returns a random 20-character password (100 bits) from the
// base32 alphabet A-Z, 2-7, which has no look-alike characters.
func GeneratePassword() string {
	return rand.Text()[:GeneratedPasswordLen]
}

//go:embed commonpasswords.txt
var commonPasswordsTxt string

var commonPasswords = sync.OnceValue(func() map[string]struct{} {
	m := make(map[string]struct{})
	for line := range strings.Lines(commonPasswordsTxt) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m[strings.ToLower(line)] = struct{}{}
	}
	return m
})

// isCommonPassword reports whether password is on the embedded list, ignoring case.
func isCommonPassword(password string) bool {
	_, found := commonPasswords()[strings.ToLower(password)]
	return found
}
