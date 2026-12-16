package auth

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/store"
)

const (
	HeaderDeviceID  = "X-Gian-Device-Id"
	HeaderTimestamp = "X-Gian-Timestamp"
	HeaderNonce     = "X-Gian-Nonce"
	HeaderSignature = "X-Gian-Signature"

	MaxRequestBodyBytes = 8 << 20 // 8 MiB outer HTTP cap (5 MiB avatars plus JSON/base64 overhead)
	ReplayWindow        = 2 * model.TimestampSkewSeconds * time.Second
	LastSeenThrottle    = 60 * time.Second
)

type Principal struct {
	Device model.TrustedDevice
	Member model.Member
}

type ctxKey struct{}

func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(Principal)
	return p, ok
}

type Verifier struct {
	store     store.Store
	nowFn     func() time.Time
	replayMu  sync.Mutex
	nonces    map[string]time.Time // "deviceID|nonce" -> expiresAt
	lastClean time.Time
	seenMu    sync.Mutex
	lastSeen  map[string]time.Time
}

func NewVerifier(s store.Store) *Verifier {
	return &Verifier{
		store:    s,
		nowFn:    func() time.Time { return time.Now().UTC() },
		nonces:   make(map[string]time.Time),
		lastSeen: make(map[string]time.Time),
	}
}

// SetClockForTest overrides the clock used for timestamp skew & replay verification.
func (v *Verifier) SetClockForTest(fn func() time.Time) {
	v.nowFn = fn
}

// BuildCanonicalString constructs the exact 6-line Ed25519 signing string (§4.3).
func BuildCanonicalString(method, requestURI, timestamp, nonce, bodySHA256Hex string) string {
	return strings.Join([]string{
		model.SigningDomain,
		strings.ToUpper(method),
		requestURI,
		timestamp,
		nonce,
		bodySHA256Hex,
	}, "\n")
}

