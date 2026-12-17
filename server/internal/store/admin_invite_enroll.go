package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/RichToyo/Gian-IM/server/internal/id"
	"github.com/RichToyo/Gian-IM/server/internal/model"
)

const adminInvitePurposeDesktopEnrollment = "desktop_enrollment"

// EnrollDeviceFromAdminInvite atomically validates and consumes a
// desktop_enrollment row from admin_invites and enrolls the submitted Ed25519
// device. Invites with any other purpose (such as web_register) are strictly
// rejected.
func (s *MySQLStore) EnrollDeviceFromAdminInvite(ctx context.Context, in EnrollInput) (*EnrollResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, wrapDBErr(err)
	}
	defer rollbackQuietly(tx)

	var (
		inviteID       string
		companyID      string
		purpose        string
		targetNameNS   sql.NullString
		targetHandleNS sql.NullString
		targetMemberNS sql.NullString
		maxUses        int
		useCount       int
		expiresAt      time.Time
		revokedAt      sql.NullTime
	)
	err = tx.QueryRowContext(ctx, `
SELECT id, company_id, purpose, target_name, target_handle, target_member_id,
       max_uses, use_count, expires_at, revoked_at
FROM admin_invites
WHERE code_hash = ?
FOR UPDATE`, in.CodeHash).Scan(
		&inviteID, &companyID, &purpose, &targetNameNS, &targetHandleNS, &targetMemberNS,
		&maxUses, &useCount, &expiresAt, &revokedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.NewError(model.CodeEnrollmentCodeInvalid, "Enrollment code is invalid.")
	}
	if err != nil {
		return nil, wrapDBErr(err)
	}

	if purpose != adminInvitePurposeDesktopEnrollment {
		return nil, model.NewError(model.CodeEnrollmentCodeInvalid, "Enrollment code is not valid for desktop enrollment.")
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	if revokedAt.Valid {
		return nil, model.NewError(model.CodeEnrollmentCodeInvalid, "Enrollment code has been revoked.")
	}
	if useCount >= maxUses {
		return nil, model.NewError(model.CodeEnrollmentCodeConsumed, "Enrollment code has already been consumed.")
	}
	if !expiresAt.UTC().After(now) {
		return nil, model.NewError(model.CodeEnrollmentCodeExpired, "Enrollment code has expired.")
	}

	var allowNewDevices bool
	err = tx.QueryRowContext(ctx, `SELECT allow_new_devices FROM company_admin_settings WHERE company_id = ?`, companyID).Scan(&allowNewDevices)
	if err == nil && !allowNewDevices {
		return nil, model.NewError(model.CodeForbidden, "New device enrollment is disabled.")
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, wrapDBErr(err)
	}

	targetMemberID := strings.TrimSpace(targetMemberNS.String)
	targetHandle := strings.TrimSpace(strings.ToLower(targetHandleNS.String))
	targetName := strings.TrimSpace(targetNameNS.String)

	var (
		member  model.Member
		emitted *model.Event
	)

	createHuman := func(handle, displayName string) error {
		memberID := id.NewMemberID()
		if handle == "" {
			handle = "desktop-" + strings.ToLower(memberID[len(memberID)-8:])
		}
		if err := model.ValidateHandle(handle); err != nil {
			return err
		}
		name := strings.TrimSpace(displayName)
		if name == "" {
			name = strings.TrimSpace(in.DeviceLabel)
		}
		if name == "" {
			name = handle
		}
		if utf8.RuneCountInString(name) > 128 || len(name) > 128 {
			name = handle
		}
		created := model.Member{
			ID:          memberID,
			Kind:        model.MemberKindHuman,
			Handle:      handle,
			DisplayName: name,
			Status:      model.MemberStatusActive,
			CreatedAt:   model.NewTimestamp(now),
			UpdatedAt:   model.NewTimestamp(now),
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO members (id, kind, handle, display_name, status, created_at, updated_at)
VALUES (?, 'human', ?, ?, 'active', ?, ?)`,
			created.ID, created.Handle, created.DisplayName, now, now,
		); err != nil {
			if isMySQLDupEntry(err) {
				return model.NewError(model.CodeHandleAlreadyTaken, "Handle is already taken.")
			}
			return wrapDBErr(err)
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO company_member_roles (company_id, member_id, role)
VALUES (?, ?, 'Member')
ON DUPLICATE KEY UPDATE role = role`,
			companyID, created.ID,
		); err != nil {
			return wrapDBErr(err)
		}
		ev, err := insertEventTx(ctx, tx, model.EventMemberUpdated, nil, nil, nil, model.MemberUpdatedPayload{
			Member: created,
			Reason: model.MemberReasonOnboarded,
		}, now)
		if err != nil {
			return err
		}
		member = created
		emitted = ev
		return nil
	}

	switch {
	case targetMemberID != "":
		m, err := scanMemberRow(tx.QueryRowContext(ctx, selectMemberSQL+" WHERE id = ? FOR UPDATE", targetMemberID))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, model.NewError(model.CodeEnrollmentCodeInvalid, "Target member does not exist.")
		}
		if err != nil {
			return nil, wrapDBErr(err)
		}
		if m.Kind != model.MemberKindHuman || m.Status != model.MemberStatusActive {
			return nil, model.NewError(model.CodeMemberOffboarded, "Target human member is not active.")
		}
		member = *m
	case targetHandle != "":
		m, err := scanMemberRow(tx.QueryRowContext(ctx, selectMemberSQL+" WHERE handle = ? FOR UPDATE", targetHandle))
		if errors.Is(err, sql.ErrNoRows) {
			if err := createHuman(targetHandle, targetName); err != nil {
				return nil, err
			}
		} else if err != nil {
			return nil, wrapDBErr(err)
		} else {
			if m.Kind != model.MemberKindHuman || m.Status != model.MemberStatusActive {
				return nil, model.NewError(model.CodeHandleAlreadyTaken, "Target handle is not an active human member.")
			}
			member = *m
		}
	default:
		if err := createHuman("", targetName); err != nil {
			return nil, err
		}
	}

	device := model.TrustedDevice{
		ID:          id.NewDeviceID(),
		MemberID:    member.ID,
		DeviceLabel: in.DeviceLabel,
		Platform:    in.Platform,
		PublicKey:   in.PublicKey,
		Status:      model.DeviceStatusActive,
		CreatedAt:   model.NewTimestamp(now),
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO trusted_devices (id, member_id, device_label, platform, public_key, status, enrolled_via_code_id, created_at)
VALUES (?, ?, ?, ?, ?, 'active', NULL, ?)`,
		device.ID, device.MemberID, device.DeviceLabel, device.Platform, device.PublicKey, now,
	); err != nil {
		if isMySQLDupEntry(err) {
			return nil, model.NewError(model.CodePublicKeyAlreadyRegistered, "Submitted Ed25519 public key is already registered.")
		}
		return nil, wrapDBErr(err)
	}

	res, err := tx.ExecContext(ctx, `
UPDATE admin_invites
SET use_count = use_count + 1
WHERE id = ? AND purpose = ? AND revoked_at IS NULL AND use_count < max_uses AND expires_at > ?`,
		inviteID, adminInvitePurposeDesktopEnrollment, now,
	)
	if err != nil {
		return nil, wrapDBErr(err)
	}
	if affected, _ := res.RowsAffected(); affected != 1 {
		return nil, model.NewError(model.CodeEnrollmentCodeConsumed, "Enrollment code has already been consumed.")
	}

	if err := tx.Commit(); err != nil {
		return nil, wrapDBErr(err)
	}
	return &EnrollResult{Member: member, Device: device, Event: emitted}, nil
}
