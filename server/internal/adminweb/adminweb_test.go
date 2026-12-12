package adminweb

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/admin"
	"github.com/RichToyo/Gian-IM/server/internal/store"
	"golang.org/x/crypto/bcrypt"
)

func TestStartupRefusesInvalidPasswordHash(t *testing.T) {
	svc := admin.NewService(store.NewMemoryStore(), nil)
	if _, err := New(svc, Options{Enabled: true, PasswordHash: ""}); err == nil {
		t.Fatal("expected error for empty password hash when enabled")
	}
	if _, err := New(svc, Options{Enabled: true, PasswordHash: "plaintext"}); err == nil {
		t.Fatal("expected error for malformed password hash")
	}
	if _, err := New(svc, Options{Enabled: false, PasswordHash: ""}); err != nil {
		t.Fatalf("disabled adminweb should not require hash: %v", err)
	}
}

func TestDisabledReturns404(t *testing.T) {
	svc := admin.NewService(store.NewMemoryStore(), nil)
	h, err := New(svc, Options{Enabled: false})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	for _, path := range []string{"/admin", "/admin/", "/admin/login"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s when disabled: want 404, got %d", path, rec.Code)
		}
	}
}

func TestPasswordHashSupportArgon2idAndBcrypt(t *testing.T) {
	argonHash, err := HashPasswordArgon2id("super-secret-123")
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidatePasswordHash(argonHash); err != nil {
		t.Fatalf("argon2id validation failed: %v", err)
	}
	if !VerifyPassword(argonHash, "super-secret-123") || VerifyPassword(argonHash, "wrong") {
		t.Fatal("argon2id verification failed")
	}

	bcryptHash, err := bcrypt.GenerateFromPassword([]byte("bcrypt-secret-456"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidatePasswordHash(string(bcryptHash)); err != nil {
		t.Fatalf("bcrypt validation failed: %v", err)
	}
	if !VerifyPassword(string(bcryptHash), "bcrypt-secret-456") || VerifyPassword(string(bcryptHash), "wrong") {
		t.Fatal("bcrypt verification failed")
	}
}

func TestAdminWebLoginRateLimitCSRFAndEnrollmentFlow(t *testing.T) {
	st := store.NewMemoryStore()
	svc := admin.NewService(st, nil)
	hash, err := HashPasswordArgon2id("admin-pass-2026")
	if err != nil {
		t.Fatal(err)
	}
	h, err := New(svc, Options{
		Enabled:          true,
		PasswordHash:     hash,
		CookieSecure:     true,
		LoginMaxAttempts: 5,
		LoginWindow:      15 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	// 1. Trigger rate limit from 10.0.0.1 with 5 failed login attempts
	for i := 1; i <= 5; i++ {
		form := url.Values{"password": {"wrong"}}
		req := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.RemoteAddr = "10.0.0.1:12345"
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if i < 5 && rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: want 401, got %d", i, rec.Code)
		}
		if i == 5 {
			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("attempt 5: want 429, got %d", rec.Code)
			}
			if rec.Header().Get("Retry-After") == "" {
				t.Fatal("expected Retry-After header on 429")
			}
		}
	}

	// 2. Valid login from 10.0.0.2
	form := url.Values{"password": {"admin-pass-2026"}}
	req := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "10.0.0.2:12345"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("valid login: want 303, got %d", rec.Code)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected 1 session cookie, got %d", len(cookies))
	}
	sessCookie := cookies[0]
	if !sessCookie.HttpOnly || sessCookie.SameSite != http.SameSiteStrictMode || sessCookie.Path != "/admin" || !sessCookie.Secure {
		t.Fatalf("cookie security flags incorrect: %+v", sessCookie)
	}

	// 3. Load dashboard and extract CSRF token
	dashReq := httptest.NewRequest(http.MethodGet, "/admin", nil)
	dashReq.AddCookie(sessCookie)
	dashRec := httptest.NewRecorder()
	mux.ServeHTTP(dashRec, dashReq)
	if dashRec.Code != http.StatusOK {
		t.Fatalf("GET /admin: want 200, got %d", dashRec.Code)
	}
	csrfRe := regexp.MustCompile(`name="csrf_token" value="([^"]+)"`)
	matches := csrfRe.FindStringSubmatch(dashRec.Body.String())
	if len(matches) < 2 {
		t.Fatal("CSRF token not found in dashboard HTML")
	}
	csrf := matches[1]

	// 4. POST without valid CSRF must be rejected with 403
	badForm := url.Values{"handle": {"alice"}, "display_name": {"Alice"}, "csrf_token": {"invalid"}}
	badReq := httptest.NewRequest(http.MethodPost, "/admin/enroll/new-human", strings.NewReader(badForm.Encode()))
	badReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badReq.AddCookie(sessCookie)
	badRec := httptest.NewRecorder()
	mux.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("bad CSRF: want 403, got %d", badRec.Code)
	}

	// 5. POST with valid CSRF generates one-time enrollment code
	goodForm := url.Values{"handle": {"alice"}, "display_name": {"Alice Chen"}, "ttl": {"15m"}, "csrf_token": {csrf}}
	goodReq := httptest.NewRequest(http.MethodPost, "/admin/enroll/new-human", strings.NewReader(goodForm.Encode()))
	goodReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	goodReq.AddCookie(sessCookie)
	goodRec := httptest.NewRecorder()
	mux.ServeHTTP(goodRec, goodReq)
	if goodRec.Code != http.StatusCreated {
		t.Fatalf("create enrollment code: want 201, got %d", goodRec.Code)
	}
	codeRe := regexp.MustCompile(`id="generated-enrollment-code">([^<]+)<`)
	codeMatches := codeRe.FindStringSubmatch(goodRec.Body.String())
	if len(codeMatches) < 2 || !strings.HasPrefix(codeMatches[1], "GIAN-") {
		t.Fatalf("generated enrollment code missing in response: %v", codeMatches)
	}
}
