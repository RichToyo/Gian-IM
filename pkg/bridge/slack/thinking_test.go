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
)

type recordedAssistantStatus struct {
	Token              string
	ChannelID          string
	ThreadTS           string
	Status             string
	LoadingMessages    []string
	HasLoadingMessages bool
}

// thinkingMockSlack records assistant.threads.setStatus / reactions.add / reactions.remove /
// chat.postMessage across primary and per-bot tokens and supports error injection.
type thinkingMockSlack struct {
	srv *httptest.Server

	mu                   sync.Mutex
	tsSeq                int
	invalidNames         map[string]bool
	assistantStatusError string
	assistantStatuses    []recordedAssistantStatus
	reactions            []recordedReaction
	posts                []recordedPost
	primaryBotToken      string
	primaryBotUserID     string
	primaryBotID         string
	botAppsByBotToken    map[string]BotAppConfig
}

func newThinkingMockSlack(t *testing.T, primaryBotTok string, apps []BotAppConfig) *thinkingMockSlack {
	t.Helper()
	m := &thinkingMockSlack{
		invalidNames:      make(map[string]bool),
		primaryBotToken:   primaryBotTok,
		primaryBotUserID:  "U_PRIMARY_BOT",
		primaryBotID:      "B_PRIMARY_BOT",
		botAppsByBotToken: make(map[string]BotAppConfig),
	}
	for _, a := range apps {
		m.botAppsByBotToken[a.SlackBotToken] = a
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth.test", func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if tok == m.primaryBotToken {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "user_id": m.primaryBotUserID, "bot_id": m.primaryBotID,
			})
			return
		}
		m.mu.Lock()
		app, ok := m.botAppsByBotToken[tok]
		m.mu.Unlock()
		if ok {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "user_id": app.SlackBotUserID, "bot_id": app.SlackBotID,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "invalid_auth"})
	})
	mux.HandleFunc("/api/conversations.open", func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		m.mu.Lock()
		app, ok := m.botAppsByBotToken[tok]
		m.mu.Unlock()
		if !ok {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "invalid_auth"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true, "channel": map[string]any{"id": app.SlackDMChannelID},
		})
	})
	mux.HandleFunc("/api/conversations.invite", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/chat.postMessage", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Channel  string `json:"channel"`
			Text     string `json:"text"`
			ThreadTS string `json:"thread_ts"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		m.mu.Lock()
		m.tsSeq++
		ts := fmt.Sprintf("1700000900.%06d", m.tsSeq)
		m.posts = append(m.posts, recordedPost{
			Token:    tok,
			Channel:  body.Channel,
			Text:     body.Text,
			ThreadTS: body.ThreadTS,
			TS:       ts,
		})
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": ts})
	})
	mux.HandleFunc("/api/reactions.add", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Channel   string `json:"channel"`
			Timestamp string `json:"timestamp"`
			Name      string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		m.mu.Lock()
		invalid := m.invalidNames[body.Name]
		m.reactions = append(m.reactions, recordedReaction{
			Action:  "add",
			Token:   tok,
			Channel: body.Channel,
			TS:      body.Timestamp,
			Name:    body.Name,
		})
		m.mu.Unlock()
		if invalid {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "invalid_name"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/reactions.remove", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Channel   string `json:"channel"`
			Timestamp string `json:"timestamp"`
			Name      string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		m.mu.Lock()
		m.reactions = append(m.reactions, recordedReaction{
			Action:  "remove",
			Token:   tok,
			Channel: body.Channel,
			TS:      body.Timestamp,
			Name:    body.Name,
		})
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/assistant.threads.setStatus", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			ChannelID       string   `json:"channel_id"`
			ThreadTS        string   `json:"thread_ts"`
			Status          string   `json:"status"`
			LoadingMessages []string `json:"loading_messages"`
		}
		_ = json.Unmarshal(raw, &body)
		var rawMap map[string]any
		_ = json.Unmarshal(raw, &rawMap)
		_, hasLoadingMessages := rawMap["loading_messages"]

		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		m.mu.Lock()
		errCode := m.assistantStatusError
		m.assistantStatuses = append(m.assistantStatuses, recordedAssistantStatus{
			Token:              tok,
			ChannelID:          body.ChannelID,
			ThreadTS:           body.ThreadTS,
			Status:             body.Status,
			LoadingMessages:    body.LoadingMessages,
			HasLoadingMessages: hasLoadingMessages,
		})
		m.mu.Unlock()
		if errCode != "" {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": errCode})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})

	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)
	return m
}

func (m *thinkingMockSlack) apiURL() string { return m.srv.URL + "/api" }

func (m *thinkingMockSlack) getAssistantStatuses() []recordedAssistantStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]recordedAssistantStatus, len(m.assistantStatuses))
	copy(out, m.assistantStatuses)
	return out
}

func (m *thinkingMockSlack) setAssistantStatusError(code string) {
	m.mu.Lock()
	m.assistantStatusError = code
	m.mu.Unlock()
}

func (m *thinkingMockSlack) getReactions() []recordedReaction {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]recordedReaction, len(m.reactions))
	copy(out, m.reactions)
	return out
}

func (m *thinkingMockSlack) getPosts() []recordedPost {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]recordedPost, len(m.posts))
	copy(out, m.posts)
	return out
}

type thinkingHarness struct {
	ctx        context.Context
	bridge     *Bridge
	gian       sdk.Client
	store      *Store
	mockSlack  *thinkingMockSlack
	companyID  string
	ownerActor c.Actor
	botA       c.Actor // has native Slack Bot App
	botB       c.Actor // uses primary Gian Bridge client
	dmConvA    c.Conversation
	dmConvB    c.Conversation
	chanConv   c.Conversation
}

func newThinkingHarness(t *testing.T, thinkingEmoji string) *thinkingHarness {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()

	const (
		companyID      = "co_think"
		ownerSlackU    = "U_OWNER_1"
		primaryBotTok  = "xoxb-primary"
		primaryAppTok  = "xapp-primary"
		userTok        = "xoxp-owner"
		botASlackTok   = "xoxb-bot-a"
		botAAppTok     = "xapp-bot-a"
		botASlackUser  = "U_BOT_A"
		botASlackBotID = "B_BOT_A"
		botADMChan     = "D_BOT_A"
		botBDMChan     = "C_DM_BOT_B"
		sharedChan     = "C_SHARED_1"
	)

	ownerActor := c.Actor{Kind: c.Human, ID: "mem_owner"}
	botA := c.Actor{Kind: c.Bot, ID: "mem_bot_a", HostID: "host_1"}
	botB := c.Actor{Kind: c.Bot, ID: "mem_bot_b", HostID: "host_1"}

	gianDB, err := sqlite.Open(filepath.Join(tmpDir, "gian.db"))
	if err != nil {
		t.Fatalf("open gian sqlite: %v", err)
	}
	t.Cleanup(func() { _ = gianDB.Close() })

	svc := core.New(gianDB, nil, nil)
	gianSrv := httptest.NewServer(httpapi.New(svc, testGianAuth{
		companyID: companyID,
		owner:     ownerActor,
		bots:      []c.Actor{botA, botB},
	}))
	t.Cleanup(gianSrv.Close)

	gianClient, err := sdk.NewRemote(sdk.RemoteConfig{
		BaseURL: gianSrv.URL,
		Auth:    staticBearer("test-tok"),
	})
	if err != nil {
		t.Fatalf("new gian remote client: %v", err)
	}

	dmConvA, err := gianClient.GetOrCreateDM(ctx, c.GetOrCreateDMCmd{
		OpID:         "op-dm-a",
		CompanyID:    companyID,
		Actor:        ownerActor,
		PeerMemberID: botA.ID,
		PeerKind:     c.Bot,
		PeerHostID:   botA.HostID,
	})
	if err != nil {
		t.Fatalf("open dm A: %v", err)
	}
	dmConvB, err := gianClient.GetOrCreateDM(ctx, c.GetOrCreateDMCmd{
		OpID:         "op-dm-b",
		CompanyID:    companyID,
		Actor:        ownerActor,
		PeerMemberID: botB.ID,
		PeerKind:     c.Bot,
		PeerHostID:   botB.HostID,
	})
	if err != nil {
		t.Fatalf("open dm B: %v", err)
	}
	chanConv, err := gianClient.CreateConversation(ctx, c.CreateConversationCmd{
		OpID:      "op-chan-1",
		CompanyID: companyID,
		Actor:     ownerActor,
		Kind:      c.Channel,
		Name:      "engineering",
	})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	for _, bAct := range []c.Actor{botA, botB} {
		if err := gianClient.UpsertMember(ctx, c.UpsertMemberCmd{
			OpID:           "op-inv-" + bAct.ID,
			Actor:          ownerActor,
			ConversationID: chanConv.ID,
			Member:         c.Member{Actor: bAct, Role: c.Participant, HostID: bAct.HostID},
		}); err != nil {
			t.Fatalf("upsert member %s: %v", bAct.ID, err)
		}
	}

	botApps := []BotAppConfig{
		{
			GianMemberID:     botA.ID,
			DisplayName:      "Bot Alpha",
			SlackBotUserID:   botASlackUser,
			SlackBotID:       botASlackBotID,
			SlackDMChannelID: botADMChan,
			SlackBotToken:    botASlackTok,
			SlackAppToken:    botAAppTok,
		},
	}

	mockSlack := newThinkingMockSlack(t, primaryBotTok, botApps)
	mapStore, err := OpenStore(filepath.Join(tmpDir, "mapping.db"))
	if err != nil {
		t.Fatalf("open mapping store: %v", err)
	}
	t.Cleanup(func() { _ = mapStore.Close() })

	if err := mapStore.SetChannelMap(dmConvA.ID, botADMChan); err != nil {
		t.Fatalf("map dm A: %v", err)
	}
	if err := mapStore.SetChannelMap(dmConvB.ID, botBDMChan); err != nil {
		t.Fatalf("map dm B: %v", err)
	}
	if err := mapStore.SetChannelMap(chanConv.ID, sharedChan); err != nil {
		t.Fatalf("map channel: %v", err)
	}

	ownerProfile := MemberProfile{ID: ownerActor.ID, Kind: c.Human, Handle: "rich", DisplayName: "Rich"}
	botAProfile := MemberProfile{ID: botA.ID, Kind: c.Bot, Handle: "alpha", DisplayName: "Bot Alpha"}
	botBProfile := MemberProfile{ID: botB.ID, Kind: c.Bot, Handle: "beta", DisplayName: "Bot Beta"}

	cfg := Config{
		SlackBotToken:    primaryBotTok,
		SlackAppToken:    primaryAppTok,
		SlackUserToken:   userTok,
		SlackOwnerUserID: ownerSlackU,
		SlackAPIBaseURL:  mockSlack.apiURL(),
		GianIMURL:        gianSrv.URL,
		BotApps:          botApps,
		ThinkingEmoji:    thinkingEmoji,
	}

	bridge, err := New(cfg, Dependencies{
		GianClient: gianClient,
		Directory: staticDirectory{
			companyID: companyID,
			owner:     ownerProfile,
			members:   []MemberProfile{ownerProfile, botAProfile, botBProfile},
		},
		Store:       mapStore,
		Slack:       NewSlackClient(mockSlack.apiURL(), primaryBotTok, primaryAppTok, userTok, nil),
		CompanyID:   companyID,
		OwnerMember: ownerProfile,
		Logger:      log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("new bridge: %v", err)
	}
	t.Cleanup(func() { _ = bridge.Close() })

	if err := bridge.RefreshMembers(ctx); err != nil {
		t.Fatalf("RefreshMembers: %v", err)
	}
	if err := bridge.InitBotApps(ctx); err != nil {
		t.Fatalf("InitBotApps: %v", err)
	}

	return &thinkingHarness{
		ctx:        ctx,
		bridge:     bridge,
		gian:       gianClient,
		store:      mapStore,
		mockSlack:  mockSlack,
		companyID:  companyID,
		ownerActor: ownerActor,
		botA:       botA,
		botB:       botB,
		dmConvA:    dmConvA,
		dmConvB:    dmConvB,
		chanConv:   chanConv,
	}
}

func makeGianMsgEvent(msg c.Message) c.Event {
	raw, _ := json.Marshal(msg)
	return c.Event{
		Seq:            msg.Seq,
		ConversationID: msg.ConversationID,
		Type:           c.MessageCreated,
		Payload:        raw,
		CreatedAt:      time.Now(),
	}
}

func TestThinkingConfigNormalizationAndEnvLoading(t *testing.T) {
	if got := NormalizeThinkingEmoji(""); got != DefaultThinkingEmoji {
		t.Fatalf("empty -> %q, want %q", got, DefaultThinkingEmoji)
	}
	if got := NormalizeThinkingEmoji(" :gian_thinking: "); got != "gian_thinking" {
		t.Fatalf("colon-wrapped -> %q, want gian_thinking", got)
	}
	if got := NormalizeThinkingEmoji(":custom_spin:"); got != "custom_spin" {
		t.Fatalf(":custom_spin: -> %q, want custom_spin", got)
	}
	for _, offVal := range []string{"off", "OFF", "none", "None", ":off:", ":none:"} {
		if got := NormalizeThinkingEmoji(offVal); got != "off" {
			t.Fatalf("%q -> %q, want off", offVal, got)
		}
	}

	tmpDir := t.TempDir()
	envPath := filepath.Join(tmpDir, "test.env")
	if err := os.WriteFile(envPath, []byte("SLACK_THINKING_EMOJI=:my_spinner:\n"), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	t.Setenv("SLACK_THINKING_EMOJI", "")
	// Unset env so env file value is read.
	_ = os.Unsetenv("SLACK_THINKING_EMOJI")
	cfg, err := LoadConfig(envPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.ThinkingEmoji != "my_spinner" {
		t.Fatalf("expected my_spinner from env file, got %q", cfg.ThinkingEmoji)
	}
}

func TestThinkingImmediateDMBothDirectionsAndThreadRootMatch(t *testing.T) {
	h := newThinkingHarness(t, "")

	// 1. Slack -> Gian-IM in native DM (Bot Alpha): owner sends top-level DM message.
	// Native per-bot app uses assistant.threads.setStatus (with thread_ts == slackTS)
	// AND immediately adds the seen reaction (:eyes:) on the owner's message.
	h.bridge.HandleSlackEvent(h.ctx, SlackEvent{
		Type:        "message",
		Channel:     "D_BOT_A",
		ChannelType: "im",
		User:        "U_OWNER_1",
		TS:          "1700000100.000001",
		Text:        "Hello Bot Alpha!",
	})

	if rx := h.mockSlack.getReactions(); len(rx) != 1 ||
		rx[0].Action != "add" || rx[0].Token != "xoxb-bot-a" ||
		rx[0].Channel != "D_BOT_A" || rx[0].TS != "1700000100.000001" ||
		rx[0].Name != DefaultThinkingEmoji {
		t.Fatalf("expected 1 seen reaction (%s) for native bot app, got %d: %+v", DefaultThinkingEmoji, len(rx), rx)
	}
	st := h.mockSlack.getAssistantStatuses()
	if len(st) != 1 {
		t.Fatalf("expected 1 assistant.threads.setStatus call, got %d: %+v", len(st), st)
	}
	if st[0].Token != "xoxb-bot-a" || st[0].ChannelID != "D_BOT_A" ||
		st[0].ThreadTS != "1700000100.000001" || st[0].Status != defaultAssistantStatus ||
		!st[0].HasLoadingMessages || len(st[0].LoadingMessages) == 0 {
		t.Fatalf("unexpected assistant.threads.setStatus call: %+v", st[0])
	}

	// Find the Gian-IM message ID created for that Slack message.
	mapped, ok, err := h.store.GetMessageBySlackTS("D_BOT_A", "1700000100.000001")
	if err != nil || !ok {
		t.Fatalf("expected message mapping, ok=%v err=%v", ok, err)
	}

	// Bot Alpha replies in a THREAD (RootID == mapped.GianMsgID) -> must clear status bar with status=""!
	botReply, err := h.gian.SendMessage(sdk.WithAsBot(h.ctx, h.botA.ID), c.SendMessageCmd{
		ClientMsgID:    "bot-a-thread-reply-1",
		Actor:          h.botA,
		ConversationID: h.dmConvA.ID,
		RootID:         mapped.GianMsgID,
		Body:           "Working on it, done!",
	})
	if err != nil {
		t.Fatalf("bot A reply: %v", err)
	}
	if err := h.bridge.HandleGianEvent(h.ctx, makeGianMsgEvent(botReply)); err != nil {
		t.Fatalf("HandleGianEvent bot reply: %v", err)
	}

	st = h.mockSlack.getAssistantStatuses()
	if len(st) != 2 {
		t.Fatalf("expected 2 assistant.threads.setStatus calls (set + clear), got %d: %+v", len(st), st)
	}
	if st[1].Token != "xoxb-bot-a" || st[1].ChannelID != "D_BOT_A" ||
		st[1].ThreadTS != "1700000100.000001" || st[1].Status != "" || st[1].HasLoadingMessages {
		t.Fatalf("unexpected assistant.threads.setStatus clear: %+v", st[1])
	}
	if rx := h.mockSlack.getReactions(); len(rx) != 3 ||
		rx[1].Action != "remove" || rx[1].Token != "xoxb-bot-a" ||
		rx[1].Channel != "D_BOT_A" || rx[1].TS != "1700000100.000001" ||
		rx[1].Name != DefaultThinkingEmoji ||
		rx[2].Action != "add" || rx[2].Token != "xoxb-bot-a" ||
		rx[2].Channel != "D_BOT_A" || rx[2].TS != "1700000100.000001" ||
		rx[2].Name != DefaultDoneEmoji {
		t.Fatalf("expected seen add + remove (%s) + done add (%s) for native bot app, got %d: %+v", DefaultThinkingEmoji, DefaultDoneEmoji, len(rx), rx)
	}

	// 2. Gian-IM -> Slack in non-native DM (Bot Beta, uses primary client):
	// Single-app bot continues using reaction emoji.
	ownerMsg, err := h.gian.SendMessage(h.ctx, c.SendMessageCmd{
		ClientMsgID:    "owner-gian-dm-b-1",
		Actor:          h.ownerActor,
		ConversationID: h.dmConvB.ID,
		Body:           "Hey Bot Beta from Gian Desktop",
	})
	if err != nil {
		t.Fatalf("owner send dm B: %v", err)
	}
	if err := h.bridge.HandleGianEvent(h.ctx, makeGianMsgEvent(ownerMsg)); err != nil {
		t.Fatalf("HandleGianEvent owner dm B: %v", err)
	}

	rx := h.mockSlack.getReactions()
	if len(rx) != 4 {
		t.Fatalf("expected 4 reaction calls (Bot A add/remove/done + Bot Beta thinking add), got %d: %+v", len(rx), rx)
	}
	ownerSlackTS := rx[3].TS
	if rx[3].Action != "add" || rx[3].Token != "xoxb-primary" || rx[3].Channel != "C_DM_BOT_B" ||
		rx[3].Name != DefaultThinkingEmoji || ownerSlackTS == "" {
		t.Fatalf("unexpected thinking reaction add for Bot Beta: %+v", rx[3])
	}
	if st2 := h.mockSlack.getAssistantStatuses(); len(st2) != 2 {
		t.Fatalf("expected no assistant.threads.setStatus for non-native Bot Beta, got %d: %+v", len(st2), st2)
	}

	// Bot Beta replies on main timeline (RootID == "") -> must clear reaction on root message and add done reaction!
	botBReply, err := h.gian.SendMessage(sdk.WithAsBot(h.ctx, h.botB.ID), c.SendMessageCmd{
		ClientMsgID:    "bot-b-main-reply-1",
		Actor:          h.botB,
		ConversationID: h.dmConvB.ID,
		Body:           "Got it!",
	})
	if err != nil {
		t.Fatalf("bot B reply: %v", err)
	}
	if err := h.bridge.HandleGianEvent(h.ctx, makeGianMsgEvent(botBReply)); err != nil {
		t.Fatalf("HandleGianEvent bot B reply: %v", err)
	}

	rx = h.mockSlack.getReactions()
	if len(rx) != 6 {
		t.Fatalf("expected 6 reaction calls (Bot A add/remove/done + Bot Beta add/remove/done), got %d: %+v", len(rx), rx)
	}
	if rx[4].Action != "remove" || rx[4].Token != "xoxb-primary" || rx[4].Channel != "C_DM_BOT_B" ||
		rx[4].TS != ownerSlackTS || rx[4].Name != DefaultThinkingEmoji {
		t.Fatalf("unexpected thinking reaction remove for Bot Beta: %+v", rx[4])
	}
	if rx[5].Action != "add" || rx[5].Token != "xoxb-primary" || rx[5].Channel != "C_DM_BOT_B" ||
		rx[5].TS != ownerSlackTS || rx[5].Name != DefaultDoneEmoji {
		t.Fatalf("unexpected done reaction add for Bot Beta: %+v", rx[5])
	}
}

func TestThinkingAssistantThreadReplyUsesSlackThreadTS(t *testing.T) {
	h := newThinkingHarness(t, "")

	// 1. Slack -> Gian-IM: seed root message, then send a thread reply with ThreadTS != TS.
	h.bridge.HandleSlackEvent(h.ctx, SlackEvent{
		Type:        "message",
		Channel:     "D_BOT_A",
		ChannelType: "im",
		User:        "U_OWNER_1",
		TS:          "1700000150.000001",
		Text:        "Thread root in DM",
	})
	rootMap, ok, err := h.store.GetMessageBySlackTS("D_BOT_A", "1700000150.000001")
	if err != nil || !ok {
		t.Fatalf("expected root mapping, ok=%v err=%v", ok, err)
	}
	// Bot replies to root to clear initial status.
	rootReply, err := h.gian.SendMessage(sdk.WithAsBot(h.ctx, h.botA.ID), c.SendMessageCmd{
		ClientMsgID:    "bot-a-root-reply",
		Actor:          h.botA,
		ConversationID: h.dmConvA.ID,
		RootID:         rootMap.GianMsgID,
		Body:           "Root reply",
	})
	if err != nil {
		t.Fatalf("bot root reply: %v", err)
	}
	if err := h.bridge.HandleGianEvent(h.ctx, makeGianMsgEvent(rootReply)); err != nil {
		t.Fatalf("HandleGianEvent root reply: %v", err)
	}

	// Owner sends a follow-up INSIDE the thread (TS != ThreadTS).
	h.bridge.HandleSlackEvent(h.ctx, SlackEvent{
		Type:        "message",
		Channel:     "D_BOT_A",
		ChannelType: "im",
		User:        "U_OWNER_1",
		TS:          "1700000150.000009",
		ThreadTS:    "1700000150.000001",
		Text:        "Follow-up in thread",
	})

	st := h.mockSlack.getAssistantStatuses()
	if len(st) != 3 {
		t.Fatalf("expected 3 status calls (root set, root clear, thread set), got %d: %+v", len(st), st)
	}
	if st[2].ChannelID != "D_BOT_A" || st[2].ThreadTS != "1700000150.000001" || st[2].Status != defaultAssistantStatus {
		t.Fatalf("thread reply must target slackThreadTS (1700000150.000001), got %+v", st[2])
	}

	// Bot replies in that thread -> clears status on slackThreadTS.
	threadReply, err := h.gian.SendMessage(sdk.WithAsBot(h.ctx, h.botA.ID), c.SendMessageCmd{
		ClientMsgID:    "bot-a-thread-reply-2",
		Actor:          h.botA,
		ConversationID: h.dmConvA.ID,
		RootID:         rootMap.GianMsgID,
		Body:           "Thread reply done",
	})
	if err != nil {
		t.Fatalf("bot thread reply: %v", err)
	}
	if err := h.bridge.HandleGianEvent(h.ctx, makeGianMsgEvent(threadReply)); err != nil {
		t.Fatalf("HandleGianEvent thread reply: %v", err)
	}

	st = h.mockSlack.getAssistantStatuses()
	if len(st) != 4 {
		t.Fatalf("expected 4 status calls, got %d: %+v", len(st), st)
	}
	if st[3].ThreadTS != "1700000150.000001" || st[3].Status != "" || st[3].HasLoadingMessages {
		t.Fatalf("expected clear on slackThreadTS 1700000150.000001, got %+v", st[3])
	}

	// 2. Gian-IM -> Slack outbound mirror of a thread reply must also record slackThreadTS.
	gianThreadMsg, err := h.gian.SendMessage(h.ctx, c.SendMessageCmd{
		ClientMsgID:    "owner-gian-thread-followup",
		Actor:          h.ownerActor,
		ConversationID: h.dmConvA.ID,
		RootID:         rootMap.GianMsgID,
		Body:           "Follow-up from Gian Desktop in same thread",
	})
	if err != nil {
		t.Fatalf("owner gian thread msg: %v", err)
	}
	if err := h.bridge.HandleGianEvent(h.ctx, makeGianMsgEvent(gianThreadMsg)); err != nil {
		t.Fatalf("HandleGianEvent owner gian thread msg: %v", err)
	}

	st = h.mockSlack.getAssistantStatuses()
	if len(st) != 5 {
		t.Fatalf("expected 5 status calls, got %d: %+v", len(st), st)
	}
	if st[4].ChannelID != "D_BOT_A" || st[4].ThreadTS != "1700000150.000001" || st[4].Status != defaultAssistantStatus {
		t.Fatalf("outbound Gian thread reply must target slackThreadTS 1700000150.000001, got %+v", st[4])
	}
}

func TestThinkingChannelMentionOnly(t *testing.T) {
	h := newThinkingHarness(t, "")

	// Unmentioned channel message from Slack -> NO thinking indicator.
	h.bridge.HandleSlackEvent(h.ctx, SlackEvent{
		Type:        "message",
		Channel:     "C_SHARED_1",
		ChannelType: "channel",
		User:        "U_OWNER_1",
		TS:          "1700000200.000001",
		Text:        "Just general channel chatter, no bot mentioned",
	})
	if rx := h.mockSlack.getReactions(); len(rx) != 0 {
		t.Fatalf("expected 0 reactions for unmentioned channel chatter, got %+v", rx)
	}
	if st := h.mockSlack.getAssistantStatuses(); len(st) != 0 {
		t.Fatalf("expected 0 assistant status calls for unmentioned channel chatter, got %+v", st)
	}

	// Unmentioned channel message from Gian-IM -> NO thinking indicator.
	ownerChanMsg, err := h.gian.SendMessage(h.ctx, c.SendMessageCmd{
		ClientMsgID:    "owner-chan-nomention",
		Actor:          h.ownerActor,
		ConversationID: h.chanConv.ID,
		Body:           "Another general update",
	})
	if err != nil {
		t.Fatalf("send unmentioned chan msg: %v", err)
	}
	if err := h.bridge.HandleGianEvent(h.ctx, makeGianMsgEvent(ownerChanMsg)); err != nil {
		t.Fatalf("HandleGianEvent: %v", err)
	}
	if rx := h.mockSlack.getReactions(); len(rx) != 0 {
		t.Fatalf("expected 0 reactions for unmentioned Gian channel message, got %+v", rx)
	}
	if st := h.mockSlack.getAssistantStatuses(); len(st) != 0 {
		t.Fatalf("expected 0 assistant status calls for unmentioned Gian channel message, got %+v", st)
	}

	// Mentioning Bot Alpha (<@U_BOT_A>) in Slack channel -> triggers native assistant status via Bot Alpha's client!
	h.bridge.HandleSlackEvent(h.ctx, SlackEvent{
		Type:        "message",
		Channel:     "C_SHARED_1",
		ChannelType: "channel",
		User:        "U_OWNER_1",
		TS:          "1700000200.000002",
		Text:        "Hey <@U_BOT_A> please check the build",
	})
	st := h.mockSlack.getAssistantStatuses()
	if len(st) != 1 {
		t.Fatalf("expected 1 assistant.threads.setStatus for @Bot Alpha mention, got %d: %+v", len(st), st)
	}
	if st[0].Token != "xoxb-bot-a" || st[0].ChannelID != "C_SHARED_1" ||
		st[0].ThreadTS != "1700000200.000002" || st[0].Status != defaultAssistantStatus {
		t.Fatalf("unexpected channel mention assistant status: %+v", st[0])
	}
	if rx := h.mockSlack.getReactions(); len(rx) != 1 ||
		rx[0].Action != "add" || rx[0].Token != "xoxb-bot-a" ||
		rx[0].Channel != "C_SHARED_1" || rx[0].TS != "1700000200.000002" ||
		rx[0].Name != DefaultThinkingEmoji {
		t.Fatalf("expected 1 seen reaction (%s) alongside assistant status, got %+v", DefaultThinkingEmoji, rx)
	}
}

func TestThinkingAssistantStatusFallbackOnError(t *testing.T) {
	for _, errCode := range []string{"missing_scope", "invalid_arguments"} {
		t.Run(errCode, func(t *testing.T) {
			h := newThinkingHarness(t, ":gian_thinking:")
			h.mockSlack.setAssistantStatusError(errCode)

			h.bridge.HandleSlackEvent(h.ctx, SlackEvent{
				Type:        "message",
				Channel:     "D_BOT_A",
				ChannelType: "im",
				User:        "U_OWNER_1",
				TS:          "1700000250.000001",
				Text:        "Trigger fallback on " + errCode,
			})

			st := h.mockSlack.getAssistantStatuses()
			if len(st) != 1 {
				t.Fatalf("expected 1 assistant.threads.setStatus attempt, got %d: %+v", len(st), st)
			}
			rx := h.mockSlack.getReactions()
			if len(rx) != 1 || rx[0].Action != "add" || rx[0].Token != "xoxb-bot-a" ||
				rx[0].Channel != "D_BOT_A" || rx[0].TS != "1700000250.000001" || rx[0].Name != "gian_thinking" {
				t.Fatalf("expected fallback reaction add, got %+v", rx)
			}

			// Bot replies -> must remove the fallback reaction (not call setStatus again).
			botReply, err := h.gian.SendMessage(sdk.WithAsBot(h.ctx, h.botA.ID), c.SendMessageCmd{
				ClientMsgID:    "bot-a-err-fb-" + errCode,
				Actor:          h.botA,
				ConversationID: h.dmConvA.ID,
				Body:           "Done after fallback!",
			})
			if err != nil {
				t.Fatalf("bot reply: %v", err)
			}
			if err := h.bridge.HandleGianEvent(h.ctx, makeGianMsgEvent(botReply)); err != nil {
				t.Fatalf("HandleGianEvent: %v", err)
			}

			rx = h.mockSlack.getReactions()
			if len(rx) != 3 || rx[1].Action != "remove" || rx[1].Token != "xoxb-bot-a" ||
				rx[1].TS != "1700000250.000001" || rx[1].Name != "gian_thinking" ||
				rx[2].Action != "add" || rx[2].Token != "xoxb-bot-a" ||
				rx[2].TS != "1700000250.000001" || rx[2].Name != DefaultDoneEmoji {
				t.Fatalf("expected fallback reaction remove + done reaction add, got %+v", rx)
			}
			if stAfter := h.mockSlack.getAssistantStatuses(); len(stAfter) != 1 {
				t.Fatalf("expected no extra setStatus calls when clearing reaction mode, got %d", len(stAfter))
			}
		})
	}
}

func TestThinkingInvalidNameAutomaticFallbackAndExactRemoval(t *testing.T) {
	h := newThinkingHarness(t, ":gian_thinking:")
	h.mockSlack.setAssistantStatusError("missing_scope")
	h.mockSlack.mu.Lock()
	h.mockSlack.invalidNames["gian_thinking"] = true
	h.mockSlack.mu.Unlock()

	h.bridge.HandleSlackEvent(h.ctx, SlackEvent{
		Type:        "message",
		Channel:     "D_BOT_A",
		ChannelType: "im",
		User:        "U_OWNER_1",
		TS:          "1700000300.000001",
		Text:        "Test fallback emoji",
	})

	rx := h.mockSlack.getReactions()
	if len(rx) != 2 {
		t.Fatalf("expected 2 add attempts (gian_thinking -> invalid_name -> hourglass_flowing_sand), got %d: %+v", len(rx), rx)
	}
	if rx[0].Action != "add" || rx[0].Name != "gian_thinking" {
		t.Fatalf("expected first attempt gian_thinking, got %+v", rx[0])
	}
	if rx[1].Action != "add" || rx[1].Name != DefaultFallbackThinkingEmoji {
		t.Fatalf("expected fallback attempt %s, got %+v", DefaultFallbackThinkingEmoji, rx[1])
	}

	// Bot replies -> removal must use exact fallback emoji name ("hourglass_flowing_sand").
	botReply, err := h.gian.SendMessage(sdk.WithAsBot(h.ctx, h.botA.ID), c.SendMessageCmd{
		ClientMsgID:    "bot-a-fallback-reply",
		Actor:          h.botA,
		ConversationID: h.dmConvA.ID,
		Body:           "Done with fallback!",
	})
	if err != nil {
		t.Fatalf("bot reply: %v", err)
	}
	if err := h.bridge.HandleGianEvent(h.ctx, makeGianMsgEvent(botReply)); err != nil {
		t.Fatalf("HandleGianEvent: %v", err)
	}

	rx = h.mockSlack.getReactions()
	if len(rx) != 4 {
		t.Fatalf("expected 4 reaction calls (add invalid, add fallback, remove fallback, add done), got %d: %+v", len(rx), rx)
	}
	if rx[2].Action != "remove" || rx[2].Name != DefaultFallbackThinkingEmoji || rx[2].TS != "1700000300.000001" {
		t.Fatalf("expected removal of exact fallback emoji %s, got %+v", DefaultFallbackThinkingEmoji, rx[2])
	}
	if rx[3].Action != "add" || rx[3].Name != DefaultDoneEmoji || rx[3].TS != "1700000300.000001" {
		t.Fatalf("expected done reaction %s, got %+v", DefaultDoneEmoji, rx[3])
	}
}

func TestThinkingWorkingUpdatedEventsAndIdempotency(t *testing.T) {
	h := newThinkingHarness(t, "")

	// Owner sends an unmentioned channel message (records latest owner message, no Trigger A indicator).
	h.bridge.HandleSlackEvent(h.ctx, SlackEvent{
		Type:        "message",
		Channel:     "C_SHARED_1",
		ChannelType: "channel",
		User:        "U_OWNER_1",
		TS:          "1700000400.000001",
		Text:        "Status check",
	})
	if rx := h.mockSlack.getReactions(); len(rx) != 0 {
		t.Fatalf("expected 0 reactions before working.updated, got %+v", rx)
	}
	if st := h.mockSlack.getAssistantStatuses(); len(st) != 0 {
		t.Fatalf("expected 0 assistant statuses before working.updated, got %+v", st)
	}

	// working.updated helper with custom label.
	sendWorking := func(phase, rootID, label string) {
		payload, _ := json.Marshal(map[string]any{
			"conversation_id": h.chanConv.ID,
			"actor_id":        h.botA.ID,
			"root_id":         rootID,
			"phase":           phase,
			"label":           label,
		})
		ev := c.Event{
			ConversationID: h.chanConv.ID,
			Type:           c.WorkingUpdated,
			Payload:        payload,
			CreatedAt:      time.Now(),
		}
		if err := h.bridge.HandleGianEvent(h.ctx, ev); err != nil {
			t.Fatalf("HandleGianEvent working.updated (%s): %v", phase, err)
		}
	}

	// 1. working.updated (phase: "thinking", label: "Analyzing...") -> sets native assistant status!
	sendWorking(c.WorkingPhaseThinking, "", "Analyzing...")
	st := h.mockSlack.getAssistantStatuses()
	if len(st) != 1 || st[0].Token != "xoxb-bot-a" || st[0].ChannelID != "C_SHARED_1" ||
		st[0].ThreadTS != "1700000400.000001" || st[0].Status != "Analyzing..." || !st[0].HasLoadingMessages {
		t.Fatalf("expected 1 assistant status with custom label after thinking event, got %+v", st)
	}

	// 2. Second working.updated (phase: "working", same label) -> IDEMPOTENT (no extra call!).
	sendWorking(c.WorkingPhaseWorking, "", "Analyzing...")
	if st2 := h.mockSlack.getAssistantStatuses(); len(st2) != 1 {
		t.Fatalf("expected idempotent working.updated (still 1 call), got %d: %+v", len(st2), st2)
	}

	// 3. Third working.updated with UPDATED label -> updates assistant status text cleanly!
	sendWorking(c.WorkingPhaseWorking, "", "Running tests...")
	st = h.mockSlack.getAssistantStatuses()
	if len(st) != 2 || st[1].Status != "Running tests..." || st[1].ThreadTS != "1700000400.000001" {
		t.Fatalf("expected updated assistant status text 'Running tests...', got %+v", st)
	}

	// 4. working.updated (phase: "idle") -> clears assistant status immediately with status="".
	sendWorking(c.WorkingPhaseIdle, "", "")
	st = h.mockSlack.getAssistantStatuses()
	if len(st) != 3 || st[2].Status != "" || st[2].HasLoadingMessages || st[2].ThreadTS != "1700000400.000001" {
		t.Fatalf("expected assistant status clear after idle event, got %+v", st)
	}
	if rx := h.mockSlack.getReactions(); len(rx) != 3 ||
		rx[0].Action != "add" || rx[0].Name != DefaultThinkingEmoji ||
		rx[1].Action != "remove" || rx[1].Name != DefaultThinkingEmoji ||
		rx[2].Action != "add" || rx[2].Token != "xoxb-bot-a" ||
		rx[2].Channel != "C_SHARED_1" || rx[2].TS != "1700000400.000001" ||
		rx[2].Name != DefaultDoneEmoji {
		t.Fatalf("expected seen add/remove (%s) + done reaction (%s) after idle event, got %+v", DefaultThinkingEmoji, DefaultDoneEmoji, rx)
	}
}

func TestThinkingSafetyTTLAutoClear(t *testing.T) {
	h := newThinkingHarness(t, "")
	h.bridge.SetThinkingTTL(60 * time.Millisecond)

	// 1. Native bot app: safety TTL clears assistant.threads.setStatus with status="".
	h.bridge.HandleSlackEvent(h.ctx, SlackEvent{
		Type:        "message",
		Channel:     "D_BOT_A",
		ChannelType: "im",
		User:        "U_OWNER_1",
		TS:          "1700000500.000001",
		Text:        "Will timeout without reply",
	})

	waitUntil(t, 2*time.Second, "safety TTL auto-clears assistant thread status", func() bool {
		st := h.mockSlack.getAssistantStatuses()
		return len(st) >= 2 && st[1].Status == "" && !st[1].HasLoadingMessages && st[1].ThreadTS == "1700000500.000001"
	})
	waitUntil(t, 2*time.Second, "safety TTL auto-clears seen reaction for native bot app", func() bool {
		rx := h.mockSlack.getReactions()
		return len(rx) >= 2 && rx[0].Action == "add" && rx[0].Name == DefaultThinkingEmoji &&
			rx[1].Action == "remove" && rx[1].Name == DefaultThinkingEmoji
	})
	for _, r := range h.mockSlack.getReactions() {
		if r.Name == DefaultDoneEmoji {
			t.Fatalf("unexpected done reaction %s on safety TTL timeout: %+v", DefaultDoneEmoji, r)
		}
	}

	// 2. Non-native bot app: safety TTL clears thinking reaction without adding done reaction.
	ownerMsg, err := h.gian.SendMessage(h.ctx, c.SendMessageCmd{
		ClientMsgID:    "owner-ttl-dm-b",
		Actor:          h.ownerActor,
		ConversationID: h.dmConvB.ID,
		Body:           "Non-native bot timeout",
	})
	if err != nil {
		t.Fatalf("owner send dm B: %v", err)
	}
	if err := h.bridge.HandleGianEvent(h.ctx, makeGianMsgEvent(ownerMsg)); err != nil {
		t.Fatalf("HandleGianEvent: %v", err)
	}

	waitUntil(t, 2*time.Second, "safety TTL auto-clears thinking reaction", func() bool {
		for _, r := range h.mockSlack.getReactions() {
			if r.Action == "remove" && r.Channel == "C_DM_BOT_B" && r.Name == DefaultThinkingEmoji {
				return true
			}
		}
		return false
	})
	for _, r := range h.mockSlack.getReactions() {
		if r.Name == DefaultDoneEmoji {
			t.Fatalf("unexpected done reaction %s on safety TTL timeout: %+v", DefaultDoneEmoji, r)
		}
	}
}

func TestThinkingZeroReactionMirrorPollution(t *testing.T) {
	h := newThinkingHarness(t, "")

	// Owner sends message in DM -> creates Gian message + adds thinking reaction.
	h.bridge.HandleSlackEvent(h.ctx, SlackEvent{
		Type:        "message",
		Channel:     "D_BOT_A",
		ChannelType: "im",
		User:        "U_OWNER_1",
		TS:          "1700000600.000001",
		Text:        "Do not pollute Gian reactions",
	})
	mapped, ok, err := h.store.GetMessageBySlackTS("D_BOT_A", "1700000600.000001")
	if err != nil || !ok {
		t.Fatalf("expected mapped message, ok=%v err=%v", ok, err)
	}

	// Simulate Slack echoing reaction_added / reaction_removed from:
	// 1. Per-bot app user ID (U_BOT_A)
	// 2. Primary bridge bot user ID (U_PRIMARY_BOT)
	// 3. Even an event with the thinking emoji from owner user ID
	for _, ev := range []SlackEvent{
		{
			Type:     "reaction_added",
			User:     "U_BOT_A",
			Reaction: "gian_thinking",
			Item:     &SlackReactionItem{Type: "message", Channel: "D_BOT_A", TS: "1700000600.000001"},
		},
		{
			Type:     "reaction_removed",
			User:     "U_BOT_A",
			Reaction: "gian_thinking",
			Item:     &SlackReactionItem{Type: "message", Channel: "D_BOT_A", TS: "1700000600.000001"},
		},
		{
			Type:     "reaction_added",
			User:     "U_PRIMARY_BOT",
			Reaction: DefaultFallbackThinkingEmoji,
			Item:     &SlackReactionItem{Type: "message", Channel: "D_BOT_A", TS: "1700000600.000001"},
		},
		{
			Type:     "reaction_added",
			User:     "U_OWNER_1",
			Reaction: DefaultThinkingEmoji,
			Item:     &SlackReactionItem{Type: "message", Channel: "D_BOT_A", TS: "1700000600.000001"},
		},
		{
			Type:     "reaction_added",
			User:     "U_BOT_A",
			Reaction: DefaultDoneEmoji,
			Item:     &SlackReactionItem{Type: "message", Channel: "D_BOT_A", TS: "1700000600.000001"},
		},
		{
			Type:     "reaction_added",
			User:     "U_PRIMARY_BOT",
			Reaction: DefaultDoneEmoji,
			Item:     &SlackReactionItem{Type: "message", Channel: "D_BOT_A", TS: "1700000600.000001"},
		},
	} {
		h.bridge.HandleSlackEvent(h.ctx, ev)
	}

	msg, err := h.gian.GetMessage(h.ctx, h.dmConvA.ID, mapped.GianMsgID)
	if err != nil {
		t.Fatalf("GetMessage: %v", err)
	}
	if len(msg.Reactions) != 0 {
		t.Fatalf("thinking reaction polluted Gian-IM message reactions: %+v", msg.Reactions)
	}
}

func TestThinkingDisabledWithOff(t *testing.T) {
	h := newThinkingHarness(t, "off")

	// Trigger A (DM message) -> disabled, 0 reactions.
	h.bridge.HandleSlackEvent(h.ctx, SlackEvent{
		Type:        "message",
		Channel:     "D_BOT_A",
		ChannelType: "im",
		User:        "U_OWNER_1",
		TS:          "1700000700.000001",
		Text:        "Thinking is disabled",
	})

	// Trigger B (working.updated) -> disabled, 0 reactions.
	payload, _ := json.Marshal(map[string]any{
		"conversation_id": h.dmConvA.ID,
		"actor_id":        h.botA.ID,
		"phase":           c.WorkingPhaseWorking,
	})
	if err := h.bridge.HandleGianEvent(h.ctx, c.Event{
		ConversationID: h.dmConvA.ID,
		Type:           c.WorkingUpdated,
		Payload:        payload,
	}); err != nil {
		t.Fatalf("HandleGianEvent: %v", err)
	}

	if rx := h.mockSlack.getReactions(); len(rx) != 0 {
		t.Fatalf("expected 0 reactions when SLACK_THINKING_EMOJI=off, got %+v", rx)
	}
	if st := h.mockSlack.getAssistantStatuses(); len(st) != 0 {
		t.Fatalf("expected 0 assistant status calls when SLACK_THINKING_EMOJI=off, got %+v", st)
	}
}

func TestDoneEmojiDisabledWithOffAndConfigNormalization(t *testing.T) {
	if got := NormalizeDoneEmoji(""); got != DefaultDoneEmoji {
		t.Fatalf("NormalizeDoneEmoji(\"\") = %q, want %q", got, DefaultDoneEmoji)
	}
	if got := NormalizeDoneEmoji(" :white_check_mark: "); got != "white_check_mark" {
		t.Fatalf("NormalizeDoneEmoji(\":white_check_mark:\") = %q, want white_check_mark", got)
	}
	if got := NormalizeDoneEmoji("OFF"); got != "off" {
		t.Fatalf("NormalizeDoneEmoji(\"OFF\") = %q, want off", got)
	}
	if got := NormalizeDoneEmoji("none"); got != "off" {
		t.Fatalf("NormalizeDoneEmoji(\"none\") = %q, want off", got)
	}

	t.Setenv("SLACK_DONE_EMOJI", "off")
	cfg, err := LoadConfig("")
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.DoneEmoji != "off" {
		t.Fatalf("cfg.DoneEmoji = %q, want off", cfg.DoneEmoji)
	}
	if !strings.Contains(cfg.RedactedSummary(), `done_emoji="off"`) {
		t.Fatalf("RedactedSummary missing done_emoji: %s", cfg.RedactedSummary())
	}

	h := newThinkingHarness(t, "")
	h.bridge.cfg.DoneEmoji = "off"

	h.bridge.HandleSlackEvent(h.ctx, SlackEvent{
		Type:        "message",
		Channel:     "D_BOT_A",
		ChannelType: "im",
		User:        "U_OWNER_1",
		TS:          "1700000750.000001",
		Text:        "Done reaction disabled",
	})
	botReply, err := h.gian.SendMessage(sdk.WithAsBot(h.ctx, h.botA.ID), c.SendMessageCmd{
		ClientMsgID:    "bot-a-done-off-reply",
		Actor:          h.botA,
		ConversationID: h.dmConvA.ID,
		Body:           "Replied without checkmark",
	})
	if err != nil {
		t.Fatalf("bot reply: %v", err)
	}
	if err := h.bridge.HandleGianEvent(h.ctx, makeGianMsgEvent(botReply)); err != nil {
		t.Fatalf("HandleGianEvent: %v", err)
	}

	st := h.mockSlack.getAssistantStatuses()
	if len(st) != 2 || st[1].Status != "" {
		t.Fatalf("expected assistant status set + clear, got %+v", st)
	}
	if rx := h.mockSlack.getReactions(); len(rx) != 2 ||
		rx[0].Action != "add" || rx[0].Name != DefaultThinkingEmoji ||
		rx[1].Action != "remove" || rx[1].Name != DefaultThinkingEmoji {
		t.Fatalf("expected seen add/remove only (no done reaction) when SLACK_DONE_EMOJI=off, got %+v", rx)
	}
}

func TestThinkingConcurrentLifecycleRace(t *testing.T) {
	h := newThinkingHarness(t, "")
	h.bridge.SetThinkingTTL(25 * time.Millisecond)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			ts := fmt.Sprintf("1700000800.%06d", i)
			h.bridge.recordLatestOwnerMessage(h.dmConvA.ID, fmt.Sprintf("msg-%d", i), "", "D_BOT_A", ts, "")
			h.bridge.startThinking(h.ctx, h.dmConvA.ID, fmt.Sprintf("msg-%d", i), h.botA.ID, "D_BOT_A", ts, "", "", true)
			payload, _ := json.Marshal(map[string]any{
				"conversation_id": h.dmConvA.ID,
				"actor_id":        h.botA.ID,
				"phase":           c.WorkingPhaseWorking,
				"label":           fmt.Sprintf("Step %d", i),
			})
			_ = h.bridge.HandleGianEvent(h.ctx, c.Event{
				ConversationID: h.dmConvA.ID,
				Type:           c.WorkingUpdated,
				Payload:        payload,
			})
			if i%2 == 0 {
				h.bridge.stopThinking(h.ctx, h.dmConvA.ID, "", h.botA.ID)
			}
		}()
	}
	wg.Wait()
	time.Sleep(60 * time.Millisecond)
}

