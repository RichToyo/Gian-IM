package asks

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

const (
	StatusPending        = "pending"
	StatusAwaitingDevice = "awaiting_device"
	StatusAnswered       = "answered"
	StatusExpired        = "expired"
	StatusCancelled      = "cancelled"
)

var (
	ErrNotFound        = errors.New("ask not found")
	ErrForbidden       = errors.New("ask belongs to another recipient")
	ErrAlreadyAnswered = errors.New("ask already answered")
	ErrExpired         = errors.New("ask expired")
	ErrCancelled       = errors.New("ask cancelled")
	ErrConflict        = errors.New("ask state conflict")
	ErrValidation      = errors.New("invalid ask input")
)

type Option struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Style string `json:"style,omitempty"`
}

type Ask struct {
	ID               string     `json:"id"`
	CompanyID        string     `json:"-"`
	ConversationID   string     `json:"conversation_id"`
	MessageID        string     `json:"message_id"`
	BotMemberID      string     `json:"source_member_id"`
	HostDeviceID     string     `json:"-"`
	TargetMemberID   string     `json:"recipient_id"`
	SourceHostLabel  *string    `json:"source_host_label"`
	Question         string     `json:"question"`
	Description      *string    `json:"description"`
	Options          []Option   `json:"options"`
	AllowText        bool       `json:"allow_text"`
	RequiredText     bool       `json:"required_text"`
	Status           string     `json:"status"`
	AnswerID         *string    `json:"-"`
	SelectedOptionID *string    `json:"selected_option_id"`
	AnswerText       *string    `json:"answer_text"`
	AnsweredBy       *string    `json:"answered_by"`
	AnsweredAt       *time.Time `json:"answered_at"`
	ExpiresAt        time.Time  `json:"expires_at"`
	CreatedAt        time.Time  `json:"-"`
	UpdatedAt        time.Time  `json:"-"`
	AckedAt          *time.Time `json:"-"`
}

type PublishInput struct {
	CompanyID       string
	HostDeviceID    string
	SourceHostLabel *string
	AskID           string
	RecipientID     string
	SourceMemberID  string
	Question        string
	Description     *string
	Options         []Option
	AllowText       bool
	RequiredText    bool
	ExpiresAt       time.Time
}

type AnswerInput struct {
	CompanyID string
	AskID     string
	MemberID  string
	AnswerID  string
	OptionID  string
	Text      *string
}

type AckInput struct {
	CompanyID        string
	HostDeviceID     string
	AskID            string
	Status           string
	SelectedOptionID *string
	AnswerText       *string
	AnsweredBy       *string
	AnsweredAt       *time.Time
}

type Event struct {
	Seq              uint64
	EventID          string
	Type             string
	CompanyID        string
	ConversationID   string
	MessageID        string
	ActorMemberID    *string
	AffectedMemberID *string
	Payload          json.RawMessage
	Ask              Ask
	CreatedAt        time.Time
}

type Store interface {
	Publish(context.Context, PublishInput) (Ask, []Event, bool, error)
	Answer(context.Context, AnswerInput, time.Time) (Ask, *Event, error)
	Pending(context.Context, string, string) ([]Ask, error)
	Ack(context.Context, AckInput, time.Time) (Ask, *Event, error)
	Cancel(context.Context, string, string, string, time.Time) (Ask, *Event, error)
}
