package httpapi_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/core"
	"github.com/RichToyo/Gian-IM/pkg/store/sqlite"
	"github.com/RichToyo/Gian-IM/pkg/transport/httpapi"
	"github.com/gorilla/websocket"
	_ "github.com/mattn/go-sqlite3"
)

type testAuth struct {
	mu       sync.Mutex
	sessions map[string]httpapi.AuthContext
}

func (a *testAuth) Authenticate(r *http.Request) (string, c.Actor, error) {
	ac, err := a.AuthenticateMulti(r)
	return ac.CompanyID, ac.Actor, err
}

func (a *testAuth) AuthenticateMulti(r *http.Request) (httpapi.AuthContext, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	tok := r.Header.Get("X-Test-Token")
	ac, ok := a.sessions[tok]
	if !ok {
		return httpapi.AuthContext{}, &c.Error{Code: c.Unauthenticated, Message: "unauthenticated"}
	}
	return ac, nil
}

func TestWorkingStatusEndpointsTTLAndWSFanout(t *testing.T) {
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := core.New(st, nil, nil)

	owner := c.Actor{Kind: c.Human, ID: "mem_owner"}
	bot := c.Actor{Kind: c.Bot, ID: "mem_bot", HostID: "dev_mac"}
	outsider := c.Actor{Kind: c.Human, ID: "mem_outsider"}

	conv, err := svc.CreateConversation(t.Context(), c.CreateConversationCmd{
		OpID: "c1", CompanyID: "co_1", Kind: c.Channel, Actor: owner, Name: "dev",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.UpsertMember(t.Context(), c.UpsertMemberCmd{
		OpID: "m1", Actor: owner, ConversationID: conv.ID, Member: c.Member{Actor: bot},
	}); err != nil {
		t.Fatal(err)
	}

	var nowMu sync.Mutex
	curTime := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		curTime = curTime.Add(d)
		nowMu.Unlock()
	}

	auth := &testAuth{sessions: map[string]httpapi.AuthContext{
		"ios": {
			CompanyID:     "co_1",
			Actor:         owner,
			VisibleActors: []c.Actor{owner},
			DeviceID:      "dev_ios",
			MemberID:      owner.ID,
			Platform:      "ios",
		},
		"mac": {
			CompanyID:     "co_1",
			Actor:         owner,
			VisibleActors: []c.Actor{owner, bot},
			DeviceID:      "dev_mac",
			MemberID:      owner.ID,
			Platform:      "macos",
		},
		"outsider": {
			CompanyID:     "co_1",
			Actor:         outsider,
			VisibleActors: []c.Actor{outsider},
			DeviceID:      "dev_out",
			MemberID:      outsider.ID,
			Platform:      "macos",
		},
	}}

	var connectedMu sync.Mutex
	connected := map[string]bool{}
	h := httpapi.NewWithOptions(svc, auth, httpapi.Options{
		WorkingTTL: 90 * time.Second,
		Now:        nowFn,
		OnWSConnect: func(deviceID, memberID, platform string) func() {
			connectedMu.Lock()
			connected[deviceID] = true
			connectedMu.Unlock()
			return func() {
				connectedMu.Lock()
				delete(connected, deviceID)
				connectedMu.Unlock()
			}
		},
	})
	ts := httptest.NewServer(h)
	defer ts.Close()

	dialWS := func(tok string) *websocket.Conn {
		t.Helper()
		hdr := http.Header{"X-Test-Token": []string{tok}}
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/v2/ws", hdr)
		if err != nil {
			t.Fatalf("dial %s: %v", tok, err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}

	iosWS := dialWS("ios")
	outWS := dialWS("outsider")

	// Verify OnWSConnect tracked dev_ios.
	connectedMu.Lock()
	iosTracked := connected["dev_ios"]
	connectedMu.Unlock()
	if !iosTracked {
		t.Fatal("expected dev_ios to be tracked via OnWSConnect")
	}

	doJSON := func(tok, method, path string, body any) *http.Response {
		t.Helper()
		var rdr *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rdr = bytes.NewReader(raw)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req, _ := http.NewRequest(method, ts.URL+path, rdr)
		req.Header.Set("X-Test-Token", tok)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	seqBefore, err := svc.LatestSeq(t.Context(), "co_1")
	if err != nil {
		t.Fatal(err)
	}

	// Reject invalid phase & unauthorized actor_id / non-member.
	if resp := doJSON("mac", http.MethodPost, "/v2/conversations/"+conv.ID+"/working", map[string]any{"phase": "sleeping"}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid phase status=%d want=400", resp.StatusCode)
	}
	if resp := doJSON("ios", http.MethodPost, "/v2/conversations/"+conv.ID+"/working", map[string]any{"actor_id": bot.ID, "phase": "working"}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unhosted actor_id status=%d want=403", resp.StatusCode)
	}
	if resp := doJSON("outsider", http.MethodPost, "/v2/conversations/"+conv.ID+"/working", map[string]any{"phase": "working"}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("outsider POST status=%d want=403", resp.StatusCode)
	}
	if resp := doJSON("outsider", http.MethodGet, "/v2/conversations/"+conv.ID+"/working", nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("outsider GET status=%d want=403", resp.StatusCode)
	}

	// Mac Host posts working status for its hosted bot on a thread root.
	resp := doJSON("mac", http.MethodPost, "/v2/conversations/"+conv.ID+"/working", map[string]any{
		"actor_id": bot.ID,
		"root_id":  "root_1",
		"phase":    "thinking",
		"label":    "Running tests",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST working status=%d", resp.StatusCode)
	}
	resp.Body.Close()

	// iOS WS receives working.updated event with exact top-level fields.
	_ = iosWS.SetReadDeadline(time.Now().Add(3 * time.Second))
	var frame map[string]any
	if err := iosWS.ReadJSON(&frame); err != nil {
		t.Fatalf("iosWS read: %v", err)
	}
	if frame["type"] != "working.updated" || frame["conversation_id"] != conv.ID || frame["actor_id"] != bot.ID || frame["root_id"] != "root_1" || frame["phase"] != "thinking" || frame["label"] != "Running tests" || frame["expires_at"] == nil {
		t.Fatalf("unexpected WS frame: %+v", frame)
	}

	// Outsider must NOT receive working.updated.
	_ = outWS.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	var outFrame map[string]any
	if err := outWS.ReadJSON(&outFrame); err == nil {
		t.Fatalf("outsider unexpectedly received WS frame: %+v", outFrame)
	}

	// GET /v2/conversations/{id}/working returns the active item.
	getResp := doJSON("ios", http.MethodGet, "/v2/conversations/"+conv.ID+"/working", nil)
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET working status=%d", getResp.StatusCode)
	}
	var list httpapi.WorkingResponse
	if err := json.NewDecoder(getResp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	getResp.Body.Close()
	if len(list.Items) != 1 || list.Items[0].ActorID != bot.ID || list.Items[0].RootID != "root_1" || list.Items[0].Phase != "thinking" || list.Items[0].Label != "Running tests" {
		t.Fatalf("unexpected GET working items: %+v", list.Items)
	}

	// Verify zero events were written to im_v2_events!
	seqAfter, err := svc.LatestSeq(t.Context(), "co_1")
	if err != nil {
		t.Fatal(err)
	}
	if seqAfter != seqBefore {
		t.Fatalf("working.updated bloated event log: seq %d -> %d", seqBefore, seqAfter)
	}

	// Transition to idle clears item and broadcasts idle WS event.
	resp = doJSON("mac", http.MethodPost, "/v2/conversations/"+conv.ID+"/working", map[string]any{
		"actor_id": bot.ID,
		"root_id":  "root_1",
		"phase":    "idle",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST idle status=%d", resp.StatusCode)
	}
	resp.Body.Close()

	_ = iosWS.SetReadDeadline(time.Now().Add(3 * time.Second))
	var idleFrame map[string]any
	if err := iosWS.ReadJSON(&idleFrame); err != nil {
		t.Fatalf("iosWS idle read: %v", err)
	}
	if idleFrame["type"] != "working.updated" || idleFrame["phase"] != "idle" {
		t.Fatalf("unexpected idle frame: %+v", idleFrame)
	}

	getResp = doJSON("ios", http.MethodGet, "/v2/conversations/"+conv.ID+"/working", nil)
	_ = json.NewDecoder(getResp.Body).Decode(&list)
	getResp.Body.Close()
	if len(list.Items) != 0 {
		t.Fatalf("expected 0 items after idle, got %+v", list.Items)
	}

	// Verify TTL expiration (~90s).
	resp = doJSON("mac", http.MethodPost, "/v2/conversations/"+conv.ID+"/working", map[string]any{
		"actor_id": bot.ID,
		"phase":    "working",
	})
	resp.Body.Close()
	advance(91 * time.Second)
	getResp = doJSON("ios", http.MethodGet, "/v2/conversations/"+conv.ID+"/working", nil)
	_ = json.NewDecoder(getResp.Body).Decode(&list)
	getResp.Body.Close()
	if len(list.Items) != 0 {
		t.Fatalf("expected working item to expire after TTL, got %+v", list.Items)
	}
}
