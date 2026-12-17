package reactions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

var (
	ErrNotFound  = errors.New("message not found")
	ErrForbidden = errors.New("reaction access forbidden")
	ErrInvalid   = errors.New("invalid reaction")
)

type Aggregate struct {
	Emoji     string
	Count     int
	Mine      bool
	MemberIDs []string
}

type Event struct {
	Type           string      `json:"type"`
	ConversationID string      `json:"conversation_id"`
	MessageID      string      `json:"message_id"`
	MemberID       string      `json:"member_id"`
	Emoji          string      `json:"emoji"`
	On             bool        `json:"on"`
	Reactions      []Aggregate `json:"reactions"`
	CreatedAt      time.Time   `json:"created_at"`
}

type Repository interface {
	MessageConversation(ctx context.Context, messageID string) (string, error)
	IsActiveMember(ctx context.Context, conversationID, memberID string) (bool, error)
	Set(ctx context.Context, messageID, memberID, emoji string, on bool, at time.Time) error
	Aggregate(ctx context.Context, messageID, viewerID string) ([]Aggregate, error)
}

type Emitter func(context.Context, Event) error

type Service struct {
	repo Repository
	emit Emitter
	now  func() time.Time
}

func NewService(repo Repository, emit Emitter) *Service {
	return &Service{repo: repo, emit: emit, now: func() time.Time { return time.Now().UTC() }}
}

func (s *Service) Toggle(ctx context.Context, conversationID, messageID, memberID, emoji string, on bool) ([]Aggregate, error) {
	if err := ValidateEmoji(emoji); err != nil {
		return nil, err
	}
	actualConversation, err := s.repo.MessageConversation(ctx, messageID)
	if err != nil {
		return nil, err
	}
	if actualConversation != conversationID {
		return nil, ErrNotFound
	}
	member, err := s.repo.IsActiveMember(ctx, conversationID, memberID)
	if err != nil {
		return nil, err
	}
	if !member {
		return nil, ErrForbidden
	}
	if err := s.repo.Set(ctx, messageID, memberID, emoji, on, s.now().UTC().Truncate(time.Millisecond)); err != nil {
		return nil, err
	}
	aggregates, err := s.repo.Aggregate(ctx, messageID, memberID)
	if err != nil {
		return nil, err
	}
	if s.emit != nil {
		event := Event{Type: "reaction.updated", ConversationID: conversationID, MessageID: messageID, MemberID: memberID, Emoji: emoji, On: on, Reactions: aggregates, CreatedAt: s.now().UTC().Truncate(time.Millisecond)}
		if err := s.emit(ctx, event); err != nil {
			return nil, err
		}
	}
	return aggregates, nil
}

func (s *Service) List(ctx context.Context, conversationID, messageID, memberID string) ([]Aggregate, error) {
	actualConversation, err := s.repo.MessageConversation(ctx, messageID)
	if err != nil {
		return nil, err
	}
	if actualConversation != conversationID {
		return nil, ErrNotFound
	}
	member, err := s.repo.IsActiveMember(ctx, conversationID, memberID)
	if err != nil {
		return nil, err
	}
	if !member {
		return nil, ErrForbidden
	}
	return s.repo.Aggregate(ctx, messageID, memberID)
}

func ValidateEmoji(emoji string) error {
	if !utf8.ValidString(emoji) || strings.TrimSpace(emoji) == "" || utf8.RuneCountInString(emoji) > 16 || len(emoji) > 64 {
		return fmt.Errorf("%w: emoji must be 1..16 characters and at most 64 bytes", ErrInvalid)
	}
	for _, r := range emoji {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: control characters are not allowed", ErrInvalid)
		}
	}
	return nil
}

func StatusFor(err error) int {
	switch {
	case errors.Is(err, ErrNotFound), errors.Is(err, sql.ErrNoRows):
		return 404
	case errors.Is(err, ErrForbidden):
		return 403
	case errors.Is(err, ErrInvalid):
		return 400
	default:
		return 500
	}
}

func (e Event) Data() json.RawMessage {
	raw, _ := json.Marshal(e)
	return raw
}
