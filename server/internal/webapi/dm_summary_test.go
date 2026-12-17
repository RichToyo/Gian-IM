package webapi

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/admin"
	"github.com/RichToyo/Gian-IM/server/internal/id"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/store"
)

func TestWebConversationDMAndSecuritySummaries(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	adminSvc := admin.NewService(st, nil)

	_, code, err := adminSvc.CreateNewHumanEnrollmentCode(ctx, "toyo", "Toyo", time.Hour, "test")
	if err != nil {
		t.Fatal(err)
	}
	res, err := st.EnrollDevice(ctx, store.EnrollInput{
		CodeHash:    id.HashEnrollmentCode(code),
		PublicKey:   "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		DeviceLabel: "Work Gian",
		Platform:    model.DevicePlatformMacOS,
	})
	if err != nil {
		t.Fatal(err)
	}
	humanID := res.Member.ID
	devID := res.Device.ID

	bot, _, err := st.OnboardBot(ctx, store.OnboardBotInput{
		OwnerMemberID: humanID,
		HostDeviceID:  devID,
		Handle:        "tab-router",
		DisplayName:   "Tab Router",
		HostLabel:     "Work Gian",
		Metadata:      json.RawMessage(`{"look":{"kind":"image","dataUrl":"data:image/png;base64,AAAA"}}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	dmConv, _, _, err := st.GetOrCreateDM(ctx, humanID, bot.ID)
	if err != nil {
		t.Fatal(err)
	}

	secKey := "security:" + humanID
	secSummary := webConversation(model.Conversation{
		ID:    "conv_sec",
		Kind:  model.ConversationKindDM,
		DMKey: &secKey,
	})
	if !secSummary.IsSecurity {
		t.Fatalf("expected security DM to have is_security=true")
	}
	if secSummary.Name == nil || *secSummary.Name != "Gian Security" {
		t.Fatalf("expected security DM name=Gian Security, got %v", secSummary.Name)
	}
	if secSummary.DMKey == nil || *secSummary.DMKey != secKey {
		t.Fatalf("expected security DM dm_key=%q, got %v", secKey, secSummary.DMKey)
	}
	if secSummary.Peer != nil {
		t.Fatalf("expected security DM peer=nil, got %+v", secSummary.Peer)
	}

	mux := http.NewServeMux()
	Register(mux, Deps{
		Store: st,
		MemberIDFromContext: func(ctx context.Context) (string, bool) {
			v, ok := ctx.Value(webTestContextKey{}).(string)
			return v, ok
		},
		IsDeviceConnected: func(deviceID string) bool {
			return deviceID == devID
		},
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/web/conversations", nil)
	req = req.WithContext(context.WithValue(req.Context(), webTestContextKey{}, humanID))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list conversations: %d %s", rec.Code, rec.Body.String())
	}
	var listResp ConversationsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Conversations) != 1 {
		t.Fatalf("expected 1 conversation, got %d", len(listResp.Conversations))
	}
	got := listResp.Conversations[0]
	if got.ID != dmConv.ID {
		t.Fatalf("got conv %q, want %q", got.ID, dmConv.ID)
	}
	if got.IsSecurity {
		t.Fatalf("bot DM must not be marked is_security")
	}
	if got.Name != nil {
		t.Fatalf("bot DM must not default name to Gian Security, got %q", *got.Name)
	}
	if got.Peer == nil {
		t.Fatalf("expected bot DM peer to be populated")
	}
	if got.Peer.ID != bot.ID || got.Peer.DisplayName != "Tab Router" || got.Peer.Handle != "tab-router" || got.Peer.Kind != "bot" {
		t.Fatalf("unexpected bot DM peer: %+v", got.Peer)
	}
	if got.Peer.Presence != "online" {
		t.Fatalf("expected bot DM peer presence=online, got %q", got.Peer.Presence)
	}
	if !strings.Contains(string(got.Peer.Metadata), `"dataUrl"`) {
		t.Fatalf("expected bot DM peer metadata.look to be preserved, got %s", string(got.Peer.Metadata))
	}

	getReq := httptest.NewRequest(http.MethodGet, "/v1/web/conversations/"+dmConv.ID, nil)
	getReq = getReq.WithContext(context.WithValue(getReq.Context(), webTestContextKey{}, humanID))
	getRec := httptest.NewRecorder()
	mux.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("get conversation: %d %s", getRec.Code, getRec.Body.String())
	}
	var getResp ConversationResponse
	if err := json.Unmarshal(getRec.Body.Bytes(), &getResp); err != nil {
		t.Fatal(err)
	}
	if getResp.Conversation.Peer == nil || getResp.Conversation.Peer.ID != bot.ID {
		t.Fatalf("expected getConversation peer=%s, got %+v", bot.ID, getResp.Conversation.Peer)
	}
	if len(getResp.Members) != 2 {
		t.Fatalf("expected 2 members in getConversation, got %d", len(getResp.Members))
	}
}

type stubMembersDriver struct {
	queries *[]string
}

func (d *stubMembersDriver) Open(string) (driver.Conn, error) {
	return &stubMembersConn{queries: d.queries}, nil
}

type stubMembersConn struct {
	queries *[]string
}

func (c *stubMembersConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c *stubMembersConn) Close() error                        { return nil }
func (c *stubMembersConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }

func (c *stubMembersConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	*c.queries = append(*c.queries, query)
	tLater := time.Date(2026, 12, 17, 12, 2, 0, 0, time.UTC)
	tEarlier := time.Date(2026, 12, 17, 12, 1, 0, 0, time.UTC)
	cols := []string{
		"id", "kind", "handle", "display_name", "avatar_url", "status",
		"owner_member_id", "host_device_id", "host_label", "metadata",
		"created_at", "updated_at", "offboarded_at", "role",
	}
	rows := [][]driver.Value{
		{"mem_b", "bot", "bot-b", "Bot B", nil, "active", "mem_a", "dev_1", "Host", []byte(`{"look":{"kind":"image","dataUrl":"data:image/png;base64,BBBB"}}`), tLater, tLater, nil, nil},
		{"mem_a", "human", "toyo", "Toyo", nil, "active", nil, nil, nil, nil, tEarlier, tEarlier, nil, "owner"},
	}
	return &stubMembersRows{cols: cols, rows: rows}, nil
}

type stubMembersRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (r *stubMembersRows) Columns() []string { return r.cols }
func (r *stubMembersRows) Close() error      { return nil }
func (r *stubMembersRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

func TestListMembersSQLAvoidsOrderByFilesortAndSortsInGo(t *testing.T) {
	var queries []string
	driverName := "webapi_members_no_orderby_stub"
	sql.Register(driverName, &stubMembersDriver{queries: &queries})
	db, err := sql.Open(driverName, "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	s := &messagingServer{deps: Deps{DB: db}}
	members, roles, err := s.listMembersSQL(context.Background(), "comp_1", store.ListMembersFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(queries) != 1 {
		t.Fatalf("expected 1 query, got %d", len(queries))
	}
	if strings.Contains(strings.ToUpper(queries[0]), "ORDER BY") {
		t.Fatalf("listMembersSQL must not use SQL ORDER BY on JSON metadata: %s", queries[0])
	}
	if len(members) != 2 || members[0].ID != "mem_a" || members[1].ID != "mem_b" {
		t.Fatalf("expected members sorted by created_at ASC in Go, got %+v", members)
	}
	if roles["mem_a"] == nil || *roles["mem_a"] != "owner" {
		t.Fatalf("expected mem_a role=owner, got %+v", roles["mem_a"])
	}
}
