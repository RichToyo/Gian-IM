package webauth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const testOrigin = "https://im.example.test"

type webFixture struct {
	store   *MemoryStore
	service *Service
	handler *Handler
	mux     *http.ServeMux
	now     *time.Time
}

type account struct {
	identity Identity
	codes    []string
	cookie   *http.Cookie
	csrf     string
}

func newWebFixture(t *testing.T) *webFixture {
	t.Helper()
	store := NewMemoryStore()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	service, err := NewService(store, Config{TrustedOrigins: []string{testOrigin}, Now: func() time.Time { return now }, LoginMaxAttempts: 5, LoginWindow: 15 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	handler := NewHandler(service)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)
	return &webFixture{store: store, service: service, handler: handler, mux: mux, now: &now}
}

func (f *webFixture) request(t *testing.T, method, path string, body any, cookie *http.Cookie, csrf, origin string) *httptest.ResponseRecorder {
	t.Helper()
	var input bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&input).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &input)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	response := httptest.NewRecorder()
	f.mux.ServeHTTP(response, req)
	return response
}

func decodeResponse[T any](t *testing.T, response *httptest.ResponseRecorder) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(response.Body.Bytes(), &value); err != nil {
		t.Fatalf("decode %s: %v", response.Body.String(), err)
	}
	return value
}

func requireStatus(t *testing.T, response *httptest.ResponseRecorder, status int) {
	t.Helper()
	if response.Code != status {
		t.Fatalf("got HTTP %d, want %d: %s", response.Code, status, response.Body.String())
	}
}

func requireError(t *testing.T, response *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	requireStatus(t, response, status)
	value := decodeResponse[struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}](t, response)
	if value.Error.Code != code {
		t.Fatalf("got error %q, want %q", value.Error.Code, code)
	}
}

func setupID(t *testing.T, response *httptest.ResponseRecorder) string {
	t.Helper()
	requireStatus(t, response, http.StatusOK)
	return decodeResponse[struct {
		SetupID string `json:"setup_id"`
	}](t, response).SetupID
}

func (f *webFixture) bootstrapOwner(t *testing.T) account {
	t.Helper()
	f.store.CreateBootstrapToken("init-token", f.now.Add(15*time.Minute))
	id := setupID(t, f.request(t, "POST", "/v1/web/auth/bootstrap/verify-token", map[string]string{"token": "init-token"}, nil, "", testOrigin))
	id = setupID(t, f.request(t, "POST", "/v1/web/auth/bootstrap", map[string]any{"setup_id": id, "company_name": "Acme", "display_name": "Owner", "handle": "owner", "password": "owner password 123"}, nil, "", testOrigin))
	secret := decodeResponse[struct {
		Secret string `json:"secret"`
	}](t, f.request(t, "POST", "/v1/web/auth/totp/setup", map[string]string{"setup_id": id}, nil, "", testOrigin)).Secret
	code, err := TOTPCode(secret, *f.now)
	if err != nil {
		t.Fatal(err)
	}
	response := f.request(t, "POST", "/v1/web/auth/totp/confirm", map[string]string{"setup_id": id, "code": code}, nil, "", testOrigin)
	requireStatus(t, response, http.StatusOK)
	value := decodeResponse[struct {
		RecoveryCodes []string `json:"recovery_codes"`
		Session       struct {
			CSRFToken  string `json:"csrf_token"`
			MustRebind bool   `json:"must_rebind_totp"`
		} `json:"session"`
	}](t, response)
	if len(value.RecoveryCodes) != 10 || value.Session.MustRebind {
		t.Fatalf("bad setup confirmation: %s", response.Body.String())
	}
	cookies := response.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("got %d cookies", len(cookies))
	}
	cookie := cookies[0]
	if cookie.Name != CookieName || !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" {
		t.Fatalf("insecure cookie: %#v", cookie)
	}
	identity, err := f.store.FindIdentity(context.Background(), "Acme", nil)
	if err != nil {
		t.Fatal(err)
	}
	return account{identity: identity, codes: value.RecoveryCodes, cookie: cookie, csrf: value.Session.CSRFToken}
}

