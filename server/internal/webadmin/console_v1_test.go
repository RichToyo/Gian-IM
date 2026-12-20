package webadmin

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/model"
)

func generateTestP8PEM(t *testing.T, curve elliptic.Curve) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func newConsoleFixture(t *testing.T) (*fixture, *LogBuffer, string, string) {
	t.Helper()
	f := newFixture(t)
	logBuf := NewLogBuffer(10)
	attRoot := t.TempDir()
	backupDir := filepath.Join(t.TempDir(), "backups")
	f.server = NewServer(Deps{
		Backend:  f.backend,
		Sessions: f.sessions,
		Logos:    f.logos,
		Authenticate: func(*http.Request) (Identity, error) {
			return f.identity, nil
		},
		CheckWrite: func(*http.Request, Identity) error {
			return f.writeErr
		},
		VerifyTOTP: func(_ context.Context, _ Identity, code string) error {
			if code != "123456" {
				return errors.New("bad totp")
			}
			return f.totpErr
		},
		Now:       func() time.Time { return testNow },
		NewID:     func() string { return fmt.Sprintf("id-%d", time.Now().UnixNano()) },
		Version:   "v1.2.3",
		Commit:    "abc1234",
		StartedAt: testNow.Add(-90 * time.Second),
		WSStats: func() WSConnections {
			return WSConnections{Total: 4, Hosts: 2, IOS: 1, Web: 1}
		},
		Limits: ServerLimits{
			WSHeartbeatSeconds:           30,
			EnrollRateLimitMax:           12,
			EnrollRateLimitWindowSeconds: 600,
			AdminLoginMaxAttempts:        6,
			AdminLoginWindowSeconds:      1200,
		},
		LogBuffer:       logBuf,
		EncryptionKey:   DeriveEncryptionKey("test-server-secret-key"),
		AttachmentRoot:  attRoot,
		BackupDir:       backupDir,
		BackupRetention: 3,
	})
	return f, logBuf, attRoot, backupDir
}

func TestAdminConsoleV1OwnerAndCSRFGuards(t *testing.T) {
	routes := []struct {
		method string
		path   string
		body   any
		write  bool
	}{
		{"GET", "/v1/web/admin/server/status", nil, false},
		{"GET", "/v1/web/admin/server/logs", nil, false},
		{"GET", "/v1/web/admin/push/apns", nil, false},
		{"PUT", "/v1/web/admin/push/apns", UpdateAPNsRequest{}, true},
		{"POST", "/v1/web/admin/push/apns/test", map[string]any{}, true},
		{"PATCH", "/v1/web/admin/devices/device-1", RenameDeviceRequest{Label: "Host"}, true},
		{"PATCH", "/v1/web/admin/bots/bot-1/dm-visibility", DMVisibilityRequest{DMVisibility: "public"}, true},
		{"GET", "/v1/web/admin/conversations", nil, false},
		{"GET", "/v1/web/admin/storage", nil, false},
		{"POST", "/v1/web/admin/storage/cleanup", StorageCleanupRequest{Categories: []string{"orphan_files"}}, true},
		{"GET", "/v1/web/admin/backups", nil, false},
		{"POST", "/v1/web/admin/backups", map[string]any{}, true},
	}
	for _, route := range routes {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			f, _, _, _ := newConsoleFixture(t)
			f.identity.Role = RoleMember
			requireStatus(t, f.request(t, route.method, route.path, route.body), http.StatusForbidden)
			if len(f.backend.Audit["company-a"]) != 0 {
				t.Fatalf("non-owner wrote audit log: %+v", f.backend.Audit["company-a"])
			}

			f.identity.Authenticated = false
			requireStatus(t, f.request(t, route.method, route.path, route.body), http.StatusUnauthorized)

			if route.write {
				f.identity.Authenticated = true
				f.identity.Role = RoleOwner
				f.writeErr = errors.New("csrf mismatch")
				requireStatus(t, f.request(t, route.method, route.path, route.body), http.StatusForbidden)
			}
		})
	}
}

