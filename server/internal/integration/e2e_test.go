package integration

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/admin"
	"github.com/RichToyo/Gian-IM/server/internal/adminweb"
	"github.com/RichToyo/Gian-IM/server/internal/api"
	"github.com/RichToyo/Gian-IM/server/internal/auth"
	"github.com/RichToyo/Gian-IM/server/internal/db"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/store"
	"github.com/RichToyo/Gian-IM/server/internal/ws"
	"github.com/gorilla/websocket"
)

func TestE2E_InMemory(t *testing.T) {
	runFullProtocolSuite(t, store.NewMemoryStore())
}

// TestE2E_MySQL8 runs the full end-to-end protocol suite against a real MySQL 8.0
// instance when GIAN_IM_TEST_MYSQL_DSN is set.
func TestE2E_MySQL8(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("GIAN_IM_TEST_MYSQL_DSN"))
	if dsn == "" {
		t.Skip("GIAN_IM_TEST_MYSQL_DSN not set; skipping real MySQL 8.0 integration test")
	}

	ctx := context.Background()
	sqlDB, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("connect MySQL 8.0: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	resetMySQLSchema(t, ctx, sqlDB)
	if err := db.Migrate(ctx, sqlDB); err != nil {
		t.Fatalf("apply 001_init.sql migration: %v", err)
	}
	// Verify Migrate is idempotent.
	if err := db.Migrate(ctx, sqlDB); err != nil {
		t.Fatalf("idempotent re-migrate failed: %v", err)
	}

	runFullProtocolSuite(t, store.NewMySQLStore(sqlDB))
}

func resetMySQLSchema(t *testing.T, ctx context.Context, sqlDB *sql.DB) {
	t.Helper()
	tables := []string{
		"idempotency_keys",
		"events",
		"read_cursors",
		"messages",
		"conversation_members",
		"conversations",
		"trusted_devices",
		"enrollment_codes",
		"members",
		"schema_migrations",
	}
	if _, err := sqlDB.ExecContext(ctx, "SET FOREIGN_KEY_CHECKS = 0"); err != nil {
		t.Fatalf("disable fk checks: %v", err)
	}
	for _, tbl := range tables {
		if _, err := sqlDB.ExecContext(ctx, "DROP TABLE IF EXISTS "+tbl); err != nil {
			t.Fatalf("drop table %s: %v", tbl, err)
		}
	}
	if _, err := sqlDB.ExecContext(ctx, "SET FOREIGN_KEY_CHECKS = 1"); err != nil {
		t.Fatalf("enable fk checks: %v", err)
	}
}

// --- Shared E2E harness ---

type testClient struct {
	t        *testing.T
	baseURL  string
	http     *http.Client
	deviceID string
	memberID string
	pubKey   string
	privKey  ed25519.PrivateKey
}

func (c *testClient) doSigned(method, path string, payload any) (*http.Response, []byte) {
	return c.doSignedWithHeaders(method, path, payload, nil)
}