func (f *webFixture) login(t *testing.T, company string, identifier *string, password string, totp, recovery *string) *httptest.ResponseRecorder {
	return f.request(t, "POST", "/v1/web/auth/login", map[string]any{"company": company, "identifier": identifier, "password": password, "totp_code": totp, "recovery_code": recovery}, nil, "", testOrigin)
}

func TestBootstrapLoginSessionRefreshLogout(t *testing.T) {
	f := newWebFixture(t)
	config := f.request(t, "GET", "/v1/web/auth/config", nil, nil, "", "")
	requireStatus(t, config, http.StatusOK)
	if !decodeResponse[struct {
		Required bool   `json:"bootstrap_required"`
		Mode     string `json:"mode"`
	}](t, config).Required {
		t.Fatal("bootstrap not required")
	}
	owner := f.bootstrapOwner(t)
	f.store.CreateBootstrapToken("second-token", f.now.Add(time.Minute))
	requireError(t, f.request(t, "POST", "/v1/web/auth/bootstrap/verify-token", map[string]string{"token": "second-token"}, nil, "", testOrigin), http.StatusConflict, "ALREADY_INITIALIZED")

	session := f.request(t, "GET", "/v1/web/session", nil, owner.cookie, "", "")
	requireStatus(t, session, http.StatusOK)
	if got := decodeResponse[struct {
		CSRF string `json:"csrf_token"`
	}](t, session).CSRF; got != owner.csrf {
		t.Fatal("session did not return usable CSRF token")
	}

	*f.now = f.now.Add(2 * time.Minute)
	code, _ := TOTPCode(owner.identity.TOTPSecret, *f.now)
	login := f.login(t, "acme", nil, "owner password 123", &code, nil)
	requireStatus(t, login, http.StatusOK)
	newCookie := login.Result().Cookies()[0]
	oldSession := f.request(t, "GET", "/v1/web/session", nil, newCookie, "", "")
	requireStatus(t, oldSession, http.StatusOK)
	refresh := f.request(t, "POST", "/v1/web/session/refresh", map[string]any{}, newCookie, newCookie.Value, testOrigin)
	requireStatus(t, refresh, http.StatusOK)
	rotated := refresh.Result().Cookies()[0]
	requireError(t, f.request(t, "GET", "/v1/web/session", nil, newCookie, "", ""), http.StatusUnauthorized, "SESSION_REVOKED")
	requireStatus(t, f.request(t, "GET", "/v1/web/session", nil, rotated, "", ""), http.StatusOK)
	requireStatus(t, f.request(t, "POST", "/v1/web/auth/logout", map[string]any{}, rotated, rotated.Value, testOrigin), http.StatusOK)
	requireError(t, f.request(t, "GET", "/v1/web/session", nil, rotated, "", ""), http.StatusUnauthorized, "SESSION_REVOKED")
	notices, _ := f.store.SecurityNotices(context.Background(), owner.identity.ID)
	if len(notices) != 1 || notices[0].Kind != "login" {
		t.Fatalf("login security notice missing: %#v", notices)
	}
}

func TestMultiCompanyUniformErrorsAndRateLimit(t *testing.T) {
	f := newWebFixture(t)
	owner := f.bootstrapOwner(t)
	*f.now = f.now.Add(time.Minute)
	for _, company := range []string{"missing", "Acme"} {
		code := "000000"
		response := f.login(t, company, nil, "wrong password", &code, nil)
		requireError(t, response, http.StatusUnauthorized, "INVALID_CREDENTIALS")
	}
	for i := 0; i < 4; i++ {
		code := "000000"
		requireError(t, f.login(t, "Acme", nil, "wrong password", &code, nil), http.StatusUnauthorized, "INVALID_CREDENTIALS")
	}
	code, _ := TOTPCode(owner.identity.TOTPSecret, *f.now)
	limited := f.login(t, "Acme", nil, "owner password 123", &code, nil)
	requireError(t, limited, http.StatusTooManyRequests, "RATE_LIMITED")
	if limited.Header().Get("Retry-After") == "" {
		t.Fatal("Retry-After missing")
	}
	otherCompany := f.request(t, "POST", "/v1/web/auth/login", map[string]any{"company": "Another", "password": "wrong password", "totp_code": "000000"}, nil, "", testOrigin)
	requireError(t, otherCompany, http.StatusUnauthorized, "INVALID_CREDENTIALS")
	notices, _ := f.store.SecurityNotices(context.Background(), owner.identity.ID)
	found := false
	for _, notice := range notices {
		found = found || notice.Kind == "failed_logins"
	}
	if !found {
		t.Fatalf("failed-login notice missing: %#v", notices)
	}
}

