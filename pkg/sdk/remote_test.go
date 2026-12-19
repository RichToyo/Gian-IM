package sdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/core"
	"github.com/RichToyo/Gian-IM/pkg/sdk"
	"github.com/RichToyo/Gian-IM/pkg/sdk/sqlitequeue"
	"github.com/RichToyo/Gian-IM/pkg/store/sqlite"
	"github.com/RichToyo/Gian-IM/pkg/transport/httpapi"
)

type token string

func (t token) Token(context.Context) (string, error) { return string(t), nil }

type auth struct{}

func (auth) Authenticate(r *http.Request) (string, c.Actor, error) {
	switch r.Header.Get("Authorization") {
	case "Bearer owner":
		return "co", owner, nil
	case "Bearer peer":
		return "co", c.Actor{ID: "peer", Kind: c.Human}, nil
	case "Bearer foreign":
		return "other", owner, nil
	default:
		return "", c.Actor{}, errors.New("denied")
	}
}

type fixture struct {
	*sdk.Remote
	service *core.Service
	cfg     sdk.RemoteConfig
	status  atomic.Int32
	sends   atomic.Int32
}

func remote(t *testing.T, config sdk.RemoteConfig) *fixture {
	t.Helper()
	db, err := sqlite.Open(":memory:")
	check(t, err)
	t.Cleanup(func() { db.Close() })
	f := &fixture{service: core.New(db, nil, nil)}
	api := httpapi.New(f.service, auth{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/messages/send" {
			f.sends.Add(1)
		}
		switch code := f.status.Load(); code {
		case 0:
			api.ServeHTTP(w, r)
		case -1:
			panic(http.ErrAbortHandler)
		case -2:
			// The server commits, but the acknowledgement is lost.
			api.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		case 400:
			f.status.Store(0)
			http.Error(w, "terminal", 400)
		default:
			http.Error(w, "unavailable", int(code))
		}
	}))
	t.Cleanup(srv.Close)
	config.BaseURL = srv.URL
	config.Auth = token("owner")
	f.cfg = config
	f.Remote, err = sdk.NewRemote(config)
	check(t, err)
	return f
}

func (f *fixture) room(t *testing.T, kind c.ConversationKind, host string) string {
	t.Helper()
	v, err := f.CreateConversation(t.Context(), c.CreateConversationCmd{CompanyID: "spoof", Kind: kind, OpID: string(kind)})
	check(t, err)
	if v.CompanyID != "co" {
		t.Fatal(v)
	}
	check(t, f.UpsertMember(t.Context(), c.UpsertMemberCmd{ConversationID: v.ID, Member: c.Member{Actor: c.Actor{ID: "bot", Kind: c.Bot}, HostID: host}, OpID: "bot"}))
	return v.ID
}

func send(id, key string) c.SendMessageCmd {
	return c.SendMessageCmd{Actor: owner, ConversationID: id, ClientMsgID: key, Body: key}
}

func want(t *testing.T, err error, code c.ErrorCode) {
	t.Helper()
	var e *c.Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}

