// Package store defines the persistence boundary for SQLite and MySQL.
package store

import (
	"context"
	c "github.com/RichToyo/Gian-IM/pkg/contract"
)

// Reader returns NotFound for missing individual records. An empty root selects
// the main timeline; a nonempty root selects that root and its direct replies.
type Reader interface {
	GetConversation(ctx context.Context, id string) (c.Conversation, error)
	GetConversationByDMKey(ctx context.Context, companyID, dmKey string) (c.Conversation, error)
	ListConversations(ctx context.Context, company string) ([]c.Conversation, error)
	ListDiscoverableChannels(ctx context.Context, companyID, query string) ([]c.Conversation, error)
	GetMember(ctx context.Context, id, member string) (c.Member, error)
	ListMembers(ctx context.Context, id string) ([]c.Member, error)
	GetMessage(ctx context.Context, id, message string) (c.Message, error)
	ListMessages(ctx context.Context, id, root string) ([]c.Message, error)
	SearchMessages(ctx context.Context, companyID, convID string, visibleActorIDs []string, query string, limit int) ([]c.Message, error)
	ListPins(ctx context.Context, id string) ([]c.Pin, error)
	ListSaved(ctx context.Context, id, member string) ([]c.SavedItem, error)
	ListDrafts(ctx context.Context, id, member string) ([]c.Draft, error)
	ListThreadFollows(ctx context.Context, id, member string) ([]c.ThreadFollow, error)
	GetReadCursor(ctx context.Context, id, member string) (c.ReadCursor, error)
	GetThreadReadCursor(ctx context.Context, id, member, root string) (c.ThreadReadCursor, error)
	GetAsk(ctx context.Context, convID, askID string) (c.Ask, error)
	ListPendingAsks(ctx context.Context, companyID, convID string, visibleActorIDs []string) ([]c.Ask, error)
}

type EventLog interface {
	ListEvents(ctx context.Context, companyID string, afterSeq int64, limit int) ([]c.Event, error)
	LatestSeq(ctx context.Context, companyID string) (int64, error)
}

type Store interface {
	Reader
	EventLog
	// Update serializes conflicting operations and commits receipts, projections
	// and events together. The callback must only use the supplied transaction.
	Update(context.Context, func(Tx) error) error
}

type Receipt struct{ Digest, ResultID string }

type Tx interface {
	Reader
	Lookup(key string) (Receipt, bool, error)
	Record(key string, r Receipt) error
	// ReserveSeq must preserve commit order within each company's event stream.
	ReserveSeq() (int64, error)
	Append(c.Event) error
	InsertConversation(c.Conversation) error
	UpdateConversation(c.Conversation) error
	DeleteConversation(id string) error
	PutMember(convID string, m c.Member) error
	RemoveMember(convID, memberID string) error
	InsertMessage(c.Message) error
	UpdateMessage(c.Message) error
	SetPin(c.Pin, bool) error
	Advance(c.ThreadReadCursor) error // Empty root denotes the conversation cursor.
	ThreadRoots(convID string) ([]string, error)
	SetSaved(c.SavedItem, bool) error
	SaveDraft(c.Draft) error
	SetThreadFollow(c.ThreadFollow) error
	PutAsk(c.Ask) error
}