func TestRecoveryLoginForcesRebindAndRevokesSessions(t *testing.T) {
	f := newWebFixture(t)
	owner := f.bootstrapOwner(t)
	*f.now = f.now.Add(2 * time.Minute)
	recovery := owner.codes[0]
	response := f.login(t, "Acme", nil, "owner password 123", nil, &recovery)
	requireStatus(t, response, http.StatusOK)
	value := decodeResponse[struct {
		MustRebind bool   `json:"must_rebind_totp"`
		Restricted string `json:"restricted"`
	}](t, response)
	if !value.MustRebind || value.Restricted != "totp_rebind" {
		t.Fatalf("recovery session not restricted: %s", response.Body.String())
	}
	restricted := response.Result().Cookies()[0]
	requireError(t, f.request(t, "GET", "/v1/web/session", nil, owner.cookie, "", ""), http.StatusUnauthorized, "SESSION_REVOKED")
	requireError(t, f.request(t, "GET", "/v1/web/events", nil, restricted, "", testOrigin), http.StatusForbidden, "TOTP_REBIND_REQUIRED")
	requireStatus(t, f.request(t, "GET", "/v1/web/session", nil, restricted, "", ""), http.StatusOK)
	setup := f.request(t, "POST", "/v1/web/auth/totp/rebind", map[string]string{"password": "owner password 123"}, restricted, restricted.Value, testOrigin)
	requireStatus(t, setup, http.StatusOK)
	secret := decodeResponse[struct {
		Secret string `json:"secret"`
	}](t, setup).Secret
	code, _ := TOTPCode(secret, *f.now)
	confirmed := f.request(t, "POST", "/v1/web/auth/totp/confirm", map[string]string{"code": code}, restricted, restricted.Value, testOrigin)
	requireStatus(t, confirmed, http.StatusOK)
	active := confirmed.Result().Cookies()[0]
	requireError(t, f.request(t, "GET", "/v1/web/session", nil, restricted, "", ""), http.StatusUnauthorized, "SESSION_REVOKED")
	requireStatus(t, f.request(t, "GET", "/v1/web/session", nil, active, "", ""), http.StatusOK)
	*f.now = f.now.Add(time.Minute)
	requireError(t, f.login(t, "Acme", nil, "owner password 123", nil, &recovery), http.StatusUnauthorized, "INVALID_CREDENTIALS")
	notices, _ := f.store.SecurityNotices(context.Background(), owner.identity.ID)
	if len(notices) == 0 || notices[len(notices)-1].Kind != "recovery_login" {
		t.Fatalf("recovery notice missing: %#v", notices)
	}
}

func TestTOTPReplayAndRecoveryRegeneration(t *testing.T) {
	f := newWebFixture(t)
	owner := f.bootstrapOwner(t)
	*f.now = f.now.Add(time.Minute)
	code, _ := TOTPCode(owner.identity.TOTPSecret, *f.now)
	requireStatus(t, f.login(t, "Acme", nil, "owner password 123", &code, nil), http.StatusOK)
	requireError(t, f.login(t, "Acme", nil, "owner password 123", &code, nil), http.StatusUnauthorized, "INVALID_CREDENTIALS")
	*f.now = f.now.Add(time.Minute)
	code, _ = TOTPCode(owner.identity.TOTPSecret, *f.now)
	response := f.request(t, "POST", "/v1/web/auth/recovery/regenerate", map[string]string{"password": "owner password 123", "totp_code": code}, owner.cookie, owner.csrf, testOrigin)
	requireStatus(t, response, http.StatusOK)
	newCodes := decodeResponse[struct {
		Codes []string `json:"recovery_codes"`
	}](t, response).Codes
	if len(newCodes) != 10 || newCodes[0] == owner.codes[0] {
		t.Fatal("recovery codes not regenerated")
	}
}

