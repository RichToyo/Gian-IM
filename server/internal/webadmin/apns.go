package webadmin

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
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"
)

const (
	APNsEnvSandbox    = "sandbox"
	APNsEnvProduction = "production"
)

// DeriveEncryptionKey derives a 32-byte AES-256 key from a server secret with
// domain separation. If seed is empty, a fresh CSPRNG key is generated.
func DeriveEncryptionKey(seed string) []byte {
	trimmed := strings.TrimSpace(seed)
	if trimmed != "" {
		sum := sha256.Sum256([]byte("gian-im:apns-p8-encryption:v1:" + trimmed))
		return sum[:]
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	return key
}

func encryptAPNsKey(key []byte, companyID string, plaintext []byte) ([]byte, error) {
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
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	aad := []byte("gian-im:apns-p8:" + companyID)
	return gcm.Seal(nonce, nonce, plaintext, aad), nil
}

func decryptAPNsKey(key []byte, companyID string, ciphertext []byte) ([]byte, error) {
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

// ParseAPNsPrivateKey parses and validates an Apple APNs .p8 PEM private key,
// requiring an ECDSA P-256 key.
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
	// Confirm decoded signature round-trips cleanly.
	rCheck := new(big.Int).SetBytes(sig[:32])
	sCheck := new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(&key.PublicKey, digest[:], rCheck, sCheck) {
		return "", errors.New("ECDSA P-256 signature encoding check failed")
	}
	return signingInput + "." + enc.EncodeToString(sig), nil
}

func sendAPNsTestNotification(ctx context.Context, client *http.Client, cfg APNsStoredConfig, jwtToken, deviceToken string) (bool, string) {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	host := "https://api.sandbox.push.apple.com"
	if cfg.Environment == APNsEnvProduction {
		host = "https://api.push.apple.com"
	}
	payload := []byte(`{"aps":{"alert":{"title":"Gian-IM","body":"APNs test notification"},"sound":"default"}}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+"/3/device/"+deviceToken, bytes.NewReader(payload))
	if err != nil {
		return false, "Failed to construct APNs request."
	}
	req.Header.Set("Authorization", "bearer "+jwtToken)
	req.Header.Set("apns-topic", cfg.Topic)
	req.Header.Set("apns-push-type", "alert")
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return false, fmt.Sprintf("APNs request failed: %v", RedactLogText(err.Error()))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return true, fmt.Sprintf("APNs test notification delivered (%s).", cfg.Environment)
	}
	reason := strings.TrimSpace(string(body))
	if reason == "" {
		reason = http.StatusText(resp.StatusCode)
	}
	return false, fmt.Sprintf("APNs rejected test notification (HTTP %d): %s", resp.StatusCode, RedactLogText(reason))
}

func validateAPNsRequest(req UpdateAPNsRequest) (teamID, keyID, topic, env string, err error) {
	teamID = strings.TrimSpace(req.TeamID)
	keyID = strings.TrimSpace(req.KeyID)
	topic = strings.TrimSpace(req.Topic)
	env = strings.ToLower(strings.TrimSpace(req.Environment))
	if teamID == "" || len(teamID) > 32 {
		return "", "", "", "", fail(400, "VALIDATION_ERROR", "team_id must contain 1..32 characters.")
	}
	if keyID == "" || len(keyID) > 32 {
		return "", "", "", "", fail(400, "VALIDATION_ERROR", "key_id must contain 1..32 characters.")
	}
	if topic == "" || len(topic) > 255 {
		return "", "", "", "", fail(400, "VALIDATION_ERROR", "topic must contain 1..255 characters.")
	}
	if env != APNsEnvSandbox && env != APNsEnvProduction {
		return "", "", "", "", fail(400, "VALIDATION_ERROR", "environment must be sandbox or production.")
	}
	return teamID, keyID, topic, env, nil
}
