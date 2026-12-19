package core

import (
	"context"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
)

func (m *mutation) advance(ctx context.Context, root string, seq int64) error {
	if seq < 0 {
		return fail(c.Invalid, "negative cursor")
	}
	cur, err := m.GetThreadReadCursor(ctx, m.conv.ID, m.member.Actor.ID, root)
	if err != nil && !absent(err) {
		return err
	}
	if err == nil && cur.Seq >= seq {
		return nil
	}
	next := c.ThreadReadCursor{ConversationID: m.conv.ID, MemberID: m.member.Actor.ID, RootID: root, Seq: seq}
	if err := m.Advance(next); err != nil {
		return err
	}
	if root == "" {
		return m.emit(c.ReadUpdated, c.ReadCursor{ConversationID: next.ConversationID, MemberID: next.MemberID, Seq: seq})
	}
	return m.emit(c.ThreadReadUpdated, next)
}

func (s *Service) MarkRead(ctx context.Context, x c.MarkReadCmd) error {
	return s.apply(ctx, x.Actor, x.ConversationID, x.OpID, x, func(m *mutation) error {
		return m.advance(ctx, "", x.Seq)
	}, nil)
}

func (s *Service) MarkThreadRead(ctx context.Context, x c.MarkThreadReadCmd) error {
	return s.apply(ctx, x.Actor, x.ConversationID, x.OpID, x, func(m *mutation) error {
		if err := m.root(ctx, x.RootID); err != nil {
			return err
		}
		return m.advance(ctx, x.RootID, x.Seq)
	}, nil)
}

func (s *Service) MarkAllThreadsRead(ctx context.Context, x c.MarkAllThreadsReadCmd) error {
	return s.apply(ctx, x.Actor, x.ConversationID, x.OpID, x, func(m *mutation) error {
		if x.Seq < 0 {
			return fail(c.Invalid, "negative cursor")
		}
		roots, err := m.ThreadRoots(m.conv.ID)
		if err != nil {
			return err
		}
		for _, root := range roots {
			if err := m.advance(ctx, root, x.Seq); err != nil {
				return err
			}
		}
		return nil
	}, nil)
}

func (s *Service) SetThreadFollow(ctx context.Context, x c.SetThreadFollowCmd) error {
	return s.apply(ctx, x.Actor, x.ConversationID, x.OpID, x, func(m *mutation) error {
		if err := m.root(ctx, x.RootID); err != nil {
			return err
		}
		return m.Tx.SetThreadFollow(c.ThreadFollow{ConversationID: m.conv.ID, MemberID: x.Actor.ID, RootID: x.RootID, Following: x.Following})
	}, nil)
}

func (s *Service) SetSaved(ctx context.Context, x c.SetSavedCmd) error {
	return s.apply(ctx, x.Actor, x.ConversationID, x.OpID, x, func(m *mutation) error {
		if _, err := m.GetMessage(ctx, m.conv.ID, x.MessageID); err != nil {
			return err
		}
		return m.Tx.SetSaved(c.SavedItem{ConversationID: m.conv.ID, MemberID: x.Actor.ID, MessageID: x.MessageID, CreatedAt: m.now}, x.Saved)
	}, nil)
}

func (s *Service) SetSavedDone(ctx context.Context, x c.SetSavedDoneCmd) error {
	return s.apply(ctx, x.Actor, x.ConversationID, x.OpID, x, func(m *mutation) error {
		items, err := m.ListSaved(ctx, m.conv.ID, x.Actor.ID)
		if err != nil {
			return err
		}
		for _, item := range items {
			if item.MessageID == x.MessageID {
				item.Done = x.Done
				return m.Tx.SetSaved(item, true)
			}
		}
		return fail(c.NotFound, "saved item not found")
	}, nil)
}

func (s *Service) SaveDraft(ctx context.Context, x c.SaveDraftCmd) error {
	return s.apply(ctx, x.Actor, x.ConversationID, x.OpID, x, func(m *mutation) error {
		if x.RootID != "" {
			if err := m.root(ctx, x.RootID); err != nil {
				return err
			}
		}
		return m.Tx.SaveDraft(c.Draft{ConversationID: m.conv.ID, MemberID: x.Actor.ID, RootID: x.RootID, Body: x.Body, UpdatedAt: m.now})
	}, nil)
}
