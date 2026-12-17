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
	"sort"
	"testing"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/admin"
	"github.com/RichToyo/Gian-IM/server/internal/auth"
	"github.com/RichToyo/Gian-IM/server/internal/id"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/reactions"
	"github.com/RichToyo/Gian-IM/server/internal/store"
	"github.com/RichToyo/Gian-IM/server/internal/ws"
)

type trackBReactionRepo struct {
	messages  map[string]string
	members   map[string]bool
	reactions map[string]map[string]map[string]bool
}

func (r *trackBReactionRepo) MessageConversation(_ context.Context, messageID string) (string, error) {
	convID, ok := r.messages[messageID]
	if !ok {
		return "", reactions.ErrNotFound
	}
	return convID, nil
}

func (r *trackBReactionRepo) IsActiveMember(_ context.Context, conversationID, memberID string) (bool, error) {
	return r.members[conversationID+"|"+memberID], nil
}

func (r *trackBReactionRepo) Set(_ context.Context, messageID, memberID, emoji string, on bool, _ time.Time) error {
	if r.reactions[messageID] == nil {
		r.reactions[messageID] = map[string]map[string]bool{}
	}
	if r.reactions[messageID][emoji] == nil {
		r.reactions[messageID][emoji] = map[string]bool{}
	}
	if on {
		r.reactions[messageID][emoji][memberID] = true
	} else {
		delete(r.reactions[messageID][emoji], memberID)
	}
	return nil
}

func (r *trackBReactionRepo) Aggregate(_ context.Context, messageID, viewerID string) ([]reactions.Aggregate, error) {
	byEmoji := r.reactions[messageID]
	emojis := make([]string, 0, len(byEmoji))
	for emoji, set := range byEmoji {
		if len(set) > 0 {
			emojis = append(emojis, emoji)
		}
	}
	sort.Strings(emojis)
	out := make([]reactions.Aggregate, 0, len(emojis))
	for _, emoji := range emojis {
		ids := make([]string, 0, len(byEmoji[emoji]))
		mine := false
		for memberID := range byEmoji[emoji] {
			ids = append(ids, memberID)
			if memberID == viewerID {
				mine = true
			}
		}
		sort.Strings(ids)
		out = append(out, reactions.Aggregate{
			Emoji:     emoji,
			Count:     len(ids),
			Mine:      mine,
			MemberIDs: ids,
		})
	}
	return out, nil
}

type trackBHarness struct {
	st       *store.MemoryStore
	adminSvc *admin.Service
	hub      *ws.Hub
	srv      *Server
	mux      *http.ServeMux
}

func newTrackBHarness(t *testing.T, rxSvc *reactions.Service) *trackBHarness {
	t.Helper()
	st := store.NewMemoryStore()
	hub := ws.NewHub(st, time.Minute)
	adminSvc := admin.NewService(st, hub)
	srv := NewServer(st, auth.NewVerifier(st), hub, Options{Reactions: rxSvc})
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)
	return &trackBHarness{st: st, adminSvc: adminSvc, hub: hub, srv: srv, mux: mux}
}

