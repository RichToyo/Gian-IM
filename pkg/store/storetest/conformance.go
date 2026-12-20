// Package storetest defines adapter conformance through the shared domain API.
package storetest

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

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

	t.Run("dm idempotent and symmetric", func(t *testing.T) {
		ctx := t.Context()
		s := core.New(newStore(t), nil, nil)
		dm1, err := s.GetOrCreateDM(ctx, c.GetOrCreateDMCmd{
			OpID: "dm-1", Actor: owner, CompanyID: "co",
			PeerMemberID: peer.ID, PeerKind: c.Bot, PeerHostID: peer.HostID,
		})
		check(t, err)
		if dm1.Kind != c.DM || dm1.DMKey != c.DMKey(owner.ID, peer.ID) {
			t.Fatal(dm1)
		}
		// Same op_id replay returns same DM.
		dmReplay, err := s.GetOrCreateDM(ctx, c.GetOrCreateDMCmd{
			OpID: "dm-1", Actor: owner, CompanyID: "co",
			PeerMemberID: peer.ID, PeerKind: c.Bot, PeerHostID: peer.HostID,
		})
		check(t, err)
		if dmReplay.ID != dm1.ID {
			t.Fatalf("replay created new DM: %s != %s", dmReplay.ID, dm1.ID)
		}
		// Symmetric call from peer with new op_id returns exact same DM without duplicate events.
		beforeSeq, err := s.LatestSeq(ctx, "co")
		check(t, err)
		dmSym, err := s.GetOrCreateDM(ctx, c.GetOrCreateDMCmd{
			OpID: "dm-sym", Actor: peer, CompanyID: "co",
			PeerMemberID: owner.ID, PeerKind: c.Human,
		})
		check(t, err)
		if dmSym.ID != dm1.ID {
			t.Fatalf("symmetric call created new DM: %s != %s", dmSym.ID, dm1.ID)
		}
		afterSeq, err := s.LatestSeq(ctx, "co")
		check(t, err)
		if afterSeq != beforeSeq {
			t.Fatalf("symmetric DM emitted extra events: %d -> %d", beforeSeq, afterSeq)
		}
		members, err := s.ListMembers(ctx, dm1.ID)
		check(t, err)
		if len(members) != 2 || !c.IsLocalFallbackEligible(members, peer.HostID) {
			t.Fatalf("unexpected DM members or fallback eligibility: %+v", members)
		}
		// Bot-initiated DM with human still grants human Owner role for Dynamic A+.
		otherHuman := c.Actor{Kind: c.Human, ID: "alice"}
		dmBotFirst, err := s.GetOrCreateDM(ctx, c.GetOrCreateDMCmd{
			OpID: "dm-bot-first", Actor: peer, CompanyID: "co",
			PeerMemberID: otherHuman.ID, PeerKind: c.Human,
		})
		check(t, err)
		members2, err := s.ListMembers(ctx, dmBotFirst.ID)
		check(t, err)
		if !c.IsLocalFallbackEligible(members2, peer.HostID) {
			t.Fatalf("bot-initiated DM should still be local fallback eligible: %+v", members2)
		}
		// Self-DM rejected.
		_, err = s.GetOrCreateDM(ctx, c.GetOrCreateDMCmd{
			OpID: "dm-self", Actor: owner, CompanyID: "co", PeerMemberID: owner.ID,
		})
		wantCode(t, err, c.Invalid)
	})

	t.Run("discoverable channels and self-join", func(t *testing.T) {
		ctx := t.Context()
		s := core.New(newStore(t), nil, nil)
		pub, err := s.CreateConversation(ctx, c.CreateConversationCmd{
			OpID: "pub", Actor: owner, CompanyID: "co", Kind: c.Channel,
			Name: "engineering", Topic: "backend systems", Discoverable: true,
		})
		check(t, err)
		priv, err := s.CreateConversation(ctx, c.CreateConversationCmd{
			OpID: "priv", Actor: owner, CompanyID: "co", Kind: c.Channel,
			Name: "secret", Topic: "private", Discoverable: false,
		})
		check(t, err)
		arch, err := s.CreateConversation(ctx, c.CreateConversationCmd{
			OpID: "arch", Actor: owner, CompanyID: "co", Kind: c.Channel,
			Name: "old-eng", Topic: "legacy", Discoverable: true,
		})
		check(t, err)
		check(t, s.UpdateConversation(ctx, c.UpdateConversationCmd{
			OpID: "arch-upd", Actor: owner, ConversationID: arch.ID,
			Name: arch.Name, Topic: arch.Topic, Discoverable: true, Archived: true,
		}))

		list, err := s.ListDiscoverableChannels(ctx, "co", "")
		check(t, err)
		if len(list) != 1 || list[0].ID != pub.ID {
			t.Fatalf("discoverable list = %+v", list)
		}
		filtered, err := s.ListDiscoverableChannels(ctx, "co", "BACKEND")
		check(t, err)
		if len(filtered) != 1 || filtered[0].ID != pub.ID {
			t.Fatalf("filtered discoverable = %+v", filtered)
		}
		empty, err := s.ListDiscoverableChannels(ctx, "co", "nomatch")
		check(t, err)
		if len(empty) != 0 {
			t.Fatalf("expected empty discoverable filter, got %+v", empty)
		}

		joiner := c.Actor{Kind: c.Human, ID: "joiner"}
		// Non-discoverable and archived cannot be joined.
		wantCode(t, s.JoinConversation(ctx, c.JoinConversationCmd{OpID: "j-priv", Actor: joiner, ConversationID: priv.ID}), c.Forbidden)
		wantCode(t, s.JoinConversation(ctx, c.JoinConversationCmd{OpID: "j-arch", Actor: joiner, ConversationID: arch.ID}), c.Conflict)
		// Discoverable channel self-join succeeds and is idempotent.
		check(t, s.JoinConversation(ctx, c.JoinConversationCmd{OpID: "j-pub", Actor: joiner, ConversationID: pub.ID}))
		check(t, s.JoinConversation(ctx, c.JoinConversationCmd{OpID: "j-pub-2", Actor: joiner, ConversationID: pub.ID}))
		m, err := s.GetMember(ctx, pub.ID, joiner.ID)
		check(t, err)
		if m.Role != c.Participant {
			t.Fatalf("expected participant role, got %+v", m)
		}
	})

	t.Run("search messages visibility and tombstones", func(t *testing.T) {
		ctx := t.Context()
		s := core.New(newStore(t), nil, nil)
		c1, err := s.CreateConversation(ctx, c.CreateConversationCmd{OpID: "c1", Actor: owner, CompanyID: "co", Kind: c.Channel, Name: "c1"})
		check(t, err)
		c2, err := s.CreateConversation(ctx, c.CreateConversationCmd{OpID: "c2", Actor: owner, CompanyID: "co", Kind: c.Channel, Name: "c2"})
		check(t, err)
		check(t, s.UpsertMember(ctx, c.UpsertMemberCmd{OpID: "add-peer", Actor: owner, ConversationID: c1.ID, Member: c.Member{Actor: peer}}))

		m1, err := s.SendMessage(ctx, c.SendMessageCmd{Actor: owner, ConversationID: c1.ID, ClientMsgID: "m1", Body: "Alpha needle in c1"})
		check(t, err)
		m2, err := s.SendMessage(ctx, c.SendMessageCmd{Actor: owner, ConversationID: c1.ID, ClientMsgID: "m2", Body: "Deleted needle in c1"})
		check(t, err)
		check(t, s.DeleteMessage(ctx, c.DeleteMessageCmd{OpID: "del-m2", Actor: owner, ConversationID: c1.ID, MessageID: m2.ID}))
		_, err = s.SendMessage(ctx, c.SendMessageCmd{Actor: owner, ConversationID: c2.ID, ClientMsgID: "m3", Body: "Secret needle in c2"})
		check(t, err)

		// Owner sees both live messages (m1 and m3), NOT deleted tombstone m2.
		resOwner, err := s.SearchMessages(ctx, "co", "", []string{owner.ID}, "NEEDLE", 10)
		check(t, err)
		if len(resOwner) != 2 || resOwner[0].Body != "Secret needle in c2" || resOwner[1].ID != m1.ID {
			t.Fatalf("owner search = %+v", resOwner)
		}
		// Peer only has membership in c1, so sees only m1.
		resPeer, err := s.SearchMessages(ctx, "co", "", []string{peer.ID}, "needle", 10)
		check(t, err)
		if len(resPeer) != 1 || resPeer[0].ID != m1.ID {
			t.Fatalf("peer search = %+v", resPeer)
		}
		// Limit respected.
		resLim, err := s.SearchMessages(ctx, "co", "", []string{owner.ID}, "needle", 1)
		check(t, err)
		if len(resLim) != 1 {
			t.Fatalf("limit=1 returned %d", len(resLim))
		}
		// Other company returns nothing.
		resOther, err := s.SearchMessages(ctx, "other-co", "", []string{owner.ID}, "needle", 10)
		check(t, err)
		if len(resOther) != 0 {
			t.Fatalf("cross-company search leaked: %+v", resOther)
		}
	})

	t.Run("saved item done", func(t *testing.T) {
		f := setup(t)
		ctx := t.Context()
		msg := f.send("later-msg", "", false)
		wantCode(t, f.SetSavedDone(ctx, c.SetSavedDoneCmd{OpID: "d0", Actor: owner, ConversationID: f.id, MessageID: msg.ID, Done: true}), c.NotFound)
		check(t, f.SetSaved(ctx, c.SetSavedCmd{OpID: "s1", Actor: owner, ConversationID: f.id, MessageID: msg.ID, Saved: true}))
		items, err := f.ListSaved(ctx, f.id, owner.ID)
		check(t, err)
		if len(items) != 1 || items[0].Done {
			t.Fatalf("expected Done=false, got %+v", items)
		}
		check(t, f.SetSavedDone(ctx, c.SetSavedDoneCmd{OpID: "d1", Actor: owner, ConversationID: f.id, MessageID: msg.ID, Done: true}))
		items, err = f.ListSaved(ctx, f.id, owner.ID)
		check(t, err)
		if len(items) != 1 || !items[0].Done {
			t.Fatalf("expected Done=true, got %+v", items)
		}
		check(t, f.SetSavedDone(ctx, c.SetSavedDoneCmd{OpID: "d2", Actor: owner, ConversationID: f.id, MessageID: msg.ID, Done: false}))
		items, err = f.ListSaved(ctx, f.id, owner.ID)
		check(t, err)
		if len(items) != 1 || items[0].Done {
			t.Fatalf("expected Done=false after unmark, got %+v", items)
		}
	})

	t.Run("ask lifecycle", func(t *testing.T) {
		f := setup(t)
		ctx := t.Context()
		exp := time.Now().UTC().Add(time.Hour)
		ask, err := f.PublishAsk(ctx, c.PublishAskCmd{
			OpID: "pub-1", Actor: peer, ConversationID: f.id,
			RecipientID: owner.ID, Prompt: "Deploy to prod?",
			Options: []c.AskOption{{ID: "yes", Label: "Approve"}, {ID: "no", Label: "Reject"}},
			AllowText: true, ExpiresAt: &exp,
		})
		check(t, err)
		if ask.Status != c.AskStatusPending || ask.SourceMemberID != peer.ID || ask.RecipientID != owner.ID {
			t.Fatalf("unexpected ask: %+v", ask)
		}
		// Pending visible to both recipient and source.
		pendOwner, err := f.ListPendingAsks(ctx, "co", f.id, []string{owner.ID})
		check(t, err)
		pendPeer, err := f.ListPendingAsks(ctx, "co", f.id, []string{peer.ID})
		check(t, err)
		if len(pendOwner) != 1 || len(pendPeer) != 1 || pendOwner[0].ID != ask.ID {
			t.Fatalf("pending asks mismatch: owner=%+v peer=%+v", pendOwner, pendPeer)
		}
		// Non-recipient cannot answer.
		_, err = f.AnswerAsk(ctx, c.AnswerAskCmd{OpID: "ans-bad", Actor: peer, ConversationID: f.id, AskID: ask.ID, SelectedOptionID: "yes"})
		wantCode(t, err, c.Forbidden)
		// Invalid option rejected.
		_, err = f.AnswerAsk(ctx, c.AnswerAskCmd{OpID: "ans-opt", Actor: owner, ConversationID: f.id, AskID: ask.ID, SelectedOptionID: "bogus"})
		wantCode(t, err, c.Invalid)
		// Valid answer transitions to answered.
		answered, err := f.AnswerAsk(ctx, c.AnswerAskCmd{OpID: "ans-1", Actor: owner, ConversationID: f.id, AskID: ask.ID, SelectedOptionID: "yes", Answer: "ship it"})
		check(t, err)
		if answered.Status != c.AskStatusAnswered || answered.SelectedOptionID != "yes" || answered.Answer != "ship it" || answered.AnsweredAt == nil {
			t.Fatalf("unexpected answered ask: %+v", answered)
		}
		// Double answer with new OpID rejected.
		_, err = f.AnswerAsk(ctx, c.AnswerAskCmd{OpID: "ans-2", Actor: owner, ConversationID: f.id, AskID: ask.ID, SelectedOptionID: "no"})
		wantCode(t, err, c.Conflict)
		// Ack transitions to acked and removes from pending.
		acked, err := f.AckAsk(ctx, c.AckAskCmd{OpID: "ack-1", Actor: peer, ConversationID: f.id, AskID: ask.ID})
		check(t, err)
		if acked.Status != c.AskStatusAcked || acked.AckedAt == nil {
			t.Fatalf("unexpected acked ask: %+v", acked)
		}
		pendAfter, err := f.ListPendingAsks(ctx, "co", f.id, []string{owner.ID, peer.ID})
		check(t, err)
		if len(pendAfter) != 0 {
			t.Fatalf("expected no pending asks after ack, got %+v", pendAfter)
		}
		// Cancel flow.
		ask2, err := f.PublishAsk(ctx, c.PublishAskCmd{
			OpID: "pub-2", Actor: peer, ConversationID: f.id,
			RecipientID: owner.ID, Prompt: "Cancel me",
		})
		check(t, err)
		cancelled, err := f.CancelAsk(ctx, c.CancelAskCmd{OpID: "can-1", Actor: peer, ConversationID: f.id, AskID: ask2.ID})
		check(t, err)
		if cancelled.Status != c.AskStatusCancelled {
			t.Fatalf("unexpected cancelled ask: %+v", cancelled)
		}
		_, err = f.AnswerAsk(ctx, c.AnswerAskCmd{OpID: "ans-cancelled", Actor: owner, ConversationID: f.id, AskID: ask2.ID, Answer: "late"})
		wantCode(t, err, c.Conflict)
		f.events(c.AskUpdated, c.AskUpdated, c.AskUpdated, c.AskUpdated, c.AskUpdated)
	})

	t.Run("thread root reply_count and last_reply_at", func(t *testing.T) {
		f := setup(t)
		ctx := t.Context()

		rootA := f.send("root-a", "", false)
		rootB := f.send("root-b", "", false)

		// Initially zero replies and nil last_reply_at.
		main0, err := f.ListMessages(ctx, f.id, "")
		check(t, err)
		if len(main0) != 2 || main0[0].ReplyCount != 0 || main0[0].LastReplyAt != nil || main0[1].ReplyCount != 0 || main0[1].LastReplyAt != nil {
			t.Fatalf("expected zero initial reply summary: %+v", main0)
		}

		// Add two replies to rootA (one normal, one also_send) and one reply to rootB.
		time.Sleep(2 * time.Millisecond)
		r1 := f.send("a-reply-1", rootA.ID, false)
		time.Sleep(2 * time.Millisecond)
		r2 := f.send("a-reply-2", rootA.ID, true)
		time.Sleep(2 * time.Millisecond)
		rb1 := f.send("b-reply-1", rootB.ID, false)

		main1, err := f.ListMessages(ctx, f.id, "")
		check(t, err)
		byID := make(map[string]c.Message, len(main1))
		for _, m := range main1 {
			byID[m.ID] = m
		}
		if byID[rootA.ID].ReplyCount != 2 || byID[rootA.ID].LastReplyAt == nil || !byID[rootA.ID].LastReplyAt.Equal(r2.CreatedAt) {
			t.Fatalf("rootA summary mismatch: got count=%d last=%v want count=2 last=%v", byID[rootA.ID].ReplyCount, byID[rootA.ID].LastReplyAt, r2.CreatedAt)
		}
		if byID[rootB.ID].ReplyCount != 1 || byID[rootB.ID].LastReplyAt == nil || !byID[rootB.ID].LastReplyAt.Equal(rb1.CreatedAt) {
			t.Fatalf("rootB summary mismatch: got count=%d last=%v want count=1 last=%v", byID[rootB.ID].ReplyCount, byID[rootB.ID].LastReplyAt, rb1.CreatedAt)
		}
		// Non-root (also_send) message must not have a reply summary.
		if byID[r2.ID].ReplyCount != 0 || byID[r2.ID].LastReplyAt != nil {
			t.Fatalf("also_send reply should not have reply summary: %+v", byID[r2.ID])
		}

		// GetMessage on root also populates reply_count and last_reply_at.
		gotRootA := f.message(rootA.ID)
		if gotRootA.ReplyCount != 2 || gotRootA.LastReplyAt == nil || !gotRootA.LastReplyAt.Equal(r2.CreatedAt) {
			t.Fatalf("GetMessage(rootA) mismatch: %+v", gotRootA)
		}

		// Editing rootA does not freeze stale reply_count when replies are later deleted.
		check(t, f.EditMessage(ctx, c.EditMessageCmd{Actor: owner, ConversationID: f.id, MessageID: rootA.ID, Body: "root-a-edited", OpID: "edit-root-a"}))

		// Delete the latest reply r2 -> count drops to 1 and last_reply_at falls back to r1.
		check(t, f.DeleteMessage(ctx, c.DeleteMessageCmd{Actor: owner, ConversationID: f.id, MessageID: r2.ID, OpID: "del-r2"}))
		gotRootA = f.message(rootA.ID)
		if gotRootA.ReplyCount != 1 || gotRootA.LastReplyAt == nil || !gotRootA.LastReplyAt.Equal(r1.CreatedAt) {
			t.Fatalf("after deleting r2: got count=%d last=%v want count=1 last=%v", gotRootA.ReplyCount, gotRootA.LastReplyAt, r1.CreatedAt)
		}

		// Delete remaining reply r1 -> count drops to 0 and last_reply_at becomes nil.
		check(t, f.DeleteMessage(ctx, c.DeleteMessageCmd{Actor: owner, ConversationID: f.id, MessageID: r1.ID, OpID: "del-r1"}))
		main2, err := f.ListMessages(ctx, f.id, "")
		check(t, err)
		for _, m := range main2 {
			if m.ID == rootA.ID {
				if m.ReplyCount != 0 || m.LastReplyAt != nil {
					t.Fatalf("after deleting all replies on rootA: got count=%d last=%v want 0/nil", m.ReplyCount, m.LastReplyAt)
				}
			}
		}
	})
}
