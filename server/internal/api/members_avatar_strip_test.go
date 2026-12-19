package api

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/admin"
	"github.com/RichToyo/Gian-IM/server/internal/auth"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/store"
)

func TestListMembersStripsOversizedInlineAvatarsByDefault(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	adminSvc := admin.NewService(st, nil)
	srv := NewServer(st, auth.NewVerifier(st), nil, Options{})
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)

	_, code, err := adminSvc.CreateNewHumanEnrollmentCode(ctx, "owner", "Owner", 15*time.Minute, "test")
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	enrollBody, _ := json.Marshal(map[string]any{
		"enrollment_code": code,
		"public_key":      base64.RawURLEncoding.EncodeToString(pub),
		"device_label":    "Host Mac",
		"platform":        "macos",
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/enroll", bytes.NewReader(enrollBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("enroll: %d %s", rec.Code, rec.Body.String())
	}
	var enrolled struct {
		DeviceID string `json:"device_id"`
		MemberID string `json:"member_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &enrolled); err != nil {
		t.Fatal(err)
	}

	signed := func(method, path string, payload any) *httptest.ResponseRecorder {
		var body []byte
		if payload != nil {
			body, _ = json.Marshal(payload)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		if err := auth.SignRequest(req, enrolled.DeviceID, priv, body, time.Now()); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRecorder()
		mux.ServeHTTP(r, req)
		return r
	}

	// 8 bots each carrying a >600 KiB inline PNG dataUrl in metadata.look.dataUrl (~4.9 MB total).
	hugeDataURL := "data:image/png;base64," + strings.Repeat("iVBORw0KGgoA", 52000) // ~624 KB
	if len(hugeDataURL) < 600*1024 {
		t.Fatalf("expected hugeDataURL >= 600KB, got %d", len(hugeDataURL))
	}

	botIDs := make([]string, 0, 8)
	for i := 0; i < 8; i++ {
		metaBytes, err := json.Marshal(map[string]any{
			"local_bot_id":            fmt.Sprintf("local-bot-%d", i),
			"dm_visibility":           "all",
			"allow_external_channels": i%2 == 0,
			"host_machine_id":         "mac-studio-01",
			"look": map[string]any{
				"kind":    "image",
				"color":   "teal",
				"letter":  fmt.Sprintf("%d", i),
				"dataUrl": hugeDataURL,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		bot, _, err := st.OnboardBot(ctx, store.OnboardBotInput{
			OwnerMemberID: enrolled.MemberID,
			HostDeviceID:  enrolled.DeviceID,
			Handle:        fmt.Sprintf("heavy-bot-%d", i),
			DisplayName:   fmt.Sprintf("Heavy Bot %d", i),
			HostLabel:     "Host Mac",
			Metadata:      metaBytes,
		})
		if err != nil {
			t.Fatalf("onboard bot %d: %v", i, err)
		}
		botIDs = append(botIDs, bot.ID)
	}

	// 1. Default GET /v1/members and GET /v1/members?kind=bot must stay < 32 KB.
	for _, path := range []string{"/v1/members", "/v1/members?kind=bot"} {
		r := signed(http.MethodGet, path, nil)
		if r.Code != http.StatusOK {
			t.Fatalf("GET %s: status=%d body=%s", path, r.Code, r.Body.String())
		}
		if r.Body.Len() >= 32*1024 {
			t.Fatalf("GET %s response too large: %d bytes (want < 32768)", path, r.Body.Len())
		}

		var resp struct {
			Members []model.Member `json:"members"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}

		botCount := 0
		for _, m := range resp.Members {
			if m.Kind != model.MemberKindBot {
				continue
			}
			botCount++
			if m.HostDeviceID == nil || *m.HostDeviceID != enrolled.DeviceID {
				t.Fatalf("%s: bot %s lost host_device_id", path, m.Handle)
			}
			if m.HostLabel == nil || *m.HostLabel != "Host Mac" {
				t.Fatalf("%s: bot %s lost host_label", path, m.Handle)
			}
			if !strings.HasPrefix(m.Handle, "heavy-bot-") || !strings.HasPrefix(m.DisplayName, "Heavy Bot ") {
				t.Fatalf("%s: unexpected bot identity %q / %q", path, m.Handle, m.DisplayName)
			}
			var meta map[string]any
			if err := json.Unmarshal(m.Metadata, &meta); err != nil {
				t.Fatalf("%s: bot %s metadata unmarshal failed: %v", path, m.Handle, err)
			}
			if _, ok := meta["local_bot_id"].(string); !ok {
				t.Fatalf("%s: bot %s missing local_bot_id: %+v", path, m.Handle, meta)
			}
			if meta["dm_visibility"] != "all" {
				t.Fatalf("%s: bot %s missing dm_visibility: %+v", path, m.Handle, meta)
			}
			if _, ok := meta["allow_external_channels"].(bool); !ok {
				t.Fatalf("%s: bot %s missing allow_external_channels: %+v", path, m.Handle, meta)
			}
			if meta["host_machine_id"] != "mac-studio-01" {
				t.Fatalf("%s: bot %s missing host_machine_id: %+v", path, m.Handle, meta)
			}
			look, ok := meta["look"].(map[string]any)
			if !ok {
				t.Fatalf("%s: bot %s missing metadata.look: %+v", path, m.Handle, meta)
			}
			if look["color"] != "teal" || look["kind"] != "image" || look["letter"] == "" {
				t.Fatalf("%s: bot %s lost look lightweight fields: %+v", path, m.Handle, look)
			}
			if _, hasDataURL := look["dataUrl"]; hasDataURL {
				t.Fatalf("%s: bot %s still has oversized look.dataUrl", path, m.Handle)
			}
		}
		if botCount != 8 {
			t.Fatalf("GET %s: expected 8 bots, got %d", path, botCount)
		}
	}

	// 2. GET /v1/members?kind=bot&include_avatars=1 returns full inline avatar data.
	rFull := signed(http.MethodGet, "/v1/members?kind=bot&include_avatars=1", nil)
	if rFull.Code != http.StatusOK {
		t.Fatalf("GET include_avatars=1: status=%d", rFull.Code)
	}
	if rFull.Body.Len() < 8*600*1024 {
		t.Fatalf("GET include_avatars=1: expected full avatar payload (>= 4.8 MB), got %d bytes", rFull.Body.Len())
	}

	// 3. GET /v1/members/{id} returns full single member including oversized dataUrl.
	rSingle := signed(http.MethodGet, "/v1/members/"+botIDs[0], nil)
	if rSingle.Code != http.StatusOK {
		t.Fatalf("GET /v1/members/{id}: status=%d body=%s", rSingle.Code, rSingle.Body.String())
	}
	var singleResp struct {
		Member model.Member `json:"member"`
	}
	if err := json.Unmarshal(rSingle.Body.Bytes(), &singleResp); err != nil {
		t.Fatal(err)
	}
	if singleResp.Member.ID != botIDs[0] {
		t.Fatalf("GET /v1/members/{id}: got %s, want %s", singleResp.Member.ID, botIDs[0])
	}
	if !strings.Contains(string(singleResp.Member.Metadata), hugeDataURL[:64]) || len(singleResp.Member.Metadata) < 600*1024 {
		t.Fatalf("GET /v1/members/{id}: expected full avatar dataUrl preserved, metadata len=%d", len(singleResp.Member.Metadata))
	}

	// 4. GET /v1/members/{unknown} returns 404.
	rMissing := signed(http.MethodGet, "/v1/members/mem_does_not_exist", nil)
	if rMissing.Code != http.StatusNotFound {
		t.Fatalf("GET missing member: got %d, want 404", rMissing.Code)
	}

	// 5. GET /v1/me strips oversized hosted_bots avatars by default.
	rMe := signed(http.MethodGet, "/v1/me", nil)
	if rMe.Code != http.StatusOK {
		t.Fatalf("GET /v1/me: status=%d body=%s", rMe.Code, rMe.Body.String())
	}
	if rMe.Body.Len() >= 32*1024 {
		t.Fatalf("GET /v1/me too large: %d bytes (want < 32768)", rMe.Body.Len())
	}
}
