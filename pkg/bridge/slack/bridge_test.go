package slack

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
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

// --- Test Harness: Real Gian-IM V2 SQLite Server + In-Memory Attachments ---

type memAttachment struct {
	ref  c.AttachmentRef
	data []byte
}

type memAttachmentStore struct {
	mu    sync.Mutex
	seq   int
	items map[string]memAttachment
}

func newMemAttachmentStore() *memAttachmentStore {
	return &memAttachmentStore{items: make(map[string]memAttachment)}
}

func (m *memAttachmentStore) Upload(_ context.Context, _, convID, _, filename string, content io.Reader) (c.AttachmentRef, error) {
	data, err := io.ReadAll(content)
	if err != nil {
		return c.AttachmentRef{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	id := fmt.Sprintf("att-%d", m.seq)
	ref := c.AttachmentRef{
		ID:          id,
		Name:        filename,
		ContentType: http.DetectContentType(data),
		Size:        int64(len(data)),
	}
	m.items[convID+"/"+id] = memAttachment{ref: ref, data: data}
	return ref, nil
}

func (m *memAttachmentStore) Open(_ context.Context, _, convID, attachmentID string) (c.AttachmentRef, io.ReadCloser, error) {
	m.mu.Lock()
	item, ok := m.items[convID+"/"+attachmentID]
	m.mu.Unlock()
	if !ok {
		return c.AttachmentRef{}, nil, &c.Error{Code: c.NotFound, Message: "attachment not found"}
	}
	return item.ref, io.NopCloser(bytes.NewReader(item.data)), nil
}

type testGianAuth struct {
	companyID string
	owner     c.Actor
	bots      []c.Actor
}

func (a testGianAuth) Authenticate(r *http.Request) (string, c.Actor, error) {
	ac, err := a.AuthenticateMulti(r)
	return ac.CompanyID, ac.Actor, err
}

func (a testGianAuth) AuthenticateMulti(r *http.Request) (httpapi.AuthContext, error) {
	visible := append([]c.Actor{a.owner}, a.bots...)
	actor := a.owner
	if asBot := strings.TrimSpace(r.Header.Get(c.HeaderAsBotID)); asBot != "" {
		for _, b := range a.bots {
			if b.ID == asBot {
				actor = b
				break
			}
		}
	}
	return httpapi.AuthContext{
		CompanyID:     a.companyID,
		Actor:         actor,
		VisibleActors: visible,
		MemberID:      a.owner.ID,
		DeviceID:      "dev-test-1",
		Platform:      "macos",
	}, nil
}

type staticDirectory struct {
	companyID string
	owner     MemberProfile
	members   []MemberProfile
}

func (d staticDirectory) Me(context.Context) (string, MemberProfile, error) {
	return d.companyID, d.owner, nil
}

func (d staticDirectory) ListMembers(context.Context) ([]MemberProfile, error) {
	return d.members, nil
}

type staticBearer string

func (s staticBearer) Token(context.Context) (string, error) { return string(s), nil }

// --- Test Harness: Mock Slack HTTP API + Mock Socket Mode WS Server ---

type recordedPost struct {
	Token          string
	Channel        string
	Text           string
	ThreadTS       string
	ReplyBroadcast bool
	Username       string
	IconURL        string
	IconEmoji      string
	TS             string
}

type recordedUpdate struct {
	Token   string
	Channel string
	TS      string
	Text    string
}

type recordedDelete struct {
	Token   string
	Channel string
	TS      string
}

type recordedReaction struct {
	Action  string // "add" or "remove"
	Token   string
	Channel string
	TS      string
	Name    string
}

type recordedUpload struct {
	FileID    string
	Filename  string
	ChannelID string
	ThreadTS  string
	Data      []byte
}

type mockSlackServer struct {
	t           *testing.T
	srv         *httptest.Server
	botToken    string
	appToken    string
	userToken   string
	ownerUserID string

	mu            sync.Mutex
	tsSeq         int
	fileSeq       int
	chanSeq       int
	channels      []SlackChannel
	invites       []string
	posts         []recordedPost
	updates       []recordedUpdate
	deletes       []recordedDelete
	reactions     []recordedReaction
	pendingFiles  map[string][]byte
	uploads       []recordedUpload
	downloadFiles map[string][]byte

	wsMu      sync.Mutex
	wsConn    *websocket.Conn
	wsReady   chan struct{}
	ackedIDs  map[string]bool
	echoPosts bool
}

func newMockSlackServer(t *testing.T, botToken, appToken, userToken, ownerUserID string) *mockSlackServer {
	t.Helper()
	m := &mockSlackServer{
		t:             t,
		botToken:      botToken,
		appToken:      appToken,
		userToken:     userToken,
		ownerUserID:   ownerUserID,
		pendingFiles:  make(map[string][]byte),
		downloadFiles: make(map[string][]byte),
		wsReady:       make(chan struct{}),
		ackedIDs:      make(map[string]bool),
		echoPosts:     true,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/apps.connections.open", m.handleConnectionsOpen)
	mux.HandleFunc("/ws", m.handleSocketModeWS)
	mux.HandleFunc("/api/conversations.list", m.handleConversationsList)
	mux.HandleFunc("/api/conversations.create", m.handleConversationsCreate)
	mux.HandleFunc("/api/conversations.invite", m.handleConversationsInvite)
	mux.HandleFunc("/api/chat.postMessage", m.handlePostMessage)
	mux.HandleFunc("/api/chat.update", m.handleUpdateMessage)
	mux.HandleFunc("/api/chat.delete", m.handleDeleteMessage)
	mux.HandleFunc("/api/reactions.add", m.handleReactionAdd)
	mux.HandleFunc("/api/reactions.remove", m.handleReactionRemove)
	mux.HandleFunc("/api/files.getUploadURLExternal", m.handleGetUploadURL)
	mux.HandleFunc("/upload/", m.handleExternalUpload)
	mux.HandleFunc("/api/files.completeUploadExternal", m.handleCompleteUpload)
	mux.HandleFunc("/files/", m.handleDownloadFile)

	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockSlackServer) apiURL() string { return m.srv.URL + "/api" }

func (m *mockSlackServer) bearer(r *http.Request) string {
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

func (m *mockSlackServer) handleConnectionsOpen(w http.ResponseWriter, r *http.Request) {
	if m.bearer(r) != m.appToken {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "invalid_auth"})
		return
	}
	wsURL := "ws" + strings.TrimPrefix(m.srv.URL, "http") + "/ws"
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "url": wsURL})
}

