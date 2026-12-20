package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/model"
)

type CreateEnrollmentCodeInput struct {
	CodeHash       string
	Mode           model.EnrollmentMode
	TargetMemberID *string
	NewHandle      *string
	NewDisplayName *string
	IssuedBy       string
	ExpiresAt      time.Time
}

type EnrollInput struct {
	CodeHash    string
	PublicKey   string
	DeviceLabel string
	Platform    model.DevicePlatform
}

type EnrollResult struct {
	Member model.Member
	Device model.TrustedDevice
	Event  *model.Event // non-nil when mode == new_human
}

type OffboardMemberResult struct {
	Member           model.Member
	RevokedDeviceIDs []string
	OffboardedBots   []model.Member
	Events           []model.Event
}

type MeResult struct {
	Member     model.Member
	Device     model.TrustedDevice
	HostedBots []model.Member
	LatestSeq  uint64
}

type ListMembersFilter struct {
	Kind         *model.MemberKind
	Status       *model.MemberStatus
	HostDeviceID *string
}

type UpdateMemberProfileInput struct {
	MemberID    string
	Handle      *string
	DisplayName string
	AvatarURL   *string
	Look        json.RawMessage
	Metadata    json.RawMessage
}

type OnboardBotInput struct {
	OwnerMemberID string
	HostDeviceID  string
	Handle        string
	DisplayName   string
	AvatarURL     *string
	HostLabel     string
	Metadata      json.RawMessage
}

type UpdateBotInput struct {
	BotID          string
	HostDeviceID   string
	HasDisplayName bool
	DisplayName    string
	HasAvatarURL   bool
	AvatarURL      *string
	HasHostLabel   bool
	HostLabel      string
	HasMetadata    bool
	Metadata       json.RawMessage
}

type CreateChannelInput struct {
	ActingMemberID string
	Name           string
	Topic          *string
	MemberIDs      []string
	Discoverable   bool
}

type GetConversationResult struct {
	Conversation model.Conversation
	Members      []model.ConversationMember
	ReadCursors  []model.ReadCursor
}

type UpdateConversationInput struct {
	ConversationID string
	ActingMemberID string
	HasName        bool
	Name           string
	HasTopic       bool
	Topic          *string
}

type AddMembersInput struct {
	ConversationID string
	ActingMemberID string
	MemberIDs      []string
}

type RemoveMemberInput struct {
	ConversationID string
	ActingMemberID string
	TargetMemberID string
}

type ListMessagesInput struct {
	ConversationID      string
	VisibilityMemberIDs []string
	RootID              *string
	BeforeID            *string
	AfterID             *string
	Limit               int
}

type SendMessageInput struct {
	ConversationID string
	SenderMemberID string
	SenderDeviceID string
	ClientMsgID    string
	RootID         *string
	Body           string
	Mentions       []string
}

type ImportMessageItem struct {
	SenderMemberID string
	SenderDeviceID string
	ClientMsgID    string
	RootID         *string
	Body           string
	Mentions       []string
	CreatedAt      time.Time
}

type ImportMessageResult struct {
	ClientMsgID string `json:"client_msg_id"`
	MessageID   string `json:"message_id"`
	Status      string `json:"status"`
}

type MarkReadInput struct {
	ConversationID    string
	ActingMemberID    string
	LastReadMessageID string
}

type ListEventsResult struct {
	Events    []model.Event
	NextSeq   uint64
	LatestSeq uint64
	HasMore   bool
}

type IdempotencyRecord struct {
	DeviceID       string
	Method         string
	Path           string
	IdempotencyKey string
	RequestHash    string
	StatusCode     int
	ResponseBody   []byte
	CreatedAt      time.Time
	ExpiresAt      time.Time
}

