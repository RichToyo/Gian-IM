package asks

import (
	"context"
	"fmt"
	"strings"
	"time"
)

type Service struct {
	store Store
	now   func() time.Time
	emit  func(context.Context, Event)
}

func NewService(store Store, emit func(context.Context, Event)) *Service {
	return &Service{store: store, now: func() time.Time { return time.Now().UTC() }, emit: emit}
}

func (s *Service) SetClockForTest(now func() time.Time) { s.now = now }

func (s *Service) Publish(ctx context.Context, in PublishInput) (Ask, bool, error) {
	if s.store == nil || strings.TrimSpace(in.CompanyID) == "" || strings.TrimSpace(in.HostDeviceID) == "" ||
		strings.TrimSpace(in.AskID) == "" || strings.TrimSpace(in.RecipientID) == "" ||
		strings.TrimSpace(in.SourceMemberID) == "" || strings.TrimSpace(in.Question) == "" ||
		in.ExpiresAt.IsZero() || len(in.Options) == 0 {
		return Ask{}, false, fmt.Errorf("%w: company, device, ask, recipient, source, question, options and expiry are required", ErrValidation)
	}
	seen := make(map[string]struct{}, len(in.Options))
	for _, opt := range in.Options {
		if strings.TrimSpace(opt.ID) == "" || strings.TrimSpace(opt.Label) == "" {
			return Ask{}, false, fmt.Errorf("%w: every option needs an id and label", ErrValidation)
		}
		if _, ok := seen[opt.ID]; ok {
			return Ask{}, false, fmt.Errorf("%w: duplicate option id", ErrValidation)
		}
		seen[opt.ID] = struct{}{}
	}
	if in.RequiredText && !in.AllowText {
		return Ask{}, false, fmt.Errorf("%w: required_text needs allow_text", ErrValidation)
	}
	ask, events, created, err := s.store.Publish(ctx, in)
	if err == nil {
		for i := range events {
			s.publishEvent(ctx, &events[i], nil)
		}
	}
	return ask, created, err
}

func (s *Service) Answer(ctx context.Context, in AnswerInput) (Ask, error) {
	if strings.TrimSpace(in.CompanyID) == "" || strings.TrimSpace(in.AskID) == "" ||
		strings.TrimSpace(in.MemberID) == "" || strings.TrimSpace(in.AnswerID) == "" || strings.TrimSpace(in.OptionID) == "" {
		return Ask{}, fmt.Errorf("%w: company, ask, member, answer and option ids are required", ErrValidation)
	}
	ask, ev, err := s.store.Answer(ctx, in, s.now().UTC())
	s.publishEvent(ctx, ev, err)
	return ask, err
}

func (s *Service) Pending(ctx context.Context, companyID, hostDeviceID string) ([]Ask, error) {
	asks, err := s.store.Pending(ctx, companyID, hostDeviceID)
	if asks == nil {
		asks = []Ask{}
	}
	return asks, err
}

func (s *Service) Ack(ctx context.Context, in AckInput) (Ask, error) {
	if strings.TrimSpace(in.CompanyID) == "" || strings.TrimSpace(in.HostDeviceID) == "" || strings.TrimSpace(in.AskID) == "" {
		return Ask{}, fmt.Errorf("%w: company, device and ask ids are required", ErrValidation)
	}
	if in.Status == "" {
		in.Status = StatusAnswered
	}
	if in.Status != StatusAnswered {
		return Ask{}, fmt.Errorf("%w: unsupported ack status", ErrValidation)
	}
	ask, ev, err := s.store.Ack(ctx, in, s.now().UTC())
	s.publishEvent(ctx, ev, err)
	return ask, err
}

func (s *Service) Cancel(ctx context.Context, companyID, hostDeviceID, askID string) (Ask, error) {
	if s.store == nil || strings.TrimSpace(companyID) == "" || strings.TrimSpace(hostDeviceID) == "" || strings.TrimSpace(askID) == "" {
		return Ask{}, fmt.Errorf("%w: company, device and ask ids are required", ErrValidation)
	}
	ask, ev, err := s.store.Cancel(ctx, companyID, hostDeviceID, askID, s.now().UTC())
	s.publishEvent(ctx, ev, err)
	return ask, err
}

func (s *Service) publishEvent(ctx context.Context, ev *Event, err error) {
	if err == nil && ev != nil && s.emit != nil {
		s.emit(ctx, *ev)
	}
}
