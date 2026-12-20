package webauth

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

const (
	CookieName        = "__Host-gian_im"
	IdleExpiry        = 30 * time.Minute
	AbsoluteExpiry    = 12 * time.Hour
	SetupExpiry       = 15 * time.Minute
	DefaultRateLimit  = 5
	DefaultRateWindow = 15 * time.Minute
)

var (
	ErrInvalidCredentials = errors.New("invalid credentials")
	ErrAlreadyInitialized = errors.New("already initialized")
	ErrInviteInvalid      = errors.New("invite invalid")
	ErrValidation         = errors.New("validation error")
	ErrSessionExpired     = errors.New("session expired")
	ErrSessionRevoked     = errors.New("session revoked")
	ErrRebindRequired     = errors.New("TOTP rebind required")
	ErrConflict           = errors.New("conflict")
	ErrNotFound           = errors.New("not found")
)

type Config struct {
	TrustedOrigins   []string
	LocalDevHTTP     bool
	TrustProxy       bool
	LoginMaxAttempts int
	LoginWindow      time.Duration
	Now              func() time.Time
}

type Company struct {
	ID                string
	Name              string
	LogoURL           *string
	AllowRegistration bool
}

type Identity struct {
	ID                   string
	Company              Company
	MemberID             string
	Role                 string
	Identifier           string
	NormalizedIdentifier string
	Email                *string
	DisplayName          string
	Handle               string
	AvatarURL            *string
	PasswordHash         string
	TOTPSecret           string
	TOTPPendingSecret    string
	TOTPLastStep         *int64
	MustRebindTOTP       bool
}

type Setup struct {
	ID             string
	Kind           string
	CompanyID      string
	InviteID       string
	TargetMemberID string
	IdentityID     string
	Secret         string
	ExpiresAt      time.Time
}

type Session struct {
	ID                string
	IdentityID        string
	TokenHash         string
	CSRFHash          string
	Restricted        bool
	CreatedAt         time.Time
	LastActiveAt      time.Time
	ExpiresAt         time.Time
	AbsoluteExpiresAt time.Time
	RevokedAt         *time.Time
	IP                string
	UserAgent         string
}

type AccountInput struct {
	CompanyName    string
	DisplayName    string
	Handle         string
	Email          *string
	PasswordHash   string
	TargetMemberID string
}

type LoginResult struct {
	Session   Session
	Identity  Identity
	CSRFToken string
}

type ConfirmResult struct {
	Identity Identity
	Session  *Session
}

type Event struct {
	Seq            uint64
	Type           string
	ConversationID *string
	MessageID      *string
	Data           json.RawMessage
	CreatedAt      time.Time
}

type UnreadSummary struct {
	ConversationID string
	UnreadCount    int
	MentionCount   int
}

type SecurityNotice struct {
	ID        string
	MemberID  string
	Kind      string
	Body      string
	CreatedAt time.Time
}

type Store interface {
	BootstrapRequired(context.Context) (bool, error)
	CompanyConfig(context.Context) (allowRegistration, memberLogin bool, err error)
	VerifyBootstrapToken(context.Context, string, time.Time) (Setup, error)
	VerifyInvite(context.Context, string, time.Time) (Setup, error)
	CompleteAccount(context.Context, string, AccountInput) (Identity, error)
	GetSetup(context.Context, string) (Setup, error)
	SetSetupSecret(context.Context, string, string) error
	FindIdentity(context.Context, string, *string) (Identity, error)
	FindIdentityByID(context.Context, string) (Identity, error)
	BeginRebind(context.Context, string, string) error
	ConfirmTOTP(context.Context, string, *string, string, int64, []string, *Session, time.Time) (ConfirmResult, error)
	CompleteLogin(context.Context, string, *string, Session, time.Time, string) error
	RecordLoginFailure(context.Context, string, time.Time) (int, error)
	GetSession(context.Context, string, time.Time, bool) (Session, Identity, error)
	RotateSession(context.Context, string, Session, time.Time) error
	RevokeSession(context.Context, string, time.Time) error
	RevokeAll(context.Context, string, time.Time) error
	UpdatePassword(context.Context, string, string, string, time.Time) error
	RegenerateRecovery(context.Context, string, string, int64, []string, time.Time) error
	InsertSecurityNotice(context.Context, string, string, string, time.Time) error
	SecurityNotices(context.Context, string) ([]SecurityNotice, error)
	LatestSeq(context.Context, string) (uint64, error)
	Events(context.Context, Identity, uint64, int) ([]Event, uint64, error)
	Unread(context.Context, Identity) ([]UnreadSummary, error)
}