func (h *trackBHarness) enrollHuman(t *testing.T, handle string) (deviceID, memberID string, priv ed25519.PrivateKey) {
	t.Helper()
	_, code, err := h.adminSvc.CreateNewHumanEnrollmentCode(context.Background(), handle, handle, time.Hour, "test")
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{
		"enrollment_code": code,
		"public_key":      base64.RawURLEncoding.EncodeToString(pub),
		"device_label":    handle + "-mac",
		"platform":        "macos",
	})
	rec := httptest.NewRecorder()
	h.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/enroll", bytes.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("enroll %s: %d %s", handle, rec.Code, rec.Body.String())
	}
	var out struct {
		DeviceID string `json:"device_id"`
		MemberID string `json:"member_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.DeviceID, out.MemberID, priv
}

func (h *trackBHarness) signed(t *testing.T, deviceID string, priv ed25519.PrivateKey, method, path string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	var body []byte
	if payload != nil {
		body, _ = json.Marshal(payload)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if err := auth.SignRequest(req, deviceID, priv, body, time.Now()); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.mux.ServeHTTP(rec, req)
	return rec
}

func TestPatchBotProfileOwnershipMetadataMergeAndEvent(t *testing.T) {
	h := newTrackBHarness(t, nil)
	aliceDev, aliceID, aliceKey := h.enrollHuman(t, "alice-b1")
	bobDev, bobID, bobKey := h.enrollHuman(t, "bob-b1")

	rec := h.signed(t, aliceDev, aliceKey, http.MethodPost, "/v1/bots", map[string]any{
		"handle":       "pa-helper",
		"display_name": "PA Helper",
		"host_label":   "Mac mini",
		"metadata": map[string]any{
			"dm_visibility":       "private",
			"allowed_machine_ids": []string{"m1"},
			"host_machine_id":     "m1",
		},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("onboard bot: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Bot model.Member `json:"bot"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	botID := created.Bot.ID

	wakeCh, unsub := h.hub.SubscribeWake(bobDev, bobID)
	defer unsub()

	// Empty patch is rejected.
	if rec := h.signed(t, aliceDev, aliceKey, http.MethodPatch, "/v1/bots/"+botID, map[string]any{}); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty patch: got %d, want 400", rec.Code)
	}

	// Non-owning device is rejected with 403.
	if rec := h.signed(t, bobDev, bobKey, http.MethodPatch, "/v1/bots/"+botID, map[string]any{"display_name": "Hijack"}); rec.Code != http.StatusForbidden {
		t.Fatalf("other device patch: got %d, want 403 (%s)", rec.Code, rec.Body.String())
	}

	// Human target and missing target return 404.
	if rec := h.signed(t, aliceDev, aliceKey, http.MethodPatch, "/v1/bots/"+aliceID, map[string]any{"display_name": "Human"}); rec.Code != http.StatusNotFound {
		t.Fatalf("human target patch: got %d, want 404", rec.Code)
	}
	if rec := h.signed(t, aliceDev, aliceKey, http.MethodPatch, "/v1/bots/mem_missing", map[string]any{"display_name": "Missing"}); rec.Code != http.StatusNotFound {
		t.Fatalf("missing target patch: got %d, want 404", rec.Code)
	}

	// Valid partial update merges metadata.look while preserving existing keys.
	rec = h.signed(t, aliceDev, aliceKey, http.MethodPatch, "/v1/bots/"+botID, map[string]any{
		"display_name": "PA Renamed",
		"avatar_url":   "https://example.com/bot.png",
		"host_label":   "Mac Studio",
		"metadata": map[string]any{
			"look": map[string]any{"kind": "letter", "color": "teal"},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch bot: %d %s", rec.Code, rec.Body.String())
	}
	var updated struct {
		Bot model.Member `json:"bot"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Bot.DisplayName != "PA Renamed" {
		t.Fatalf("display_name=%q, want PA Renamed", updated.Bot.DisplayName)
	}
	if updated.Bot.AvatarURL == nil || *updated.Bot.AvatarURL != "https://example.com/bot.png" {
		t.Fatalf("avatar_url=%v", updated.Bot.AvatarURL)
	}
	if updated.Bot.HostLabel == nil || *updated.Bot.HostLabel != "Mac Studio" {
		t.Fatalf("host_label=%v", updated.Bot.HostLabel)
	}
	var meta map[string]any
	if err := json.Unmarshal(updated.Bot.Metadata, &meta); err != nil {
		t.Fatalf("unmarshal metadata: %v", err)
	}
	if meta["dm_visibility"] != "private" || meta["host_machine_id"] != "m1" {
		t.Fatalf("existing metadata keys not preserved: %v", meta)
	}
	if _, ok := meta["allowed_machine_ids"]; !ok {
		t.Fatalf("allowed_machine_ids not preserved: %v", meta)
	}
	if _, ok := meta["look"]; !ok {
		t.Fatalf("look missing after merge: %v", meta)
	}

	// Hub wake should fire for Bob on member.updated.
	select {
	case <-wakeCh:
	case <-time.After(time.Second):
		t.Fatal("expected wake notification after bot profile update")
	}

	// Verify emitted event has type member.updated and reason profile_updated.
	evRes, err := h.st.ListVisibleEvents(context.Background(), []string{bobID}, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, ev := range evRes.Events {
		if ev.Type != model.EventMemberUpdated {
			continue
		}
		var payload model.MemberUpdatedPayload
		if json.Unmarshal(ev.Payload, &payload) == nil && payload.Member.ID == botID && payload.Reason == model.MemberReasonProfileUpdated {
			found = true
		}
	}
	if !found {
		t.Fatal("expected member.updated event with reason profile_updated")
	}

	// Null avatar_url clears it, null metadata key removes it while keeping others.
	rec = h.signed(t, aliceDev, aliceKey, http.MethodPatch, "/v1/bots/"+botID, map[string]any{
		"avatar_url": nil,
		"metadata":   map[string]any{"look": nil},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("clear fields: %d %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if updated.Bot.AvatarURL != nil {
		t.Fatalf("expected avatar_url cleared, got %v", *updated.Bot.AvatarURL)
	}
	meta = nil
	_ = json.Unmarshal(updated.Bot.Metadata, &meta)
	if _, exists := meta["look"]; exists {
		t.Fatalf("expected look removed, got %v", meta)
	}
	if meta["dm_visibility"] != "private" {
		t.Fatalf("expected dm_visibility preserved, got %v", meta)
	}

	// Offboarded bot cannot be patched (403).
	if rec := h.signed(t, aliceDev, aliceKey, http.MethodDelete, "/v1/bots/"+botID, nil); rec.Code != http.StatusOK {
		t.Fatalf("offboard: %d %s", rec.Code, rec.Body.String())
	}
	if rec := h.signed(t, aliceDev, aliceKey, http.MethodPatch, "/v1/bots/"+botID, map[string]any{"display_name": "After"}); rec.Code != http.StatusForbidden {
		t.Fatalf("offboarded patch: got %d, want 403", rec.Code)
	}
}

func TestDeviceAuthedReactionsEndpoint(t *testing.T) {
	repo := &trackBReactionRepo{
		messages:  map[string]string{},
		members:   map[string]bool{},
		reactions: map[string]map[string]map[string]bool{},
	}
	var emitted []reactions.Event
	var hub *ws.Hub
	var seq uint64
	rxSvc := reactions.NewService(repo, func(ctx context.Context, ev reactions.Event) error {
		emitted = append(emitted, ev)
		if hub != nil {
			seq++
			raw, _ := json.Marshal(ev)
			convID := ev.ConversationID
			actorID := ev.MemberID
			hub.Publish(ctx, model.Event{
				Seq:            seq,
				EventID:        id.NewEventID(),
				Type:           model.EventType(ev.Type),
				ConversationID: &convID,
				ActorMemberID:  &actorID,
				OccurredAt:     model.NewTimestamp(ev.CreatedAt),
				Payload:        raw,
			})
		}
		return nil
	})

	h := newTrackBHarness(t, rxSvc)
	hub = h.hub

	aliceDev, aliceID, aliceKey := h.enrollHuman(t, "alice-b4")
	bobDev, bobID, bobKey := h.enrollHuman(t, "bob-b4")

	rec := h.signed(t, aliceDev, aliceKey, http.MethodPost, "/v1/bots", map[string]any{
		"handle":       "rx-bot",
		"display_name": "RX Bot",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("onboard bot: %d %s", rec.Code, rec.Body.String())
	}
	var botOut struct {
		Bot model.Member `json:"bot"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &botOut)
	botID := botOut.Bot.ID

	conv, _, err := h.st.CreateChannel(context.Background(), store.CreateChannelInput{
		ActingMemberID: aliceID,
		Name:           "general-rx",
		MemberIDs:      []string{bobID, botID},
	})
	if err != nil {
		t.Fatal(err)
	}
	msgID := "msg_rx_1"
	repo.messages[msgID] = conv.ID
	repo.members[conv.ID+"|"+aliceID] = true
	repo.members[conv.ID+"|"+botID] = true

	wakeCh, unsub := h.hub.SubscribeWake(bobDev, bobID)
	defer unsub()

	path := "/v1/conversations/" + conv.ID + "/messages/" + msgID + "/reactions"

	// Human reacts with "+1".
	rec = h.signed(t, aliceDev, aliceKey, http.MethodPut, path, map[string]any{
		"emoji": "+1",
		"on":    true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("react human: %d %s", rec.Code, rec.Body.String())
	}
	var rxResp struct {
		Reactions []reactionWire `json:"reactions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rxResp); err != nil {
		t.Fatal(err)
	}
	if len(rxResp.Reactions) != 1 || rxResp.Reactions[0].Emoji != "+1" || rxResp.Reactions[0].Count != 1 || !rxResp.Reactions[0].Mine {
		t.Fatalf("unexpected reactions: %+v", rxResp.Reactions)
	}
	if len(emitted) != 1 || emitted[0].Type != "reaction.updated" || emitted[0].MemberID != aliceID || !emitted[0].On {
		t.Fatalf("unexpected emitted events: %+v", emitted)
	}
	select {
	case <-wakeCh:
	case <-time.After(time.Second):
		t.Fatal("expected wake notification for reaction.updated")
	}

	// Bot reacts via as_bot_id owned by Alice's device.
	rec = h.signed(t, aliceDev, aliceKey, http.MethodPut, path, map[string]any{
		"emoji":     "+1",
		"on":        true,
		"as_bot_id": botID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("react bot: %d %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &rxResp)
	if len(rxResp.Reactions) != 1 || rxResp.Reactions[0].Count != 2 {
		t.Fatalf("expected count=2, got %+v", rxResp.Reactions)
	}
	if emitted[len(emitted)-1].MemberID != botID {
		t.Fatalf("expected bot member_id %s in event, got %s", botID, emitted[len(emitted)-1].MemberID)
	}

	// Bob cannot impersonate Alice's bot.
	if rec := h.signed(t, bobDev, bobKey, http.MethodPut, path, map[string]any{
		"emoji":     "+1",
		"on":        true,
		"as_bot_id": botID,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("bot impersonation: got %d, want 403", rec.Code)
	}

	// Non-member Bob gets 403.
	if rec := h.signed(t, bobDev, bobKey, http.MethodPut, path, map[string]any{
		"emoji": "+1",
		"on":    true,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("non-member reaction: got %d, want 403", rec.Code)
	}

	// Unknown message gets 404.
	if rec := h.signed(t, aliceDev, aliceKey, http.MethodPut, "/v1/conversations/"+conv.ID+"/messages/missing/reactions", map[string]any{
		"emoji": "+1",
		"on":    true,
	}); rec.Code != http.StatusNotFound {
		t.Fatalf("missing message reaction: got %d, want 404", rec.Code)
	}

	// Unconfigured reactions service returns 503.
	h.srv.SetReactionService(nil)
	if rec := h.signed(t, aliceDev, aliceKey, http.MethodPut, path, map[string]any{
		"emoji": "+1",
		"on":    false,
	}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured reactions: got %d, want 503", rec.Code)
	}
}
