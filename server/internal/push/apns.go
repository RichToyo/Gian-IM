// Package push implements Apple APNs HTTP/2 push delivery with cached ES256
// provider JWTs and bounded asynchronous dispatch for V2 messages.
package push

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
)

const (
	EnvSandbox        = "sandbox"
	EnvProduction     = "production"
	ProductionBaseURL = "https://api.push.apple.com"
	SandboxBaseURL    = "https://api.sandbox.push.apple.com"
	MaxJWTAge         = 45 * time.Minute
	DefaultTimeout    = 5 * time.Second
	maxBodyPreview    = 180
)

// APNsCredentials holds the decrypted or encrypted APNs signing configuration.
type APNsCredentials struct {
	CompanyID   string
	TeamID      string
	KeyID       string
	Topic       string
	Environment string
	P8KeyEnc    []byte
}

// APNsAlert is the Apple alert dictionary inside aps.
type APNsAlert struct {
	Title    string `json:"title"`
	Subtitle string `json:"subtitle,omitempty"`
	Body     string `json:"body"`
}

// APNsAPS is the Apple aps notification dictionary.
type APNsAPS struct {
	Alert          APNsAlert `json:"alert"`
	Sound          string    `json:"sound"`
	MutableContent int       `json:"mutable-content,omitempty"`
	ThreadID       string    `json:"thread-id,omitempty"`
}

// GianPushData carries deep-link metadata for the Gian iOS client.
type GianPushData struct {
	ConversationID string `json:"conversation_id"`
	RootID         string `json:"root_id"`
	MessageID      string `json:"message_id"`
	SenderID       string `json:"sender_id"`
}

// APNsPayload is the full JSON payload sent to APNs.
type APNsPayload struct {
	APS  APNsAPS      `json:"aps"`
	Gian GianPushData `json:"gian"`
}

// SendResult captures the outcome of a single APNs HTTP/2 delivery attempt.
type SendResult struct {
	OK           bool
	StatusCode   int
	Reason       string
	InvalidToken bool
	Detail       string
}

// SenderOptions configures an APNs HTTP/2 Sender.
type SenderOptions struct {
	HTTPClient        *http.Client
	ProductionBaseURL string
	SandboxBaseURL    string
	EncryptionKey     []byte
	Now               func() time.Time
}

type jwtCacheKey struct {
	companyID string
	teamID    string
	keyID     string
	keyHash   string
}

type cachedJWT struct {
	token    string
	issuedAt time.Time
}

// Sender sends APNs push notifications over HTTP/2 and caches ES256 provider JWTs
// for up to 45 minutes per Apple's 60-minute token lifetime policy.
type Sender struct {
	client        *http.Client
	prodBaseURL   string
	sandboxURL    string
	encryptionKey []byte
	now           func() time.Time

	mu    sync.Mutex
	cache map[jwtCacheKey]cachedJWT
}

// NewDefaultHTTPClient constructs a standard-library HTTP/2-capable client
// with a 5-second timeout.
func NewDefaultHTTPClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ForceAttemptHTTP2 = true
	return &http.Client{
		Transport: tr,
		Timeout:   DefaultTimeout,
	}
}

