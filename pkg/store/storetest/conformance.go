// Package storetest defines adapter conformance through the shared domain API.
package storetest

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/core"
	"github.com/RichToyo/Gian-IM/pkg/store"
)

var owner = c.Actor{Kind: c.Human, ID: "owner"}
var peer = c.Actor{Kind: c.Bot, ID: "peer", HostID: "here"}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantCode(t *testing.T, err error, code c.ErrorCode) {
	t.Helper()
	var e *c.Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}

type fixture struct {
	*core.Service
	t  *testing.T
	id string
}

func (f fixture) send(key, root string, also bool) c.Message {
	f.t.Helper()
	v, err := f.SendMessage(f.t.Context(), c.SendMessageCmd{Actor: owner, ConversationID: f.id, ClientMsgID: key, Body: key, RootID: root, AlsoSend: also})
	check(f.t, err)
	return v
}

func (f fixture) message(id string) c.Message {
	f.t.Helper()
	m, err := f.GetMessage(f.t.Context(), f.id, id)
	check(f.t, err)
	return m
}

func (f fixture) events(types ...c.EventType) {
	f.t.Helper()
	events, err := f.ListEvents(f.t.Context(), "co", 0, 100)
	check(f.t, err)
	var got []c.EventType
	for _, e := range events {
		got = append(got, e.Type)
	}
	want := append([]c.EventType{c.ConversationCreated, c.MemberUpdated, c.MemberUpdated}, types...)
	if !slices.Equal(got, want) {
		f.t.Fatalf("events %v, want %v", got, want)
	}
}

