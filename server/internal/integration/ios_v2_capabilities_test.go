package integration

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	v2store "github.com/RichToyo/Gian-IM/pkg/store"
	v2mysql "github.com/RichToyo/Gian-IM/pkg/store/mysql"
	"github.com/RichToyo/Gian-IM/server/internal/admin"
	"github.com/RichToyo/Gian-IM/server/internal/api"
	"github.com/RichToyo/Gian-IM/server/internal/auth"
	"github.com/RichToyo/Gian-IM/server/internal/db"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/push"
	"github.com/RichToyo/Gian-IM/server/internal/store"
	"github.com/RichToyo/Gian-IM/server/internal/v2bridge"
	"github.com/RichToyo/Gian-IM/server/internal/webadmin"
	"github.com/RichToyo/Gian-IM/server/internal/ws"
	"github.com/gorilla/websocket"
)

type sqlPushConfigAdapter struct {
	backend *webadmin.SQLBackend
}

func (a *sqlPushConfigAdapter) LoadAPNsCredentials(ctx context.Context, companyID string) (push.APNsCredentials, bool, error) {
	cfg, _, err := a.backend.GetAPNsConfig(ctx, companyID)
	if err != nil {
		return push.APNsCredentials{}, false, err
	}
	if !cfg.Configured || len(cfg.P8KeyEnc) == 0 {
		return push.APNsCredentials{}, false, nil
	}
	return push.APNsCredentials{
		CompanyID:   companyID,
		TeamID:      cfg.TeamID,
		KeyID:       cfg.KeyID,
		Topic:       cfg.Topic,
		Environment: cfg.Environment,
		P8KeyEnc:    cfg.P8KeyEnc,
	}, true, nil
}

func (a *sqlPushConfigAdapter) RecordAPNsDelivery(ctx context.Context, companyID string, deviceID *string, status, detail string, at time.Time) error {
	return a.backend.RecordAPNsDelivery(ctx, companyID, deviceID, status, detail, at)
}

type integrationMemberReader struct {
	v2 v2store.Store
	v1 store.Store
}

func (r *integrationMemberReader) ListConversationMembers(ctx context.Context, convID string) ([]c.Member, error) {
	return r.v2.ListMembers(ctx, convID)
}

func (r *integrationMemberReader) ResolveSenderName(ctx context.Context, memberID string) string {
	members, err := r.v1.ListMembers(ctx, store.ListMembersFilter{})
	if err == nil {
		for _, m := range members {
			if m.ID == memberID {
				if m.DisplayName != "" {
					return m.DisplayName
				}
				return m.Handle
			}
		}
	}
	return memberID
}

