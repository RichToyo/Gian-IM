package webapi

import "encoding/json"

type Capability string

const (
	CapabilityReactions   Capability = "reactions"
	CapabilityAttachments Capability = "attachments"
	CapabilityUnread      Capability = "unread"
	CapabilityAlsoSend    Capability = "also_send"
	CapabilityAsks        Capability = "asks"
	CapabilityHome        Capability = "home"
	CapabilityThreads     Capability = "threads"
	CapabilitySearch      Capability = "search"
	CapabilityEdit        Capability = "edit"
	CapabilityReceipts    Capability = "receipts"
)

type ErrorCode string

const (
	ErrorInvalidCredentials ErrorCode = "INVALID_CREDENTIALS"
	ErrorSessionExpired     ErrorCode = "SESSION_EXPIRED"
	ErrorSessionRevoked     ErrorCode = "SESSION_REVOKED"
	ErrorInviteInvalid      ErrorCode = "INVITE_INVALID"
	ErrorAlreadyInitialized ErrorCode = "ALREADY_INITIALIZED"
	ErrorAlreadyAnswered    ErrorCode = "ALREADY_ANSWERED"
	ErrorRateLimited        ErrorCode = "RATE_LIMITED"
	ErrorForbidden          ErrorCode = "FORBIDDEN"
	ErrorTOTPRebindRequired ErrorCode = "TOTP_REBIND_REQUIRED"
	ErrorValidation         ErrorCode = "VALIDATION_ERROR"
	ErrorNotFound           ErrorCode = "NOT_FOUND"
	ErrorConflict           ErrorCode = "CONFLICT"
	ErrorHandleTaken        ErrorCode = "HANDLE_TAKEN"
)

type ErrorEnvelope struct {
	Error APIError `json:"error"`
}

type APIError struct {
	Code    ErrorCode       `json:"code"`
	Message string          `json:"message"`
	Details json.RawMessage `json:"details,omitempty"`
}

type Company struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	LogoURL *string `json:"logo_url"`
}

type Member struct {
	ID           string          `json:"id"`
	Kind         string          `json:"kind"`
	Handle       string          `json:"handle"`
	DisplayName  string          `json:"display_name"`
	AvatarURL    *string         `json:"avatar_url"`
	Role         *string         `json:"role,omitempty"`
	Status       string          `json:"status"`
	Presence     string          `json:"presence,omitempty"`
	Online       bool            `json:"online"`
	HostDeviceID *string         `json:"host_device_id,omitempty"`
	HostLabel    *string         `json:"host_label,omitempty"`
	LastActiveAt *string         `json:"last_active_at,omitempty"`
	Metadata     json.RawMessage `json:"metadata,omitempty"`
}

type AuthConfigResponse struct {
	Mode              string   `json:"mode"`
	Company           *Company `json:"company"`
	BootstrapRequired bool     `json:"bootstrap_required"`
	AllowRegistration bool     `json:"allow_registration"`
	MemberLogin       bool     `json:"member_login"`
}

type BootstrapVerifyTokenRequest struct {
	Token string `json:"token"`
}

type SetupResponse struct {
	SetupID   string `json:"setup_id"`
	ExpiresAt string `json:"expires_at"`
}

type BootstrapRequest struct {
	SetupID     string  `json:"setup_id"`
	CompanyName string  `json:"company_name"`
	DisplayName string  `json:"display_name"`
	Handle      string  `json:"handle"`
	Email       *string `json:"email"`
	Password    string  `json:"password"`
}

type RegisterVerifyRequest struct {
	Invite string `json:"invite"`
}

type RegisterRequest struct {
	SetupID     string  `json:"setup_id"`
	DisplayName string  `json:"display_name"`
	Handle      string  `json:"handle"`
	Email       *string `json:"email"`
	Password    string  `json:"password"`
}

type LoginRequest struct {
	Company      string  `json:"company"`
	Identifier   *string `json:"identifier,omitempty"`
	Password     string  `json:"password"`
	TOTPCode     *string `json:"totp_code,omitempty"`
	RecoveryCode *string `json:"recovery_code,omitempty"`
}

