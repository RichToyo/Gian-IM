package webadmin

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/elliptic"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	v2mysql "github.com/RichToyo/Gian-IM/pkg/store/mysql"
	"github.com/RichToyo/Gian-IM/server/internal/db"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/push"
	"github.com/RichToyo/Gian-IM/server/internal/store"
	"github.com/RichToyo/Gian-IM/server/internal/webauth"
)

func TestMySQLAdminConsoleV1EndToEnd(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("GIAN_IM_TEST_MYSQL_DSN"))
	if dsn == "" {
		t.Skip("GIAN_IM_TEST_MYSQL_DSN not set; skipping real MySQL 8.0 webadmin integration test")
	}
	ctx := context.Background()
	conn, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer conn.Close()

	if err := db.Migrate(ctx, conn); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}
	v2Store := v2mysql.New(conn)
	if err := v2Store.Migrate(ctx); err != nil {
		t.Fatalf("v2 Migrate: %v", err)
	}
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS im_v2_attachments (
		id VARBINARY(255) PRIMARY KEY,
		conv VARBINARY(255) NOT NULL,
		uploader VARBINARY(255) NOT NULL,
		name VARCHAR(255) NOT NULL,
		mime VARCHAR(128) NOT NULL,
		size_bytes BIGINT NOT NULL,
		created_at DATETIME(3) NOT NULL,
		INDEX idx_im_v2_attachments_conv (conv, id),
		FOREIGN KEY (conv) REFERENCES im_v2_conversations(id) ON DELETE CASCADE
	) ENGINE=InnoDB`); err != nil {
		t.Fatalf("create im_v2_attachments: %v", err)
	}

	suffix := strings.ReplaceAll(time.Now().UTC().Format("150405.000000"), ".", "")
	companyID := "co_v1_" + suffix
	ownerID := "mem_owner_" + suffix
	deviceID := "dev_host_" + suffix
	botID := "mem_bot_" + suffix
	v2ChanID := "conv_v2_ch_" + suffix
	v2DMID := "conv_v2_dm_" + suffix
	v1ChanID := "conv_v1_ch_" + suffix
	now := time.Now().UTC().Truncate(time.Millisecond)

	// Seed company, owner, host device, bot with rich metadata, V1 & V2 conversations + attachments.
	mustExec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("exec %q: %v", query, err)
		}
	}
	mustExec(`INSERT INTO web_companies(id, name, normalized_name) VALUES(?,?,?)`, companyID, "AdminCo "+suffix, "adminco "+suffix)
	mustExec(`INSERT INTO members(id, kind, handle, display_name, status) VALUES(?, 'human', ?, 'Owner User', 'active')`, ownerID, "owner_"+suffix)
	mustExec(`INSERT INTO company_member_roles(company_id, member_id, role) VALUES(?, ?, 'Owner')`, companyID, ownerID)
	mustExec(`INSERT INTO trusted_devices(id, member_id, device_label, platform, public_key, status) VALUES(?, ?, 'Old Mac', 'macos', ?, 'active')`, deviceID, ownerID, "pk_"+suffix)
	mustExec(`INSERT INTO members(id, kind, handle, display_name, status, owner_member_id, host_device_id, host_label, metadata) VALUES(?, 'bot', ?, 'PA Bot', 'active', ?, ?, 'Old Mac', ?)`,
		botID, "bot_"+suffix, ownerID, deviceID, `{"dm_visibility":"private","look":{"kind":"emoji","value":"robot"},"avatar_url":"/avatars/pa.png"}`)

	// V1 channel + V1 membership.
	mustExec(`INSERT INTO conversations(id, kind, name, topic, discoverable, created_by_member_id, created_at, updated_at) VALUES(?, 'channel', ?, 'V1 topic', TRUE, ?, ?, ?)`,
		v1ChanID, "v1-general-"+suffix, ownerID, now, now)
	mustExec(`INSERT INTO admin_channel_companies(company_id, conversation_id) VALUES(?, ?)`, companyID, v1ChanID)
	mustExec(`INSERT INTO conversation_members(conversation_id, member_id, added_by_member_id, joined_at) VALUES(?, ?, ?, ?)`, v1ChanID, botID, ownerID, now)

	// V2 channel (heuristic test name) + V2 DM + V2 members + V2 messages + V2 attachments.
	v2Chan := c.Conversation{ID: v2ChanID, CompanyID: companyID, Kind: c.Channel, Name: "test-v2-chan", Topic: "V2 topic", Discoverable: true, CreatedAt: now, UpdatedAt: now}
	v2ChanData, _ := json.Marshal(v2Chan)
	mustExec(`INSERT INTO im_v2_conversations(id, company, dm_key, discoverable, data) VALUES(?, ?, NULL, TRUE, ?)`, v2ChanID, companyID, v2ChanData)
	v2DM := c.Conversation{ID: v2DMID, CompanyID: companyID, Kind: c.DM, DMKey: c.DMKey(ownerID, botID), CreatedAt: now, UpdatedAt: now}
	v2DMData, _ := json.Marshal(v2DM)
	mustExec(`INSERT INTO im_v2_conversations(id, company, dm_key, discoverable, data) VALUES(?, ?, ?, FALSE, ?)`, v2DMID, companyID, v2DM.DMKey, v2DMData)

	ownerV2Mem, _ := json.Marshal(c.Member{Actor: c.Actor{Kind: c.Human, ID: ownerID}, Role: c.Owner})
	botV2Mem, _ := json.Marshal(c.Member{Actor: c.Actor{Kind: c.Bot, ID: botID, HostID: deviceID}, Role: c.Participant})
	mustExec(`INSERT INTO im_v2_members(conv, id, data) VALUES(?, ?, ?), (?, ?, ?), (?, ?, ?)`,
		v2ChanID, ownerID, ownerV2Mem,
		v2ChanID, botID, botV2Mem,
		v2DMID, botID, botV2Mem,
	)

	attActiveID := "att_active_" + suffix
	attDeletedMsgID := "att_delmsg_" + suffix
	msgActive, _ := json.Marshal(c.Message{
		ID: "msg_a_" + suffix, ConversationID: v2ChanID, Sender: c.Actor{Kind: c.Human, ID: ownerID},
		Body: "hello", Attachments: []c.AttachmentRef{{ID: attActiveID, Name: "a.txt", ContentType: "text/plain", Size: 100}},
		Seq: 900001, CreatedAt: now,
	})
	deletedAt := now
	msgDeleted, _ := json.Marshal(c.Message{
		ID: "msg_d_" + suffix, ConversationID: v2ChanID, Sender: c.Actor{Kind: c.Human, ID: ownerID},
		Body: "gone", Attachments: []c.AttachmentRef{{ID: attDeletedMsgID, Name: "b.txt", ContentType: "text/plain", Size: 200}},
		DeletedAt: &deletedAt, Seq: 900002, CreatedAt: now,
	})
	mustExec(`INSERT INTO im_v2_messages(id, conv, sender, client_msg_id, seq, root_id, also_send, data) VALUES(?, ?, ?, ?, 900001, NULL, FALSE, ?), (?, ?, ?, ?, 900002, NULL, FALSE, ?)`,
		"msg_a_"+suffix, v2ChanID, ownerID, "c1_"+suffix, msgActive,
		"msg_d_"+suffix, v2ChanID, ownerID, "c2_"+suffix, msgDeleted,
	)
	mustExec(`INSERT INTO im_v2_attachments(id, conv, uploader, name, mime, size_bytes, created_at) VALUES(?, ?, ?, 'a.txt', 'text/plain', 100, ?), (?, ?, ?, 'b.txt', 'text/plain', 200, ?)`,
		attActiveID, v2ChanID, ownerID, now,
		attDeletedMsgID, v2ChanID, ownerID, now,
	)

	attRoot := t.TempDir()
	backupDir := filepath.Join(t.TempDir(), "backups")
	_ = os.WriteFile(filepath.Join(attRoot, attActiveID), bytes.Repeat([]byte("x"), 100), 0o600)
	_ = os.WriteFile(filepath.Join(attRoot, attDeletedMsgID), bytes.Repeat([]byte("y"), 200), 0o600)
	_ = os.WriteFile(filepath.Join(attRoot, "orphan_"+suffix), bytes.Repeat([]byte("z"), 50), 0o600)

	sqlBackend := NewSQLBackend(conn)
	sqlBackend.MySQLDSN = dsn
	sqlBackend.IsDeviceConnected = func(id string) bool { return id == deviceID }

	srv := NewServer(Deps{
		Backend: sqlBackend,
		Authenticate: func(*http.Request) (Identity, error) {
			return Identity{Authenticated: true, CompanyID: companyID, MemberID: ownerID, SessionID: "sess-1", Role: RoleOwner}, nil
		},
		CheckWrite:      func(*http.Request, Identity) error { return nil },
		VerifyTOTP:      func(context.Context, Identity, string) error { return nil },
		EncryptionKey:   DeriveEncryptionKey("mysql-integration-secret"),
		AttachmentRoot:  attRoot,
		BackupDir:       backupDir,
		BackupRetention: 14,
		LogBuffer:       NewLogBuffer(100),
	})

	doReq := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var reader io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			reader = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, reader)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. Server status with live MySQL ping & DB size.
	statusRec := doReq("GET", "/v1/web/admin/server/status", nil)
	requireStatus(t, statusRec, http.StatusOK)
	statusResp := decodeResponse[ServerStatusResponse](t, statusRec)
	if statusResp.Status != "ok" || statusResp.DB.Status != "ok" || statusResp.DB.SizeBytes <= 0 {
		t.Fatalf("unexpected MySQL server status: %+v", statusResp)
	}

	// 2. APNs PUT + metadata-only PUT + GET + local P-256 test.
	p8 := generateTestP8PEM(t, elliptic.P256())
	requireStatus(t, doReq("PUT", "/v1/web/admin/push/apns", UpdateAPNsRequest{
		TeamID: "MYSQLTEAM1", KeyID: "MYSQLKEY01", Topic: "com.gian.mysql", Environment: "sandbox", P8Key: &p8, TOTPCode: "123456",
	}), http.StatusOK)
	requireStatus(t, doReq("PUT", "/v1/web/admin/push/apns", UpdateAPNsRequest{
		TeamID: "MYSQLTEAM1", KeyID: "MYSQLKEY01", Topic: "com.gian.mysql.prod", Environment: "production", TOTPCode: "123456",
	}), http.StatusOK)
	apnsTest := decodeResponse[TestAPNsResponse](t, doReq("POST", "/v1/web/admin/push/apns/test", map[string]any{}))
	if !apnsTest.OK {
		t.Fatalf("MySQL APNs test failed: %+v", apnsTest)
	}

	// 3. Devices online + rename.
	devRec := doReq("GET", "/v1/web/admin/members/"+ownerID+"/devices", nil)
	requireStatus(t, devRec, http.StatusOK)
	devs := decodeResponse[DevicesResponse](t, devRec)
	if len(devs.Devices) != 1 || !devs.Devices[0].Online {
		t.Fatalf("expected online device: %+v", devs.Devices)
	}
	renamed := decodeResponse[DeviceResponse](t, doReq("PATCH", "/v1/web/admin/devices/"+deviceID, RenameDeviceRequest{Label: "Mac Mini M4"}))
	if renamed.Device.Label != "Mac Mini M4" || !renamed.Device.Online {
		t.Fatalf("rename device failed: %+v", renamed.Device)
	}

	// 4. Bot dm_visibility preserving existing metadata keys + V1+V2 conversation_count (3 distinct convs!).
	botsResp := decodeResponse[BotsResponse](t, doReq("GET", "/v1/web/admin/bots", nil))
	if len(botsResp.Bots) != 1 || botsResp.Bots[0].ConversationCount != 3 || botsResp.Bots[0].DMVisibility != "private" || botsResp.Bots[0].HostLabel != "Mac Mini M4" {
		t.Fatalf("unexpected MySQL bot list: %+v", botsResp.Bots)
	}
	visResp := decodeResponse[BotResponse](t, doReq("PATCH", "/v1/web/admin/bots/"+botID+"/dm-visibility", DMVisibilityRequest{DMVisibility: "public"}))
	if visResp.Bot.DMVisibility != "public" {
		t.Fatalf("dm_visibility update failed: %+v", visResp.Bot)
	}
	// Verify other metadata keys (look, avatar_url) were preserved in MySQL!
	var rawMeta string
	if err := conn.QueryRowContext(ctx, "SELECT metadata FROM members WHERE id=?", botID).Scan(&rawMeta); err != nil {
		t.Fatal(err)
	}
	var parsedMeta map[string]any
	if err := json.Unmarshal([]byte(rawMeta), &parsedMeta); err != nil {
		t.Fatal(err)
	}
	if parsedMeta["dm_visibility"] != "public" || parsedMeta["look"] == nil || parsedMeta["avatar_url"] != "/avatars/pa.png" {
		t.Fatalf("metadata keys lost on dm_visibility update: %s", rawMeta)
	}

	// 5. V2 + V1 conversations overview, is_test override, archive, and delete on V2!
	convs := decodeResponse[AdminConversationsResponse](t, doReq("GET", "/v1/web/admin/conversations?kind=all", nil))
	byID := map[string]ConversationSummary{}
	for _, item := range convs.Conversations {
		byID[item.ID] = item
	}
	if _, ok := byID[v1ChanID]; !ok {
		t.Fatalf("missing V1 channel %s in conversations", v1ChanID)
	}
	v2Summary, ok := byID[v2ChanID]
	if !ok || !v2Summary.IsTest || v2Summary.MemberCount != 2 || v2Summary.MessageCount != 2 || v2Summary.AttachmentBytes != 300 {
		t.Fatalf("unexpected V2 channel summary: %+v", v2Summary)
	}
	if _, ok := byID[v2DMID]; !ok {
		t.Fatalf("missing V2 DM %s in conversations", v2DMID)
	}
	falseVal := false
	patchedV2 := decodeResponse[ConversationResponse](t, doReq("PATCH", "/v1/web/admin/channels/"+v2ChanID, UpdateConversationRequest{IsTest: &falseVal}))
	if patchedV2.Conversation.IsTest {
		t.Fatalf("V2 is_test override failed: %+v", patchedV2.Conversation)
	}
	archivedV2 := decodeResponse[ArchiveChannelResponse](t, doReq("POST", "/v1/web/admin/channels/"+v2ChanID+"/archive", map[string]any{}))
	if archivedV2.Conversation.ArchivedAt == nil {
		t.Fatal("V2 archive failed")
	}
	// Restore before storage check so attActiveID stays active and attDeletedMsgID stays archived_or_deleted!
	restoredV2 := decodeResponse[ArchiveChannelResponse](t, doReq("POST", "/v1/web/admin/channels/"+v2ChanID+"/archive", map[string]any{}))
	if restoredV2.Conversation.ArchivedAt != nil {
		t.Fatal("V2 unarchive failed")
	}

	// 6. Storage breakdown & cleanup against MySQL V2 attachments.
	storage := decodeResponse[StorageResponse](t, doReq("GET", "/v1/web/admin/storage", nil))
	if storage.TotalBytes != 350 {
		t.Fatalf("MySQL storage total_bytes=%d want=350 (%+v)", storage.TotalBytes, storage)
	}
	cleanup := decodeResponse[StorageCleanupResponse](t, doReq("POST", "/v1/web/admin/storage/cleanup", StorageCleanupRequest{
		Categories: []string{StorageCategoryOrphanFiles, StorageCategoryArchivedOrDeleted},
	}))
	if cleanup.ReclaimedBytes != 250 || cleanup.DeletedFiles != 2 {
		t.Fatalf("MySQL storage cleanup=%+v", cleanup)
	}

	// Delete V2 channel cleanly.
	requireStatus(t, doReq("DELETE", "/v1/web/admin/channels/"+v2ChanID, DeleteChannelRequest{TOTPCode: "123456", ConfirmName: "test-v2-chan"}), http.StatusOK)

	// 7. Backup creation on real MySQL (pure-Go fallback or mysqldump) produces valid gzipped SQL.
	backupRec := doReq("POST", "/v1/web/admin/backups", map[string]any{})
	requireStatus(t, backupRec, http.StatusCreated)
	backupResp := decodeResponse[BackupResponse](t, backupRec)
	fh, err := os.Open(filepath.Join(backupDir, backupResp.Backup.Filename))
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(fh)
	if err != nil {
		fh.Close()
		t.Fatal(err)
	}
	dumpBytes, err := io.ReadAll(gz)
	gz.Close()
	fh.Close()
	if err != nil || !strings.Contains(string(dumpBytes), "CREATE TABLE") {
		t.Fatalf("MySQL backup missing CREATE TABLE: err=%v len=%d", err, len(dumpBytes))
	}

	// 8. MySQL webauth UpdatePassword keeps current session and revokes other sessions.
	webStore := webauth.NewMySQLStore(conn)
	passHash, err := webauth.HashPassword("mysql-initial-password-123")
	if err != nil {
		t.Fatal(err)
	}
	identID := "wid_" + suffix
	mustExec(`INSERT INTO web_identities(id, company_id, member_id, role, identifier, normalized_identifier, display_name, handle, password_hash) VALUES(?, ?, ?, 'owner', '', '', 'Owner User', ?, ?)`,
		identID, companyID, ownerID, "owner_"+suffix, passHash)
	s1 := "ws_keep_" + suffix
	s2 := "ws_drop_" + suffix
	exp := now.Add(time.Hour)
	mustExec(`INSERT INTO web_sessions(id, identity_id, token_hash, csrf_hash, restricted, created_at, last_active_at, expires_at, absolute_expires_at) VALUES(?, ?, ?, ?, FALSE, ?, ?, ?, ?), (?, ?, ?, ?, FALSE, ?, ?, ?, ?)`,
		s1, identID, webauth.HashToken(s1), webauth.HashToken(s1), now, now, exp, exp,
		s2, identID, webauth.HashToken(s2), webauth.HashToken(s2), now, now, exp, exp,
	)
	newHash, err := webauth.HashPassword("mysql-updated-password-456")
	if err != nil {
		t.Fatal(err)
	}
	if err := webStore.UpdatePassword(ctx, identID, newHash, s1, now); err != nil {
		t.Fatalf("webStore.UpdatePassword: %v", err)
	}
	if _, _, err := webStore.GetSession(ctx, webauth.HashToken(s1), now, false); err != nil {
		t.Fatalf("kept session failed: %v", err)
	}
	if _, _, err := webStore.GetSession(ctx, webauth.HashToken(s2), now, false); err != webauth.ErrSessionRevoked {
		t.Fatalf("other session err=%v want ErrSessionRevoked", err)
	}

	// 9. iOS push token persistence (migration 013), real HTTP/2 APNs test delivery, and revoke cleanup.
	iosDeviceID := "dev_ios_" + suffix
	mustExec(`INSERT INTO trusted_devices(id, member_id, device_label, platform, public_key, status) VALUES(?, ?, "Toyo's iPhone Duo", 'ios', ?, 'active')`, iosDeviceID, ownerID, "pk_ios_"+suffix)
	v1MySQL := store.NewMySQLStore(conn)
	iosHexToken := strings.Repeat("a1", 32)
	if err := v1MySQL.UpsertDevicePushToken(ctx, model.DevicePushToken{
		DeviceID:    iosDeviceID,
		MemberID:    ownerID,
		Platform:    "ios",
		Token:       iosHexToken,
		Environment: "production",
		BundleID:    "com.gian.mysql.prod",
		UpdatedAt:   model.NewTimestamp(now),
	}); err != nil {
		t.Fatalf("UpsertDevicePushToken: %v", err)
	}

	var gotHTTP2 int
	apnsMock := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHTTP2 = r.ProtoMajor
		w.WriteHeader(http.StatusOK)
	}))
	apnsMock.EnableHTTP2 = true
	apnsMock.StartTLS()
	defer apnsMock.Close()

	srv.deps.APNsSender = push.NewSender(push.SenderOptions{
		HTTPClient:        apnsMock.Client(),
		ProductionBaseURL: apnsMock.URL,
		SandboxBaseURL:    apnsMock.URL,
		EncryptionKey:     DeriveEncryptionKey("mysql-integration-secret"),
	})
	srv.deps.LookupPushTokens = func(ctx context.Context, _ string, devID string) ([]model.DevicePushToken, error) {
		return v1MySQL.ListActivePushTokens(ctx, devID)
	}
	srv.deps.PrunePushToken = func(ctx context.Context, tok string) error {
		return v1MySQL.DeleteDevicePushTokenByValue(ctx, tok)
	}

	realTest := decodeResponse[TestAPNsResponse](t, doReq("POST", "/v1/web/admin/push/apns/test", TestAPNsRequest{DeviceID: &iosDeviceID}))
	if !realTest.OK || gotHTTP2 != 2 {
		t.Fatalf("expected real HTTP/2 APNs delivery: resp=%+v proto=%d", realTest, gotHTTP2)
	}
	afterAPNs := decodeResponse[APNsConfigResponse](t, doReq("GET", "/v1/web/admin/push/apns", nil))
	if afterAPNs.Stats24h.Sent != 1 {
		t.Fatalf("expected stats_24h.sent=1 in MySQL, got %+v", afterAPNs.Stats24h)
	}

	// Revoking iOS device via admin endpoint removes its device_push_tokens row automatically.
	requireStatus(t, doReq("POST", "/v1/web/admin/devices/"+iosDeviceID+"/revoke", map[string]any{}), http.StatusOK)
	remaining, err := v1MySQL.ListActivePushTokens(ctx, iosDeviceID)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("expected 0 push tokens after revoke, got %+v err=%v", remaining, err)
	}
	var rawTokenCount int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM device_push_tokens WHERE device_id=?", iosDeviceID).Scan(&rawTokenCount); err != nil || rawTokenCount != 0 {
		t.Fatalf("expected device_push_tokens row deleted on revoke, count=%d err=%v", rawTokenCount, err)
	}
}

func TestMySQLOffboardBot(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("GIAN_IM_TEST_MYSQL_DSN"))
	if dsn == "" {
		t.Skip("GIAN_IM_TEST_MYSQL_DSN not set; skipping real MySQL 8.0 bot offboard integration test")
	}
	ctx := context.Background()
	conn, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer conn.Close()

	if err := db.Migrate(ctx, conn); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}

	suffix := strings.ReplaceAll(time.Now().UTC().Format("150405.000000"), ".", "")
	companyA := "co_bot_a_" + suffix
	companyB := "co_bot_b_" + suffix
	ownerA := "mem_owner_a_" + suffix
	ownerB := "mem_owner_b_" + suffix
	deviceA := "dev_bot_a_" + suffix
	deviceB := "dev_bot_b_" + suffix
	botA := "mem_bot_a_" + suffix
	botB := "mem_bot_b_" + suffix
	botAHandle := "bot_a_" + suffix
	botBHandle := "bot_b_" + suffix
	ownerAHandle := "owner_a_" + suffix

	mustExec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("exec %q: %v", query, err)
		}
	}

	mustExec(`INSERT INTO web_companies(id, name, normalized_name) VALUES(?,?,?),(?,?,?)`,
		companyA, "BotCo A "+suffix, "botco a "+suffix,
		companyB, "BotCo B "+suffix, "botco b "+suffix,
	)
	mustExec(`INSERT INTO members(id, kind, handle, display_name, status) VALUES(?, 'human', ?, 'Owner A', 'active'), (?, 'human', ?, 'Owner B', 'active')`,
		ownerA, ownerAHandle,
		ownerB, "owner_b_"+suffix,
	)
	mustExec(`INSERT INTO company_member_roles(company_id, member_id, role) VALUES(?, ?, 'Owner'), (?, ?, 'Owner')`,
		companyA, ownerA,
		companyB, ownerB,
	)
	mustExec(`INSERT INTO trusted_devices(id, member_id, device_label, platform, public_key, status) VALUES(?, ?, 'Host A', 'macos', ?, 'active'), (?, ?, 'Host B', 'macos', ?, 'active')`,
		deviceA, ownerA, "pk_a_"+suffix,
		deviceB, ownerB, "pk_b_"+suffix,
	)
	// Bots deliberately do NOT have rows in company_member_roles; they belong to their owner's company via owner_member_id.
	mustExec(`INSERT INTO members(id, kind, handle, display_name, status, owner_member_id, host_device_id, host_label) VALUES(?, 'bot', ?, 'PA Bot A', 'active', ?, ?, 'Host A'), (?, 'bot', ?, 'PA Bot B', 'active', ?, ?, 'Host B')`,
		botA, botAHandle, ownerA, deviceA,
		botB, botBHandle, ownerB, deviceB,
	)

	sqlBackend := NewSQLBackend(conn)
	srv := NewServer(Deps{
		Backend: sqlBackend,
		Authenticate: func(*http.Request) (Identity, error) {
			return Identity{Authenticated: true, CompanyID: companyA, MemberID: ownerA, SessionID: "sess-bot-1", Role: RoleOwner}, nil
		},
		CheckWrite: func(*http.Request, Identity) error { return nil },
		VerifyTOTP: func(context.Context, Identity, string) error { return nil },
	})

	doReq := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var reader io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			reader = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, reader)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. Cross-company bot offboard MUST return 404 NOT_FOUND and leave it active.
	requireStatus(t, doReq("POST", "/v1/web/admin/members/"+botB+"/offboard", OffboardRequest{
		TOTPCode:      "123456",
		ConfirmHandle: botBHandle,
	}), http.StatusNotFound)
	var botBStatus string
	if err := conn.QueryRowContext(ctx, `SELECT status FROM members WHERE id=?`, botB).Scan(&botBStatus); err != nil || botBStatus != "active" {
		t.Fatalf("cross-company bot status=%q err=%v want active", botBStatus, err)
	}

	// 2. Owner cannot offboard themselves (409 Conflict).
	requireStatus(t, doReq("POST", "/v1/web/admin/members/"+ownerA+"/offboard", OffboardRequest{
		TOTPCode:      "123456",
		ConfirmHandle: ownerAHandle,
	}), http.StatusConflict)

	// 3. Company bot offboard MUST return 200 OK, mark bot offboarded with offboarded_at, and record audit event.
	rec := doReq("POST", "/v1/web/admin/members/"+botA+"/offboard", OffboardRequest{
		TOTPCode:      "123456",
		ConfirmHandle: botAHandle,
	})
	requireStatus(t, rec, http.StatusOK)

	var botAStatus string
	var offboardedAt *time.Time
	if err := conn.QueryRowContext(ctx, `SELECT status, offboarded_at FROM members WHERE id=?`, botA).Scan(&botAStatus, &offboardedAt); err != nil {
		t.Fatalf("query offboarded bot: %v", err)
	}
	if botAStatus != "offboarded" || offboardedAt == nil {
		t.Fatalf("expected bot status=offboarded and non-nil offboarded_at, got status=%q offboarded_at=%v", botAStatus, offboardedAt)
	}

	// 4. ListBots reflects the offboarded status.
	botsResp := decodeResponse[BotsResponse](t, doReq("GET", "/v1/web/admin/bots", nil))
	if len(botsResp.Bots) != 1 || botsResp.Bots[0].Member.ID != botA || botsResp.Bots[0].Member.Status != "offboarded" {
		t.Fatalf("unexpected bots list after offboard: %+v", botsResp.Bots)
	}

	// 5. Audit log contains the successful member.offboarded event for botA.
	auditResp := decodeResponse[AuditResponse](t, doReq("GET", "/v1/web/admin/audit?action=member.offboarded", nil))
	foundAudit := false
	for _, ev := range auditResp.Events {
		if ev.Action == "member.offboarded" && ev.TargetType != nil && *ev.TargetType == "member" && ev.TargetID != nil && *ev.TargetID == botA && ev.Result == "success" {
			foundAudit = true
			break
		}
	}
	if !foundAudit {
		t.Fatalf("expected member.offboarded success audit event for %s, got %+v", botA, auditResp.Events)
	}

	// 6. Re-offboarding an already-offboarded bot returns 409 Conflict.
	requireStatus(t, doReq("POST", "/v1/web/admin/members/"+botA+"/offboard", OffboardRequest{
		TOTPCode:      "123456",
		ConfirmHandle: botAHandle,
	}), http.StatusConflict)
}