// Run requires an empty, isolated store per subtest. The factory owns cleanup.
func Run(t *testing.T, newStore func(*testing.T) store.Store) {
	setup := func(t *testing.T) fixture {
		t.Helper()
		s := core.New(newStore(t), nil, nil)
		cmd := c.CreateConversationCmd{CompanyID: "co", Kind: c.Channel, Actor: owner, OpID: "create", Name: "room"}
		v, err := s.CreateConversation(t.Context(), cmd)
		check(t, err)
		again, err := s.CreateConversation(t.Context(), cmd)
		check(t, err)
		if v.ID == "" || again.ID != v.ID {
			t.Fatal("create did not return a stable ID")
		}
		check(t, s.UpsertMember(t.Context(), c.UpsertMemberCmd{Actor: owner, ConversationID: v.ID, Member: c.Member{Actor: peer}, OpID: "add"}))
		return fixture{s, t, v.ID}
	}

	t.Run("conversations and members", func(t *testing.T) {
		f := setup(t)
		ctx := t.Context()
		check(t, f.UpsertMember(ctx, c.UpsertMemberCmd{Actor: owner, ConversationID: f.id, Member: c.Member{Actor: peer, Online: true}, OpID: "online"}))
		members, err := f.ListMembers(ctx, f.id)
		check(t, err)
		if len(members) != 2 || !slices.ContainsFunc(members, func(m c.Member) bool { return m.Actor == peer && m.Online }) {
			t.Fatal(members)
		}
		check(t, f.RemoveMember(ctx, c.RemoveMemberCmd{Actor: owner, ConversationID: f.id, MemberID: peer.ID, OpID: "remove"}))
		members, err = f.ListMembers(ctx, f.id)
		check(t, err)
		if len(members) != 1 || members[0].Role != c.Owner {
			t.Fatal(members)
		}
		check(t, f.UpdateConversation(ctx, c.UpdateConversationCmd{Actor: owner, ConversationID: f.id, Name: "new", Topic: "topic", Archived: true, OpID: "archive"}))
		list, err := f.ListConversations(ctx, "co")
		check(t, err)
		if len(list) != 1 || !list[0].Archived || list[0].Name != "new" || list[0].Topic != "topic" {
			t.Fatal(list)
		}
		_, err = f.SendMessage(ctx, c.SendMessageCmd{Actor: owner, ConversationID: f.id, ClientMsgID: "blocked", Body: "test"})
		wantCode(t, err, c.Conflict)
		del := c.DeleteConversationCmd{Actor: owner, ConversationID: f.id, OpID: "delete"}
		check(t, f.DeleteConversation(ctx, del))
		check(t, f.DeleteConversation(ctx, del))
		_, err = f.GetConversation(ctx, f.id)
		wantCode(t, err, c.NotFound)
		f.events(c.MemberUpdated, c.MemberRemoved, c.ConversationUpdated, c.ConversationDeleted)
	})

	t.Run("single reply projection and receipts", func(t *testing.T) {
		f := setup(t)
		root := f.send("root", "", false)
		reply := f.send("reply", root.ID, false)
		both := f.send("both", root.ID, true)
		again := f.send("both", root.ID, true)
		if again.ID != both.ID || again.Seq != both.Seq {
			t.Fatal("duplicate send")
		}
		main, err := f.ListMessages(t.Context(), f.id, "")
		check(t, err)
		thread, err := f.ListMessages(t.Context(), f.id, root.ID)
		check(t, err)
		if len(main) != 2 || main[0].ID != root.ID || main[1].ID != both.ID || !main[1].AlsoSend || len(thread) != 3 || thread[0].ID != root.ID || thread[1].ID != reply.ID || thread[2].ID != both.ID {
			t.Fatalf("main=%v thread=%v", main, thread)
		}
		_, err = f.SendMessage(t.Context(), c.SendMessageCmd{Actor: owner, ConversationID: f.id, ClientMsgID: "both", Body: "changed"})
		wantCode(t, err, c.Conflict)
		f.events(c.MessageCreated, c.MessageCreated, c.MessageCreated)
	})

	t.Run("edit and tombstone", func(t *testing.T) {
		f := setup(t)
		ctx := t.Context()
		id := f.send("original", "", false).ID
		edit := c.EditMessageCmd{Actor: owner, ConversationID: f.id, MessageID: id, Body: "edited", OpID: "edit"}
		check(t, f.EditMessage(ctx, edit))
		if v := f.message(id); v.Body != "edited" || v.EditedAt == nil {
			t.Fatal(v)
		}
		del := c.DeleteMessageCmd{Actor: peer, ConversationID: f.id, MessageID: id, OpID: "del"}
		wantCode(t, f.DeleteMessage(ctx, del), c.Forbidden)
		del.Actor = owner
		check(t, f.DeleteMessage(ctx, del))
		if v := f.message(id); v.Body != "" || v.DeletedAt == nil {
			t.Fatal(v)
		}
		edit.OpID = "again"
		wantCode(t, f.EditMessage(ctx, edit), c.Conflict)
		f.events(c.MessageCreated, c.MessageUpdated, c.MessageDeleted)
	})

	t.Run("reaction aggregation and pins", func(t *testing.T) {
		f := setup(t)
		ctx := t.Context()
		id := f.send("msg", "", false).ID
		for i, a := range []c.Actor{owner, peer, owner, peer} {
			cmd := c.ToggleReactionCmd{Actor: a, ConversationID: f.id, MessageID: id, Emoji: "+1", OpID: fmt.Sprint(i)}
			check(t, f.ToggleReaction(ctx, cmd))
			check(t, f.ToggleReaction(ctx, cmd))
			r := f.message(id).Reactions
			n := []int{1, 2, 1, 0}[i]
			if n == 0 && len(r) != 0 || n > 0 && (len(r) != 1 || r[0].Count != n || len(r[0].MemberIDs) != n) {
				t.Fatal(r)
			}
		}
		for _, on := range []bool{true, false} {
			check(t, f.SetPin(ctx, c.SetPinCmd{Actor: owner, ConversationID: f.id, MessageID: id, Pinned: on, OpID: fmt.Sprint(on)}))
			pins, err := f.ListPins(ctx, f.id)
			check(t, err)
			if on && (len(pins) != 1 || pins[0].MessageID != id) || !on && len(pins) != 0 {
				t.Fatal(pins)
			}
		}
		f.events(c.MessageCreated, c.ReactionUpdated, c.ReactionUpdated, c.ReactionUpdated, c.ReactionUpdated, c.PinUpdated, c.PinUpdated)
	})

	t.Run("monotonic cursors", func(t *testing.T) {
		f := setup(t)
		ctx := t.Context()
		a := f.send("a", "", false)
		b := f.send("b", "", false)
		first := f.send("first", a.ID, false)
		last := f.send("last", b.ID, true)
		for _, seq := range []int64{last.Seq, first.Seq} {
			key := fmt.Sprint(seq)
			check(t, f.MarkRead(ctx, c.MarkReadCmd{Actor: owner, ConversationID: f.id, OpID: key, Seq: seq}))
			check(t, f.MarkThreadRead(ctx, c.MarkThreadReadCmd{Actor: owner, ConversationID: f.id, RootID: a.ID, OpID: key, Seq: seq}))
		}
		for _, seq := range []int64{first.Seq, last.Seq, 1} {
			check(t, f.MarkAllThreadsRead(ctx, c.MarkAllThreadsReadCmd{Actor: owner, ConversationID: f.id, Seq: seq, OpID: fmt.Sprint(seq)}))
		}
		read, err := f.GetReadCursor(ctx, f.id, owner.ID)
		check(t, err)
		if read.Seq != last.Seq {
			t.Fatal(read)
		}
		for _, root := range []string{a.ID, b.ID} {
			cur, err := f.GetThreadReadCursor(ctx, f.id, owner.ID, root)
			check(t, err)
			if cur.Seq != last.Seq {
				t.Fatal(cur)
			}
		}
		f.events(c.MessageCreated, c.MessageCreated, c.MessageCreated, c.MessageCreated, c.ReadUpdated, c.ThreadReadUpdated, c.ThreadReadUpdated, c.ThreadReadUpdated)
	})

	t.Run("member scoped private state", func(t *testing.T) {
		f := setup(t)
		ctx := t.Context()
		id := f.send("msg", "", false).ID
		set := func(a c.Actor, on bool, body string) {
			key := fmt.Sprint(on)
			check(t, f.SetSaved(ctx, c.SetSavedCmd{Actor: a, ConversationID: f.id, MessageID: id, Saved: on, OpID: key}))
			check(t, f.SaveDraft(ctx, c.SaveDraftCmd{Actor: a, ConversationID: f.id, RootID: id, Body: body, OpID: key}))
			check(t, f.SetThreadFollow(ctx, c.SetThreadFollowCmd{Actor: a, ConversationID: f.id, RootID: id, Following: on, OpID: key}))
		}
		set(owner, true, "mine")
		set(peer, true, "theirs")
		set(owner, false, "")
		for member, n := range map[string]int{owner.ID: 0, peer.ID: 1} {
			saved, err := f.ListSaved(ctx, f.id, member)
			check(t, err)
			drafts, err := f.ListDrafts(ctx, f.id, member)
			check(t, err)
			follows, err := f.ListThreadFollows(ctx, f.id, member)
			check(t, err)
			if len(saved) != n || len(drafts) != n || len(follows) != n {
				t.Fatal(saved, drafts, follows)
			}
			if n == 1 && (drafts[0].Body != "theirs" || saved[0].MessageID != id || follows[0].RootID != id) {
				t.Fatal("wrong member data")
			}
		}
		f.events(c.MessageCreated)
	})

	t.Run("ordered exclusive company pages", func(t *testing.T) {
		f := setup(t)
		ctx := t.Context()
		_, err := f.CreateConversation(ctx, c.CreateConversationCmd{CompanyID: "other", Actor: owner, Kind: c.Channel, OpID: "create"})
		check(t, err)
		f.send("one", "", false)
		last := f.send("two", "", false)
		var after int64
		for _, n := range []int{2, 2, 1, 0} {
			page, err := f.ListEvents(ctx, "co", after, 2)
			check(t, err)
			if len(page) != n {
				t.Fatal(page)
			}
			for _, e := range page {
				if e.Seq <= after || e.CompanyID != "co" || e.ConversationID != f.id || !json.Valid(e.Payload) || e.CreatedAt.IsZero() {
					t.Fatal(e)
				}
				after = e.Seq
			}
		}
		if after != last.Seq {
			t.Fatal("wrong message watermark")
		}
	})

	t.Run("moderation by admin and owner", func(t *testing.T) {
		f := setup(t)
		ctx := t.Context()
		admin := c.Actor{Kind: c.Human, ID: "moderator"}
		check(t, f.UpsertMember(ctx, c.UpsertMemberCmd{
			Actor: owner, ConversationID: f.id, OpID: "admin",
			Member: c.Member{Actor: admin, Role: c.Admin},
		}))
		for _, actor := range []c.Actor{admin, owner} {
			msg, err := f.SendMessage(ctx, c.SendMessageCmd{
				Actor: peer, ConversationID: f.id, Body: "test", ClientMsgID: actor.ID,
			})
			check(t, err)
			check(t, f.DeleteMessage(ctx, c.DeleteMessageCmd{
				Actor: actor, ConversationID: f.id, MessageID: msg.ID, OpID: "moderate",
			}))
			if f.message(msg.ID).DeletedAt == nil {
				t.Fatal("missing tombstone")
			}
		}
	})

	t.Run("storage cursor guard", func(t *testing.T) {
		db := newStore(t)
		ctx := t.Context()
		s := core.New(db, nil, nil)
		v, err := s.CreateConversation(ctx, c.CreateConversationCmd{
			Actor: owner, CompanyID: "co", Kind: c.Channel, OpID: "create",
		})
		check(t, err)
		check(t, db.Update(ctx, func(tx store.Tx) error {
			for _, seq := range []int64{2, 1} {
				if err := tx.Advance(c.ThreadReadCursor{ConversationID: v.ID, MemberID: owner.ID, Seq: seq}); err != nil {
					return err
				}
			}
			return nil
		}))
		cur, err := db.GetReadCursor(ctx, v.ID, owner.ID)
		check(t, err)
		if cur.Seq != 2 {
			t.Fatal(cur)
		}
	})

	t.Run("rollback", func(t *testing.T) {
		db := newStore(t)
		ctx := t.Context()
		abort := errors.New("abort")
		err := db.Update(ctx, func(tx store.Tx) error {
			if err := tx.InsertConversation(c.Conversation{ID: "x", CompanyID: "co", Kind: c.Channel}); err != nil {
				return err
			}
			seq, err := tx.ReserveSeq()
			if err != nil {
				return err
			}
			if err := tx.Append(c.Event{Seq: seq, CompanyID: "co", ConversationID: "x", Type: c.ConversationCreated, Payload: json.RawMessage("{}")}); err != nil {
				return err
			}
			if err := tx.Record("x", store.Receipt{Digest: "test"}); err != nil {
				return err
			}
			return abort
		})
		if !errors.Is(err, abort) {
			t.Fatal(err)
		}
		_, err = db.GetConversation(ctx, "x")
		wantCode(t, err, c.NotFound)
		seq, err := db.LatestSeq(ctx, "co")
		check(t, err)
		if seq != 0 {
			t.Fatal("leaked event")
		}
		check(t, db.Update(ctx, func(tx store.Tx) error {
			_, ok, err := tx.Lookup("x")
			if ok {
				return errors.New("leaked receipt")
			}
			return err
		}))
	})
}
