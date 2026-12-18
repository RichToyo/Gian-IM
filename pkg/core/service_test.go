package core_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/core"
	"github.com/RichToyo/Gian-IM/pkg/store/sqlite"
)

type clock struct{}

func (clock) Now() time.Time { return time.Unix(100, 0) }

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func want(t *testing.T, err error, code c.ErrorCode) {
	t.Helper()
	var e *c.Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}

var owner = c.Actor{ID: "owner", Kind: c.Human}

func setup(t *testing.T) (*core.Service, string) {
	t.Helper()
	db, err := sqlite.Open(":memory:")
	check(t, err)
	t.Cleanup(func() { db.Close() })
	s := core.New(db, clock{}, nil)
	v, err := s.CreateConversation(t.Context(), c.CreateConversationCmd{CompanyID: "co", Actor: owner, Kind: c.Channel, OpID: "create"})
	check(t, err)
	return s, v.ID
}

func TestValidationAndEvents(t *testing.T) {
	s, id := setup(t)
	ctx := t.Context()
	start, err := s.LatestSeq(ctx, "co")
	check(t, err)
	for _, x := range []c.SendMessageCmd{
		{ClientMsgID: "id", Body: " "},
		{Body: "no key"},
		{ClientMsgID: "id", Body: "body", AlsoSend: true},
		{ClientMsgID: "id", Attachments: []c.AttachmentRef{{}}},
	} {
		x.Actor = owner
		x.ConversationID = id
		_, err := s.SendMessage(ctx, x)
		want(t, err, c.Invalid)
	}
	x := c.SendMessageCmd{Actor: owner, ConversationID: id, ClientMsgID: "id", Attachments: []c.AttachmentRef{{ID: "attachment"}}}
	msg, err := s.SendMessage(ctx, x)
	check(t, err)
	page, err := s.ListEvents(ctx, "co", start, 10)
	check(t, err)
	if len(page) != 1 || page[0].Type != c.MessageCreated || page[0].Seq != msg.Seq || !page[0].CreatedAt.Equal(clock{}.Now()) {
		t.Fatal(page)
	}
	var got c.Message
	check(t, json.Unmarshal(page[0].Payload, &got))
	if got.ID != msg.ID || len(got.Attachments) != 1 {
		t.Fatal(got)
	}
}

func TestPermissions(t *testing.T) {
	s, id := setup(t)
	ctx := t.Context()
	author := c.Actor{ID: "author", Kind: c.Bot}
	other := c.Actor{ID: "other", Kind: c.Human}
	add := func(a c.Actor, role c.Role) {
		check(t, s.UpsertMember(ctx, c.UpsertMemberCmd{Actor: owner, OpID: a.ID + string(role), ConversationID: id, Member: c.Member{Actor: a, Role: role}}))
	}
	add(author, c.Participant)
	add(other, c.Participant)
	send := c.SendMessageCmd{Actor: author, ConversationID: id, ClientMsgID: "a", Body: "a"}
	v, err := s.SendMessage(ctx, send)
	check(t, err)
	edit := c.EditMessageCmd{Actor: other, ConversationID: id, MessageID: v.ID, Body: "b", OpID: "edit"}
	want(t, s.EditMessage(ctx, edit), c.Forbidden)
	edit.Actor = c.Actor{ID: author.ID, Kind: c.Human}
	want(t, s.EditMessage(ctx, edit), c.Forbidden)
	edit.Actor = author
	check(t, s.EditMessage(ctx, edit))
	edit.Actor = other
	add(other, c.Admin)
	check(t, s.EditMessage(ctx, edit))
	check(t, s.DeleteMessage(ctx, c.DeleteMessageCmd{Actor: other, ConversationID: id, MessageID: v.ID, OpID: "del"}))
	send.ClientMsgID = "b"
	v, err = s.SendMessage(ctx, send)
	check(t, err)
	check(t, s.DeleteMessage(ctx, c.DeleteMessageCmd{Actor: owner, ConversationID: id, MessageID: v.ID, OpID: "del"}))
}

func TestConcurrentIdempotency(t *testing.T) {
	s, id := setup(t)
	ctx := t.Context()
	cmd := c.SendMessageCmd{Actor: owner, ConversationID: id, Body: "same", ClientMsgID: "key"}
	type result struct {
		v   c.Message
		err error
	}
	results := make(chan result, 12)
	for range cap(results) {
		go func() {
			v, err := s.SendMessage(ctx, cmd)
			results <- result{v, err}
		}()
	}
	var first string
	for range cap(results) {
		r := <-results
		check(t, r.err)
		if first != "" && r.v.ID != first {
			t.Fatal("duplicate result")
		}
		first = r.v.ID
	}
	events, err := s.ListEvents(ctx, "co", 0, 100)
	check(t, err)
	if len(events) != 3 {
		t.Fatal(events)
	}
}