func (m *mockSlackServer) handleSocketModeWS(w http.ResponseWriter, r *http.Request) {
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	conn, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	m.wsMu.Lock()
	m.wsConn = conn
	_ = conn.WriteJSON(map[string]any{"type": "hello"})
	select {
	case <-m.wsReady:
	default:
		close(m.wsReady)
	}
	m.wsMu.Unlock()

	for {
		var ack struct {
			EnvelopeID string `json:"envelope_id"`
		}
		if err := conn.ReadJSON(&ack); err != nil {
			return
		}
		if ack.EnvelopeID != "" {
			m.wsMu.Lock()
			m.ackedIDs[ack.EnvelopeID] = true
			m.wsMu.Unlock()
		}
	}
}

func (m *mockSlackServer) waitWSReady(t *testing.T) {
	t.Helper()
	select {
	case <-m.wsReady:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for mock Slack Socket Mode WS connection")
	}
}

func (m *mockSlackServer) pushEvent(envelopeID string, ev SlackEvent) {
	m.wsMu.Lock()
	conn := m.wsConn
	m.wsMu.Unlock()
	if conn == nil {
		return
	}
	evRaw, _ := json.Marshal(ev)
	payload, _ := json.Marshal(EventsAPIWrapper{
		Type:    "event_callback",
		EventID: "Ev-" + envelopeID,
		Event:   evRaw,
	})
	m.wsMu.Lock()
	defer m.wsMu.Unlock()
	if m.wsConn != nil {
		_ = m.wsConn.WriteJSON(SocketModeEnvelope{
			EnvelopeID: envelopeID,
			Type:       "events_api",
			Payload:    payload,
		})
	}
}

func (m *mockSlackServer) isAcked(envelopeID string) bool {
	m.wsMu.Lock()
	defer m.wsMu.Unlock()
	return m.ackedIDs[envelopeID]
}

func (m *mockSlackServer) handleConversationsList(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	chans := append([]SlackChannel(nil), m.channels...)
	m.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":       true,
		"channels": chans,
	})
}

func (m *mockSlackServer) handleConversationsCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name      string `json:"name"`
		IsPrivate bool   `json:"is_private"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	m.mu.Lock()
	m.chanSeq++
	ch := SlackChannel{
		ID:        fmt.Sprintf("C_AUTO_%d", m.chanSeq),
		Name:      body.Name,
		IsPrivate: body.IsPrivate,
		IsMember:  true,
	}
	m.channels = append(m.channels, ch)
	m.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": ch})
}

func (m *mockSlackServer) handleConversationsInvite(w http.ResponseWriter, r *http.Request) {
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

func (m *mockSlackServer) handlePostMessage(w http.ResponseWriter, r *http.Request) {
	tok := m.bearer(r)
	var body struct {
		Channel        string `json:"channel"`
		Text           string `json:"text"`
		ThreadTS       string `json:"thread_ts"`
		ReplyBroadcast bool   `json:"reply_broadcast"`
		Username       string `json:"username"`
		IconURL        string `json:"icon_url"`
		IconEmoji      string `json:"icon_emoji"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	m.mu.Lock()
	m.tsSeq++
	ts := fmt.Sprintf("1700000000.%06d", m.tsSeq)
	rec := recordedPost{
		Token:          tok,
		Channel:        body.Channel,
		Text:           body.Text,
		ThreadTS:       body.ThreadTS,
		ReplyBroadcast: body.ReplyBroadcast,
		Username:       body.Username,
		IconURL:        body.IconURL,
		IconEmoji:      body.IconEmoji,
		TS:             ts,
	}
	m.posts = append(m.posts, rec)
	echo := m.echoPosts
	m.mu.Unlock()

	// Simulate real Slack Socket Mode echoing back the message even before the caller
	// finishes processing the HTTP response (stress-testing per-channel lock loop prevention!).
	if echo {
		ev := SlackEvent{
			Type:        "message",
			Channel:     body.Channel,
			ChannelType: "group",
			Text:        body.Text,
			TS:          ts,
			ThreadTS:    body.ThreadTS,
		}
		if tok == m.userToken && m.userToken != "" {
			ev.User = m.ownerUserID
		} else {
			ev.BotID = "B_BRIDGE_BOT"
		}
		go m.pushEvent("echo-"+ts, ev)
	}

	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": ts, "channel": body.Channel})
}

