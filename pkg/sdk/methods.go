package sdk

import (
	"context"
	"net/url"
	"strconv"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
)

func read[T any](ctx context.Context, r *Remote, path string, q url.Values) (T, error) {
	var v T
	err := r.call(ctx, path+"?"+q.Encode(), nil, &v)
	return v, err
}

func (r *Remote) ListConversations(ctx context.Context, company string) ([]c.Conversation, error) {
	list, err := read[[]c.Conversation](ctx, r, "conversations", url.Values{"company_id": {company}})
	for _, v := range list {
		if v.Archived {
			r.invalidate(v.ID)
		}
	}
	return list, err
}

func (r *Remote) LatestSeq(ctx context.Context, company string) (int64, error) {
	return read[int64](ctx, r, "events/latest", url.Values{"company_id": {company}})
}

func (r *Remote) ListEvents(ctx context.Context, company string, after int64, limit int) ([]c.Event, error) {
	list, err := read[[]c.Event](ctx, r, "events", url.Values{"company_id": {company}, "after_seq": {strconv.FormatInt(after, 10)}, "limit": {strconv.Itoa(limit)}})
	for _, e := range list {
		r.observe(e)
	}
	return list, err
}

func (r *Remote) GetConversation(ctx context.Context, id string) (c.Conversation, error) {
	v, err := read[c.Conversation](ctx, r, "conversation", url.Values{"conversation_id": {id}})
	if v.Archived || err != nil && !retryable(err) {
		r.invalidate(id)
	}
	return v, err
}

func (r *Remote) GetMember(ctx context.Context, id, member string) (c.Member, error) {
	return read[c.Member](ctx, r, "member", url.Values{"conversation_id": {id}, "member_id": {member}})
}

func (r *Remote) ListMessages(ctx context.Context, id, root string) ([]c.Message, error) {
	return read[[]c.Message](ctx, r, "messages", url.Values{"conversation_id": {id}, "root_id": {root}})
}

func (r *Remote) GetMessage(ctx context.Context, id, message string) (c.Message, error) {
	return read[c.Message](ctx, r, "message", url.Values{"conversation_id": {id}, "message_id": {message}})
}

func (r *Remote) ListPins(ctx context.Context, id string) ([]c.Pin, error) {
	return read[[]c.Pin](ctx, r, "pins", url.Values{"conversation_id": {id}})
}

func (r *Remote) ListSaved(ctx context.Context, id, member string) ([]c.SavedItem, error) {
	return read[[]c.SavedItem](ctx, r, "later", url.Values{"conversation_id": {id}, "member_id": {member}})
}

func (r *Remote) ListDrafts(ctx context.Context, id, member string) ([]c.Draft, error) {
	return read[[]c.Draft](ctx, r, "drafts", url.Values{"conversation_id": {id}, "member_id": {member}})
}

func (r *Remote) ListThreadFollows(ctx context.Context, id, member string) ([]c.ThreadFollow, error) {
	return read[[]c.ThreadFollow](ctx, r, "threads/follows", url.Values{"conversation_id": {id}, "member_id": {member}})
}

func (r *Remote) GetReadCursor(ctx context.Context, id, member string) (c.ReadCursor, error) {
	return read[c.ReadCursor](ctx, r, "read", url.Values{"conversation_id": {id}, "member_id": {member}})
}

func (r *Remote) GetThreadReadCursor(ctx context.Context, id, member, root string) (c.ThreadReadCursor, error) {
	return read[c.ThreadReadCursor](ctx, r, "threads/read", url.Values{"conversation_id": {id}, "member_id": {member}, "root_id": {root}})
}

func (r *Remote) CreateConversation(ctx context.Context, cmd c.CreateConversationCmd) (c.Conversation, error) {
	var v c.Conversation
	err := r.mutate(ctx, "conversations/create", cmd, &v)
	return v, err
}

func (r *Remote) changeMembership(ctx context.Context, path, id string, cmd any) error {
	r.invalidate(id)
	err := r.mutate(ctx, path, cmd, nil)
	r.invalidate(id)
	if err == nil && r.cfg.Queue != nil && path != "conversations/delete" {
		_, _ = r.ListMembers(ctx, id)
	}
	return err
}

func (r *Remote) UpdateConversation(ctx context.Context, cmd c.UpdateConversationCmd) error {
	return r.changeMembership(ctx, "conversations/update", cmd.ConversationID, cmd)
}

func (r *Remote) DeleteConversation(ctx context.Context, cmd c.DeleteConversationCmd) error {
	return r.changeMembership(ctx, "conversations/delete", cmd.ConversationID, cmd)
}

func (r *Remote) UpsertMember(ctx context.Context, cmd c.UpsertMemberCmd) error {
	return r.changeMembership(ctx, "members/upsert", cmd.ConversationID, cmd)
}

func (r *Remote) RemoveMember(ctx context.Context, cmd c.RemoveMemberCmd) error {
	return r.changeMembership(ctx, "members/remove", cmd.ConversationID, cmd)
}

func (r *Remote) EditMessage(ctx context.Context, cmd c.EditMessageCmd) error {
	return r.mutate(ctx, "messages/edit", cmd, nil)
}

func (r *Remote) DeleteMessage(ctx context.Context, cmd c.DeleteMessageCmd) error {
	return r.mutate(ctx, "messages/delete", cmd, nil)
}

func (r *Remote) ToggleReaction(ctx context.Context, cmd c.ToggleReactionCmd) error {
	return r.mutate(ctx, "reactions/toggle", cmd, nil)
}

func (r *Remote) SetPin(ctx context.Context, cmd c.SetPinCmd) error {
	return r.mutate(ctx, "pins/set", cmd, nil)
}

func (r *Remote) MarkRead(ctx context.Context, cmd c.MarkReadCmd) error {
	return r.mutate(ctx, "read", cmd, nil)
}

func (r *Remote) MarkThreadRead(ctx context.Context, cmd c.MarkThreadReadCmd) error {
	return r.mutate(ctx, "threads/read", cmd, nil)
}

func (r *Remote) MarkAllThreadsRead(ctx context.Context, cmd c.MarkAllThreadsReadCmd) error {
	return r.mutate(ctx, "threads/read-all", cmd, nil)
}

func (r *Remote) SetThreadFollow(ctx context.Context, cmd c.SetThreadFollowCmd) error {
	return r.mutate(ctx, "threads/follow", cmd, nil)
}

func (r *Remote) SetSaved(ctx context.Context, cmd c.SetSavedCmd) error {
	return r.mutate(ctx, "later/set", cmd, nil)
}

func (r *Remote) SaveDraft(ctx context.Context, cmd c.SaveDraftCmd) error {
	return r.mutate(ctx, "drafts/save", cmd, nil)
}
