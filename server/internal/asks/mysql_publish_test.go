package asks

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"strings"
	"sync"
	"testing"
)

type publishStubDriver struct {
	mu           sync.Mutex
	existingConv string
	insertedConv string
	eventTypes   []string
	nextEventSeq int64
	committed    bool
	rolledBack   bool
}

func (d *publishStubDriver) Open(string) (driver.Conn, error) { return &publishStubConn{d: d}, nil }

type publishStubConn struct{ d *publishStubDriver }
type publishStubTx struct{ d *publishStubDriver }

func (t *publishStubTx) Commit() error {
	t.d.mu.Lock()
	t.d.committed = true
	t.d.mu.Unlock()
	return nil
}
func (t *publishStubTx) Rollback() error {
	t.d.mu.Lock()
	t.d.rolledBack = true
	t.d.mu.Unlock()
	return nil
}

func (c *publishStubConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c *publishStubConn) Close() error                        { return nil }
func (c *publishStubConn) Begin() (driver.Tx, error)           { return &publishStubTx{d: c.d}, nil }

func (c *publishStubConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.d.mu.Lock()
	defer c.d.mu.Unlock()
	switch {
	case strings.Contains(query, "FROM im_asks WHERE company_id = ? AND id = ?"):
		return &publishStubRows{}, nil
	case strings.Contains(query, "SELECT owner_member_id FROM members"):
		return &publishStubRows{cols: []string{"owner_member_id"}, data: [][]driver.Value{{"owner"}}}, nil
	case strings.Contains(query, "SELECT COUNT(1) FROM members"):
		return &publishStubRows{cols: []string{"c"}, data: [][]driver.Value{{int64(1)}}}, nil
	case strings.Contains(query, "SELECT id FROM conversations WHERE dm_key = ?"):
		cid := c.d.insertedConv
		if c.d.existingConv != "" {
			cid = c.d.existingConv
		}
		return &publishStubRows{cols: []string{"id"}, data: [][]driver.Value{{cid}}}, nil
	default:
		return &publishStubRows{}, nil
	}
}

func (c *publishStubConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.d.mu.Lock()
	defer c.d.mu.Unlock()
	switch {
	case strings.Contains(query, "INSERT INTO conversations"):
		if len(args) > 0 {
			if s, ok := args[0].Value.(string); ok {
				c.d.insertedConv = s
			}
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(query, "INSERT INTO events"):
		if len(args) > 1 {
			if s, ok := args[1].Value.(string); ok {
				c.d.eventTypes = append(c.d.eventTypes, s)
			}
		}
		c.d.nextEventSeq++
		return publishStubResult{lastID: c.d.nextEventSeq}, nil
	default:
		return driver.RowsAffected(1), nil
	}
}

type publishStubResult struct{ lastID int64 }

func (r publishStubResult) LastInsertId() (int64, error) { return r.lastID, nil }
func (r publishStubResult) RowsAffected() (int64, error) { return 1, nil }

type publishStubRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *publishStubRows) Columns() []string { return r.cols }
func (r *publishStubRows) Close() error      { return nil }
func (r *publishStubRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func TestMySQLPublishEmitsDomainEvents(t *testing.T) {
	drv := &publishStubDriver{}
	sql.Register("asks_mysql_publish_stub", drv)
	db, err := sql.Open("asks_mysql_publish_stub", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	st := NewMySQLStore(db)
	// Case 1: New DM -> conversation.created, message.created, ask.updated.
	_, events, created, err := st.Publish(context.Background(), testPublish())
	if err != nil || !created {
		t.Fatalf("publish new DM: created=%v err=%v", created, err)
	}
	if !drv.committed {
		t.Fatal("expected transaction commit")
	}
	wantNew := []string{"conversation.created", "message.created", "ask.updated"}
	if len(events) != len(wantNew) || len(drv.eventTypes) != len(wantNew) {
		t.Fatalf("new DM events=%v sql=%v want=%v", events, drv.eventTypes, wantNew)
	}
	for i, want := range wantNew {
		if events[i].Type != want || drv.eventTypes[i] != want {
			t.Fatalf("event[%d]: got (%q, %q) want %q", i, events[i].Type, drv.eventTypes[i], want)
		}
	}

	// Case 2: Existing DM -> message.created, ask.updated only.
	drv.mu.Lock()
	drv.existingConv = drv.insertedConv
	drv.eventTypes = nil
	drv.committed = false
	drv.mu.Unlock()

	in2 := testPublish()
	in2.AskID = "ask-existing-dm"
	_, events2, created2, err := st.Publish(context.Background(), in2)
	if err != nil || !created2 {
		t.Fatalf("publish existing DM: created=%v err=%v", created2, err)
	}
	wantExisting := []string{"message.created", "ask.updated"}
	if len(events2) != len(wantExisting) || len(drv.eventTypes) != len(wantExisting) {
		t.Fatalf("existing DM events=%v sql=%v want=%v", events2, drv.eventTypes, wantExisting)
	}
	for i, want := range wantExisting {
		if events2[i].Type != want || drv.eventTypes[i] != want {
			t.Fatalf("event[%d]: got (%q, %q) want %q", i, events2[i].Type, drv.eventTypes[i], want)
		}
	}
}
