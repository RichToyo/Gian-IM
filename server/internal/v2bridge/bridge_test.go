package v2bridge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/server/internal/auth"
	"github.com/RichToyo/Gian-IM/server/internal/webauth"
)

type sessions struct {
	webauth.Store
	restricted bool
}

func (s *sessions) GetSession(_ context.Context, hash string, _ time.Time, _ bool) (webauth.Session, webauth.Identity, error) {
	if hash != webauth.HashToken("test") {
		return webauth.Session{}, webauth.Identity{}, webauth.ErrSessionExpired
	}
	return webauth.Session{Restricted: s.restricted, CSRFHash: webauth.HashToken("csrf")}, webauth.Identity{MemberID: "human", Company: webauth.Company{ID: "company"}}, nil
}

func TestSessionBridge(t *testing.T) {
	store := new(sessions)
	svc, err := webauth.NewService(store, webauth.Config{TrustedOrigins: []string{"https://example.test"}})
	if err != nil {
		t.Fatal(err)
	}
	web := webauth.NewHandler(svc)
	a := resolver{web: web}
	for _, tc := range []struct {
		method, path, origin, csrf string
		restricted, allowed        bool
	}{
		{"GET", "/v2/conversations", "", "", false, true},
		{"GET", "/v2/conversations", "", "", true, false},
		{"GET", "/v2/ws", "https://other.test", "", false, false},
		{"POST", "/v2/messages/send", "https://example.test", "", false, false},
		{"POST", "/v2/messages/send", "https://example.test", "csrf", false, true},
	} {
		store.restricted = tc.restricted
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.AddCookie(&http.Cookie{Name: webauth.CookieName, Value: "test"})
		r.Header.Set("Origin", tc.origin)
		r.Header.Set("X-CSRF-Token", tc.csrf)
		company, actor, err := a.Authenticate(r)
		if tc.allowed != (err == nil) || tc.allowed && (company != "company" || actor.ID != "human" || actor.Kind != c.Human) {
			t.Fatal(tc, err)
		}
	}
	// Web session attempting X-Gian-As-Bot-Id must be rejected with Forbidden.
	store.restricted = false
	rBot := httptest.NewRequest("GET", "/v2/conversations", nil)
	rBot.AddCookie(&http.Cookie{Name: webauth.CookieName, Value: "test"})
	rBot.Header.Set(c.HeaderAsBotID, "bot_1")
	if _, _, err := a.Authenticate(rBot); err == nil {
		t.Fatal("expected forbidden on web session with X-Gian-As-Bot-Id")
	}
	mux := http.NewServeMux()
	if err := Register(t.Context(), mux, nil, auth.NewVerifier(nil), web, false); err != nil {
		t.Fatal(err)
	}
	for path, status := range map[string]int{"/v2/events": 401, "/v1/events": 404, "/v1/web/events": 404} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != status {
			t.Fatal(path, w.Code)
		}
	}
}
