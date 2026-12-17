package webadmin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

const (
	PurposeWebRegister   = "web_register"
	PurposeDesktopEnroll = "desktop_enrollment"
	RoleOwner            = "Owner"
	RoleMember           = "Member"
)

type Identity struct {
	Authenticated bool
	CompanyID     string
	MemberID      string
	SessionID     string
	Role          string
}

type Member struct {
	ID           string  `json:"id"`
	Kind         string  `json:"kind"`
	Handle       string  `json:"handle"`
	DisplayName  string  `json:"display_name"`
	AvatarURL    *string `json:"avatar_url"`
	Role         *string `json:"role,omitempty"`
	Status       string  `json:"status"`
	Presence     string  `json:"presence,omitempty"`
	HostDeviceID *string `json:"host_device_id,omitempty"`
	HostLabel    *string `json:"host_label,omitempty"`
	LastActiveAt *string `json:"last_active_at,omitempty"`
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

type TOTPConfirmation struct {
	TOTPCode string `json:"totp_code"`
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
	MaxUses        int     `json:"max_uses"`
	UseCount       int     `json:"use_count"`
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
	MaxUses        int     `json:"max_uses,omitempty"`
}

type CreateInviteResponse struct {
	Invite Invite `json:"invite"`
	Code   string `json:"code"`
}

type ConversationSummary struct {
	ID                string   `json:"id"`
	Kind              string   `json:"kind"`
	Name              *string  `json:"name"`
	Topic             *string  `json:"topic"`
	Discoverable      bool     `json:"discoverable"`
	ArchivedAt        *string  `json:"archived_at"`
	Members           []Member `json:"members"`
	UnreadCount       int      `json:"unread_count"`
	MentionCount      int      `json:"mention_count"`
	ThreadUnreadCount int      `json:"thread_unread_count"`
	PendingAskCount   int      `json:"pending_ask_count"`
}

type AdminChannelsResponse struct {
	Channels   []ConversationSummary `json:"channels"`
	NextCursor *string               `json:"next_cursor"`
}

type CreateConversationRequest struct {
	Name         string   `json:"name"`
	Topic        *string  `json:"topic"`
	MemberIDs    []string `json:"member_ids"`
	Discoverable bool     `json:"discoverable"`
}

type UpdateConversationRequest struct {
	Name         *string `json:"name,omitempty"`
	Topic        *string `json:"topic,omitempty"`
	Discoverable *bool   `json:"discoverable,omitempty"`
}

type ConversationResponse struct {
	Conversation ConversationSummary `json:"conversation"`
	Members      []Member            `json:"members,omitempty"`
}

type ArchiveChannelResponse struct {
	Conversation ConversationSummary `json:"conversation"`
}

type DeleteChannelRequest struct {
	TOTPCode    string `json:"totp_code"`
	ConfirmName string `json:"confirm_name"`
}

type MembersRequest struct {
	MemberIDs []string `json:"member_ids"`
}

type AddMembersResponse struct {
	Conversation   ConversationSummary `json:"conversation"`
	AddedMemberIDs []string            `json:"added_member_ids"`
}

type RemoveMemberResponse struct {
	Conversation    ConversationSummary `json:"conversation"`
	RemovedMemberID string              `json:"removed_member_id"`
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

type AuditSummary struct {
	FailedLoginsToday int `json:"failed_logins_today"`
}

type AuditResponse struct {
	Events     []AuditEvent `json:"events"`
	NextCursor *string      `json:"next_cursor"`
	Summary    AuditSummary `json:"summary"`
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
	LogoURL            *string `json:"-"`
	AllowRegistration  *bool   `json:"allow_registration,omitempty"`
	AllowNewDevices    *bool   `json:"allow_new_devices,omitempty"`
	MaxAttachmentBytes *int64  `json:"max_attachment_bytes,omitempty"`
}

type EmptyResponse struct {
	OK bool `json:"ok"`
}

type ListMembersFilter struct {
	Query  string
	Role   string
	Status string
	Cursor string
	Limit  int
}

type ListInvitesFilter struct {
	Status string
	Cursor string
	Limit  int
}

type ListAuditFilter struct {
	Actor  string
	Action string
	Result string
	From   *time.Time
	To     *time.Time
	Cursor string
	Limit  int
}

type AuditEntry struct {
	ID         string
	CompanyID  string
	ActorID    string
	Action     string
	TargetType string
	TargetID   string
	Result     string
	IP         string
	UserAgent  string
	Changes    map[string]any
	CreatedAt  time.Time
}

var (
	ErrNotFound   = errors.New("admin resource not found")
	ErrConflict   = errors.New("admin state conflict")
	ErrValidation = errors.New("admin validation failed")
)

type Backend interface {
	ListMembers(context.Context, string, ListMembersFilter) ([]AdminMember, *string, error)
	ListDevices(context.Context, string, string) ([]Device, error)
	RevokeDevice(context.Context, string, string) error
	GetMember(context.Context, string, string) (Member, error)
	OffboardMember(context.Context, string, string, string) error

	CreateInvite(context.Context, string, Invite, string) error
	ListInvites(context.Context, string, ListInvitesFilter) ([]Invite, *string, error)
	RevokeInvite(context.Context, string, string) error
	ConsumeInvite(context.Context, string, string, string, time.Time) (Invite, error)

	ListChannels(context.Context, string, string, int) ([]ConversationSummary, *string, error)
	GetChannel(context.Context, string, string) (ConversationSummary, error)
	CreateChannel(context.Context, string, string, CreateConversationRequest) (ConversationSummary, error)
	UpdateChannel(context.Context, string, string, UpdateConversationRequest) (ConversationSummary, error)
	SetChannelArchived(context.Context, string, string, bool) (ConversationSummary, error)
	DeleteChannel(context.Context, string, string) error
	AddChannelMembers(context.Context, string, string, string, []string) (ConversationSummary, []string, error)
	RemoveChannelMember(context.Context, string, string, string) (ConversationSummary, error)

	ListBots(context.Context, string) ([]Bot, error)
	SetBotExternalChannels(context.Context, string, string, string, bool) (Bot, error)
	ConfirmBotExternalChannels(context.Context, string, string, bool) (Bot, error)

	AppendAudit(context.Context, AuditEntry) error
	ListAudit(context.Context, string, ListAuditFilter) ([]AuditEvent, *string, error)
	CountAudit(context.Context, string, string, string, time.Time, time.Time) (int, error)

	GetSettings(context.Context, string) (Settings, error)
	UpdateSettings(context.Context, string, UpdateSettingsRequest) (Settings, error)
}

type SessionService interface {
	ListSessions(context.Context, string, string, string) ([]WebSession, error)
	RevokeSession(context.Context, string, string) error
	RevokeMemberSessions(context.Context, string, string) error
	RevokeAllSessions(context.Context, string) error
}

type LogoStore interface {
	Save(context.Context, string, string, []byte) (string, error)
	Delete(context.Context, string) error
}

type AuthenticateFunc func(*http.Request) (Identity, error)
type CheckWriteFunc func(*http.Request, Identity) error
type VerifyTOTPFunc func(context.Context, Identity, string) error

type Deps struct {
	Backend      Backend
	Sessions     SessionService
	Logos        LogoStore
	Authenticate AuthenticateFunc
	CheckWrite   CheckWriteFunc
	VerifyTOTP   VerifyTOTPFunc
	Now          func() time.Time
	NewID        func() string
	NewCode      func() (string, error)
}