type LoginResponse struct {
	Authenticated  bool    `json:"authenticated"`
	MustRebindTOTP bool    `json:"must_rebind_totp"`
	Restricted     *string `json:"restricted"`
}

type TOTPSetupRequest struct {
	SetupID *string `json:"setup_id,omitempty"`
}

type TOTPSetupResponse struct {
	Secret        string `json:"secret"`
	OTPAuthURL    string `json:"otpauth_url"`
	QRCodeDataURL string `json:"qr_code_data_url"`
}

type TOTPConfirmRequest struct {
	SetupID *string `json:"setup_id,omitempty"`
	Code    string  `json:"code"`
}

type TOTPConfirmResponse struct {
	RecoveryCodes []string         `json:"recovery_codes"`
	Session       *SessionResponse `json:"session,omitempty"`
}

type TOTPRebindRequest struct {
	Password string `json:"password"`
	TOTPCode string `json:"totp_code"`
}

type RecoveryRegenerateRequest struct {
	Password string `json:"password"`
	TOTPCode string `json:"totp_code"`
}

type RecoveryRegenerateResponse struct {
	RecoveryCodes []string `json:"recovery_codes"`
}

type SessionResponse struct {
	SessionID         string       `json:"session_id"`
	Company           Company      `json:"company"`
	Member            Member       `json:"member"`
	Role              string       `json:"role"`
	ExpiresAt         string       `json:"expires_at"`
	AbsoluteExpiresAt string       `json:"absolute_expires_at"`
	ServerTime        string       `json:"server_time"`
	CSRFToken         string       `json:"csrf_token"`
	Capabilities      []Capability `json:"capabilities"`
	MustRebindTOTP    bool         `json:"must_rebind_totp"`
	LatestSeq         uint64       `json:"latest_seq"`
}

type EmptyResponse struct {
	OK bool `json:"ok"`
}

type ReadCursor struct {
	ConversationID    string  `json:"conversation_id"`
	MemberID          string  `json:"member_id"`
	LastReadMessageID *string `json:"last_read_message_id"`
	UpdatedAt         string  `json:"updated_at"`
}

type Reaction struct {
	Emoji     string   `json:"emoji"`
	Count     int      `json:"count"`
	Mine      bool     `json:"mine"`
	MemberIDs []string `json:"member_ids"`
}

type Attachment struct {
	ID             string  `json:"id"`
	ConversationID string  `json:"conversation_id"`
	UploaderID     string  `json:"uploader_id"`
	MessageID      *string `json:"message_id"`
	Name           string  `json:"name"`
	MIME           string  `json:"mime"`
	Size           int64   `json:"size"`
	URL            string  `json:"url"`
	ThumbnailURL   *string `json:"thumbnail_url"`
	CreatedAt      string  `json:"created_at"`
	ExpiresAt      *string `json:"expires_at"`
}

type AskOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Style string `json:"style,omitempty"`
}

type Ask struct {
	ID               string      `json:"id"`
	ConversationID   string      `json:"conversation_id"`
	MessageID        string      `json:"message_id"`
	RecipientID      string      `json:"recipient_id"`
	SourceMemberID   string      `json:"source_member_id"`
	SourceHostLabel  *string     `json:"source_host_label"`
	Question         string      `json:"question"`
	Description      *string     `json:"description"`
	Options          []AskOption `json:"options"`
	AllowText        bool        `json:"allow_text"`
	RequiredText     bool        `json:"required_text"`
	Status           string      `json:"status"`
	SelectedOptionID *string     `json:"selected_option_id"`
	AnswerText       *string     `json:"answer_text"`
	AnsweredBy       *string     `json:"answered_by"`
	AnsweredAt       *string     `json:"answered_at"`
	ExpiresAt        string      `json:"expires_at"`
}

