package core

import (
	"context"
	"slices"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/store"
)

func (m *mutation) live(ctx context.Context, id string) (c.Message, error) {
	v, err := m.GetMessage(ctx, m.conv.ID, id)
	if err != nil {
		return v, err
	}
	if v.DeletedAt != nil {
		return v, fail(c.Conflict, "message deleted")
	}
	return v, nil
}

func (m *mutation) root(ctx context.Context, id string) error {
	if blank(id) {
		return fail(c.Invalid, "root required")
	}
	v, err := m.GetMessage(ctx, m.conv.ID, id)
	if err != nil {
		return err
	}
	if v.RootID != "" {
		return fail(c.Invalid, "expected a thread root")
	}
	return nil
}

func (s *Service) SendMessage(ctx context.Context, x c.SendMessageCmd) (c.Message, error) {
	var v c.Message
	var conv c.Conversation
	created := false
	err := s.apply(ctx, x.Actor, x.ConversationID, x.ClientMsgID, x, func(m *mutation) error {
		if m.conv.Archived {
			return fail(c.Conflict, "conversation archived")
		}
		if blank(x.Body) && len(x.Attachments) == 0 {
			return fail(c.Invalid, "body or attachment required")
		}
		for _, a := range x.Attachments {
			if blank(a.ID) {
				return fail(c.Invalid, "attachment ID required")
			}
		}
		if x.RootID != "" || x.AlsoSend {
			if err := m.root(ctx, x.RootID); err != nil {
				return err
			}
		}
		seq, err := m.ReserveSeq()
		if err != nil {
			return err
		}
		v = c.Message{
			ID: s.ids.NewID(m.now), ConversationID: m.conv.ID, ClientMsgID: x.ClientMsgID,
			Sender: m.member.Actor, Body: x.Body, RootID: x.RootID, AlsoSend: x.AlsoSend,
			Mentions: x.Mentions, Attachments: x.Attachments, Seq: seq, CreatedAt: m.now,
		}
		m.resultID = v.ID
		if err := m.InsertMessage(v); err != nil {
			return err
		}
		conv = m.conv
		created = true
		return m.appendEvent(seq, c.MessageCreated, v)
	}, func(tx store.Tx, id string) error {
		var err error
		v, err = tx.GetMessage(ctx, x.ConversationID, id)
		return err
	})
	if err != nil {
		return c.Message{}, err
	}
	if created {
		s.notifyMessageCreated(conv, v)
	}
	return v, nil
}

func (m *mutation) editable(ctx context.Context, id string) (c.Message, error) {
	v, err := m.live(ctx, id)
	if err != nil {
		return v, err
	}
	if !m.admin() && (v.Sender.ID != m.member.Actor.ID || v.Sender.Kind != m.member.Actor.Kind) {
		return v, fail(c.Forbidden, "author or admin required")
	}
	return v, nil
}

func (m *mutation) update(v c.Message, kind c.EventType) error {
	if err := m.UpdateMessage(v); err != nil {
		return err
	}
	return m.emit(kind, v)
}

func (s *Service) EditMessage(ctx context.Context, x c.EditMessageCmd) error {
	return s.apply(ctx, x.Actor, x.ConversationID, x.OpID, x, func(m *mutation) error {
		v, err := m.editable(ctx, x.MessageID)
		if err != nil {
			return err
		}
		if blank(x.Body) && len(v.Attachments) == 0 {
			return fail(c.Invalid, "body or attachment required")
		}
		v.Body = x.Body
		v.EditedAt = &m.now
		return m.update(v, c.MessageUpdated)
	}, nil)
}

func (s *Service) DeleteMessage(ctx context.Context, x c.DeleteMessageCmd) error {
	return s.apply(ctx, x.Actor, x.ConversationID, x.OpID, x, func(m *mutation) error {
		v, err := m.editable(ctx, x.MessageID)
		if err != nil {
			return err
		}
		v.Body = ""
		v.Mentions = nil
		v.Attachments = nil
		v.DeletedAt = &m.now
		return m.update(v, c.MessageDeleted)
	}, nil)
}

// An OpID identifies one flip. Replaying that operation cannot flip it again.
func (s *Service) ToggleReaction(ctx context.Context, x c.ToggleReactionCmd) error {
	return s.apply(ctx, x.Actor, x.ConversationID, x.OpID, x, func(m *mutation) error {
		if blank(x.Emoji) {
			return fail(c.Invalid, "emoji required")
		}
		v, err := m.live(ctx, x.MessageID)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(v.Reactions, func(r c.Reaction) bool { return r.Emoji == x.Emoji })
		if i < 0 {
			i = len(v.Reactions)
			v.Reactions = append(v.Reactions, c.Reaction{Emoji: x.Emoji})
		}
		r := &v.Reactions[i]
		if j := slices.Index(r.MemberIDs, x.Actor.ID); j >= 0 {
			r.MemberIDs = slices.Delete(r.MemberIDs, j, j+1)
		} else {
			r.MemberIDs = append(r.MemberIDs, x.Actor.ID)
		}
		r.Count = len(r.MemberIDs)
		if r.Count == 0 {
			v.Reactions = slices.Delete(v.Reactions, i, i+1)
		}
		return m.update(v, c.ReactionUpdated)
	}, nil)
}

func (s *Service) SetPin(ctx context.Context, x c.SetPinCmd) error {
	return s.apply(ctx, x.Actor, x.ConversationID, x.OpID, x, func(m *mutation) error {
		v, err := m.GetMessage(ctx, m.conv.ID, x.MessageID)
		if err != nil {
			return err
		}
		if x.Pinned && v.DeletedAt != nil {
			return fail(c.Conflict, "message deleted")
		}
		pin := c.Pin{ConversationID: m.conv.ID, MessageID: v.ID, MemberID: x.Actor.ID, CreatedAt: m.now}
		if err := m.SetPin(pin, x.Pinned); err != nil {
			return err
		}
		return m.emit(c.PinUpdated, struct {
			c.Pin
			Pinned bool `json:"pinned"`
		}{pin, x.Pinned})
	}, nil)
}