func TestServerStatusOKAndDegraded(t *testing.T) {
	f, _, _, _ := newConsoleFixture(t)
	rec := f.request(t, "GET", "/v1/web/admin/server/status", nil)
	requireStatus(t, rec, http.StatusOK)
	resp := decodeResponse[ServerStatusResponse](t, rec)
	if resp.Status != "ok" || resp.Version != "v1.2.3" || resp.Commit != "abc1234" {
		t.Fatalf("unexpected status: %+v", resp)
	}
	if resp.UptimeSeconds != 90 || resp.StartedAt != formatTime(testNow.Add(-90*time.Second)) {
		t.Fatalf("unexpected uptime/started_at: %+v", resp)
	}
	if resp.WSConnections.Total != 4 || resp.WSConnections.Hosts != 2 || resp.WSConnections.IOS != 1 || resp.WSConnections.Web != 1 {
		t.Fatalf("unexpected ws_connections: %+v", resp.WSConnections)
	}
	if resp.DB.Status != "ok" {
		t.Fatalf("unexpected db status: %+v", resp.DB)
	}
	if resp.Limits.WSHeartbeatSeconds != 30 || resp.Limits.EnrollRateLimitMax != 12 || resp.Limits.EnrollRateLimitWindowSeconds != 600 || resp.Limits.AdminLoginMaxAttempts != 6 || resp.Limits.AdminLoginWindowSeconds != 1200 {
		t.Fatalf("unexpected limits: %+v", resp.Limits)
	}

	f.backend.DBHealth = &DBStatus{Status: "error", PingMs: 12, SizeBytes: 0}
	rec = f.request(t, "GET", "/v1/web/admin/server/status", nil)
	requireStatus(t, rec, http.StatusOK)
	degraded := decodeResponse[ServerStatusResponse](t, rec)
	if degraded.Status != "degraded" || degraded.DB.Status != "error" || degraded.DB.PingMs != 12 {
		t.Fatalf("expected degraded status, got %+v", degraded)
	}
}

