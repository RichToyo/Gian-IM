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

	"github.com/RichToyo/Gian-IM/server/internal/model"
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

type securityNoticeStubExec struct {
	query string
	args  []driver.Value
}

type securityNoticeStubDriver struct {
	mu          sync.Mutex
	execs       []securityNoticeStubExec
	existingCID string
	committed   bool
}

func (d *securityNoticeStubDriver) Open(string) (driver.Conn, error) {
	return &securityNoticeStubConn{d: d}, nil
}

type securityNoticeStubConn struct{ d *securityNoticeStubDriver }

func (c *securityNoticeStubConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c *securityNoticeStubConn) Close() error                        { return nil }
func (c *securityNoticeStubConn) Begin() (driver.Tx, error) {
	return &securityNoticeStubTx{d: c.d}, nil
}
func (c *securityNoticeStubConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &securityNoticeStubTx{d: c.d}, nil
}
func (c *securityNoticeStubConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "FROM web_identities") {
		return &eventsStubRows{cols: []string{"member_id"}, data: [][]driver.Value{{"mem_toyo"}}}, nil
	}
	if strings.Contains(query, "FROM conversations WHERE dm_key=?") {
		if c.d.existingCID == "" {
			return &eventsStubRows{cols: []string{"id"}}, nil
		}
		return &eventsStubRows{cols: []string{"id"}, data: [][]driver.Value{{c.d.existingCID}}}, nil
	}
	return nil, driver.ErrSkip
}
func (c *securityNoticeStubConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	c.d.mu.Lock()
	c.d.execs = append(c.d.execs, securityNoticeStubExec{query: query, args: vals})
	c.d.mu.Unlock()
	return driver.RowsAffected(1), nil
}

type securityNoticeStubTx struct{ d *securityNoticeStubDriver }

func (t *securityNoticeStubTx) Commit() error {
	t.d.committed = true
	return nil
}
func (t *securityNoticeStubTx) Rollback() error { return nil }

func TestMySQLInsertSecurityNoticeEmitsCanonicalMessageCreatedPayload(t *testing.T) {
	drv := &securityNoticeStubDriver{existingCID: "conv_sec_1"}
	sql.Register("webauth_security_notice_stub", drv)
	db, err := sql.Open("webauth_security_notice_stub", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Date(2026, 12, 17, 9, 31, 27, 573999000, time.UTC)
	st := NewMySQLStore(db)
	if err := st.InsertSecurityNotice(context.Background(), "wid_1", "login", "New Web login", now); err != nil {
		t.Fatal(err)
	}
	if !drv.committed {
		t.Fatal("expected transaction commit")
	}

	var (
		msgExec   *securityNoticeStubExec
		eventExec *securityNoticeStubExec
	)
	for i := range drv.execs {
		switch {
		case strings.HasPrefix(drv.execs[i].query, "INSERT INTO messages"):
			msgExec = &drv.execs[i]
		case strings.HasPrefix(drv.execs[i].query, "INSERT INTO events"):
			eventExec = &drv.execs[i]
		}
	}
	if msgExec == nil || eventExec == nil {
		t.Fatalf("expected INSERT INTO messages and INSERT INTO events, got %d execs", len(drv.execs))
	}

	msgID, _ := msgExec.args[0].(string)
	clientMsgID, _ := msgExec.args[3].(string)
	rawPayload, ok := eventExec.args[3].([]byte)
	if !ok {
		t.Fatalf("expected []byte event payload, got %T", eventExec.args[3])
	}

	var got model.MessageCreatedPayload
	if err := json.Unmarshal(rawPayload, &got); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if got.Message.ID != msgID || got.Message.ID == "" {
		t.Fatalf("message.id=%q, want %q", got.Message.ID, msgID)
	}
	if got.Message.ConversationID != "conv_sec_1" {
		t.Fatalf("message.conversation_id=%q, want conv_sec_1", got.Message.ConversationID)
	}
	if got.Message.SenderMemberID != "mem_toyo" {
		t.Fatalf("message.sender_member_id=%q, want mem_toyo", got.Message.SenderMemberID)
	}
	if got.Message.SenderDeviceID != "" {
		t.Fatalf("message.sender_device_id=%q, want empty", got.Message.SenderDeviceID)
	}
	if got.Message.ClientMsgID != clientMsgID || clientMsgID == "" {
		t.Fatalf("message.client_msg_id=%q, want %q", got.Message.ClientMsgID, clientMsgID)
	}
	if got.Message.Body != "New Web login" {
		t.Fatalf("message.body=%q, want New Web login", got.Message.Body)
	}
	if got.Message.Mentions == nil || len(got.Message.Mentions) != 0 {
		t.Fatalf("message.mentions=%#v, want empty non-nil slice", got.Message.Mentions)
	}
	if !got.Message.CreatedAt.Time.Equal(now.Truncate(time.Millisecond)) {
		t.Fatalf("message.created_at=%v, want %v", got.Message.CreatedAt.Time, now.Truncate(time.Millisecond))
	}
	if !strings.Contains(string(rawPayload), `"created_at":"2026-12-17T09:31:27.573Z"`) {
		t.Fatalf("unexpected created_at encoding in payload: %s", string(rawPayload))
	}
}
