package api_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/admin"
	"github.com/RichToyo/Gian-IM/server/internal/api"
	"github.com/RichToyo/Gian-IM/server/internal/auth"
	"github.com/RichToyo/Gian-IM/server/internal/store"
	"github.com/RichToyo/Gian-IM/server/internal/ws"
)

func TestDevicePushTokenEndpointsAndRevokeCleanup(t *testing.T) {
	st := store.NewMemoryStore()
	hub := ws.NewHub(st, 30*time.Second)
	verifier := auth.NewVerifier(st)
	adminSvc := admin.NewService(st, hub)
	srv := api.NewServer(st, verifier, hub, api.Options{EnrollRateLimitMax: 100})
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)

	enroll := func(code, label, platform string) (string, string, ed25519.PrivateKey) {
		t.Helper()
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(map[string]any{
			"enrollment_code": code,
			"public_key":      base64.RawURLEncoding.EncodeToString(pub),
			"device_label":    label,
			"platform":        platform,
		})
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/enroll", bytes.NewReader(raw)))
		if rec.Code != http.StatusCreated {
			t.Fatalf("enroll failed: %d %s", rec.Code, rec.Body.String())
		}
		var out struct {
			DeviceID string `json:"device_id"`
			MemberID string `json:"member_id"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.DeviceID, out.MemberID, priv
	}

	signed := func(devID string, priv ed25519.PrivateKey, method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var raw []byte
		if body != nil {
			raw, _ = json.Marshal(body)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if err := auth.SignRequest(req, devID, priv, raw, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	_, code1, _ := adminSvc.CreateNewHumanEnrollmentCode(t.Context(), "toyo", "Toyo", 0, "test")
	dev1, ownerID, priv1 := enroll(code1, "Toyo's iPhone", "ios")
	_, code2, _ := adminSvc.CreateExistingHumanEnrollmentCode(t.Context(), ownerID, 0, "test")
	dev2, _, priv2 := enroll(code2, "Toyo's iPad", "ios")

	// Unauthenticated request rejected.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/devices/push-token", strings.NewReader(`{"token":"`+strings.Repeat("ab", 32)+`"}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated push-token status=%d want=401", rec.Code)
	}

	// Validation checks: too short, non-hex, too long, invalid environment.
	for _, bad := range []map[string]any{
		{"token": "deadbeef"},
		{"token": strings.Repeat("zz", 32)},
		{"token": strings.Repeat("ab", 129)},
		{"token": strings.Repeat("ab", 32), "environment": "staging"},
	} {
		if r := signed(dev1, priv1, http.MethodPost, "/v1/devices/push-token", bad); r.Code != http.StatusBadRequest {
			t.Fatalf("bad payload %+v got status=%d want=400 body=%s", bad, r.Code, r.Body.String())
		}
	}

	// Valid upsert (uppercase normalized to lowercase hex).
	tok1 := strings.Repeat("AB", 32)
	r := signed(dev1, priv1, http.MethodPost, "/v1/devices/push-token", map[string]any{
		"token":       tok1,
		"environment": "sandbox",
		"bundle_id":   "com.gian.ios",
	})
	if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"ok":true`) {
		t.Fatalf("POST push-token failed: %d %s", r.Code, r.Body.String())
	}

	// Upsert updates existing token for same (device_id, environment).
	tok1Updated := strings.Repeat("cd", 32)
	r = signed(dev1, priv1, http.MethodPost, "/v1/devices/push-token", map[string]any{
		"token":       tok1Updated,
		"environment": "sandbox",
		"bundle_id":   "com.gian.ios",
	})
	if r.Code != http.StatusOK {
		t.Fatalf("POST push-token update failed: %d %s", r.Code, r.Body.String())
	}

	// Register a second device token (default environment -> production).
	tok2 := strings.Repeat("ef", 32)
	r = signed(dev2, priv2, http.MethodPost, "/v1/devices/push-token", map[string]any{
		"token":     tok2,
		"bundle_id": "com.gian.ios",
	})
	if r.Code != http.StatusOK {
		t.Fatalf("POST push-token dev2 failed: %d %s", r.Code, r.Body.String())
	}

	toks, err := st.ListActivePushTokensByMember(t.Context(), ownerID)
	if err != nil || len(toks) != 2 {
		t.Fatalf("expected 2 active tokens, got %+v err=%v", toks, err)
	}

	// DELETE /v1/devices/push-token removes only authenticated device's token.
	r = signed(dev1, priv1, http.MethodDelete, "/v1/devices/push-token", nil)
	if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"ok":true`) {
		t.Fatalf("DELETE push-token failed: %d %s", r.Code, r.Body.String())
	}
	toks, err = st.ListActivePushTokensByMember(t.Context(), ownerID)
	if err != nil || len(toks) != 1 || toks[0].DeviceID != dev2 || toks[0].Environment != "production" || toks[0].Token != tok2 {
		t.Fatalf("unexpected tokens after dev1 delete: %+v err=%v", toks, err)
	}

	// Revoking dev2 automatically deletes its push tokens.
	if _, err := st.RevokeDevice(t.Context(), dev2); err != nil {
		t.Fatal(err)
	}
	toks, err = st.ListActivePushTokensByMember(t.Context(), ownerID)
	if err != nil || len(toks) != 0 {
		t.Fatalf("expected 0 active tokens after dev2 revoke, got %+v err=%v", toks, err)
	}
}
