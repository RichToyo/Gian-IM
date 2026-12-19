package core

import (
	"context"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/store"
)

func (s *Service) CreateConversation(ctx context.Context, x c.CreateConversationCmd) (c.Conversation, error) {
	var v c.Conversation
	err := s.apply(ctx, x.Actor, x.CompanyID, x.OpID, x, func(m *mutation) error {
		if x.Kind != c.DM && x.Kind != c.Channel {
			return fail(c.Invalid, "unknown conversation kind")
		}
		if x.Kind == c.DM && x.Discoverable {
			return fail(c.Invalid, "DM cannot be discoverable")
		}
		v = c.Conversation{
			ID: s.ids.NewID(m.now), CompanyID: x.CompanyID, Kind: x.Kind,
			Name: x.Name, Topic: x.Topic, Discoverable: x.Discoverable,
			CreatedAt: m.now, UpdatedAt: m.now,
		}
		m.conv = v
		m.resultID = v.ID
		if err := m.InsertConversation(v); err != nil {
			return err
		}
		owner := c.Member{Actor: x.Actor, Role: c.Owner, HostID: x.Actor.HostID}
		if err := m.PutMember(v.ID, owner); err != nil {
			return err
		}
		if err := m.emit(c.ConversationCreated, v); err != nil {
			return err
		}
		return m.emit(c.MemberUpdated, owner)
	}, func(tx store.Tx, id string) error {
		var err error
		v, err = tx.GetConversation(ctx, id)
		return err
	})
	if err != nil {
		return c.Conversation{}, err
	}
	return v, nil
}

func (s *Service) GetOrCreateDM(ctx context.Context, x c.GetOrCreateDMCmd) (c.Conversation, error) {
	var v c.Conversation
	err := s.apply(ctx, x.Actor, x.CompanyID, x.OpID, x, func(m *mutation) error {
		if blank(x.PeerMemberID) {
			return fail(c.Invalid, "peer member ID required")
		}
		if x.PeerMemberID == x.Actor.ID {
			return fail(c.Invalid, "cannot create DM with self")
		}
		dmKey := c.DMKey(x.Actor.ID, x.PeerMemberID)
		existing, err := m.GetConversationByDMKey(ctx, x.CompanyID, dmKey)
		if err == nil {
			v = existing
			m.conv = existing
			m.resultID = existing.ID
			return nil
		}
		if !absent(err) {
			return err
		}
		peerKind := x.PeerKind
		if peerKind == "" {
			if !blank(x.PeerHostID) {
				peerKind = c.Bot
			} else {
				peerKind = c.Human
			}
		}
		if peerKind != c.Human && peerKind != c.Bot {
			return fail(c.Invalid, "invalid peer actor kind")
		}
		peerActor := c.Actor{Kind: peerKind, ID: x.PeerMemberID, HostID: x.PeerHostID}
		actorRole, peerRole := c.Owner, c.Participant
		if x.Actor.Kind == c.Bot && peerKind == c.Human {
			actorRole, peerRole = c.Participant, c.Owner
		}
		v = c.Conversation{
			ID: s.ids.NewID(m.now), CompanyID: x.CompanyID, Kind: c.DM,
			DMKey: dmKey, CreatedAt: m.now, UpdatedAt: m.now,
		}
		m.conv = v
		m.resultID = v.ID
		if err := m.InsertConversation(v); err != nil {
			return err
		}
		actorMember := c.Member{Actor: x.Actor, Role: actorRole, HostID: x.Actor.HostID}
		peerMember := c.Member{Actor: peerActor, Role: peerRole, HostID: peerActor.HostID}
		if err := m.PutMember(v.ID, actorMember); err != nil {
			return err
		}
		if err := m.PutMember(v.ID, peerMember); err != nil {
			return err
		}
		if err := m.emit(c.ConversationCreated, v); err != nil {
			return err
		}
		if err := m.emit(c.MemberUpdated, actorMember); err != nil {
			return err
		}
		return m.emit(c.MemberUpdated, peerMember)
	}, func(tx store.Tx, id string) error {
		var err error
		v, err = tx.GetConversation(ctx, id)
		return err
	})
	if err != nil {
		return c.Conversation{}, err
	}
	return v, nil
}

