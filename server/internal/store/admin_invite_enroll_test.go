package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/model"
)

var enrollStubCounter atomic.Int64

type enrollStubState struct {
	targetMemberID any
	issuedBy       any
	ownerMemberID  string
	memberRows     map[string][]driver.Value
	insertedMember bool
	insertedDevice string
}

type enrollStubDriver struct{ st *enrollStubState }

func (d *enrollStubDriver) Open(string) (driver.Conn, error) { return &enrollStubConn{st: d.st}, nil }

type enrollStubConn struct{ st *enrollStubState }

func (c *enrollStubConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c *enrollStubConn) Close() error                        { return nil }
func (c *enrollStubConn) Begin() (driver.Tx, error)           { return &enrollStubTx{}, nil }

type enrollStubTx struct{}

func (t *enrollStubTx) Commit() error   { return nil }
func (t *enrollStubTx) Rollback() error { return nil }

type enrollStubRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *enrollStubRows) Columns() []string { return r.cols }
func (r *enrollStubRows) Close() error      { return nil }
func (r *enrollStubRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func (c *enrollStubConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	switch {
	case strings.Contains(query, "FROM admin_invites"):
		return &enrollStubRows{
			cols: []string{"id", "company_id", "purpose", "target_member_id", "issued_by", "max_uses", "use_count", "expires_at", "revoked_at"},
			data: [][]driver.Value{
				{"inv-1", "co-1", adminInvitePurposeDesktopEnrollment, c.st.targetMemberID, c.st.issuedBy, int64(1), int64(0), time.Now().UTC().Add(time.Hour), nil},
			},
		}, nil
	case strings.Contains(query, "FROM company_admin_settings"):
		return &enrollStubRows{cols: []string{"allow_new_devices"}, data: [][]driver.Value{{true}}}, nil
	case strings.Contains(query, "FROM company_member_roles"):
		if c.st.ownerMemberID == "" {
			return &enrollStubRows{cols: []string{"member_id"}}, nil
		}
		return &enrollStubRows{cols: []string{"member_id"}, data: [][]driver.Value{{c.st.ownerMemberID}}}, nil
	case strings.Contains(query, "FROM members"):
		id := args[0].Value.(string)
		row, ok := c.st.memberRows[id]
		if !ok {
			return &enrollStubRows{cols: make([]string, 13)}, nil
		}
		return &enrollStubRows{cols: make([]string, 13), data: [][]driver.Value{row}}, nil
	}
	return &enrollStubRows{}, nil
}

func (c *enrollStubConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	switch {
	case strings.Contains(query, "INSERT INTO members"):
		c.st.insertedMember = true
	case strings.Contains(query, "INSERT INTO trusted_devices"):
		c.st.insertedDevice = args[1].Value.(string)
	}
	return driver.RowsAffected(1), nil
}

func newEnrollStubStore(t *testing.T, st *enrollStubState) *MySQLStore {
	t.Helper()
	name := fmt.Sprintf("store_enroll_stub_%d", enrollStubCounter.Add(1))
	sql.Register(name, &enrollStubDriver{st: st})
	db, err := sql.Open(name, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return NewMySQLStore(db)
}

func memberStubRow(id, handle, name string) []driver.Value {
	now := time.Now().UTC()
	return []driver.Value{id, "human", handle, name, nil, "active", nil, nil, nil, nil, now, now, nil}
}

func TestEnrollDeviceFromAdminInviteSingleUserResolution(t *testing.T) {
	in := EnrollInput{CodeHash: "hash", PublicKey: "pk", DeviceLabel: "Work Mac", Platform: model.DevicePlatform("macos")}

	t.Run("uses explicit target_member_id", func(t *testing.T) {
		st := &enrollStubState{
			targetMemberID: "mem-target",
			issuedBy:       "mem-owner",
			memberRows:     map[string][]driver.Value{"mem-target": memberStubRow("mem-target", "toyo", "Toyo")},
		}
		res, err := newEnrollStubStore(t, st).EnrollDeviceFromAdminInvite(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		if res.Member.ID != "mem-target" || st.insertedDevice != "mem-target" || st.insertedMember {
			t.Fatalf("unexpected result: member=%s deviceOwner=%s insertedMember=%v", res.Member.ID, st.insertedDevice, st.insertedMember)
		}
		if res.Device.LastSeenAt == nil {
			t.Fatal("expected enrolled device LastSeenAt to be initialized")
		}
	})

	t.Run("falls back to issued_by when target_member_id is null", func(t *testing.T) {
		st := &enrollStubState{
			targetMemberID: nil,
			issuedBy:       "mem-issuer",
			memberRows:     map[string][]driver.Value{"mem-issuer": memberStubRow("mem-issuer", "toyo", "Toyo")},
		}
		res, err := newEnrollStubStore(t, st).EnrollDeviceFromAdminInvite(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		if res.Member.ID != "mem-issuer" || st.insertedMember {
			t.Fatalf("unexpected result: member=%s insertedMember=%v", res.Member.ID, st.insertedMember)
		}
	})

	t.Run("falls back to company owner when target and issuer are empty", func(t *testing.T) {
		st := &enrollStubState{
			targetMemberID: nil,
			issuedBy:       nil,
			ownerMemberID:  "mem-owner",
			memberRows:     map[string][]driver.Value{"mem-owner": memberStubRow("mem-owner", "toyo", "Toyo")},
		}
		res, err := newEnrollStubStore(t, st).EnrollDeviceFromAdminInvite(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		if res.Member.ID != "mem-owner" || st.insertedMember {
			t.Fatalf("unexpected result: member=%s insertedMember=%v", res.Member.ID, st.insertedMember)
		}
	})

	t.Run("enrolls ios device bound to single owner without duplicate member", func(t *testing.T) {
		iosIn := EnrollInput{
			CodeHash:    "hash",
			PublicKey:   "pk-ios",
			DeviceLabel: "Toyo's iPhone Duo",
			Platform:    model.DevicePlatformIOS,
		}
		st := &enrollStubState{
			targetMemberID: nil,
			issuedBy:       nil,
			ownerMemberID:  "mem-toyo",
			memberRows:     map[string][]driver.Value{"mem-toyo": memberStubRow("mem-toyo", "toyo", "Toyo")},
		}
		res, err := newEnrollStubStore(t, st).EnrollDeviceFromAdminInvite(context.Background(), iosIn)
		if err != nil {
			t.Fatal(err)
		}
		if res.Member.ID != "mem-toyo" || res.Device.Platform != model.DevicePlatformIOS || res.Device.DeviceLabel != "Toyo's iPhone Duo" || st.insertedMember {
			t.Fatalf("unexpected iOS enroll result: member=%+v device=%+v insertedMember=%v", res.Member, res.Device, st.insertedMember)
		}
	})

	t.Run("returns error instead of creating phantom member when no owner exists", func(t *testing.T) {
		st := &enrollStubState{
			targetMemberID: nil,
			issuedBy:       nil,
			ownerMemberID:  "",
			memberRows:     map[string][]driver.Value{},
		}
		if _, err := newEnrollStubStore(t, st).EnrollDeviceFromAdminInvite(context.Background(), in); err == nil {
			t.Fatal("expected error when no owner exists")
		}
		if st.insertedMember {
			t.Fatal("must never insert a new member during desktop enrollment")
		}
	})
}
