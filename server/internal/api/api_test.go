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
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/admin"
	"github.com/RichToyo/Gian-IM/server/internal/auth"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/store"
)

func TestEnrollRateLimiting(t *testing.T) {
	st := store.NewMemoryStore()
	srv := NewServer(st, auth.NewVerifier(st), nil, Options{
		EnrollRateLimitMax:    2,
		EnrollRateLimitWindow: 15 * time.Minute,
	})
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)

	for i := 1; i <= 3; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/enroll", bytes.NewReader([]byte(`{"enrollment_code":"GIAN-1111-2222-3333","public_key":"invalid","device_label":"X"}`)))
		req.RemoteAddr = "192.0.2.10:4444"
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if i <= 2 && rec.Code == http.StatusTooManyRequests {
			t.Fatalf("attempt %d unexpectedly rate-limited", i)
		}
		if i == 3 {
			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("attempt 3: want 429, got %d", rec.Code)
			}
			if rec.Header().Get("Retry-After") == "" {
				t.Fatal("expected Retry-After header on 429")
			}
			var env model.ErrorEnvelope
			_ = json.Unmarshal(rec.Body.Bytes(), &env)
			if env.Error.Code != model.CodeRateLimited {
				t.Fatalf("want RATE_LIMITED, got %s", env.Error.Code)
			}
		}
	}
}

