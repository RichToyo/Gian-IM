package integration

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/sdk"
	v2store "github.com/RichToyo/Gian-IM/pkg/store"
	"github.com/RichToyo/Gian-IM/pkg/transport/httpapi"
	"github.com/RichToyo/Gian-IM/server/internal/admin"
	"github.com/RichToyo/Gian-IM/server/internal/api"
	"github.com/RichToyo/Gian-IM/server/internal/attachments"
	"github.com/RichToyo/Gian-IM/server/internal/auth"
	"github.com/RichToyo/Gian-IM/server/internal/db"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/store"
	"github.com/RichToyo/Gian-IM/server/internal/v2bridge"
	"github.com/RichToyo/Gian-IM/server/internal/webadmin"
	"github.com/RichToyo/Gian-IM/server/internal/ws"
)

func TestDualHostV2_InMemory(t *testing.T) {
	v1Store := store.NewMemoryStore()
	companyID := "co_mem_dual_host"
	v2Mem := newMemV2Store()
	dir := &memDirectory{store: v1Store, companyID: companyID}
	attStore := newMemDiskAttachmentStore(t, v2Mem, 1024)

	runDualHostV2Suite(t, dualHostEnv{
		v1Store:   v1Store,
		companyID: companyID,
		companyResolver: func(_ context.Context, _ string) (string, error) {
			return companyID, nil
		},
		registerV2: func(ctx context.Context, mux *http.ServeMux, verifier *auth.Verifier) error {
			return v2bridge.RegisterWithOptions(ctx, mux, nil, verifier, nil, v2bridge.Options{
				Store:       v2Mem,
				Directory:   dir,
				Attachments: attStore,
			})
		},
	})
}

func TestDualHostV2_MySQL8(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("GIAN_IM_TEST_MYSQL_DSN"))
	if dsn == "" {
		t.Skip("GIAN_IM_TEST_MYSQL_DSN not set; skipping real MySQL 8.0 Dual-Host V2 integration test")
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

	// Seed a single web_companies row (without web_identities rows for device members)
	// to verify single-company fallback in both GET /v1/me and v2bridge!
	companyID := "co_mysql_dual_host"
	if _, err := sqlDB.ExecContext(ctx,
		`INSERT INTO web_companies (id, name, normalized_name, allow_registration) VALUES (?, 'Acme Dual Host', 'acme dual host', TRUE)`,
		companyID,
	); err != nil {
		t.Fatalf("insert web_companies: %v", err)
	}
	// Configure a small company MaxAttachmentBytes (1024 bytes) to verify enforcement.
	adminBackend := webadmin.NewSQLBackend(sqlDB)
	maxAtt := int64(1024)
	if _, err := adminBackend.UpdateSettings(ctx, companyID, webadmin.UpdateSettingsRequest{
		MaxAttachmentBytes: &maxAtt,
	}); err != nil {
		t.Fatalf("configure company max_attachment_bytes: %v", err)
	}

	attRoot := t.TempDir()
	v1Store := store.NewMySQLStore(sqlDB)
	maxBytesFn := func(ctx context.Context, cid string) int64 {
		settings, err := adminBackend.GetSettings(ctx, cid)
		if err != nil || settings.MaxAttachmentBytes <= 0 {
			return 25 * 1024 * 1024
		}
		return settings.MaxAttachmentBytes
	}

	runDualHostV2Suite(t, dualHostEnv{
		v1Store:   v1Store,
		companyID: companyID,
		registerV2: func(ctx context.Context, mux *http.ServeMux, verifier *auth.Verifier) error {
			return v2bridge.RegisterWithOptions(ctx, mux, sqlDB, verifier, nil, v2bridge.Options{
				Migrate:            true,
				AttachmentRoot:     attRoot,
				MaxAttachmentBytes: maxBytesFn,
			})
		},
		verifyRestart: func(t *testing.T, verifier *auth.Verifier) {
			t.Helper()
			// Simulate server restart against existing populated V1 + im_v2_* tables.
			if err := db.Migrate(ctx, sqlDB); err != nil {
				t.Fatalf("restart V1 db.Migrate failed: %v", err)
			}
			mux2 := http.NewServeMux()
			if err := v2bridge.RegisterWithOptions(ctx, mux2, sqlDB, verifier, nil, v2bridge.Options{
				Migrate:            true,
				AttachmentRoot:     attRoot,
				MaxAttachmentBytes: maxBytesFn,
			}); err != nil {
				t.Fatalf("restart v2bridge.RegisterWithOptions failed: %v", err)
			}
		},
	})
}

type dualHostEnv struct {
	v1Store         store.Store
	companyID       string
	companyResolver api.CompanyResolver
	registerV2      func(ctx context.Context, mux *http.ServeMux, verifier *auth.Verifier) error
	verifyRestart   func(t *testing.T, verifier *auth.Verifier)
}

