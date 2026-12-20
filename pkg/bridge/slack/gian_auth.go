package slack

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
)

const (
	gianSigningDomain = "gian-im-v1"
	gianEmptySHA256   = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

	headerGianDeviceID  = "X-Gian-Device-Id"
	headerGianTimestamp = "X-Gian-Timestamp"
	headerGianNonce     = "X-Gian-Nonce"
	headerGianSignature = "X-Gian-Signature"

	deviceIdentityFilename = "device.json"
)

// MemberProfile holds directory metadata for a Gian-IM human or bot member.
type MemberProfile struct {
	ID           string      `json:"id"`
	Kind         c.ActorKind `json:"kind"`
	Handle       string      `json:"handle"`
	DisplayName  string      `json:"display_name"`
	AvatarURL    string      `json:"avatar_url,omitempty"`
	Status       string      `json:"status,omitempty"`
	HostDeviceID string      `json:"host_device_id,omitempty"`
	Online       bool        `json:"online,omitempty"`
}

// Actor converts a MemberProfile into a contract.Actor.
func (m MemberProfile) Actor() c.Actor {
	return c.Actor{
		Kind:   m.Kind,
		ID:     m.ID,
		HostID: m.HostDeviceID,
	}
}

// DeviceIdentity represents an enrolled Gian-IM trusted device and its Ed25519 keypair.
type DeviceIdentity struct {
	BaseURL     string `json:"base_url"`
	DeviceID    string `json:"device_id"`
	MemberID    string `json:"member_id"`
	CompanyID   string `json:"company_id,omitempty"`
	Handle      string `json:"handle,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	PublicKey   string `json:"public_key"`
	PrivateKey  string `json:"private_key"`
}

// PrivateKeyBytes decodes the stored 64-byte Ed25519 private key.
func (d *DeviceIdentity) PrivateKeyBytes() (ed25519.PrivateKey, error) {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(d.PrivateKey))
	if err != nil || len(raw) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid stored Ed25519 private key")
	}
	return ed25519.PrivateKey(raw), nil
}

// SignRequest populates the X-Gian-* Ed25519 authentication headers on req.
// It satisfies sdk.RemoteConfig.SignRequest.
func (d *DeviceIdentity) SignRequest(req *http.Request, body []byte) error {
	priv, err := d.PrivateKeyBytes()
	if err != nil {
		return err
	}
	if strings.TrimSpace(d.DeviceID) == "" {
		return errors.New("device_id is empty")
	}
	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		return err
	}
	nonce := base64.RawURLEncoding.EncodeToString(nonceBytes)
	ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)

	bodyHash := gianEmptySHA256
	if len(body) > 0 {
		sum := sha256.Sum256(body)
		bodyHash = hex.EncodeToString(sum[:])
	}
	canonical := strings.Join([]string{
		gianSigningDomain,
		strings.ToUpper(req.Method),
		req.URL.RequestURI(),
		ts,
		nonce,
		bodyHash,
	}, "\n")
	sig := ed25519.Sign(priv, []byte(canonical))

	req.Header.Set(headerGianDeviceID, d.DeviceID)
	req.Header.Set(headerGianTimestamp, ts)
	req.Header.Set(headerGianNonce, nonce)
	req.Header.Set(headerGianSignature, base64.RawURLEncoding.EncodeToString(sig))
	return nil
}

// LoadDeviceIdentity loads device.json from stateDir.
func LoadDeviceIdentity(stateDir string) (*DeviceIdentity, error) {
	path := filepath.Join(stateDir, deviceIdentityFilename)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var id DeviceIdentity
	if err := json.Unmarshal(data, &id); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if _, err := id.PrivateKeyBytes(); err != nil {
		return nil, err
	}
	return &id, nil
}

// SaveDeviceIdentity atomically writes device.json into stateDir with 0600 permissions.
func SaveDeviceIdentity(stateDir string, id *DeviceIdentity) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(id, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(stateDir, deviceIdentityFilename)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func detectEnrollPlatform() string {
	switch runtime.GOOS {
	case "darwin":
		return "macos"
	case "linux":
		return "linux"
	case "windows":
		return "windows"
	default:
		return "unknown"
	}
}

// Enroll generates a fresh Ed25519 keypair, enrolls the bridge device via POST /v1/enroll,
// queries GET /v1/me to capture company_id, and persists the identity into stateDir.
func Enroll(ctx context.Context, httpClient *http.Client, baseURL, inviteCode, deviceLabel, stateDir string) (*DeviceIdentity, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	inviteCode = strings.TrimSpace(inviteCode)
	deviceLabel = strings.TrimSpace(deviceLabel)
	if baseURL == "" {
		return nil, errors.New("GIAN_IM_URL is required for enrollment")
	}
	if inviteCode == "" {
		return nil, errors.New("enrollment invite code is required")
	}
	if deviceLabel == "" {
		deviceLabel = DefaultDeviceLabel
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	pubStr := base64.RawURLEncoding.EncodeToString(pub)
	privStr := base64.RawURLEncoding.EncodeToString(priv)

	payload := map[string]string{
		"enrollment_code": inviteCode,
		"public_key":      pubStr,
		"device_label":    deviceLabel,
		"platform":        detectEnrollPlatform(),
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/enroll", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("enroll request failed: %w", err)
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("enroll failed (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	var parsed struct {
		DeviceID string `json:"device_id"`
		MemberID string `json:"member_id"`
		Member   struct {
			ID          string `json:"id"`
			Handle      string `json:"handle"`
			DisplayName string `json:"display_name"`
		} `json:"member"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return nil, fmt.Errorf("decode enroll response: %w", err)
	}
	if parsed.DeviceID == "" || parsed.MemberID == "" {
		return nil, errors.New("enroll response missing device_id or member_id")
	}

	identity := &DeviceIdentity{
		BaseURL:     baseURL,
		DeviceID:    parsed.DeviceID,
		MemberID:    parsed.MemberID,
		Handle:      parsed.Member.Handle,
		DisplayName: parsed.Member.DisplayName,
		PublicKey:   pubStr,
		PrivateKey:  privStr,
	}

	// Best-effort /v1/me fetch to record company_id immediately.
	dir := NewHTTPDirectory(baseURL, identity.SignRequest, httpClient)
	if companyID, me, err := dir.Me(ctx); err == nil {
		identity.CompanyID = companyID
		if me.Handle != "" {
			identity.Handle = me.Handle
		}
		if me.DisplayName != "" {
			identity.DisplayName = me.DisplayName
		}
	}

	if err := SaveDeviceIdentity(stateDir, identity); err != nil {
		return nil, fmt.Errorf("save device identity: %w", err)
	}
	return identity, nil
}

