package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/core"
	"github.com/RichToyo/Gian-IM/pkg/sdk"
	"github.com/RichToyo/Gian-IM/pkg/store/sqlite"
	"github.com/RichToyo/Gian-IM/pkg/transport/httpapi"
	"github.com/gorilla/websocket"
)

func TestBotAppsConfigLoadingAndRedaction(t *testing.T) {
	tmpDir := t.TempDir()
	botsPath := filepath.Join(tmpDir, "bots.json")
	botsJSON := `[
  {
    "gian_member_id": "mem_dev_1",
    "display_name": "GianDev Developer",
    "slack_app_id": "A_DEV_1",
    "slack_bot_user_id": "U_DEV_1",
    "slack_bot_id": "B_DEV_1",
    "slack_dm_channel_id": "D_DEV_1",
    "slack_bot_token": "xoxb-secret-dev-bot-token",
    "slack_app_token": "xapp-secret-dev-app-token"
  }
]`
	if err := os.WriteFile(botsPath, []byte(botsJSON), 0o600); err != nil {
		t.Fatalf("write bots.json: %v", err)
	}

	envPath := filepath.Join(tmpDir, "bridge.env")
	envContent := strings.Join([]string{
		`SLACK_BOT_TOKEN=xoxb-primary-secret`,
		`SLACK_APP_TOKEN=xapp-primary-secret`,
		`SLACK_USER_TOKEN=xoxp-owner-secret`,
		`SLACK_OWNER_USER_ID=U_OWNER_1`,
		`GIAN_IM_URL=https://im.example.com`,
		`SLACK_BOT_APPS_FILE=` + botsPath,
	}, "\n")
	if err := os.WriteFile(envPath, []byte(envContent), 0o600); err != nil {
		t.Fatalf("write bridge.env: %v", err)
	}

	cfg, err := LoadConfig(envPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if len(cfg.BotApps) != 1 {
		t.Fatalf("expected 1 bot app, got %d", len(cfg.BotApps))
	}
	if cfg.BotApps[0].GianMemberID != "mem_dev_1" || cfg.BotApps[0].SlackDMChannelID != "D_DEV_1" {
		t.Fatalf("unexpected bot app config: %+v", cfg.BotApps[0])
	}

	summary := cfg.RedactedSummary()
	if !strings.Contains(summary, "bot_apps=1") {
		t.Fatalf("expected bot_apps=1 in RedactedSummary, got: %s", summary)
	}
	for _, secret := range []string{
		"xoxb-primary-secret",
		"xapp-primary-secret",
		"xoxp-owner-secret",
		"xoxb-secret-dev-bot-token",
		"xapp-secret-dev-app-token",
	} {
		if strings.Contains(summary, secret) {
			t.Fatalf("RedactedSummary leaked secret %q: %s", secret, summary)
		}
	}

	// Duplicate gian_member_id must fail validation.
	dupPath := filepath.Join(tmpDir, "dup.json")
	dupJSON := `[
		{"gian_member_id":"mem_1","slack_bot_token":"xoxb-1","slack_app_token":"xapp-1"},
		{"gian_member_id":"mem_1","slack_bot_token":"xoxb-2","slack_app_token":"xapp-2"}
	]`
	if err := os.WriteFile(dupPath, []byte(dupJSON), 0o600); err != nil {
		t.Fatalf("write dup.json: %v", err)
	}
	if _, err := LoadBotAppsFile(dupPath); err == nil {
		t.Fatalf("expected error for duplicate gian_member_id")
	}
}

func TestNativeSlackMentionResolutionAndRewriting(t *testing.T) {
	members := []MemberProfile{
		{ID: "mem_dev", Kind: c.Bot, Handle: "giandev", DisplayName: "GianDev Developer"},
		{ID: "mem_ops", Kind: c.Bot, Handle: "ops", DisplayName: "Ops Bot"},
		{ID: "mem_owner", Kind: c.Human, Handle: "rich", DisplayName: "Rich"},
	}
	botApps := []BotAppConfig{
		{
			GianMemberID:   "mem_dev",
			DisplayName:    "GianDev Developer",
			SlackBotUserID: "U_BOT_DEV",
			SlackBotID:     "B_BOT_DEV",
		},
	}

	// Slack -> Gian-IM: <@U_BOT_DEV> resolves to @GianDev Developer + actor mem_dev; code spans untouched.
	slackText := "Hey <@U_BOT_DEV> and @ops, ignore `<@U_BOT_DEV>` and:\n```\n<@U_BOT_DEV>\n```"
	body, mentions := ResolveSlackMentions(slackText, members, botApps)
	wantBody := "Hey @GianDev Developer and @ops, ignore `<@U_BOT_DEV>` and:\n```\n<@U_BOT_DEV>\n```"
	if body != wantBody {
		t.Fatalf("ResolveSlackMentions body:\ngot:  %q\nwant: %q", body, wantBody)
	}
	if len(mentions) != 2 || mentions[0].ID != "mem_dev" || mentions[0].Kind != c.Bot || mentions[1].ID != "mem_ops" {
		t.Fatalf("unexpected resolved mentions: %+v", mentions)
	}

	// Gian-IM -> Slack: @GianDev Developer and @giandev rewrite to <@U_BOT_DEV>, leaving code and non-app bots untouched.
	gianText := "Ping @GianDev Developer and @giandev (cc @ops, email@giandev.io, `@giandev`)\n```\n@GianDev Developer\n```"
	rewritten := RewriteGianMentionsForSlack(gianText, members, botApps)
	wantSlack := "Ping <@U_BOT_DEV> and <@U_BOT_DEV> (cc @ops, email@giandev.io, `@giandev`)\n```\n@GianDev Developer\n```"
	if rewritten != wantSlack {
		t.Fatalf("RewriteGianMentionsForSlack:\ngot:  %q\nwant: %q", rewritten, wantSlack)
	}
}

// hybridMockSlack supports multiple Slack apps (primary + per-bot apps), auth.test,
// conversations.open, multiple concurrent Socket Mode WS connections, and configurable
// user-token error injection for testing owner DM fallback.
type hybridMockSlack struct {
	t   *testing.T
	srv *httptest.Server

	primaryBotToken string
	primaryAppToken string
	primaryUserID   string
	primaryBotID    string
	userToken       string
	ownerUserID     string

	mu                   sync.Mutex
	appByAppToken        map[string]BotAppConfig
	appByBotToken        map[string]BotAppConfig
	userTokenPostErrCode string // if non-empty, chat.postMessage with userToken returns this Slack API error
	tsSeq                int
	invites              []string
	posts                []hybridRecordedPost
	updates              []recordedUpdate
	deletes              []recordedDelete

	wsMu    sync.Mutex
	wsConns map[string]*websocket.Conn // appToken -> conn
}

type hybridRecordedPost struct {
	Token    string
	Channel  string
	Text     string
	Blocks   []MarkdownBlock
	ThreadTS string
	Username string
	IconURL  string
	TS       string
}

func newHybridMockSlack(t *testing.T, primaryBotTok, primaryAppTok, userTok, ownerU string, apps []BotAppConfig) *hybridMockSlack {
	t.Helper()
	m := &hybridMockSlack{
		t:               t,
		primaryBotToken: primaryBotTok,
		primaryAppToken: primaryAppTok,
		primaryUserID:   "U_PRIMARY_BRIDGE",
		primaryBotID:    "B_PRIMARY_BRIDGE",
		userToken:       userTok,
		ownerUserID:     ownerU,
		appByAppToken:   make(map[string]BotAppConfig),
		appByBotToken:   make(map[string]BotAppConfig),
		wsConns:         make(map[string]*websocket.Conn),
	}
	for _, a := range apps {
		m.appByAppToken[a.SlackAppToken] = a
		m.appByBotToken[a.SlackBotToken] = a
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth.test", m.handleAuthTest)
	mux.HandleFunc("/api/conversations.open", m.handleConversationsOpen)
	mux.HandleFunc("/api/conversations.list", m.handleConversationsList)
	mux.HandleFunc("/api/conversations.invite", m.handleConversationsInvite)
	mux.HandleFunc("/api/apps.connections.open", m.handleConnectionsOpen)
	mux.HandleFunc("/ws/", m.handleWS)
	mux.HandleFunc("/api/chat.postMessage", m.handlePostMessage)
	mux.HandleFunc("/api/chat.update", m.handleUpdateMessage)
	mux.HandleFunc("/api/chat.delete", m.handleDeleteMessage)

	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)
	return m
}

func (m *hybridMockSlack) apiURL() string { return m.srv.URL + "/api" }

func (m *hybridMockSlack) bearer(r *http.Request) string {
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

func (m *hybridMockSlack) handleAuthTest(w http.ResponseWriter, r *http.Request) {
	tok := m.bearer(r)
	if tok == m.primaryBotToken {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":      true,
			"user_id": m.primaryUserID,
			"bot_id":  m.primaryBotID,
		})
		return
	}
	m.mu.Lock()
	app, ok := m.appByBotToken[tok]
	m.mu.Unlock()
	if !ok {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "invalid_auth"})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":      true,
		"user_id": app.SlackBotUserID,
		"bot_id":  app.SlackBotID,
	})
}