// Store abstracts all persistence operations for MySQL 8.0 and in-memory testing.
type Store interface {
	Ping(ctx context.Context) error
	LatestSeq(ctx context.Context) (uint64, error)

	// Auth & Device visibility
	GetDeviceWithMember(ctx context.Context, deviceID string) (*model.TrustedDevice, *model.Member, error)
	UpdateDeviceLastSeen(ctx context.Context, deviceID string, at time.Time) error
	GetVisibilityMemberIDs(ctx context.Context, deviceID string) ([]string, error)
	ResolveBotActor(ctx context.Context, botID, hostDeviceID string) (*model.Member, error)

	// Enrollment & Admin control plane
	CreateEnrollmentCode(ctx context.Context, in CreateEnrollmentCodeInput) (*model.EnrollmentCode, error)
	ListEnrollmentCodes(ctx context.Context) ([]model.EnrollmentCode, error)
	RevokeEnrollmentCode(ctx context.Context, codeID string) (*model.EnrollmentCode, error)
	EnrollDevice(ctx context.Context, in EnrollInput) (*EnrollResult, error)
	ListDevices(ctx context.Context, memberID string) ([]model.TrustedDevice, error)
	RevokeDevice(ctx context.Context, deviceID string) (*model.TrustedDevice, error)
	OffboardMember(ctx context.Context, memberID string) (*OffboardMemberResult, error)

	// Identity, Directory & Bots
	GetMe(ctx context.Context, deviceID string) (*MeResult, error)
	ListMembers(ctx context.Context, filter ListMembersFilter) ([]model.Member, error)
	UpdateMemberProfile(ctx context.Context, in UpdateMemberProfileInput) (*model.Member, *model.Event, error)
	OnboardBot(ctx context.Context, in OnboardBotInput) (*model.Member, *model.Event, error)
	UpdateBot(ctx context.Context, in UpdateBotInput) (*model.Member, *model.Event, error)
	OffboardBot(ctx context.Context, botID, hostDeviceID string) (*model.Member, *model.Event, error)

	// Conversations & Membership
	ListConversations(ctx context.Context, visibilityMemberIDs []string, humanMemberID string) ([]model.ConversationSummary, error)
	ListDiscoverableChannels(ctx context.Context, humanMemberID, query string) ([]model.PublicChannel, error)
	CreateChannel(ctx context.Context, in CreateChannelInput) (*model.Conversation, *model.Event, error)
	GetOrCreateDM(ctx context.Context, actingMemberID, peerMemberID string) (*model.Conversation, bool, *model.Event, error)
	GetConversation(ctx context.Context, convID string, visibilityMemberIDs []string) (*GetConversationResult, error)
	UpdateConversation(ctx context.Context, in UpdateConversationInput) (*model.Conversation, *model.Event, error)
	AddConversationMembers(ctx context.Context, in AddMembersInput) (*model.Conversation, []string, *model.Event, error)
	RemoveConversationMember(ctx context.Context, in RemoveMemberInput) (*model.Conversation, *model.Event, error)

	// Messages & Read Cursors
	ListMessages(ctx context.Context, in ListMessagesInput) ([]model.Message, bool, error)
	SendMessage(ctx context.Context, in SendMessageInput) (*model.Message, bool, *model.Event, error)
	ImportMessages(ctx context.Context, convID string, items []ImportMessageItem) ([]ImportMessageResult, error)
	MarkRead(ctx context.Context, in MarkReadInput) (*model.ReadCursor, *model.Event, error)

	// Events & Visibility
	ListVisibleEvents(ctx context.Context, visibilityMemberIDs []string, afterSeq uint64, limit int) (*ListEventsResult, error)
	IsEventVisibleToDevice(ctx context.Context, deviceID string, ev model.Event) (bool, error)

	// Optional HTTP Idempotency-Key persistence for local-first outbox replay
	GetIdempotencyRecord(ctx context.Context, deviceID, method, path, key string) (*IdempotencyRecord, error)
	SaveIdempotencyRecord(ctx context.Context, rec IdempotencyRecord) error

	// Device Push Tokens (APNs)
	UpsertDevicePushToken(ctx context.Context, tok model.DevicePushToken) error
	DeleteDevicePushTokens(ctx context.Context, deviceID string) error
	DeleteDevicePushTokenByValue(ctx context.Context, token string) error
	ListActivePushTokensByMember(ctx context.Context, memberID string) ([]model.DevicePushToken, error)
	ListActivePushTokens(ctx context.Context, deviceID string) ([]model.DevicePushToken, error)
}
