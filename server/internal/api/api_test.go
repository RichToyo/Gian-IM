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
