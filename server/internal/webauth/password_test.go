package webauth

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func TestChangePasswordArgon2idAndBcryptAndSessionRevocation(t *testing.T) {
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	store.CreateBootstrapToken("boot-tok", now.Add(time.Hour))

	svc, err := NewService(store, Config{
		TrustedOrigins: []string{"https://gian-remote.fun"},
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := NewHandler(svc)

	type auditRecord struct {
		companyID, actorID, action, targetType, targetID, result string
		changes                                                  map[string]any
	}
	var audits []auditRecord
	handler.SetAuditLogger(func(_ context.Context, companyID, actorID, action, targetType, targetID, result, _, _ string, changes map[string]any) {
		audits = append(audits, auditRecord{companyID, actorID, action, targetType, targetID, result, changes})
	})

	mux := http.NewServeMux()
	handler.RegisterAuthRoutes(mux)

	postJSON := func(path string, body any, cookie *http.Cookie, origin, csrf string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Bootstrap Owner account with Argon2id password.
	oldPassword := "initial-owner-password-123"
	newPassword := "rotated-owner-password-456"
	setup, err := svc.VerifyBootstrapToken(context.Background(), "boot-tok")
	if err != nil {
		t.Fatal(err)
	}
	hash, err := HashPassword(oldPassword)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := svc.CompleteAccount(context.Background(), setup.ID, AccountInput{
		CompanyName:  "Acme",
		DisplayName:  "Owner",
		Handle:       "owner",
		PasswordHash: hash,
	})
	if err != nil {
		t.Fatal(err)
	}
	secret, _, err := svc.SetupTOTP(context.Background(), setup.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	code, err := TOTPCode(secret, now)
	if err != nil {
		t.Fatal(err)
	}
	_, _, sess1Token, sess1CSRF, err := svc.ConfirmTOTP(context.Background(), setup.ID, nil, code, "127.0.0.1", "Test/1")
	if err != nil {
		t.Fatal(err)
	}

	// Create a second active session for the same owner (advance time 35s for fresh TOTP step).
	now = now.Add(35 * time.Second)
	code2, err := TOTPCode(secret, now)
	if err != nil {
		t.Fatal(err)
	}
	_, sess2Token, _, err := svc.Login(context.Background(), "Acme", nil, oldPassword, &code2, nil, "127.0.0.1", "Test/2")
	if err != nil {
		t.Fatal(err)
	}

	cookie1 := &http.Cookie{Name: CookieName, Value: sess1Token}
	cookie2 := &http.Cookie{Name: CookieName, Value: sess2Token}

	// Guard checks: unauthenticated (401), bad Origin (403), missing CSRF (403).
	if rec := postJSON("/v1/web/auth/password", map[string]string{"current_password": oldPassword, "new_password": newPassword}, nil, "https://gian-remote.fun", sess1CSRF); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status=%d want=401", rec.Code)
	}
	if rec := postJSON("/v1/web/auth/password", map[string]string{"current_password": oldPassword, "new_password": newPassword}, cookie1, "https://evil.example", sess1CSRF); rec.Code != http.StatusForbidden {
		t.Fatalf("bad origin status=%d want=403", rec.Code)
	}
	if rec := postJSON("/v1/web/auth/password", map[string]string{"current_password": oldPassword, "new_password": newPassword}, cookie1, "https://gian-remote.fun", "wrong-csrf"); rec.Code != http.StatusForbidden {
		t.Fatalf("bad csrf status=%d want=403", rec.Code)
	}

	// Wrong current_password -> 401 + failure audit.
	if rec := postJSON("/v1/web/auth/password", map[string]string{"current_password": "wrong-password-12345", "new_password": newPassword}, cookie1, "https://gian-remote.fun", sess1CSRF); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong current_password status=%d want=401 body=%s", rec.Code, rec.Body.String())
	}

	// Weak new_password (< 15 bytes) -> 400.
	if rec := postJSON("/v1/web/auth/password", map[string]string{"current_password": oldPassword, "new_password": "short"}, cookie1, "https://gian-remote.fun", sess1CSRF); rec.Code != http.StatusBadRequest {
		t.Fatalf("weak new_password status=%d want=400 body=%s", rec.Code, rec.Body.String())
	}

	// Valid change password -> 200 {ok: true}.
	rec := postJSON("/v1/web/auth/password", map[string]string{"current_password": oldPassword, "new_password": newPassword}, cookie1, "https://gian-remote.fun", sess1CSRF)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("valid change password status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Current session (cookie1) remains active, while other session (cookie2) is revoked!
	req1 := httptest.NewRequest(http.MethodGet, "/v1/web/session", nil)
	req1.AddCookie(cookie1)
	rec1 := httptest.NewRecorder()
	mux.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("current session should remain active, got %d: %s", rec1.Code, rec1.Body.String())
	}

	req2 := httptest.NewRequest(http.MethodGet, "/v1/web/session", nil)
	req2.AddCookie(cookie2)
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusUnauthorized || !strings.Contains(rec2.Body.String(), "SESSION_REVOKED") {
		t.Fatalf("other session should be revoked, got %d: %s", rec2.Code, rec2.Body.String())
	}

	// Verify audit logs recorded auth.password_changed without leaking passwords.
	if len(audits) != 3 || audits[2].action != "auth.password_changed" || audits[2].result != "success" {
		t.Fatalf("unexpected audits: %+v", audits)
	}
	encodedAudits, _ := json.Marshal(audits)
	if strings.Contains(string(encodedAudits), oldPassword) || strings.Contains(string(encodedAudits), newPassword) {
		t.Fatalf("password leaked into audit log: %s", encodedAudits)
	}

	// Verify login works with newPassword and fails with oldPassword.
	now = now.Add(35 * time.Second)
	code3, _ := TOTPCode(secret, now)
	if _, _, _, err := svc.Login(context.Background(), "Acme", nil, oldPassword, &code3, nil, "127.0.0.1", "Test/3"); err == nil {
		t.Fatal("login succeeded with old password")
	}
	if _, _, _, err := svc.Login(context.Background(), "Acme", nil, newPassword, &code3, nil, "127.0.0.1", "Test/3"); err != nil {
		t.Fatalf("login failed with new password: %v", err)
	}

	// Verify bcrypt stored hash compatibility as well!
	bcryptHash, err := bcrypt.GenerateFromPassword([]byte("legacy-bcrypt-password-789"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	idCopy := store.identities[identity.ID]
	idCopy.PasswordHash = string(bcryptHash)
	store.identities[identity.ID] = idCopy
	store.mu.Unlock()

	recBcrypt := postJSON("/v1/web/auth/password", map[string]string{
		"current_password": "legacy-bcrypt-password-789",
		"new_password":     "brand-new-argon2id-pass-999",
	}, cookie1, "https://gian-remote.fun", sess1CSRF)
	if recBcrypt.Code != http.StatusOK {
		t.Fatalf("bcrypt verification failed on password change: %d %s", recBcrypt.Code, recBcrypt.Body.String())
	}
}
