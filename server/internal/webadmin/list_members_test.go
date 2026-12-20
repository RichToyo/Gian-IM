package webadmin

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"testing"
	"time"
)

type membersStubDriver struct {
	lastQuery string
	lastArgs  []driver.Value
	rows      [][]driver.Value
}

func (d *membersStubDriver) Open(string) (driver.Conn, error) { return &membersStubConn{d: d}, nil }

type membersStubConn struct{ d *membersStubDriver }

func (c *membersStubConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c *membersStubConn) Close() error                        { return nil }
func (c *membersStubConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }
func (c *membersStubConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.d.lastQuery = query
	c.d.lastArgs = make([]driver.Value, len(args))
	for i, a := range args {
		c.d.lastArgs[i] = a.Value
	}
	if strings.Contains(query, "COUNT(*) FROM web_sessions") {
		return &presenceStubRows{
			cols: []string{"id", "kind", "handle", "display_name", "avatar_url", "role", "status", "device_count", "session_count", "max_device_seen", "max_session_active", "has_inline_avatar"},
			data: c.d.rows,
		}, nil
	}
	return &presenceStubRows{
		cols: []string{"id", "kind", "handle", "display_name", "avatar_url", "role", "status", "has_inline_avatar"},
		data: [][]driver.Value{
			{"owner-1", "human", "toyo", "Toyo", nil, "owner", "active", true},
		},
	}, nil
}

func TestSQLBackendListMembersRoleSessionsAndLastActive(t *testing.T) {
	devSeen := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	sessSeen := time.Date(2026, 12, 17, 11, 5, 0, 0, time.UTC)
	drv := &membersStubDriver{
		rows: [][]driver.Value{
			{"owner-1", "human", "toyo", "Toyo", nil, "owner", "active", int64(2), int64(1), nil, sessSeen, true},
			{"owner-2", "human", "alice", "Alice", nil, "member", "active", int64(1), int64(0), devSeen, nil, false},
			{"owner-3", "human", "bob", "Bob", nil, "member", "active", int64(1), int64(2), devSeen, sessSeen, false},
			{"owner-4", "human", "idle", "Idle", nil, "member", "active", int64(0), int64(0), nil, nil, false},
		},
	}
	sql.Register("webadmin_members_stub", drv)
	db, err := sql.Open("webadmin_members_stub", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Date(2026, 12, 17, 11, 10, 0, 0, time.UTC)
	backend := &SQLBackend{DB: db, Now: func() time.Time { return now }}
	members, _, err := backend.ListMembers(context.Background(), "co-1", ListMembersFilter{Role: "owner", Status: "active", Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(drv.lastQuery, "LOWER(COALESCE(r.role, wi.role))") {
		t.Fatalf("expected lowercase role coercion in query: %s", drv.lastQuery)
	}
	if len(drv.lastArgs) != 7 {
		t.Fatalf("expected 7 bound args (now, now, companyID, role, status, limit+1, offset), got %d: %+v", len(drv.lastArgs), drv.lastArgs)
	}
	if drv.lastArgs[3] != "owner" || drv.lastArgs[4] != "active" {
		t.Fatalf("unexpected filter args: %+v", drv.lastArgs)
	}
	if len(members) != 4 {
		t.Fatalf("got %d members, want 4", len(members))
	}
	if members[0].Member.Role == nil || *members[0].Member.Role != "owner" || members[0].SessionCount != 1 {
		t.Fatalf("unexpected owner row: %+v", members[0])
	}
	if members[0].Member.LastActiveAt == nil || *members[0].Member.LastActiveAt != formatTime(sessSeen) {
		t.Fatalf("owner last_active_at=%v, want %s", members[0].Member.LastActiveAt, formatTime(sessSeen))
	}
	if members[1].Member.LastActiveAt == nil || *members[1].Member.LastActiveAt != formatTime(devSeen) {
		t.Fatalf("alice last_active_at=%v, want %s", members[1].Member.LastActiveAt, formatTime(devSeen))
	}
	if members[2].Member.LastActiveAt == nil || *members[2].Member.LastActiveAt != formatTime(sessSeen) {
		t.Fatalf("bob last_active_at=%v, want %s", members[2].Member.LastActiveAt, formatTime(sessSeen))
	}
	if members[3].Member.LastActiveAt != nil {
		t.Fatalf("idle last_active_at=%v, want nil", members[3].Member.LastActiveAt)
	}

	got, err := backend.GetMember(context.Background(), "co-1", "owner-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Role == nil || *got.Role != "owner" {
		t.Fatalf("GetMember role=%v, want owner", got.Role)
	}
}
