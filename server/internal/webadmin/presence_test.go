package webadmin

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"strings"
	"testing"
	"time"
)

type presenceStubDriver struct {
	lastSeen time.Time
}

func (d *presenceStubDriver) Open(string) (driver.Conn, error) {
	return &presenceStubConn{lastSeen: d.lastSeen}, nil
}

type presenceStubConn struct {
	lastSeen time.Time
}

func (c *presenceStubConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c *presenceStubConn) Close() error                        { return nil }
func (c *presenceStubConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }
func (c *presenceStubConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "FROM company_member_roles r JOIN members m") {
		return &presenceStubRows{
			cols: []string{"id", "handle", "display_name", "avatar_url", "status", "owner_member_id", "host_device_id", "host_label", "last_seen_at", "allowed", "pending", "dm_visibility", "has_inline_avatar"},
			data: [][]driver.Value{
				{"bot-2", "pa-2", "PA Two", nil, "active", "owner-1", "dev-offline", "MacBook", nil, true, false, `{"dm_visibility":"public","look":{"kind":"letter"}}`, false},
				{"bot-1", "pa-1", "PA One", nil, "active", "owner-1", "dev-online", "Mac mini", c.lastSeen, false, false, nil, true},
			},
		}, nil
	}
	return &presenceStubRows{}, nil
}

type presenceStubRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *presenceStubRows) Columns() []string { return r.cols }
func (r *presenceStubRows) Close() error      { return nil }
func (r *presenceStubRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func TestSQLBackendListBotsPresenceAndLastActive(t *testing.T) {
	seenAt := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	sql.Register("webadmin_presence_stub", &presenceStubDriver{lastSeen: seenAt})
	db, err := sql.Open("webadmin_presence_stub", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	backend := NewSQLBackend(db)
	// Nil IsDeviceConnected stays offline (never "unknown").
	bots, err := backend.ListBots(context.Background(), "co-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(bots) != 2 || bots[0].Presence != "offline" || bots[0].Member.Presence != "offline" {
		t.Fatalf("nil presence hook bots=%+v", bots)
	}
	if bots[0].LastActiveAt == nil || *bots[0].LastActiveAt != formatTime(seenAt) {
		t.Fatalf("bot-1 last_active_at=%v, want %s", bots[0].LastActiveAt, formatTime(seenAt))
	}
	if bots[1].LastActiveAt != nil {
		t.Fatalf("bot-2 last_active_at=%v, want nil", bots[1].LastActiveAt)
	}
	if bots[0].DMVisibility != "private" {
		t.Fatalf("bot-1 dm_visibility=%q, want private", bots[0].DMVisibility)
	}
	if bots[1].DMVisibility != "public" {
		t.Fatalf("bot-2 dm_visibility=%q, want public", bots[1].DMVisibility)
	}

	backend.IsDeviceConnected = func(deviceID string) bool { return deviceID == "dev-online" }
	bots, err = backend.ListBots(context.Background(), "co-1")
	if err != nil {
		t.Fatal(err)
	}
	if bots[0].Presence != "online" || bots[0].Member.Presence != "online" {
		t.Fatalf("bot-1 should be online: %+v", bots[0])
	}
	if bots[1].Presence != "offline" || bots[1].Member.Presence != "offline" {
		t.Fatalf("bot-2 should be offline: %+v", bots[1])
	}
}

func TestMemoryBackendListBotsPresence(t *testing.T) {
	backend := NewMemoryBackend()
	backend.Bots["co-1"] = []Bot{
		{Member: Member{ID: "bot-1"}, HostDeviceID: "dev-1", Presence: "offline"},
		{Member: Member{ID: "bot-2"}, HostDeviceID: "dev-2", Presence: "offline"},
	}
	backend.IsDeviceConnected = func(deviceID string) bool { return deviceID == "dev-1" }
	bots, err := backend.ListBots(context.Background(), "co-1")
	if err != nil {
		t.Fatal(err)
	}
	if bots[0].Presence != "online" || bots[0].Member.Presence != "online" {
		t.Fatalf("bot-1 should be online: %+v", bots[0])
	}
	if bots[1].Presence != "offline" || bots[1].Member.Presence != "offline" {
		t.Fatalf("bot-2 should be offline: %+v", bots[1])
	}
}

func TestExtractDMVisibility(t *testing.T) {
	cases := []struct {
		name string
		raw  sql.NullString
		want string
	}{
		{name: "null", raw: sql.NullString{Valid: false}, want: "private"},
		{name: "empty", raw: sql.NullString{String: "", Valid: true}, want: "private"},
		{name: "whitespace", raw: sql.NullString{String: "   ", Valid: true}, want: "private"},
		{name: "plain_public", raw: sql.NullString{String: "public", Valid: true}, want: "public"},
		{name: "plain_public_upper", raw: sql.NullString{String: " PUBLIC ", Valid: true}, want: "public"},
		{name: "plain_private", raw: sql.NullString{String: "private", Valid: true}, want: "private"},
		{name: "plain_null_literal", raw: sql.NullString{String: "null", Valid: true}, want: "private"},
		{name: "json_public", raw: sql.NullString{String: `{"dm_visibility":"public","look":{"kind":"letter"}}`, Valid: true}, want: "public"},
		{name: "json_private", raw: sql.NullString{String: `{"dm_visibility":"private"}`, Valid: true}, want: "private"},
		{name: "json_missing_key", raw: sql.NullString{String: `{"look":{"kind":"letter"}}`, Valid: true}, want: "private"},
		{name: "json_malformed", raw: sql.NullString{String: `{invalid`, Valid: true}, want: "private"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractDMVisibility(tc.raw); got != tc.want {
				t.Fatalf("extractDMVisibility(%+v) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}