// Directory resolves Gian-IM member display names, handles, avatars, and company ID.
type Directory interface {
	Me(ctx context.Context) (companyID string, member MemberProfile, err error)
	ListMembers(ctx context.Context) ([]MemberProfile, error)
}

// HTTPDirectory fetches member directory metadata from Gian-IM V1 endpoints using signed requests.
type HTTPDirectory struct {
	baseURL string
	sign    func(*http.Request, []byte) error
	http    *http.Client
}

// NewHTTPDirectory constructs a signed V1 directory client.
func NewHTTPDirectory(baseURL string, sign func(*http.Request, []byte) error, httpClient *http.Client) *HTTPDirectory {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &HTTPDirectory{
		baseURL: strings.TrimRight(baseURL, "/"),
		sign:    sign,
		http:    httpClient,
	}
}

func (d *HTTPDirectory) getJSON(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+path, nil)
	if err != nil {
		return err
	}
	if d.sign != nil {
		if err := d.sign(req, nil); err != nil {
			return err
		}
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return fmt.Errorf("GET %s failed (HTTP %d): %s", path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

type wireMember struct {
	ID           string  `json:"id"`
	Kind         string  `json:"kind"`
	Handle       string  `json:"handle"`
	DisplayName  string  `json:"display_name"`
	AvatarURL    *string `json:"avatar_url"`
	Status       string  `json:"status"`
	HostDeviceID *string `json:"host_device_id"`
	Online       bool    `json:"online"`
}

func (w wireMember) toProfile() MemberProfile {
	p := MemberProfile{
		ID:          w.ID,
		Kind:        c.ActorKind(w.Kind),
		Handle:      w.Handle,
		DisplayName: w.DisplayName,
		Status:      w.Status,
		Online:      w.Online,
	}
	if w.AvatarURL != nil {
		p.AvatarURL = *w.AvatarURL
	}
	if w.HostDeviceID != nil {
		p.HostDeviceID = *w.HostDeviceID
	}
	return p
}

// Me calls GET /v1/me.
func (d *HTTPDirectory) Me(ctx context.Context) (string, MemberProfile, error) {
	var resp struct {
		CompanyID string     `json:"company_id"`
		Member    wireMember `json:"member"`
	}
	if err := d.getJSON(ctx, "/v1/me", &resp); err != nil {
		return "", MemberProfile{}, err
	}
	return resp.CompanyID, resp.Member.toProfile(), nil
}

// ListMembers calls GET /v1/members?status=active.
func (d *HTTPDirectory) ListMembers(ctx context.Context) ([]MemberProfile, error) {
	var resp struct {
		Members []wireMember `json:"members"`
	}
	if err := d.getJSON(ctx, "/v1/members?status=active", &resp); err != nil {
		return nil, err
	}
	out := make([]MemberProfile, 0, len(resp.Members))
	for _, m := range resp.Members {
		out = append(out, m.toProfile())
	}
	return out, nil
}
