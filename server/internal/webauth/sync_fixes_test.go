package webauth

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestWebSocketWakeDeliveryRevocationAndUnsubscribe(t *testing.T) {
	f := newWebFixture(t)
	f.handler.SetHeartbeatInterval(10 * time.Second)
	owner := f.bootstrapOwner(t)

	wakeCh := make(chan struct{}, 2)
	var (
		mu          sync.Mutex
		gotDeviceID string
		gotMemberID string
		unsubCount  int
		unsubDone   = make(chan struct{})
	)
	f.handler.SetWakeSubscriber(func(deviceID, memberID string) (<-chan struct{}, func()) {
		mu.Lock()
		gotDeviceID = deviceID
		gotMemberID = memberID
		mu.Unlock()
		return wakeCh, func() {
			mu.Lock()
			unsubCount++
			if unsubCount == 1 {
				close(unsubDone)
			}
			mu.Unlock()
		}
	})

	server := httptest.NewServer(f.mux)
	defer server.Close()
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/web/ws"
	header := http.Header{
		"Origin": []string{testOrigin},
		"Cookie": []string{owner.cookie.String()},
	}
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, header)
	if err != nil {
		t.Fatal(err)
	}

	// Trigger immediate wake.
	wakeCh <- struct{}{}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var frame struct {
		Type       string `json:"type"`
		ServerTime string `json:"server_time"`
	}
	if err := conn.ReadJSON(&frame); err != nil {
		t.Fatalf("read wake frame: %v", err)
	}
	if frame.Type != "wake" || frame.ServerTime == "" {
		t.Fatalf("unexpected wake frame: %+v", frame)
	}

	mu.Lock()
	if !strings.HasPrefix(gotDeviceID, "webdev_") || gotMemberID != owner.identity.MemberID {
		t.Fatalf("unexpected subscription key: device=%q member=%q", gotDeviceID, gotMemberID)
	}
	mu.Unlock()

	// Revoking session closes WS with 4401 on next wake and runs unsubscribe.
	if err := f.store.RevokeSession(context.Background(), HashToken(owner.cookie.Value), *f.now); err != nil {
		t.Fatal(err)
	}
	wakeCh <- struct{}{}
	_, _, err = conn.ReadMessage()
	closeErr, ok := err.(*websocket.CloseError)
	if !ok || closeErr.Code != 4401 {
		t.Fatalf("got close %#v, want 4401", err)
	}
	_ = conn.Close()

	select {
	case <-unsubDone:
	case <-time.After(2 * time.Second):
		t.Fatal("expected unsubscribe callback after disconnect")
	}
}

func TestEventsEmptyPageAdvancesNextSeq(t *testing.T) {
	f := newWebFixture(t)
	owner := f.bootstrapOwner(t)
	conv := "conv_1"
	f.store.AddEvent(Event{Seq: 2, Type: "message.created", ConversationID: &conv, Data: json.RawMessage(`{}`), CreatedAt: *f.now})
	// Simulate later invisible events up to seq 15.
	f.store.SetLatestSeq(15)

	res := f.request(t, "GET", "/v1/web/events?after_seq=2&limit=50", nil, owner.cookie, "", testOrigin)
	requireStatus(t, res, http.StatusOK)
	page := decodeResponse[struct {
		Events  []Event `json:"events"`
		Next    uint64  `json:"next_seq"`
		Latest  uint64  `json:"latest_seq"`
		HasMore bool    `json:"has_more"`
	}](t, res)
	if len(page.Events) != 0 || page.Next != 15 || page.Latest != 15 || page.HasMore {
		t.Fatalf("unexpected empty page: %s", res.Body.String())
	}

	// If after > latest, next_seq must remain max(after, latest).
	res = f.request(t, "GET", "/v1/web/events?after_seq=20&limit=50", nil, owner.cookie, "", testOrigin)
	requireStatus(t, res, http.StatusOK)
	page = decodeResponse[struct {
		Events  []Event `json:"events"`
		Next    uint64  `json:"next_seq"`
		Latest  uint64  `json:"latest_seq"`
		HasMore bool    `json:"has_more"`
	}](t, res)
	if page.Next != 20 || page.HasMore {
		t.Fatalf("unexpected future cursor page: %s", res.Body.String())
	}
}

type eventsStubDriver struct {
	mu      sync.Mutex
	queries []string
}

func (d *eventsStubDriver) Open(string) (driver.Conn, error) { return &eventsStubConn{d: d}, nil }

type eventsStubConn struct{ d *eventsStubDriver }

func (c *eventsStubConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c *eventsStubConn) Close() error                        { return nil }
func (c *eventsStubConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }
func (c *eventsStubConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.d.mu.Lock()
	c.d.queries = append(c.d.queries, query)
	c.d.mu.Unlock()
	if strings.Contains(query, "MAX(seq)") {
		return &eventsStubRows{cols: []string{"seq"}, data: [][]driver.Value{{int64(42)}}}, nil
	}
	return &eventsStubRows{
		cols: []string{"seq", "type", "conversation_id", "msg_id", "payload", "occurred_at"},
		data: [][]driver.Value{{int64(42), "member.updated", nil, nil, []byte(`{"reason":"profile_updated"}`), time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)}},
	}, nil
}

type eventsStubRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *eventsStubRows) Columns() []string { return r.cols }
func (r *eventsStubRows) Close() error      { return nil }
func (r *eventsStubRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func TestMySQLEventsIncludesMemberUpdatedAndAffectedMember(t *testing.T) {
	drv := &eventsStubDriver{}
	sql.Register("webauth_events_stub", drv)
	db, err := sql.Open("webauth_events_stub", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	st := NewMySQLStore(db)
	events, latest, err := st.Events(context.Background(), Identity{MemberID: "mem_1", Company: Company{ID: "co_1"}}, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if latest != 42 || len(events) != 1 || events[0].Type != "member.updated" {
		t.Fatalf("unexpected result: events=%+v latest=%d", events, latest)
	}
	if len(drv.queries) != 2 || !strings.Contains(drv.queries[0], "MAX(seq)") {
		t.Fatalf("expected LatestSeq query before SELECT, got %v", drv.queries)
	}
	q := drv.queries[1]
	if !strings.Contains(q, "e.type='member.updated'") || !strings.Contains(q, "e.affected_member_id=?") {
		t.Fatalf("query missing visibility clauses: %s", q)
	}
	if strings.Contains(q, "e.conversation_id IS NULL AND (e.affected_member_id=?") {
		t.Fatalf("affected_member_id must not be restricted to conversation_id IS NULL: %s", q)
	}
}