func TestMessagePaginationAndEventGapAdvancement(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	adminSvc := admin.NewService(st, nil)
	verifier := auth.NewVerifier(st)
	srv := NewServer(st, verifier, nil, Options{EnrollRateLimitMax: 100})
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)

	enrollUser := func(handle, name string) (string, string, ed25519.PrivateKey) {
		_, plain, err := adminSvc.CreateNewHumanEnrollmentCode(ctx, handle, name, 15*time.Minute, "test")
		if err != nil {
			t.Fatal(err)
		}
		pub, priv, _ := ed25519.GenerateKey(rand.Reader)
		body, _ := json.Marshal(map[string]any{
			"enrollment_code": plain,
			"public_key":      base64.RawURLEncoding.EncodeToString(pub),
			"device_label":    handle + " laptop",
			"platform":        "macos",
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/enroll", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("enroll %s failed: %d %s", handle, rec.Code, rec.Body.String())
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

	aliceDev, _, alicePriv := enrollUser("alice", "Alice")
	bobDev, _, bobPriv := enrollUser("bob", "Bob")

	// Alice creates a private channel without Bob
	rec := signed(aliceDev, alicePriv, http.MethodPost, "/v1/conversations", map[string]any{"name": "alice-only"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create channel: %d %s", rec.Code, rec.Body.String())
	}
	var convOut struct {
		Conversation model.Conversation `json:"conversation"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &convOut)
	convID := convOut.Conversation.ID

	// Send 5 messages in chronological order
	var msgIDs []string
	for i := 1; i <= 5; i++ {
		rec = signed(aliceDev, alicePriv, http.MethodPost, "/v1/conversations/"+convID+"/messages", map[string]any{
			"client_msg_id": fmt.Sprintf("m-%d", i),
			"body":          fmt.Sprintf("msg %d", i),
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("send msg %d: %d %s", i, rec.Code, rec.Body.String())
		}
		var mOut struct {
			Message model.Message `json:"message"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &mOut)
		msgIDs = append(msgIDs, mOut.Message.ID)
	}

	// Latest 2 messages -> [msg4, msg5], has_more=true
	rec = signed(aliceDev, alicePriv, http.MethodGet, "/v1/conversations/"+convID+"/messages?limit=2", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list latest: %d %s", rec.Code, rec.Body.String())
	}
	var page struct {
		Messages []model.Message `json:"messages"`
		HasMore  bool            `json:"has_more"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &page)
	if !page.HasMore || len(page.Messages) != 2 || page.Messages[0].ID != msgIDs[3] || page.Messages[1].ID != msgIDs[4] {
		t.Fatalf("unexpected latest page: %+v", page)
	}

	// before_id=msg4&limit=2 -> [msg2, msg3], has_more=true
	rec = signed(aliceDev, alicePriv, http.MethodGet, "/v1/conversations/"+convID+"/messages?before_id="+msgIDs[3]+"&limit=2", nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &page)
	if !page.HasMore || len(page.Messages) != 2 || page.Messages[0].ID != msgIDs[1] || page.Messages[1].ID != msgIDs[2] {
		t.Fatalf("unexpected before_id page: %+v", page)
	}

	// after_id=msg2&limit=2 -> [msg3, msg4], has_more=true
	rec = signed(aliceDev, alicePriv, http.MethodGet, "/v1/conversations/"+convID+"/messages?after_id="+msgIDs[1]+"&limit=2", nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &page)
	if !page.HasMore || len(page.Messages) != 2 || page.Messages[0].ID != msgIDs[2] || page.Messages[1].ID != msgIDs[3] {
		t.Fatalf("unexpected after_id page: %+v", page)
	}

	// before_id + after_id mutually exclusive -> 400 INVALID_ARGUMENT
	rec = signed(aliceDev, alicePriv, http.MethodGet, "/v1/conversations/"+convID+"/messages?before_id="+msgIDs[3]+"&after_id="+msgIDs[1], nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("want 400 for mutually exclusive cursors, got %d", rec.Code)
	}

	// Bob queries /v1/events?after_seq=2 -> Alice's channel + 5 messages are invisible to Bob,
	// so Bob gets events=[] and next_seq advances to latest_seq!
	rec = signed(bobDev, bobPriv, http.MethodGet, "/v1/events?after_seq=2", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("bob events: %d %s", rec.Code, rec.Body.String())
	}
	var evPage struct {
		Events    []model.Event `json:"events"`
		NextSeq   uint64        `json:"next_seq"`
		LatestSeq uint64        `json:"latest_seq"`
		HasMore   bool          `json:"has_more"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &evPage)
	if len(evPage.Events) != 0 || evPage.HasMore || evPage.NextSeq != evPage.LatestSeq || evPage.LatestSeq < 8 {
		t.Fatalf("expected filtered gap advancement to latest_seq: %+v", evPage)
	}
}

func TestIdempotencyKeyOutboxReplay(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	adminSvc := admin.NewService(st, nil)
	verifier := auth.NewVerifier(st)
	srv := NewServer(st, verifier, nil, Options{EnrollRateLimitMax: 100})
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)

	_, plain, err := adminSvc.CreateNewHumanEnrollmentCode(ctx, "alice", "Alice", 15*time.Minute, "test")
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	enrollBody, _ := json.Marshal(map[string]any{
		"enrollment_code": plain,
		"public_key":      base64.RawURLEncoding.EncodeToString(pub),
		"device_label":    "Mac mini",
		"platform":        "macos",
	})
	enrollRec := httptest.NewRecorder()
	mux.ServeHTTP(enrollRec, httptest.NewRequest(http.MethodPost, "/v1/enroll", bytes.NewReader(enrollBody)))
	var enrolled struct {
		DeviceID string `json:"device_id"`
		MemberID string `json:"member_id"`
	}
	_ = json.Unmarshal(enrollRec.Body.Bytes(), &enrolled)

	doSignedWithIdemp := func(method, target, idempKey string, payload any) *httptest.ResponseRecorder {
		body, _ := json.Marshal(payload)
		req := httptest.NewRequest(method, target, bytes.NewReader(body))
		if idempKey != "" {
			req.Header.Set(HeaderIdempotencyKey, idempKey)
		}
		_ = auth.SignRequest(req, enrolled.DeviceID, priv, body, time.Now().UTC())
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Malformed Idempotency-Key -> 400 INVALID_ARGUMENT
	rec := doSignedWithIdemp(http.MethodPost, "/v1/bots", "bad key with spaces!", map[string]any{"handle": "b1", "display_name": "B1"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed Idempotency-Key: want 400, got %d", rec.Code)
	}

	// 2. Failed 4xx request with Idempotency-Key is NOT cached
	rec = doSignedWithIdemp(http.MethodPost, "/v1/bots", "outbox-bot-1", map[string]any{"handle": "INVALID_UPPER", "display_name": "B1"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid handle: want 400, got %d", rec.Code)
	}

	// Retrying same key with valid payload now succeeds (201)
	botPayload := map[string]any{"handle": "local-bot", "display_name": "Local Bot"}
	rec = doSignedWithIdemp(http.MethodPost, "/v1/bots", "outbox-bot-1", botPayload)
	if rec.Code != http.StatusCreated {
		t.Fatalf("first valid bot onboard: want 201, got %d %s", rec.Code, rec.Body.String())
	}
	var bot1 struct {
		Bot model.Member `json:"bot"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &bot1)
	seqAfterBot, _ := st.LatestSeq(ctx)

	// Replay same Idempotency-Key + same payload -> 200 OK, X-Idempotent-Replayed=true, identical bot, no new seq!
	rec2 := doSignedWithIdemp(http.MethodPost, "/v1/bots", "outbox-bot-1", botPayload)
	if rec2.Code != http.StatusOK || rec2.Header().Get(HeaderIdempotentReplay) != "true" {
		t.Fatalf("bot replay: want 200 + X-Idempotent-Replayed=true, got %d hdr=%q body=%s", rec2.Code, rec2.Header().Get(HeaderIdempotentReplay), rec2.Body.String())
	}
	var bot2 struct {
		Bot model.Member `json:"bot"`
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &bot2)
	if bot2.Bot.ID != bot1.Bot.ID {
		t.Fatalf("bot replay returned different ID: %s vs %s", bot2.Bot.ID, bot1.Bot.ID)
	}
	if seqNow, _ := st.LatestSeq(ctx); seqNow != seqAfterBot {
		t.Fatalf("bot replay emitted duplicate event: seq %d -> %d", seqAfterBot, seqNow)
	}

	// Reusing same Idempotency-Key with DIFFERENT payload -> 409 IDEMPOTENCY_CONFLICT
	recConflict := doSignedWithIdemp(http.MethodPost, "/v1/bots", "outbox-bot-1", map[string]any{"handle": "other-bot", "display_name": "Other"})
	if recConflict.Code != http.StatusConflict {
		t.Fatalf("conflicting replay: want 409, got %d", recConflict.Code)
	}
	var env model.ErrorEnvelope
	_ = json.Unmarshal(recConflict.Body.Bytes(), &env)
	if env.Error.Code != model.CodeIdempotencyConflict {
		t.Fatalf("want IDEMPOTENCY_CONFLICT, got %s", env.Error.Code)
	}

	// 3. Concurrent outbox flush retries on POST /v1/conversations create exactly ONE channel!
	chanPayload := map[string]any{"name": "offline-synced-channel", "member_ids": []string{bot1.Bot.ID}}
	const workers = 6
	results := make([]string, workers)
	statuses := make([]int, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			r := doSignedWithIdemp(http.MethodPost, "/v1/conversations", "outbox-chan-1", chanPayload)
			statuses[idx] = r.Code
			var out struct {
				Conversation model.Conversation `json:"conversation"`
			}
			_ = json.Unmarshal(r.Body.Bytes(), &out)
			results[idx] = out.Conversation.ID
		}(i)
	}
	wg.Wait()

	createdCount := 0
	for i := 0; i < workers; i++ {
		if statuses[i] == http.StatusCreated {
			createdCount++
		} else if statuses[i] != http.StatusOK {
			t.Fatalf("worker %d unexpected status %d", i, statuses[i])
		}
		if results[i] == "" || results[i] != results[0] {
			t.Fatalf("concurrent channel replay diverged: %v", results)
		}
	}
	if createdCount != 1 {
		t.Fatalf("expected exactly 1 HTTP 201 among concurrent retries, got %d (statuses=%v)", createdCount, statuses)
	}
}

func TestEnrollAdminInviteFallback(t *testing.T) {
	st := store.NewMemoryStore()
	srv := NewServer(st, auth.NewVerifier(st), nil, Options{
		EnrollRateLimitMax:    20,
		EnrollRateLimitWindow: time.Minute,
	})
	var calls int
	srv.SetAdminInviteEnroller(func(ctx context.Context, in AdminEnrollInput) (*store.EnrollResult, error) {
		calls++
		if in.EnrollmentCode == "GIAN-WEB1-ONLY-0001" {
			return nil, model.NewError(model.CodeEnrollmentCodeInvalid, "Enrollment code is not valid for desktop enrollment.")
		}
		if in.EnrollmentCode == "GIAN-DESK-OKAY-0001" {
			return &store.EnrollResult{
				Member: model.Member{ID: "mem_admin_1", Kind: model.MemberKindHuman, Handle: "alice", DisplayName: "Alice", Status: model.MemberStatusActive},
				Device: model.TrustedDevice{ID: "dev_admin_1", MemberID: "mem_admin_1", DeviceLabel: in.DeviceLabel, Platform: in.Platform, PublicKey: in.PublicKey, Status: model.DeviceStatusActive},
			}, nil
		}
		return nil, model.NewError(model.CodeEnrollmentCodeInvalid, "Enrollment code is invalid.")
	})
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)

	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubB64 := base64.RawURLEncoding.EncodeToString(pub)

	postEnroll := func(code string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{
			"enrollment_code": code,
			"public_key":      pubB64,
			"device_label":    "MacBook Pro",
			"platform":        "macos",
		})
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/enroll", bytes.NewReader(body)))
		return rec
	}

	// 1. desktop_enrollment invite succeeds with 201
	rec := postEnroll("GIAN-DESK-OKAY-0001")
	if rec.Code != http.StatusCreated {
		t.Fatalf("desktop admin invite: want 201, got %d %s", rec.Code, rec.Body.String())
	}
	if calls != 1 {
		t.Fatalf("expected 1 admin invite call, got %d", calls)
	}

	// 2. web_register invite is strictly rejected with 401
	recWeb := postEnroll("GIAN-WEB1-ONLY-0001")
	if recWeb.Code != http.StatusUnauthorized {
		t.Fatalf("web_register invite: want 401, got %d %s", recWeb.Code, recWeb.Body.String())
	}

	// 3. Already-consumed legacy enrollment code does NOT invoke admin invite fallback
	adminSvc := admin.NewService(st, nil)
	_, legacyPlain, err := adminSvc.CreateNewHumanEnrollmentCode(context.Background(), "bob", "Bob", time.Hour, "test")
	if err != nil {
		t.Fatal(err)
	}
	if r := postEnroll(legacyPlain); r.Code != http.StatusCreated {
		t.Fatalf("legacy enroll first use: want 201, got %d %s", r.Code, r.Body.String())
	}
	callsBefore := calls
	if r := postEnroll(legacyPlain); r.Code != http.StatusConflict {
		t.Fatalf("legacy enroll replay: want 409, got %d %s", r.Code, r.Body.String())
	}
	if calls != callsBefore {
		t.Fatalf("expected no fallback on consumed legacy code, calls %d -> %d", callsBefore, calls)
	}
}
