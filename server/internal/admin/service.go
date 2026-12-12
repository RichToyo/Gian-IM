package admin

import (
	"context"
	"strings"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/id"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/store"
)

const (
	DefaultEnrollmentTTL = 15 * time.Minute
	MaxEnrollmentTTL     = 24 * time.Hour
)

// Notifier bridges server-admin mutations to live WebSocket sessions.
type Notifier interface {
	Publish(ctx context.Context, ev model.Event)
	DisconnectDevice(deviceID string, code model.ErrorCode, message string)
}

// Service implements the single shared server-only AdminService used by both
// `gian-im-admin` CLI and the embedded `/admin` web page.
type Service struct {
	store    store.Store
	notifier Notifier
}

func NewService(s store.Store, notifier Notifier) *Service {
	return &Service{store: s, notifier: notifier}
}

func normalizeTTL(ttl time.Duration) (time.Duration, error) {
	if ttl == 0 {
		return DefaultEnrollmentTTL, nil
	}
	if ttl < time.Second || ttl > MaxEnrollmentTTL {
		return 0, model.NewError(model.CodeInvalidArgument, "Enrollment code TTL must be between 1s and 24h.")
	}
	return ttl, nil
}

func (s *Service) CreateNewHumanEnrollmentCode(ctx context.Context, handle, displayName string, ttl time.Duration, issuedBy string) (*model.EnrollmentCode, string, error) {
	handle = strings.TrimSpace(strings.ToLower(handle))
	displayName = strings.TrimSpace(displayName)
	if err := model.ValidateHandle(handle); err != nil {
		return nil, "", err
	}
	if err := model.ValidateDisplayName(displayName); err != nil {
		return nil, "", err
	}
	validTTL, err := normalizeTTL(ttl)
	if err != nil {
		return nil, "", err
	}

	plaintext, err := id.NewEnrollmentCode()
	if err != nil {
		return nil, "", model.WrapError(model.CodeInternalError, "Failed to generate enrollment code.", err)
	}
	if strings.TrimSpace(issuedBy) == "" {
		issuedBy = "cli"
	}

	code, err := s.store.CreateEnrollmentCode(ctx, store.CreateEnrollmentCodeInput{
		CodeHash:       id.HashEnrollmentCode(plaintext),
		Mode:           model.EnrollmentModeNewHuman,
		NewHandle:      &handle,
		NewDisplayName: &displayName,
		IssuedBy:       issuedBy,
		ExpiresAt:      time.Now().UTC().Add(validTTL),
	})
	if err != nil {
		return nil, "", err
	}
	return code, plaintext, nil
}

func (s *Service) CreateExistingHumanEnrollmentCode(ctx context.Context, memberID string, ttl time.Duration, issuedBy string) (*model.EnrollmentCode, string, error) {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return nil, "", model.NewError(model.CodeInvalidArgument, "member_id is required.")
	}
	validTTL, err := normalizeTTL(ttl)
	if err != nil {
		return nil, "", err
	}

	plaintext, err := id.NewEnrollmentCode()
	if err != nil {
		return nil, "", model.WrapError(model.CodeInternalError, "Failed to generate enrollment code.", err)
	}
	if strings.TrimSpace(issuedBy) == "" {
		issuedBy = "cli"
	}

	code, err := s.store.CreateEnrollmentCode(ctx, store.CreateEnrollmentCodeInput{
		CodeHash:       id.HashEnrollmentCode(plaintext),
		Mode:           model.EnrollmentModeExistingHuman,
		TargetMemberID: &memberID,
		IssuedBy:       issuedBy,
		ExpiresAt:      time.Now().UTC().Add(validTTL),
	})
	if err != nil {
		return nil, "", err
	}
	return code, plaintext, nil
}

func (s *Service) ListEnrollmentCodes(ctx context.Context) ([]model.EnrollmentCode, error) {
	return s.store.ListEnrollmentCodes(ctx)
}

func (s *Service) RevokeEnrollmentCode(ctx context.Context, codeID string) (*model.EnrollmentCode, error) {
	return s.store.RevokeEnrollmentCode(ctx, strings.TrimSpace(codeID))
}

func (s *Service) ListDevices(ctx context.Context, memberID string) ([]model.TrustedDevice, error) {
	return s.store.ListDevices(ctx, strings.TrimSpace(memberID))
}

func (s *Service) RevokeDevice(ctx context.Context, deviceID string) (*model.TrustedDevice, error) {
	dev, err := s.store.RevokeDevice(ctx, strings.TrimSpace(deviceID))
	if err != nil {
		return nil, err
	}
	if s.notifier != nil {
		s.notifier.DisconnectDevice(dev.ID, model.CodeAuthDeviceRevoked, "This trusted device has been revoked.")
	}
	return dev, nil
}

func (s *Service) ListMembers(ctx context.Context) ([]model.Member, error) {
	return s.store.ListMembers(ctx, store.ListMembersFilter{})
}

func (s *Service) OffboardMember(ctx context.Context, memberID string) (*store.OffboardMemberResult, error) {
	res, err := s.store.OffboardMember(ctx, strings.TrimSpace(memberID))
	if err != nil {
		return nil, err
	}
	if s.notifier != nil {
		for _, devID := range res.RevokedDeviceIDs {
			s.notifier.DisconnectDevice(devID, model.CodeAuthMemberOffboarded, "The human member bound to this device has been offboarded.")
		}
		for _, ev := range res.Events {
			s.notifier.Publish(ctx, ev)
		}
	}
	return res, nil
}
