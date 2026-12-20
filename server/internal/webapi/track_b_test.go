package webapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/admin"
	"github.com/RichToyo/Gian-IM/server/internal/asks"
	"github.com/RichToyo/Gian-IM/server/internal/auth"
	"github.com/RichToyo/Gian-IM/server/internal/id"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/store"
)

func TestWebMembersListPresenceMetadataAndProfilePatch(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	adminSvc := admin.NewService(st, nil)

	enroll := func(handle string) (string, string) {
		_, code, err := adminSvc.CreateNewHumanEnrollmentCode(ctx, handle, handle, time.Hour, "test")
		if err != nil {
			t.Fatal(err)
		}
		pub := make([]byte, 32)
		_, _ = rand.Read(pub)
		res, err := st.EnrollDevice(ctx, store.EnrollInput{
			CodeHash:    id.HashEnrollmentCode(code),
			PublicKey:   base64.RawURLEncoding.EncodeToString(pub),
			DeviceLabel: handle + "-dev",
			Platform:    model.DevicePlatformMacOS,
		})
		if err != nil {
			t.Fatal(err)
		}
		return res.Device.ID, res.Member.ID
	}

	aliceDev, aliceID := enroll("alice-web")
	_, bobID := enroll("bob-web")
	seenAt := time.Date(2026, 12, 17, 11, 30, 0, 0, time.UTC)
	if err := st.UpdateDeviceLastSeen(ctx, aliceDev, seenAt); err != nil {
		t.Fatal(err)
	}

	bot, _, err := st.OnboardBot(ctx, store.OnboardBotInput{
		OwnerMemberID: aliceID,
		HostDeviceID:  aliceDev,
		Handle:        "web-bot",
		DisplayName:   "Web Bot",
		HostLabel:     "Mac mini",
		Metadata:      json.RawMessage(`{"dm_visibility":"private","look":{"kind":"letter","color":"blue"}}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	connected := map[string]bool{aliceDev: true}
	var published []model.Event
	mux := http.NewServeMux()
	Register(mux, Deps{
		Store: st,
		MemberIDFromContext: func(ctx context.Context) (string, bool) {
			v, ok := ctx.Value(webTestContextKey{}).(string)
			return v, ok
		},
		PublishEvent: func(_ context.Context, ev model.Event) {
			published = append(published, ev)
		},
		IsDeviceConnected: func(deviceID string) bool {
			return connected[deviceID]
		},
	})

	do := func(memberID, method, path string, body any) *httptest.ResponseRecorder {
		var raw []byte
		if body != nil {
			raw, _ = json.Marshal(body)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		if memberID != "" {
			req = req.WithContext(context.WithValue(req.Context(), webTestContextKey{}, memberID))
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Unauthenticated fails with 401.
	if rec := do("", http.MethodGet, "/v1/web/members", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth list members: got %d, want 401", rec.Code)
	}

	// GET /v1/web/members returns metadata, presence, and last_active_at.
	rec := do(aliceID, http.MethodGet, "/v1/web/members", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list members: %d %s", rec.Code, rec.Body.String())
	}
	var resp MembersResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	byID := map[string]Member{}
	for _, m := range resp.Members {
		byID[m.ID] = m
	}
	if byID[aliceID].Presence != "online" || !byID[aliceID].Online {
		t.Fatalf("alice presence=%q online=%v, want online/true", byID[aliceID].Presence, byID[aliceID].Online)
	}
	if byID[aliceID].LastActiveAt == nil || *byID[aliceID].LastActiveAt != seenAt.Format(time.RFC3339Nano) {
		t.Fatalf("alice last_active_at=%v, want %s", byID[aliceID].LastActiveAt, seenAt.Format(time.RFC3339Nano))
	}
	if byID[bobID].Presence != "offline" || byID[bobID].Online {
		t.Fatalf("bob presence=%q online=%v, want offline/false", byID[bobID].Presence, byID[bobID].Online)
	}
	gotBot := byID[bot.ID]
	if gotBot.Presence != "online" || !gotBot.Online {
		t.Fatalf("bot presence=%q online=%v, want online/true", gotBot.Presence, gotBot.Online)
	}
	if gotBot.LastActiveAt == nil || *gotBot.LastActiveAt != seenAt.Format(time.RFC3339Nano) {
		t.Fatalf("bot last_active_at=%v, want %s", gotBot.LastActiveAt, seenAt.Format(time.RFC3339Nano))
	}
	var botMeta map[string]any
	if err := json.Unmarshal(gotBot.Metadata, &botMeta); err != nil {
		t.Fatalf("bot metadata decode: %v (raw=%s)", err, string(gotBot.Metadata))
	}
	if botMeta["dm_visibility"] != "private" || botMeta["look"] == nil {
		t.Fatalf("bot metadata missing expected fields: %v", botMeta)
	}

	// Disconnect Alice's device -> both Alice and her bot go offline.
	connected[aliceDev] = false
	rec = do(aliceID, http.MethodGet, "/v1/web/members?kind=bot", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list bots: %d %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Members) != 1 || resp.Members[0].Presence != "offline" || resp.Members[0].Online {
		t.Fatalf("expected 1 offline bot, got %+v", resp.Members)
	}

	// PATCH /v1/web/members/me updates display_name, avatar_url, look, and emits member.updated.
	rec = do(aliceID, http.MethodPatch, "/v1/web/members/me", map[string]any{
		"display_name": "Alice Web",
		"avatar_url":   "https://example.com/alice.png",
		"look":         map[string]any{"kind": "letter", "color": "coral"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch profile: %d %s", rec.Code, rec.Body.String())
	}
	var profResp MemberResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &profResp); err != nil {
		t.Fatal(err)
	}
	if profResp.Member.DisplayName != "Alice Web" || profResp.Member.AvatarURL == nil || *profResp.Member.AvatarURL != "https://example.com/alice.png" {
		t.Fatalf("unexpected updated member: %+v", profResp.Member)
	}
	var aliceMeta map[string]any
	if err := json.Unmarshal(profResp.Member.Metadata, &aliceMeta); err != nil || aliceMeta["look"] == nil {
		t.Fatalf("expected look in updated metadata, got %s", string(profResp.Member.Metadata))
	}
	if len(published) != 1 || published[0].Type != model.EventMemberUpdated {
		t.Fatalf("expected member.updated event, got %+v", published)
	}

	// Partial PATCH preserving display_name and merging metadata.
	rec = do(aliceID, http.MethodPatch, "/v1/web/members/me", map[string]any{
		"metadata": map[string]any{"theme": "dark"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("partial patch: %d %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &profResp)
	if profResp.Member.DisplayName != "Alice Web" {
		t.Fatalf("display_name should be preserved, got %q", profResp.Member.DisplayName)
	}
	aliceMeta = nil
	_ = json.Unmarshal(profResp.Member.Metadata, &aliceMeta)
	if aliceMeta["theme"] != "dark" || aliceMeta["look"] == nil {
		t.Fatalf("metadata should be merged, got %v", aliceMeta)
	}

	// Empty PATCH is rejected.
	if rec := do(aliceID, http.MethodPatch, "/v1/web/members/me", map[string]any{}); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty patch: got %d, want 400", rec.Code)
	}

	// Updating handle works for valid lowercase ASCII.
	rec = do(aliceID, http.MethodPatch, "/v1/web/members/me", map[string]any{"handle": "alice-new"})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch handle: %d %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &profResp)
	if profResp.Member.Handle != "alice-new" {
		t.Fatalf("expected handle alice-new, got %q", profResp.Member.Handle)
	}

	// Invalid handle is rejected with 400.
	if rec := do(aliceID, http.MethodPatch, "/v1/web/members/me", map[string]any{"handle": "BadHandle!"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid handle: got %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	if rec := do(aliceID, http.MethodPatch, "/v1/web/members/me", map[string]any{"handle": nil}); rec.Code != http.StatusBadRequest {
		t.Fatalf("null handle: got %d, want 400 (%s)", rec.Code, rec.Body.String())
	}

	// Handle collision returns 409 HANDLE_TAKEN.
	rec = do(aliceID, http.MethodPatch, "/v1/web/members/me", map[string]any{"handle": "web-bot"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate handle: got %d, want 409 (%s)", rec.Code, rec.Body.String())
	}
	var errEnv ErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil || errEnv.Error.Code != ErrorHandleTaken {
		t.Fatalf("expected HANDLE_TAKEN error code, got %s", rec.Body.String())
	}
}

func TestAskCancelEndpointAndEvent(t *testing.T) {
	var emitted []asks.Event
	svc := asks.NewService(asks.NewMemoryStore(), func(_ context.Context, ev asks.Event) {
		emitted = append(emitted, ev)
	})
	mux := http.NewServeMux()
	deviceAuth := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			devID := r.Header.Get("X-Test-Device")
			if devID == "" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			p := auth.Principal{Device: model.TrustedDevice{ID: devID, DeviceLabel: "Mac"}, Member: model.Member{ID: "owner"}}
			next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), p)))
		})
	}
	webAuth := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, WithWebMember(r, WebMember{CompanyID: "co", MemberID: "owner"}))
		})
	}
	RegisterAskRoutes(mux, AskRouteDeps{Service: svc, CompanyID: "co", DeviceAuth: deviceAuth, WebAuth: webAuth})

	req := func(devID, method, path string, rawBody []byte) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, bytes.NewReader(rawBody))
		if devID != "" {
			r.Header.Set("X-Test-Device", devID)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		return rec
	}

	publishBody, _ := json.Marshal(PublishAskRequest{
		AskID:          "ask-cancel-1",
		RecipientID:    "owner",
		SourceMemberID: "bot",
		Question:       "Proceed?",
		Options:        []AskOption{{ID: "yes", Label: "Yes"}},
		ExpiresAt:      time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano),
	})
	if rec := req("dev-1", http.MethodPost, "/v1/asks", publishBody); rec.Code != http.StatusCreated {
		t.Fatalf("publish: %d %s", rec.Code, rec.Body.String())
	}
	emitted = nil

	// Wrong device gets 403.
	if rec := req("dev-2", http.MethodPost, "/v1/asks/ask-cancel-1/cancel", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("other device cancel: got %d, want 403", rec.Code)
	}

	// Missing ask gets 404.
	if rec := req("dev-1", http.MethodPost, "/v1/asks/missing/cancel", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("missing ask cancel: got %d, want 404", rec.Code)
	}

	// Invalid body gets 400.
	if rec := req("dev-1", http.MethodPost, "/v1/asks/ask-cancel-1/cancel", []byte(`{"extra":1}`)); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid cancel body: got %d, want 400", rec.Code)
	}

	// Valid cancel with empty body returns 200 cancelled and emits ask.updated.
	rec := req("dev-1", http.MethodPost, "/v1/asks/ask-cancel-1/cancel", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body.String())
	}
	var out AskResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Ask.Status != asks.StatusCancelled {
		t.Fatalf("status=%q, want cancelled", out.Ask.Status)
	}
	if len(emitted) != 1 || emitted[0].Type != "ask.updated" || emitted[0].Ask.Status != asks.StatusCancelled {
		t.Fatalf("expected ask.updated cancelled event, got %+v", emitted)
	}

	// Idempotent retry with "{}" returns 200 without duplicate event.
	rec = req("dev-1", http.MethodPost, "/v1/asks/ask-cancel-1/cancel", []byte(`{}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel retry: %d %s", rec.Code, rec.Body.String())
	}
	if len(emitted) != 1 {
		t.Fatalf("expected no duplicate event on retry, got %d", len(emitted))
	}

	// Answered (awaiting_device) ask cannot be cancelled (409 conflict).
	publishBody2, _ := json.Marshal(PublishAskRequest{
		AskID:          "ask-cancel-2",
		RecipientID:    "owner",
		SourceMemberID: "bot",
		Question:       "Ship?",
		Options:        []AskOption{{ID: "yes", Label: "Yes"}},
		ExpiresAt:      time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano),
	})
	if rec := req("dev-1", http.MethodPost, "/v1/asks", publishBody2); rec.Code != http.StatusCreated {
		t.Fatalf("publish 2: %d %s", rec.Code, rec.Body.String())
	}
	answerBody, _ := json.Marshal(AnswerAskRequest{AnswerID: "ans-1", OptionID: "yes"})
	if rec := req("", http.MethodPost, "/v1/web/asks/ask-cancel-2/answer", answerBody); rec.Code != http.StatusOK {
		t.Fatalf("answer 2: %d %s", rec.Code, rec.Body.String())
	}
	if rec := req("dev-1", http.MethodPost, "/v1/asks/ask-cancel-2/cancel", nil); rec.Code != http.StatusConflict {
		t.Fatalf("cancel awaiting_device: got %d, want 409 (%s)", rec.Code, rec.Body.String())
	}
}
