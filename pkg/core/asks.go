package core

import (
	"context"
	"slices"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/store"
)

func (s *Service) PublishAsk(ctx context.Context, x c.PublishAskCmd) (c.Ask, error) {
	var v c.Ask
	err := s.apply(ctx, x.Actor, x.ConversationID, x.OpID, x, func(m *mutation) error {
		if m.conv.Archived {
			return fail(c.Conflict, "conversation archived")
		}
		if blank(x.RecipientID) || blank(x.Prompt) {
			return fail(c.Invalid, "recipient and prompt required")
		}
		if _, err := m.GetMember(ctx, m.conv.ID, x.RecipientID); err != nil {
			return err
		}
		if x.MessageID != "" {
			if _, err := m.GetMessage(ctx, m.conv.ID, x.MessageID); err != nil {
				return err
			}
		}
		if x.RequiredText && !x.AllowText {
			return fail(c.Invalid, "required_text requires allow_text")
		}
		seen := make(map[string]struct{}, len(x.Options))
		for _, opt := range x.Options {
			if blank(opt.ID) || blank(opt.Label) {
				return fail(c.Invalid, "option id and label required")
			}
			if _, dup := seen[opt.ID]; dup {
				return fail(c.Invalid, "duplicate option id")
			}
			seen[opt.ID] = struct{}{}
		}
		askID := x.AskID
		if blank(askID) {
			askID = s.ids.NewID(m.now)
		}
		if _, err := m.GetAsk(ctx, m.conv.ID, askID); err == nil {
			return fail(c.Conflict, "ask already exists")
		} else if !absent(err) {
			return err
		}
		hostID := x.Actor.HostID
		if hostID == "" {
			hostID = m.member.Actor.HostID
		}
		if hostID == "" {
			hostID = m.member.HostID
		}
		v = c.Ask{
			ID:             askID,
			ConversationID: m.conv.ID,
			MessageID:      x.MessageID,
			SourceMemberID: m.member.Actor.ID,
			HostDeviceID:   hostID,
			RecipientID:    x.RecipientID,
			Status:         c.AskStatusPending,
			Prompt:         x.Prompt,
			Description:    x.Description,
			Options:        slices.Clone(x.Options),
			AllowText:      x.AllowText,
			RequiredText:   x.RequiredText,
			ExpiresAt:      x.ExpiresAt,
			CreatedAt:      m.now,
			UpdatedAt:      m.now,
		}
		m.resultID = v.ID
		if err := m.PutAsk(v); err != nil {
			return err
		}
		return m.emit(c.AskUpdated, v)
	}, func(tx store.Tx, id string) error {
		var err error
		v, err = tx.GetAsk(ctx, x.ConversationID, id)
		return err
	})
	if err != nil {
		return c.Ask{}, err
	}
	return v, nil
}

func (s *Service) AnswerAsk(ctx context.Context, x c.AnswerAskCmd) (c.Ask, error) {
	var v c.Ask
	err := s.apply(ctx, x.Actor, x.ConversationID, x.OpID, x, func(m *mutation) error {
		if blank(x.AskID) {
			return fail(c.Invalid, "ask ID required")
		}
		ask, err := m.GetAsk(ctx, m.conv.ID, x.AskID)
		if err != nil {
			return err
		}
		if ask.RecipientID != m.member.Actor.ID {
			return fail(c.Forbidden, "only recipient can answer ask")
		}
		if ask.Status != c.AskStatusPending {
			return fail(c.Conflict, "ask is not pending")
		}
		if ask.ExpiresAt != nil && !m.now.Before(*ask.ExpiresAt) {
			return fail(c.Conflict, "ask expired")
		}
		if len(ask.Options) > 0 {
			if blank(x.SelectedOptionID) || !slices.ContainsFunc(ask.Options, func(o c.AskOption) bool { return o.ID == x.SelectedOptionID }) {
				return fail(c.Invalid, "valid option selection required")
			}
			if ask.RequiredText && blank(x.Answer) {
				return fail(c.Invalid, "answer text required")
			}
			if !ask.AllowText && !blank(x.Answer) {
				return fail(c.Invalid, "answer text not allowed")
			}
		} else if blank(x.Answer) {
			return fail(c.Invalid, "answer required")
		}
		now := m.now
		ask.Status = c.AskStatusAnswered
		ask.SelectedOptionID = x.SelectedOptionID
		ask.Answer = x.Answer
		ask.AnsweredBy = m.member.Actor.ID
		ask.AnsweredAt = &now
		ask.UpdatedAt = now
		v = ask
		m.resultID = v.ID
		if err := m.PutAsk(v); err != nil {
			return err
		}
		return m.emit(c.AskUpdated, v)
	}, func(tx store.Tx, id string) error {
		var err error
		v, err = tx.GetAsk(ctx, x.ConversationID, id)
		return err
	})
	if err != nil {
		return c.Ask{}, err
	}
	return v, nil
}

func (s *Service) AckAsk(ctx context.Context, x c.AckAskCmd) (c.Ask, error) {
	var v c.Ask
	err := s.apply(ctx, x.Actor, x.ConversationID, x.OpID, x, func(m *mutation) error {
		if blank(x.AskID) {
			return fail(c.Invalid, "ask ID required")
		}
		ask, err := m.GetAsk(ctx, m.conv.ID, x.AskID)
		if err != nil {
			return err
		}
		hostID := x.Actor.HostID
		if hostID == "" {
			hostID = m.member.Actor.HostID
		}
		if hostID == "" {
			hostID = m.member.HostID
		}
		sameHost := ask.HostDeviceID != "" && hostID == ask.HostDeviceID
		if ask.SourceMemberID != m.member.Actor.ID && !sameHost && !m.admin() {
			return fail(c.Forbidden, "ask source or admin required")
		}
		if ask.Status != c.AskStatusAnswered {
			return fail(c.Conflict, "ask is not answered")
		}
		now := m.now
		ask.Status = c.AskStatusAcked
		ask.AckedAt = &now
		ask.UpdatedAt = now
		v = ask
		m.resultID = v.ID
		if err := m.PutAsk(v); err != nil {
			return err
		}
		return m.emit(c.AskUpdated, v)
	}, func(tx store.Tx, id string) error {
		var err error
		v, err = tx.GetAsk(ctx, x.ConversationID, id)
		return err
	})
	if err != nil {
		return c.Ask{}, err
	}
	return v, nil
}

func (s *Service) CancelAsk(ctx context.Context, x c.CancelAskCmd) (c.Ask, error) {
	var v c.Ask
	err := s.apply(ctx, x.Actor, x.ConversationID, x.OpID, x, func(m *mutation) error {
		if blank(x.AskID) {
			return fail(c.Invalid, "ask ID required")
		}
		ask, err := m.GetAsk(ctx, m.conv.ID, x.AskID)
		if err != nil {
			return err
		}
		if ask.SourceMemberID != m.member.Actor.ID && !m.admin() {
			return fail(c.Forbidden, "ask source or admin required")
		}
		if ask.Status != c.AskStatusPending {
			return fail(c.Conflict, "ask is not pending")
		}
		ask.Status = c.AskStatusCancelled
		ask.UpdatedAt = m.now
		v = ask
		m.resultID = v.ID
		if err := m.PutAsk(v); err != nil {
			return err
		}
		return m.emit(c.AskUpdated, v)
	}, func(tx store.Tx, id string) error {
		var err error
		v, err = tx.GetAsk(ctx, x.ConversationID, id)
		return err
	})
	if err != nil {
		return c.Ask{}, err
	}
	return v, nil
}