func runDualHostV2Suite(t *testing.T, env dualHostEnv) {
	ctx := t.Context()
	hub := ws.NewHub(env.v1Store, 30*time.Second)
	verifier := auth.NewVerifier(env.v1Store)
	adminSvc := admin.NewService(env.v1Store, hub)
	apiSrv := api.NewServer(env.v1Store, verifier, hub, api.Options{
		EnrollRateLimitMax: 100,
		CompanyResolver:    env.companyResolver,
	})

	mux := http.NewServeMux()
	apiSrv.RegisterRoutes(mux)
	if err := env.registerV2(ctx, mux, verifier); err != nil {
		t.Fatalf("register V2: %v", err)
	}

	var serverDown atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serverDown.Load() && strings.HasPrefix(r.URL.Path, "/v2/") {
			http.Error(w, "simulated outage", http.StatusServiceUnavailable)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	defer ts.Close()

	enroll := func(code, label string) *testClient {
		t.Helper()
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		pubB64 := base64.RawURLEncoding.EncodeToString(pub)
		body, _ := json.Marshal(map[string]any{
			"enrollment_code": code,
			"public_key":      pubB64,
			"device_label":    label,
			"platform":        "macos",
		})
		resp, err := http.Post(ts.URL+"/v1/enroll", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		mustStatus(t, resp, raw, http.StatusCreated)
		var out struct {
			DeviceID string `json:"device_id"`
			MemberID string `json:"member_id"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return &testClient{
			t: t, baseURL: ts.URL, http: ts.Client(),
			deviceID: out.DeviceID, memberID: out.MemberID,
			pubKey: pubB64, privKey: priv,
		}
	}

	// 1. Enroll Host A and Host B under the SAME Owner, plus Alice on Host C.
	_, codeOwnerA, err := adminSvc.CreateNewHumanEnrollmentCode(ctx, "owner", "Owner", 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	hostA := enroll(codeOwnerA, "Host A MacBook")

	_, codeOwnerB, err := adminSvc.CreateExistingHumanEnrollmentCode(ctx, hostA.memberID, 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	hostB := enroll(codeOwnerB, "Host B Mac Mini")
	if hostB.memberID != hostA.memberID {
		t.Fatalf("expected same owner member ID, got %s vs %s", hostA.memberID, hostB.memberID)
	}

	_, codeAlice, err := adminSvc.CreateNewHumanEnrollmentCode(ctx, "alice", "Alice", 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	hostAlice := enroll(codeAlice, "Alice Laptop")

	// Onboard Bot A on Host A, Bot B on Host B.
	onboardBot := func(host *testClient, handle, name, hostLabel string) string {
		t.Helper()
		resp, raw := host.doSigned(http.MethodPost, "/v1/bots", map[string]any{
			"handle": handle, "display_name": name, "host_label": hostLabel,
		})
		mustStatus(t, resp, raw, http.StatusCreated)
		var out struct {
			Bot model.Member `json:"bot"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out.Bot.ID
	}
	botAID := onboardBot(hostA, "bot_a", "Bot A", "Host A")
	botBID := onboardBot(hostB, "bot_b", "Bot B", "Host B")

	// 2. Verify GET /v1/me returns authoritative company_id on both hosts.
	for name, host := range map[string]*testClient{"Host A": hostA, "Host B": hostB} {
		resp, raw := host.doSigned(http.MethodGet, "/v1/me", nil)
		mustStatus(t, resp, raw, http.StatusOK)
		var me struct {
			CompanyID string `json:"company_id"`
		}
		if err := json.Unmarshal(raw, &me); err != nil {
			t.Fatal(err)
		}
		if me.CompanyID != env.companyID {
			t.Fatalf("%s GET /v1/me company_id = %q, want %q", name, me.CompanyID, env.companyID)
		}
	}

	// Build V2 SDK clients for Host A (with offline queue), Host B (with offline queue), and Alice.
	newSDK := func(host *testClient, q sdk.OfflineQueue) *sdk.Remote {
		t.Helper()
		r, err := sdk.NewRemote(sdk.RemoteConfig{
			BaseURL:     ts.URL,
			LocalHostID: host.deviceID,
			Queue:       q,
			SignRequest: func(req *http.Request, body []byte) error {
				return auth.SignRequest(req, host.deviceID, host.privKey, body, time.Now().UTC())
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	queueA := newMemOfflineQueue()
	queueB := newMemOfflineQueue()
	sdkA := newSDK(hostA, queueA)
	sdkB := newSDK(hostB, queueB)
	sdkAlice := newSDK(hostAlice, nil)

	ownerActor := c.Actor{Kind: c.Human, ID: hostA.memberID}
	botBActor := c.Actor{Kind: c.Bot, ID: botBID}
	botAActor := c.Actor{Kind: c.Bot, ID: botAID}
	aliceActor := c.Actor{Kind: c.Human, ID: hostAlice.memberID}

	// 3. Host B subscribes to /v2/ws; Host A creates DM with Bot B and sends a message.
	wsCtx, wsCancel := context.WithTimeout(ctx, 10*time.Second)
	defer wsCancel()
	streamB, err := sdkB.Subscribe(wsCtx)
	if err != nil {
		t.Fatalf("Host B /v2/ws subscribe: %v", err)
	}
	seqBeforeB, err := sdkB.LatestSeq(ctx, env.companyID)
	if err != nil {
		t.Fatal(err)
	}

	dmOwnerBotB, err := sdkA.GetOrCreateDM(ctx, c.GetOrCreateDMCmd{
		OpID: "dm-owner-botb-1", Actor: ownerActor, PeerMemberID: botBID,
	})
	if err != nil {
		t.Fatalf("Host A GetOrCreateDM(Bot B): %v", err)
	}
	// Verify symmetric DM from Bot B on Host B returns exact same DM ID!
	dmOwnerBotBSym, err := sdkB.GetOrCreateDM(ctx, c.GetOrCreateDMCmd{
		OpID: "dm-botb-owner-sym", Actor: botBActor, PeerMemberID: hostA.memberID,
	})
	if err != nil {
		t.Fatalf("Host B GetOrCreateDM(Owner as Bot B): %v", err)
	}
	if dmOwnerBotBSym.ID != dmOwnerBotB.ID {
		t.Fatalf("expected symmetric DM ID %s, got %s", dmOwnerBotB.ID, dmOwnerBotBSym.ID)
	}

	msgFromA, err := sdkA.SendMessage(ctx, c.SendMessageCmd{
		Actor: ownerActor, ConversationID: dmOwnerBotB.ID, ClientMsgID: "msg-a-1", Body: "Hello Bot B from Host A",
	})
	if err != nil {
		t.Fatalf("Host A SendMessage to Bot B: %v", err)
	}

	// Host B receives msgFromA over /v2/ws via VisibleActors!
	sawMsgWS := false
	for !sawMsgWS {
		select {
		case e, ok := <-streamB:
			if !ok {
				t.Fatal("Host B /v2/ws closed prematurely")
			}
			if e.Type == c.MessageCreated && e.ConversationID == dmOwnerBotB.ID && e.Seq == msgFromA.Seq {
				sawMsgWS = true
			}
		case <-wsCtx.Done():
			t.Fatal("timed out waiting for Host B /v2/ws event")
		}
	}
	wsCancel()
	for range streamB {
	}

	// Host B also sees the event on /v2/events and reads the message via /v2/messages.
	eventsB, err := sdkB.ListEvents(ctx, env.companyID, seqBeforeB, 100)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(eventsB, func(e c.Event) bool { return e.Type == c.MessageCreated && e.Seq == msgFromA.Seq }) {
		t.Fatalf("Host B /v2/events missing msgFromA: %+v", eventsB)
	}

	// Host B replies as Bot B (SDK automatically sets X-Gian-As-Bot-Id: bot_B).
	replyFromBotB, err := sdkB.SendMessage(ctx, c.SendMessageCmd{
		Actor: botBActor, ConversationID: dmOwnerBotB.ID, ClientMsgID: "msg-botb-1", Body: "Ack from Bot B on Host B",
	})
	if err != nil {
		t.Fatalf("Host B SendMessage as Bot B: %v", err)
	}
	if replyFromBotB.Sender.ID != botBID || replyFromBotB.Sender.Kind != c.Bot {
		t.Fatalf("unexpected Bot B sender: %+v", replyFromBotB.Sender)
	}

	// Host A receives Bot B's reply.
	msgsOnA, err := sdkA.ListMessages(ctx, dmOwnerBotB.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgsOnA) != 2 || msgsOnA[1].ID != replyFromBotB.ID {
		t.Fatalf("Host A messages = %+v", msgsOnA)
	}

	// 4. Security: Host A attempting X-Gian-As-Bot-Id: bot_B MUST fail with 403 Forbidden!
	_, err = sdkA.SendMessage(ctx, c.SendMessageCmd{
		Actor: botBActor, ConversationID: dmOwnerBotB.ID, ClientMsgID: "spoof-botb", Body: "spoofed",
	})
	assertContractErr(t, err, c.Forbidden)
	// And Host B attempting X-Gian-As-Bot-Id: bot_A MUST also fail with 403 Forbidden!
	_, err = sdkB.SendMessage(ctx, c.SendMessageCmd{
		Actor: botAActor, ConversationID: dmOwnerBotB.ID, ClientMsgID: "spoof-bota", Body: "spoofed",
	})
	assertContractErr(t, err, c.Forbidden)

	// Raw signed HTTP request with X-Gian-As-Bot-Id: bot_B from Host A -> 403 Forbidden.
	rawResp, rawBody := hostA.doSignedWithHeaders(http.MethodGet, "/v2/conversations", nil, map[string]string{
		c.HeaderAsBotID: botBID,
	})
	mustStatus(t, rawResp, rawBody, http.StatusForbidden)

	// 5. Verify authoritative Member.HostID stamping & Dynamic A+ eligibility!
	dmOwnerBotA, err := sdkA.GetOrCreateDM(ctx, c.GetOrCreateDMCmd{
		OpID: "dm-owner-bota", Actor: ownerActor, PeerMemberID: botAID,
	})
	if err != nil {
		t.Fatal(err)
	}

	membersA, err := sdkA.ListMembers(ctx, dmOwnerBotA.ID)
	if err != nil {
		t.Fatal(err)
	}
	membersB, err := sdkA.ListMembers(ctx, dmOwnerBotB.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertBotHostID(t, membersA, botAID, hostA.deviceID)
	assertBotHostID(t, membersB, botBID, hostB.deviceID)

	// Attempt to spoof Bot B's HostID to hostA.deviceID via UpsertMember -> server overrides with authoritative hostB.deviceID!
	if err := sdkA.UpsertMember(ctx, c.UpsertMemberCmd{
		OpID: "spoof-host", Actor: ownerActor, ConversationID: dmOwnerBotB.ID,
		Member: c.Member{Actor: c.Actor{Kind: c.Bot, ID: botBID, HostID: hostA.deviceID}, HostID: hostA.deviceID},
	}); err != nil {
		t.Fatal(err)
	}
	membersBAfter, err := sdkA.ListMembers(ctx, dmOwnerBotB.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertBotHostID(t, membersBAfter, botBID, hostB.deviceID)

	// Populate Host B's member caches too.
	if _, err := sdkB.ListMembers(ctx, dmOwnerBotA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := sdkB.ListMembers(ctx, dmOwnerBotB.ID); err != nil {
		t.Fatal(err)
	}

	// Dynamic A+ matrix:
	assertOfflineEligible(t, sdkA, dmOwnerBotA.ID, true)
	assertOfflineEligible(t, sdkA, dmOwnerBotB.ID, false)
	assertOfflineEligible(t, sdkB, dmOwnerBotB.ID, true)
	assertOfflineEligible(t, sdkB, dmOwnerBotA.ID, false)

	// Verify Host B can also receive events for a DM between Alice and Bot B (where Owner is NOT a member — ONLY Bot B is!).
	dmAliceBotB, err := sdkAlice.GetOrCreateDM(ctx, c.GetOrCreateDMCmd{
		OpID: "dm-alice-botb", Actor: aliceActor, PeerMemberID: botBID,
	})
	if err != nil {
		t.Fatal(err)
	}
	aliceMsg, err := sdkAlice.SendMessage(ctx, c.SendMessageCmd{
		Actor: aliceActor, ConversationID: dmAliceBotB.ID, ClientMsgID: "alice-to-botb", Body: "Hey Bot B, private from Alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Host B can read dmAliceBotB via VisibleActors (Bot B is hosted on Host B!), while Host A CANNOT (403)!
	gotAliceMsgs, err := sdkB.ListMessages(ctx, dmAliceBotB.ID, "")
	if err != nil || len(gotAliceMsgs) != 1 || gotAliceMsgs[0].ID != aliceMsg.ID {
		t.Fatalf("Host B failed reading Bot B DM via VisibleActors: %+v, err=%v", gotAliceMsgs, err)
	}
	_, err = sdkA.ListMessages(ctx, dmAliceBotB.ID, "")
	assertContractErr(t, err, c.Forbidden)
	// Host B cannot write as Owner into dmAliceBotB (Owner is not a member), ONLY as Bot B!
	_, err = sdkB.SendMessage(ctx, c.SendMessageCmd{
		Actor: ownerActor, ConversationID: dmAliceBotB.ID, ClientMsgID: "owner-sneak", Body: "nope",
	})
	assertContractErr(t, err, c.Forbidden)
	if _, err := sdkB.SendMessage(ctx, c.SendMessageCmd{
		Actor: botBActor, ConversationID: dmAliceBotB.ID, ClientMsgID: "botb-reply-alice", Body: "Hi Alice!",
	}); err != nil {
		t.Fatalf("Bot B reply to Alice failed: %v", err)
	}

	// 6. Verify edit, delete tombstone, reaction, single-row also_send, discoverable join, search, later done, attachments, asks!
	// Edit + Reaction + Single-row also_send + Delete tombstone:
	if err := sdkA.EditMessage(ctx, c.EditMessageCmd{
		OpID: "edit-1", Actor: ownerActor, ConversationID: dmOwnerBotB.ID, MessageID: msgFromA.ID, Body: "Hello Bot B (edited searchtoken)",
	}); err != nil {
		t.Fatal(err)
	}
	edited, err := sdkA.GetMessage(ctx, dmOwnerBotB.ID, msgFromA.ID)
	if err != nil || edited.EditedAt == nil || edited.Body != "Hello Bot B (edited searchtoken)" {
		t.Fatalf("edit failed: %+v, err=%v", edited, err)
	}
	if err := sdkA.ToggleReaction(ctx, c.ToggleReactionCmd{
		OpID: "react-1", Actor: ownerActor, ConversationID: dmOwnerBotB.ID, MessageID: msgFromA.ID, Emoji: "👍",
	}); err != nil {
		t.Fatal(err)
	}
	alsoMsg, err := sdkA.SendMessage(ctx, c.SendMessageCmd{
		Actor: ownerActor, ConversationID: dmOwnerBotB.ID, ClientMsgID: "also-1",
		RootID: msgFromA.ID, AlsoSend: true, Body: "Thread reply also sent to main searchtoken",
	})
	if err != nil {
		t.Fatal(err)
	}
	mainTimeline, err := sdkA.ListMessages(ctx, dmOwnerBotB.ID, "")
	if err != nil || !slices.ContainsFunc(mainTimeline, func(m c.Message) bool { return m.ID == alsoMsg.ID && m.AlsoSend }) {
		t.Fatalf("main timeline missing also_send row: %+v", mainTimeline)
	}
	threadTimeline, err := sdkA.ListMessages(ctx, dmOwnerBotB.ID, msgFromA.ID)
	if err != nil || len(threadTimeline) != 2 || threadTimeline[1].ID != alsoMsg.ID {
		t.Fatalf("thread timeline mismatch: %+v", threadTimeline)
	}
	tombTarget, err := sdkA.SendMessage(ctx, c.SendMessageCmd{
		Actor: ownerActor, ConversationID: dmOwnerBotB.ID, ClientMsgID: "del-me", Body: "will be deleted searchtoken",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sdkA.DeleteMessage(ctx, c.DeleteMessageCmd{
		OpID: "del-1", Actor: ownerActor, ConversationID: dmOwnerBotB.ID, MessageID: tombTarget.ID,
	}); err != nil {
		t.Fatal(err)
	}
	tomb, err := sdkA.GetMessage(ctx, dmOwnerBotB.ID, tombTarget.ID)
	if err != nil || tomb.DeletedAt == nil || tomb.Body != "" {
		t.Fatalf("expected deleted tombstone, got %+v", tomb)
	}

	// Message Search (excludes tombstones, respects visibility):
	found, err := sdkA.SearchMessages(ctx, env.companyID, "", nil, "searchtoken", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 2 || slices.ContainsFunc(found, func(m c.Message) bool { return m.ID == tombTarget.ID }) {
		t.Fatalf("search mismatch: %+v", found)
	}
	// Host B can search messages inside dmAliceBotB via VisibleActors; Host A cannot see them!
	foundAliceOnB, err := sdkB.SearchMessages(ctx, env.companyID, "", nil, "private from Alice", 10)
	if err != nil || len(foundAliceOnB) != 1 || foundAliceOnB[0].ID != aliceMsg.ID {
		t.Fatalf("Host B VisibleActors search failed: %+v, err=%v", foundAliceOnB, err)
	}
	foundAliceOnA, err := sdkA.SearchMessages(ctx, env.companyID, "", nil, "private from Alice", 10)
	if err != nil || len(foundAliceOnA) != 0 {
		t.Fatalf("Host A should not see Alice-BotB DM in search: %+v", foundAliceOnA)
	}

	// Discoverable channel + Self-Join:
	pubCh, err := sdkA.CreateConversation(ctx, c.CreateConversationCmd{
		OpID: "pub-ch", Actor: ownerActor, Kind: c.Channel, Name: "general-v2", Topic: "all hands", Discoverable: true,
	})
	if err != nil || !pubCh.Discoverable {
		t.Fatalf("create discoverable channel failed: %+v, err=%v", pubCh, err)
	}
	disc, err := sdkAlice.ListDiscoverableChannels(ctx, env.companyID, "general")
	if err != nil || len(disc) != 1 || disc[0].ID != pubCh.ID {
		t.Fatalf("Alice discoverable channels = %+v, err=%v", disc, err)
	}
	if err := sdkAlice.JoinConversation(ctx, c.JoinConversationCmd{
		OpID: "alice-join", Actor: aliceActor, ConversationID: pubCh.ID,
	}); err != nil {
		t.Fatalf("Alice JoinConversation failed: %v", err)
	}
	if _, err := sdkAlice.SendMessage(ctx, c.SendMessageCmd{
		Actor: aliceActor, ConversationID: pubCh.ID, ClientMsgID: "alice-hi", Body: "Joined!",
	}); err != nil {
		t.Fatalf("Alice SendMessage after join failed: %v", err)
	}

	// Later Done:
	if err := sdkA.SetSaved(ctx, c.SetSavedCmd{
		OpID: "save-1", Actor: ownerActor, ConversationID: dmOwnerBotB.ID, MessageID: msgFromA.ID, Saved: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := sdkA.SetSavedDone(ctx, c.SetSavedDoneCmd{
		OpID: "save-done-1", Actor: ownerActor, ConversationID: dmOwnerBotB.ID, MessageID: msgFromA.ID, Done: true,
	}); err != nil {
		t.Fatal(err)
	}
	saved, err := sdkA.ListSaved(ctx, dmOwnerBotB.ID, ownerActor.ID)
	if err != nil || len(saved) != 1 || !saved[0].Done {
		t.Fatalf("later done mismatch: %+v, err=%v", saved, err)
	}

	// Attachments: upload on Alice, download on Host B via VisibleActors (Bot B in dmAliceBotB), reject oversize (> 1024 bytes), reject unauthorized Host A!
	attPayload := []byte("hello v2 attachment bytes")
	attRef, err := sdkAlice.UploadAttachment(ctx, dmAliceBotB.ID, "hello.txt", bytes.NewReader(attPayload))
	if err != nil {
		t.Fatalf("UploadAttachment failed: %v", err)
	}
	if attRef.ID == "" || attRef.Name != "hello.txt" || attRef.Size != int64(len(attPayload)) || !strings.HasPrefix(attRef.ContentType, "text/plain") {
		t.Fatalf("unexpected attachment ref: %+v", attRef)
	}
	dlRef, rc, err := sdkB.DownloadAttachment(ctx, dmAliceBotB.ID, attRef.ID)
	if err != nil {
		t.Fatalf("Host B DownloadAttachment via VisibleActors failed: %v", err)
	}
	dlBytes, err := io.ReadAll(rc)
	rc.Close()
	if err != nil || !bytes.Equal(dlBytes, attPayload) || !strings.HasPrefix(dlRef.ContentType, "text/plain") {
		t.Fatalf("downloaded attachment mismatch: ref=%+v bytes=%q err=%v", dlRef, dlBytes, err)
	}
	// Host A is not in dmAliceBotB -> 403 Forbidden.
	_, _, err = sdkA.DownloadAttachment(ctx, dmAliceBotB.ID, attRef.ID)
	assertContractErr(t, err, c.Forbidden)
	// Oversize attachment (> 1024 bytes configured) -> rejected!
	_, err = sdkAlice.UploadAttachment(ctx, dmAliceBotB.ID, "big.txt", bytes.NewReader(bytes.Repeat([]byte("A"), 2048)))
	assertContractErr(t, err, c.Invalid)

	// Asks: Bot B publishes ask on Host B -> Owner sees & answers on Host A -> Bot B sees answered ask & acks on Host B!
	exp := time.Now().UTC().Add(time.Hour)
	ask, err := sdkB.PublishAsk(ctx, c.PublishAskCmd{
		OpID: "ask-pub-1", Actor: botBActor, ConversationID: dmOwnerBotB.ID,
		RecipientID: ownerActor.ID, Prompt: "Approve release v2?",
		Options: []c.AskOption{{ID: "approve", Label: "Approve"}, {ID: "deny", Label: "Deny"}},
		AllowText: true, ExpiresAt: &exp,
	})
	if err != nil {
		t.Fatalf("Bot B PublishAsk failed: %v", err)
	}
	pendOnA, err := sdkA.ListPendingAsks(ctx, env.companyID, dmOwnerBotB.ID, nil)
	if err != nil || len(pendOnA) != 1 || pendOnA[0].ID != ask.ID || pendOnA[0].Status != c.AskStatusPending {
		t.Fatalf("Host A pending asks = %+v, err=%v", pendOnA, err)
	}
	ans, err := sdkA.AnswerAsk(ctx, c.AnswerAskCmd{
		OpID: "ask-ans-1", Actor: ownerActor, ConversationID: dmOwnerBotB.ID,
		AskID: ask.ID, SelectedOptionID: "approve", Answer: "LGTM",
	})
	if err != nil || ans.Status != c.AskStatusAnswered || ans.SelectedOptionID != "approve" {
		t.Fatalf("Host A AnswerAsk failed: %+v, err=%v", ans, err)
	}
	pendOnB, err := sdkB.ListPendingAsks(ctx, env.companyID, dmOwnerBotB.ID, nil)
	if err != nil || len(pendOnB) != 1 || pendOnB[0].Status != c.AskStatusAnswered {
		t.Fatalf("Host B pending asks after answer = %+v, err=%v", pendOnB, err)
	}
	acked, err := sdkB.AckAsk(ctx, c.AckAskCmd{
		OpID: "ask-ack-1", Actor: botBActor, ConversationID: dmOwnerBotB.ID, AskID: ask.ID,
	})
	if err != nil || acked.Status != c.AskStatusAcked {
		t.Fatalf("Host B AckAsk failed: %+v, err=%v", acked, err)
	}
	pendAfterAck, err := sdkB.ListPendingAsks(ctx, env.companyID, dmOwnerBotB.ID, nil)
	if err != nil || len(pendAfterAck) != 0 {
		t.Fatalf("expected empty pending asks after ack, got %+v", pendAfterAck)
	}

	// 7. Offline queue (Dynamic A+): simulate server outage on Host A!
	serverDown.Store(true)
	// Local DM (Owner, Bot A) -> succeeds immediately as Pending!
	p1, err := sdkA.SendMessage(ctx, c.SendMessageCmd{
		Actor: ownerActor, ConversationID: dmOwnerBotA.ID, ClientMsgID: "offline-1", Body: "Offline local msg 1",
	})
	if err != nil || !p1.Pending {
		t.Fatalf("offline send to local DM failed: %+v, err=%v", p1, err)
	}
	p2, err := sdkA.SendMessage(ctx, c.SendMessageCmd{
		Actor: ownerActor, ConversationID: dmOwnerBotA.ID, ClientMsgID: "offline-2", Body: "Offline local msg 2",
	})
	if err != nil || !p2.Pending {
		t.Fatalf("offline send 2 to local DM failed: %+v, err=%v", p2, err)
	}
	// Remote DM (Owner, Bot B) -> cleanly rejected with OfflineUnsupported!
	_, err = sdkA.SendMessage(ctx, c.SendMessageCmd{
		Actor: ownerActor, ConversationID: dmOwnerBotB.ID, ClientMsgID: "offline-remote", Body: "Should fail offline",
	})
	assertContractErr(t, err, c.OfflineUnsupported)

	// Bring server back up -> FIFO replay with zero duplicates!
	serverDown.Store(false)
	if err := sdkA.FlushOfflineQueue(ctx); err != nil {
		t.Fatalf("FlushOfflineQueue failed: %v", err)
	}
	// Replay again (should be a clean no-op).
	if err := sdkA.FlushOfflineQueue(ctx); err != nil {
		t.Fatalf("second FlushOfflineQueue failed: %v", err)
	}
	localMsgs, err := sdkA.ListMessages(ctx, dmOwnerBotA.ID, "")
	if err != nil || len(localMsgs) != 2 || localMsgs[0].ClientMsgID != "offline-1" || localMsgs[1].ClientMsgID != "offline-2" {
		t.Fatalf("FIFO replay mismatch: %+v, err=%v", localMsgs, err)
	}

	// 8. Optional idempotent restart verification (MySQL 8).
	if env.verifyRestart != nil {
		env.verifyRestart(t, verifier)
	}
}

func assertContractErr(t *testing.T, err error, code c.ErrorCode) {
	t.Helper()
	var e *c.Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("want contract error %s, got %v", code, err)
	}
}

func assertBotHostID(t *testing.T, members []c.Member, botID, wantHostID string) {
	t.Helper()
	for _, m := range members {
		if m.Actor.ID == botID {
			if m.HostID != wantHostID || m.Actor.HostID != wantHostID {
				t.Fatalf("bot %s host_id=%q actor.host_id=%q, want %q", botID, m.HostID, m.Actor.HostID, wantHostID)
			}
			return
		}
	}
	t.Fatalf("bot %s not found in members %+v", botID, members)
}

func assertOfflineEligible(t *testing.T, client *sdk.Remote, convID string, want bool) {
	t.Helper()
	got, err := client.CanSendOffline(t.Context(), convID)
	if err != nil || got != want {
		t.Fatalf("CanSendOffline(%s) = %v (err=%v), want %v", convID, got, err, want)
	}
}

// --- Pure-Go test helpers for always-on TestDualHostV2_InMemory ---

type memDirectory struct {
	store     store.Store
	companyID string
}

func (d *memDirectory) ResolveCompanyID(context.Context, string) (string, error) {
	return d.companyID, nil
}

func (d *memDirectory) ListHostedBots(ctx context.Context, deviceID, _, _ string) ([]string, error) {
	kind := model.MemberKindBot
	status := model.MemberStatusActive
	list, err := d.store.ListMembers(ctx, store.ListMembersFilter{
		Kind: &kind, Status: &status, HostDeviceID: &deviceID,
	})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(list))
	for _, m := range list {
		out = append(out, m.ID)
	}
	return out, nil
}

func (d *memDirectory) ResolveActor(ctx context.Context, companyID, memberID string) (c.Actor, error) {
	if companyID != d.companyID {
		return c.Actor{}, &c.Error{Code: c.NotFound, Message: "member not in company"}
	}
	status := model.MemberStatusActive
	list, err := d.store.ListMembers(ctx, store.ListMembersFilter{Status: &status})
	if err != nil {
		return c.Actor{}, err
	}
	for _, m := range list {
		if m.ID == memberID {
			a := c.Actor{Kind: c.ActorKind(m.Kind), ID: m.ID}
			if m.HostDeviceID != nil {
				a.HostID = *m.HostDeviceID
			}
			return a, nil
		}
	}
	return c.Actor{}, &c.Error{Code: c.NotFound, Message: "member not found"}
}

type memOfflineQueue struct {
	mu    sync.Mutex
	items []c.SendMessageCmd
}

func newMemOfflineQueue() *memOfflineQueue { return &memOfflineQueue{} }

func (q *memOfflineQueue) Enqueue(_ context.Context, cmd c.SendMessageCmd) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, item := range q.items {
		if item.ConversationID == cmd.ConversationID && item.ClientMsgID == cmd.ClientMsgID {
			return sdk.ErrAlreadyPending
		}
	}
	q.items = append(q.items, cmd)
	return nil
}

func (q *memOfflineQueue) Head(_ context.Context) (c.SendMessageCmd, bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return c.SendMessageCmd{}, false, nil
	}
	return q.items[0], true, nil
}

func (q *memOfflineQueue) Complete(_ context.Context, clientMsgID string, _ *c.Error) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 || q.items[0].ClientMsgID != clientMsgID {
		return errors.New("head mismatch")
	}
	q.items = q.items[1:]
	return nil
}

type memDiskAttRepo struct {
	mu      sync.Mutex
	v2      *memV2Store
	records map[string]attachments.Record
}

func (r *memDiskAttRepo) IsMember(ctx context.Context, convID, _ string) (bool, error) {
	_, err := r.v2.GetConversation(ctx, convID)
	return err == nil, nil
}
func (r *memDiskAttRepo) Create(_ context.Context, rec attachments.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records[rec.ConversationID+"|"+rec.ID] = rec
	return nil
}
func (r *memDiskAttRepo) Get(_ context.Context, convID, id string) (attachments.Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.records[convID+"|"+id]
	if !ok {
		return attachments.Record{}, attachments.ErrNotFound
	}
	return rec, nil
}
func (r *memDiskAttRepo) Bind(context.Context, string, string, string, []string) ([]attachments.Record, error) {
	return nil, nil
}
func (r *memDiskAttRepo) ListForMessage(context.Context, string) ([]attachments.Record, error) {
	return nil, nil
}
func (r *memDiskAttRepo) DeleteOrphans(context.Context, time.Time) ([]string, error) {
	return nil, nil
}

type memDiskAttStore struct {
	svc *attachments.Service
}

func newMemDiskAttachmentStore(t *testing.T, v2 *memV2Store, maxBytes int64) httpapi.AttachmentStore {
	t.Helper()
	repo := &memDiskAttRepo{v2: v2, records: map[string]attachments.Record{}}
	svc, err := attachments.NewService(repo, attachments.Options{
		RootDir:  t.TempDir(),
		MaxBytes: func(context.Context) int64 { return maxBytes },
	})
	if err != nil {
		t.Fatal(err)
	}
	return &memDiskAttStore{svc: svc}
}

func (s *memDiskAttStore) Upload(ctx context.Context, _, convID, uploaderID, filename string, content io.Reader) (c.AttachmentRef, error) {
	rec, err := s.svc.Upload(ctx, attachments.UploadInput{
		ConversationID: convID, UploaderID: uploaderID, Name: filename, Content: content,
	})
	if err != nil {
		if errors.Is(err, attachments.ErrTooLarge) || errors.Is(err, attachments.ErrInvalid) {
			return c.AttachmentRef{}, &c.Error{Code: c.Invalid, Message: err.Error()}
		}
		return c.AttachmentRef{}, &c.Error{Code: c.Internal, Message: err.Error()}
	}
	return c.AttachmentRef{ID: rec.ID, Name: rec.Name, ContentType: rec.MIME, Size: rec.Size}, nil
}

func (s *memDiskAttStore) Open(ctx context.Context, _, convID, attachmentID string) (c.AttachmentRef, io.ReadCloser, error) {
	rec, f, err := s.svc.Open(ctx, convID, attachmentID, "")
	if err != nil {
		if errors.Is(err, attachments.ErrNotFound) {
			return c.AttachmentRef{}, nil, &c.Error{Code: c.NotFound, Message: "not found"}
		}
		return c.AttachmentRef{}, nil, &c.Error{Code: c.Internal, Message: err.Error()}
	}
	return c.AttachmentRef{ID: rec.ID, Name: rec.Name, ContentType: rec.MIME, Size: rec.Size}, f, nil
}

// Pure-Go in-memory implementation of pkg/store.Store for always-on integration tests.
type memV2Store struct {
	mu       sync.Mutex
	seq      int64
	convs    map[string]c.Conversation
	members  map[string]map[string]c.Member
	messages map[string]map[string]c.Message
	pins     map[string]map[string]c.Pin
	cursors  map[string]c.ThreadReadCursor
	saved    map[string]map[string]c.SavedItem
	drafts   map[string]map[string]c.Draft
	follows  map[string]map[string]c.ThreadFollow
	asks     map[string]map[string]c.Ask
	receipts map[string]v2store.Receipt
	events   []c.Event
}

func newMemV2Store() *memV2Store {
	return &memV2Store{
		convs:    map[string]c.Conversation{},
		members:  map[string]map[string]c.Member{},
		messages: map[string]map[string]c.Message{},
		pins:     map[string]map[string]c.Pin{},
		cursors:  map[string]c.ThreadReadCursor{},
		saved:    map[string]map[string]c.SavedItem{},
		drafts:   map[string]map[string]c.Draft{},
		follows:  map[string]map[string]c.ThreadFollow{},
		asks:     map[string]map[string]c.Ask{},
		receipts: map[string]v2store.Receipt{},
	}
}

var _ v2store.Store = (*memV2Store)(nil)

func (s *memV2Store) Update(_ context.Context, fn func(v2store.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fn(&memV2Tx{s: s})
}

func (s *memV2Store) GetConversation(ctx context.Context, id string) (c.Conversation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return (&memV2Tx{s: s}).GetConversation(ctx, id)
}
func (s *memV2Store) GetConversationByDMKey(ctx context.Context, co, k string) (c.Conversation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return (&memV2Tx{s: s}).GetConversationByDMKey(ctx, co, k)
}
func (s *memV2Store) ListConversations(ctx context.Context, co string) ([]c.Conversation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return (&memV2Tx{s: s}).ListConversations(ctx, co)
}
func (s *memV2Store) ListDiscoverableChannels(ctx context.Context, co, q string) ([]c.Conversation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return (&memV2Tx{s: s}).ListDiscoverableChannels(ctx, co, q)
}
func (s *memV2Store) GetMember(ctx context.Context, id, m string) (c.Member, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return (&memV2Tx{s: s}).GetMember(ctx, id, m)
}
func (s *memV2Store) ListMembers(ctx context.Context, id string) ([]c.Member, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return (&memV2Tx{s: s}).ListMembers(ctx, id)
}
func (s *memV2Store) GetMessage(ctx context.Context, id, m string) (c.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return (&memV2Tx{s: s}).GetMessage(ctx, id, m)
}
func (s *memV2Store) ListMessages(ctx context.Context, id, root string) ([]c.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return (&memV2Tx{s: s}).ListMessages(ctx, id, root)
}
func (s *memV2Store) SearchMessages(ctx context.Context, co, conv string, vis []string, q string, lim int) ([]c.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return (&memV2Tx{s: s}).SearchMessages(ctx, co, conv, vis, q, lim)
}
func (s *memV2Store) ListPins(ctx context.Context, id string) ([]c.Pin, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return (&memV2Tx{s: s}).ListPins(ctx, id)
}
func (s *memV2Store) ListSaved(ctx context.Context, id, m string) ([]c.SavedItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return (&memV2Tx{s: s}).ListSaved(ctx, id, m)
}
func (s *memV2Store) ListDrafts(ctx context.Context, id, m string) ([]c.Draft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return (&memV2Tx{s: s}).ListDrafts(ctx, id, m)
}
func (s *memV2Store) ListThreadFollows(ctx context.Context, id, m string) ([]c.ThreadFollow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return (&memV2Tx{s: s}).ListThreadFollows(ctx, id, m)
}
func (s *memV2Store) GetReadCursor(ctx context.Context, id, m string) (c.ReadCursor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return (&memV2Tx{s: s}).GetReadCursor(ctx, id, m)
}
func (s *memV2Store) GetThreadReadCursor(ctx context.Context, id, m, root string) (c.ThreadReadCursor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return (&memV2Tx{s: s}).GetThreadReadCursor(ctx, id, m, root)
}
func (s *memV2Store) GetAsk(ctx context.Context, id, a string) (c.Ask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return (&memV2Tx{s: s}).GetAsk(ctx, id, a)
}
func (s *memV2Store) ListPendingAsks(ctx context.Context, co, conv string, vis []string) ([]c.Ask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return (&memV2Tx{s: s}).ListPendingAsks(ctx, co, conv, vis)
}
func (s *memV2Store) ListEvents(_ context.Context, co string, after int64, limit int) ([]c.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []c.Event{}
	for _, e := range s.events {
		if e.CompanyID == co && e.Seq > after {
			out = append(out, e)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}
func (s *memV2Store) LatestSeq(_ context.Context, co string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var maxSeq int64
	for _, e := range s.events {
		if e.CompanyID == co && e.Seq > maxSeq {
			maxSeq = e.Seq
		}
	}
	return maxSeq, nil
}

type memV2Tx struct{ s *memV2Store }

func notFound() error { return &c.Error{Code: c.NotFound, Message: "not found"} }

func (t *memV2Tx) GetConversation(_ context.Context, id string) (c.Conversation, error) {
	v, ok := t.s.convs[id]
	if !ok {
		return v, notFound()
	}
	return v, nil
}
func (t *memV2Tx) GetConversationByDMKey(_ context.Context, co, k string) (c.Conversation, error) {
	for _, v := range t.s.convs {
		if v.CompanyID == co && v.DMKey == k && k != "" {
			return v, nil
		}
	}
	return c.Conversation{}, notFound()
}
func (t *memV2Tx) ListConversations(_ context.Context, co string) ([]c.Conversation, error) {
	out := []c.Conversation{}
	for _, v := range t.s.convs {
		if v.CompanyID == co {
			out = append(out, v)
		}
	}
	return out, nil
}
func (t *memV2Tx) ListDiscoverableChannels(_ context.Context, co, q string) ([]c.Conversation, error) {
	needle := strings.ToLower(strings.TrimSpace(q))
	out := []c.Conversation{}
	for _, v := range t.s.convs {
		if v.CompanyID == co && v.Kind == c.Channel && v.Discoverable && !v.Archived {
			if needle == "" || strings.Contains(strings.ToLower(v.Name), needle) || strings.Contains(strings.ToLower(v.Topic), needle) {
				out = append(out, v)
			}
		}
	}
	return out, nil
}
func (t *memV2Tx) GetMember(_ context.Context, id, m string) (c.Member, error) {
	v, ok := t.s.members[id][m]
	if !ok {
		return v, notFound()
	}
	return v, nil
}
func (t *memV2Tx) ListMembers(_ context.Context, id string) ([]c.Member, error) {
	out := []c.Member{}
	for _, m := range t.s.members[id] {
		out = append(out, m)
	}
	return out, nil
}
func (t *memV2Tx) GetMessage(_ context.Context, id, m string) (c.Message, error) {
	v, ok := t.s.messages[id][m]
	if !ok {
		return v, notFound()
	}
	return v, nil
}
func (t *memV2Tx) ListMessages(_ context.Context, id, root string) ([]c.Message, error) {
	out := []c.Message{}
	for _, m := range t.s.messages[id] {
		if root == "" {
			if m.RootID == "" || m.AlsoSend {
				out = append(out, m)
			}
		} else if m.ID == root || m.RootID == root {
			out = append(out, m)
		}
	}
	slices.SortFunc(out, func(a, b c.Message) int {
		if a.Seq < b.Seq {
			return -1
		}
		if a.Seq > b.Seq {
			return 1
		}
		return 0
	})
	return out, nil
}
func (t *memV2Tx) SearchMessages(_ context.Context, co, conv string, vis []string, q string, lim int) ([]c.Message, error) {
	needle := strings.ToLower(strings.TrimSpace(q))
	if needle == "" || len(vis) == 0 {
		return []c.Message{}, nil
	}
	out := []c.Message{}
	for cid, msgs := range t.s.messages {
		cv, ok := t.s.convs[cid]
		if !ok || cv.CompanyID != co || (conv != "" && cid != conv) {
			continue
		}
		visible := false
		for _, id := range vis {
			if _, ok := t.s.members[cid][id]; ok {
				visible = true
				break
			}
		}
		if !visible {
			continue
		}
		for _, m := range msgs {
			if m.DeletedAt == nil && strings.Contains(strings.ToLower(m.Body), needle) {
				out = append(out, m)
			}
		}
	}
	slices.SortFunc(out, func(a, b c.Message) int {
		if a.Seq > b.Seq {
			return -1
		}
		if a.Seq < b.Seq {
			return 1
		}
		return 0
	})
	if lim > 0 && len(out) > lim {
		out = out[:lim]
	}
	return out, nil
}
func (t *memV2Tx) ListPins(_ context.Context, id string) ([]c.Pin, error) {
	out := []c.Pin{}
	for _, p := range t.s.pins[id] {
		out = append(out, p)
	}
	return out, nil
}
func (t *memV2Tx) ListSaved(_ context.Context, id, m string) ([]c.SavedItem, error) {
	out := []c.SavedItem{}
	for _, v := range t.s.saved[id+"|"+m] {
		out = append(out, v)
	}
	return out, nil
}
func (t *memV2Tx) ListDrafts(_ context.Context, id, m string) ([]c.Draft, error) {
	out := []c.Draft{}
	for _, v := range t.s.drafts[id+"|"+m] {
		out = append(out, v)
	}
	return out, nil
}
func (t *memV2Tx) ListThreadFollows(_ context.Context, id, m string) ([]c.ThreadFollow, error) {
	out := []c.ThreadFollow{}
	for _, v := range t.s.follows[id+"|"+m] {
		out = append(out, v)
	}
	return out, nil
}
func (t *memV2Tx) GetReadCursor(ctx context.Context, id, m string) (c.ReadCursor, error) {
	v, err := t.GetThreadReadCursor(ctx, id, m, "")
	return c.ReadCursor{ConversationID: id, MemberID: m, Seq: v.Seq}, err
}
func (t *memV2Tx) GetThreadReadCursor(_ context.Context, id, m, root string) (c.ThreadReadCursor, error) {
	v, ok := t.s.cursors[id+"|"+m+"|"+root]
	if !ok {
		return c.ThreadReadCursor{ConversationID: id, MemberID: m, RootID: root}, notFound()
	}
	return v, nil
}
func (t *memV2Tx) GetAsk(_ context.Context, id, a string) (c.Ask, error) {
	v, ok := t.s.asks[id][a]
	if !ok {
		return v, notFound()
	}
	return v, nil
}
func (t *memV2Tx) ListPendingAsks(_ context.Context, co, conv string, vis []string) ([]c.Ask, error) {
	out := []c.Ask{}
	for cid, am := range t.s.asks {
		cv, ok := t.s.convs[cid]
		if !ok || cv.CompanyID != co || (conv != "" && cid != conv) {
			continue
		}
		visible := false
		for _, id := range vis {
			if _, ok := t.s.members[cid][id]; ok {
				visible = true
				break
			}
		}
		if !visible {
			continue
		}
		for _, a := range am {
			if (a.Status == c.AskStatusPending || a.Status == c.AskStatusAnswered) &&
				(slices.Contains(vis, a.RecipientID) || (a.SourceMemberID != "" && slices.Contains(vis, a.SourceMemberID))) {
				out = append(out, a)
			}
		}
	}
	return out, nil
}
func (t *memV2Tx) Lookup(key string) (v2store.Receipt, bool, error) {
	r, ok := t.s.receipts[key]
	return r, ok, nil
}
func (t *memV2Tx) Record(key string, r v2store.Receipt) error { t.s.receipts[key] = r; return nil }
func (t *memV2Tx) ReserveSeq() (int64, error)                 { t.s.seq++; return t.s.seq, nil }
func (t *memV2Tx) Append(e c.Event) error                     { t.s.events = append(t.s.events, e); return nil }
func (t *memV2Tx) InsertConversation(v c.Conversation) error  { t.s.convs[v.ID] = v; return nil }
func (t *memV2Tx) UpdateConversation(v c.Conversation) error  { t.s.convs[v.ID] = v; return nil }
func (t *memV2Tx) DeleteConversation(id string) error {
	delete(t.s.convs, id)
	delete(t.s.members, id)
	delete(t.s.messages, id)
	delete(t.s.pins, id)
	delete(t.s.asks, id)
	return nil
}
func (t *memV2Tx) PutMember(convID string, m c.Member) error {
	if t.s.members[convID] == nil {
		t.s.members[convID] = map[string]c.Member{}
	}
	t.s.members[convID][m.Actor.ID] = m
	return nil
}
func (t *memV2Tx) RemoveMember(convID, memberID string) error {
	delete(t.s.members[convID], memberID)
	return nil
}
func (t *memV2Tx) InsertMessage(m c.Message) error {
	if t.s.messages[m.ConversationID] == nil {
		t.s.messages[m.ConversationID] = map[string]c.Message{}
	}
	t.s.messages[m.ConversationID][m.ID] = m
	return nil
}
func (t *memV2Tx) UpdateMessage(m c.Message) error { return t.InsertMessage(m) }
func (t *memV2Tx) SetPin(v c.Pin, on bool) error {
	if !on {
		delete(t.s.pins[v.ConversationID], v.MessageID)
		return nil
	}
	if t.s.pins[v.ConversationID] == nil {
		t.s.pins[v.ConversationID] = map[string]c.Pin{}
	}
	t.s.pins[v.ConversationID][v.MessageID] = v
	return nil
}
func (t *memV2Tx) Advance(v c.ThreadReadCursor) error {
	k := v.ConversationID + "|" + v.MemberID + "|" + v.RootID
	if cur, ok := t.s.cursors[k]; !ok || v.Seq > cur.Seq {
		t.s.cursors[k] = v
	}
	return nil
}
func (t *memV2Tx) ThreadRoots(convID string) ([]string, error) {
	var roots []string
	for _, m := range t.s.messages[convID] {
		if m.RootID != "" && !slices.Contains(roots, m.RootID) {
			roots = append(roots, m.RootID)
		}
	}
	return roots, nil
}
func (t *memV2Tx) SetSaved(v c.SavedItem, on bool) error {
	k := v.ConversationID + "|" + v.MemberID
	if !on {
		delete(t.s.saved[k], v.MessageID)
		return nil
	}
	if t.s.saved[k] == nil {
		t.s.saved[k] = map[string]c.SavedItem{}
	}
	t.s.saved[k][v.MessageID] = v
	return nil
}
func (t *memV2Tx) SaveDraft(v c.Draft) error {
	k := v.ConversationID + "|" + v.MemberID
	if v.Body == "" {
		delete(t.s.drafts[k], v.RootID)
		return nil
	}
	if t.s.drafts[k] == nil {
		t.s.drafts[k] = map[string]c.Draft{}
	}
	t.s.drafts[k][v.RootID] = v
	return nil
}
func (t *memV2Tx) SetThreadFollow(v c.ThreadFollow) error {
	k := v.ConversationID + "|" + v.MemberID
	if !v.Following {
		delete(t.s.follows[k], v.RootID)
		return nil
	}
	if t.s.follows[k] == nil {
		t.s.follows[k] = map[string]c.ThreadFollow{}
	}
	t.s.follows[k][v.RootID] = v
	return nil
}
func (t *memV2Tx) PutAsk(v c.Ask) error {
	if t.s.asks[v.ConversationID] == nil {
		t.s.asks[v.ConversationID] = map[string]c.Ask{}
	}
	t.s.asks[v.ConversationID][v.ID] = v
	return nil
}

func resetAllMySQLTables(t *testing.T, ctx context.Context, sqlDB *sql.DB) {
	t.Helper()
	rows, err := sqlDB.QueryContext(ctx, "SHOW TABLES")
	if err != nil {
		t.Fatalf("show tables: %v", err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			t.Fatalf("scan table name: %v", err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	if _, err := sqlDB.ExecContext(ctx, "SET FOREIGN_KEY_CHECKS = 0"); err != nil {
		t.Fatalf("disable fk checks: %v", err)
	}
	for _, tbl := range tables {
		if _, err := sqlDB.ExecContext(ctx, "DROP TABLE IF EXISTS `"+tbl+"`"); err != nil {
			t.Fatalf("drop table %s: %v", tbl, err)
		}
	}
	if _, err := sqlDB.ExecContext(ctx, "SET FOREIGN_KEY_CHECKS = 1"); err != nil {
		t.Fatalf("enable fk checks: %v", err)
	}
}