func TestCSRFOriginAndLocalDevCookie(t *testing.T) {
	f := newWebFixture(t)
	owner := f.bootstrapOwner(t)
	requireError(t, f.request(t, "POST", "/v1/web/auth/logout", map[string]any{}, owner.cookie, owner.csrf, "https://evil.example"), http.StatusForbidden, "FORBIDDEN")
	requireError(t, f.request(t, "POST", "/v1/web/auth/logout", map[string]any{}, owner.cookie, "wrong", testOrigin), http.StatusForbidden, "FORBIDDEN")
	store := NewMemoryStore()
	service, err := NewService(store, Config{TrustedOrigins: []string{"http://localhost:3000"}, LocalDevHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	handler := NewHandler(service)
	recorder := httptest.NewRecorder()
	handler.setSessionCookie(recorder, "token", time.Now().Add(time.Hour))
	if recorder.Result().Cookies()[0].Secure {
		t.Fatal("explicit local development cookie must support HTTP")
	}
}

func TestMemberInviteRegistrationAndLogin(t *testing.T) {
	f := newWebFixture(t)
	owner := f.bootstrapOwner(t)
	f.store.CreateInvite(owner.identity.Company.ID, "INVITE-CODE")
	id := setupID(t, f.request(t, "POST", "/v1/web/auth/register/verify-invite", map[string]string{"invite": "invite-code"}, nil, "", testOrigin))
	id = setupID(t, f.request(t, "POST", "/v1/web/auth/register", map[string]any{"setup_id": id, "display_name": "Member", "handle": "member", "password": "member password 123"}, nil, "", testOrigin))
	secret := decodeResponse[struct {
		Secret string `json:"secret"`
	}](t, f.request(t, "POST", "/v1/web/auth/totp/setup", map[string]string{"setup_id": id}, nil, "", testOrigin)).Secret
	code, _ := TOTPCode(secret, *f.now)
	requireStatus(t, f.request(t, "POST", "/v1/web/auth/totp/confirm", map[string]string{"setup_id": id, "code": code}, nil, "", testOrigin), http.StatusOK)
	identifier := "member"
	*f.now = f.now.Add(time.Minute)
	code, _ = TOTPCode(secret, *f.now)
	requireStatus(t, f.login(t, "Acme", &identifier, "member password 123", &code, nil), http.StatusOK)
	requireError(t, f.request(t, "POST", "/v1/web/auth/register/verify-invite", map[string]string{"invite": "INVITE-CODE"}, nil, "", testOrigin), http.StatusBadRequest, "INVITE_INVALID")
}

func TestEventsUnreadAndWebSocketSecurity(t *testing.T) {
	f := newWebFixture(t)
	owner := f.bootstrapOwner(t)
	conversation := "conv_private"
	f.store.AddEvent(Event{Seq: 2, Type: "message.created", ConversationID: &conversation, Data: json.RawMessage(`{"n":2}`), CreatedAt: *f.now})
	f.store.AddEvent(Event{Seq: 5, Type: "conversation.updated", ConversationID: &conversation, Data: json.RawMessage(`{"n":5}`), CreatedAt: *f.now})
	f.store.SetUnread(owner.identity.MemberID, UnreadSummary{ConversationID: conversation, UnreadCount: 3, MentionCount: 1})
	response := f.request(t, "GET", "/v1/web/events?after_seq=2&limit=1", nil, owner.cookie, "", testOrigin)
	requireStatus(t, response, http.StatusOK)
	events := decodeResponse[struct {
		Events []Event
		Next   uint64 `json:"next_seq"`
		Latest uint64 `json:"latest_seq"`
		More   bool   `json:"has_more"`
	}](t, response)
	if len(events.Events) != 1 || events.Next != 5 || events.Latest != 5 || events.More {
		t.Fatalf("bad event page: %s", response.Body.String())
	}
	auth, err := f.service.Authenticate(context.Background(), owner.cookie.Value, false)
	if err != nil {
		t.Fatal(err)
	}
	unread, err := f.handler.Unread(context.Background(), auth)
	if err != nil || len(unread) != 1 || unread[0].MentionCount != 1 {
		t.Fatalf("bad unread summary: %#v %v", unread, err)
	}

	server := httptest.NewServer(f.mux)
	defer server.Close()
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/web/ws"
	header := http.Header{"Origin": []string{"https://evil.example"}}
	_, badOrigin, err := websocket.DefaultDialer.Dial(wsURL, header)
	if err == nil || badOrigin.StatusCode != http.StatusForbidden {
		t.Fatalf("bad Origin was not rejected: %#v %v", badOrigin, err)
	}
	header = http.Header{"Origin": []string{testOrigin}}
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, header)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = conn.ReadMessage()
	if closeError, ok := err.(*websocket.CloseError); !ok || closeError.Code != 4401 {
		t.Fatalf("got close %#v, want 4401", err)
	}
	_ = conn.Close()
	header.Set("Cookie", owner.cookie.String())
	conn, _, err = websocket.DefaultDialer.Dial(wsURL, header)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
}

func TestSessionExpiry(t *testing.T) {
	f := newWebFixture(t)
	owner := f.bootstrapOwner(t)
	*f.now = f.now.Add(IdleExpiry + time.Second)
	requireError(t, f.request(t, "GET", "/v1/web/session", nil, owner.cookie, "", ""), http.StatusUnauthorized, "SESSION_EXPIRED")
}

func TestOTPAuthURL(t *testing.T) {
	uri := OTPAuthURL("Acme Co", "owner@example.com", "ABC234")
	parsed, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Scheme != "otpauth" || parsed.Query().Get("secret") != "ABC234" || !strings.Contains(parsed.Path, fmt.Sprintf("%s", "Gian IM:Acme Co:owner@example.com")) {
		t.Fatalf("bad URI %s", uri)
	}
}

func TestActiveRebindAndRevokeAll(t *testing.T) {
	f := newWebFixture(t)
	owner := f.bootstrapOwner(t)
	*f.now = f.now.Add(time.Minute)
	oldCode, _ := TOTPCode(owner.identity.TOTPSecret, *f.now)
	rebind := f.request(t, "POST", "/v1/web/auth/totp/rebind", map[string]string{"password": "owner password 123", "totp_code": oldCode}, owner.cookie, owner.csrf, testOrigin)
	requireStatus(t, rebind, http.StatusOK)
	secret := decodeResponse[struct {
		Secret string `json:"secret"`
	}](t, rebind).Secret
	newCode, _ := TOTPCode(secret, *f.now)
	confirmed := f.request(t, "POST", "/v1/web/auth/totp/confirm", map[string]string{"code": newCode}, owner.cookie, owner.csrf, testOrigin)
	requireStatus(t, confirmed, http.StatusOK)
	active := confirmed.Result().Cookies()[0]
	requireError(t, f.request(t, "GET", "/v1/web/session", nil, owner.cookie, "", ""), http.StatusUnauthorized, "SESSION_REVOKED")

	*f.now = f.now.Add(time.Minute)
	code, _ := TOTPCode(secret, *f.now)
	revoked := f.request(t, "POST", "/v1/web/auth/revoke-all", map[string]string{"totp_code": code}, active, active.Value, testOrigin)
	requireStatus(t, revoked, http.StatusOK)
	requireError(t, f.request(t, "GET", "/v1/web/session", nil, active, "", ""), http.StatusUnauthorized, "SESSION_REVOKED")
}
