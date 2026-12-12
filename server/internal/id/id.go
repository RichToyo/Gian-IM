package id

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	crockfordAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	codeAlphabet      = "23456789ABCDEFGHJKMNPQRSTVWXYZ"
)

var (
	mu         sync.Mutex
	lastMillis uint64
	lastRand   [10]byte
)

// NewULID generates a monotonically increasing, lexicographically sortable 26-char ULID.
func NewULID() string {
	mu.Lock()
	defer mu.Unlock()

	now := uint64(time.Now().UTC().UnixMilli())
	if now == lastMillis {
		// Increment 80-bit random component for monotonicity within the same millisecond.
		for i := len(lastRand) - 1; i >= 0; i-- {
			lastRand[i]++
			if lastRand[i] != 0 {
				break
			}
		}
	} else {
		lastMillis = now
		if _, err := rand.Read(lastRand[:]); err != nil {
			panic(fmt.Sprintf("id: crypto/rand failed: %v", err))
		}
	}

	var b [16]byte
	b[0] = byte(now >> 40)
	b[1] = byte(now >> 32)
	b[2] = byte(now >> 24)
	b[3] = byte(now >> 16)
	b[4] = byte(now >> 8)
	b[5] = byte(now)
	copy(b[6:], lastRand[:])

	return encodeBase32(b)
}

func encodeBase32(b [16]byte) string {
	var out [26]byte
	// 48-bit timestamp -> 10 chars
	out[0] = crockfordAlphabet[(b[0]&224)>>5]
	out[1] = crockfordAlphabet[b[0]&31]
	out[2] = crockfordAlphabet[(b[1]&248)>>3]
	out[3] = crockfordAlphabet[((b[1]&7)<<2)|((b[2]&192)>>6)]
	out[4] = crockfordAlphabet[(b[2]&62)>>1]
	out[5] = crockfordAlphabet[((b[2]&1)<<4)|((b[3]&240)>>4)]
	out[6] = crockfordAlphabet[((b[3]&15)<<1)|((b[4]&128)>>7)]
	out[7] = crockfordAlphabet[(b[4]&124)>>2]
	out[8] = crockfordAlphabet[((b[4]&3)<<3)|((b[5]&224)>>5)]
	out[9] = crockfordAlphabet[b[5]&31]

	// 80-bit randomness -> 16 chars
	out[10] = crockfordAlphabet[(b[6]&248)>>3]
	out[11] = crockfordAlphabet[((b[6]&7)<<2)|((b[7]&192)>>6)]
	out[12] = crockfordAlphabet[(b[7]&62)>>1]
	out[13] = crockfordAlphabet[((b[7]&1)<<4)|((b[8]&240)>>4)]
	out[14] = crockfordAlphabet[((b[8]&15)<<1)|((b[9]&128)>>7)]
	out[15] = crockfordAlphabet[(b[9]&124)>>2]
	out[16] = crockfordAlphabet[((b[9]&3)<<3)|((b[10]&224)>>5)]
	out[17] = crockfordAlphabet[b[10]&31]
	out[18] = crockfordAlphabet[(b[11]&248)>>3]
	out[19] = crockfordAlphabet[((b[11]&7)<<2)|((b[12]&192)>>6)]
	out[20] = crockfordAlphabet[(b[12]&62)>>1]
	out[21] = crockfordAlphabet[((b[12]&1)<<4)|((b[13]&240)>>4)]
	out[22] = crockfordAlphabet[((b[13]&15)<<1)|((b[14]&128)>>7)]
	out[23] = crockfordAlphabet[(b[14]&124)>>2]
	out[24] = crockfordAlphabet[((b[14]&3)<<3)|((b[15]&224)>>5)]
	out[25] = crockfordAlphabet[b[15]&31]

	return string(out[:])
}

func NewMemberID() string         { return "mem_" + NewULID() }
func NewDeviceID() string         { return "dev_" + NewULID() }
func NewEnrollmentCodeID() string { return "enr_" + NewULID() }
func NewConversationID() string   { return "conv_" + NewULID() }
func NewMessageID() string        { return "msg_" + NewULID() }
func NewEventID() string          { return "evt_" + NewULID() }

// NewEnrollmentCode generates a human-readable one-time enrollment code like GIAN-7K4M-9P2Q-X8RV.
func NewEnrollmentCode() (string, error) {
	const groups = 3
	const groupLen = 4
	total := groups * groupLen
	chars := make([]byte, total)
	buf := make([]byte, total*2)
	filled := 0
	maxValid := byte(256 - (256 % len(codeAlphabet)))

	for filled < total {
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("generate enrollment code: %w", err)
		}
		for _, v := range buf {
			if v < maxValid {
				chars[filled] = codeAlphabet[int(v)%len(codeAlphabet)]
				filled++
				if filled == total {
					break
				}
			}
		}
	}

	return fmt.Sprintf("GIAN-%s-%s-%s", string(chars[0:4]), string(chars[4:8]), string(chars[8:12])), nil
}

// NormalizeEnrollmentCode canonicalizes user input before hashing.
func NormalizeEnrollmentCode(code string) string {
	return strings.ToUpper(strings.TrimSpace(code))
}

// HashEnrollmentCode returns the lowercase SHA-256 hex digest of the normalized code.
func HashEnrollmentCode(code string) string {
	sum := sha256.Sum256([]byte(NormalizeEnrollmentCode(code)))
	return hex.EncodeToString(sum[:])
}
