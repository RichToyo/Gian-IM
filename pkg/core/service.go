// Package core owns IM command semantics. Authentication and read visibility
// are the caller's responsibility; never expose this trusted API directly.
package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/store"
)

type Clock interface{ Now() time.Time }
type IDGen interface{ NewID(time.Time) string }

type defaults struct{}

func (defaults) Now() time.Time { return time.Now() }

func (defaults) NewID(now time.Time) string {
	return fmt.Sprintf("%020d-%s", now.UnixNano(), rand.Text())
}

// API is the trusted domain surface used by both adapters.
type API interface {
	store.Reader
	store.EventLog
	CreateConversation(context.Context, c.CreateConversationCmd) (c.Conversation, error)
	GetOrCreateDM(context.Context, c.GetOrCreateDMCmd) (c.Conversation, error)
	JoinConversation(context.Context, c.JoinConversationCmd) error
	UpdateConversation(context.Context, c.UpdateConversationCmd) error
	DeleteConversation(context.Context, c.DeleteConversationCmd) error
	UpsertMember(context.Context, c.UpsertMemberCmd) error
	RemoveMember(context.Context, c.RemoveMemberCmd) error
	SendMessage(context.Context, c.SendMessageCmd) (c.Message, error)
	EditMessage(context.Context, c.EditMessageCmd) error
	DeleteMessage(context.Context, c.DeleteMessageCmd) error
	ToggleReaction(context.Context, c.ToggleReactionCmd) error
	SetPin(context.Context, c.SetPinCmd) error
	MarkRead(context.Context, c.MarkReadCmd) error
	MarkThreadRead(context.Context, c.MarkThreadReadCmd) error
	MarkAllThreadsRead(context.Context, c.MarkAllThreadsReadCmd) error
	SetThreadFollow(context.Context, c.SetThreadFollowCmd) error
	SetSaved(context.Context, c.SetSavedCmd) error
	SetSavedDone(context.Context, c.SetSavedDoneCmd) error
	SaveDraft(context.Context, c.SaveDraftCmd) error
	PublishAsk(context.Context, c.PublishAskCmd) (c.Ask, error)
	AnswerAsk(context.Context, c.AnswerAskCmd) (c.Ask, error)
	AckAsk(context.Context, c.AckAskCmd) (c.Ask, error)
	CancelAsk(context.Context, c.CancelAskCmd) (c.Ask, error)
}

var _ API = (*Service)(nil)

type Service struct {
	store.Reader
	store.EventLog
	db               store.Store
	clock            Clock
	ids              IDGen
	mu               sync.Mutex
	changed          chan struct{}
	onMessageCreated func(conv c.Conversation, msg c.Message)
}

// SetOnMessageCreated registers an optional callback invoked after a brand-new
// message is durably committed (never invoked on idempotent client_msg_id replays).
func (s *Service) SetOnMessageCreated(fn func(conv c.Conversation, msg c.Message)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onMessageCreated = fn
}

func (s *Service) notifyMessageCreated(conv c.Conversation, msg c.Message) {
	s.mu.Lock()
	fn := s.onMessageCreated
	s.mu.Unlock()
	if fn != nil {
		fn(conv, msg)
	}
}

// New uses UTC wall time and time-prefixed random IDs for nil dependencies.
func New(db store.Store, clock Clock, ids IDGen) *Service {
	if clock == nil {
		clock = defaults{}
	}
	if ids == nil {
		ids = defaults{}
	}
	return &Service{Reader: db, EventLog: db, db: db, clock: clock, ids: ids, changed: make(chan struct{})}
}

// Changed closes after a successful write. Capture before reading the
// event log so a concurrent commit cannot be missed.
func (s *Service) Changed() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed
}

func fail(code c.ErrorCode, msg string) error { return &c.Error{Code: code, Message: msg} }
func absent(err error) bool {
	var e *c.Error
	return errors.As(err, &e) && e.Code == c.NotFound
}

func blank(s string) bool { return strings.TrimSpace(s) == "" }
func valid(a c.Actor) bool {
	return !blank(a.ID) && (a.Kind == c.Human || a.Kind == c.Bot || a.Kind == c.System)
}

type mutation struct {
	store.Tx
	conv     c.Conversation
	member   c.Member
	now      time.Time
	resultID string
}

func (m *mutation) admin() bool { return m.member.Role == c.Admin || m.member.Role == c.Owner }

func (m *mutation) emit(kind c.EventType, value any) error {
	seq, err := m.ReserveSeq()
	if err != nil {
		return err
	}
	return m.appendEvent(seq, kind, value)
}

func (m *mutation) appendEvent(seq int64, kind c.EventType, value any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return m.Append(c.Event{Seq: seq, CompanyID: m.conv.CompanyID, ConversationID: m.conv.ID, Type: kind, Payload: payload, CreatedAt: m.now})
}

// apply checks membership and receipts inside the same transaction as the
// write. Only create and send have results; replay reads their current state.
func (s *Service) apply(ctx context.Context, actor c.Actor, id, key string, cmd any, run func(*mutation) error, replay func(store.Tx, string) error) error {
	if !valid(actor) || blank(key) || blank(id) {
		return fail(c.Invalid, "actor, scope and operation key required")
	}
	data, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	scope, _ := json.Marshal([]string{fmt.Sprintf("%T", cmd), id, string(actor.Kind), actor.ID, key})
	var companyScoped, selfJoin bool
	switch cmd.(type) {
	case c.CreateConversationCmd, c.GetOrCreateDMCmd:
		companyScoped = true
	case c.JoinConversationCmd:
		selfJoin = true
	}
	wrote := false
	err = s.db.Update(ctx, func(tx store.Tx) error {
		m := &mutation{Tx: tx, now: s.clock.Now().UTC()}
		previous, ok, err := tx.Lookup(string(scope))
		if err != nil {
			return err
		}
		if ok {
			if previous.Digest != digest {
				return fail(c.Conflict, "operation key reused with different command")
			}
			if replay == nil {
				return nil
			}
		}
		if !companyScoped {
			var err error
			m.conv, err = tx.GetConversation(ctx, id)
			if err != nil {
				return err
			}
			if !selfJoin {
				m.member, err = tx.GetMember(ctx, id, actor.ID)
				if absent(err) || err == nil && m.member.Actor.Kind != actor.Kind {
					return fail(c.Forbidden, "membership required")
				}
				if err != nil {
					return err
				}
			}
		}
		if ok {
			return replay(tx, previous.ResultID)
		}
		if err := run(m); err != nil {
			return err
		}
		wrote = true
		return tx.Record(string(scope), store.Receipt{Digest: digest, ResultID: m.resultID})
	})
	if err == nil && wrote {
		s.mu.Lock()
		close(s.changed)
		s.changed = make(chan struct{})
		s.mu.Unlock()
	}
	return err
}