// NewSender creates an APNs HTTP/2 sender.
func NewSender(opts SenderOptions) *Sender {
	client := opts.HTTPClient
	if client == nil {
		client = NewDefaultHTTPClient()
	}
	prod := strings.TrimRight(strings.TrimSpace(opts.ProductionBaseURL), "/")
	if prod == "" {
		prod = ProductionBaseURL
	}
	sandbox := strings.TrimRight(strings.TrimSpace(opts.SandboxBaseURL), "/")
	if sandbox == "" {
		sandbox = SandboxBaseURL
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Sender{
		client:        client,
		prodBaseURL:   prod,
		sandboxURL:    sandbox,
		encryptionKey: opts.EncryptionKey,
		now:           nowFn,
		cache:         make(map[jwtCacheKey]cachedJWT),
	}
}

// DecryptAPNsKey decrypts the AES-256-GCM encrypted .p8 PEM stored by webadmin.
func DecryptAPNsKey(key []byte, companyID string, ciphertext []byte) ([]byte, error) {
	if len(key) != 32 {
		return nil, errors.New("encryption key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonceSize := gcm.NonceSize()
	if len(ciphertext) <= nonceSize {
		return nil, errors.New("encrypted APNs key is malformed")
	}
	nonce, body := ciphertext[:nonceSize], ciphertext[nonceSize:]
	aad := []byte("gian-im:apns-p8:" + companyID)
	return gcm.Open(nil, nonce, body, aad)
}

// ParseAPNsPrivateKey parses and validates an ECDSA P-256 .p8 PEM private key.
func ParseAPNsPrivateKey(pemData []byte) (*ecdsa.PrivateKey, error) {
	trimmed := bytes.TrimSpace(pemData)
	if len(trimmed) == 0 {
		return nil, errors.New("p8_key is empty")
	}
	block, _ := pem.Decode(trimmed)
	if block == nil {
		return nil, errors.New("p8_key must be valid PEM format")
	}
	var rawKey any
	var err error
	switch block.Type {
	case "PRIVATE KEY":
		rawKey, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	case "EC PRIVATE KEY":
		rawKey, err = x509.ParseECPrivateKey(block.Bytes)
	default:
		return nil, errors.New("p8_key PEM block must be PRIVATE KEY or EC PRIVATE KEY")
	}
	if err != nil {
		return nil, errors.New("p8_key could not be parsed as a valid private key")
	}
	ecKey, ok := rawKey.(*ecdsa.PrivateKey)
	if !ok || ecKey == nil {
		return nil, errors.New("p8_key must be an ECDSA private key")
	}
	if ecKey.Curve != elliptic.P256() {
		return nil, errors.New("p8_key must use the ECDSA P-256 curve")
	}
	return ecKey, nil
}

// SignAPNsJWT generates and self-verifies an RFC 7519 ES256 APNs provider token.
func SignAPNsJWT(key *ecdsa.PrivateKey, teamID, keyID string, now time.Time) (string, error) {
	if key == nil || key.Curve != elliptic.P256() {
		return "", errors.New("invalid ECDSA P-256 signing key")
	}
	headerBytes, err := json.Marshal(map[string]string{"alg": "ES256", "kid": keyID})
	if err != nil {
		return "", err
	}
	claimsBytes, err := json.Marshal(map[string]any{"iss": teamID, "iat": now.UTC().Unix()})
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signingInput := enc.EncodeToString(headerBytes) + "." + enc.EncodeToString(claimsBytes)
	digest := sha256.Sum256([]byte(signingInput))

	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", err
	}
	if !ecdsa.Verify(&key.PublicKey, digest[:], r, s) {
		return "", errors.New("ECDSA P-256 signature verification failed")
	}
	sig := make([]byte, 64)
	rBytes := r.Bytes()
	sBytes := s.Bytes()
	copy(sig[32-len(rBytes):32], rBytes)
	copy(sig[64-len(sBytes):64], sBytes)
	rCheck := new(big.Int).SetBytes(sig[:32])
	sCheck := new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(&key.PublicKey, digest[:], rCheck, sCheck) {
		return "", errors.New("ECDSA P-256 signature encoding check failed")
	}
	return signingInput + "." + enc.EncodeToString(sig), nil
}

// ProviderJWT returns a cached ES256 JWT (valid up to 45 minutes) or signs a fresh one.
func (s *Sender) ProviderJWT(creds APNsCredentials) (string, error) {
	if len(creds.P8KeyEnc) == 0 {
		return "", errors.New("APNs signing key is missing")
	}
	keyDigest := sha256.Sum256(creds.P8KeyEnc)
	cacheKey := jwtCacheKey{
		companyID: creds.CompanyID,
		teamID:    creds.TeamID,
		keyID:     creds.KeyID,
		keyHash:   hex.EncodeToString(keyDigest[:]),
	}
	now := s.now().UTC()

	s.mu.Lock()
	if cached, ok := s.cache[cacheKey]; ok && now.Sub(cached.issuedAt) < MaxJWTAge && !now.Before(cached.issuedAt) {
		tok := cached.token
		s.mu.Unlock()
		return tok, nil
	}
	s.mu.Unlock()

	plaintext, err := DecryptAPNsKey(s.encryptionKey, creds.CompanyID, creds.P8KeyEnc)
	if err != nil {
		return "", errors.New("stored APNs .p8 signing key could not be decrypted")
	}
	privKey, err := ParseAPNsPrivateKey(plaintext)
	if err != nil {
		return "", err
	}
	signed, err := SignAPNsJWT(privKey, creds.TeamID, creds.KeyID, now)
	if err != nil {
		return "", err
	}

	s.mu.Lock()
	s.cache[cacheKey] = cachedJWT{token: signed, issuedAt: now}
	s.mu.Unlock()
	return signed, nil
}

// Send delivers an APNs alert payload over HTTP/2 to the target device token.
func (s *Sender) Send(ctx context.Context, creds APNsCredentials, deviceToken, environment, topic string, payload APNsPayload) SendResult {
	jwtToken, err := s.ProviderJWT(creds)
	if err != nil {
		return SendResult{OK: false, Detail: err.Error()}
	}
	return s.SendWithJWT(ctx, jwtToken, deviceToken, environment, topic, payload)
}

// SendWithJWT delivers an APNs alert payload over HTTP/2 using a pre-signed JWT.
func (s *Sender) SendWithJWT(ctx context.Context, jwtToken, deviceToken, environment, topic string, payload APNsPayload) SendResult {
	env := strings.ToLower(strings.TrimSpace(environment))
	if env != EnvProduction && env != EnvSandbox {
		env = EnvSandbox
	}
	baseURL := s.sandboxURL
	if env == EnvProduction {
		baseURL = s.prodBaseURL
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return SendResult{OK: false, Detail: "Failed to encode APNs payload."}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/3/device/"+deviceToken, bytes.NewReader(rawPayload))
	if err != nil {
		return SendResult{OK: false, Detail: "Failed to construct APNs request."}
	}
	req.Header.Set("Authorization", "bearer "+jwtToken)
	req.Header.Set("apns-topic", topic)
	req.Header.Set("apns-push-type", "alert")
	req.Header.Set("apns-priority", "10")
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		// Never expose device token or auth header in error details.
		return SendResult{OK: false, Detail: "APNs HTTP/2 request failed."}
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return SendResult{
			OK:         true,
			StatusCode: resp.StatusCode,
			Detail:     fmt.Sprintf("APNs notification delivered (%s).", env),
		}
	}

	var apnsErr struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(body, &apnsErr)
	reason := strings.TrimSpace(apnsErr.Reason)
	if reason == "" {
		reason = strings.TrimSpace(string(body))
	}
	if reason == "" {
		reason = http.StatusText(resp.StatusCode)
	}
	if len(reason) > 200 {
		reason = reason[:200]
	}

	invalidToken := resp.StatusCode == http.StatusGone ||
		(resp.StatusCode == http.StatusBadRequest && strings.EqualFold(apnsErr.Reason, "BadDeviceToken"))

	return SendResult{
		OK:           false,
		StatusCode:   resp.StatusCode,
		Reason:       reason,
		InvalidToken: invalidToken,
		Detail:       fmt.Sprintf("APNs rejected notification (HTTP %d): %s", resp.StatusCode, reason),
	}
}

// BuildMessagePayload builds the Gian iOS deep-link APNs payload for a V2 message.
func BuildMessagePayload(conv c.Conversation, msg c.Message, senderName string) APNsPayload {
	sender := strings.TrimSpace(senderName)
	if sender == "" {
		sender = msg.Sender.ID
	}
	var title, subtitle string
	if conv.Kind == c.Channel {
		chName := strings.TrimSpace(conv.Name)
		if chName == "" {
			title = "Channel"
		} else {
			title = "#" + strings.TrimPrefix(chName, "#")
		}
		subtitle = sender
	} else {
		title = sender
	}

	body := clampPreview(msg.Body, maxBodyPreview)
	if body == "" {
		if len(msg.Attachments) == 1 {
			body = "Sent an attachment"
		} else if len(msg.Attachments) > 1 {
			body = fmt.Sprintf("Sent %d attachments", len(msg.Attachments))
		} else {
			body = "New message"
		}
	}

	threadID := conv.ID
	if msg.RootID != "" {
		threadID = msg.RootID
	}

	return APNsPayload{
		APS: APNsAPS{
			Alert: APNsAlert{
				Title:    title,
				Subtitle: subtitle,
				Body:     body,
			},
			Sound:          "default",
			MutableContent: 1,
			ThreadID:       threadID,
		},
		Gian: GianPushData{
			ConversationID: conv.ID,
			RootID:         msg.RootID,
			MessageID:      msg.ID,
			SenderID:       msg.Sender.ID,
		},
	}
}

func clampPreview(raw string, maxRunes int) string {
	normalized := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	if normalized == "" {
		return ""
	}
	if utf8.RuneCountInString(normalized) <= maxRunes {
		return normalized
	}
	runes := []rune(normalized)
	return strings.TrimSpace(string(runes[:maxRunes-1])) + "…"
}
