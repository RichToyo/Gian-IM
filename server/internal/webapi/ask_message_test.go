package webapi

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/model"
)

type askDBStubDriver struct{}

func (d *askDBStubDriver) Open(string) (driver.Conn, error) { return &askDBStubConn{}, nil }

type askDBStubConn struct{}

func (c *askDBStubConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c *askDBStubConn) Close() error                        { return nil }
func (c *askDBStubConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }
func (c *askDBStubConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	if strings.Contains(query, "FROM messages WHERE id = ?") {
		return &askDBStubRows{
			cols: []string{"kind", "also_send", "edited_at"},
			data: [][]driver.Value{{"ask", false, nil}},
		}, nil
	}
	if strings.Contains(query, "FROM im_asks WHERE message_id = ?") {
		return &askDBStubRows{
			cols: []string{
				"id", "company_id", "conversation_id", "message_id", "bot_member_id", "host_device_id",
				"target_member_id", "source_host_label", "question", "description", "options_json", "allow_text", "required_text",
				"status", "answer_id", "answer_option", "answer_text", "answered_by", "answered_at", "expires_at", "created_at", "updated_at", "acked_at",
			},
			data: [][]driver.Value{{
				"ask_1", "co_1", "conv_1", "msg_ask_1", "bot_1", "dev_1",
				"owner_1", "Mac mini", "Deploy to prod?", "v1.2.3", []byte(`[{"id":"yes","label":"Yes"},{"id":"no","label":"No"}]`), true, false,
				"pending", nil, nil, nil, nil, nil, now.Add(time.Hour), now, now, nil,
			}},
		}, nil
	}
	return &askDBStubRows{}, nil
}

type askDBStubRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *askDBStubRows) Columns() []string { return r.cols }
func (r *askDBStubRows) Close() error      { return nil }
func (r *askDBStubRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func TestWebMessagePopulatesAskCard(t *testing.T) {
	sql.Register("webapi_ask_stub", &askDBStubDriver{})
	db, err := sql.Open("webapi_ask_stub", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	srv := &messagingServer{
		deps:        Deps{DB: db},
		messageExt:  map[string]messageExtension{},
		threadReads: map[string]model.ReadCursor{},
	}
	now := model.NewTimestamp(time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC))
	msg := srv.webMessage(context.Background(), model.Message{
		ID:             "msg_ask_1",
		ConversationID: "conv_1",
		SenderMemberID: "bot_1",
		ClientMsgID:    "ask_1",
		Body:           "Deploy to prod?",
		Mentions:       []string{},
		CreatedAt:      now,
	}, "owner_1")

	if msg.Kind != "ask" || msg.Ask == nil {
		t.Fatalf("expected kind=ask with populated Ask card, got %+v", msg)
	}
	if msg.Ask.ID != "ask_1" || msg.Ask.Question != "Deploy to prod?" || msg.Ask.Status != "pending" || len(msg.Ask.Options) != 2 {
		t.Fatalf("unexpected ask card: %+v", msg.Ask)
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"ask":{`) || !strings.Contains(string(raw), `"source_member_id":"bot_1"`) {
		t.Fatalf("unexpected JSON payload: %s", string(raw))
	}
}