func (m *mockSlackServer) handleUpdateMessage(w http.ResponseWriter, r *http.Request) {
	tok := m.bearer(r)
	var body struct {
		Channel string `json:"channel"`
		TS      string `json:"ts"`
		Text    string `json:"text"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	m.mu.Lock()
	m.updates = append(m.updates, recordedUpdate{Token: tok, Channel: body.Channel, TS: body.TS, Text: body.Text})
	echo := m.echoPosts
	m.mu.Unlock()

	if echo {
		ev := SlackEvent{
			Type:    "message",
			Subtype: "message_changed",
			Channel: body.Channel,
			Message: &SlackMessagePayload{
				User: m.ownerUserID,
				TS:   body.TS,
				Text: body.Text,
			},
		}
		go m.pushEvent("echo-upd-"+body.TS, ev)
	}

	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": body.TS})
}

func (m *mockSlackServer) handleDeleteMessage(w http.ResponseWriter, r *http.Request) {
	tok := m.bearer(r)
	var body struct {
		Channel string `json:"channel"`
		TS      string `json:"ts"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	m.mu.Lock()
	m.deletes = append(m.deletes, recordedDelete{Token: tok, Channel: body.Channel, TS: body.TS})
	echo := m.echoPosts
	m.mu.Unlock()

	if echo {
		ev := SlackEvent{
			Type:      "message",
			Subtype:   "message_deleted",
			Channel:   body.Channel,
			DeletedTS: body.TS,
			PreviousMessage: &SlackMessagePayload{
				User: m.ownerUserID,
				TS:   body.TS,
			},
		}
		go m.pushEvent("echo-del-"+body.TS, ev)
	}

	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func (m *mockSlackServer) handleReactionAdd(w http.ResponseWriter, r *http.Request) {
	tok := m.bearer(r)
	var body struct {
		Channel   string `json:"channel"`
		Timestamp string `json:"timestamp"`
		Name      string `json:"name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	m.mu.Lock()
	m.reactions = append(m.reactions, recordedReaction{
		Action: "add", Token: tok, Channel: body.Channel, TS: body.Timestamp, Name: body.Name,
	})
	m.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func (m *mockSlackServer) handleReactionRemove(w http.ResponseWriter, r *http.Request) {
	tok := m.bearer(r)
	var body struct {
		Channel   string `json:"channel"`
		Timestamp string `json:"timestamp"`
		Name      string `json:"name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	m.mu.Lock()
	m.reactions = append(m.reactions, recordedReaction{
		Action: "remove", Token: tok, Channel: body.Channel, TS: body.Timestamp, Name: body.Name,
	})
	m.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func (m *mockSlackServer) handleGetUploadURL(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	m.mu.Lock()
	m.fileSeq++
	fid := fmt.Sprintf("F_UP_%d", m.fileSeq)
	m.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":         true,
		"upload_url": m.srv.URL + "/upload/" + fid,
		"file_id":    fid,
	})
}

func (m *mockSlackServer) handleExternalUpload(w http.ResponseWriter, r *http.Request) {
	fid := strings.TrimPrefix(r.URL.Path, "/upload/")
	data, _ := io.ReadAll(r.Body)
	m.mu.Lock()
	m.pendingFiles[fid] = data
	m.mu.Unlock()
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

func (m *mockSlackServer) handleCompleteUpload(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Files []struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"files"`
		ChannelID string `json:"channel_id"`
		ThreadTS  string `json:"thread_ts"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	m.mu.Lock()
	for _, f := range body.Files {
		m.uploads = append(m.uploads, recordedUpload{
			FileID:    f.ID,
			Filename:  f.Title,
			ChannelID: body.ChannelID,
			ThreadTS:  body.ThreadTS,
			Data:      m.pendingFiles[f.ID],
		})
	}
	m.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func (m *mockSlackServer) handleDownloadFile(w http.ResponseWriter, r *http.Request) {
	if m.bearer(r) != m.botToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/files/")
	m.mu.Lock()
	data, ok := m.downloadFiles[name]
	m.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

// --- End-to-End Bidirectional Bridge Tests ---

func TestBidirectionalBridgeEndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 1. Start real Gian-IM SQLite core + V2 HTTP/WS transport.
	gianDB, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("open gian sqlite: %v", err)
	}
	defer gianDB.Close()

	svc := core.New(gianDB, nil, nil)
	attStore := newMemAttachmentStore()

	companyID := "co-test-1"
	ownerActor := c.Actor{Kind: c.Human, ID: "mem-owner"}
	botActor := c.Actor{Kind: c.Bot, ID: "mem-bot-08x", HostID: "dev-test-1"}

	gianSrv := httptest.NewServer(httpapi.NewWithOptions(svc, testGianAuth{
		companyID: companyID,
		owner:     ownerActor,
		bots:      []c.Actor{botActor},
	}, httpapi.Options{
		Attachments: attStore,
	}))
	defer gianSrv.Close()

	ownerClient, err := sdk.NewRemote(sdk.RemoteConfig{
		BaseURL: gianSrv.URL,
		Auth:    staticBearer("test-owner-token"),
	})
	if err != nil {
		t.Fatalf("new owner sdk client: %v", err)
	}

	// Create a Gian-IM channel and add the bot.
	conv, err := ownerClient.CreateConversation(ctx, c.CreateConversationCmd{
		OpID:      "op-create-conv",
		Actor:     ownerActor,
		CompanyID: companyID,
		Kind:      c.Channel,
		Name:      "engineering",
	})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if err := ownerClient.UpsertMember(ctx, c.UpsertMemberCmd{
		OpID:           "op-add-bot",
		Actor:          ownerActor,
		ConversationID: conv.ID,
		Member:         c.Member{Actor: botActor, Role: c.Participant, HostID: botActor.HostID},
	}); err != nil {
		t.Fatalf("upsert bot member: %v", err)
	}

	// 2. Start mock Slack HTTP + Socket Mode WS server.
	const (
		botToken    = "xoxb-test-bot"
		appToken    = "xapp-test-app"
		userToken   = "xoxp-test-user"
		ownerSlackU = "U_OWNER_1"
		slackChanID = "C_ENG_1"
	)
	mockSlack := newMockSlackServer(t, botToken, appToken, userToken, ownerSlackU)
	mockSlack.downloadFiles["spec.txt"] = []byte("hello from slack file")

	// 3. Configure and start Bridge.
	mapStore, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("open mapping store: %v", err)
	}
	defer mapStore.Close()

	ownerProfile := MemberProfile{
		ID:          ownerActor.ID,
		Kind:        c.Human,
		Handle:      "rich",
		DisplayName: "Rich",
	}
	botProfile := MemberProfile{
		ID:           botActor.ID,
		Kind:         c.Bot,
		Handle:       "gian-08x",
		DisplayName:  "Gian 0.8.X",
		AvatarURL:    "https://cdn.example.com/bots/gian-08x.png",
		HostDeviceID: botActor.HostID,
	}

	cfg := Config{
		SlackBotToken:    botToken,
		SlackAppToken:    appToken,
		SlackUserToken:   userToken,
		SlackOwnerUserID: ownerSlackU,
		SlackAPIBaseURL:  mockSlack.apiURL(),
		GianIMURL:        gianSrv.URL,
		ChannelMap:       map[string]string{conv.ID: slackChanID},
		ThinkingEmoji:    "off",
	}

	bridge, err := New(cfg, Dependencies{
		GianClient: ownerClient,
		Directory: staticDirectory{
			companyID: companyID,
			owner:     ownerProfile,
			members:   []MemberProfile{ownerProfile, botProfile},
		},
		Store:       mapStore,
		Slack:       NewSlackClient(mockSlack.apiURL(), botToken, appToken, userToken, nil),
		CompanyID:   companyID,
		OwnerMember: ownerProfile,
		Logger:      log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("new bridge: %v", err)
	}

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- bridge.Run(ctx)
	}()

	mockSlack.waitWSReady(t)
	// Give /v2/ws subscription a brief moment to attach.
	time.Sleep(100 * time.Millisecond)

	// --- Test A: Gian Bot message -> Slack chat.postMessage with custom username & icon_url ---
	botAtt, err := ownerClient.UploadAttachment(sdk.WithAsBot(ctx, botActor.ID), conv.ID, "report.md", strings.NewReader("# Weekly Report"))
	if err != nil {
		t.Fatalf("upload gian attachment: %v", err)
	}
	botMsg, err := ownerClient.SendMessage(ctx, c.SendMessageCmd{
		ClientMsgID:    "bot-msg-1",
		Actor:          botActor,
		ConversationID: conv.ID,
		Body:           "Build #42 is green!",
		Attachments:    []c.AttachmentRef{botAtt},
	})
	if err != nil {
		t.Fatalf("send bot message: %v", err)
	}

	waitUntil(t, 3*time.Second, "bot message mirrored to Slack", func() bool {
		mockSlack.mu.Lock()
		defer mockSlack.mu.Unlock()
		return len(mockSlack.posts) >= 1 && len(mockSlack.uploads) >= 1
	})

	mockSlack.mu.Lock()
	p0 := mockSlack.posts[0]
	u0 := mockSlack.uploads[0]
	mockSlack.mu.Unlock()

	if p0.Token != botToken {
		t.Fatalf("expected bot token for bot message, got %q", p0.Token)
	}
	if p0.Username != "Gian 0.8.X" {
		t.Fatalf("expected chat:write.customize username %q, got %q", "Gian 0.8.X", p0.Username)
	}
	if p0.IconURL != "https://cdn.example.com/bots/gian-08x.png" {
		t.Fatalf("expected icon_url, got %q", p0.IconURL)
	}
	if p0.Channel != slackChanID || p0.Text != "Build #42 is green!" {
		t.Fatalf("unexpected slack post: %+v", p0)
	}
	if u0.Filename != "report.md" || string(u0.Data) != "# Weekly Report" || u0.ChannelID != slackChanID {
		t.Fatalf("unexpected slack v2 file upload: %+v", u0)
	}
	mappedBot, ok, err := mapStore.GetMessageByGianID(botMsg.ID)
	if err != nil || !ok || mappedBot.SlackTS != p0.TS {
		t.Fatalf("expected message_map gian_msg_id=%s -> slack_ts=%s, got ok=%v mapping=%+v err=%v", botMsg.ID, p0.TS, ok, mappedBot, err)
	}

	// --- Test B: Gian Thread replies (also_send: false & true) -> thread_ts + reply_broadcast ---
	replyNormal, err := ownerClient.SendMessage(ctx, c.SendMessageCmd{
		ClientMsgID:    "bot-reply-1",
		Actor:          botActor,
		ConversationID: conv.ID,
		RootID:         botMsg.ID,
		AlsoSend:       false,
		Body:           "Thread detail without broadcast",
	})
	if err != nil {
		t.Fatalf("send normal reply: %v", err)
	}
	replyBroadcast, err := ownerClient.SendMessage(ctx, c.SendMessageCmd{
		ClientMsgID:    "owner-reply-2",
		Actor:          ownerActor,
		ConversationID: conv.ID,
		RootID:         botMsg.ID,
		AlsoSend:       true,
		Body:           "Owner broadcast reply from Gian Desktop",
	})
	if err != nil {
		t.Fatalf("send broadcast reply: %v", err)
	}

	waitUntil(t, 3*time.Second, "two thread replies mirrored to Slack", func() bool {
		mockSlack.mu.Lock()
		defer mockSlack.mu.Unlock()
		return len(mockSlack.posts) >= 3
	})

	mockSlack.mu.Lock()
	p1 := mockSlack.posts[1]
	p2 := mockSlack.posts[2]
	mockSlack.mu.Unlock()

	if p1.ThreadTS != p0.TS || p1.ReplyBroadcast {
		t.Fatalf("expected thread reply without broadcast (thread_ts=%s), got %+v", p0.TS, p1)
	}
	if p2.ThreadTS != p0.TS || !p2.ReplyBroadcast {
		t.Fatalf("expected thread reply with reply_broadcast=true (thread_ts=%s), got %+v", p0.TS, p2)
	}
	if p2.Token != userToken || p2.Username != "" {
		t.Fatalf("expected owner message to use SLACK_USER_TOKEN without username override, got token=%q username=%q", p2.Token, p2.Username)
	}

	// Wait briefly and verify the echoed owner message from Socket Mode did NOT create a duplicate in Gian-IM!
	time.Sleep(150 * time.Millisecond)
	threadMsgs, err := ownerClient.ListMessages(ctx, conv.ID, botMsg.ID)
	if err != nil {
		t.Fatalf("list thread messages: %v", err)
	}
	// ListMessages(convID, rootID) returns replies (and possibly root depending on store); count replies only.
	replyCountBeforeSlack := 0
	for _, m := range threadMsgs {
		if m.RootID == botMsg.ID {
			replyCountBeforeSlack++
		}
	}
	if replyCountBeforeSlack != 2 {
		t.Fatalf("echo loop detected! expected 2 replies in Gian thread, got %d", replyCountBeforeSlack)
	}

	// --- Test C: Slack owner reply in thread (with @Gian 0.8.X + file_share) -> Gian-IM SendMessage ---
	// Also push an external user message and a bot message that MUST be ignored!
	mockSlack.pushEvent("env-ignored-other-user", SlackEvent{
		Type:        "message",
		Channel:     slackChanID,
		ChannelType: "group",
		User:        "U_STRANGER_99",
		Text:        "Should be ignored",
		TS:          "1700000100.000001",
	})
	mockSlack.pushEvent("env-ignored-bot", SlackEvent{
		Type:        "message",
		Channel:     slackChanID,
		ChannelType: "group",
		BotID:       "B_OTHER",
		User:        ownerSlackU,
		Text:        "Bot message should be ignored",
		TS:          "1700000100.000002",
	})
	mockSlack.pushEvent("env-owner-thread-reply", SlackEvent{
		Type:        "message",
		Subtype:     "thread_broadcast",
		Channel:     slackChanID,
		ChannelType: "group",
		User:        ownerSlackU,
		Text:        "Hey @Gian 0.8.X please review the spec!",
		TS:          "1700000100.000003",
		ThreadTS:    p0.TS,
		Files: []SlackFile{
			{
				ID:                 "F_SLK_1",
				Name:               "spec.txt",
				URLPrivateDownload: mockSlack.srv.URL + "/files/spec.txt",
			},
		},
	})

	var slackOrigGianMsg c.Message
	waitUntil(t, 3*time.Second, "Slack owner reply mirrored into Gian-IM thread", func() bool {
		list, err := ownerClient.ListMessages(ctx, conv.ID, botMsg.ID)
		if err != nil {
			return false
		}
		for _, m := range list {
			if m.Body == "Hey @Gian 0.8.X please review the spec!" {
				slackOrigGianMsg = m
				return true
			}
		}
		return false
	})

	if !mockSlack.isAcked("env-owner-thread-reply") {
		t.Fatalf("expected Socket Mode envelope_id to be acknowledged")
	}
	if slackOrigGianMsg.RootID != botMsg.ID {
		t.Fatalf("expected root_id=%s, got %s", botMsg.ID, slackOrigGianMsg.RootID)
	}
	if !slackOrigGianMsg.AlsoSend {
		t.Fatalf("expected also_send=true for Slack thread_broadcast")
	}
	if len(slackOrigGianMsg.Mentions) != 1 || slackOrigGianMsg.Mentions[0].ID != botActor.ID || slackOrigGianMsg.Mentions[0].Kind != c.Bot {
		t.Fatalf("expected @Gian 0.8.X mention resolved to bot actor, got %+v", slackOrigGianMsg.Mentions)
	}
	if len(slackOrigGianMsg.Attachments) != 1 || slackOrigGianMsg.Attachments[0].Name != "spec.txt" {
		t.Fatalf("expected Slack file attachment uploaded to Gian-IM, got %+v", slackOrigGianMsg.Attachments)
	}

	// Verify ZERO echo loop back to Slack (Slack post count must stay 3!).
	time.Sleep(200 * time.Millisecond)
	mockSlack.mu.Lock()
	postCountAfterSlackMsg := len(mockSlack.posts)
	mockSlack.mu.Unlock()
	if postCountAfterSlackMsg != 3 {
		t.Fatalf("echo loop detected! expected 3 Slack posts total, got %d", postCountAfterSlackMsg)
	}

	// --- Test D: Edits & Deletes in both directions ---
	// D1: Gian edit -> Slack chat.update
	if err := ownerClient.EditMessage(ctx, c.EditMessageCmd{
		OpID:           "op-edit-1",
		Actor:          ownerActor,
		ConversationID: conv.ID,
		MessageID:      replyBroadcast.ID,
		Body:           "Owner broadcast reply (edited in Gian)",
	}); err != nil {
		t.Fatalf("gian edit message: %v", err)
	}
	waitUntil(t, 3*time.Second, "Gian edit mirrored to Slack chat.update", func() bool {
		mockSlack.mu.Lock()
		defer mockSlack.mu.Unlock()
		return len(mockSlack.updates) >= 1
	})
	mockSlack.mu.Lock()
	upd0 := mockSlack.updates[0]
	mockSlack.mu.Unlock()
	if upd0.TS != p2.TS || upd0.Text != "Owner broadcast reply (edited in Gian)" || upd0.Token != userToken {
		t.Fatalf("unexpected Slack chat.update: %+v", upd0)
	}

	// D2: Slack message_changed -> Gian EditMessage
	mockSlack.pushEvent("env-slack-edit", SlackEvent{
		Type:    "message",
		Subtype: "message_changed",
		Channel: slackChanID,
		Message: &SlackMessagePayload{
			User: ownerSlackU,
			TS:   "1700000100.000003",
			Text: "Hey @Gian 0.8.X please review v2 of the spec!",
		},
	})
	waitUntil(t, 3*time.Second, "Slack edit mirrored to Gian-IM", func() bool {
		m, err := ownerClient.GetMessage(ctx, conv.ID, slackOrigGianMsg.ID)
		return err == nil && m.Body == "Hey @Gian 0.8.X please review v2 of the spec!"
	})
	// Confirm zero echo back to Slack chat.update (count remains 1).
	time.Sleep(150 * time.Millisecond)
	mockSlack.mu.Lock()
	updateCount := len(mockSlack.updates)
	mockSlack.mu.Unlock()
	if updateCount != 1 {
		t.Fatalf("edit echo loop detected! expected 1 chat.update, got %d", updateCount)
	}

	// --- Test E: Reactions in both directions ---
	// E1: Gian reaction.updated (👍 -> +1) -> Slack reactions.add
	if err := ownerClient.ToggleReaction(ctx, c.ToggleReactionCmd{
		OpID:           "op-react-bot-add",
		Actor:          botActor,
		ConversationID: conv.ID,
		MessageID:      botMsg.ID,
		Emoji:          "👍",
	}); err != nil {
		t.Fatalf("gian add reaction: %v", err)
	}
	waitUntil(t, 3*time.Second, "Gian 👍 mirrored to Slack +1", func() bool {
		mockSlack.mu.Lock()
		defer mockSlack.mu.Unlock()
		return len(mockSlack.reactions) >= 1
	})
	mockSlack.mu.Lock()
	r0 := mockSlack.reactions[0]
	mockSlack.mu.Unlock()
	if r0.Action != "add" || r0.Name != "+1" || r0.TS != p0.TS {
		t.Fatalf("unexpected Slack reaction add: %+v", r0)
	}

	// E2: Gian reaction removed -> Slack reactions.remove
	if err := ownerClient.ToggleReaction(ctx, c.ToggleReactionCmd{
		OpID:           "op-react-bot-rem",
		Actor:          botActor,
		ConversationID: conv.ID,
		MessageID:      botMsg.ID,
		Emoji:          "👍",
	}); err != nil {
		t.Fatalf("gian remove reaction: %v", err)
	}
	waitUntil(t, 3*time.Second, "Gian 👍 removal mirrored to Slack reactions.remove", func() bool {
		mockSlack.mu.Lock()
		defer mockSlack.mu.Unlock()
		return len(mockSlack.reactions) >= 2
	})
	mockSlack.mu.Lock()
	r1 := mockSlack.reactions[1]
	mockSlack.mu.Unlock()
	if r1.Action != "remove" || r1.Name != "+1" || r1.TS != p0.TS {
		t.Fatalf("unexpected Slack reaction remove: %+v", r1)
	}

	// E3: Slack reaction_added (tada -> 🎉) -> Gian ToggleReaction
	mockSlack.pushEvent("env-react-add", SlackEvent{
		Type:     "reaction_added",
		User:     ownerSlackU,
		Reaction: "tada",
		Item:     &SlackReactionItem{Type: "message", Channel: slackChanID, TS: p0.TS},
	})
	waitUntil(t, 3*time.Second, "Slack tada reaction mirrored to Gian 🎉", func() bool {
		m, err := ownerClient.GetMessage(ctx, conv.ID, botMsg.ID)
		if err != nil {
			return false
		}
		for _, rx := range m.Reactions {
			if rx.Emoji == "🎉" && rx.Count == 1 {
				return true
			}
		}
		return false
	})
	// Confirm reaction did not echo back to Slack!
	time.Sleep(150 * time.Millisecond)
	mockSlack.mu.Lock()
	reactCount := len(mockSlack.reactions)
	mockSlack.mu.Unlock()
	if reactCount != 2 {
		t.Fatalf("reaction echo loop detected! expected 2 Slack reaction calls, got %d", reactCount)
	}

	// E4: Slack reaction_removed (tada -> 🎉) -> Gian ToggleReaction removes 🎉
	mockSlack.pushEvent("env-react-rem", SlackEvent{
		Type:     "reaction_removed",
		User:     ownerSlackU,
		Reaction: "tada",
		Item:     &SlackReactionItem{Type: "message", Channel: slackChanID, TS: p0.TS},
	})
	waitUntil(t, 3*time.Second, "Slack tada removal mirrored to Gian", func() bool {
		m, err := ownerClient.GetMessage(ctx, conv.ID, botMsg.ID)
		return err == nil && len(m.Reactions) == 0
	})

	// --- Test F: Deletes in both directions ---
	// F1: Gian delete -> Slack chat.delete
	if err := ownerClient.DeleteMessage(ctx, c.DeleteMessageCmd{
		OpID:           "op-del-1",
		Actor:          botActor,
		ConversationID: conv.ID,
		MessageID:      replyNormal.ID,
	}); err != nil {
		t.Fatalf("gian delete message: %v", err)
	}
	waitUntil(t, 3*time.Second, "Gian delete mirrored to Slack chat.delete", func() bool {
		mockSlack.mu.Lock()
		defer mockSlack.mu.Unlock()
		return len(mockSlack.deletes) >= 1
	})
	mockSlack.mu.Lock()
	d0 := mockSlack.deletes[0]
	mockSlack.mu.Unlock()
	if d0.TS != p1.TS || d0.Token != botToken {
		t.Fatalf("unexpected Slack chat.delete: %+v", d0)
	}

	// F2: Slack message_deleted -> Gian DeleteMessage
	mockSlack.pushEvent("env-slack-del", SlackEvent{
		Type:      "message",
		Subtype:   "message_deleted",
		Channel:   slackChanID,
		DeletedTS: "1700000100.000003",
		PreviousMessage: &SlackMessagePayload{
			User: ownerSlackU,
			TS:   "1700000100.000003",
		},
	})
	waitUntil(t, 3*time.Second, "Slack delete mirrored to Gian-IM", func() bool {
		m, err := ownerClient.GetMessage(ctx, conv.ID, slackOrigGianMsg.ID)
		return err == nil && m.DeletedAt != nil
	})

	cancel()
	if err := <-runErrCh; err != nil && err != context.Canceled {
		t.Fatalf("unexpected bridge exit error: %v", err)
	}
}

func TestBackfillIdempotencyAndAutoChannels(t *testing.T) {
	ctx := context.Background()

	gianDB, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("open gian sqlite: %v", err)
	}
	defer gianDB.Close()

	svc := core.New(gianDB, nil, nil)
	companyID := "co-bf-1"
	ownerActor := c.Actor{Kind: c.Human, ID: "mem-owner"}
	botActor := c.Actor{Kind: c.Bot, ID: "mem-bot-ops", HostID: "dev-1"}

	gianSrv := httptest.NewServer(httpapi.New(svc, testGianAuth{
		companyID: companyID,
		owner:     ownerActor,
		bots:      []c.Actor{botActor},
	}))
	defer gianSrv.Close()

	client, err := sdk.NewRemote(sdk.RemoteConfig{
		BaseURL: gianSrv.URL,
		Auth:    staticBearer("tok"),
	})
	if err != nil {
		t.Fatalf("new remote: %v", err)
	}

	// Create 1 channel + 1 DM with bot.
	chConv, err := client.CreateConversation(ctx, c.CreateConversationCmd{
		OpID:      "op-ch",
		Actor:     ownerActor,
		CompanyID: companyID,
		Kind:      c.Channel,
		Name:      "Release Alerts",
	})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	if err := client.UpsertMember(ctx, c.UpsertMemberCmd{
		OpID:           "op-ch-bot",
		Actor:          ownerActor,
		ConversationID: chConv.ID,
		Member:         c.Member{Actor: botActor, Role: c.Participant},
	}); err != nil {
		t.Fatalf("add bot: %v", err)
	}
	dmConv, err := client.GetOrCreateDM(ctx, c.GetOrCreateDMCmd{
		OpID:         "op-dm",
		Actor:        ownerActor,
		CompanyID:    companyID,
		PeerMemberID: botActor.ID,
		PeerKind:     c.Bot,
		PeerHostID:   botActor.HostID,
	})
	if err != nil {
		t.Fatalf("create dm: %v", err)
	}

	// Seed 3 main messages + 1 thread reply on the latest message in chConv.
	for i := 1; i <= 3; i++ {
		msg, err := client.SendMessage(ctx, c.SendMessageCmd{
			ClientMsgID:    fmt.Sprintf("bf-main-%d", i),
			Actor:          botActor,
			ConversationID: chConv.ID,
			Body:           fmt.Sprintf("Main message #%d", i),
		})
		if err != nil {
			t.Fatalf("send main %d: %v", i, err)
		}
		if i == 3 {
			if _, err := client.SendMessage(ctx, c.SendMessageCmd{
				ClientMsgID:    "bf-reply-3",
				Actor:          ownerActor,
				ConversationID: chConv.ID,
				RootID:         msg.ID,
				Body:           "Reply on #3",
			}); err != nil {
				t.Fatalf("send reply: %v", err)
			}
		}
	}

	mockSlack := newMockSlackServer(t, "xoxb-bf", "xapp-bf", "", "U_OWNER")
	mockSlack.echoPosts = false

	mapStore, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("open mapping store: %v", err)
	}
	defer mapStore.Close()

	ownerProf := MemberProfile{ID: ownerActor.ID, Kind: c.Human, Handle: "rich", DisplayName: "Rich"}
	botProf := MemberProfile{ID: botActor.ID, Kind: c.Bot, Handle: "ops-bot", DisplayName: "Ops Bot"}

	bridge, err := New(Config{
		SlackBotToken:    "xoxb-bf",
		SlackAppToken:    "xapp-bf",
		SlackOwnerUserID: "U_OWNER",
		SlackAPIBaseURL:  mockSlack.apiURL(),
		GianIMURL:        gianSrv.URL,
		AutoChannels:     true,
	}, Dependencies{
		GianClient: client,
		Directory: staticDirectory{
			companyID: companyID,
			owner:     ownerProf,
			members:   []MemberProfile{ownerProf, botProf},
		},
		Store:       mapStore,
		Slack:       NewSlackClient(mockSlack.apiURL(), "xoxb-bf", "xapp-bf", "", nil),
		CompanyID:   companyID,
		OwnerMember: ownerProf,
		Logger:      log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("new bridge: %v", err)
	}
	if err := bridge.RefreshMembers(ctx); err != nil {
		t.Fatalf("refresh members: %v", err)
	}

	// EnsureChannels should auto-create private channels "release-alerts" and "dm-ops-bot".
	if err := bridge.EnsureChannels(ctx); err != nil {
		t.Fatalf("ensure channels: %v", err)
	}
	if _, ok, _ := mapStore.SlackChannelForGian(chConv.ID); !ok {
		t.Fatalf("expected channel %s to be auto-mapped", chConv.ID)
	}
	if _, ok, _ := mapStore.SlackChannelForGian(dmConv.ID); !ok {
		t.Fatalf("expected DM %s to be auto-mapped", dmConv.ID)
	}

	mockSlack.mu.Lock()
	var names []string
	for _, ch := range mockSlack.channels {
		names = append(names, ch.Name)
		if !ch.IsPrivate {
			t.Fatalf("expected auto-created channel %s to be private", ch.Name)
		}
	}
	inviteCount := len(mockSlack.invites)
	mockSlack.mu.Unlock()

	if inviteCount != 2 {
		t.Fatalf("expected 2 owner invites, got %d", inviteCount)
	}
	joinedNames := strings.Join(names, ",")
	if !strings.Contains(joinedNames, "release-alerts") || !strings.Contains(joinedNames, "dm-ops-bot") {
		t.Fatalf("expected release-alerts and dm-ops-bot channels, got %v", names)
	}

	// Backfill latest 2 main messages (#2 and #3) + thread reply on #3 = 3 Slack posts total!
	if err := bridge.Backfill(ctx, 2); err != nil {
		t.Fatalf("first backfill: %v", err)
	}
	mockSlack.mu.Lock()
	firstPosts := append([]recordedPost(nil), mockSlack.posts...)
	mockSlack.mu.Unlock()

	if len(firstPosts) != 3 {
		t.Fatalf("expected 3 backfilled Slack posts (main #2, main #3, reply #3), got %d: %+v", len(firstPosts), firstPosts)
	}
	if firstPosts[0].Text != "Main message #2" || firstPosts[1].Text != "Main message #3" || firstPosts[2].Text != "Reply on #3" {
		t.Fatalf("unexpected backfill order: %+v", firstPosts)
	}
	if firstPosts[2].ThreadTS != firstPosts[1].TS {
		t.Fatalf("expected backfilled reply thread_ts=%s, got %s", firstPosts[1].TS, firstPosts[2].ThreadTS)
	}
	// Bot without AvatarURL should receive a deterministic icon_emoji fallback.
	if firstPosts[0].IconEmoji == "" || firstPosts[0].IconEmoji != DeterministicBotEmoji(botActor.ID) {
		t.Fatalf("expected deterministic icon_emoji fallback, got %q", firstPosts[0].IconEmoji)
	}
	// Owner without SLACK_USER_TOKEN should fall back to SLACK_BOT_TOKEN with username.
	if firstPosts[2].Token != "xoxb-bf" || firstPosts[2].Username != "Rich" {
		t.Fatalf("expected fallback bot token + username Rich when SLACK_USER_TOKEN unset, got %+v", firstPosts[2])
	}

	// Second backfill MUST be 100% idempotent (0 additional Slack posts).
	if err := bridge.Backfill(ctx, 2); err != nil {
		t.Fatalf("second backfill: %v", err)
	}
	mockSlack.mu.Lock()
	afterSecond := len(mockSlack.posts)
	mockSlack.mu.Unlock()
	if afterSecond != 3 {
		t.Fatalf("backfill not idempotent! expected 3 posts, got %d", afterSecond)
	}
}

func TestEnrollSignAndFilePermissions(t *testing.T) {
	tmpDir := t.TempDir()
	var enrolledPub ed25519.PublicKey

	gianSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/enroll":
			var req struct {
				EnrollmentCode string `json:"enrollment_code"`
				PublicKey      string `json:"public_key"`
				DeviceLabel    string `json:"device_label"`
				Platform       string `json:"platform"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req.EnrollmentCode != "INVITE-123" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch req.Platform {
			case "macos", "linux", "windows", "ios", "unknown":
			default:
				t.Errorf("invalid enroll platform %q", req.Platform)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			rawPub, err := base64.RawURLEncoding.DecodeString(req.PublicKey)
			if err != nil || len(rawPub) != ed25519.PublicKeySize || len(req.PublicKey) != 43 {
				t.Errorf("invalid public key format: len=%d err=%v", len(req.PublicKey), err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			enrolledPub = ed25519.PublicKey(rawPub)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_id": "dev-enrolled-1",
				"member_id": "mem-owner-1",
				"member": map[string]any{
					"id":           "mem-owner-1",
					"handle":       "owner",
					"display_name": "Owner",
				},
			})
		case "/v1/me":
			// Verify Ed25519 signature against the exact gian-im-v1 canonical string.
			devID := r.Header.Get(headerGianDeviceID)
			ts := r.Header.Get(headerGianTimestamp)
			nonce := r.Header.Get(headerGianNonce)
			sigB64 := r.Header.Get(headerGianSignature)
			if devID != "dev-enrolled-1" || ts == "" || len(nonce) < 16 || len(sigB64) != 86 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if _, err := strconv.ParseInt(ts, 10, 64); err != nil {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			bodyBytes, _ := io.ReadAll(r.Body)
			bodyHash := gianEmptySHA256
			if len(bodyBytes) > 0 {
				sum := sha256.Sum256(bodyBytes)
				bodyHash = hex.EncodeToString(sum[:])
			}
			canonical := strings.Join([]string{
				gianSigningDomain,
				r.Method,
				r.URL.RequestURI(),
				ts,
				nonce,
				bodyHash,
			}, "\n")
			sigBytes, err := base64.RawURLEncoding.DecodeString(sigB64)
			if err != nil || !ed25519.Verify(enrolledPub, []byte(canonical), sigBytes) {
				t.Errorf("Ed25519 signature verification failed")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"company_id": "co-enrolled-1",
				"member": map[string]any{
					"id":           "mem-owner-1",
					"kind":         "human",
					"handle":       "owner",
					"display_name": "Owner",
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer gianSrv.Close()

	id, err := Enroll(context.Background(), nil, gianSrv.URL, "INVITE-123", "test-bridge", tmpDir)
	if err != nil {
		t.Fatalf("Enroll failed: %v", err)
	}
	if id.DeviceID != "dev-enrolled-1" || id.CompanyID != "co-enrolled-1" {
		t.Fatalf("unexpected enrolled identity: %+v", id)
	}

	keyInfo, err := os.Stat(filepath.Join(tmpDir, "device.json"))
	if err != nil {
		t.Fatalf("stat device.json: %v", err)
	}
	if keyInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected device.json mode 0600, got %o", keyInfo.Mode().Perm())
	}

	dbPath := filepath.Join(tmpDir, "mapping.db")
	st, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("OpenStore file: %v", err)
	}
	defer st.Close()

	dbInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("stat mapping.db: %v", err)
	}
	if dbInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected mapping.db mode 0600, got %o", dbInfo.Mode().Perm())
	}
}

func TestEmojiAndMentionParsingAndEnvLoader(t *testing.T) {
	// Emoji round-trip.
	pairs := map[string]string{
		"👍":  "+1",
		"❤️": "heart",
		"🎉":  "tada",
		"🔥":  "fire",
		"👀":  "eyes",
		"✅":  "white_check_mark",
		"😂":  "joy",
	}
	for u, sc := range pairs {
		if got := UnicodeToSlackShortcode(u); got != sc {
			t.Errorf("UnicodeToSlackShortcode(%q) = %q, want %q", u, got, sc)
		}
		if got := SlackShortcodeToUnicode(sc); got != u {
			t.Errorf("SlackShortcodeToUnicode(%q) = %q, want %q", sc, got, u)
		}
	}
	if got := SlackShortcodeToUnicode("+1::skin-tone-3"); got != "👍" {
		t.Errorf("skin-tone normalization failed: got %q", got)
	}

	// Mention parsing with multi-word & dotted bot names.
	members := []MemberProfile{
		{ID: "b1", Kind: c.Bot, Handle: "gian", DisplayName: "Gian"},
		{ID: "b2", Kind: c.Bot, Handle: "gian-08x", DisplayName: "Gian 0.8.X"},
		{ID: "h1", Kind: c.Human, Handle: "rich", DisplayName: "Rich"},
	}
	got := ParseMentions("cc email@gian.dev: @Gian 0.8.X and @rich, ping @gian-08x!", members)
	if len(got) != 2 || got[0].ID != "b2" || got[1].ID != "h1" {
		t.Fatalf("unexpected parsed mentions: %+v", got)
	}

	// Env file parsing + RedactedSummary never leaks secrets.
	envPath := filepath.Join(t.TempDir(), "bridge.env")
	content := strings.Join([]string{
		"# sample config",
		`SLACK_BOT_TOKEN="xoxb-super-secret"`,
		`export SLACK_APP_TOKEN='xapp-super-secret'`,
		`SLACK_USER_TOKEN=xoxp-super-secret`,
		`SLACK_OWNER_USER_ID=U12345`,
		`GIAN_IM_URL=https://im.example.com/`,
		`SLACK_CHANNEL_MAP=conv-1=C1, conv-2=C2`,
		`SLACK_AUTO_CHANNELS=true`,
		`SLACK_BACKFILL=25`,
	}, "\n")
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write env file: %v", err)
	}
	cfg, err := LoadConfig(envPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if cfg.GianIMURL != "https://im.example.com" || cfg.Backfill != 25 || !cfg.AutoChannels || len(cfg.ChannelMap) != 2 {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}
	summary := cfg.RedactedSummary()
	for _, secret := range []string{"xoxb-super-secret", "xapp-super-secret", "xoxp-super-secret"} {
		if strings.Contains(summary, secret) {
			t.Fatalf("RedactedSummary leaked secret %q: %s", secret, summary)
		}
	}
}