func (s *Service) JoinConversation(ctx context.Context, x c.JoinConversationCmd) error {
	return s.apply(ctx, x.Actor, x.ConversationID, x.OpID, x, func(m *mutation) error {
		if m.conv.Kind != c.Channel || !m.conv.Discoverable {
			return fail(c.Forbidden, "channel is not discoverable")
		}
		if m.conv.Archived {
			return fail(c.Conflict, "conversation archived")
		}
		old, err := m.GetMember(ctx, m.conv.ID, x.Actor.ID)
		if err == nil {
			if old.Actor.Kind != x.Actor.Kind {
				return fail(c.Conflict, "actor kind cannot change")
			}
			return nil
		}
		if !absent(err) {
			return err
		}
		member := c.Member{Actor: x.Actor, Role: c.Participant, HostID: x.Actor.HostID}
		if err := m.PutMember(m.conv.ID, member); err != nil {
			return err
		}
		return m.emit(c.MemberUpdated, member)
	}, nil)
}

func (s *Service) UpdateConversation(ctx context.Context, x c.UpdateConversationCmd) error {
	return s.apply(ctx, x.Actor, x.ConversationID, x.OpID, x, func(m *mutation) error {
		if !m.admin() {
			return fail(c.Forbidden, "admin required")
		}
		if m.conv.Kind == c.DM && x.Discoverable {
			return fail(c.Invalid, "DM cannot be discoverable")
		}
		m.conv.Name, m.conv.Topic, m.conv.Discoverable, m.conv.Archived, m.conv.UpdatedAt = x.Name, x.Topic, x.Discoverable, x.Archived, m.now
		if err := m.UpdateConversation(m.conv); err != nil {
			return err
		}
		return m.emit(c.ConversationUpdated, m.conv)
	}, nil)
}

func (s *Service) DeleteConversation(ctx context.Context, x c.DeleteConversationCmd) error {
	return s.apply(ctx, x.Actor, x.ConversationID, x.OpID, x, func(m *mutation) error {
		if m.member.Role != c.Owner {
			return fail(c.Forbidden, "owner required")
		}
		members, err := m.ListMembers(ctx, m.conv.ID)
		if err != nil {
			return err
		}
		var audience []c.Actor
		for _, member := range members {
			audience = append(audience, member.Actor)
		}
		if err := m.DeleteConversation(m.conv.ID); err != nil {
			return err
		}
		return m.emit(c.ConversationDeleted, struct {
			c.Conversation
			Audience []c.Actor `json:"audience"`
		}{m.conv, audience})
	}, nil)
}

func (s *Service) UpsertMember(ctx context.Context, x c.UpsertMemberCmd) error {
	return s.apply(ctx, x.Actor, x.ConversationID, x.OpID, x, func(m *mutation) error {
		if !m.admin() {
			return fail(c.Forbidden, "admin required")
		}
		v := x.Member
		if v.Role == "" {
			v.Role = c.Participant
		}
		if !valid(v.Actor) || (v.Role != c.Participant && v.Role != c.Admin && v.Role != c.Owner) {
			return fail(c.Invalid, "invalid member")
		}
		if v.HostID != "" && v.Actor.HostID != "" && v.HostID != v.Actor.HostID {
			return fail(c.Invalid, "inconsistent host")
		}
		old, err := m.GetMember(ctx, m.conv.ID, v.Actor.ID)
		if err != nil && !absent(err) {
			return err
		}
		if err == nil && old.Actor.Kind != v.Actor.Kind {
			return fail(c.Conflict, "actor kind cannot change")
		}
		if (old.Role == c.Owner || v.Role == c.Owner) && (old.Role != v.Role || m.member.Role != c.Owner) {
			return fail(c.Forbidden, "owner is fixed")
		}
		if absent(err) && m.conv.Kind == c.DM {
			members, err := m.ListMembers(ctx, m.conv.ID)
			if err != nil {
				return err
			}
			if len(members) >= 2 {
				return fail(c.Conflict, "DM already has a peer")
			}
		}
		if err := m.PutMember(m.conv.ID, v); err != nil {
			return err
		}
		return m.emit(c.MemberUpdated, v)
	}, nil)
}

func (s *Service) RemoveMember(ctx context.Context, x c.RemoveMemberCmd) error {
	return s.apply(ctx, x.Actor, x.ConversationID, x.OpID, x, func(m *mutation) error {
		if !m.admin() {
			return fail(c.Forbidden, "admin required")
		}
		old, err := m.GetMember(ctx, m.conv.ID, x.MemberID)
		if err != nil {
			return err
		}
		if old.Role == c.Owner {
			return fail(c.Forbidden, "cannot remove owner")
		}
		if err := m.RemoveMember(m.conv.ID, x.MemberID); err != nil {
			return err
		}
		return m.emit(c.MemberRemoved, old)
	}, nil)
}