func TestGianIOSV2Capabilities_MySQL8(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("GIAN_IM_TEST_MYSQL_DSN"))
	if dsn == "" {
		t.Skip("GIAN_IM_TEST_MYSQL_DSN not set; skipping real MySQL 8.0 Gian iOS V2 integration test")
	}
	ctx := t.Context()
	sqlDB, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("connect MySQL 8.0: %v", err)
	}
	defer sqlDB.Close()

	resetAllMySQLTables(t, ctx, sqlDB)
	defer resetAllMySQLTables(t, context.Background(), sqlDB)
	if err := db.Migrate(ctx, sqlDB); err != nil {
		t.Fatalf("V1 db.Migrate: %v", err)
	}

	companyID := "co_ios_v2_e2e"
	if _, err := sqlDB.ExecContext(ctx,
		`INSERT INTO web_companies (id, name, normalized_name, allow_registration) VALUES (?, 'Toyo Inc', 'toyo inc', TRUE)`,
		companyID,
	); err != nil {
		t.Fatalf("insert web_companies: %v", err)
	}

	v2ms := v2mysql.New(sqlDB)
	if err := v2ms.Migrate(ctx); err != nil {
		t.Fatalf("V2 Migrate: %v", err)
	}
	v1Store := store.NewMySQLStore(sqlDB)
	adminBackend := webadmin.NewSQLBackend(sqlDB)
	encKey := webadmin.DeriveEncryptionKey("e2e-apns-secret")

	// Capture HTTP/2 APNs deliveries on an embedded TLS HTTP/2 mock server.
	var (
		apnsMu       sync.Mutex
		apnsPayloads []push.APNsPayload
		apnsDone     = make(chan push.APNsPayload, 8)
	)
	apnsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p push.APNsPayload
		_ = json.NewDecoder(r.Body).Decode(&p)
		apnsMu.Lock()
		apnsPayloads = append(apnsPayloads, p)
		apnsMu.Unlock()
		apnsDone <- p
		w.WriteHeader(http.StatusOK)
	}))
	apnsSrv.EnableHTTP2 = true
	apnsSrv.StartTLS()
	defer apnsSrv.Close()

	sender := push.NewSender(push.SenderOptions{
		HTTPClient:        apnsSrv.Client(),
		ProductionBaseURL: apnsSrv.URL,
		SandboxBaseURL:    apnsSrv.URL,
		EncryptionKey:     encKey,
	})
	dispatcher := push.NewDispatcher(push.DispatcherOptions{
		Sender:  sender,
		Tokens:  v1Store,
		Configs: &sqlPushConfigAdapter{backend: adminBackend},
		Members: &integrationMemberReader{v2: v2ms, v1: v1Store},
	})
	defer dispatcher.Stop()

	hub := ws.NewHub(v1Store, 30*time.Second)
	verifier := auth.NewVerifier(v1Store)
	adminSvc := admin.NewService(v1Store, hub)
	apiSrv := api.NewServer(v1Store, verifier, hub, api.Options{EnrollRateLimitMax: 100})

	mux := http.NewServeMux()
	apiSrv.RegisterRoutes(mux)
	if err := v2bridge.RegisterWithOptions(ctx, mux, sqlDB, verifier, nil, v2bridge.Options{
		Store:            v2ms,
		OnMessageCreated: dispatcher.Enqueue,
		OnWSConnect: func(deviceID, memberID, platform string) func() {
			return hub.TrackConnection(deviceID, memberID, model.DevicePlatform(platform))
		},
	}); err != nil {
		t.Fatalf("register V2: %v", err)
	}

	ts := httptest.NewServer(mux)
	defer ts.Close()

	enroll := func(code, label, platform string) *testClient {
		t.Helper()
		pub, priv, _ := ed25519.GenerateKey(rand.Reader)
		pubB64 := base64.RawURLEncoding.EncodeToString(pub)
		raw, _ := json.Marshal(map[string]any{
			"enrollment_code": code,
			"public_key":      pubB64,
			"device_label":    label,
			"platform":        platform,
		})
		resp, err := http.Post(ts.URL+"/v1/enroll", "application/json", bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		mustStatus(t, resp, body, http.StatusCreated)
		var out struct {
			DeviceID string `json:"device_id"`
			MemberID string `json:"member_id"`
		}
		_ = json.Unmarshal(body, &out)
		return &testClient{t: t, baseURL: ts.URL, http: ts.Client(), deviceID: out.DeviceID, memberID: out.MemberID, pubKey: pubB64, privKey: priv}
	}

	// 1. Enroll Mac Host + iOS device bound to single Owner (@toyo).
	_, macCode, _ := adminSvc.CreateNewHumanEnrollmentCode(ctx, "toyo", "Toyo", 0, "test")
	macHost := enroll(macCode, "Mac Studio", "macos")
	_, iosCode, _ := adminSvc.CreateExistingHumanEnrollmentCode(ctx, macHost.memberID, 0, "test")
	iosClient := enroll(iosCode, "Toyo's iPhone Duo", "ios")
	if iosClient.memberID != macHost.memberID {
		t.Fatalf("iOS device created duplicate member: %s vs %s", iosClient.memberID, macHost.memberID)
	}

	// Configure APNs in MySQL via webadmin.Server (encrypts .p8 with AES-256-GCM).
	p8Key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(p8Key)
	p8PEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))

	adminSrv := webadmin.NewServer(webadmin.Deps{
		Backend:       adminBackend,
		EncryptionKey: encKey,
		Authenticate: func(*http.Request) (webadmin.Identity, error) {
			return webadmin.Identity{Authenticated: true, CompanyID: companyID, MemberID: macHost.memberID, SessionID: "s1", Role: webadmin.RoleOwner}, nil
		},
		CheckWrite: func(*http.Request, webadmin.Identity) error { return nil },
		VerifyTOTP: func(context.Context, webadmin.Identity, string) error { return nil },
	})
	putBody, _ := json.Marshal(webadmin.UpdateAPNsRequest{
		TeamID: "TEAMIOS001", KeyID: "KEYIOS0001", Topic: "com.gian.ios", Environment: "production", P8Key: &p8PEM, TOTPCode: "123456",
	})
	putRec := httptest.NewRecorder()
	adminSrv.ServeHTTP(putRec, httptest.NewRequest(http.MethodPut, "/v1/web/admin/push/apns", bytes.NewReader(putBody)))
	if putRec.Code != http.StatusOK {
		t.Fatalf("configure APNs: status=%d body=%s", putRec.Code, putRec.Body.String())
	}

	// Onboard a bot on Mac Host.
	resp, raw := macHost.doSigned(http.MethodPost, "/v1/bots", map[string]any{"handle": "pa_bot", "display_name": "PA Bot"})
	mustStatus(t, resp, raw, http.StatusCreated)
	var botOut struct {
		Bot model.Member `json:"bot"`
	}
	_ = json.Unmarshal(raw, &botOut)
	botID := botOut.Bot.ID

	// Register iOS push token.
	iosToken := strings.Repeat("5a", 32)
	resp, raw = iosClient.doSigned(http.MethodPost, "/v1/devices/push-token", map[string]any{
		"token":       iosToken,
		"environment": "production",
		"bundle_id":   "com.gian.ios",
	})
	mustStatus(t, resp, raw, http.StatusOK)

	// Connect both iOS and Mac Host to /v2/ws -> verify GET /v1/members online flags!
	dialV2WS := func(tc *testClient) *websocket.Conn {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v2/ws", nil)
		if err := auth.SignRequest(req, tc.deviceID, tc.privKey, nil, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/v2/ws", req.Header)
		if err != nil {
			t.Fatalf("dial /v2/ws: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	iosWS := dialV2WS(iosClient)
	macWS := dialV2WS(macHost)
	defer macWS.Close()

	resp, raw = iosClient.doSigned(http.MethodGet, "/v1/members", nil)
	mustStatus(t, resp, raw, http.StatusOK)
	var memList struct {
		Members []model.Member `json:"members"`
	}
	_ = json.Unmarshal(raw, &memList)
	onlineByID := map[string]bool{}
	for _, m := range memList.Members {
		onlineByID[m.ID] = m.Online
	}
	if !onlineByID[macHost.memberID] || !onlineByID[botID] {
		t.Fatalf("expected both owner and bot online via /v2/ws: %+v", onlineByID)
	}

	// Create V2 DM between Owner and PA Bot.
	dmBody, _ := json.Marshal(c.GetOrCreateDMCmd{
		OpID: "dm-1", Actor: c.Actor{Kind: c.Human, ID: macHost.memberID}, PeerMemberID: botID,
	})
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v2/conversations/dm", bytes.NewReader(dmBody))
	req.Header.Set("Content-Type", "application/json")
	_ = auth.SignRequest(req, iosClient.deviceID, iosClient.privKey, dmBody, time.Now().UTC())
	dmResp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var dmConv c.Conversation
	_ = json.NewDecoder(dmResp.Body).Decode(&dmConv)
	dmResp.Body.Close()

	// Bot signals "working" over POST /v2/conversations/{id}/working -> iOS /v2/ws receives working.updated!
	workBody, _ := json.Marshal(map[string]any{
		"actor_id": botID,
		"phase":    "working",
		"label":    "Drafting report",
	})
	workReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v2/conversations/"+dmConv.ID+"/working", bytes.NewReader(workBody))
	workReq.Header.Set("Content-Type", "application/json")
	_ = auth.SignRequest(workReq, macHost.deviceID, macHost.privKey, workBody, time.Now().UTC())
	workResp, err := ts.Client().Do(workReq)
	if err != nil || workResp.StatusCode != http.StatusOK {
		t.Fatalf("POST working failed: err=%v resp=%+v", err, workResp)
	}
	workResp.Body.Close()

	// Drain until working.updated arrives on iOS WS.
	sawWorking := false
	_ = iosWS.SetReadDeadline(time.Now().Add(3 * time.Second))
	for !sawWorking {
		var frame map[string]any
		if err := iosWS.ReadJSON(&frame); err != nil {
			t.Fatalf("expected working.updated on iosWS: %v", err)
		}
		if frame["type"] == "working.updated" && frame["actor_id"] == botID && frame["phase"] == "working" {
			sawWorking = true
		}
	}

	// Bot sends root message + thread reply via POST /v2/conversations/{id}/messages (as bot).
	sendAsBot := func(clientMsgID, rootID, bodyText string) c.Message {
		t.Helper()
		b, _ := json.Marshal(c.SendMessageCmd{
			ClientMsgID: clientMsgID,
			RootID:      rootID,
			Body:        bodyText,
		})
		r, _ := http.NewRequest(http.MethodPost, ts.URL+"/v2/conversations/"+dmConv.ID+"/messages", bytes.NewReader(b))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(c.HeaderAsBotID, botID)
		_ = auth.SignRequest(r, macHost.deviceID, macHost.privKey, b, time.Now().UTC())
		res, err := ts.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		rawResp, _ := io.ReadAll(res.Body)
		res.Body.Close()
		mustStatus(t, res, rawResp, http.StatusOK)
		var m c.Message
		_ = json.Unmarshal(rawResp, &m)
		return m
	}

	rootMsg := sendAsBot("bot-root-1", "", "Morning briefing is ready")
	replyMsg := sendAsBot("bot-reply-1", rootMsg.ID, "Details attached in thread")

	// Verify MySQL V2 ListMessages returns reply_count=1 and last_reply_at=replyMsg.CreatedAt!
	listReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v2/messages?conversation_id="+dmConv.ID, nil)
	_ = auth.SignRequest(listReq, iosClient.deviceID, iosClient.privKey, nil, time.Now().UTC())
	listResp, err := ts.Client().Do(listReq)
	if err != nil {
		t.Fatal(err)
	}
	var msgs []c.Message
	_ = json.NewDecoder(listResp.Body).Decode(&msgs)
	listResp.Body.Close()
	if len(msgs) != 1 || msgs[0].ID != rootMsg.ID || msgs[0].ReplyCount != 1 || msgs[0].LastReplyAt == nil || !msgs[0].LastReplyAt.Equal(replyMsg.CreatedAt) {
		t.Fatalf("unexpected MySQL V2 thread summary: %+v", msgs)
	}

	// Verify both bot messages triggered async HTTP/2 APNs pushes with exact deep-link metadata!
	for i := 0; i < 2; i++ {
		select {
		case p := <-apnsDone:
			if p.Gian.ConversationID != dmConv.ID || p.Gian.SenderID != botID {
				t.Fatalf("unexpected APNs deep-link payload: %+v", p)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for APNs push %d", i+1)
		}
	}
	dispatcher.Stop()
	_, stats24h, err := adminBackend.GetAPNsConfig(ctx, companyID)
	if err != nil || stats24h.Sent != 2 || stats24h.Failed != 0 {
		t.Fatalf("expected MySQL stats_24h={2,0}, got %+v err=%v", stats24h, err)
	}
}
