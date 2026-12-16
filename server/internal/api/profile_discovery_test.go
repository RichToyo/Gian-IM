package api

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/admin"
	"github.com/RichToyo/Gian-IM/server/internal/auth"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/store"
)

func TestProfileSyncAndDiscoverableChannelJoin(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	adminSvc := admin.NewService(st, nil)
	srv := NewServer(st, auth.NewVerifier(st), nil, Options{})
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)
	enroll := func(handle string) (string, ed25519.PrivateKey) {
		_, code, err := adminSvc.CreateNewHumanEnrollmentCode(ctx, handle, handle, 15*time.Minute, "test")
		if err != nil {
			t.Fatal(err)
		}
		pub, priv, _ := ed25519.GenerateKey(rand.Reader)
		body, _ := json.Marshal(map[string]any{"enrollment_code": code, "public_key": base64.RawURLEncoding.EncodeToString(pub), "device_label": handle, "platform": "macos"})
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/enroll", bytes.NewReader(body)))
		if rec.Code != http.StatusCreated {
			t.Fatalf("enroll: %d %s", rec.Code, rec.Body.String())
		}
		var out struct {
			DeviceID string `json:"device_id"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.DeviceID, priv
	}
	signed := func(device string, key ed25519.PrivateKey, method, path string, payload any) *httptest.ResponseRecorder {
		var body []byte
		if payload != nil {
			body, _ = json.Marshal(payload)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		if err := auth.SignRequest(req, device, key, body, time.Now()); err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	alice, aliceKey := enroll("alice-profile")
	bob, bobKey := enroll("bob-profile")

	rec := signed(alice, aliceKey, http.MethodPatch, "/v1/members/me", map[string]any{
		"display_name": "Alice Everywhere", "look_json": map[string]any{"kind": "image", "color": "teal", "dataUrl": "data:image/png;base64,iVBORw0KGgo="},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("update profile: %d %s", rec.Code, rec.Body.String())
	}
	rec = signed(bob, bobKey, http.MethodGet, "/v1/members", nil)
	var directory struct {
		Members []model.Member `json:"members"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &directory)
	found := false
	for _, member := range directory.Members {
		if member.DisplayName == "Alice Everywhere" {
			found = true
		}
	}
	if !found {
		t.Fatal("profile update was not visible to another device")
	}

	rec = signed(alice, aliceKey, http.MethodPost, "/v1/conversations", map[string]any{"name": "public-engineering", "discoverable": true})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create public channel: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Conversation model.Conversation `json:"conversation"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	channelID := created.Conversation.ID
	_ = signed(alice, aliceKey, http.MethodPost, "/v1/conversations", map[string]any{"name": "private-engineering"})

	rec = signed(bob, bobKey, http.MethodGet, "/v1/channels/discoverable?q=engineering", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("browse: %d %s", rec.Code, rec.Body.String())
	}
	var browse struct {
		Channels []model.PublicChannel `json:"channels"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &browse)
	if len(browse.Channels) != 1 || browse.Channels[0].Conversation.ID != channelID || browse.Channels[0].Joined {
		t.Fatalf("unexpected directory: %+v", browse.Channels)
	}
	rec = signed(bob, bobKey, http.MethodPost, "/v1/conversations/"+channelID+"/join", map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("join: %d %s", rec.Code, rec.Body.String())
	}
	rec = signed(bob, bobKey, http.MethodGet, "/v1/conversations/"+channelID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("joined channel not readable: %d %s", rec.Code, rec.Body.String())
	}
}
