package model

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	ProtocolVersion      = "0.1.0"
	SigningDomain        = "gian-im-v1"
	TimestampSkewSeconds = 60
	MaxMessageBodyBytes  = 32768
	MaxMentionsPerMsg    = 64
	EmptyBodySHA256      = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	TimestampLayout      = "2006-01-02T15:04:05.000Z"
)

var (
	handleRegex      = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,63}$`)
	clientMsgIDRegex = regexp.MustCompile(`^[A-Za-z0-9._~-]{1,64}$`)
	nonceRegex       = regexp.MustCompile(`^[A-Za-z0-9._~-]{16,64}$`)
)

// Timestamp serializes as RFC 3339 UTC with millisecond precision ("2006-01-02T15:04:05.000Z").
type Timestamp struct {
	time.Time
}

func Now() Timestamp {
	return Timestamp{Time: time.Now().UTC().Truncate(time.Millisecond)}
}

func NewTimestamp(t time.Time) Timestamp {
	return Timestamp{Time: t.UTC().Truncate(time.Millisecond)}
}

func TimestampPtr(t *time.Time) *Timestamp {
	if t == nil {
		return nil
	}
	ts := NewTimestamp(*t)
	return &ts
}

func (ts Timestamp) MarshalJSON() ([]byte, error) {
	return json.Marshal(ts.Time.UTC().Format(TimestampLayout))
}

func (ts *Timestamp) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return err
	}
	ts.Time = t.UTC().Truncate(time.Millisecond)
	return nil
}

type MemberKind string

const (
	MemberKindHuman MemberKind = "human"
	MemberKindBot   MemberKind = "bot"
)

type MemberStatus string

const (
	MemberStatusActive     MemberStatus = "active"
	MemberStatusOffboarded MemberStatus = "offboarded"
)

type DevicePlatform string

const (
	DevicePlatformMacOS   DevicePlatform = "macos"
	DevicePlatformLinux   DevicePlatform = "linux"
	DevicePlatformWindows DevicePlatform = "windows"
	DevicePlatformIOS     DevicePlatform = "ios"
	DevicePlatformUnknown DevicePlatform = "unknown"
)

type DeviceStatus string

const (
	DeviceStatusActive  DeviceStatus = "active"
	DeviceStatusRevoked DeviceStatus = "revoked"
)

type EnrollmentMode string

const (
	EnrollmentModeNewHuman      EnrollmentMode = "new_human"
	EnrollmentModeExistingHuman EnrollmentMode = "existing_human"
)

type ConversationKind string

const (
	ConversationKindChannel ConversationKind = "channel"
	ConversationKindDM      ConversationKind = "dm"
)

type EventType string

const (
	EventMessageCreated      EventType = "message.created"
	EventConversationCreated EventType = "conversation.created"
	EventConversationUpdated EventType = "conversation.updated"
	EventMemberUpdated       EventType = "member.updated"
	EventReadUpdated         EventType = "read.updated"
)

type ConversationUpdateChange string

const (
	ConversationChangeMetadata      ConversationUpdateChange = "metadata"
	ConversationChangeMemberAdded   ConversationUpdateChange = "member_added"
	ConversationChangeMemberRemoved ConversationUpdateChange = "member_removed"
)

type MemberUpdateReason string

const (
	MemberReasonOnboarded      MemberUpdateReason = "onboarded"
	MemberReasonOffboarded     MemberUpdateReason = "offboarded"
	MemberReasonProfileUpdated MemberUpdateReason = "profile_updated"
)

// Core wire DTOs mirroring PROTOCOL.md and sdk-ts-contract.ts verbatim.

type Member struct {
	ID            string          `json:"id"`
	Kind          MemberKind      `json:"kind"`
	Handle        string          `json:"handle"`
	DisplayName   string          `json:"display_name"`
	AvatarURL     *string         `json:"avatar_url"`
	Status        MemberStatus    `json:"status"`
	OwnerMemberID *string         `json:"owner_member_id"`
	HostDeviceID  *string         `json:"host_device_id"`
	HostLabel     *string         `json:"host_label"`
	Metadata      json.RawMessage `json:"metadata"`
	CreatedAt     Timestamp       `json:"created_at"`
	UpdatedAt     Timestamp       `json:"updated_at"`
	OffboardedAt  *Timestamp      `json:"offboarded_at"`
	Online        bool            `json:"online"`
}

// MarshalJSON ensures empty/nil Metadata serializes as JSON null.
func (m Member) MarshalJSON() ([]byte, error) {
	type alias Member
	out := alias(m)
	if len(out.Metadata) == 0 {
		out.Metadata = json.RawMessage("null")
	}
	return json.Marshal(out)
}

type DevicePushToken struct {
	DeviceID    string    `json:"device_id"`
	MemberID    string    `json:"member_id"`
	Platform    string    `json:"platform"`
	Token       string    `json:"token"`
	Environment string    `json:"environment"`
	BundleID    string    `json:"bundle_id"`
	UpdatedAt   Timestamp `json:"updated_at"`
}

type TrustedDevice struct {
	ID                string         `json:"id"`
	MemberID          string         `json:"member_id"`
	DeviceLabel       string         `json:"device_label"`
	Platform          DevicePlatform `json:"platform"`
	PublicKey         string         `json:"public_key"`
	Status            DeviceStatus   `json:"status"`
	EnrolledViaCodeID *string        `json:"-"`
	LastSeenAt        *Timestamp     `json:"last_seen_at"`
	CreatedAt         Timestamp      `json:"created_at"`
	RevokedAt         *Timestamp     `json:"revoked_at"`
}

type EnrollmentCode struct {
	ID                 string         `json:"id"`
	CodeHash           string         `json:"-"`
	Mode               EnrollmentMode `json:"mode"`
	TargetMemberID     *string        `json:"target_member_id"`
	NewHandle          *string        `json:"new_handle"`
	NewDisplayName     *string        `json:"new_display_name"`
	IssuedBy           string         `json:"issued_by"`
	ExpiresAt          Timestamp      `json:"expires_at"`
	ConsumedAt         *Timestamp     `json:"consumed_at"`
	ConsumedByDeviceID *string        `json:"consumed_by_device_id"`
	RevokedAt          *Timestamp     `json:"revoked_at"`
	CreatedAt          Timestamp      `json:"created_at"`
}

func (c *EnrollmentCode) Status(now time.Time) string {
	if c.ConsumedAt != nil {
		return "consumed"
	}
	if c.RevokedAt != nil {
		return "revoked"
	}
	if !c.ExpiresAt.Time.After(now) {
		return "expired"
	}
	return "active"
}

type Conversation struct {
	ID                string           `json:"id"`
	Kind              ConversationKind `json:"kind"`
	Name              *string          `json:"name"`
	Topic             *string          `json:"topic"`
	DMKey             *string          `json:"-"`
	Discoverable      bool             `json:"discoverable"`
	CreatedByMemberID string           `json:"created_by_member_id"`
	MemberIDs         []string         `json:"member_ids"`
	LastMessageID     *string          `json:"last_message_id"`
	LastMessageAt     *Timestamp       `json:"last_message_at"`
	CreatedAt         Timestamp        `json:"created_at"`
	UpdatedAt         Timestamp        `json:"updated_at"`
	ArchivedAt        *Timestamp       `json:"archived_at"`
}

type ConversationMember struct {
	ConversationID  string    `json:"conversation_id"`
	MemberID        string    `json:"member_id"`
	JoinedAt        Timestamp `json:"joined_at"`
	AddedByMemberID string    `json:"added_by_member_id"`
}

type Message struct {
	ID             string     `json:"id"`
	ConversationID string     `json:"conversation_id"`
	SenderMemberID string     `json:"sender_member_id"`
	SenderDeviceID string     `json:"sender_device_id"`
	ClientMsgID    string     `json:"client_msg_id"`
	RootID         *string    `json:"root_id"`
	Body           string     `json:"body"`
	Mentions       []string   `json:"mentions"`
	ReplyCount     uint32     `json:"reply_count"`
	LastReplyAt    *Timestamp `json:"last_reply_at"`
	CreatedAt      Timestamp  `json:"created_at"`
}

type ReadCursor struct {
	ConversationID    string    `json:"conversation_id"`
	MemberID          string    `json:"member_id"`
	LastReadMessageID *string   `json:"last_read_message_id"`
	LastReadAt        Timestamp `json:"last_read_at"`
	UpdatedAt         Timestamp `json:"updated_at"`
}

type PublicChannel struct {
	Conversation Conversation `json:"conversation"`
	MemberCount  int          `json:"member_count"`
	Joined       bool         `json:"joined"`
}

type ConversationSummary struct {
	Conversation Conversation `json:"conversation"`
	LastMessage  *Message     `json:"last_message"`
	ReadCursor   *ReadCursor  `json:"read_cursor"`
}

type Event struct {
	Seq              uint64          `json:"seq"`
	EventID          string          `json:"event_id"`
	Type             EventType       `json:"type"`
	ConversationID   *string         `json:"-"`
	ActorMemberID    *string         `json:"-"`
	AffectedMemberID *string         `json:"-"`
	OccurredAt       Timestamp       `json:"occurred_at"`
	Payload          json.RawMessage `json:"payload"`
}

// Event payload structs

type MessageCreatedPayload struct {
	Message Message `json:"message"`
}

type ConversationCreatedPayload struct {
	Conversation  Conversation `json:"conversation"`
	ActorMemberID string       `json:"actor_member_id"`
}

type ConversationUpdatedPayload struct {
	Conversation    Conversation             `json:"conversation"`
	ActorMemberID   string                   `json:"actor_member_id"`
	Change          ConversationUpdateChange `json:"change"`
	AddedMemberIDs  []string                 `json:"added_member_ids,omitempty"`
	RemovedMemberID *string                  `json:"removed_member_id,omitempty"`
}

type MemberUpdatedPayload struct {
	Member Member             `json:"member"`
	Reason MemberUpdateReason `json:"reason"`
}

type ReadUpdatedPayload struct {
	ReadCursor ReadCursor `json:"read_cursor"`
}

// Validation helpers

func ValidateHandle(handle string) error {
	if !handleRegex.MatchString(handle) {
		return NewError(CodeInvalidArgument, "Handle must match ^[a-z0-9][a-z0-9._-]{1,63}$.")
	}
	return nil
}

func ValidateDisplayName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || utf8.RuneCountInString(trimmed) > 128 || len(trimmed) > 128 {
		return NewError(CodeInvalidArgument, "Display name must be 1..128 characters.")
	}
	return nil
}

func ValidateDeviceLabel(label string) error {
	trimmed := strings.TrimSpace(label)
	if trimmed == "" || len(trimmed) > 128 {
		return NewError(CodeInvalidArgument, "Device label must be 1..128 characters.")
	}
	return nil
}

func ValidatePlatform(p DevicePlatform) (DevicePlatform, error) {
	if p == "" {
		return DevicePlatformUnknown, nil
	}
	switch p {
	case DevicePlatformMacOS, DevicePlatformLinux, DevicePlatformWindows, DevicePlatformIOS, DevicePlatformUnknown:
		return p, nil
	default:
		return "", NewError(CodeInvalidArgument, fmt.Sprintf("Unsupported platform %q.", p))
	}
}

func ValidatePublicKey(pub string) (ed25519.PublicKey, error) {
	if len(pub) != 43 {
		return nil, NewError(CodeInvalidArgument, "public_key must be a 43-character unpadded Base64url Ed25519 public key.")
	}
	raw, err := base64.RawURLEncoding.DecodeString(pub)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, NewError(CodeInvalidArgument, "public_key must decode to a raw 32-byte Ed25519 public key.")
	}
	return ed25519.PublicKey(raw), nil
}

func ValidateClientMsgID(id string) error {
	if !clientMsgIDRegex.MatchString(id) {
		return NewError(CodeInvalidArgument, "client_msg_id must be 1..64 printable URL-safe ASCII characters.")
	}
	return nil
}

func ValidateNonce(nonce string) bool {
	return nonceRegex.MatchString(nonce)
}

func ValidateMessageBody(body string) error {
	if !utf8.ValidString(body) {
		return NewError(CodeInvalidArgument, "Message body must be valid UTF-8.")
	}
	if len(body) > MaxMessageBodyBytes {
		return NewErrorWithDetails(CodePayloadTooLarge, "Message body exceeds maximum size of 32,768 bytes.", map[string]any{
			"max_bytes": MaxMessageBodyBytes,
			"got_bytes": len(body),
		})
	}
	if strings.TrimSpace(body) == "" {
		return NewError(CodeInvalidArgument, "Message body must not be empty.")
	}
	return nil
}

func ValidateChannelName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || len(trimmed) > 128 {
		return "", NewError(CodeInvalidArgument, "Channel name must be 1..128 characters.")
	}
	return trimmed, nil
}

func ValidateTopic(topic *string) error {
	if topic == nil {
		return nil
	}
	if len(*topic) > 512 {
		return NewError(CodeInvalidArgument, "Channel topic must be at most 512 characters.")
	}
	return nil
}

// ValidatePushToken validates and normalizes an APNs hex device push token (64..256 hex chars).
func ValidatePushToken(raw string) (string, error) {
	tok := strings.ToLower(strings.TrimSpace(raw))
	if len(tok) < 64 || len(tok) > 256 {
		return "", NewError(CodeInvalidArgument, "token must be a 64..256 character hexadecimal string.")
	}
	for i := 0; i < len(tok); i++ {
		ch := tok[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return "", NewError(CodeInvalidArgument, "token must contain only hexadecimal characters.")
		}
	}
	return tok, nil
}

func CanonicalDMKey(a, b string) string {
	if a < b {
		return a + ":" + b
	}
	return b + ":" + a
}

// DedupStrings returns a non-nil deduplicated slice preserving first-seen order.
func DedupStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