type Message struct {
	ID             string       `json:"id"`
	ConversationID string       `json:"conversation_id"`
	SenderMemberID string       `json:"sender_member_id"`
	ClientMsgID    string       `json:"client_msg_id"`
	Kind           string       `json:"kind"`
	Body           string       `json:"body"`
	RootID         *string      `json:"root_id"`
	Mentions       []string     `json:"mentions"`
	ReplyCount     int          `json:"reply_count"`
	LastReplyAt    *string      `json:"last_reply_at"`
	AlsoSend       bool         `json:"also_send"`
	CreatedAt      string       `json:"created_at"`
	EditedAt       *string      `json:"edited_at"`
	Reactions      []Reaction   `json:"reactions"`
	Attachments    []Attachment `json:"attachments"`
	Ask            *Ask         `json:"ask,omitempty"`
}

type ConversationSummary struct {
	ID                string      `json:"id"`
	Kind              string      `json:"kind"`
	Name              *string     `json:"name"`
	Topic             *string     `json:"topic"`
	DMKey             *string     `json:"dm_key,omitempty"`
	IsSecurity        bool        `json:"is_security,omitempty"`
	Peer              *Member     `json:"peer,omitempty"`
	Discoverable      bool        `json:"discoverable"`
	ArchivedAt        *string     `json:"archived_at"`
	Members           []Member    `json:"members"`
	LastMessage       *Message    `json:"last_message"`
	ReadCursor        *ReadCursor `json:"read_cursor"`
	UnreadCount       int         `json:"unread_count"`
	MentionCount      int         `json:"mention_count"`
	ThreadUnreadCount int         `json:"thread_unread_count"`
	PendingAskCount   int         `json:"pending_ask_count"`
}

type ConversationsResponse struct {
	Conversations []ConversationSummary `json:"conversations"`
}

type CreateConversationRequest struct {
	Name         string   `json:"name"`
	Topic        *string  `json:"topic"`
	MemberIDs    []string `json:"member_ids"`
	Discoverable bool     `json:"discoverable"`
}

type CreateDMRequest struct {
	PeerMemberID string `json:"peer_member_id"`
}

type ConversationResponse struct {
	Conversation ConversationSummary `json:"conversation"`
	Members      []Member            `json:"members,omitempty"`
	ReadCursors  []ReadCursor        `json:"read_cursors,omitempty"`
	Created      *bool               `json:"created,omitempty"`
}

type UpdateConversationRequest struct {
	Name         *string `json:"name,omitempty"`
	Topic        *string `json:"topic,omitempty"`
	Discoverable *bool   `json:"discoverable,omitempty"`
}

type MembersRequest struct {
	MemberIDs []string `json:"member_ids"`
}

type MembersResponse struct {
	Members []Member `json:"members"`
}

type AddMembersResponse struct {
	Conversation   ConversationSummary `json:"conversation"`
	AddedMemberIDs []string            `json:"added_member_ids"`
}

type RemoveMemberResponse struct {
	Conversation    ConversationSummary `json:"conversation"`
	RemovedMemberID string              `json:"removed_member_id"`
}

type MessagesResponse struct {
	Messages []Message `json:"messages"`
	HasMore  bool      `json:"has_more"`
}

type SendMessageRequest struct {
	ClientMsgID   string   `json:"client_msg_id"`
	Body          string   `json:"body"`
	RootID        *string  `json:"root_id"`
	Mentions      []string `json:"mentions"`
	AttachmentIDs []string `json:"attachment_ids"`
	AlsoSend      bool     `json:"also_send"`
}

type MessageResponse struct {
	Message Message `json:"message"`
}

type EditMessageRequest struct {
	Body     string   `json:"body"`
	Mentions []string `json:"mentions"`
}

type MarkReadRequest struct {
	LastReadMessageID string `json:"last_read_message_id"`
}

type ReadCursorResponse struct {
	ReadCursor ReadCursor `json:"read_cursor"`
}

type ReactionRequest struct {
	Emoji string `json:"emoji"`
	On    bool   `json:"on"`
}

type ReactionsResponse struct {
	Reactions []Reaction `json:"reactions"`
}

type AttachmentResponse struct {
	Attachment Attachment `json:"attachment"`
}

type SearchResponse struct {
	Messages []Message `json:"messages"`
	HasMore  bool      `json:"has_more"`
}

type HomeResponse struct {
	Messages []Message `json:"messages"`
	Asks     []Ask     `json:"asks"`
}

