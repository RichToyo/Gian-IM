package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/id"
	"github.com/RichToyo/Gian-IM/server/internal/model"
)

const adminInvitePurposeDesktopEnrollment = "desktop_enrollment"

// EnrollDeviceFromAdminInvite atomically validates and consumes a
// desktop_enrollment row from admin_invites and enrolls the submitted Ed25519
// device. Invites with any other purpose (such as web_register) are strictly
// rejected. Under the single-user company model, desktop enrollment always
// binds the device to an existing active human member (explicit target, invite
// issuer, or the company Owner) and never creates a new member.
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
		targetMemberNS sql.NullString
		issuedByNS     sql.NullString
		maxUses        int
		useCount       int
		expiresAt      time.Time
		revokedAt      sql.NullTime
	)
	err = tx.QueryRowContext(ctx, `
SELECT id, company_id, purpose, target_member_id, issued_by,
       max_uses, use_count, expires_at, revoked_at
FROM admin_invites
WHERE code_hash = ?
FOR UPDATE`, in.CodeHash).Scan(
		&inviteID, &companyID, &purpose, &targetMemberNS, &issuedByNS,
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
	if targetMemberID == "" {
		targetMemberID = strings.TrimSpace(issuedByNS.String)
	}
	if targetMemberID == "" {
		err = tx.QueryRowContext(ctx, `
SELECT r.member_id
FROM company_member_roles r
JOIN members m ON m.id = r.member_id
WHERE r.company_id = ? AND LOWER(r.role) = 'owner' AND m.kind = 'human' AND m.status = 'active'
ORDER BY r.created_at ASC, r.member_id ASC
LIMIT 1`, companyID).Scan(&targetMemberID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, model.NewError(model.CodeEnrollmentCodeInvalid, "No active company owner found for desktop enrollment.")
		}
		if err != nil {
			return nil, wrapDBErr(err)
		}
	}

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
	member := *m
	var emitted *model.Event

	nowTS := model.NewTimestamp(now)
	device := model.TrustedDevice{
		ID:          id.NewDeviceID(),
		MemberID:    member.ID,
		DeviceLabel: in.DeviceLabel,
		Platform:    in.Platform,
		PublicKey:   in.PublicKey,
		Status:      model.DeviceStatusActive,
		LastSeenAt:  &nowTS,
		CreatedAt:   nowTS,
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO trusted_devices (id, member_id, device_label, platform, public_key, status, enrolled_via_code_id, last_seen_at, created_at)
VALUES (?, ?, ?, ?, ?, 'active', NULL, ?, ?)`,
		device.ID, device.MemberID, device.DeviceLabel, device.Platform, device.PublicKey, now, now,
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
