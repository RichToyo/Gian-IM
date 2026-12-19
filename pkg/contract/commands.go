package contract

import "time"

// Actor is the authenticated principal, never a client-supplied role.
// Retry the same command with the same key. A new toggle requires a new OpID.
type CreateConversationCmd struct {
	OpID         string           `json:"op_id"`
	Actor        Actor            `json:"actor"`
	CompanyID    string           `json:"company_id"`
	Kind         ConversationKind `json:"kind"`
	Name         string           `json:"name"`
	Topic        string           `json:"topic"`
	Discoverable bool             `json:"discoverable,omitempty"`
}

type GetOrCreateDMCmd struct {
	OpID         string    `json:"op_id"`
	Actor        Actor     `json:"actor"`
	CompanyID    string    `json:"company_id"`
	PeerMemberID string    `json:"peer_member_id"`
	PeerKind     ActorKind `json:"peer_kind,omitempty"`
	PeerHostID   string    `json:"peer_host_id,omitempty"`
}

type JoinConversationCmd struct {
	OpID           string `json:"op_id"`
	Actor          Actor  `json:"actor"`
	ConversationID string `json:"conversation_id"`
}

type UpdateConversationCmd struct {
	OpID           string `json:"op_id"`
	Actor          Actor  `json:"actor"`
	ConversationID string `json:"conversation_id"`
	Name           string `json:"name"`
	Topic          string `json:"topic"`
	Discoverable   bool   `json:"discoverable,omitempty"`
	Archived       bool   `json:"archived"`
}

type DeleteConversationCmd struct {
	OpID           string `json:"op_id"`
	Actor          Actor  `json:"actor"`
	ConversationID string `json:"conversation_id"`
}

type UpsertMemberCmd struct {
	OpID           string `json:"op_id"`
	Actor          Actor  `json:"actor"`
	ConversationID string `json:"conversation_id"`
	Member         Member `json:"member"`
}

type RemoveMemberCmd struct {
	OpID           string `json:"op_id"`
	Actor          Actor  `json:"actor"`
	ConversationID string `json:"conversation_id"`
	MemberID       string `json:"member_id"`
}

type SendMessageCmd struct {
	ClientMsgID    string          `json:"client_msg_id"`
	Actor          Actor           `json:"actor"`
	ConversationID string          `json:"conversation_id"`
	Body           string          `json:"body"`
	RootID         string          `json:"root_id,omitempty"`
	AlsoSend       bool            `json:"also_send"`
	Mentions       []Actor         `json:"mentions,omitempty"`
	Attachments    []AttachmentRef `json:"attachments,omitempty"`
}

type EditMessageCmd struct {
	OpID           string `json:"op_id"`
	Actor          Actor  `json:"actor"`
	ConversationID string `json:"conversation_id"`
	MessageID      string `json:"message_id"`
	Body           string `json:"body"`
}

type DeleteMessageCmd struct {
	OpID           string `json:"op_id"`
	Actor          Actor  `json:"actor"`
	ConversationID string `json:"conversation_id"`
	MessageID      string `json:"message_id"`
}

type ToggleReactionCmd struct {
	OpID           string `json:"op_id"`
	Actor          Actor  `json:"actor"`
	ConversationID string `json:"conversation_id"`
	MessageID      string `json:"message_id"`
	Emoji          string `json:"emoji"`
}

type SetPinCmd struct {
	OpID           string `json:"op_id"`
	Actor          Actor  `json:"actor"`
	ConversationID string `json:"conversation_id"`
	MessageID      string `json:"message_id"`
	Pinned         bool   `json:"pinned"`
}

type MarkReadCmd struct {
	OpID           string `json:"op_id"`
	Actor          Actor  `json:"actor"`
	ConversationID string `json:"conversation_id"`
	Seq            int64  `json:"seq"`
}

type MarkThreadReadCmd struct {
	OpID           string `json:"op_id"`
	Actor          Actor  `json:"actor"`
	ConversationID string `json:"conversation_id"`
	RootID         string `json:"root_id,omitempty"`
	Seq            int64  `json:"seq"`
}

type MarkAllThreadsReadCmd struct {
	OpID           string `json:"op_id"`
	Actor          Actor  `json:"actor"`
	ConversationID string `json:"conversation_id"`
	Seq            int64  `json:"seq"`
}

type SetThreadFollowCmd struct {
	OpID           string `json:"op_id"`
	Actor          Actor  `json:"actor"`
	ConversationID string `json:"conversation_id"`
	RootID         string `json:"root_id,omitempty"`
	Following      bool   `json:"following"`
}

type SetSavedCmd struct {
	OpID           string `json:"op_id"`
	Actor          Actor  `json:"actor"`
	ConversationID string `json:"conversation_id"`
	MessageID      string `json:"message_id"`
	Saved          bool   `json:"saved"`
}

type SetSavedDoneCmd struct {
	OpID           string `json:"op_id"`
	Actor          Actor  `json:"actor"`
	ConversationID string `json:"conversation_id"`
	MessageID      string `json:"message_id"`
	Done           bool   `json:"done"`
}

type SaveDraftCmd struct {
	OpID           string `json:"op_id"`
	Actor          Actor  `json:"actor"`
	ConversationID string `json:"conversation_id"`
	RootID         string `json:"root_id,omitempty"`
	Body           string `json:"body"`
}

type PublishAskCmd struct {
	OpID           string      `json:"op_id"`
	Actor          Actor       `json:"actor"`
	ConversationID string      `json:"conversation_id"`
	AskID          string      `json:"ask_id,omitempty"`
	MessageID      string      `json:"message_id,omitempty"`
	RecipientID    string      `json:"recipient_id"`
	Prompt         string      `json:"prompt"`
	Description    string      `json:"description,omitempty"`
	Options        []AskOption `json:"options,omitempty"`
	AllowText      bool        `json:"allow_text,omitempty"`
	RequiredText   bool        `json:"required_text,omitempty"`
	ExpiresAt      *time.Time  `json:"expires_at,omitempty"`
}

type AnswerAskCmd struct {
	OpID             string `json:"op_id"`
	Actor            Actor  `json:"actor"`
	ConversationID   string `json:"conversation_id"`
	AskID            string `json:"ask_id"`
	SelectedOptionID string `json:"selected_option_id,omitempty"`
	Answer           string `json:"answer,omitempty"`
}

type AckAskCmd struct {
	OpID           string `json:"op_id"`
	Actor          Actor  `json:"actor"`
	ConversationID string `json:"conversation_id"`
	AskID          string `json:"ask_id"`
}

type CancelAskCmd struct {
	OpID           string `json:"op_id"`
	Actor          Actor  `json:"actor"`
	ConversationID string `json:"conversation_id"`
	AskID          string `json:"ask_id"`
}