type ThreadsResponse struct {
	Roots   []Message `json:"roots"`
	HasMore bool      `json:"has_more"`
}

type ThreadFollowRequest struct {
	Following bool `json:"following"`
}

type Event struct {
	Seq            uint64          `json:"seq"`
	Type           string          `json:"type"`
	ConversationID *string         `json:"conversation_id"`
	MessageID      *string         `json:"message_id"`
	Data           json.RawMessage `json:"data"`
	CreatedAt      string          `json:"created_at"`
}

const (
	EventMessageCreated      = "message.created"
	EventMessageUpdated      = "message.updated"
	EventConversationCreated = "conversation.created"
	EventConversationUpdated = "conversation.updated"
	EventMemberUpdated       = "member.updated"
	EventReadUpdated         = "read.updated"
	EventReactionUpdated     = "reaction.updated"
	EventAttachmentCreated   = "attachment.created"
	EventAttachmentUpdated   = "attachment.updated"
	EventAttachmentDeleted   = "attachment.deleted"
	EventAskUpdated          = "ask.updated"
	EventAskAnswered         = "ask.answered"
	EventAskAcked            = "ask.acked"
	EventAskExpired          = "ask.expired"
	EventAskCancelled        = "ask.cancelled"
	EventReceiptUpdated      = "receipt.updated"
)

const MessageKindSecurityNotice = "security_notice"

type EventsResponse struct {
	Events    []Event `json:"events"`
	NextSeq   uint64  `json:"next_seq"`
	LatestSeq uint64  `json:"latest_seq"`
	HasMore   bool    `json:"has_more"`
}

type UpdateProfileRequest struct {
	DisplayName *string         `json:"display_name,omitempty"`
	AvatarURL   *string         `json:"avatar_url,omitempty"`
	Metadata    json.RawMessage `json:"metadata,omitempty"`
	Look        json.RawMessage `json:"look,omitempty"`
}

type MemberResponse struct {
	Member Member `json:"member"`
}

type AnswerAskRequest struct {
	AnswerID string  `json:"answer_id"`
	OptionID string  `json:"option_id"`
	Text     *string `json:"text,omitempty"`
}

type AskResponse struct {
	Ask Ask `json:"ask"`
}

type PublishAskRequest struct {
	AskID          string      `json:"ask_id"`
	RecipientID    string      `json:"recipient_id"`
	SourceMemberID string      `json:"source_member_id"`
	Question       string      `json:"question"`
	Description    *string     `json:"description"`
	Options        []AskOption `json:"options"`
	AllowText      bool        `json:"allow_text"`
	RequiredText   bool        `json:"required_text"`
	ExpiresAt      string      `json:"expires_at"`
}

type PendingAsksResponse struct {
	Asks []Ask `json:"asks"`
}

type AckAskRequest struct {
	Status           string  `json:"status"`
	SelectedOptionID *string `json:"selected_option_id"`
	AnswerText       *string `json:"answer_text"`
	AnsweredBy       *string `json:"answered_by"`
	AnsweredAt       *string `json:"answered_at"`
}

type TOTPConfirmation struct {
	TOTPCode string `json:"totp_code"`
}

type AdminMember struct {
	Member       Member `json:"member"`
	DeviceCount  int    `json:"device_count"`
	SessionCount int    `json:"session_count"`
	Current      bool   `json:"current"`
}

type AdminMembersResponse struct {
	Members    []AdminMember `json:"members"`
	NextCursor *string       `json:"next_cursor"`
}

type Device struct {
	ID           string  `json:"id"`
	MemberID     string  `json:"member_id"`
	Label        string  `json:"label"`
	Platform     string  `json:"platform"`
	EnrolledAt   string  `json:"enrolled_at"`
	LastActiveAt *string `json:"last_active_at"`
	BotCount     int     `json:"bot_count"`
	RevokedAt    *string `json:"revoked_at"`
}

type DevicesResponse struct {
	Devices []Device `json:"devices"`
}

