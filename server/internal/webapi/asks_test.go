package webapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/asks"
	"github.com/RichToyo/Gian-IM/server/internal/auth"
	"github.com/RichToyo/Gian-IM/server/internal/model"
)

func newAskTestServer(t *testing.T) (*httptest.Server, *asks.Service) {
	t.Helper()
	svc := asks.NewService(asks.NewMemoryStore(), nil)
	mux := http.NewServeMux()
	deviceAuth := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p := auth.Principal{Device: model.TrustedDevice{ID: "dev", DeviceLabel: "Mac"}, Member: model.Member{ID: "owner"}}
			next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), p)))
		})
	}
	webAuth := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			memberID := r.Header.Get("X-Test-Member")
			next.ServeHTTP(w, WithWebMember(r, WebMember{CompanyID: "co", MemberID: memberID}))
		})
	}
	RegisterAskRoutes(mux, AskRouteDeps{Service: svc, CompanyID: "co", DeviceAuth: deviceAuth, WebAuth: webAuth})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, svc
}

func askRequest(t *testing.T, method, url string, body any, memberID string) (int, map[string]json.RawMessage) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequestWithContext(context.Background(), method, url, bytes.NewReader(raw))
	if memberID != "" {
		req.Header.Set("X-Test-Member", memberID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, out
}

func TestAskHTTPLifecycleAndConflictBody(t *testing.T) {
	server, _ := newAskTestServer(t)
	publish := PublishAskRequest{AskID: "ask", RecipientID: "owner", SourceMemberID: "bot", Question: "Deploy?",
		Options: []AskOption{{ID: "yes", Label: "Yes"}}, ExpiresAt: time.Now().Add(time.Hour).Format(time.RFC3339)}
	status, body := askRequest(t, http.MethodPost, server.URL+"/v1/asks", publish, "")
	if status != http.StatusCreated {
		t.Fatalf("publish status=%d body=%v", status, body)
	}
	answer := AnswerAskRequest{AnswerID: "answer", OptionID: "yes"}
	status, _ = askRequest(t, http.MethodPost, server.URL+"/v1/web/asks/ask/answer", answer, "other")
	if status != http.StatusForbidden {
		t.Fatalf("other status=%d", status)
	}
	status, _ = askRequest(t, http.MethodPost, server.URL+"/v1/web/asks/ask/answer", answer, "owner")
	if status != http.StatusOK {
		t.Fatalf("answer status=%d", status)
	}
	answer.AnswerID = "different"
	status, body = askRequest(t, http.MethodPost, server.URL+"/v1/web/asks/ask/answer", answer, "owner")
	if status != http.StatusConflict {
		t.Fatalf("conflict status=%d body=%v", status, body)
	}
	var final Ask
	if err := json.Unmarshal(body["ask"], &final); err != nil || final.Status != asks.StatusAwaitingDevice {
		t.Fatalf("final=%#v err=%v", final, err)
	}
	status, body = askRequest(t, http.MethodGet, server.URL+"/v1/asks/pending", nil, "")
	if status != http.StatusOK {
		t.Fatalf("pending status=%d", status)
	}
	var pending PendingAsksResponse
	if err := json.Unmarshal(body["asks"], &pending.Asks); err != nil || len(pending.Asks) != 1 {
		t.Fatalf("pending=%#v err=%v", pending, err)
	}
	status, _ = askRequest(t, http.MethodPost, server.URL+"/v1/asks/ask/ack", AckAskRequest{Status: "answered"}, "")
	if status != http.StatusOK {
		t.Fatalf("ack status=%d", status)
	}
	status, _ = askRequest(t, http.MethodPost, server.URL+"/v1/asks/ask/ack", AckAskRequest{Status: "answered"}, "")
	if status != http.StatusOK {
		t.Fatalf("ack retry status=%d", status)
	}
}
