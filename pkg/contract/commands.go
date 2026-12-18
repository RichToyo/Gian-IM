package contract

// Actor is the authenticated principal, never a client-supplied role.
// Retry the same command with the same key. A new toggle requires a new OpID.
type CreateConversationCmd struct {
	OpID      string           `json:"op_id"`
	Actor     Actor            `json:"actor"`
	CompanyID string           `json:"company_id"`
	Kind      ConversationKind `json:"kind"`
	Name      string           `json:"name"`
	Topic     string           `json:"topic"`
}

type UpdateConversationCmd struct {
	OpID           string `json:"op_id"`
	Actor          Actor  `json:"actor"`
	ConversationID string `json:"conversation_id"`
	Name           string `json:"name"`
	Topic          string `json:"topic"`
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

type SaveDraftCmd struct {
	OpID           string `json:"op_id"`
	Actor          Actor  `json:"actor"`
	ConversationID string `json:"conversation_id"`
	RootID         string `json:"root_id,omitempty"`
	Body           string `json:"body"`
}