// BodySHA256Hex returns the 64-char lowercase hex SHA-256 of body.
func BodySHA256Hex(body []byte) string {
	if len(body) == 0 {
		return model.EmptyBodySHA256
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// SignRequest populates the 4 X-Gian-* Ed25519 auth headers on an HTTP request.
func SignRequest(req *http.Request, deviceID string, priv ed25519.PrivateKey, body []byte, now time.Time) error {
	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		return err
	}
	nonce := base64.RawURLEncoding.EncodeToString(nonceBytes)
	return SignRequestWithParams(req, deviceID, priv, body, strconv.FormatInt(now.UTC().Unix(), 10), nonce)
}

// SignRequestWithParams signs an HTTP request using an explicit timestamp and nonce.
func SignRequestWithParams(req *http.Request, deviceID string, priv ed25519.PrivateKey, body []byte, ts, nonce string) error {
	canonical := BuildCanonicalString(req.Method, req.URL.RequestURI(), ts, nonce, BodySHA256Hex(body))
	sig := ed25519.Sign(priv, []byte(canonical))
	req.Header.Set(HeaderDeviceID, deviceID)
	req.Header.Set(HeaderTimestamp, ts)
	req.Header.Set(HeaderNonce, nonce)
	req.Header.Set(HeaderSignature, base64.RawURLEncoding.EncodeToString(sig))
	return nil
}

// Authenticate verifies an HTTP or WebSocket Upgrade request per §4.3 / §4.4.
// It restores r.Body with the read bytes so downstream handlers can decode it.
func (v *Verifier) Authenticate(r *http.Request) (*Principal, error) {
	deviceID := strings.TrimSpace(r.Header.Get(HeaderDeviceID))
	tsStr := strings.TrimSpace(r.Header.Get(HeaderTimestamp))
	nonce := strings.TrimSpace(r.Header.Get(HeaderNonce))
	sigStr := strings.TrimSpace(r.Header.Get(HeaderSignature))

	// Step 1: Verify all 4 headers are present and timestamp parses as base-10 integer.
	if deviceID == "" || tsStr == "" || nonce == "" || sigStr == "" {
		return nil, model.NewError(model.CodeAuthMissingHeaders, "One or more required X-Gian-* authentication headers are missing.")
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return nil, model.NewError(model.CodeAuthInvalidTimestamp, "X-Gian-Timestamp must be a valid base-10 Unix epoch seconds integer.")
	}
	if !model.ValidateNonce(nonce) {
		return nil, model.NewError(model.CodeAuthInvalidSignature, "X-Gian-Nonce must be 16..64 URL-safe ASCII characters.")
	}

	// Step 2: Enforce clock skew window (|server_unix_now - timestamp| <= 60s).
	now := v.nowFn().UTC()
	skew := now.Unix() - ts
	if skew < 0 {
		skew = -skew
	}
	if skew > model.TimestampSkewSeconds {
		return nil, model.NewErrorWithDetails(
			model.CodeAuthTimestampSkew,
			fmt.Sprintf("Request timestamp is outside the allowed +-%ds window.", model.TimestampSkewSeconds),
			map[string]any{"skew_seconds": skew},
		)
	}

	// Step 3: Check replay cache for (device_id, nonce).
	if v.isNonceUsed(deviceID, nonce, now) {
		return nil, model.NewError(model.CodeAuthNonceReplay, "Nonce has already been used within the replay window.")
	}

	// Step 4: Load trusted_devices joined with members.
	dev, mem, err := v.store.GetDeviceWithMember(r.Context(), deviceID)
	if err != nil {
		if ae, ok := model.AsAppError(err); ok && ae.Code == model.CodeNotFound {
			return nil, model.NewError(model.CodeAuthInvalidSignature, "Unknown device_id or invalid Ed25519 signature.")
		}
		return nil, err
	}
	if dev.Status == model.DeviceStatusRevoked {
		return nil, model.NewError(model.CodeAuthDeviceRevoked, "This trusted device has been revoked.")
	}
	if mem.Status == model.MemberStatusOffboarded {
		return nil, model.NewError(model.CodeAuthMemberOffboarded, "The human member bound to this device has been offboarded.")
	}

	// Step 5: Read raw body, build canonical string, verify Ed25519 signature.
	var bodyBytes []byte
	if r.Body != nil {
		limited := io.LimitReader(r.Body, MaxRequestBodyBytes+1)
		bodyBytes, err = io.ReadAll(limited)
		_ = r.Body.Close()
		if err != nil {
			return nil, model.WrapError(model.CodeInvalidArgument, "Failed to read request body.", err)
		}
		if len(bodyBytes) > MaxRequestBodyBytes {
			return nil, model.NewError(model.CodePayloadTooLarge, "Request body exceeds maximum allowed size.")
		}
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	}

	if len(sigStr) != 86 {
		return nil, model.NewError(model.CodeAuthInvalidSignature, "Invalid Ed25519 signature encoding.")
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(sigStr)
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return nil, model.NewError(model.CodeAuthInvalidSignature, "Invalid Ed25519 signature encoding.")
	}
	pubKey, err := model.ValidatePublicKey(dev.PublicKey)
	if err != nil {
		return nil, model.NewError(model.CodeInternalError, "Stored device public key is invalid.")
	}

	canonical := BuildCanonicalString(r.Method, r.URL.RequestURI(), tsStr, nonce, BodySHA256Hex(bodyBytes))
	if !ed25519.Verify(pubKey, []byte(canonical), sigBytes) {
		return nil, model.NewError(model.CodeAuthInvalidSignature, "Ed25519 signature verification failed.")
	}

	// Step 6: Insert (device_id, nonce) into replay cache ONLY after verification passes.
	if !v.recordNonce(deviceID, nonce, now) {
		return nil, model.NewError(model.CodeAuthNonceReplay, "Nonce has already been used within the replay window.")
	}

	// Step 7: Throttled last_seen_at update (at most once per 60 seconds per device).
	if v.shouldUpdateLastSeen(deviceID, now) {
		_ = v.store.UpdateDeviceLastSeen(r.Context(), deviceID, now)
		tsNow := model.NewTimestamp(now)
		dev.LastSeenAt = &tsNow
	}

	return &Principal{Device: *dev, Member: *mem}, nil
}

func (v *Verifier) isNonceUsed(deviceID, nonce string, now time.Time) bool {
	key := deviceID + "|" + nonce
	v.replayMu.Lock()
	defer v.replayMu.Unlock()
	if exp, ok := v.nonces[key]; ok && exp.After(now) {
		return true
	}
	return false
}

func (v *Verifier) recordNonce(deviceID, nonce string, now time.Time) bool {
	key := deviceID + "|" + nonce
	v.replayMu.Lock()
	defer v.replayMu.Unlock()
	if now.Sub(v.lastClean) > time.Minute {
		for k, exp := range v.nonces {
			if !exp.After(now) {
				delete(v.nonces, k)
			}
		}
		v.lastClean = now
	}
	if exp, ok := v.nonces[key]; ok && exp.After(now) {
		return false
	}
	v.nonces[key] = now.Add(ReplayWindow)
	return true
}

func (v *Verifier) shouldUpdateLastSeen(deviceID string, now time.Time) bool {
	v.seenMu.Lock()
	defer v.seenMu.Unlock()
	if prev, ok := v.lastSeen[deviceID]; ok && now.Sub(prev) < LastSeenThrottle {
		return false
	}
	v.lastSeen[deviceID] = now
	return true
}

// Middleware wraps an HTTP handler with Ed25519 authentication.
func (v *Verifier) Middleware(writeErr func(http.ResponseWriter, error), next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := v.Authenticate(r)
		if err != nil {
			writeErr(w, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), *p)))
	})
}

var ErrMissingPrincipal = errors.New("auth: missing principal in context")