func (m *hybridMockSlack) handleConversationsOpen(w http.ResponseWriter, r *http.Request) {
	tok := m.bearer(r)
	m.mu.Lock()
	app, ok := m.appByBotToken[tok]
	m.mu.Unlock()
	if !ok {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "invalid_auth"})
		return
	}
	dmID := app.SlackDMChannelID
	if dmID == "" {
		dmID = "D_OPEN_" + app.GianMemberID
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":      true,
		"channel": map[string]any{"id": dmID},
	})
}

func (m *hybridMockSlack) handleConversationsList(w http.ResponseWriter, r *http.Request) {
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channels": []SlackChannel{}})
}

func (m *hybridMockSlack) handleConversationsInvite(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Channel string `json:"channel"`
		Users   string `json:"users"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	m.mu.Lock()
	m.invites = append(m.invites, body.Channel+":"+body.Users)
	m.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func (m *hybridMockSlack) handleConnectionsOpen(w http.ResponseWriter, r *http.Request) {
	tok := m.bearer(r)
	if tok != m.primaryAppToken {
		m.mu.Lock()
		_, ok := m.appByAppToken[tok]
		m.mu.Unlock()
		if !ok {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "invalid_auth"})
			return
		}
	}
	wsURL := "ws" + strings.TrimPrefix(m.srv.URL, "http") + "/ws/" + tok
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "url": wsURL})
}

func (m *hybridMockSlack) handleWS(w http.ResponseWriter, r *http.Request) {
	appTok := strings.TrimPrefix(r.URL.Path, "/ws/")
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	conn, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	m.wsMu.Lock()
	m.wsConns[appTok] = conn
	_ = conn.WriteJSON(map[string]any{"type": "hello"})
	m.wsMu.Unlock()

	for {
		var ack map[string]any
		if err := conn.ReadJSON(&ack); err != nil {
			return
		}
	}
}

func (m *hybridMockSlack) waitAllWSReady(t *testing.T, expectedTokens ...string) {
	t.Helper()
	waitUntil(t, 5*time.Second, "all Socket Mode WS connections ready", func() bool {
		m.wsMu.Lock()
		defer m.wsMu.Unlock()
		for _, tok := range expectedTokens {
			if m.wsConns[tok] == nil {
				return false
			}
		}
		return true
	})
}

func (m *hybridMockSlack) broadcastEvent(envelopePrefix string, ev SlackEvent) {
	evRaw, _ := json.Marshal(ev)
	m.wsMu.Lock()
	defer m.wsMu.Unlock()
	i := 0
	for _, conn := range m.wsConns {
		i++
		envID := fmt.Sprintf("%s-%d", envelopePrefix, i)
		payload, _ := json.Marshal(EventsAPIWrapper{
			Type:    "event_callback",
			EventID: "Ev-" + envID,
			Event:   evRaw,
		})
		_ = conn.WriteJSON(SocketModeEnvelope{
			EnvelopeID: envID,
			Type:       "events_api",
			Payload:    payload,
		})
	}
}

func (m *hybridMockSlack) handlePostMessage(w http.ResponseWriter, r *http.Request) {
	tok := m.bearer(r)
	var body struct {
		Channel  string          `json:"channel"`
		Text     string          `json:"text"`
		Blocks   []MarkdownBlock `json:"blocks"`
		ThreadTS string          `json:"thread_ts"`
		Username string          `json:"username"`
		IconURL  string          `json:"icon_url"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	m.mu.Lock()
	if tok == m.userToken && m.userTokenPostErrCode != "" {
		errCode := m.userTokenPostErrCode
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": errCode})
		return
	}
	m.tsSeq++
	ts := fmt.Sprintf("1700000000.%06d", m.tsSeq)
	m.posts = append(m.posts, hybridRecordedPost{
		Token:    tok,
		Channel:  body.Channel,
		Text:     body.Text,
		Blocks:   body.Blocks,
		ThreadTS: body.ThreadTS,
		Username: body.Username,
		IconURL:  body.IconURL,
		TS:       ts,
	})
	m.mu.Unlock()

	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": ts, "channel": body.Channel})
}

