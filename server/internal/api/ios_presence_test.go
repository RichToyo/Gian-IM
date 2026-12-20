package api_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/admin"
	"github.com/RichToyo/Gian-IM/server/internal/api"
	"github.com/RichToyo/Gian-IM/server/internal/auth"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/store"
	"github.com/RichToyo/Gian-IM/server/internal/ws"
)

func TestIOSEnrollmentAndMemberOnlinePresence(t *testing.T) {
	st := store.NewMemoryStore()
	hub := ws.NewHub(st, 30*time.Second)
	verifier := auth.NewVerifier(st)
	adminSvc := admin.NewService(st, hub)
	srv := api.NewServer(st, verifier, hub, api.Options{EnrollRateLimitMax: 100})
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)

	doEnroll := func(code, label, platform string) (string, string, ed25519.PrivateKey) {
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
		req := httptest.NewRequest(http.MethodPost, "/v1/enroll", bytes.NewReader(raw))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("enroll (%s/%s): status=%d body=%s", label, platform, rec.Code, rec.Body.String())
		}
		var out struct {
			DeviceID string              `json:"device_id"`
			MemberID string              `json:"member_id"`
			Device   model.TrustedDevice `json:"device"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if string(out.Device.Platform) != platform || out.Device.DeviceLabel != label {
			t.Fatalf("unexpected device: %+v", out.Device)
		}
		return out.DeviceID, out.MemberID, priv
	}

	doSigned := func(deviceID string, priv ed25519.PrivateKey, method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var raw []byte
		if body != nil {
			raw, _ = json.Marshal(body)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if err := auth.SignRequest(req, deviceID, priv, raw, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Enroll Owner on Mac Host first.
	_, macCode, err := adminSvc.CreateNewHumanEnrollmentCode(t.Context(), "toyo", "Toyo", 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	macDeviceID, ownerID, macPriv := doEnroll(macCode, "Mac Studio", "macos")

	// 2. Enroll iOS device bound to the same Owner without creating a duplicate member.
	_, iosCode, err := adminSvc.CreateExistingHumanEnrollmentCode(t.Context(), ownerID, 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	iosDeviceID, iosOwnerID, iosPriv := doEnroll(iosCode, "Toyo's iPhone Duo", "ios")
	if iosOwnerID != ownerID {
		t.Fatalf("iOS device bound to %s, want single owner %s", iosOwnerID, ownerID)
	}

	// Onboard a bot on the Mac Host.
	botRec := doSigned(macDeviceID, macPriv, http.MethodPost, "/v1/bots", map[string]any{
		"handle":       "pa_bot",
		"display_name": "PA Bot",
	})
	if botRec.Code != http.StatusCreated {
		t.Fatalf("onboard bot: status=%d body=%s", botRec.Code, botRec.Body.String())
	}
	var botResp struct {
		Bot model.Member `json:"bot"`
	}
	_ = json.Unmarshal(botRec.Body.Bytes(), &botResp)
	botID := botResp.Bot.ID

	fetchMembers := func() map[string]model.Member {
		t.Helper()
		rec := doSigned(iosDeviceID, iosPriv, http.MethodGet, "/v1/members", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /v1/members: status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Members []model.Member `json:"members"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		out := make(map[string]model.Member, len(resp.Members))
		for _, m := range resp.Members {
			out[m.ID] = m
		}
		return out
	}

	// Only 1 human member (no duplicate) + 1 bot; both offline initially.
	members := fetchMembers()
	if len(members) != 2 {
		t.Fatalf("expected 2 members (owner + bot), got %d", len(members))
	}
	if members[ownerID].Online || members[botID].Online {
		t.Fatalf("expected both owner and bot offline initially: owner=%v bot=%v", members[ownerID].Online, members[botID].Online)
	}

	// Connect iOS device -> Owner becomes online, Bot stays offline (its host Mac is offline).
	untrackIOS := hub.TrackConnection(iosDeviceID, ownerID, model.DevicePlatformIOS)
	members = fetchMembers()
	if !members[ownerID].Online || members[botID].Online {
		t.Fatalf("with only iOS connected: owner=%v (want true) bot=%v (want false)", members[ownerID].Online, members[botID].Online)
	}

	// Connect Mac Host -> Bot becomes online too.
	untrackMac := hub.TrackConnection(macDeviceID, ownerID, model.DevicePlatformMacOS)
	members = fetchMembers()
	if !members[ownerID].Online || !members[botID].Online {
		t.Fatalf("with Mac+iOS connected: owner=%v bot=%v (want both true)", members[ownerID].Online, members[botID].Online)
	}

	// Single member lookup also reports online=true.
	singleRec := doSigned(iosDeviceID, iosPriv, http.MethodGet, "/v1/members/"+botID, nil)
	if singleRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/members/{id}: %d %s", singleRec.Code, singleRec.Body.String())
	}
	var singleResp struct {
		Member model.Member `json:"member"`
	}
	_ = json.Unmarshal(singleRec.Body.Bytes(), &singleResp)
	if !singleResp.Member.Online {
		t.Fatalf("expected GET /v1/members/{botID} online=true")
	}

	// Disconnect Mac Host -> Bot goes offline, Owner stays online via iOS.
	untrackMac()
	members = fetchMembers()
	if !members[ownerID].Online || members[botID].Online {
		t.Fatalf("after Mac disconnect: owner=%v (want true) bot=%v (want false)", members[ownerID].Online, members[botID].Online)
	}

	// Disconnect iOS -> both offline.
	untrackIOS()
	members = fetchMembers()
	if members[ownerID].Online || members[botID].Online {
		t.Fatalf("after all disconnect: owner=%v bot=%v (want both false)", members[ownerID].Online, members[botID].Online)
	}
}
