package asks

import (
	"context"
	"reflect"
	"sort"
	"sync"
	"time"
)

type MemoryStore struct {
	mu   sync.Mutex
	asks map[string]Ask
	seq  uint64
	now  func() time.Time
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{asks: make(map[string]Ask), now: func() time.Time { return time.Now().UTC() }}
}

func memoryKey(companyID, askID string) string { return companyID + "\x00" + askID }

func cloneAsk(in Ask) Ask {
	out := in
	out.Options = append([]Option(nil), in.Options...)
	return out
}

func (s *MemoryStore) Publish(_ context.Context, in PublishInput) (Ask, *Event, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := memoryKey(in.CompanyID, in.AskID)
	if existing, ok := s.asks[key]; ok {
		if existing.BotMemberID != in.SourceMemberID || existing.TargetMemberID != in.RecipientID ||
			existing.HostDeviceID != in.HostDeviceID || existing.Question != in.Question ||
			!existing.ExpiresAt.Equal(in.ExpiresAt) || !reflect.DeepEqual(existing.Options, in.Options) {
			return Ask{}, nil, false, ErrConflict
		}
		return cloneAsk(existing), nil, false, nil
	}
	now := s.now().UTC()
	ask := Ask{
		ID: in.AskID, CompanyID: in.CompanyID, ConversationID: "dm_" + in.AskID,
		MessageID: "msg_" + in.AskID, BotMemberID: in.SourceMemberID, HostDeviceID: in.HostDeviceID,
		TargetMemberID: in.RecipientID, SourceHostLabel: in.SourceHostLabel, Question: in.Question,
		Description: in.Description, Options: append([]Option(nil), in.Options...), AllowText: in.AllowText,
		RequiredText: in.RequiredText, Status: StatusPending, ExpiresAt: in.ExpiresAt.UTC(),
		CreatedAt: now, UpdatedAt: now,
	}
	s.asks[key] = ask
	s.seq++
	ev := Event{Seq: s.seq, Type: "ask.updated", CompanyID: ask.CompanyID, ConversationID: ask.ConversationID, MessageID: ask.MessageID, Ask: cloneAsk(ask), CreatedAt: now}
	return cloneAsk(ask), &ev, true, nil
}

func (s *MemoryStore) Answer(_ context.Context, in AnswerInput, now time.Time) (Ask, *Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ask, ok := s.asks[memoryKey(in.CompanyID, in.AskID)]
	if !ok {
		return Ask{}, nil, ErrNotFound
	}
	if ask.TargetMemberID != in.MemberID {
		return cloneAsk(ask), nil, ErrForbidden
	}
	if ask.Status == StatusCancelled {
		return cloneAsk(ask), nil, ErrCancelled
	}
	if ask.Status == StatusExpired || (ask.Status == StatusPending && !ask.ExpiresAt.After(now)) {
		if ask.Status == StatusPending {
			ask.Status = StatusExpired
			ask.UpdatedAt = now
			s.asks[memoryKey(in.CompanyID, in.AskID)] = ask
		}
		return cloneAsk(ask), nil, ErrExpired
	}
	if ask.AnswerID != nil {
		if *ask.AnswerID == in.AnswerID {
			return cloneAsk(ask), nil, nil
		}
		return cloneAsk(ask), nil, ErrAlreadyAnswered
	}
	if ask.Status != StatusPending {
		return cloneAsk(ask), nil, ErrAlreadyAnswered
	}
	validOption := false
	for _, opt := range ask.Options {
		validOption = validOption || opt.ID == in.OptionID
	}
	if !validOption || (!ask.AllowText && in.Text != nil) || (ask.RequiredText && (in.Text == nil || *in.Text == "")) {
		return cloneAsk(ask), nil, ErrValidation
	}
	answerID, optionID, memberID := in.AnswerID, in.OptionID, in.MemberID
	ask.AnswerID, ask.SelectedOptionID, ask.AnswerText = &answerID, &optionID, in.Text
	ask.AnsweredBy, ask.AnsweredAt, ask.Status, ask.UpdatedAt = &memberID, &now, StatusAwaitingDevice, now
	s.asks[memoryKey(in.CompanyID, in.AskID)] = ask
	s.seq++
	ev := Event{Seq: s.seq, Type: "ask.updated", CompanyID: ask.CompanyID, ConversationID: ask.ConversationID, MessageID: ask.MessageID, Ask: cloneAsk(ask), CreatedAt: now}
	return cloneAsk(ask), &ev, nil
}

func (s *MemoryStore) Pending(_ context.Context, companyID, hostDeviceID string) ([]Ask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Ask{}
	for _, ask := range s.asks {
		if ask.CompanyID == companyID && ask.HostDeviceID == hostDeviceID && ask.Status == StatusAwaitingDevice {
			out = append(out, cloneAsk(ask))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (s *MemoryStore) Ack(_ context.Context, in AckInput, now time.Time) (Ask, *Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := memoryKey(in.CompanyID, in.AskID)
	ask, ok := s.asks[key]
	if !ok {
		return Ask{}, nil, ErrNotFound
	}
	if ask.HostDeviceID != in.HostDeviceID {
		return cloneAsk(ask), nil, ErrForbidden
	}
	if ask.Status == StatusAnswered {
		return cloneAsk(ask), nil, nil
	}
	if ask.Status != StatusAwaitingDevice {
		return cloneAsk(ask), nil, ErrConflict
	}
	ask.Status, ask.AckedAt, ask.UpdatedAt = StatusAnswered, &now, now
	if in.SelectedOptionID != nil {
		ask.SelectedOptionID = in.SelectedOptionID
	}
	if in.AnswerText != nil {
		ask.AnswerText = in.AnswerText
	}
	if in.AnsweredBy != nil {
		ask.AnsweredBy = in.AnsweredBy
	}
	if in.AnsweredAt != nil {
		ask.AnsweredAt = in.AnsweredAt
	}
	s.asks[key] = ask
	s.seq++
	ev := Event{Seq: s.seq, Type: "ask.updated", CompanyID: ask.CompanyID, ConversationID: ask.ConversationID, MessageID: ask.MessageID, Ask: cloneAsk(ask), CreatedAt: now}
	return cloneAsk(ask), &ev, nil
}

func (s *MemoryStore) Cancel(_ context.Context, companyID, hostDeviceID, askID string, now time.Time) (Ask, *Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := memoryKey(companyID, askID)
	ask, ok := s.asks[key]
	if !ok {
		return Ask{}, nil, ErrNotFound
	}
	if ask.HostDeviceID != hostDeviceID {
		return cloneAsk(ask), nil, ErrForbidden
	}
	if ask.Status == StatusCancelled {
		return cloneAsk(ask), nil, nil
	}
	if ask.Status != StatusPending {
		return cloneAsk(ask), nil, ErrConflict
	}
	ask.Status, ask.UpdatedAt = StatusCancelled, now
	s.asks[key] = ask
	s.seq++
	ev := Event{Seq: s.seq, Type: "ask.updated", CompanyID: ask.CompanyID, ConversationID: ask.ConversationID, MessageID: ask.MessageID, Ask: cloneAsk(ask), CreatedAt: now}
	return cloneAsk(ask), &ev, nil
}