func (c *testClient) doSignedWithHeaders(method, path string, payload any, extraHeaders map[string]string) (*http.Response, []byte) {
	c.t.Helper()
	var body []byte
	var err error
	if payload != nil {
		body, err = json.Marshal(payload)
		if err != nil {
			c.t.Fatalf("marshal payload: %v", err)
		}
	}
	req, err := http.NewRequest(method, c.baseURL+path, bytes.NewReader(body))
	if err != nil {
		c.t.Fatalf("new request: %v", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	if err := auth.SignRequest(req, c.deviceID, c.privKey, body, time.Now().UTC()); err != nil {
		c.t.Fatalf("sign request: %v", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatalf("http %s %s: %v", method, path, err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, raw
}

func (c *testClient) dialWS(path string) (*websocket.Conn, *http.Response, error) {
	wsURL := "ws" + strings.TrimPrefix(c.baseURL, "http") + path
	req, err := http.NewRequest(http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, nil, err
	}
	if err := auth.SignRequest(req, c.deviceID, c.privKey, nil, time.Now().UTC()); err != nil {
		return nil, nil, err
	}
	hdr := http.Header{}
	for _, k := range []string{auth.HeaderDeviceID, auth.HeaderTimestamp, auth.HeaderNonce, auth.HeaderSignature} {
		hdr.Set(k, req.Header.Get(k))
	}
	return websocket.DefaultDialer.Dial(wsURL, hdr)
}

func decodeErrorCode(t *testing.T, body []byte) model.ErrorCode {
	t.Helper()
	var env model.ErrorEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode error envelope: %v (raw=%s)", err, string(body))
	}
	return env.Error.Code
}

func mustStatus(t *testing.T, resp *http.Response, body []byte, want int) {
	t.Helper()
	if resp.StatusCode != want {
		t.Fatalf("want HTTP %d, got %d; body=%s", want, resp.StatusCode, string(body))
	}
}

func readWSFrame(t *testing.T, conn *websocket.Conn) map[string]any {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("ws read frame: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("unmarshal ws frame: %v (raw=%s)", err, string(data))
	}
	return m
}

func runFullProtocolSuite(t *testing.T, st store.Store) {
	ctx := context.Background()
	hub := ws.NewHub(st, 5*time.Second)
	verifier := auth.NewVerifier(st)
	adminSvc := admin.NewService(st, hub)

	apiSrv := api.NewServer(st, verifier, hub, api.Options{
		EnrollRateLimitMax:    100,
		EnrollRateLimitWindow: 15 * time.Minute,
	})

	adminPass := "integration-admin-secret"
	adminHash, err := adminweb.HashPasswordArgon2id(adminPass)
	if err != nil {
		t.Fatal(err)
	}
	adminWeb, err := adminweb.New(adminSvc, adminweb.Options{
		Enabled:      true,
		PasswordHash: adminHash,
	})
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	apiSrv.RegisterRoutes(mux)
	adminWeb.RegisterRoutes(mux)

	ts := httptest.NewServer(mux)
	defer ts.Close()

	// -------------------------------------------------------------------------
	// 1. Health check & Admin enrollment code creation (both CLI service & /admin HTTP)
	// -------------------------------------------------------------------------
	healthResp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	healthBody, _ := io.ReadAll(healthResp.Body)
	_ = healthResp.Body.Close()
	mustStatus(t, healthResp, healthBody, http.StatusOK)
	var healthDTO map[string]string
	_ = json.Unmarshal(healthBody, &healthDTO)
	if healthDTO["status"] != "ok" || healthDTO["version"] != "0.1.0" || healthDTO["db"] != "ok" {
		t.Fatalf("unexpected /healthz response: %v", healthDTO)
	}

	// Mint Alice's code through /admin HTTP web flow (login + CSRF + form submit)
	jar, _ := cookiejar.New(nil)
	adminHTTP := &http.Client{Jar: jar}
	loginResp, err := adminHTTP.PostForm(ts.URL+"/admin/login", url.Values{"password": {adminPass}})
	if err != nil {
		t.Fatal(err)
	}
	dashHTMLBytes, _ := io.ReadAll(loginResp.Body)
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("/admin login flow failed: %d", loginResp.StatusCode)
	}
	csrfRe := regexp.MustCompile(`name="csrf_token" value="([^"]+)"`)
	csrfMatch := csrfRe.FindStringSubmatch(string(dashHTMLBytes))
	if len(csrfMatch) < 2 {
		t.Fatal("missing CSRF token on /admin dashboard")
	}
	createCodeResp, err := adminHTTP.PostForm(ts.URL+"/admin/enroll/new-human", url.Values{
		"csrf_token":   {csrfMatch[1]},
		"handle":       {"alice"},
		"display_name": {"Alice Chen"},
		"ttl":          {"15m"},
	})
	if err != nil {
		t.Fatal(err)
	}
	createCodeHTML, _ := io.ReadAll(createCodeResp.Body)
	_ = createCodeResp.Body.Close()
	if createCodeResp.StatusCode != http.StatusCreated {
		t.Fatalf("/admin enroll create failed: %d", createCodeResp.StatusCode)
	}
	codeRe := regexp.MustCompile(`id="generated-enrollment-code">([^<]+)<`)
	aliceCodeMatch := codeRe.FindStringSubmatch(string(createCodeHTML))
	if len(aliceCodeMatch) < 2 {
		t.Fatal("generated code missing from /admin HTML")
	}
	aliceCode := aliceCodeMatch[1]

	// Mint Bob & Carol codes through AdminService (CLI path)
	_, bobCode, err := adminSvc.CreateNewHumanEnrollmentCode(ctx, "bob", "Bob Wu", 15*time.Minute, "cli")
	if err != nil {
		t.Fatalf("create bob code: %v", err)
	}
	_, carolCode, err := adminSvc.CreateNewHumanEnrollmentCode(ctx, "carol", "Carol Lin", 15*time.Minute, "cli")
	if err != nil {
		t.Fatalf("create carol code: %v", err)
	}
	// Mint a revoked code and an expired code for negative tests
	revokedCodeObj, revokedPlain, err := adminSvc.CreateNewHumanEnrollmentCode(ctx, "revokeduser", "Revoked", 15*time.Minute, "cli")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adminSvc.RevokeEnrollmentCode(ctx, revokedCodeObj.ID); err != nil {
		t.Fatal(err)
	}
	_, expiredPlain, err := adminSvc.CreateNewHumanEnrollmentCode(ctx, "expireduser", "Expired", time.Second, "cli")
	if err != nil {
		t.Fatal(err)
	}

	// -------------------------------------------------------------------------
	// 2. Device enrollment & negative code rejection
	// -------------------------------------------------------------------------
	enroll := func(code, label string, platform model.DevicePlatform, pubOverride string) (*testClient, *http.Response, []byte) {
		pub, priv, _ := ed25519.GenerateKey(rand.Reader)
		pubB64 := base64.RawURLEncoding.EncodeToString(pub)
		if pubOverride != "" {
			pubB64 = pubOverride
		}
		payload, _ := json.Marshal(map[string]any{
			"enrollment_code": code,
			"public_key":      pubB64,
			"device_label":    label,
			"platform":        platform,
		})
		resp, err := http.Post(ts.URL+"/v1/enroll", "application/json", bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			return nil, resp, raw
		}
		var out struct {
			DeviceID string `json:"device_id"`
			MemberID string `json:"member_id"`
		}
		_ = json.Unmarshal(raw, &out)
		return &testClient{
			t:        t,
			baseURL:  ts.URL,
			http:     &http.Client{Timeout: 10 * time.Second},
			deviceID: out.DeviceID,
			memberID: out.MemberID,
			pubKey:   pubB64,
			privKey:  priv,
		}, resp, raw
	}

	// Lowercase + whitespace normalization must work
	alice, resp, raw := enroll("  "+strings.ToLower(aliceCode)+" ", "Alice Mac mini", model.DevicePlatformMacOS, "")
	mustStatus(t, resp, raw, http.StatusCreated)
	bob, resp, raw := enroll(bobCode, "Bob Laptop", model.DevicePlatformLinux, "")
	mustStatus(t, resp, raw, http.StatusCreated)
	carol, resp, raw := enroll(carolCode, "Carol iPhone", model.DevicePlatformIOS, "")
	mustStatus(t, resp, raw, http.StatusCreated)

	// Reusing Alice's consumed code -> 409 ENROLLMENT_CODE_CONSUMED
	_, resp, raw = enroll(aliceCode, "Dup", model.DevicePlatformMacOS, "")
	mustStatus(t, resp, raw, http.StatusConflict)
	if decodeErrorCode(t, raw) != model.CodeEnrollmentCodeConsumed {
		t.Fatalf("expected ENROLLMENT_CODE_CONSUMED, got %s", raw)
	}

	// Unknown / revoked code -> 401 ENROLLMENT_CODE_INVALID
	_, resp, raw = enroll("GIAN-ZZZZ-ZZZZ-ZZZZ", "Bad", model.DevicePlatformMacOS, "")
	mustStatus(t, resp, raw, http.StatusUnauthorized)
	if decodeErrorCode(t, raw) != model.CodeEnrollmentCodeInvalid {
		t.Fatalf("expected ENROLLMENT_CODE_INVALID, got %s", raw)
	}
	_, resp, raw = enroll(revokedPlain, "Rev", model.DevicePlatformMacOS, "")
	mustStatus(t, resp, raw, http.StatusUnauthorized)
	if decodeErrorCode(t, raw) != model.CodeEnrollmentCodeInvalid {
		t.Fatalf("expected ENROLLMENT_CODE_INVALID for revoked code, got %s", raw)
	}

	// Duplicate public key -> 409 PUBLIC_KEY_ALREADY_REGISTERED
	_, aliceSecondCode, err := adminSvc.CreateExistingHumanEnrollmentCode(ctx, alice.memberID, 15*time.Minute, "cli")
	if err != nil {
		t.Fatal(err)
	}
	_, resp, raw = enroll(aliceSecondCode, "Alice Dup Key", model.DevicePlatformMacOS, alice.pubKey)
	mustStatus(t, resp, raw, http.StatusConflict)
	if decodeErrorCode(t, raw) != model.CodePublicKeyAlreadyRegistered {
		t.Fatalf("expected PUBLIC_KEY_ALREADY_REGISTERED, got %s", raw)
	}

	// Expired code -> 410 ENROLLMENT_CODE_EXPIRED
	time.Sleep(1100 * time.Millisecond)
	_, resp, raw = enroll(expiredPlain, "Expired", model.DevicePlatformMacOS, "")
	mustStatus(t, resp, raw, http.StatusGone)
	if decodeErrorCode(t, raw) != model.CodeEnrollmentCodeExpired {
		t.Fatalf("expected ENROLLMENT_CODE_EXPIRED, got %s", raw)
	}

	// -------------------------------------------------------------------------
	// 3. Auth failure checks & GET /v1/me, GET /v1/members
	// -------------------------------------------------------------------------
	// Missing auth headers
	unauthResp, _ := http.Get(ts.URL + "/v1/me")
	unauthBody, _ := io.ReadAll(unauthResp.Body)
	_ = unauthResp.Body.Close()
	mustStatus(t, unauthResp, unauthBody, http.StatusUnauthorized)
	if decodeErrorCode(t, unauthBody) != model.CodeAuthMissingHeaders {
		t.Fatalf("expected AUTH_MISSING_HEADERS, got %s", unauthBody)
	}

	// Clock skew failure
	skewReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/me", nil)
	_ = auth.SignRequest(skewReq, alice.deviceID, alice.privKey, nil, time.Now().UTC().Add(-120*time.Second))
	skewResp, _ := alice.http.Do(skewReq)
	skewBody, _ := io.ReadAll(skewResp.Body)
	_ = skewResp.Body.Close()
	mustStatus(t, skewResp, skewBody, http.StatusUnauthorized)
	if decodeErrorCode(t, skewBody) != model.CodeAuthTimestampSkew {
		t.Fatalf("expected AUTH_TIMESTAMP_SKEW, got %s", skewBody)
	}

	// Unknown JSON field -> 400 INVALID_ARGUMENT
	resp, raw = alice.doSigned(http.MethodPost, "/v1/bots", map[string]any{"handle": "xbot", "display_name": "X", "bogus": 1})
	mustStatus(t, resp, raw, http.StatusBadRequest)
	if decodeErrorCode(t, raw) != model.CodeInvalidArgument {
		t.Fatalf("expected INVALID_ARGUMENT on unknown field, got %s", raw)
	}

	// GET /v1/me
	resp, raw = alice.doSigned(http.MethodGet, "/v1/me", nil)
	mustStatus(t, resp, raw, http.StatusOK)
	var meResp struct {
		Member     model.Member        `json:"member"`
		Device     model.TrustedDevice `json:"device"`
		HostedBots []model.Member      `json:"hosted_bots"`
		LatestSeq  uint64              `json:"latest_seq"`
	}
	_ = json.Unmarshal(raw, &meResp)
	if meResp.Member.Handle != "alice" || meResp.Device.ID != alice.deviceID || meResp.LatestSeq < 3 {
		t.Fatalf("unexpected /v1/me: %+v", meResp)
	}

	// GET /v1/members
	resp, raw = alice.doSigned(http.MethodGet, "/v1/members?kind=human&status=active", nil)
	mustStatus(t, resp, raw, http.StatusOK)
	var membersResp struct {
		Members []model.Member `json:"members"`
	}
	_ = json.Unmarshal(raw, &membersResp)
	if len(membersResp.Members) != 3 {
		t.Fatalf("expected 3 active humans, got %d", len(membersResp.Members))
	}

	// -------------------------------------------------------------------------
	// 4. Bot onboarding, channels, DMs, mentions, 1-level threads, as_bot_id, read cursors
	// -------------------------------------------------------------------------
	// Alice onboards reviewer-bot with Idempotency-Key (and replays it cleanly)
	botPayload := map[string]any{
		"handle":       "reviewer-bot",
		"display_name": "Code Reviewer",
		"host_label":   "Mac mini",
		"metadata":     map[string]any{"local_bot_id": "bot_1"},
	}
	botIdempHdr := map[string]string{api.HeaderIdempotencyKey: "e2e-onboard-reviewer-bot"}
	resp, raw = alice.doSignedWithHeaders(http.MethodPost, "/v1/bots", botPayload, botIdempHdr)
	mustStatus(t, resp, raw, http.StatusCreated)
	var botResp struct {
		Bot model.Member `json:"bot"`
	}
	_ = json.Unmarshal(raw, &botResp)
	botID := botResp.Bot.ID
	if botResp.Bot.Kind != model.MemberKindBot || *botResp.Bot.HostDeviceID != alice.deviceID {
		t.Fatalf("unexpected bot: %+v", botResp.Bot)
	}

	// Replaying the same Idempotency-Key returns 200 OK + same bot without creating duplicates
	resp, raw = alice.doSignedWithHeaders(http.MethodPost, "/v1/bots", botPayload, botIdempHdr)
	mustStatus(t, resp, raw, http.StatusOK)
	if resp.Header.Get(api.HeaderIdempotentReplay) != "true" {
		t.Fatalf("expected X-Idempotent-Replayed=true on bot replay")
	}
	var botReplay struct {
		Bot model.Member `json:"bot"`
	}
	_ = json.Unmarshal(raw, &botReplay)
	if botReplay.Bot.ID != botID {
		t.Fatalf("bot replay returned different id: %s vs %s", botReplay.Bot.ID, botID)
	}

	// Duplicate bot handle without Idempotency-Key -> 409 HANDLE_ALREADY_TAKEN
	resp, raw = alice.doSigned(http.MethodPost, "/v1/bots", map[string]any{
		"handle":       "reviewer-bot",
		"display_name": "Dup",
	})
	mustStatus(t, resp, raw, http.StatusConflict)
	if decodeErrorCode(t, raw) != model.CodeHandleAlreadyTaken {
		t.Fatalf("expected HANDLE_ALREADY_TAKEN, got %s", raw)
	}

	// Alice creates #engineering with Bob and reviewer-bot (with Idempotency-Key replay check)
	chanPayload := map[string]any{
		"name":       "engineering",
		"topic":      "Release 0.8",
		"member_ids": []string{bob.memberID, botID},
	}
	chanIdempHdr := map[string]string{api.HeaderIdempotencyKey: "e2e-create-engineering"}
	resp, raw = alice.doSignedWithHeaders(http.MethodPost, "/v1/conversations", chanPayload, chanIdempHdr)
	mustStatus(t, resp, raw, http.StatusCreated)
	var convResp struct {
		Conversation model.Conversation `json:"conversation"`
	}
	_ = json.Unmarshal(raw, &convResp)
	chanID := convResp.Conversation.ID

	resp, raw = alice.doSignedWithHeaders(http.MethodPost, "/v1/conversations", chanPayload, chanIdempHdr)
	mustStatus(t, resp, raw, http.StatusOK)
	var convReplay struct {
		Conversation model.Conversation `json:"conversation"`
	}
	_ = json.Unmarshal(raw, &convReplay)
	if convReplay.Conversation.ID != chanID {
		t.Fatalf("channel replay returned different id: %s vs %s", convReplay.Conversation.ID, chanID)
	}

	// Carol is NOT a member -> 403 NOT_CONVERSATION_MEMBER
	resp, raw = carol.doSigned(http.MethodGet, "/v1/conversations/"+chanID, nil)
	mustStatus(t, resp, raw, http.StatusForbidden)
	if decodeErrorCode(t, raw) != model.CodeNotConversationMember {
		t.Fatalf("expected NOT_CONVERSATION_MEMBER, got %s", raw)
	}

	// PATCH /v1/conversations/:id
	resp, raw = alice.doSigned(http.MethodPatch, "/v1/conversations/"+chanID, map[string]any{
		"name":  "release-0-8",
		"topic": "Protocol delivery",
	})
	mustStatus(t, resp, raw, http.StatusOK)

	// POST /v1/conversations/:id/members (add Carol) & DELETE (remove Carol)
	resp, raw = alice.doSigned(http.MethodPost, "/v1/conversations/"+chanID+"/members", map[string]any{
		"member_ids": []string{carol.memberID, bob.memberID},
	})
	mustStatus(t, resp, raw, http.StatusOK)
	var addMemResp struct {
		AddedMemberIDs []string `json:"added_member_ids"`
	}
	_ = json.Unmarshal(raw, &addMemResp)
	if len(addMemResp.AddedMemberIDs) != 1 || addMemResp.AddedMemberIDs[0] != carol.memberID {
		t.Fatalf("expected only carol added, got %v", addMemResp.AddedMemberIDs)
	}

	resp, raw = alice.doSigned(http.MethodDelete, "/v1/conversations/"+chanID+"/members/"+carol.memberID, nil)
	mustStatus(t, resp, raw, http.StatusOK)

	// Verify Carol sees the member_removed event via affected_member_id!
	resp, raw = carol.doSigned(http.MethodGet, "/v1/events?after_seq=0", nil)
	mustStatus(t, resp, raw, http.StatusOK)
	if !strings.Contains(string(raw), `"member_removed"`) {
		t.Fatalf("expected carol to receive member_removed event via affected_member_id; got %s", string(raw))
	}

	// DM creation: Bob opens DM directly with Alice's hosted bot (Alice herself is NOT in this DM!)
	resp, raw = bob.doSigned(http.MethodPost, "/v1/conversations/dm", map[string]any{
		"peer_member_id": botID,
	})
	mustStatus(t, resp, raw, http.StatusCreated)
	var dmResp struct {
		Conversation model.Conversation `json:"conversation"`
		Created      bool               `json:"created"`
	}
	_ = json.Unmarshal(raw, &dmResp)
	dmID := dmResp.Conversation.ID
	if !dmResp.Created {
		t.Fatal("expected created=true on first DM creation")
	}

	// Idempotent second DM call -> 200 OK created:false
	resp, raw = bob.doSigned(http.MethodPost, "/v1/conversations/dm", map[string]any{
		"peer_member_id": botID,
	})
	mustStatus(t, resp, raw, http.StatusOK)
	_ = json.Unmarshal(raw, &dmResp)
	if dmResp.Created {
		t.Fatal("expected created=false on second DM call")
	}

	// Self-DM -> 400 INVALID_ARGUMENT
	resp, raw = bob.doSigned(http.MethodPost, "/v1/conversations/dm", map[string]any{
		"peer_member_id": bob.memberID,
	})
	mustStatus(t, resp, raw, http.StatusBadRequest)
	if decodeErrorCode(t, raw) != model.CodeInvalidArgument {
		t.Fatalf("expected INVALID_ARGUMENT for self-DM, got %s", raw)
	}

	// DM mutation rejected -> 409 DM_MUTATION_NOT_ALLOWED
	resp, raw = bob.doSigned(http.MethodPatch, "/v1/conversations/"+dmID, map[string]any{"name": "nope"})
	mustStatus(t, resp, raw, http.StatusConflict)
	if decodeErrorCode(t, raw) != model.CodeDMMutationNotAllowed {
		t.Fatalf("expected DM_MUTATION_NOT_ALLOWED, got %s", raw)
	}

	// Visibility set V(D): Alice's device hosts reviewer-bot, so Alice's device sees Bob<->bot DM!
	resp, raw = alice.doSigned(http.MethodGet, "/v1/conversations", nil)
	mustStatus(t, resp, raw, http.StatusOK)
	if !strings.Contains(string(raw), dmID) {
		t.Fatalf("expected Alice's host device to see hosted bot's DM %s via V(D)", dmID)
	}

	// Connect Bob and Alice WebSockets BEFORE messaging to verify live delivery + ping/pong!
	bobWS, _, err := bob.dialWS("/v1/ws?after_seq=0")
	if err != nil {
		t.Fatalf("bob ws dial: %v", err)
	}
	defer func() { _ = bobWS.Close() }()

	// Drain hello + initial replay until replay.complete
	hello := readWSFrame(t, bobWS)
	if hello["type"] != "hello" {
		t.Fatalf("expected hello frame first, got %v", hello)
	}
	var bobLastSeq uint64
	for {
		f := readWSFrame(t, bobWS)
		if f["type"] == "replay.complete" {
			bobLastSeq = uint64(f["through_seq"].(float64))
			break
		}
		if seq, ok := f["seq"].(float64); ok {
			bobLastSeq = uint64(seq)
		}
	}

	// Test WS ping -> pong
	if err := bobWS.WriteJSON(map[string]any{"type": "ping", "ts": 1797065678123}); err != nil {
		t.Fatal(err)
	}
	pong := readWSFrame(t, bobWS)
	if pong["type"] != "pong" || int64(pong["ts"].(float64)) != 1797065678123 {
		t.Fatalf("unexpected pong frame: %v", pong)
	}

	// Bob sends top-level message mentioning @reviewer-bot
	resp, raw = bob.doSigned(http.MethodPost, "/v1/conversations/"+chanID+"/messages", map[string]any{
		"client_msg_id": "client-msg-1",
		"body":          "Hey @reviewer-bot please review PR #12.",
		"mentions":      []string{botID, botID}, // server must dedup
	})
	mustStatus(t, resp, raw, http.StatusCreated)
	var sendResp struct {
		Message model.Message `json:"message"`
	}
	_ = json.Unmarshal(raw, &sendResp)
	rootMsg := sendResp.Message
	if len(rootMsg.Mentions) != 1 || rootMsg.Mentions[0] != botID {
		t.Fatalf("expected deduplicated mentions=[%s], got %v", botID, rootMsg.Mentions)
	}

	// Bob's live WS receives message.created immediately
	liveEv := readWSFrame(t, bobWS)
	if liveEv["type"] != "message.created" {
		t.Fatalf("expected live message.created, got %v", liveEv)
	}
	bobLastSeq = uint64(liveEv["seq"].(float64))

	// Idempotent retry -> 200 OK same message ID
	resp, raw = bob.doSigned(http.MethodPost, "/v1/conversations/"+chanID+"/messages", map[string]any{
		"client_msg_id": "client-msg-1",
		"body":          "Hey @reviewer-bot please review PR #12.",
		"mentions":      []string{botID},
	})
	mustStatus(t, resp, raw, http.StatusOK)

	// Conflicting idempotency key -> 409 IDEMPOTENCY_CONFLICT
	resp, raw = bob.doSigned(http.MethodPost, "/v1/conversations/"+chanID+"/messages", map[string]any{
		"client_msg_id": "client-msg-1",
		"body":          "Different body!",
	})
	mustStatus(t, resp, raw, http.StatusConflict)
	if decodeErrorCode(t, raw) != model.CodeIdempotencyConflict {
		t.Fatalf("expected IDEMPOTENCY_CONFLICT, got %s", raw)
	}

	// Oversized message body (> 32,768 bytes) -> 413 PAYLOAD_TOO_LARGE
	resp, raw = bob.doSigned(http.MethodPost, "/v1/conversations/"+chanID+"/messages", map[string]any{
		"client_msg_id": "client-msg-big",
		"body":          strings.Repeat("x", 32769),
	})
	mustStatus(t, resp, raw, http.StatusRequestEntityTooLarge)
	if decodeErrorCode(t, raw) != model.CodePayloadTooLarge {
		t.Fatalf("expected PAYLOAD_TOO_LARGE, got %s", raw)
	}

	// Bob tries to spoof Alice's bot via as_bot_id -> 403 BOT_HOST_MISMATCH
	resp, raw = bob.doSigned(http.MethodPost, "/v1/conversations/"+chanID+"/messages", map[string]any{
		"client_msg_id": "spoof-1",
		"body":          "spoof",
		"as_bot_id":     botID,
	})
	mustStatus(t, resp, raw, http.StatusForbidden)
	if decodeErrorCode(t, raw) != model.CodeBotHostMismatch {
		t.Fatalf("expected BOT_HOST_MISMATCH, got %s", raw)
	}

	// Alice replies in thread AS reviewer-bot (as_bot_id + root_id)
	resp, raw = alice.doSigned(http.MethodPost, "/v1/conversations/"+chanID+"/messages", map[string]any{
		"client_msg_id": "bot-reply-1",
		"body":          "LGTM, 0 regressions.",
		"root_id":       rootMsg.ID,
		"as_bot_id":     botID,
	})
	mustStatus(t, resp, raw, http.StatusCreated)
	_ = json.Unmarshal(raw, &sendResp)
	replyMsg := sendResp.Message
	if replyMsg.SenderMemberID != botID || replyMsg.SenderDeviceID != alice.deviceID || *replyMsg.RootID != rootMsg.ID {
		t.Fatalf("unexpected bot thread reply: %+v", replyMsg)
	}

	// Drain bot reply event on bobWS
	liveReplyEv := readWSFrame(t, bobWS)
	bobLastSeq = uint64(liveReplyEv["seq"].(float64))

	// Nested reply (root_id pointing to replyMsg) -> 400 INVALID_ARGUMENT
	resp, raw = alice.doSigned(http.MethodPost, "/v1/conversations/"+chanID+"/messages", map[string]any{
		"client_msg_id": "nested-1",
		"body":          "nested",
		"root_id":       replyMsg.ID,
	})
	mustStatus(t, resp, raw, http.StatusBadRequest)
	if decodeErrorCode(t, raw) != model.CodeInvalidArgument {
		t.Fatalf("expected INVALID_ARGUMENT on nested reply, got %s", raw)
	}

	// Check GET /v1/conversations/:id/messages (top-level has reply_count=1; thread has replyMsg)
	resp, raw = alice.doSigned(http.MethodGet, "/v1/conversations/"+chanID+"/messages?limit=10", nil)
	mustStatus(t, resp, raw, http.StatusOK)
	var listMsgsResp struct {
		Messages []model.Message `json:"messages"`
		HasMore  bool            `json:"has_more"`
	}
	_ = json.Unmarshal(raw, &listMsgsResp)
	if len(listMsgsResp.Messages) != 1 || listMsgsResp.Messages[0].ReplyCount != 1 || listMsgsResp.Messages[0].LastReplyAt == nil {
		t.Fatalf("expected top-level message with reply_count=1, got %+v", listMsgsResp.Messages)
	}

	resp, raw = alice.doSigned(http.MethodGet, "/v1/conversations/"+chanID+"/messages?root_id="+rootMsg.ID, nil)
	mustStatus(t, resp, raw, http.StatusOK)
	_ = json.Unmarshal(raw, &listMsgsResp)
	if len(listMsgsResp.Messages) != 1 || listMsgsResp.Messages[0].ID != replyMsg.ID {
		t.Fatalf("expected 1 thread reply, got %+v", listMsgsResp.Messages)
	}

	// POST /v1/conversations/:id/read
	resp, raw = alice.doSigned(http.MethodPost, "/v1/conversations/"+chanID+"/read", map[string]any{
		"last_read_message_id": rootMsg.ID,
	})
	mustStatus(t, resp, raw, http.StatusOK)
	readEv := readWSFrame(t, bobWS)
	if readEv["type"] != "read.updated" {
		t.Fatalf("expected read.updated event, got %v", readEv)
	}
	bobLastSeq = uint64(readEv["seq"].(float64))

	// -------------------------------------------------------------------------
	// 5. Disconnect & reconnect /v1/ws?after_seq=... catch-up (zero gaps, zero duplicates)
	// -------------------------------------------------------------------------
	_ = bobWS.Close()

	var offlineMsgIDs []string
	for i := 1; i <= 5; i++ {
		resp, raw = alice.doSigned(http.MethodPost, "/v1/conversations/"+chanID+"/messages", map[string]any{
			"client_msg_id": fmt.Sprintf("offline-%d", i),
			"body":          fmt.Sprintf("Offline message #%d", i),
		})
		mustStatus(t, resp, raw, http.StatusCreated)
		_ = json.Unmarshal(raw, &sendResp)
		offlineMsgIDs = append(offlineMsgIDs, sendResp.Message.ID)
	}

	bobWS2, _, err := bob.dialWS(fmt.Sprintf("/v1/ws?after_seq=%d", bobLastSeq))
	if err != nil {
		t.Fatalf("bob ws reconnect: %v", err)
	}
	defer func() { _ = bobWS2.Close() }()

	if f := readWSFrame(t, bobWS2); f["type"] != "hello" {
		t.Fatalf("expected hello on reconnect, got %v", f)
	}

	seenSeq := map[uint64]bool{}
	var replayedMsgIDs []string
	var prevSeq uint64 = bobLastSeq
	for {
		f := readWSFrame(t, bobWS2)
		if f["type"] == "replay.complete" {
			if f["has_more"].(bool) {
				t.Fatal("expected has_more=false for 5 missed events")
			}
			break
		}
		seq := uint64(f["seq"].(float64))
		if seq <= prevSeq || seenSeq[seq] {
			t.Fatalf("non-monotonic or duplicate seq: prev=%d got=%d", prevSeq, seq)
		}
		seenSeq[seq] = true
		prevSeq = seq
		if f["type"] == "message.created" {
			payload := f["payload"].(map[string]any)
			msg := payload["message"].(map[string]any)
			replayedMsgIDs = append(replayedMsgIDs, msg["id"].(string))
		}
	}
	if len(replayedMsgIDs) != 5 {
		t.Fatalf("expected 5 replayed messages, got %d (%v)", len(replayedMsgIDs), replayedMsgIDs)
	}
	for i := range offlineMsgIDs {
		if replayedMsgIDs[i] != offlineMsgIDs[i] {
			t.Fatalf("replayed msg[%d]: want %s, got %s", i, offlineMsgIDs[i], replayedMsgIDs[i])
		}
	}

	// Offboard reviewer-bot & verify idempotency + rejection of subsequent sends
	resp, raw = alice.doSigned(http.MethodDelete, "/v1/bots/"+botID, nil)
	mustStatus(t, resp, raw, http.StatusOK)
	resp, raw = alice.doSigned(http.MethodDelete, "/v1/bots/"+botID, nil)
	mustStatus(t, resp, raw, http.StatusOK)

	// Acting as offboarded bot -> 403 BOT_OFFBOARDED
	resp, raw = alice.doSigned(http.MethodPost, "/v1/conversations/"+chanID+"/messages", map[string]any{
		"client_msg_id": "offboarded-bot-msg",
		"body":          "should fail",
		"as_bot_id":     botID,
	})
	mustStatus(t, resp, raw, http.StatusForbidden)
	if decodeErrorCode(t, raw) != model.CodeBotOffboarded {
		t.Fatalf("expected BOT_OFFBOARDED, got %s", raw)
	}

	// DM with offboarded bot rejects new sends with 409 MEMBER_OFFBOARDED
	resp, raw = bob.doSigned(http.MethodPost, "/v1/conversations/"+dmID+"/messages", map[string]any{
		"client_msg_id": "dm-offboarded-peer",
		"body":          "hello?",
	})
	mustStatus(t, resp, raw, http.StatusConflict)
	if decodeErrorCode(t, raw) != model.CodeMemberOffboarded {
		t.Fatalf("expected MEMBER_OFFBOARDED in DM with offboarded bot, got %s", raw)
	}

	// -------------------------------------------------------------------------
	// 6. Device revocation immediately rejects live WS & subsequent HTTP/WS
	// -------------------------------------------------------------------------
	if _, err := adminSvc.RevokeDevice(ctx, bob.deviceID); err != nil {
		t.Fatalf("revoke bob device: %v", err)
	}

	// Bob's live WS should receive fatal AUTH_DEVICE_REVOKED error frame and close with 4001.
	var sawFatal bool
	for {
		_ = bobWS2.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, data, err := bobWS2.ReadMessage()
		if err != nil {
			var ce *websocket.CloseError
			if errors.As(err, &ce) && ce.Code == ws.CloseAuthRevoked {
				break
			}
			if sawFatal {
				break
			}
			t.Fatalf("expected WS close 4001 after device revocation, got %v", err)
		}
		var frame map[string]any
		_ = json.Unmarshal(data, &frame)
		if frame["type"] == "error" && frame["code"] == string(model.CodeAuthDeviceRevoked) && frame["fatal"] == true {
			sawFatal = true
		}
	}
	if !sawFatal {
		t.Fatal("did not receive fatal AUTH_DEVICE_REVOKED error frame on live WS")
	}

	// Subsequent HTTP call from revoked device -> 401 AUTH_DEVICE_REVOKED
	resp, raw = bob.doSigned(http.MethodGet, "/v1/me", nil)
	mustStatus(t, resp, raw, http.StatusUnauthorized)
	if decodeErrorCode(t, raw) != model.CodeAuthDeviceRevoked {
		t.Fatalf("expected AUTH_DEVICE_REVOKED on HTTP, got %s", raw)
	}

	// Subsequent WS upgrade from revoked device -> HTTP 401 AUTH_DEVICE_REVOKED
	_, wsResp, wsErr := bob.dialWS("/v1/ws")
	if wsErr == nil || wsResp == nil || wsResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected WS upgrade rejection 401 for revoked device, got err=%v resp=%v", wsErr, wsResp)
	}

	// Human offboarding cascades to devices and active bots
	_, _, err = st.OnboardBot(ctx, store.OnboardBotInput{
		OwnerMemberID: alice.memberID,
		HostDeviceID:  alice.deviceID,
		Handle:        "helper-bot",
		DisplayName:   "Helper",
		HostLabel:     "Mac mini",
	})
	if err != nil {
		t.Fatal(err)
	}
	offRes, err := adminSvc.OffboardMember(ctx, alice.memberID)
	if err != nil {
		t.Fatalf("offboard alice: %v", err)
	}
	if len(offRes.RevokedDeviceIDs) != 1 || len(offRes.OffboardedBots) != 1 {
		t.Fatalf("expected 1 revoked device and 1 offboarded bot, got %+v", offRes)
	}
	resp, raw = alice.doSigned(http.MethodGet, "/v1/me", nil)
	mustStatus(t, resp, raw, http.StatusUnauthorized)
	if decodeErrorCode(t, raw) != model.CodeAuthDeviceRevoked {
		t.Fatalf("expected AUTH_DEVICE_REVOKED after human offboard, got %s", raw)
	}
}

func TestLongOfflineGapCatchUp(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	hub := ws.NewHub(st, 5*time.Second)
	verifier := auth.NewVerifier(st)
	adminSvc := admin.NewService(st, hub)
	apiSrv := api.NewServer(st, verifier, hub, api.Options{EnrollRateLimitMax: 100})

	mux := http.NewServeMux()
	apiSrv.RegisterRoutes(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	enrollClient := func(handle, name string) *testClient {
		_, plain, err := adminSvc.CreateNewHumanEnrollmentCode(ctx, handle, name, 15*time.Minute, "cli")
		if err != nil {
			t.Fatal(err)
		}
		pub, priv, _ := ed25519.GenerateKey(rand.Reader)
		payload, _ := json.Marshal(map[string]any{
			"enrollment_code": plain,
			"public_key":      base64.RawURLEncoding.EncodeToString(pub),
			"device_label":    handle + " host",
			"platform":        "macos",
		})
		resp, err := http.Post(ts.URL+"/v1/enroll", "application/json", bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		mustStatus(t, resp, raw, http.StatusCreated)
		var out struct {
			DeviceID string `json:"device_id"`
			MemberID string `json:"member_id"`
		}
		_ = json.Unmarshal(raw, &out)
		return &testClient{
			t:        t,
			baseURL:  ts.URL,
			http:     &http.Client{Timeout: 10 * time.Second},
			deviceID: out.DeviceID,
			memberID: out.MemberID,
			pubKey:   base64.RawURLEncoding.EncodeToString(pub),
			privKey:  priv,
		}
	}

	alice := enrollClient("alice", "Alice")
	bob := enrollClient("bob", "Bob")

	// Create channel with Alice & Bob
	resp, raw := alice.doSigned(http.MethodPost, "/v1/conversations", map[string]any{
		"name":       "long-offline-gap",
		"member_ids": []string{bob.memberID},
	})
	mustStatus(t, resp, raw, http.StatusCreated)
	var convOut struct {
		Conversation model.Conversation `json:"conversation"`
	}
	_ = json.Unmarshal(raw, &convOut)
	chanID := convOut.Conversation.ID

	baselineSeq, err := st.LatestSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Bob is offline while Alice sends 620 messages (> ws.MaxInlineReplay = 500)
	const offlineCount = 620
	expectedIDs := make([]string, 0, offlineCount+5)
	for i := 1; i <= offlineCount; i++ {
		msg, _, _, err := st.SendMessage(ctx, store.SendMessageInput{
			ConversationID: chanID,
			SenderMemberID: alice.memberID,
			SenderDeviceID: alice.deviceID,
			ClientMsgID:    fmt.Sprintf("gap-msg-%04d", i),
			Body:           fmt.Sprintf("Offline msg %d", i),
		})
		if err != nil {
			t.Fatalf("seed offline msg %d: %v", i, err)
		}
		expectedIDs = append(expectedIDs, msg.ID)
	}

	// Bob reconnects with ?after_seq=baselineSeq -> expects 500 inline events + replay.complete(has_more=true)
	bobWS, _, err := bob.dialWS(fmt.Sprintf("/v1/ws?after_seq=%d", baselineSeq))
	if err != nil {
		t.Fatalf("bob ws dial: %v", err)
	}
	defer func() { _ = bobWS.Close() }()

	if hello := readWSFrame(t, bobWS); hello["type"] != "hello" {
		t.Fatalf("expected hello frame, got %v", hello)
	}

	collectedBySeq := make(map[uint64]string)
	var throughSeq uint64
	var inlineCount int
	for {
		f := readWSFrame(t, bobWS)
		if f["type"] == "replay.complete" {
			if !f["has_more"].(bool) {
				t.Fatalf("expected has_more=true when %d events > MaxInlineReplay(%d)", offlineCount, ws.MaxInlineReplay)
			}
			throughSeq = uint64(f["through_seq"].(float64))
			break
		}
		seq := uint64(f["seq"].(float64))
		if _, dup := collectedBySeq[seq]; dup {
			t.Fatalf("duplicate seq %d during inline replay", seq)
		}
		payload := f["payload"].(map[string]any)
		msg := payload["message"].(map[string]any)
		collectedBySeq[seq] = msg["id"].(string)
		inlineCount++
	}
	if inlineCount != ws.MaxInlineReplay {
		t.Fatalf("expected exactly %d inline replayed events, got %d", ws.MaxInlineReplay, inlineCount)
	}

	// While Bob pages GET /v1/events for the remaining 120 offline events, Alice sends 5 live messages!
	for i := 1; i <= 5; i++ {
		resp, raw = alice.doSigned(http.MethodPost, "/v1/conversations/"+chanID+"/messages", map[string]any{
			"client_msg_id": fmt.Sprintf("live-msg-%d", i),
			"body":          fmt.Sprintf("Live msg %d", i),
		})
		mustStatus(t, resp, raw, http.StatusCreated)
		var out struct {
			Message model.Message `json:"message"`
		}
		_ = json.Unmarshal(raw, &out)
		expectedIDs = append(expectedIDs, out.Message.ID)
	}

	// Bob catches up the remaining gap via HTTP GET /v1/events?after_seq=<throughSeq>&limit=50
	cursor := throughSeq
	for {
		resp, raw = bob.doSigned(http.MethodGet, fmt.Sprintf("/v1/events?after_seq=%d&limit=50", cursor), nil)
		mustStatus(t, resp, raw, http.StatusOK)
		var page struct {
			Events    []model.Event `json:"events"`
			NextSeq   uint64        `json:"next_seq"`
			LatestSeq uint64        `json:"latest_seq"`
			HasMore   bool          `json:"has_more"`
		}
		_ = json.Unmarshal(raw, &page)
		for _, ev := range page.Events {
			if ev.Type == model.EventMessageCreated {
				var p model.MessageCreatedPayload
				_ = json.Unmarshal(ev.Payload, &p)
				collectedBySeq[ev.Seq] = p.Message.ID
			}
		}
		cursor = page.NextSeq
		if !page.HasMore {
			break
		}
	}

	// Drain the 5 live WS frames and confirm deduplication by seq
	for i := 0; i < 5; i++ {
		f := readWSFrame(t, bobWS)
		if f["type"] != "message.created" {
			t.Fatalf("expected live message.created, got %v", f)
		}
		seq := uint64(f["seq"].(float64))
		payload := f["payload"].(map[string]any)
		msg := payload["message"].(map[string]any)
		collectedBySeq[seq] = msg["id"].(string)
	}

	// Verify exact gapless, duplicate-free reconciliation of all 625 messages
	if len(collectedBySeq) != len(expectedIDs) {
		t.Fatalf("expected %d unique reconciled messages, got %d", len(expectedIDs), len(collectedBySeq))
	}
	for i, wantID := range expectedIDs {
		seq := baselineSeq + uint64(i+1)
		if gotID := collectedBySeq[seq]; gotID != wantID {
			t.Fatalf("seq %d: want msg %s, got %s", seq, wantID, gotID)
		}
	}
}
