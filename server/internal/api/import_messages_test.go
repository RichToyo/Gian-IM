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
	"github.com/RichToyo/Gian-IM/server/internal/ws"
)

func TestImportMessagesIdempotencyTimestampsAndSilence(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	hub := ws.NewHub(st, 25*time.Second)
	adminSvc := admin.NewService(st, nil)
	srv := NewServer(st, auth.NewVerifier(st), hub, Options{EnrollRateLimitMax: 100})
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)

	enroll := func(handle string) (string, string, ed25519.PrivateKey) {
		_, plain, err := adminSvc.CreateNewHumanEnrollmentCode(ctx, handle, handle, time.Hour, "test")
		if err != nil {
			t.Fatal(err)
		}
		pub, priv, _ := ed25519.GenerateKey(rand.Reader)
		body, _ := json.Marshal(map[string]any{
			"enrollment_code": plain,
			"public_key":      base64.RawURLEncoding.EncodeToString(pub),
			"device_label":    handle + "-mac",
			"platform":        "macos",
		})
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/enroll", bytes.NewReader(body)))
		if rec.Code != http.StatusCreated {
			t.Fatalf("enroll %s: %d %s", handle, rec.Code, rec.Body.String())
		}
		var out struct {
			DeviceID string `json:"device_id"`
			MemberID string `json:"member_id"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.DeviceID, out.MemberID, priv
	}

	signed := func(devID string, priv ed25519.PrivateKey, method, target string, payload any) *httptest.ResponseRecorder {
		var body []byte
		if payload != nil {
			body, _ = json.Marshal(payload)
		}
		req := httptest.NewRequest(method, target, bytes.NewReader(body))
		_ = auth.SignRequest(req, devID, priv, body, time.Now().UTC())
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	aliceDev, aliceID, alicePriv := enroll("alice")
	bobDev, bobID, bobPriv := enroll("bob")

	// Onboard a bot on Alice's device and open a DM with it.
	rec := signed(aliceDev, alicePriv, http.MethodPost, "/v1/bots", map[string]any{
		"handle":       "helper-bot",
		"display_name": "Helper Bot",
		"host_label":   "Mac",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("onboard bot: %d %s", rec.Code, rec.Body.String())
	}
	var botOut struct {
		Bot model.Member `json:"bot"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &botOut)
	botID := botOut.Bot.ID

	rec = signed(aliceDev, alicePriv, http.MethodPost, "/v1/conversations/dm", map[string]any{
		"peer_member_id": botID,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create dm: %d %s", rec.Code, rec.Body.String())
	}
	var dmOut struct {
		Conversation model.Conversation `json:"conversation"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &dmOut)
	convID := dmOut.Conversation.ID

	// Subscribe Alice to wake hub to verify silence.
	wakeCh, unsub := hub.SubscribeWake(aliceDev, aliceID)
	defer unsub()

	seqBefore, err := st.LatestSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Reject empty batch.
	rec = signed(aliceDev, alicePriv, http.MethodPost, "/v1/conversations/"+convID+"/messages/import", map[string]any{
		"items": []any{},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty batch: want 400, got %d %s", rec.Code, rec.Body.String())
	}

	// Reject batch > 100.
	tooMany := make([]map[string]any, 101)
	baseTime := time.Date(2026, 1, 10, 12, 0, 0, 123456789, time.UTC)
	for i := range tooMany {
		tooMany[i] = map[string]any{
			"client_msg_id": fmt.Sprintf("m-%d", i),
			"body":          "hi",
			"created_at":    baseTime.Format(time.RFC3339Nano),
		}
	}
	rec = signed(aliceDev, alicePriv, http.MethodPost, "/v1/conversations/"+convID+"/messages/import", map[string]any{
		"items": tooMany,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("101 items: want 400, got %d %s", rec.Code, rec.Body.String())
	}

	// Reject future created_at (> now + 60s).
	rec = signed(aliceDev, alicePriv, http.MethodPost, "/v1/conversations/"+convID+"/messages/import", map[string]any{
		"items": []map[string]any{{
			"client_msg_id": "future-1",
			"body":          "from the future",
			"created_at":    time.Now().UTC().Add(2 * time.Minute).Format(time.RFC3339Nano),
		}},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("future created_at: want 400, got %d %s", rec.Code, rec.Body.String())
	}

	// Reject oversized body (> 32768 bytes).
	rec = signed(aliceDev, alicePriv, http.MethodPost, "/v1/conversations/"+convID+"/messages/import", map[string]any{
		"items": []map[string]any{{
			"client_msg_id": "big-1",
			"body":          strings.Repeat("a", 32769),
			"created_at":    baseTime.Format(time.RFC3339Nano),
		}},
	})
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: want 413, got %d %s", rec.Code, rec.Body.String())
	}

	// Reject Bob trying to import using Alice's bot.
	rec = signed(bobDev, bobPriv, http.MethodPost, "/v1/conversations/"+convID+"/messages/import", map[string]any{
		"items": []map[string]any{{
			"client_msg_id": "spoof-1",
			"body":          "spoof",
			"as_bot_id":     botID,
			"created_at":    baseTime.Format(time.RFC3339Nano),
		}},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("bob spoofing bot: want 403, got %d %s", rec.Code, rec.Body.String())
	}
	_ = bobID

	// Reject Bob (non-member) importing into Alice's DM.
	rec = signed(bobDev, bobPriv, http.MethodPost, "/v1/conversations/"+convID+"/messages/import", map[string]any{
		"items": []map[string]any{{
			"client_msg_id": "nonmember-1",
			"body":          "hello",
			"created_at":    baseTime.Format(time.RFC3339Nano),
		}},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-member import: want 403, got %d %s", rec.Code, rec.Body.String())
	}

	// Import a newer message first, then an older message, plus a bot reply.
	tNew := time.Date(2026, 6, 1, 10, 0, 0, 987654321, time.UTC)
	tOld := time.Date(2026, 1, 1, 8, 30, 0, 500999000, time.UTC)
	rec = signed(aliceDev, alicePriv, http.MethodPost, "/v1/conversations/"+convID+"/messages/import", map[string]any{
		"items": []map[string]any{
			{
				"client_msg_id": "c-new",
				"body":          "newer root",
				"created_at":    tNew.Format(time.RFC3339Nano),
			},
			{
				"client_msg_id": "c-old",
				"body":          "older root",
				"created_at":    tOld.Format(time.RFC3339Nano),
			},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("import roots: want 200, got %d %s", rec.Code, rec.Body.String())
	}
	var importOut struct {
		Results []store.ImportMessageResult `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &importOut); err != nil {
		t.Fatal(err)
	}
	if len(importOut.Results) != 2 || importOut.Results[0].Status != "created" || importOut.Results[1].Status != "created" {
		t.Fatalf("unexpected import results: %+v", importOut.Results)
	}
	newRootID := importOut.Results[0].MessageID
	oldRootID := importOut.Results[1].MessageID

	// Verify conversation.last_message_id stays on tNew (older import did not regress it).
	convRes, err := st.GetConversation(ctx, convID, []string{aliceID})
	if err != nil {
		t.Fatal(err)
	}
	if convRes.Conversation.LastMessageID == nil || *convRes.Conversation.LastMessageID != newRootID {
		t.Fatalf("last_message_id = %v, want %s", convRes.Conversation.LastMessageID, newRootID)
	}
	if !convRes.Conversation.LastMessageAt.Time.Equal(tNew.Truncate(time.Millisecond)) {
		t.Fatalf("last_message_at = %v, want %v", convRes.Conversation.LastMessageAt.Time, tNew.Truncate(time.Millisecond))
	}

	// Import two replies to oldRootID out of order (later first, earlier second) using as_bot_id.
	tReplyLate := time.Date(2026, 2, 2, 15, 0, 0, 0, time.UTC)
	tReplyEarly := time.Date(2026, 2, 1, 15, 0, 0, 0, time.UTC)
	rec = signed(aliceDev, alicePriv, http.MethodPost, "/v1/conversations/"+convID+"/messages/import", map[string]any{
		"items": []map[string]any{
			{
				"client_msg_id": "r-late",
				"body":          "late bot reply",
				"root_id":       oldRootID,
				"as_bot_id":     botID,
				"created_at":    tReplyLate.Format(time.RFC3339Nano),
			},
			{
				"client_msg_id": "r-early",
				"body":          "early human reply",
				"root_id":       oldRootID,
				"created_at":    tReplyEarly.Format(time.RFC3339Nano),
			},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("import replies: want 200, got %d %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &importOut)
	replyLateID := importOut.Results[0].MessageID

	// Idempotent retry: reply_count must remain 2 and status must be "existing".
	rec = signed(aliceDev, alicePriv, http.MethodPost, "/v1/conversations/"+convID+"/messages/import", map[string]any{
		"items": []map[string]any{
			{
				"client_msg_id": "r-late",
				"body":          "late bot reply",
				"root_id":       oldRootID,
				"as_bot_id":     botID,
				"created_at":    tReplyLate.Format(time.RFC3339Nano),
			},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("retry import: want 200, got %d %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &importOut)
	if len(importOut.Results) != 1 || importOut.Results[0].Status != "existing" || importOut.Results[0].MessageID != replyLateID {
		t.Fatalf("unexpected retry result: %+v", importOut.Results)
	}

	// Verify oldRootID has preserved created_at, reply_count=2, last_reply_at=tReplyLate.
	msgs, _, err := st.ListMessages(ctx, store.ListMessagesInput{
		ConversationID:      convID,
		VisibilityMemberIDs: []string{aliceID},
		Limit:               10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0].ID != oldRootID || msgs[1].ID != newRootID {
		t.Fatalf("unexpected root messages order: %+v", msgs)
	}
	if !msgs[0].CreatedAt.Time.Equal(tOld.Truncate(time.Millisecond)) {
		t.Fatalf("old root created_at = %v, want %v", msgs[0].CreatedAt.Time, tOld.Truncate(time.Millisecond))
	}
	if msgs[0].ReplyCount != 2 {
		t.Fatalf("old root reply_count = %d, want 2", msgs[0].ReplyCount)
	}
	if msgs[0].LastReplyAt == nil || !msgs[0].LastReplyAt.Time.Equal(tReplyLate) {
		t.Fatalf("old root last_reply_at = %v, want %v", msgs[0].LastReplyAt, tReplyLate)
	}

	// Conflict on mismatched body -> 409 IDEMPOTENCY_CONFLICT and atomic rollback.
	rec = signed(aliceDev, alicePriv, http.MethodPost, "/v1/conversations/"+convID+"/messages/import", map[string]any{
		"items": []map[string]any{
			{
				"client_msg_id": "should-rollback",
				"body":          "rolled back",
				"created_at":    tNew.Add(time.Hour).Format(time.RFC3339Nano),
			},
			{
				"client_msg_id": "c-new",
				"body":          "different body",
				"created_at":    tNew.Format(time.RFC3339Nano),
			},
		},
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("body mismatch: want 409, got %d %s", rec.Code, rec.Body.String())
	}
	var errEnv model.ErrorEnvelope
	_ = json.Unmarshal(rec.Body.Bytes(), &errEnv)
	if errEnv.Error.Code != model.CodeIdempotencyConflict {
		t.Fatalf("want IDEMPOTENCY_CONFLICT, got %s", errEnv.Error.Code)
	}
	msgsAfterConflict, _, _ := st.ListMessages(ctx, store.ListMessagesInput{
		ConversationID:      convID,
		VisibilityMemberIDs: []string{aliceID},
		Limit:               10,
	})
	if len(msgsAfterConflict) != 2 {
		t.Fatalf("expected atomic rollback to leave 2 root messages, got %d", len(msgsAfterConflict))
	}

	// Conflict on mismatched root_id -> 409 IDEMPOTENCY_CONFLICT.
	rec = signed(aliceDev, alicePriv, http.MethodPost, "/v1/conversations/"+convID+"/messages/import", map[string]any{
		"items": []map[string]any{{
			"client_msg_id": "r-early",
			"body":          "early human reply",
			"root_id":       newRootID,
			"created_at":    tReplyEarly.Format(time.RFC3339Nano),
		}},
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("root_id mismatch: want 409, got %d %s", rec.Code, rec.Body.String())
	}

	// Exact 100-item batch succeeds.
	exact100 := make([]map[string]any, 100)
	for i := range exact100 {
		exact100[i] = map[string]any{
			"client_msg_id": fmt.Sprintf("bulk-%03d", i),
			"body":          fmt.Sprintf("msg %d", i),
			"created_at":    tOld.Add(time.Duration(i+1) * time.Second).Format(time.RFC3339Nano),
		}
	}
	rec = signed(aliceDev, alicePriv, http.MethodPost, "/v1/conversations/"+convID+"/messages/import", map[string]any{
		"items": exact100,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("100 items: want 200, got %d %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &importOut)
	if len(importOut.Results) != 100 {
		t.Fatalf("want 100 results, got %d", len(importOut.Results))
	}

	// Verify zero events were emitted and zero wakes fired.
	seqAfter, err := st.LatestSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if seqAfter != seqBefore {
		t.Fatalf("expected LatestSeq unchanged (%d), got %d", seqBefore, seqAfter)
	}
	select {
	case <-wakeCh:
		t.Fatal("expected no wake signal from silent import")
	default:
	}
}