func (m *hybridMockSlack) handleUpdateMessage(w http.ResponseWriter, r *http.Request) {
	tok := m.bearer(r)
	var body struct {
		Channel string `json:"channel"`
		TS      string `json:"ts"`
		Text    string `json:"text"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	m.mu.Lock()
	m.updates = append(m.updates, recordedUpdate{Token: tok, Channel: body.Channel, TS: body.TS, Text: body.Text})
	m.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": body.TS})
}

func (m *hybridMockSlack) handleDeleteMessage(w http.ResponseWriter, r *http.Request) {
	tok := m.bearer(r)
	var body struct {
		Channel string `json:"channel"`
		TS      string `json:"ts"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	m.mu.Lock()
	m.deletes = append(m.deletes, recordedDelete{Token: tok, Channel: body.Channel, TS: body.TS})
	m.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func TestHybridNativeDMOverrideAndChannelScopedBackfill(t *testing.T) {
	ctx := context.Background()

	gianDB, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("open gian sqlite: %v", err)
	}
	defer gianDB.Close()

	svc := core.New(gianDB, nil, nil)
	companyID := "co-hybrid-dm"
	ownerActor := c.Actor{Kind: c.Human, ID: "mem-owner"}
	devBot := c.Actor{Kind: c.Bot, ID: "mem-dev-bot", HostID: "dev-1"}

	gianSrv := httptest.NewServer(httpapi.New(svc, testGianAuth{
		companyID: companyID,
		owner:     ownerActor,
		bots:      []c.Actor{devBot},
	}))
	defer gianSrv.Close()

	client, err := sdk.NewRemote(sdk.RemoteConfig{
		BaseURL: gianSrv.URL,
		Auth:    staticBearer("tok"),
	})
	if err != nil {
		t.Fatalf("new remote: %v", err)
	}

	dmConv, err := client.GetOrCreateDM(ctx, c.GetOrCreateDMCmd{
		OpID:         "op-dm-1",
		Actor:        ownerActor,
		CompanyID:    companyID,
		PeerMemberID: devBot.ID,
		PeerKind:     c.Bot,
		PeerHostID:   devBot.HostID,
	})
	if err != nil {
		t.Fatalf("create dm: %v", err)
	}

	// Seed root + reply in Gian DM.
	rootMsg, err := client.SendMessage(ctx, c.SendMessageCmd{
		ClientMsgID:    "dm-root-1",
		Actor:          devBot,
		ConversationID: dmConv.ID,
		Body:           "Hello from **GianDev**!",
	})
	if err != nil {
		t.Fatalf("send root: %v", err)
	}
	replyMsg, err := client.SendMessage(ctx, c.SendMessageCmd{
		ClientMsgID:    "dm-reply-1",
		Actor:          ownerActor,
		ConversationID: dmConv.ID,
		RootID:         rootMsg.ID,
		Body:           "Reply from Gian Desktop",
	})
	if err != nil {
		t.Fatalf("send reply: %v", err)
	}

	mapStore, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer mapStore.Close()

	// Pre-populate legacy #dm-xxx mapping (C_OLD_DM) and old message_map rows!
	if err := mapStore.SetChannelMap(dmConv.ID, "C_OLD_DM"); err != nil {
		t.Fatalf("set legacy channel map: %v", err)
	}
	if err := mapStore.PutMessageMap(MessageMapping{
		GianMsgID:      rootMsg.ID,
		GianConvID:     dmConv.ID,
		SlackChannelID: "C_OLD_DM",
		SlackTS:        "1699999999.000001",
		Origin:         OriginGian,
		SlackTokenKind: TokenKindBot,
		LastBody:       rootMsg.Body,
	}); err != nil {
		t.Fatalf("put legacy root message_map: %v", err)
	}

	// Configure per-bot app WITHOUT slack_bot_user_id / slack_dm_channel_id so InitBotApps resolves them!
	serverBotMeta := BotAppConfig{
		GianMemberID:     devBot.ID,
		DisplayName:      "GianDev Developer",
		SlackBotUserID:   "U_DEV_BOT",
		SlackBotID:       "B_DEV_BOT",
		SlackDMChannelID: "D_NATIVE_DEV",
		SlackBotToken:    "xoxb-dev-bot",
		SlackAppToken:    "xapp-dev-bot",
	}
	mockSlack := newHybridMockSlack(t, "xoxb-primary", "xapp-primary", "xoxp-owner", "U_OWNER", []BotAppConfig{serverBotMeta})
	// Force xoxp-owner to fail with missing_scope so owner DM fallback is exercised!
	mockSlack.userTokenPostErrCode = "missing_scope"

	ownerProf := MemberProfile{ID: ownerActor.ID, Kind: c.Human, Handle: "rich", DisplayName: "Rich"}
	devProf := MemberProfile{ID: devBot.ID, Kind: c.Bot, Handle: "giandev", DisplayName: "GianDev Developer"}

	cfg := Config{
		SlackBotToken:    "xoxb-primary",
		SlackAppToken:    "xapp-primary",
		SlackUserToken:   "xoxp-owner",
		SlackOwnerUserID: "U_OWNER",
		SlackAPIBaseURL:  mockSlack.apiURL(),
		GianIMURL:        gianSrv.URL,
		BotApps: []BotAppConfig{
			{
				GianMemberID:  devBot.ID,
				DisplayName:   "GianDev Developer",
				SlackBotToken: "xoxb-dev-bot",
				SlackAppToken: "xapp-dev-bot",
			},
		},
	}

	bridge, err := New(cfg, Dependencies{
		GianClient: client,
		Directory: staticDirectory{
			companyID: companyID,
			owner:     ownerProf,
			members:   []MemberProfile{ownerProf, devProf},
		},
		Store:       mapStore,
		Slack:       NewSlackClient(mockSlack.apiURL(), "xoxb-primary", "xapp-primary", "xoxp-owner", nil),
		CompanyID:   companyID,
		OwnerMember: ownerProf,
		Logger:      log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("new bridge: %v", err)
	}
	if err := bridge.InitBotApps(ctx); err != nil {
		t.Fatalf("InitBotApps: %v", err)
	}
	if err := bridge.EnsureChannels(ctx); err != nil {
		t.Fatalf("EnsureChannels: %v", err)
	}

	// Verify channel_map was overridden from C_OLD_DM -> D_NATIVE_DEV.
	gotChan, ok, err := mapStore.SlackChannelForGian(dmConv.ID)
	if err != nil || !ok || gotChan != "D_NATIVE_DEV" {
		t.Fatalf("expected DM channel override to D_NATIVE_DEV, got %q (ok=%v err=%v)", gotChan, ok, err)
	}

	// Backfill should re-mirror both root and reply into D_NATIVE_DEV without colliding with C_OLD_DM!
	if err := bridge.Backfill(ctx, 10); err != nil {
		t.Fatalf("Backfill: %v", err)
	}

	mockSlack.mu.Lock()
	posts := append([]hybridRecordedPost(nil), mockSlack.posts...)
	mockSlack.mu.Unlock()

	if len(posts) != 2 {
		t.Fatalf("expected 2 posts in D_NATIVE_DEV, got %d: %+v", len(posts), posts)
	}
	// Post 0: Bot message posted natively via dev bot token, no username override, with markdown blocks.
	if posts[0].Channel != "D_NATIVE_DEV" || posts[0].Token != "xoxb-dev-bot" || posts[0].Username != "" {
		t.Fatalf("expected native bot DM post without username override, got %+v", posts[0])
	}
	if len(posts[0].Blocks) == 0 || posts[0].Blocks[0].Type != "markdown" {
		t.Fatalf("expected Block Kit markdown blocks on native bot post, got %+v", posts[0].Blocks)
	}
	// Post 1: Owner message fell back to dev bot token with prefix and threaded under the NEW D_NATIVE_DEV ts!
	if posts[1].Channel != "D_NATIVE_DEV" || posts[1].Token != "xoxb-dev-bot" || posts[1].ThreadTS != posts[0].TS {
		t.Fatalf("expected owner fallback reply in D_NATIVE_DEV threaded under %s, got %+v", posts[0].TS, posts[1])
	}
	if !strings.Contains(posts[1].Text, "You (via Gian Desktop):") || !strings.Contains(posts[1].Text, "Reply from Gian Desktop") {
		t.Fatalf("expected owner fallback prefix, got %q", posts[1].Text)
	}

	// Second backfill must be idempotent (0 additional posts).
	if err := bridge.Backfill(ctx, 10); err != nil {
		t.Fatalf("second Backfill: %v", err)
	}
	mockSlack.mu.Lock()
	afterSecond := len(mockSlack.posts)
	mockSlack.mu.Unlock()
	if afterSecond != 2 {
		t.Fatalf("expected idempotent backfill (2 posts), got %d", afterSecond)
	}

	// Editing the owner fallback message in Gian should update via the dev bot token!
	if err := bridge.HandleGianEvent(ctx, c.Event{
		Type: c.MessageUpdated,
		Payload: mustMarshal(t, c.Message{
			ID:             replyMsg.ID,
			ConversationID: dmConv.ID,
			Sender:         ownerActor,
			Body:           "Reply from Gian Desktop (edited)",
		}),
	}); err != nil {
		t.Fatalf("HandleGianEvent MessageUpdated: %v", err)
	}
	mockSlack.mu.Lock()
	updates := append([]recordedUpdate(nil), mockSlack.updates...)
	mockSlack.mu.Unlock()
	if len(updates) != 1 || updates[0].Token != "xoxb-dev-bot" || updates[0].TS != posts[1].TS {
		t.Fatalf("expected chat.update via dev bot token, got %+v", updates)
	}
}

func TestHybridMultiListenerDedupEchoPreventionAndSharedChannelRouting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	gianDB, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("open gian sqlite: %v", err)
	}
	defer gianDB.Close()

	svc := core.New(gianDB, nil, nil)
	companyID := "co-hybrid-rt"
	ownerActor := c.Actor{Kind: c.Human, ID: "mem-owner"}
	devBot := c.Actor{Kind: c.Bot, ID: "mem-dev-bot", HostID: "dev-1"}
	legacyBot := c.Actor{Kind: c.Bot, ID: "mem-legacy-bot", HostID: "dev-1"}

	gianSrv := httptest.NewServer(httpapi.New(svc, testGianAuth{
		companyID: companyID,
		owner:     ownerActor,
		bots:      []c.Actor{devBot, legacyBot},
	}))
	defer gianSrv.Close()

	client, err := sdk.NewRemote(sdk.RemoteConfig{
		BaseURL: gianSrv.URL,
		Auth:    staticBearer("tok"),
	})
	if err != nil {
		t.Fatalf("new remote: %v", err)
	}

	chConv, err := client.CreateConversation(ctx, c.CreateConversationCmd{
		OpID:      "op-ch-1",
		Actor:     ownerActor,
		CompanyID: companyID,
		Kind:      c.Channel,
		Name:      "gian-dev",
	})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	for _, bActor := range []c.Actor{devBot, legacyBot} {
		if err := client.UpsertMember(ctx, c.UpsertMemberCmd{
			OpID:           "op-add-" + bActor.ID,
			Actor:          ownerActor,
			ConversationID: chConv.ID,
			Member:         c.Member{Actor: bActor, Role: c.Participant},
		}); err != nil {
			t.Fatalf("upsert bot: %v", err)
		}
	}

	const slackChanID = "C_SHARED_DEV"
	devApp := BotAppConfig{
		GianMemberID:     devBot.ID,
		DisplayName:      "GianDev Developer",
		SlackAppID:       "A_DEV",
		SlackBotUserID:   "U_DEV_BOT",
		SlackBotID:       "B_DEV_BOT",
		SlackDMChannelID: "D_DEV_DM",
		SlackBotToken:    "xoxb-dev-bot",
		SlackAppToken:    "xapp-dev-bot",
	}
	mockSlack := newHybridMockSlack(t, "xoxb-primary", "xapp-primary", "xoxp-owner", "U_OWNER", []BotAppConfig{devApp})

	mapStore, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer mapStore.Close()

	ownerProf := MemberProfile{ID: ownerActor.ID, Kind: c.Human, Handle: "rich", DisplayName: "Rich"}
	devProf := MemberProfile{ID: devBot.ID, Kind: c.Bot, Handle: "giandev", DisplayName: "GianDev Developer"}
	legacyProf := MemberProfile{ID: legacyBot.ID, Kind: c.Bot, Handle: "legacy", DisplayName: "Legacy Bot"}

	bridge, err := New(Config{
		SlackBotToken:    "xoxb-primary",
		SlackAppToken:    "xapp-primary",
		SlackUserToken:   "xoxp-owner",
		SlackOwnerUserID: "U_OWNER",
		SlackAPIBaseURL:  mockSlack.apiURL(),
		GianIMURL:        gianSrv.URL,
		ChannelMap:       map[string]string{chConv.ID: slackChanID},
		BotApps:          []BotAppConfig{devApp},
	}, Dependencies{
		GianClient: client,
		Directory: staticDirectory{
			companyID: companyID,
			owner:     ownerProf,
			members:   []MemberProfile{ownerProf, devProf, legacyProf},
		},
		Store:       mapStore,
		Slack:       NewSlackClient(mockSlack.apiURL(), "xoxb-primary", "xapp-primary", "xoxp-owner", nil),
		CompanyID:   companyID,
		OwnerMember: ownerProf,
		Logger:      log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("new bridge: %v", err)
	}

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- bridge.Run(ctx)
	}()

	// Wait for BOTH Socket Mode connections (primary + per-bot app) to connect!
	mockSlack.waitAllWSReady(t, "xapp-primary", "xapp-dev-bot")
	time.Sleep(100 * time.Millisecond)

	// 1. Broadcast the SAME owner message (with native <@U_DEV_BOT> mention) to BOTH Socket Mode listeners!
	mockSlack.broadcastEvent("dup-msg", SlackEvent{
		Type:        "message",
		Channel:     slackChanID,
		ChannelType: "group",
		User:        "U_OWNER",
		Text:        "Hey <@U_DEV_BOT> please ship this",
		TS:          "1700000500.000001",
	})

	// 2. Also broadcast echo events from primary bot and per-bot app (including without bot_id) -> MUST be ignored!
	mockSlack.broadcastEvent("echo-primary", SlackEvent{
		Type:        "message",
		Channel:     slackChanID,
		ChannelType: "group",
		User:        mockSlack.primaryUserID,
		Text:        "Primary bot echo",
		TS:          "1700000500.000002",
	})
	mockSlack.broadcastEvent("echo-dev-bot", SlackEvent{
		Type:        "message",
		Channel:     slackChanID,
		ChannelType: "group",
		User:        devApp.SlackBotUserID,
		Text:        "Dev bot echo without bot_id",
		TS:          "1700000500.000003",
	})

	waitUntil(t, 3*time.Second, "deduplicated Slack message mirrored to Gian-IM", func() bool {
		msgs, err := client.ListMessages(ctx, chConv.ID, "")
		return err == nil && len(msgs) >= 1
	})
	time.Sleep(150 * time.Millisecond)

	msgs, err := client.ListMessages(ctx, chConv.ID, "")
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected EXACTLY 1 message in Gian-IM (dedup + echo prevention), got %d: %+v", len(msgs), msgs)
	}
	if msgs[0].Body != "Hey @GianDev Developer please ship this" {
		t.Fatalf("unexpected rewritten body: %q", msgs[0].Body)
	}
	if len(msgs[0].Mentions) != 1 || msgs[0].Mentions[0].ID != devBot.ID {
		t.Fatalf("expected native <@U_DEV_BOT> mention resolved to %s, got %+v", devBot.ID, msgs[0].Mentions)
	}

	// 3. Broadcast duplicate reaction_added to BOTH Socket Mode listeners -> toggled EXACTLY ONCE!
	mockSlack.broadcastEvent("dup-react", SlackEvent{
		Type:     "reaction_added",
		User:     "U_OWNER",
		Reaction: "fire",
		EventTS:  "1700000500.000099",
		Item:     &SlackReactionItem{Type: "message", Channel: slackChanID, TS: "1700000500.000001"},
	})
	waitUntil(t, 3*time.Second, "reaction mirrored once", func() bool {
		m, err := client.GetMessage(ctx, chConv.ID, msgs[0].ID)
		return err == nil && len(m.Reactions) == 1 && m.Reactions[0].Emoji == "🔥"
	})
	time.Sleep(150 * time.Millisecond)
	mAfterReact, err := client.GetMessage(ctx, chConv.ID, msgs[0].ID)
	if err != nil || len(mAfterReact.Reactions) != 1 || mAfterReact.Reactions[0].Count != 1 {
		t.Fatalf("expected reaction count 1 after duplicate deliveries, got %+v (err=%v)", mAfterReact.Reactions, err)
	}

	// 4. Outbound shared channel routing:
	//    - devBot (has native Slack App) -> invited via primary client + posted via devBot's own token (no username override)
	//    - legacyBot (no native Slack App) -> posted via primary client with username="Legacy Bot"
	if _, err := client.SendMessage(ctx, c.SendMessageCmd{
		ClientMsgID:    "gian-dev-1",
		Actor:          devBot,
		ConversationID: chConv.ID,
		Body:           "Shipping now, cc @GianDev Developer!",
	}); err != nil {
		t.Fatalf("send devBot msg: %v", err)
	}
	if _, err := client.SendMessage(ctx, c.SendMessageCmd{
		ClientMsgID:    "gian-legacy-1",
		Actor:          legacyBot,
		ConversationID: chConv.ID,
		Body:           "Legacy fallback ping @giandev",
	}); err != nil {
		t.Fatalf("send legacyBot msg: %v", err)
	}

	waitUntil(t, 3*time.Second, "both hybrid outbound posts mirrored to Slack", func() bool {
		mockSlack.mu.Lock()
		defer mockSlack.mu.Unlock()
		return len(mockSlack.posts) >= 2
	})

	mockSlack.mu.Lock()
	posts := append([]hybridRecordedPost(nil), mockSlack.posts...)
	invites := append([]string(nil), mockSlack.invites...)
	mockSlack.mu.Unlock()

	if len(invites) != 1 || invites[0] != slackChanID+":U_DEV_BOT" {
		t.Fatalf("expected primary client to invite U_DEV_BOT to %s, got invites=%v", slackChanID, invites)
	}
	if posts[0].Token != "xoxb-dev-bot" || posts[0].Username != "" || posts[0].Text != "Shipping now, cc <@U_DEV_BOT>!" {
		t.Fatalf("expected native per-bot post with rewritten mention, got %+v", posts[0])
	}
	if posts[1].Token != "xoxb-primary" || posts[1].Username != "Legacy Bot" || posts[1].Text != "Legacy fallback ping <@U_DEV_BOT>" {
		t.Fatalf("expected single-app fallback post with username override and rewritten mention, got %+v", posts[1])
	}

	cancel()
	if err := <-runErrCh; err != nil && err != context.Canceled {
		t.Fatalf("unexpected bridge exit error: %v", err)
	}
}

func mustMarshal(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}