type WebSession struct {
	ID           string  `json:"id"`
	MemberID     string  `json:"member_id"`
	DeviceLabel  string  `json:"device_label"`
	IP           *string `json:"ip"`
	UserAgent    *string `json:"user_agent"`
	CreatedAt    string  `json:"created_at"`
	LastActiveAt string  `json:"last_active_at"`
	ExpiresAt    string  `json:"expires_at"`
	Current      bool    `json:"current"`
}

type WebSessionsResponse struct {
	Sessions []WebSession `json:"sessions"`
}

type OffboardRequest struct {
	TOTPCode      string `json:"totp_code"`
	ConfirmHandle string `json:"confirm_handle"`
}

type Invite struct {
	ID             string  `json:"id"`
	Purpose        string  `json:"purpose"`
	TargetName     *string `json:"target_name"`
	TargetHandle   *string `json:"target_handle"`
	TargetMemberID *string `json:"target_member_id"`
	CodeSuffix     string  `json:"code_suffix"`
	IssuedBy       string  `json:"issued_by"`
	CreatedAt      string  `json:"created_at"`
	ExpiresAt      string  `json:"expires_at"`
	Status         string  `json:"status"`
}

type InvitesResponse struct {
	Invites    []Invite `json:"invites"`
	NextCursor *string  `json:"next_cursor"`
}

type CreateInviteRequest struct {
	Purpose        string  `json:"purpose"`
	TargetName     *string `json:"target_name"`
	TargetHandle   *string `json:"target_handle"`
	TargetMemberID *string `json:"target_member_id"`
	TTLSeconds     int     `json:"ttl_seconds"`
}

type CreateInviteResponse struct {
	Invite Invite `json:"invite"`
	Code   string `json:"code"`
}

type AdminChannelsResponse struct {
	Channels   []ConversationSummary `json:"channels"`
	NextCursor *string               `json:"next_cursor"`
}

type ArchiveChannelResponse struct {
	Conversation ConversationSummary `json:"conversation"`
}

type DeleteChannelRequest struct {
	TOTPCode    string `json:"totp_code"`
	ConfirmName string `json:"confirm_name"`
}

type Bot struct {
	Member                  Member  `json:"member"`
	OwnerMemberID           string  `json:"owner_member_id"`
	HostDeviceID            string  `json:"host_device_id"`
	HostLabel               string  `json:"host_label"`
	Presence                string  `json:"presence"`
	LastActiveAt            *string `json:"last_active_at"`
	ExternalChannelsAllowed bool    `json:"external_channels_allowed"`
	ExternalChannelsPending bool    `json:"external_channels_pending"`
}

type BotsResponse struct {
	Bots []Bot `json:"bots"`
}

type ExternalChannelsRequest struct {
	Allowed bool `json:"allowed"`
}

type BotResponse struct {
	Bot Bot `json:"bot"`
}

type AuditEvent struct {
	ID         string          `json:"id"`
	ActorID    *string         `json:"actor_id"`
	Action     string          `json:"action"`
	TargetType *string         `json:"target_type"`
	TargetID   *string         `json:"target_id"`
	Result     string          `json:"result"`
	IP         *string         `json:"ip"`
	UserAgent  *string         `json:"user_agent"`
	Changes    json.RawMessage `json:"changes"`
	CreatedAt  string          `json:"created_at"`
}

type AuditResponse struct {
	Events     []AuditEvent `json:"events"`
	NextCursor *string      `json:"next_cursor"`
}

type Settings struct {
	Name               string  `json:"name"`
	LogoURL            *string `json:"logo_url"`
	AllowRegistration  bool    `json:"allow_registration"`
	AllowNewDevices    bool    `json:"allow_new_devices"`
	MaxAttachmentBytes int64   `json:"max_attachment_bytes"`
}

type SettingsResponse struct {
	Settings Settings `json:"settings"`
}

type UpdateSettingsRequest struct {
	Name               *string `json:"name,omitempty"`
	AllowRegistration  *bool   `json:"allow_registration,omitempty"`
	AllowNewDevices    *bool   `json:"allow_new_devices,omitempty"`
	MaxAttachmentBytes *int64  `json:"max_attachment_bytes,omitempty"`
}
