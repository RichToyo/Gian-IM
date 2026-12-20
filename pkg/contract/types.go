// Package contract defines the transport-independent IM model.
package contract

import (
	"encoding/json"
	"time"
)

const HeaderAsBotID = "X-Gian-As-Bot-Id"

// DMKey returns the canonical sorted pair key for a 1:1 DM.
func DMKey(a, b string) string {
	if a > b {
		a, b = b, a
	}
	return a + ":" + b
}

type ActorKind string

const (
	Human  ActorKind = "human"
	Bot    ActorKind = "bot"
	System ActorKind = "system"
)

type ConversationKind string

const (
	DM      ConversationKind = "dm"
	Channel ConversationKind = "channel"
)

type Role string

const (
	Owner       Role = "owner"
	Admin       Role = "admin"
	Participant Role = "member"
)

type Actor struct {
	Kind   ActorKind `json:"kind"`
	ID     string    `json:"id"`
	HostID string    `json:"host_id,omitempty"`
}

type Conversation struct {
	ID           string           `json:"id"`
	CompanyID    string           `json:"company_id"`
	Kind         ConversationKind `json:"kind"`
	Name         string           `json:"name"`
	Topic        string           `json:"topic"`
	DMKey        string           `json:"dm_key,omitempty"`
	Discoverable bool             `json:"discoverable"`
	Archived     bool             `json:"archived"`
	CreatedAt    time.Time        `json:"created_at"`
	UpdatedAt    time.Time        `json:"updated_at"`
}

type Member struct {
	Actor  Actor  `json:"actor"`
	Role   Role   `json:"role"`
	HostID string `json:"host_id,omitempty"`
	Online bool   `json:"online"`
}

type Message struct {
	ID             string          `json:"id"`
	ClientMsgID    string          `json:"client_msg_id"`
	ConversationID string          `json:"conversation_id"`
	Sender         Actor           `json:"sender"`
	Body           string          `json:"body"`
	RootID         string          `json:"root_id,omitempty"`
	AlsoSend       bool            `json:"also_send"`
	Mentions       []Actor         `json:"mentions,omitempty"`
	Attachments    []AttachmentRef `json:"attachments,omitempty"`
	EditedAt       *time.Time      `json:"edited_at,omitempty"`
	DeletedAt      *time.Time      `json:"deleted_at,omitempty"`
	Seq            int64           `json:"seq"`
	CreatedAt      time.Time       `json:"created_at"`
	ReplyCount     int             `json:"reply_count,omitempty"`
	LastReplyAt    *time.Time      `json:"last_reply_at,omitempty"`
	Reactions      []Reaction      `json:"reactions,omitempty"`
	Pending        bool            `json:"pending,omitempty"`
}

type AttachmentRef struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
}

type Reaction struct {
	Emoji     string   `json:"emoji"`
	MemberIDs []string `json:"member_ids"`
	Count     int      `json:"count"`
}

type Pin struct {
	ConversationID string    `json:"conversation_id"`
	MessageID      string    `json:"message_id"`
	MemberID       string    `json:"member_id"`
	CreatedAt      time.Time `json:"created_at"`
}

type ReadCursor struct {
	ConversationID string `json:"conversation_id"`
	MemberID       string `json:"member_id"`
	Seq            int64  `json:"seq"`
}

type ThreadReadCursor struct {
	ConversationID string `json:"conversation_id"`
	MemberID       string `json:"member_id"`
	RootID         string `json:"root_id,omitempty"`
	Seq            int64  `json:"seq"`
}

type SavedItem struct {
	ConversationID string    `json:"conversation_id"`
	MessageID      string    `json:"message_id"`
	MemberID       string    `json:"member_id"`
	Done           bool      `json:"done"`
	CreatedAt      time.Time `json:"created_at"`
}

type Draft struct {
	ConversationID string    `json:"conversation_id"`
	MemberID       string    `json:"member_id"`
	RootID         string    `json:"root_id,omitempty"`
	Body           string    `json:"body"`
	UpdatedAt      time.Time `json:"updated_at"`
}

type ThreadFollow struct {
	ConversationID string `json:"conversation_id"`
	MemberID       string `json:"member_id"`
	RootID         string `json:"root_id,omitempty"`
	Following      bool   `json:"following"`
}

const (
	AskStatusPending   = "pending"
	AskStatusAnswered  = "answered"
	AskStatusAcked     = "acked"
	AskStatusCancelled = "cancelled"
	AskStatusExpired   = "expired"
)

type AskOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Style string `json:"style,omitempty"`
}

type Ask struct {
	ID               string      `json:"id"`
	ConversationID   string      `json:"conversation_id"`
	MessageID        string      `json:"message_id,omitempty"`
	SourceMemberID   string      `json:"source_member_id,omitempty"`
	HostDeviceID     string      `json:"host_device_id,omitempty"`
	RecipientID      string      `json:"recipient_id"`
	Status           string      `json:"status"`
	Prompt           string      `json:"prompt"`
	Description      string      `json:"description,omitempty"`
	Options          []AskOption `json:"options,omitempty"`
	AllowText        bool        `json:"allow_text,omitempty"`
	RequiredText     bool        `json:"required_text,omitempty"`
	SelectedOptionID string      `json:"selected_option_id,omitempty"`
	Answer           string      `json:"answer,omitempty"`
	AnsweredBy       string      `json:"answered_by,omitempty"`
	AnsweredAt       *time.Time  `json:"answered_at,omitempty"`
	AckedAt          *time.Time  `json:"acked_at,omitempty"`
	ExpiresAt        *time.Time  `json:"expires_at,omitempty"`
	CreatedAt        time.Time   `json:"created_at"`
	UpdatedAt        time.Time   `json:"updated_at,omitempty"`
}

type Event struct {
	Seq            int64           `json:"seq"`
	CompanyID      string          `json:"company_id"`
	ConversationID string          `json:"conversation_id"`
	Type           EventType       `json:"type"`
	Payload        json.RawMessage `json:"payload"`
	CreatedAt      time.Time       `json:"created_at"`
}

type EventType string

const (
	MessageCreated      EventType = "message.created"
	MessageUpdated      EventType = "message.updated"
	MessageDeleted      EventType = "message.deleted"
	ReactionUpdated     EventType = "reaction.updated"
	PinUpdated          EventType = "pin.updated"
	ReadUpdated         EventType = "read.updated"
	ThreadReadUpdated   EventType = "thread.read.updated"
	ConversationCreated EventType = "conversation.created"
	ConversationUpdated EventType = "conversation.updated"
	ConversationDeleted EventType = "conversation.deleted"
	MemberUpdated       EventType = "member.updated"
	MemberRemoved       EventType = "member.removed"
	AskUpdated          EventType = "ask.updated"
	WorkingUpdated      EventType = "working.updated"
)

const (
	WorkingPhaseWorking  = "working"
	WorkingPhaseThinking = "thinking"
	WorkingPhaseIdle     = "idle"
)