func TestServerLogsRingBufferSlogAndRedaction(t *testing.T) {
	f, logBuf, _, _ := newConsoleFixture(t)
	logger := slog.New(logBuf.NewSlogHandler(nil))

	// Info logs are ignored by the warn/error buffer.
	logger.Info("ignore info")

	p8PEM := generateTestP8PEM(t, elliptic.P256())
	logger.Warn("db slow user:supersecret@tcp(127.0.0.1:3306)/gian_im",
		"authorization", "Bearer top-secret-jwt",
		"token", "tok_123456",
		"safe", "ok",
	)
	logger.Error("apns failure "+p8PEM, "password", "my-secret-pass", "code", 500)

	rec := f.request(t, "GET", "/v1/web/admin/server/logs", nil)
	requireStatus(t, rec, http.StatusOK)
	raw := rec.Body.String()
	for _, secret := range []string{"supersecret", "top-secret-jwt", "tok_123456", "my-secret-pass", "BEGIN PRIVATE KEY"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("secret %q leaked in server logs: %s", secret, raw)
		}
	}
	resp := decodeResponse[ServerLogsResponse](t, rec)
	if len(resp.Entries) != 2 {
		t.Fatalf("entries=%d want=2: %+v", len(resp.Entries), resp.Entries)
	}
	// Newest first.
	if resp.Entries[0].Level != "error" || resp.Entries[1].Level != "warn" {
		t.Fatalf("expected newest-first [error, warn], got %+v", resp.Entries)
	}

	// Level filtering.
	warnResp := decodeResponse[ServerLogsResponse](t, f.request(t, "GET", "/v1/web/admin/server/logs?level=warn", nil))
	if len(warnResp.Entries) != 1 || warnResp.Entries[0].Level != "warn" {
		t.Fatalf("warn filter=%+v", warnResp.Entries)
	}
	requireStatus(t, f.request(t, "GET", "/v1/web/admin/server/logs?level=debug", nil), http.StatusBadRequest)
	requireStatus(t, f.request(t, "GET", "/v1/web/admin/server/logs?limit=abc", nil), http.StatusBadRequest)

	// Ring eviction (capacity = 10) and limit clamping.
	for i := 0; i < 15; i++ {
		logger.Warn(fmt.Sprintf("msg-%d", i))
	}
	allResp := decodeResponse[ServerLogsResponse](t, f.request(t, "GET", "/v1/web/admin/server/logs?limit=999", nil))
	if len(allResp.Entries) != 10 || allResp.Entries[0].Message != "msg-14" {
		t.Fatalf("ring buffer eviction failed: len=%d first=%+v", len(allResp.Entries), allResp.Entries[0])
	}
	clamped := decodeResponse[ServerLogsResponse](t, f.request(t, "GET", "/v1/web/admin/server/logs?limit=0", nil))
	if len(clamped.Entries) != 1 {
		t.Fatalf("limit=0 should clamp to 1, got %d", len(clamped.Entries))
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestAPNsConfigEncryptionTOTPAndTestEndpoint(t *testing.T) {
	f, _, _, _ := newConsoleFixture(t)

	// Initial unconfigured GET.
	initial := decodeResponse[APNsConfigResponse](t, f.request(t, "GET", "/v1/web/admin/push/apns", nil))
	if initial.Configured || initial.HasP8Key || initial.Stats24h.Sent != 0 || initial.Stats24h.Failed != 0 {
		t.Fatalf("unexpected initial APNs config: %+v", initial)
	}

	// Test before config returns ok=false and writes audit log.
	unconfTest := decodeResponse[TestAPNsResponse](t, f.request(t, "POST", "/v1/web/admin/push/apns/test", []byte{}))
	if unconfTest.OK {
		t.Fatalf("expected ok=false when unconfigured: %+v", unconfTest)
	}

	p256PEM := generateTestP8PEM(t, elliptic.P256())
	p384PEM := generateTestP8PEM(t, elliptic.P384())

	// Reject bad TOTP (403) and never leak p8_key or totp_code in audit.
	requireStatus(t, f.request(t, "PUT", "/v1/web/admin/push/apns", UpdateAPNsRequest{
		TeamID: "TEAM123456", KeyID: "KEY1234567", Topic: "com.gian.im", Environment: "sandbox", P8Key: &p256PEM, TOTPCode: "000000",
	}), http.StatusForbidden)
	auditJSON, _ := json.Marshal(f.backend.Audit["company-a"])
	if strings.Contains(string(auditJSON), "BEGIN PRIVATE KEY") || strings.Contains(string(auditJSON), "000000") {
		t.Fatalf("secret leaked into audit: %s", auditJSON)
	}

	// Reject non-P256 key and missing initial key.
	requireStatus(t, f.request(t, "PUT", "/v1/web/admin/push/apns", UpdateAPNsRequest{
		TeamID: "TEAM123456", KeyID: "KEY1234567", Topic: "com.gian.im", Environment: "sandbox", P8Key: &p384PEM, TOTPCode: "123456",
	}), http.StatusBadRequest)
	requireStatus(t, f.request(t, "PUT", "/v1/web/admin/push/apns", UpdateAPNsRequest{
		TeamID: "TEAM123456", KeyID: "KEY1234567", Topic: "com.gian.im", Environment: "sandbox", TOTPCode: "123456",
	}), http.StatusBadRequest)

	// Valid PUT with P-256 PEM.
	putRec := f.request(t, "PUT", "/v1/web/admin/push/apns", UpdateAPNsRequest{
		TeamID: "TEAM123456", KeyID: "KEY1234567", Topic: "com.gian.im", Environment: "sandbox", P8Key: &p256PEM, TOTPCode: "123456",
	})
	requireStatus(t, putRec, http.StatusOK)
	if strings.Contains(putRec.Body.String(), "PRIVATE KEY") {
		t.Fatalf("plaintext .p8 leaked in PUT response: %s", putRec.Body.String())
	}
	saved := decodeResponse[APNsConfigResponse](t, putRec)
	if !saved.Configured || !saved.HasP8Key || saved.TeamID != "TEAM123456" || saved.Environment != "sandbox" {
		t.Fatalf("unexpected saved APNs: %+v", saved)
	}

	// Verify encrypted at rest.
	storedRaw := f.backend.APNsConfigs["company-a"].P8KeyEnc
	if len(storedRaw) == 0 || bytes.Contains(storedRaw, []byte("PRIVATE KEY")) {
		t.Fatalf("p8 key was not encrypted at rest")
	}

	// Metadata-only PUT preserves existing encrypted .p8 key.
	metaRec := f.request(t, "PUT", "/v1/web/admin/push/apns", UpdateAPNsRequest{
		TeamID: "TEAM123456", KeyID: "KEY1234567", Topic: "com.gian.im.prod", Environment: "production", TOTPCode: "123456",
	})
	requireStatus(t, metaRec, http.StatusOK)
	metaResp := decodeResponse[APNsConfigResponse](t, metaRec)
	if !metaResp.HasP8Key || metaResp.Environment != "production" || metaResp.Topic != "com.gian.im.prod" {
		t.Fatalf("metadata-only update lost p8 key or fields: %+v", metaResp)
	}

	// GET never exposes plaintext .p8.
	getRec := f.request(t, "GET", "/v1/web/admin/push/apns", nil)
	requireStatus(t, getRec, http.StatusOK)
	if strings.Contains(getRec.Body.String(), "PRIVATE KEY") || strings.Contains(getRec.Body.String(), "p8_key_enc") {
		t.Fatalf("p8 leaked in GET response: %s", getRec.Body.String())
	}

	// Test without registered push tokens verifies local P-256 JWT signing.
	testResp := decodeResponse[TestAPNsResponse](t, f.request(t, "POST", "/v1/web/admin/push/apns/test", map[string]any{}))
	if !testResp.OK || !strings.Contains(testResp.Detail, "P-256 signing verified") {
		t.Fatalf("unexpected local APNs test response: %+v", testResp)
	}

	// Test with a registered push token sends APNs HTTP request and updates stats_24h.
	var capturedAuth, capturedTopic, capturedURL string
	f.server.deps.LookupPushToken = func(context.Context, string, string) (string, error) {
		return "deadbeef0123456789", nil
	}
	f.server.deps.APNsHTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			capturedAuth = r.Header.Get("Authorization")
			capturedTopic = r.Header.Get("apns-topic")
			capturedURL = r.URL.String()
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		}),
	}
	devID := "ios-dev-1"
	pushResp := decodeResponse[TestAPNsResponse](t, f.request(t, "POST", "/v1/web/admin/push/apns/test", TestAPNsRequest{DeviceID: &devID}))
	if !pushResp.OK || !strings.HasPrefix(capturedAuth, "bearer ") || capturedTopic != "com.gian.im.prod" || !strings.Contains(capturedURL, "api.push.apple.com/3/device/deadbeef0123456789") {
		t.Fatalf("unexpected APNs push delivery: resp=%+v url=%s topic=%s", pushResp, capturedURL, capturedTopic)
	}
	afterPush := decodeResponse[APNsConfigResponse](t, f.request(t, "GET", "/v1/web/admin/push/apns", nil))
	if afterPush.Stats24h.Sent != 1 || afterPush.Stats24h.Failed != 0 {
		t.Fatalf("expected stats_24h={1,0}, got %+v", afterPush.Stats24h)
	}

	// Test with LookupPushTokens (no device_id -> auto-picks registered iOS token) and Apple 410 pruning.
	prunedToken := ""
	staleHex := strings.Repeat("99", 32)
	f.server.deps.LookupPushToken = nil
	f.server.deps.LookupPushTokens = func(context.Context, string, string) ([]model.DevicePushToken, error) {
		return []model.DevicePushToken{{
			DeviceID: "ios-dev-2", MemberID: "member-1", Platform: "ios", Token: staleHex, Environment: "production", BundleID: "com.gian.im.prod",
		}}, nil
	}
	f.server.deps.PrunePushToken = func(_ context.Context, tok string) error {
		prunedToken = tok
		return nil
	}
	f.server.deps.APNsHTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusGone,
				Body:       io.NopCloser(strings.NewReader(`{"reason":"Unregistered"}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}
	goneResp := decodeResponse[TestAPNsResponse](t, f.request(t, "POST", "/v1/web/admin/push/apns/test", map[string]any{}))
	if goneResp.OK || prunedToken != staleHex {
		t.Fatalf("expected 410 to fail and prune token: resp=%+v pruned=%q", goneResp, prunedToken)
	}
	afterGone := decodeResponse[APNsConfigResponse](t, f.request(t, "GET", "/v1/web/admin/push/apns", nil))
	if afterGone.Stats24h.Sent != 1 || afterGone.Stats24h.Failed != 1 {
		t.Fatalf("expected stats_24h={1,1}, got %+v", afterGone.Stats24h)
	}

	// Device revoke triggers OnDeviceRevoked cleanup hook.
	revokedID := ""
	f.server.deps.OnDeviceRevoked = func(_ context.Context, id string) { revokedID = id }
	requireStatus(t, f.request(t, "POST", "/v1/web/admin/devices/device-1/revoke", []byte{}), http.StatusOK)
	if revokedID != "device-1" {
		t.Fatalf("expected OnDeviceRevoked(device-1), got %q", revokedID)
	}
}

func TestDevicesOnlineStatusAndRename(t *testing.T) {
	f, _, _, _ := newConsoleFixture(t)
	f.backend.IsDeviceConnected = func(id string) bool { return id == "device-1" }

	devices := decodeResponse[DevicesResponse](t, f.request(t, "GET", "/v1/web/admin/members/member-1/devices", nil))
	if len(devices.Devices) != 1 || !devices.Devices[0].Online {
		t.Fatalf("expected device-1 online=true: %+v", devices.Devices)
	}

	// Validation errors.
	requireStatus(t, f.request(t, "PATCH", "/v1/web/admin/devices/device-1", RenameDeviceRequest{Label: "   "}), http.StatusBadRequest)
	requireStatus(t, f.request(t, "PATCH", "/v1/web/admin/devices/device-1", RenameDeviceRequest{Label: strings.Repeat("a", 81)}), http.StatusBadRequest)
	requireStatus(t, f.request(t, "PATCH", "/v1/web/admin/devices/missing", RenameDeviceRequest{Label: "Studio"}), http.StatusNotFound)

	// Valid rename updates device label, syncs hosted bot label, preserves online, emits audit.
	renamed := decodeResponse[DeviceResponse](t, f.request(t, "PATCH", "/v1/web/admin/devices/device-1", RenameDeviceRequest{Label: "  Mac Studio  "}))
	if renamed.Device.Label != "Mac Studio" || !renamed.Device.Online {
		t.Fatalf("unexpected renamed device: %+v", renamed.Device)
	}
	if len(f.backend.Audit["company-a"]) != 2 || f.backend.Audit["company-a"][0].Action != "device.renamed" || f.backend.Audit["company-a"][0].Result != "failure" || f.backend.Audit["company-a"][1].Action != "device.renamed" || f.backend.Audit["company-a"][1].Result != "success" {
		t.Fatalf("expected failure + success device.renamed audit: %+v", f.backend.Audit["company-a"])
	}
}

func TestBotsDMVisibilityConversationCountAndExternalFlagSeparation(t *testing.T) {
	f, _, _, _ := newConsoleFixture(t)
	// Add bot-1 into 2 conversations.
	chName := "ops"
	botMember := f.backend.Bots["company-a"][0].Member
	f.backend.Channels["company-a"] = append(f.backend.Channels["company-a"],
		ConversationSummary{ID: "ch-2", Kind: "channel", Name: &chName, Members: []Member{botMember}},
		ConversationSummary{ID: "dm-1", Kind: "dm", Members: []Member{botMember}},
	)

	bots := decodeResponse[BotsResponse](t, f.request(t, "GET", "/v1/web/admin/bots", nil))
	if len(bots.Bots) != 1 || bots.Bots[0].DMVisibility != "private" || bots.Bots[0].ConversationCount != 2 {
		t.Fatalf("unexpected bot list: %+v", bots.Bots)
	}

	// Toggle external channels first.
	ext := decodeResponse[BotResponse](t, f.request(t, "PATCH", "/v1/web/admin/bots/bot-1/external-channels", ExternalChannelsRequest{Allowed: true}))
	if !ext.Bot.ExternalChannelsAllowed || !ext.Bot.ExternalChannelsPending || ext.Bot.DMVisibility != "private" {
		t.Fatalf("external channels affected dm_visibility: %+v", ext.Bot)
	}

	// Update dm_visibility -> public, keeping external_channels flags untouched.
	requireStatus(t, f.request(t, "PATCH", "/v1/web/admin/bots/bot-1/dm-visibility", DMVisibilityRequest{DMVisibility: "invalid"}), http.StatusBadRequest)
	requireStatus(t, f.request(t, "PATCH", "/v1/web/admin/bots/missing/dm-visibility", DMVisibilityRequest{DMVisibility: "public"}), http.StatusNotFound)

	vis := decodeResponse[BotResponse](t, f.request(t, "PATCH", "/v1/web/admin/bots/bot-1/dm-visibility", DMVisibilityRequest{DMVisibility: "public"}))
	if vis.Bot.DMVisibility != "public" || !vis.Bot.ExternalChannelsAllowed || !vis.Bot.ExternalChannelsPending || vis.Bot.ConversationCount != 2 {
		t.Fatalf("unexpected dm_visibility update: %+v", vis.Bot)
	}
	foundAudit := false
	for _, ev := range f.backend.Audit["company-a"] {
		if ev.Action == "bot.dm_visibility_updated" && ev.Result == "success" {
			foundAudit = true
		}
	}
	if !foundAudit {
		t.Fatalf("missing bot.dm_visibility_updated audit log: %+v", f.backend.Audit["company-a"])
	}
}

func TestConversationsOverviewHeuristicAndOverrides(t *testing.T) {
	f, _, _, _ := newConsoleFixture(t)
	testChName := "Test-Smoke"
	tmpChName := "tmp_scratch"
	sandboxName := "Sandbox Room"
	f.backend.Channels["company-a"] = append(f.backend.Channels["company-a"],
		ConversationSummary{ID: "ch-test", Kind: "channel", Name: &testChName, MessageCount: 5, AttachmentBytes: 1200, Members: []Member{f.backend.Members["company-a"][0].Member}},
		ConversationSummary{ID: "ch-tmp", Kind: "channel", Name: &tmpChName, Members: []Member{}},
		ConversationSummary{ID: "ch-sandbox", Kind: "channel", Name: &sandboxName, Members: []Member{}},
		ConversationSummary{ID: "dm-1", Kind: "dm", MessageCount: 3, Members: []Member{f.backend.Members["company-a"][0].Member, f.backend.Members["company-a"][1].Member}},
	)

	all := decodeResponse[AdminConversationsResponse](t, f.request(t, "GET", "/v1/web/admin/conversations?kind=all", nil))
	if len(all.Conversations) != 5 {
		t.Fatalf("all conversations=%d want=5", len(all.Conversations))
	}
	byID := map[string]ConversationSummary{}
	for _, c := range all.Conversations {
		byID[c.ID] = c
	}
	if byID["channel-1"].IsTest {
		t.Fatal("general channel should not be marked is_test")
	}
	if !byID["ch-test"].IsTest || !byID["ch-tmp"].IsTest || !byID["ch-sandbox"].IsTest {
		t.Fatalf("heuristic is_test failed: %+v %+v %+v", byID["ch-test"], byID["ch-tmp"], byID["ch-sandbox"])
	}
	if byID["dm-1"].Kind != "dm" || byID["dm-1"].MemberCount != 2 || byID["dm-1"].MessageCount != 3 {
		t.Fatalf("unexpected dm summary: %+v", byID["dm-1"])
	}

	dmsOnly := decodeResponse[AdminConversationsResponse](t, f.request(t, "GET", "/v1/web/admin/conversations?kind=dm", nil))
	if len(dmsOnly.Conversations) != 1 || dmsOnly.Conversations[0].ID != "dm-1" {
		t.Fatalf("kind=dm filter failed: %+v", dmsOnly.Conversations)
	}
	chansOnly := decodeResponse[AdminConversationsResponse](t, f.request(t, "GET", "/v1/web/admin/conversations?kind=channel", nil))
	if len(chansOnly.Conversations) != 4 {
		t.Fatalf("kind=channel filter failed: %d", len(chansOnly.Conversations))
	}
	requireStatus(t, f.request(t, "GET", "/v1/web/admin/conversations?kind=invalid", nil), http.StatusBadRequest)

	// Persisted override via PATCH A/channels/{id} ({is_test}).
	falseVal := false
	patched := decodeResponse[ConversationResponse](t, f.request(t, "PATCH", "/v1/web/admin/channels/ch-test", UpdateConversationRequest{IsTest: &falseVal}))
	if patched.Conversation.IsTest {
		t.Fatalf("is_test override false did not stick: %+v", patched.Conversation)
	}
	trueVal := true
	patchedGen := decodeResponse[ConversationResponse](t, f.request(t, "PATCH", "/v1/web/admin/channels/channel-1", UpdateConversationRequest{IsTest: &trueVal}))
	if !patchedGen.Conversation.IsTest {
		t.Fatalf("is_test override true did not stick: %+v", patchedGen.Conversation)
	}

	// Archive and delete work on DM too (using conversation ID as confirm_name).
	archivedDM := decodeResponse[ArchiveChannelResponse](t, f.request(t, "POST", "/v1/web/admin/channels/dm-1/archive", []byte(`{}`)))
	if archivedDM.Conversation.ArchivedAt == nil {
		t.Fatal("failed to archive DM")
	}
	requireStatus(t, f.request(t, "DELETE", "/v1/web/admin/channels/dm-1", DeleteChannelRequest{TOTPCode: "123456", ConfirmName: "dm-1"}), http.StatusOK)
}

func TestStorageBreakdownAndSafeCleanup(t *testing.T) {
	f, _, attRoot, _ := newConsoleFixture(t)

	// Populate files inside attachment_root.
	mustWrite := func(path string, data []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(filepath.Join(attRoot, "att-active"), bytes.Repeat([]byte("a"), 1000))
	mustWrite(filepath.Join(attRoot, "att-archived"), bytes.Repeat([]byte("b"), 400))
	mustWrite(filepath.Join(attRoot, "att-orphan"), bytes.Repeat([]byte("c"), 250))
	mustWrite(filepath.Join(attRoot, "logos", "company.png"), bytes.Repeat([]byte("l"), 500))

	// Create an external file and a symlink inside attRoot pointing to it.
	outsideFile := filepath.Join(t.TempDir(), "do-not-delete.txt")
	mustWrite(outsideFile, []byte("precious"))
	if err := os.Symlink(outsideFile, filepath.Join(attRoot, "att-symlink")); err != nil {
		t.Fatal(err)
	}

	f.backend.AttachmentRefs["company-a"] = map[string]string{
		"att-active":   StorageCategoryActive,
		"att-archived": StorageCategoryArchivedOrDeleted,
	}

	storage := decodeResponse[StorageResponse](t, f.request(t, "GET", "/v1/web/admin/storage", nil))
	if storage.TotalBytes != 1650 {
		t.Fatalf("total_bytes=%d want=1650 (%+v)", storage.TotalBytes, storage)
	}
	cats := map[string]StorageCategory{}
	for _, cat := range storage.Categories {
		cats[cat.ID] = cat
	}
	if cats[StorageCategoryActive].Bytes != 1000 || cats[StorageCategoryActive].Reclaimable {
		t.Fatalf("unexpected active category: %+v", cats[StorageCategoryActive])
	}
	if cats[StorageCategoryArchivedOrDeleted].Bytes != 400 || !cats[StorageCategoryArchivedOrDeleted].Reclaimable {
		t.Fatalf("unexpected archived category: %+v", cats[StorageCategoryArchivedOrDeleted])
	}
	if cats[StorageCategoryOrphanFiles].Bytes != 250 || !cats[StorageCategoryOrphanFiles].Reclaimable {
		t.Fatalf("unexpected orphan category: %+v", cats[StorageCategoryOrphanFiles])
	}

	// Refuse non-reclaimable or unknown categories.
	requireStatus(t, f.request(t, "POST", "/v1/web/admin/storage/cleanup", StorageCleanupRequest{Categories: []string{StorageCategoryActive}}), http.StatusBadRequest)
	requireStatus(t, f.request(t, "POST", "/v1/web/admin/storage/cleanup", StorageCleanupRequest{Categories: []string{"unknown"}}), http.StatusBadRequest)
	requireStatus(t, f.request(t, "POST", "/v1/web/admin/storage/cleanup", StorageCleanupRequest{Categories: []string{}}), http.StatusBadRequest)

	// Reclaim orphan_files and archived_or_deleted.
	cleaned := decodeResponse[StorageCleanupResponse](t, f.request(t, "POST", "/v1/web/admin/storage/cleanup", StorageCleanupRequest{
		Categories: []string{StorageCategoryOrphanFiles, StorageCategoryArchivedOrDeleted},
	}))
	if cleaned.ReclaimedBytes != 650 || cleaned.DeletedFiles != 2 {
		t.Fatalf("unexpected cleanup result: %+v", cleaned)
	}

	// Verify active attachment, logo, and external symlink target remain intact!
	for _, preserved := range []string{
		filepath.Join(attRoot, "att-active"),
		filepath.Join(attRoot, "logos", "company.png"),
		outsideFile,
	} {
		if _, err := os.Stat(preserved); err != nil {
			t.Fatalf("expected preserved file %s to exist: %v", preserved, err)
		}
	}
	for _, removed := range []string{
		filepath.Join(attRoot, "att-orphan"),
		filepath.Join(attRoot, "att-archived"),
	} {
		if _, err := os.Stat(removed); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be deleted", removed)
		}
	}
	after := decodeResponse[StorageResponse](t, f.request(t, "GET", "/v1/web/admin/storage", nil))
	if after.TotalBytes != 1000 {
		t.Fatalf("post-cleanup total_bytes=%d want=1000", after.TotalBytes)
	}
}

func TestBackupsListCreateAndRetentionPruning(t *testing.T) {
	f, _, _, backupDir := newConsoleFixture(t)

	// Initially missing backupDir returns empty list without error.
	empty := decodeResponse[BackupsResponse](t, f.request(t, "GET", "/v1/web/admin/backups", nil))
	if empty.Schedule != DefaultBackupSchedule || empty.RetentionDays != 3 || len(empty.Backups) != 0 {
		t.Fatalf("unexpected initial backups: %+v", empty)
	}

	// Create 4 backups when retention=3 -> oldest gets pruned.
	for i := 0; i < 4; i++ {
		rec := f.request(t, "POST", "/v1/web/admin/backups", []byte{})
		requireStatus(t, rec, http.StatusCreated)
		created := decodeResponse[BackupResponse](t, rec)
		if created.Backup.Status != "completed" || created.Backup.Trigger != "manual" || created.Backup.SizeBytes <= 0 {
			t.Fatalf("unexpected created backup: %+v", created.Backup)
		}
		// Verify file is valid gzipped SQL.
		fh, err := os.Open(filepath.Join(backupDir, created.Backup.Filename))
		if err != nil {
			t.Fatal(err)
		}
		gz, err := gzip.NewReader(fh)
		if err != nil {
			fh.Close()
			t.Fatal(err)
		}
		content, err := io.ReadAll(gz)
		gz.Close()
		fh.Close()
		if err != nil || !strings.Contains(string(content), "Gian-IM") {
			t.Fatalf("unexpected backup content: err=%v content=%q", err, string(content))
		}
		time.Sleep(5 * time.Millisecond)
	}

	listed := decodeResponse[BackupsResponse](t, f.request(t, "GET", "/v1/web/admin/backups", nil))
	if len(listed.Backups) != 3 {
		t.Fatalf("expected retention pruning to keep 3 backups, got %d", len(listed.Backups))
	}
	auditCount := 0
	for _, ev := range f.backend.Audit["company-a"] {
		if ev.Action == "backup.created" && ev.Result == "success" {
			auditCount++
		}
	}
	if auditCount != 4 {
		t.Fatalf("expected 4 backup.created audit entries, got %d", auditCount)
	}
}