func TestRemoteRoundTrip(t *testing.T) {
	f := remote(t, sdk.RemoteConfig{})
	id := f.room(t, c.Channel, "away")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start, err := f.LatestSeq(ctx, "co")
	check(t, err)
	stream, err := f.Subscribe(ctx)
	check(t, err)
	root, err := f.SendMessage(ctx, send(id, "root"))
	check(t, err)
	select {
	case e := <-stream:
		if e.Seq != root.Seq || e.Type != c.MessageCreated {
			t.Fatal(e)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cmd := send(id, "both")
	cmd.RootID = root.ID
	cmd.AlsoSend = true
	reply, err := f.SendMessage(ctx, cmd)
	check(t, err)
	if reply.Pending || reply.Sender != owner {
		t.Fatal(reply)
	}
	cmd.Body = "changed"
	_, err = f.SendMessage(ctx, cmd)
	want(t, err, c.Conflict)
	check(t, f.EditMessage(ctx, c.EditMessageCmd{ConversationID: id, MessageID: reply.ID, Body: "edited", OpID: "edit"}))
	toggle := c.ToggleReactionCmd{ConversationID: id, MessageID: reply.ID, Emoji: "+1", OpID: "toggle"}
	check(t, f.ToggleReaction(ctx, toggle))
	check(t, f.ToggleReaction(ctx, toggle))
	for _, thread := range []string{"", root.ID} {
		list, err := f.ListMessages(ctx, id, thread)
		check(t, err)
		if len(list) != 2 || list[1].ID != reply.ID || list[1].Body != "edited" || len(list[1].Reactions) != 1 {
			t.Fatal(list)
		}
	}
	check(t, f.SetPin(ctx, c.SetPinCmd{ConversationID: id, MessageID: root.ID, Pinned: true, OpID: "pin"}))
	pins, err := f.ListPins(ctx, id)
	check(t, err)
	if len(pins) != 1 || pins[0].MessageID != root.ID {
		t.Fatal(pins)
	}
	check(t, f.MarkRead(ctx, c.MarkReadCmd{ConversationID: id, Seq: reply.Seq, OpID: "read"}))
	check(t, f.MarkThreadRead(ctx, c.MarkThreadReadCmd{ConversationID: id, RootID: root.ID, Seq: root.Seq, OpID: "thread"}))
	check(t, f.MarkAllThreadsRead(ctx, c.MarkAllThreadsReadCmd{ConversationID: id, Seq: reply.Seq, OpID: "all"}))
	cur, err := f.GetReadCursor(ctx, id, owner.ID)
	check(t, err)
	tc, err := f.GetThreadReadCursor(ctx, id, owner.ID, root.ID)
	check(t, err)
	if cur.Seq != reply.Seq || tc.Seq != reply.Seq {
		t.Fatal(cur, tc)
	}
	check(t, f.SetSaved(ctx, c.SetSavedCmd{ConversationID: id, MessageID: root.ID, Saved: true, OpID: "save"}))
	check(t, f.SaveDraft(ctx, c.SaveDraftCmd{ConversationID: id, Body: "draft", OpID: "draft"}))
	check(t, f.SetThreadFollow(ctx, c.SetThreadFollowCmd{ConversationID: id, RootID: root.ID, Following: true, OpID: "follow"}))
	saved, err := f.ListSaved(ctx, id, owner.ID)
	check(t, err)
	drafts, err := f.ListDrafts(ctx, id, owner.ID)
	check(t, err)
	follows, err := f.ListThreadFollows(ctx, id, owner.ID)
	check(t, err)
	if len(saved) != 1 || len(drafts) != 1 || len(follows) != 1 {
		t.Fatal(saved, drafts, follows)
	}
	check(t, f.DeleteMessage(ctx, c.DeleteMessageCmd{ConversationID: id, MessageID: reply.ID, OpID: "del"}))
	tomb, err := f.GetMessage(ctx, id, reply.ID)
	check(t, err)
	if tomb.DeletedAt == nil || tomb.Body != "" {
		t.Fatal(tomb)
	}
	events, err := f.ListEvents(ctx, "co", start, 50)
	check(t, err)
	if len(events) != 9 || events[0].Seq != root.Seq || events[8].Type != c.MessageDeleted {
		t.Fatal(events)
	}
	cancel()
	for range stream {
	}
}

func TestRemoteVisibility(t *testing.T) {
	f := remote(t, sdk.RemoteConfig{})
	ctx := t.Context()
	id := f.room(t, c.Channel, "here")
	as := func(who token) *sdk.Remote {
		cfg := f.cfg
		cfg.Auth = who
		r, err := sdk.NewRemote(cfg)
		check(t, err)
		return r
	}
	_, err := as("invalid").ListConversations(ctx, "co")
	want(t, err, c.Unauthenticated)
	_, err = as("foreign").SendMessage(ctx, send(id, "foreign"))
	want(t, err, c.NotFound)
	peer := as("peer")
	_, err = peer.ListMessages(ctx, id, "")
	want(t, err, c.Forbidden)
	check(t, f.UpsertMember(ctx, c.UpsertMemberCmd{ConversationID: id, OpID: "peer", Member: c.Member{Actor: c.Actor{Kind: c.Human, ID: "peer"}}}))
	_, err = peer.ListDrafts(ctx, id, owner.ID)
	want(t, err, c.Forbidden)
	check(t, f.RemoveMember(ctx, c.RemoveMemberCmd{ConversationID: id, OpID: "remove", MemberID: "peer"}))
	stream, err := peer.Subscribe(ctx)
	check(t, err)
	_, err = f.SendMessage(ctx, send(id, "private"))
	check(t, err)
	v, err := peer.CreateConversation(ctx, c.CreateConversationCmd{OpID: "peer", Kind: c.Channel})
	check(t, err)
	select {
	case e := <-stream:
		if e.ConversationID != v.ID {
			t.Fatal(e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missing visible event")
	}
	events, err := peer.ListEvents(ctx, "co", 0, 2)
	check(t, err)
	if len(events) != 2 || events[0].Type != c.MemberRemoved || events[1].ConversationID != v.ID {
		t.Fatal(events)
	}
	check(t, f.DeleteConversation(ctx, c.DeleteConversationCmd{ConversationID: id, OpID: "delete"}))
	list, err := f.ListEvents(ctx, "co", 0, 1)
	check(t, err)
	if len(list) != 1 || list[0].Type != c.ConversationDeleted {
		t.Fatal(list)
	}
	var fields map[string]any
	check(t, json.Unmarshal(list[0].Payload, &fields))
	if _, ok := fields["audience"]; ok {
		t.Fatal("internal audience exposed")
	}
}

func TestDurableFIFO(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "outbox.db")
	q, err := sqlitequeue.Open(path)
	check(t, err)
	var pending, delivered, failed []string
	cfg := sdk.RemoteConfig{LocalHostID: "here", Queue: q,
		OnPending: func(v c.Message) {
			if _, ok, err := q.Head(ctx); !ok || err != nil {
				t.Fatal("wake before persistence")
			}
			pending = append(pending, v.ClientMsgID)
		},
		OnDelivered: func(v c.Message) { delivered = append(delivered, v.ClientMsgID) },
		OnFailed: func(cmd c.SendMessageCmd, e *c.Error) {
			if e.Retryable() {
				t.Fatal(e)
			}
			failed = append(failed, cmd.ClientMsgID)
		},
	}
	f := remote(t, cfg)
	dm := f.room(t, c.DM, "here")
	channel := f.room(t, c.Channel, "away")
	f.status.Store(-1)
	_, err = f.SendMessage(ctx, send(channel, "remote"))
	want(t, err, c.OfflineUnsupported)
	want(t, f.EditMessage(ctx, c.EditMessageCmd{ConversationID: dm}), c.OfflineUnsupported)
	want(t, f.DeleteMessage(ctx, c.DeleteMessageCmd{ConversationID: dm}), c.OfflineUnsupported)
	want(t, f.SaveDraft(ctx, c.SaveDraftCmd{ConversationID: dm}), c.OfflineUnsupported)
	for _, key := range []string{"a", "a", "b", "c"} {
		v, err := f.SendMessage(ctx, send(dm, key))
		check(t, err)
		if !v.Pending || v.ClientMsgID != key {
			t.Fatal(v)
		}
	}
	if !slices.Equal(pending, []string{"a", "b", "c"}) {
		t.Fatal(pending)
	}
	check(t, q.Close())
	q, err = sqlitequeue.Open(path)
	check(t, err)
	defer q.Close()
	f.cfg.Queue = q
	f.Remote, err = sdk.NewRemote(f.cfg)
	check(t, err)
	n := f.sends.Load()
	f.status.Store(503)
	want(t, f.FlushOfflineQueue(ctx), c.Unavailable)
	head, ok, err := q.Head(ctx)
	check(t, err)
	if !ok || head.ClientMsgID != "a" || f.sends.Load() != n+1 {
		t.Fatal(head)
	}
	f.status.Store(400)
	check(t, f.FlushOfflineQueue(ctx))
	failures, err := q.Failures(ctx)
	check(t, err)
	if len(failures) != 1 || failures[0].Command.ClientMsgID != "a" || !slices.Equal(failed, []string{"a"}) || !slices.Equal(delivered, []string{"b", "c"}) {
		t.Fatal(failures, failed, delivered)
	}
	list, err := f.ListMessages(ctx, dm, "")
	check(t, err)
	if len(list) != 2 || list[0].Body != "b" || list[1].Body != "c" {
		t.Fatal(list)
	}
	_, ok, err = q.Head(ctx)
	check(t, err)
	if ok {
		t.Fatal("queue not drained")
	}
}

func TestLostAckAndPlacementChange(t *testing.T) {
	q, err := sqlitequeue.Open(":memory:")
	check(t, err)
	defer q.Close()
	f := remote(t, sdk.RemoteConfig{Queue: q, LocalHostID: "here"})
	ctx := t.Context()
	id := f.room(t, c.DM, "here")
	f.status.Store(-2)
	msg, err := f.SendMessage(ctx, send(id, "once"))
	check(t, err)
	if !msg.Pending {
		t.Fatal(msg)
	}
	f.status.Store(0)
	check(t, f.FlushOfflineQueue(ctx))
	list, err := f.ListMessages(ctx, id, "")
	check(t, err)
	if len(list) != 1 {
		t.Fatal(list)
	}
	check(t, f.UpsertMember(ctx, c.UpsertMemberCmd{ConversationID: id, OpID: "move", Member: c.Member{Actor: c.Actor{ID: "bot", Kind: c.Bot}, HostID: "away"}}))
	f.status.Store(503)
	_, err = f.SendMessage(ctx, send(id, "deny"))
	want(t, err, c.OfflineUnsupported)
}

func TestActorMismatchRejectedAndBotHeaderAutoSet(t *testing.T) {
	ctx := t.Context()
	f := remote(t, sdk.RemoteConfig{})
	// Mismatched actor on any command is rejected with 403 Forbidden.
	_, err := f.CreateConversation(ctx, c.CreateConversationCmd{
		OpID: "spoof", Actor: c.Actor{ID: "not-owner", Kind: c.Human}, Kind: c.Channel,
	})
	want(t, err, c.Forbidden)

	// Verify Remote automatically sets X-Gian-As-Bot-Id BEFORE signing when Actor.Kind == Bot.
	var seenHeaderBeforeSign string
	var seenHeaderOnServer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHeaderOnServer = r.Header.Get(c.HeaderAsBotID)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(c.Message{ID: "m1", ClientMsgID: "c1", ConversationID: "conv1"})
	}))
	defer srv.Close()
	client, err := sdk.NewRemote(sdk.RemoteConfig{
		BaseURL: srv.URL,
		SignRequest: func(req *http.Request, _ []byte) error {
			seenHeaderBeforeSign = req.Header.Get(c.HeaderAsBotID)
			return nil
		},
	})
	check(t, err)
	_, err = client.SendMessage(ctx, c.SendMessageCmd{
		Actor: c.Actor{Kind: c.Bot, ID: "bot_42"}, ConversationID: "conv1", ClientMsgID: "c1", Body: "hi",
	})
	check(t, err)
	if seenHeaderBeforeSign != "bot_42" || seenHeaderOnServer != "bot_42" {
		t.Fatalf("expected X-Gian-As-Bot-Id=bot_42 before sign (%q) and on server (%q)", seenHeaderBeforeSign, seenHeaderOnServer)
	}
}
