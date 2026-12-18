package sdk

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
)

var ErrAlreadyPending = errors.New("identical send already pending")

func (r *Remote) invalidate(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.members, id)
	r.version[id]++
}

func (r *Remote) observe(e c.Event) {
	switch e.Type {
	case c.ConversationDeleted, c.ConversationUpdated, c.MemberUpdated, c.MemberRemoved:
		r.invalidate(e.ConversationID)
	}
}

// Only a complete snapshot may grant fallback. An intervening change
// notification fences out older HTTP responses still in flight.
func (r *Remote) ListMembers(ctx context.Context, id string) ([]c.Member, error) {
	r.mu.Lock()
	r.version[id]++
	version := r.version[id]
	r.mu.Unlock()
	q := url.Values{"conversation_id": {id}}
	list, err := read[[]c.Member](ctx, r, "members", q)
	if err != nil {
		if !retryable(err) {
			r.invalidate(id)
		}
		return nil, err
	}
	if r.cfg.Queue == nil {
		return list, nil
	}
	conv, err := r.GetConversation(ctx, id)
	r.mu.Lock()
	if r.version[id] == version {
		if err != nil || conv.Archived {
			delete(r.members, id)
		} else {
			r.members[id] = slices.Clone(list)
		}
	}
	r.mu.Unlock()
	return list, nil
}

func (r *Remote) CanSendOffline(ctx context.Context, id string) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cfg.Queue != nil && c.IsLocalFallbackEligible(r.members[id], r.cfg.LocalHostID), nil
}

func (r *Remote) send(ctx context.Context, cmd c.SendMessageCmd) (c.Message, error) {
	var v c.Message
	err := r.call(ctx, "messages/send", cmd, &v)
	if err == nil && (v.ID == "" || v.ClientMsgID != cmd.ClientMsgID || v.ConversationID != cmd.ConversationID) {
		err = network(ctx)
	}
	var failure *c.Error
	if errors.As(err, &failure) && (failure.Code == c.Forbidden || failure.Code == c.NotFound || failure.Code == c.Unauthenticated) {
		r.invalidate(cmd.ConversationID)
	}
	return v, err
}

func (r *Remote) SendMessage(ctx context.Context, cmd c.SendMessageCmd) (c.Message, error) {
	if r.cfg.Queue == nil {
		m, err := r.send(ctx, cmd)
		if retryable(err) {
			return c.Message{}, offline()
		}
		return m, err
	}
	if strings.TrimSpace(cmd.ClientMsgID) == "" {
		return c.Message{}, &c.Error{Code: c.Invalid, Message: "client message ID required"}
	}
	// Serialize direct sends with replay so reconnect cannot overtake the head.
	var callbacks []func()
	defer func() {
		for _, notify := range callbacks {
			notify()
		}
	}()
	r.sends.Lock()
	defer r.sends.Unlock()
	err := r.flush(ctx, &callbacks)
	if err == nil {
		var m c.Message
		m, err = r.send(ctx, cmd)
		if err == nil {
			return m, nil
		}
	}
	if !retryable(err) || ctx.Err() != nil {
		return c.Message{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	members := r.members[cmd.ConversationID]
	if !c.IsLocalFallbackEligible(members, r.cfg.LocalHostID) || !slices.ContainsFunc(members, func(m c.Member) bool { return m.Actor.ID == cmd.Actor.ID && m.Actor.Kind == cmd.Actor.Kind }) {
		return c.Message{}, offline()
	}
	pending := c.Message{
		Pending: true, ClientMsgID: cmd.ClientMsgID, ConversationID: cmd.ConversationID,
		Sender: cmd.Actor, Body: cmd.Body, RootID: cmd.RootID, AlsoSend: cmd.AlsoSend,
		Mentions: cmd.Mentions, Attachments: cmd.Attachments,
	}
	err = r.cfg.Queue.Enqueue(ctx, cmd)
	if errors.Is(err, ErrAlreadyPending) {
		return pending, nil
	}
	if err != nil {
		return c.Message{}, err
	}
	if r.cfg.OnPending != nil {
		callbacks = append(callbacks, func() { r.cfg.OnPending(pending) })
	}
	return pending, nil
}

// FlushOfflineQueue stops at a retryable head. Call again on reconnect
// or after backoff. Notifications run after the queue lock is released.
func (r *Remote) FlushOfflineQueue(ctx context.Context) error {
	var callbacks []func()
	r.sends.Lock()
	err := r.flush(ctx, &callbacks)
	r.sends.Unlock()
	for _, notify := range callbacks {
		notify()
	}
	return err
}

func (r *Remote) flush(ctx context.Context, callbacks *[]func()) error {
	q := r.cfg.Queue
	if q == nil {
		return nil
	}
	for {
		cmd, ok, err := q.Head(ctx)
		if err != nil || !ok {
			return err
		}
		message, err := r.send(ctx, cmd)
		var terminal *c.Error
		if err != nil {
			// Only a definitive server rejection can retire a pending send.
			var rejection *rejected
			if !errors.As(err, &rejection) {
				return err
			}
			terminal = rejection.reason
		}
		if err := q.Complete(ctx, cmd.ClientMsgID, terminal); err != nil {
			return err
		}
		if terminal != nil {
			if r.cfg.OnFailed != nil {
				*callbacks = append(*callbacks, func() { r.cfg.OnFailed(cmd, terminal) })
			}
		} else if r.cfg.OnDelivered != nil {
			*callbacks = append(*callbacks, func() { r.cfg.OnDelivered(message) })
		}
	}
}
