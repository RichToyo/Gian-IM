package adminweb

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/bcrypt"
)

// ValidatePasswordHash verifies that hash is a well-formed bcrypt or Argon2id PHC string.
func ValidatePasswordHash(hash string) error {
	h := strings.TrimSpace(hash)
	if h == "" {
		return errors.New("adminweb: GIAN_IM_ADMIN_PASSWORD_HASH is required when GIAN_IM_ADMIN_WEB_ENABLED=true")
	}
	if strings.HasPrefix(h, "$2a$") || strings.HasPrefix(h, "$2b$") || strings.HasPrefix(h, "$2y$") {
		if _, err := bcrypt.Cost([]byte(h)); err != nil {
			return fmt.Errorf("adminweb: malformed bcrypt hash: %w", err)
		}
		return nil
	}
	if strings.HasPrefix(h, "$argon2id$") {
		if _, err := parseArgon2idHash(h); err != nil {
			return fmt.Errorf("adminweb: malformed argon2id hash: %w", err)
		}
		return nil
	}
	return errors.New("adminweb: GIAN_IM_ADMIN_PASSWORD_HASH must be a bcrypt ($2a$/$2b$/$2y$) or Argon2id ($argon2id$...) hash")
}

// VerifyPassword checks password against a bcrypt or Argon2id PHC hash in constant time.
func VerifyPassword(hash, password string) bool {
	h := strings.TrimSpace(hash)
	if strings.HasPrefix(h, "$2a$") || strings.HasPrefix(h, "$2b$") || strings.HasPrefix(h, "$2y$") {
		return bcrypt.CompareHashAndPassword([]byte(h), []byte(password)) == nil
	}
	if strings.HasPrefix(h, "$argon2id$") {
		params, err := parseArgon2idHash(h)
		if err != nil {
			return false
		}
		derived := argon2.IDKey([]byte(password), params.salt, params.time, params.memory, params.threads, uint32(len(params.key)))
		return subtle.ConstantTimeCompare(derived, params.key) == 1
	}
	return false
}

// HashPasswordArgon2id generates a standard PHC Argon2id hash suitable for GIAN_IM_ADMIN_PASSWORD_HASH.
func HashPasswordArgon2id(password string) (string, error) {
	const (
		memory  uint32 = 64 * 1024
		iters   uint32 = 3
		threads uint8  = 2
		keyLen  uint32 = 32
	)
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(password), salt, iters, memory, threads, keyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, memory, iters, threads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key),
	), nil
}

type argon2Params struct {
	memory  uint32
	time    uint32
	threads uint8
	salt    []byte
	key     []byte
}

func parseArgon2idHash(encoded string) (*argon2Params, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return nil, errors.New("invalid PHC segment count")
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return nil, errors.New("unsupported argon2 version")
	}

	var p argon2Params
	for _, kv := range strings.Split(parts[3], ",") {
		pair := strings.SplitN(kv, "=", 2)
		if len(pair) != 2 {
			return nil, errors.New("invalid argon2 parameter")
		}
		val, err := strconv.ParseUint(pair[1], 10, 32)
		if err != nil || val == 0 {
			return nil, errors.New("invalid argon2 numeric parameter")
		}
		switch pair[0] {
		case "m":
			p.memory = uint32(val)
		case "t":
			p.time = uint32(val)
		case "p":
			if val > 255 {
				return nil, errors.New("argon2 parallelism out of range")
			}
			p.threads = uint8(val)
		default:
			return nil, errors.New("unknown argon2 parameter")
		}
	}
	if p.memory == 0 || p.time == 0 || p.threads == 0 {
		return nil, errors.New("incomplete argon2 parameters")
	}

	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) < 8 {
		return nil, errors.New("invalid argon2 salt")
	}
	key, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(key) < 16 {
		return nil, errors.New("invalid argon2 key")
	}
	p.salt = salt
	p.key = key
	return &p, nil
}
