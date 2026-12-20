package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/id"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/go-sql-driver/mysql"
)

type MySQLStore struct {
	db *sql.DB
}

func NewMySQLStore(db *sql.DB) *MySQLStore {
	return &MySQLStore{db: db}
}

func (s *MySQLStore) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

func (s *MySQLStore) LatestSeq(ctx context.Context) (uint64, error) {
	var seq uint64
	err := s.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq), 0) FROM events").Scan(&seq)
	if err != nil {
		return 0, wrapDBErr(err)
	}
	return seq, nil
}

func (s *MySQLStore) GetDeviceWithMember(ctx context.Context, deviceID string) (*model.TrustedDevice, *model.Member, error) {
	const q = `
SELECT
  d.id, d.member_id, d.device_label, d.platform, d.public_key, d.status,
  d.enrolled_via_code_id, d.last_seen_at, d.created_at, d.revoked_at,
  m.id, m.kind, m.handle, m.display_name, m.avatar_url, m.status,
  m.owner_member_id, m.host_device_id, m.host_label, m.metadata,
  m.created_at, m.updated_at, m.offboarded_at
FROM trusted_devices d
JOIN members m ON m.id = d.member_id
WHERE d.id = ?`

	var (
		dev                   model.TrustedDevice
		mem                   model.Member
		enrolledVia           sql.NullString
		lastSeen, revokedAt   sql.NullTime
		avatar, owner, hostID sql.NullString
		hostLabel             sql.NullString
		meta                  []byte
		offboardedAt          sql.NullTime
		devCreated            time.Time
		memCreated, memUpd    time.Time
	)

	err := s.db.QueryRowContext(ctx, q, deviceID).Scan(
		&dev.ID, &dev.MemberID, &dev.DeviceLabel, &dev.Platform, &dev.PublicKey, &dev.Status,
		&enrolledVia, &lastSeen, &devCreated, &revokedAt,
		&mem.ID, &mem.Kind, &mem.Handle, &mem.DisplayName, &avatar, &mem.Status,
		&owner, &hostID, &hostLabel, &meta,
		&memCreated, &memUpd, &offboardedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, model.NewError(model.CodeNotFound, "Trusted device not found.")
	}
	if err != nil {
		return nil, nil, wrapDBErr(err)
	}

	dev.EnrolledViaCodeID = nullStrPtr(enrolledVia)
	dev.LastSeenAt = nullTimePtr(lastSeen)
	dev.CreatedAt = model.NewTimestamp(devCreated)
	dev.RevokedAt = nullTimePtr(revokedAt)

	mem.AvatarURL = nullStrPtr(avatar)
	mem.OwnerMemberID = nullStrPtr(owner)
	mem.HostDeviceID = nullStrPtr(hostID)
	mem.HostLabel = nullStrPtr(hostLabel)
	mem.Metadata = normalizeJSON(meta)
	mem.CreatedAt = model.NewTimestamp(memCreated)
	mem.UpdatedAt = model.NewTimestamp(memUpd)
	mem.OffboardedAt = nullTimePtr(offboardedAt)

	return &dev, &mem, nil
}

func (s *MySQLStore) UpdateDeviceLastSeen(ctx context.Context, deviceID string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, "UPDATE trusted_devices SET last_seen_at = ? WHERE id = ?", at.UTC().Truncate(time.Millisecond), deviceID)
	if err != nil {
		return wrapDBErr(err)
	}
	return nil
}

func (s *MySQLStore) GetVisibilityMemberIDs(ctx context.Context, deviceID string) ([]string, error) {
	var humanID string
	err := s.db.QueryRowContext(ctx, "SELECT member_id FROM trusted_devices WHERE id = ?", deviceID).Scan(&humanID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.NewError(model.CodeNotFound, "Trusted device not found.")
	}
	if err != nil {
		return nil, wrapDBErr(err)
	}

	ids := []string{humanID}
	rows, err := s.db.QueryContext(ctx, "SELECT id FROM members WHERE kind = 'bot' AND host_device_id = ? AND status = 'active' ORDER BY id ASC", deviceID)
	if err != nil {
		return nil, wrapDBErr(err)
	}
	defer rows.Close()
	for rows.Next() {
		var bid string
		if err := rows.Scan(&bid); err != nil {
			return nil, wrapDBErr(err)
		}
		ids = append(ids, bid)
	}
	if err := rows.Err(); err != nil {
		return nil, wrapDBErr(err)
	}
	return ids, nil
}

func (s *MySQLStore) ResolveBotActor(ctx context.Context, botID, hostDeviceID string) (*model.Member, error) {
	m, err := scanMemberRow(s.db.QueryRowContext(ctx, selectMemberSQL+" WHERE id = ?", botID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.NewError(model.CodeBotNotFound, "Bot not found.")
	}
	if err != nil {
		return nil, wrapDBErr(err)
	}
	if m.Kind != model.MemberKindBot {
		return nil, model.NewError(model.CodeBotNotFound, "Referenced member is not a bot.")
	}
	if m.HostDeviceID == nil || *m.HostDeviceID != hostDeviceID {
		return nil, model.NewError(model.CodeBotHostMismatch, "Bot is hosted on a different trusted device.")
	}
	if m.Status != model.MemberStatusActive {
		return nil, model.NewError(model.CodeBotOffboarded, "Bot has been offboarded and cannot act.")
	}
	return m, nil
}

func (s *MySQLStore) CreateEnrollmentCode(ctx context.Context, in CreateEnrollmentCodeInput) (*model.EnrollmentCode, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, wrapDBErr(err)
	}
	defer rollbackQuietly(tx)

	if in.Mode == model.EnrollmentModeNewHuman {
		if in.NewHandle == nil || in.NewDisplayName == nil {
			return nil, model.NewError(model.CodeInvalidArgument, "new_handle and new_display_name are required.")
		}
		var exists int
		err := tx.QueryRowContext(ctx, "SELECT 1 FROM members WHERE handle = ?", *in.NewHandle).Scan(&exists)
		if err == nil {
			return nil, model.NewError(model.CodeHandleAlreadyTaken, "Handle is already taken.")
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, wrapDBErr(err)
		}
	} else if in.Mode == model.EnrollmentModeExistingHuman {
		if in.TargetMemberID == nil {
			return nil, model.NewError(model.CodeInvalidArgument, "target_member_id is required.")
		}
		m, err := scanMemberRow(tx.QueryRowContext(ctx, selectMemberSQL+" WHERE id = ?", *in.TargetMemberID))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, model.NewError(model.CodeNotFound, "Target human member not found.")
		}
		if err != nil {
			return nil, wrapDBErr(err)
		}
		if m.Kind != model.MemberKindHuman {
			return nil, model.NewError(model.CodeInvalidArgument, "Enrollment code target must be a human member.")
		}
		if m.Status != model.MemberStatusActive {
			return nil, model.NewError(model.CodeMemberOffboarded, "Target human member is offboarded.")
		}
	} else {
		return nil, model.NewError(model.CodeInvalidArgument, "Unsupported enrollment mode.")
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	exp := in.ExpiresAt.UTC().Truncate(time.Millisecond)
	codeID := id.NewEnrollmentCodeID()

	_, err = tx.ExecContext(ctx, `
INSERT INTO enrollment_codes
  (id, code_hash, mode, target_member_id, new_handle, new_display_name, issued_by, expires_at, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		codeID, in.CodeHash, in.Mode, in.TargetMemberID, in.NewHandle, in.NewDisplayName, in.IssuedBy, exp, now,
	)
	if err != nil {
		return nil, wrapDBErr(err)
	}
	if err := tx.Commit(); err != nil {
		return nil, wrapDBErr(err)
	}

	return &model.EnrollmentCode{
		ID:             codeID,
		CodeHash:       in.CodeHash,
		Mode:           in.Mode,
		TargetMemberID: in.TargetMemberID,
		NewHandle:      in.NewHandle,
		NewDisplayName: in.NewDisplayName,
		IssuedBy:       in.IssuedBy,
		ExpiresAt:      model.NewTimestamp(exp),
		CreatedAt:      model.NewTimestamp(now),
	}, nil
}

func (s *MySQLStore) ListEnrollmentCodes(ctx context.Context) ([]model.EnrollmentCode, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, code_hash, mode, target_member_id, new_handle, new_display_name, issued_by,
       expires_at, consumed_at, consumed_by_device_id, revoked_at, created_at
FROM enrollment_codes
ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, wrapDBErr(err)
	}
	defer rows.Close()

	out := []model.EnrollmentCode{}
	for rows.Next() {
		c, err := scanEnrollmentCode(rows)
		if err != nil {
			return nil, wrapDBErr(err)
		}
		out = append(out, c)
	}
	return out, wrapDBErr(rows.Err())
}

func (s *MySQLStore) RevokeEnrollmentCode(ctx context.Context, codeID string) (*model.EnrollmentCode, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, wrapDBErr(err)
	}
	defer rollbackQuietly(tx)

	row := tx.QueryRowContext(ctx, `
SELECT id, code_hash, mode, target_member_id, new_handle, new_display_name, issued_by,
       expires_at, consumed_at, consumed_by_device_id, revoked_at, created_at
FROM enrollment_codes WHERE id = ? FOR UPDATE`, codeID)
	c, err := scanEnrollmentCode(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.NewError(model.CodeNotFound, "Enrollment code not found.")
	}
	if err != nil {
		return nil, wrapDBErr(err)
	}

	if c.ConsumedAt != nil {
		return nil, model.NewError(model.CodeConflict, "Enrollment code has already been consumed.")
	}
	if c.RevokedAt == nil {
		now := time.Now().UTC().Truncate(time.Millisecond)
		if _, err := tx.ExecContext(ctx, "UPDATE enrollment_codes SET revoked_at = ? WHERE id = ?", now, codeID); err != nil {
			return nil, wrapDBErr(err)
		}
		ts := model.NewTimestamp(now)
		c.RevokedAt = &ts
	}
	if err := tx.Commit(); err != nil {
		return nil, wrapDBErr(err)
	}
	return &c, nil
}

func (s *MySQLStore) EnrollDevice(ctx context.Context, in EnrollInput) (*EnrollResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, wrapDBErr(err)
	}
	defer rollbackQuietly(tx)

	row := tx.QueryRowContext(ctx, `
SELECT id, code_hash, mode, target_member_id, new_handle, new_display_name, issued_by,
       expires_at, consumed_at, consumed_by_device_id, revoked_at, created_at
FROM enrollment_codes WHERE code_hash = ? FOR UPDATE`, in.CodeHash)
	code, err := scanEnrollmentCode(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.NewError(model.CodeEnrollmentCodeInvalid, "Enrollment code is invalid.")
	}
	if err != nil {
		return nil, wrapDBErr(err)
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	if code.RevokedAt != nil {
		return nil, model.NewError(model.CodeEnrollmentCodeInvalid, "Enrollment code has been revoked.")
	}
	if code.ConsumedAt != nil {
		return nil, model.NewError(model.CodeEnrollmentCodeConsumed, "Enrollment code has already been consumed.")
	}
	if !code.ExpiresAt.Time.After(now) {
		return nil, model.NewError(model.CodeEnrollmentCodeExpired, "Enrollment code has expired.")
	}

	var member model.Member
	var emitted *model.Event

	if code.Mode == model.EnrollmentModeNewHuman {
		member = model.Member{
			ID:          id.NewMemberID(),
			Kind:        model.MemberKindHuman,
			Handle:      *code.NewHandle,
			DisplayName: *code.NewDisplayName,
			Status:      model.MemberStatusActive,
			CreatedAt:   model.NewTimestamp(now),
			UpdatedAt:   model.NewTimestamp(now),
		}
		_, err := tx.ExecContext(ctx, `
INSERT INTO members (id, kind, handle, display_name, status, created_at, updated_at)
VALUES (?, 'human', ?, ?, 'active', ?, ?)`,
			member.ID, member.Handle, member.DisplayName, now, now,
		)
		if err != nil {
			if isMySQLDupEntry(err) {
				return nil, model.NewError(model.CodeHandleAlreadyTaken, "Handle is already taken.")
			}
			return nil, wrapDBErr(err)
		}

		ev, err := insertEventTx(ctx, tx, model.EventMemberUpdated, nil, nil, nil, model.MemberUpdatedPayload{
			Member: member,
			Reason: model.MemberReasonOnboarded,
		}, now)
		if err != nil {
			return nil, err
		}
		emitted = ev
	} else {
		m, err := scanMemberRow(tx.QueryRowContext(ctx, selectMemberSQL+" WHERE id = ? FOR UPDATE", *code.TargetMemberID))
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
	}

	devID := id.NewDeviceID()
	codeIDCopy := code.ID
	device := model.TrustedDevice{
		ID:                devID,
		MemberID:          member.ID,
		DeviceLabel:       in.DeviceLabel,
		Platform:          in.Platform,
		PublicKey:         in.PublicKey,
		Status:            model.DeviceStatusActive,
		EnrolledViaCodeID: &codeIDCopy,
		CreatedAt:         model.NewTimestamp(now),
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO trusted_devices (id, member_id, device_label, platform, public_key, status, enrolled_via_code_id, created_at)
VALUES (?, ?, ?, ?, ?, 'active', ?, ?)`,
		device.ID, device.MemberID, device.DeviceLabel, device.Platform, device.PublicKey, code.ID, now,
	)
	if err != nil {
		if isMySQLDupEntry(err) {
			return nil, model.NewError(model.CodePublicKeyAlreadyRegistered, "Submitted Ed25519 public key is already registered.")
		}
		return nil, wrapDBErr(err)
	}

	if _, err := tx.ExecContext(ctx, `
UPDATE enrollment_codes SET consumed_at = ?, consumed_by_device_id = ? WHERE id = ?`,
		now, device.ID, code.ID,
	); err != nil {
		return nil, wrapDBErr(err)
	}

	if err := tx.Commit(); err != nil {
		return nil, wrapDBErr(err)
	}
	return &EnrollResult{Member: member, Device: device, Event: emitted}, nil
}

func (s *MySQLStore) ListDevices(ctx context.Context, memberID string) ([]model.TrustedDevice, error) {
	q := `
SELECT id, member_id, device_label, platform, public_key, status,
       enrolled_via_code_id, last_seen_at, created_at, revoked_at
FROM trusted_devices`
	var args []any
	if memberID != "" {
		q += " WHERE member_id = ?"
		args = append(args, memberID)
	}
	q += " ORDER BY created_at DESC, id DESC"

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, wrapDBErr(err)
	}
	defer rows.Close()

	out := []model.TrustedDevice{}
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, wrapDBErr(err)
		}
		out = append(out, d)
	}
	return out, wrapDBErr(rows.Err())
}

func (s *MySQLStore) RevokeDevice(ctx context.Context, deviceID string) (*model.TrustedDevice, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, wrapDBErr(err)
	}
	defer rollbackQuietly(tx)

	d, err := scanDevice(tx.QueryRowContext(ctx, `
SELECT id, member_id, device_label, platform, public_key, status,
       enrolled_via_code_id, last_seen_at, created_at, revoked_at
FROM trusted_devices WHERE id = ? FOR UPDATE`, deviceID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.NewError(model.CodeNotFound, "Trusted device not found.")
	}
	if err != nil {
		return nil, wrapDBErr(err)
	}

	if d.Status != model.DeviceStatusRevoked {
		now := time.Now().UTC().Truncate(time.Millisecond)
		if _, err := tx.ExecContext(ctx, "UPDATE trusted_devices SET status = 'revoked', revoked_at = ? WHERE id = ?", now, deviceID); err != nil {
			return nil, wrapDBErr(err)
		}
		d.Status = model.DeviceStatusRevoked
		ts := model.NewTimestamp(now)
		d.RevokedAt = &ts
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM device_push_tokens WHERE device_id = ?", deviceID); err != nil && !isMySQLTableMissing(err) {
		return nil, wrapDBErr(err)
	}

	if err := tx.Commit(); err != nil {
		return nil, wrapDBErr(err)
	}
	return &d, nil
}

func (s *MySQLStore) OffboardMember(ctx context.Context, memberID string) (*OffboardMemberResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, wrapDBErr(err)
	}
	defer rollbackQuietly(tx)

	m, err := scanMemberRow(tx.QueryRowContext(ctx, selectMemberSQL+" WHERE id = ? FOR UPDATE", memberID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.NewError(model.CodeNotFound, "Member not found.")
	}
	if err != nil {
		return nil, wrapDBErr(err)
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	tsNow := model.NewTimestamp(now)
	res := &OffboardMemberResult{
		Member:           *m,
		RevokedDeviceIDs: []string{},
		OffboardedBots:   []model.Member{},
		Events:           []model.Event{},
	}

	if m.Status == model.MemberStatusActive {
		if _, err := tx.ExecContext(ctx, "UPDATE members SET status = 'offboarded', offboarded_at = ?, updated_at = ? WHERE id = ?", now, now, memberID); err != nil {
			return nil, wrapDBErr(err)
		}
		res.Member.Status = model.MemberStatusOffboarded
		res.Member.OffboardedAt = &tsNow
		res.Member.UpdatedAt = tsNow

		ev, err := insertEventTx(ctx, tx, model.EventMemberUpdated, nil, nil, nil, model.MemberUpdatedPayload{
			Member: res.Member,
			Reason: model.MemberReasonOffboarded,
		}, now)
		if err != nil {
			return nil, err
		}
		res.Events = append(res.Events, *ev)
	}

	if m.Kind == model.MemberKindHuman {
		devRows, err := tx.QueryContext(ctx, "SELECT id FROM trusted_devices WHERE member_id = ? AND status = 'active' FOR UPDATE", memberID)
		if err != nil {
			return nil, wrapDBErr(err)
		}
		for devRows.Next() {
			var did string
			if err := devRows.Scan(&did); err != nil {
				_ = devRows.Close()
				return nil, wrapDBErr(err)
			}
			res.RevokedDeviceIDs = append(res.RevokedDeviceIDs, did)
		}
		_ = devRows.Close()

		if len(res.RevokedDeviceIDs) > 0 {
			if _, err := tx.ExecContext(ctx, "UPDATE trusted_devices SET status = 'revoked', revoked_at = ? WHERE member_id = ? AND status = 'active'", now, memberID); err != nil {
				return nil, wrapDBErr(err)
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM device_push_tokens WHERE member_id = ?", memberID); err != nil && !isMySQLTableMissing(err) {
			return nil, wrapDBErr(err)
		}

		botRows, err := tx.QueryContext(ctx, selectMemberSQL+" WHERE kind = 'bot' AND owner_member_id = ? AND status = 'active' FOR UPDATE", memberID)
		if err != nil {
			return nil, wrapDBErr(err)
		}
		var activeBots []model.Member
		for botRows.Next() {
			b, err := scanMemberRow(botRows)
			if err != nil {
				_ = botRows.Close()
				return nil, wrapDBErr(err)
			}
			activeBots = append(activeBots, *b)
		}
		_ = botRows.Close()

		if len(activeBots) > 0 {
			if _, err := tx.ExecContext(ctx, "UPDATE members SET status = 'offboarded', offboarded_at = ?, updated_at = ? WHERE kind = 'bot' AND owner_member_id = ? AND status = 'active'", now, now, memberID); err != nil {
				return nil, wrapDBErr(err)
			}
			for _, b := range activeBots {
				b.Status = model.MemberStatusOffboarded
				b.OffboardedAt = &tsNow
				b.UpdatedAt = tsNow
				res.OffboardedBots = append(res.OffboardedBots, b)
				ev, err := insertEventTx(ctx, tx, model.EventMemberUpdated, nil, nil, nil, model.MemberUpdatedPayload{
					Member: b,
					Reason: model.MemberReasonOffboarded,
				}, now)
				if err != nil {
					return nil, err
				}
				res.Events = append(res.Events, *ev)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, wrapDBErr(err)
	}
	return res, nil
}

func (s *MySQLStore) GetMe(ctx context.Context, deviceID string) (*MeResult, error) {
	dev, mem, err := s.GetDeviceWithMember(ctx, deviceID)
	if err != nil {
		return nil, err
	}
	kindBot := model.MemberKindBot
	statusActive := model.MemberStatusActive
	bots, err := s.ListMembers(ctx, ListMembersFilter{
		Kind:         &kindBot,
		Status:       &statusActive,
		HostDeviceID: &deviceID,
	})
	if err != nil {
		return nil, err
	}
	latestSeq, err := s.LatestSeq(ctx)
	if err != nil {
		return nil, err
	}
	return &MeResult{
		Member:     *mem,
		Device:     *dev,
		HostedBots: bots,
		LatestSeq:  latestSeq,
	}, nil
}

// ResolveCompanyID looks up web_identities.company_id for memberID, falling back
// to the single web_companies row when exactly one company exists.
func (s *MySQLStore) ResolveCompanyID(ctx context.Context, memberID string) (string, error) {
	var companyID string
	err := s.db.QueryRowContext(ctx, "SELECT company_id FROM web_identities WHERE member_id = ? LIMIT 1", memberID).Scan(&companyID)
	if err == nil {
		return companyID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT id FROM web_companies ORDER BY id LIMIT 2")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(ids) == 1 {
		return ids[0], nil
	}
	return "", sql.ErrNoRows
}

func (s *MySQLStore) GetMember(ctx context.Context, memberID string) (*model.Member, error) {
	m, err := scanMemberRow(s.db.QueryRowContext(ctx, selectMemberSQL+" WHERE id = ?", memberID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, model.NewError(model.CodeNotFound, "Member not found.")
		}
		return nil, wrapDBErr(err)
	}
	return m, nil
}

func (s *MySQLStore) ListMembers(ctx context.Context, filter ListMembersFilter) ([]model.Member, error) {
	var where []string
	var args []any
	if filter.Kind != nil {
		where = append(where, "kind = ?")
		args = append(args, *filter.Kind)
	}
	if filter.Status != nil {
		where = append(where, "status = ?")
		args = append(args, *filter.Status)
	}
	if filter.HostDeviceID != nil {
		where = append(where, "host_device_id = ?")
		args = append(args, *filter.HostDeviceID)
	}

	q := selectMemberSQL
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, wrapDBErr(err)
	}
	defer rows.Close()

	out := []model.Member{}
	for rows.Next() {
		m, err := scanMemberRow(rows)
		if err != nil {
			return nil, wrapDBErr(err)
		}
		out = append(out, *m)
	}
	if err := rows.Err(); err != nil {
		return nil, wrapDBErr(err)
	}
	// Sort in Go to avoid MySQL filesort ERROR 1038 when JSON metadata exceeds sort_buffer_size.
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Time.Equal(out[j].CreatedAt.Time) {
			return out[i].CreatedAt.Time.Before(out[j].CreatedAt.Time)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (s *MySQLStore) UpdateMemberProfile(ctx context.Context, in UpdateMemberProfileInput) (*model.Member, *model.Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, wrapDBErr(err)
	}
	defer rollbackQuietly(tx)
	member, err := scanMemberRow(tx.QueryRowContext(ctx, selectMemberSQL+" WHERE id = ? FOR UPDATE", in.MemberID))
	if err != nil {
		return nil, nil, wrapDBErr(err)
	}
	if member.Kind != model.MemberKindHuman || member.Status != model.MemberStatusActive {
		return nil, nil, model.NewError(model.CodeNotFound, "Member not found.")
	}
	if len(in.Metadata) > 0 || len(in.Look) > 0 {
		merged, err := mergeMetadataObject(member.Metadata, in.Metadata, in.Look)
		if err != nil {
			return nil, nil, err
		}
		member.Metadata = merged
	}
	if in.Handle != nil && *in.Handle != member.Handle {
		if err := model.ValidateHandle(*in.Handle); err != nil {
			return nil, nil, err
		}
		member.Handle = *in.Handle
	}
	member.DisplayName = in.DisplayName
	member.AvatarURL = in.AvatarURL
	now := time.Now().UTC().Truncate(time.Millisecond)
	member.UpdatedAt = model.NewTimestamp(now)
	var metaParam any
	if trimmed := bytes.TrimSpace(member.Metadata); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		metaParam = string(trimmed)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE members SET handle = ?, display_name = ?, avatar_url = ?, metadata = ?, updated_at = ? WHERE id = ?`,
		member.Handle, member.DisplayName, member.AvatarURL, metaParam, now, member.ID); err != nil {
		if isMySQLDupEntry(err) {
			return nil, nil, model.NewError(model.CodeHandleAlreadyTaken, "Handle is already taken.")
		}
		return nil, nil, wrapDBErr(err)
	}
	ev, err := insertEventTx(ctx, tx, model.EventMemberUpdated, nil, &member.ID, nil, model.MemberUpdatedPayload{
		Member: *member, Reason: model.MemberReasonProfileUpdated,
	}, now)
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, wrapDBErr(err)
	}
	return member, ev, nil
}

func (s *MySQLStore) OnboardBot(ctx context.Context, in OnboardBotInput) (*model.Member, *model.Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, wrapDBErr(err)
	}
	defer rollbackQuietly(tx)

	now := time.Now().UTC().Truncate(time.Millisecond)
	ownerID := in.OwnerMemberID
	hostDevID := in.HostDeviceID
	hostLabel := in.HostLabel
	var metaParam any
	if len(in.Metadata) > 0 && string(in.Metadata) != "null" {
		metaParam = string(in.Metadata)
	}

	bot := model.Member{
		ID:            id.NewMemberID(),
		Kind:          model.MemberKindBot,
		Handle:        in.Handle,
		DisplayName:   in.DisplayName,
		AvatarURL:     in.AvatarURL,
		Status:        model.MemberStatusActive,
		OwnerMemberID: &ownerID,
		HostDeviceID:  &hostDevID,
		HostLabel:     &hostLabel,
		Metadata:      normalizeJSON(in.Metadata),
		CreatedAt:     model.NewTimestamp(now),
		UpdatedAt:     model.NewTimestamp(now),
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO members
  (id, kind, handle, display_name, avatar_url, status, owner_member_id, host_device_id, host_label, metadata, created_at, updated_at)
VALUES (?, 'bot', ?, ?, ?, 'active', ?, ?, ?, ?, ?, ?)`,
		bot.ID, bot.Handle, bot.DisplayName, bot.AvatarURL,
		ownerID, hostDevID, hostLabel, metaParam, now, now,
	)
	if err != nil {
		if isMySQLDupEntry(err) {
			return nil, nil, model.NewError(model.CodeHandleAlreadyTaken, "Bot handle is already taken.")
		}
		return nil, nil, wrapDBErr(err)
	}

	ev, err := insertEventTx(ctx, tx, model.EventMemberUpdated, nil, &ownerID, nil, model.MemberUpdatedPayload{
		Member: bot,
		Reason: model.MemberReasonOnboarded,
	}, now)
	if err != nil {
		return nil, nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, wrapDBErr(err)
	}
	return &bot, ev, nil
}

func (s *MySQLStore) UpdateBot(ctx context.Context, in UpdateBotInput) (*model.Member, *model.Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, wrapDBErr(err)
	}
	defer rollbackQuietly(tx)

	bot, err := scanMemberRow(tx.QueryRowContext(ctx, selectMemberSQL+" WHERE id = ? FOR UPDATE", in.BotID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, model.NewError(model.CodeBotNotFound, "Bot not found.")
	}
	if err != nil {
		return nil, nil, wrapDBErr(err)
	}
	if bot.Kind != model.MemberKindBot {
		return nil, nil, model.NewError(model.CodeBotNotFound, "Referenced member is not a bot.")
	}
	if bot.HostDeviceID == nil || *bot.HostDeviceID != in.HostDeviceID {
		return nil, nil, model.NewError(model.CodeBotHostMismatch, "Bot is hosted on a different trusted device.")
	}
	if bot.Status != model.MemberStatusActive {
		return nil, nil, model.NewError(model.CodeBotOffboarded, "Bot has been offboarded.")
	}

	if in.HasDisplayName {
		bot.DisplayName = in.DisplayName
	}
	if in.HasAvatarURL {
		bot.AvatarURL = in.AvatarURL
	}
	if in.HasHostLabel {
		label := in.HostLabel
		bot.HostLabel = &label
	}
	if in.HasMetadata {
		merged, err := mergeMetadataObject(bot.Metadata, in.Metadata, nil)
		if err != nil {
			return nil, nil, err
		}
		bot.Metadata = merged
	}

	var metaParam any
	if trimmed := bytes.TrimSpace(bot.Metadata); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		metaParam = string(trimmed)
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	bot.UpdatedAt = model.NewTimestamp(now)
	if _, err := tx.ExecContext(ctx, `UPDATE members SET display_name = ?, avatar_url = ?, host_label = ?, metadata = ?, updated_at = ? WHERE id = ?`,
		bot.DisplayName, bot.AvatarURL, bot.HostLabel, metaParam, now, bot.ID); err != nil {
		return nil, nil, wrapDBErr(err)
	}

	ev, err := insertEventTx(ctx, tx, model.EventMemberUpdated, nil, bot.OwnerMemberID, nil, model.MemberUpdatedPayload{
		Member: *bot,
		Reason: model.MemberReasonProfileUpdated,
	}, now)
	if err != nil {
		return nil, nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, wrapDBErr(err)
	}
	return bot, ev, nil
}

func (s *MySQLStore) OffboardBot(ctx context.Context, botID, hostDeviceID string) (*model.Member, *model.Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, wrapDBErr(err)
	}
	defer rollbackQuietly(tx)

	bot, err := scanMemberRow(tx.QueryRowContext(ctx, selectMemberSQL+" WHERE id = ? FOR UPDATE", botID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, model.NewError(model.CodeBotNotFound, "Bot not found.")
	}
	if err != nil {
		return nil, nil, wrapDBErr(err)
	}
	if bot.Kind != model.MemberKindBot {
		return nil, nil, model.NewError(model.CodeBotNotFound, "Referenced member is not a bot.")
	}
	if bot.HostDeviceID == nil || *bot.HostDeviceID != hostDeviceID {
		return nil, nil, model.NewError(model.CodeBotHostMismatch, "Bot is hosted on a different trusted device.")
	}

	if bot.Status == model.MemberStatusOffboarded {
		if err := tx.Commit(); err != nil {
			return nil, nil, wrapDBErr(err)
		}
		return bot, nil, nil
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	tsNow := model.NewTimestamp(now)
	if _, err := tx.ExecContext(ctx, "UPDATE members SET status = 'offboarded', offboarded_at = ?, updated_at = ? WHERE id = ?", now, now, botID); err != nil {
		return nil, nil, wrapDBErr(err)
	}
	bot.Status = model.MemberStatusOffboarded
	bot.OffboardedAt = &tsNow
	bot.UpdatedAt = tsNow

	ev, err := insertEventTx(ctx, tx, model.EventMemberUpdated, nil, bot.OwnerMemberID, nil, model.MemberUpdatedPayload{
		Member: *bot,
		Reason: model.MemberReasonOffboarded,
	}, now)
	if err != nil {
		return nil, nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, wrapDBErr(err)
	}
	return bot, ev, nil
}

func (s *MySQLStore) ListConversations(ctx context.Context, visibilityMemberIDs []string, humanMemberID string) ([]model.ConversationSummary, error) {
	if len(visibilityMemberIDs) == 0 {
		return []model.ConversationSummary{}, nil
	}

	ph, args := inClause(visibilityMemberIDs)
	q := fmt.Sprintf(`
SELECT c.id, c.kind, c.name, c.topic, c.dm_key, c.discoverable, c.created_by_member_id,
       c.last_message_id, c.last_message_at, c.created_at, c.updated_at, c.archived_at
FROM conversations c
WHERE EXISTS (
  SELECT 1 FROM conversation_members cm
  WHERE cm.conversation_id = c.id AND cm.member_id IN (%s)
)
ORDER BY COALESCE(c.last_message_at, c.created_at) DESC, c.id DESC`, ph)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, wrapDBErr(err)
	}
	var convs []model.Conversation
	for rows.Next() {
		c, err := scanConversation(rows)
		if err != nil {
			_ = rows.Close()
			return nil, wrapDBErr(err)
		}
		convs = append(convs, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, wrapDBErr(err)
	}
	_ = rows.Close()

	summaries := make([]model.ConversationSummary, 0, len(convs))
	for i := range convs {
		memberIDs, err := loadConversationMemberIDs(ctx, s.db, convs[i].ID)
		if err != nil {
			return nil, err
		}
		convs[i].MemberIDs = memberIDs

		var lastMsg *model.Message
		if convs[i].LastMessageID != nil {
			m, err := scanMessageRow(s.db.QueryRowContext(ctx, selectMessageSQL+" WHERE id = ?", *convs[i].LastMessageID))
			if err == nil {
				lastMsg = m
			} else if !errors.Is(err, sql.ErrNoRows) {
				return nil, wrapDBErr(err)
			}
		}

		var cursor *model.ReadCursor
		rc, err := scanReadCursorRow(s.db.QueryRowContext(ctx, `
SELECT conversation_id, member_id, last_read_message_id, last_read_at, updated_at
FROM read_cursors WHERE conversation_id = ? AND member_id = ?`, convs[i].ID, humanMemberID))
		if err == nil {
			cursor = rc
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, wrapDBErr(err)
		}

		summaries = append(summaries, model.ConversationSummary{
			Conversation: convs[i],
			LastMessage:  lastMsg,
			ReadCursor:   cursor,
		})
	}
	return summaries, nil
}

func (s *MySQLStore) ListDiscoverableChannels(ctx context.Context, humanMemberID, query string) ([]model.PublicChannel, error) {
	needle := "%" + strings.ToLower(strings.TrimSpace(query)) + "%"
	rows, err := s.db.QueryContext(ctx, `
SELECT c.id, c.kind, c.name, c.topic, c.dm_key, c.discoverable, c.created_by_member_id,
       c.last_message_id, c.last_message_at, c.created_at, c.updated_at, c.archived_at,
       (SELECT COUNT(*) FROM conversation_members cm WHERE cm.conversation_id = c.id),
       EXISTS(SELECT 1 FROM conversation_members mine WHERE mine.conversation_id = c.id AND mine.member_id = ?)
FROM conversations c
WHERE c.kind = 'channel' AND c.discoverable = TRUE
  AND (? = '%%' OR LOWER(COALESCE(c.name, '')) LIKE ? OR LOWER(COALESCE(c.topic, '')) LIKE ? OR LOWER(c.id) LIKE ?)
ORDER BY LOWER(c.name), c.id`, humanMemberID, needle, needle, needle, needle)
	if err != nil {
		return nil, wrapDBErr(err)
	}
	defer rows.Close()
	out := []model.PublicChannel{}
	for rows.Next() {
		var item model.PublicChannel
		var name, topic, dmKey, lastMessageID sql.NullString
		var lastMessageAt, archivedAt sql.NullTime
		var createdAt, updatedAt time.Time
		if err := rows.Scan(&item.Conversation.ID, &item.Conversation.Kind, &name, &topic, &dmKey, &item.Conversation.Discoverable,
			&item.Conversation.CreatedByMemberID, &lastMessageID, &lastMessageAt, &createdAt, &updatedAt, &archivedAt, &item.MemberCount, &item.Joined); err != nil {
			return nil, wrapDBErr(err)
		}
		item.Conversation.Name = nullStrPtr(name)
		item.Conversation.Topic = nullStrPtr(topic)
		item.Conversation.DMKey = nullStrPtr(dmKey)
		item.Conversation.LastMessageID = nullStrPtr(lastMessageID)
		item.Conversation.LastMessageAt = nullTimePtr(lastMessageAt)
		item.Conversation.CreatedAt = model.NewTimestamp(createdAt)
		item.Conversation.UpdatedAt = model.NewTimestamp(updatedAt)
		item.Conversation.ArchivedAt = nullTimePtr(archivedAt)
		memberIDs, err := loadConversationMemberIDs(ctx, s.db, item.Conversation.ID)
		if err != nil {
			return nil, err
		}
		item.Conversation.MemberIDs = memberIDs
		out = append(out, item)
	}
	return out, wrapDBErr(rows.Err())
}

func (s *MySQLStore) CreateChannel(ctx context.Context, in CreateChannelInput) (*model.Conversation, *model.Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, wrapDBErr(err)
	}
	defer rollbackQuietly(tx)

	memberIDs := model.DedupStrings(append([]string{in.ActingMemberID}, in.MemberIDs...))
	if err := verifyActiveMembersTx(ctx, tx, memberIDs); err != nil {
		return nil, nil, err
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	name := in.Name
	conv := model.Conversation{
		ID:                id.NewConversationID(),
		Kind:              model.ConversationKindChannel,
		Name:              &name,
		Topic:             in.Topic,
		CreatedByMemberID: in.ActingMemberID,
		Discoverable:      in.Discoverable,
		MemberIDs:         memberIDs,
		CreatedAt:         model.NewTimestamp(now),
		UpdatedAt:         model.NewTimestamp(now),
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO conversations (id, kind, name, topic, dm_key, discoverable, created_by_member_id, created_at, updated_at)
VALUES (?, 'channel', ?, ?, NULL, ?, ?, ?, ?)`,
		conv.ID, conv.Name, conv.Topic, conv.Discoverable, conv.CreatedByMemberID, now, now,
	); err != nil {
		return nil, nil, wrapDBErr(err)
	}

	for _, mid := range memberIDs {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO conversation_members (conversation_id, member_id, joined_at, added_by_member_id)
VALUES (?, ?, ?, ?)`,
			conv.ID, mid, now, in.ActingMemberID,
		); err != nil {
			return nil, nil, wrapDBErr(err)
		}
	}

	actorID := in.ActingMemberID
	convID := conv.ID
	ev, err := insertEventTx(ctx, tx, model.EventConversationCreated, &convID, &actorID, nil, model.ConversationCreatedPayload{
		Conversation:  conv,
		ActorMemberID: actorID,
	}, now)
	if err != nil {
		return nil, nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, wrapDBErr(err)
	}
	return &conv, ev, nil
}

func (s *MySQLStore) GetOrCreateDM(ctx context.Context, actingMemberID, peerMemberID string) (*model.Conversation, bool, *model.Event, error) {
	if actingMemberID == peerMemberID {
		return nil, false, nil, model.NewError(model.CodeInvalidArgument, "Self-DM is not allowed.")
	}

	dmKey := model.CanonicalDMKey(actingMemberID, peerMemberID)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, nil, wrapDBErr(err)
	}
	defer rollbackQuietly(tx)

	existing, err := scanConversation(tx.QueryRowContext(ctx, selectConversationSQL+" WHERE dm_key = ?", dmKey))
	if err == nil {
		mids, err := loadConversationMemberIDs(ctx, tx, existing.ID)
		if err != nil {
			return nil, false, nil, err
		}
		existing.MemberIDs = mids
		if err := tx.Commit(); err != nil {
			return nil, false, nil, wrapDBErr(err)
		}
		return &existing, false, nil, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil, wrapDBErr(err)
	}

	// Verify peer exists and is active.
	peer, err := scanMemberRow(tx.QueryRowContext(ctx, selectMemberSQL+" WHERE id = ?", peerMemberID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil, model.NewError(model.CodeNotFound, "Peer member not found.")
	}
	if err != nil {
		return nil, false, nil, wrapDBErr(err)
	}
	if peer.Status != model.MemberStatusActive {
		return nil, false, nil, model.NewError(model.CodeMemberOffboarded, "Cannot start a DM with an offboarded member.")
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	memberIDs := []string{actingMemberID, peerMemberID}
	conv := model.Conversation{
		ID:                id.NewConversationID(),
		Kind:              model.ConversationKindDM,
		DMKey:             &dmKey,
		CreatedByMemberID: actingMemberID,
		MemberIDs:         memberIDs,
		CreatedAt:         model.NewTimestamp(now),
		UpdatedAt:         model.NewTimestamp(now),
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO conversations (id, kind, name, topic, dm_key, created_by_member_id, created_at, updated_at)
VALUES (?, 'dm', NULL, NULL, ?, ?, ?, ?)`,
		conv.ID, dmKey, actingMemberID, now, now,
	)
	if err != nil {
		if isMySQLDupEntry(err) {
			rollbackQuietly(tx)
			// Concurrent DM creation won; fetch existing.
			c, err2 := scanConversation(s.db.QueryRowContext(ctx, selectConversationSQL+" WHERE dm_key = ?", dmKey))
			if err2 != nil {
				return nil, false, nil, wrapDBErr(err2)
			}
			mids, err2 := loadConversationMemberIDs(ctx, s.db, c.ID)
			if err2 != nil {
				return nil, false, nil, err2
			}
			c.MemberIDs = mids
			return &c, false, nil, nil
		}
		return nil, false, nil, wrapDBErr(err)
	}

	for _, mid := range memberIDs {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO conversation_members (conversation_id, member_id, joined_at, added_by_member_id)
VALUES (?, ?, ?, ?)`,
			conv.ID, mid, now, actingMemberID,
		); err != nil {
			return nil, false, nil, wrapDBErr(err)
		}
	}

	convID := conv.ID
	actorID := actingMemberID
	ev, err := insertEventTx(ctx, tx, model.EventConversationCreated, &convID, &actorID, nil, model.ConversationCreatedPayload{
		Conversation:  conv,
		ActorMemberID: actorID,
	}, now)
	if err != nil {
		return nil, false, nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, false, nil, wrapDBErr(err)
	}
	return &conv, true, ev, nil
}

func (s *MySQLStore) GetConversation(ctx context.Context, convID string, visibilityMemberIDs []string) (*GetConversationResult, error) {
	conv, err := scanConversation(s.db.QueryRowContext(ctx, selectConversationSQL+" WHERE id = ?", convID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.NewError(model.CodeNotFound, "Conversation not found.")
	}
	if err != nil {
		return nil, wrapDBErr(err)
	}

	members, err := loadConversationMembers(ctx, s.db, convID)
	if err != nil {
		return nil, err
	}
	visSet := toSet(visibilityMemberIDs)
	visible := false
	memberIDs := make([]string, 0, len(members))
	for _, m := range members {
		memberIDs = append(memberIDs, m.MemberID)
		if _, ok := visSet[m.MemberID]; ok {
			visible = true
		}
	}
	if !visible {
		return nil, model.NewError(model.CodeNotConversationMember, "Caller is not a member of this conversation.")
	}
	conv.MemberIDs = memberIDs

	cursors, err := loadReadCursors(ctx, s.db, convID)
	if err != nil {
		return nil, err
	}

	return &GetConversationResult{
		Conversation: conv,
		Members:      members,
		ReadCursors:  cursors,
	}, nil
}

func (s *MySQLStore) UpdateConversation(ctx context.Context, in UpdateConversationInput) (*model.Conversation, *model.Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, wrapDBErr(err)
	}
	defer rollbackQuietly(tx)

	conv, err := scanConversation(tx.QueryRowContext(ctx, selectConversationSQL+" WHERE id = ? FOR UPDATE", in.ConversationID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, model.NewError(model.CodeNotFound, "Conversation not found.")
	}
	if err != nil {
		return nil, nil, wrapDBErr(err)
	}
	if err := ensureMemberInConvTx(ctx, tx, in.ConversationID, in.ActingMemberID); err != nil {
		return nil, nil, err
	}
	if conv.Kind == model.ConversationKindDM {
		return nil, nil, model.NewError(model.CodeDMMutationNotAllowed, "DM conversations cannot be modified.")
	}

	if in.HasName {
		n := in.Name
		conv.Name = &n
	}
	if in.HasTopic {
		conv.Topic = in.Topic
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	conv.UpdatedAt = model.NewTimestamp(now)

	if _, err := tx.ExecContext(ctx, "UPDATE conversations SET name = ?, topic = ?, updated_at = ? WHERE id = ?",
		conv.Name, conv.Topic, now, conv.ID,
	); err != nil {
		return nil, nil, wrapDBErr(err)
	}

	mids, err := loadConversationMemberIDs(ctx, tx, conv.ID)
	if err != nil {
		return nil, nil, err
	}
	conv.MemberIDs = mids

	convID := conv.ID
	actorID := in.ActingMemberID
	ev, err := insertEventTx(ctx, tx, model.EventConversationUpdated, &convID, &actorID, nil, model.ConversationUpdatedPayload{
		Conversation:  conv,
		ActorMemberID: actorID,
		Change:        model.ConversationChangeMetadata,
	}, now)
	if err != nil {
		return nil, nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, wrapDBErr(err)
	}
	return &conv, ev, nil
}

func (s *MySQLStore) AddConversationMembers(ctx context.Context, in AddMembersInput) (*model.Conversation, []string, *model.Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, nil, wrapDBErr(err)
	}
	defer rollbackQuietly(tx)

	conv, err := scanConversation(tx.QueryRowContext(ctx, selectConversationSQL+" WHERE id = ? FOR UPDATE", in.ConversationID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil, model.NewError(model.CodeNotFound, "Conversation not found.")
	}
	if err != nil {
		return nil, nil, nil, wrapDBErr(err)
	}
	uniqueIDs := model.DedupStrings(in.MemberIDs)
	selfJoin := conv.Discoverable && len(uniqueIDs) == 1 && uniqueIDs[0] == in.ActingMemberID
	if !selfJoin {
		if err := ensureMemberInConvTx(ctx, tx, in.ConversationID, in.ActingMemberID); err != nil {
			return nil, nil, nil, err
		}
	}
	if conv.Kind == model.ConversationKindDM {
		return nil, nil, nil, model.NewError(model.CodeDMMutationNotAllowed, "Cannot add members to a DM conversation.")
	}

	if err := verifyActiveMembersTx(ctx, tx, uniqueIDs); err != nil {
		return nil, nil, nil, err
	}

	existingIDs, err := loadConversationMemberIDs(ctx, tx, conv.ID)
	if err != nil {
		return nil, nil, nil, err
	}
	existingSet := toSet(existingIDs)

	now := time.Now().UTC().Truncate(time.Millisecond)
	added := []string{}
	for _, mid := range uniqueIDs {
		if _, ok := existingSet[mid]; ok {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO conversation_members (conversation_id, member_id, joined_at, added_by_member_id)
VALUES (?, ?, ?, ?)`,
			conv.ID, mid, now, in.ActingMemberID,
		); err != nil {
			return nil, nil, nil, wrapDBErr(err)
		}
		added = append(added, mid)
		existingIDs = append(existingIDs, mid)
	}
	conv.MemberIDs = existingIDs

	var ev *model.Event
	if len(added) > 0 {
		conv.UpdatedAt = model.NewTimestamp(now)
		if _, err := tx.ExecContext(ctx, "UPDATE conversations SET updated_at = ? WHERE id = ?", now, conv.ID); err != nil {
			return nil, nil, nil, wrapDBErr(err)
		}
		convID := conv.ID
		actorID := in.ActingMemberID
		ev, err = insertEventTx(ctx, tx, model.EventConversationUpdated, &convID, &actorID, nil, model.ConversationUpdatedPayload{
			Conversation:   conv,
			ActorMemberID:  actorID,
			Change:         model.ConversationChangeMemberAdded,
			AddedMemberIDs: added,
		}, now)
		if err != nil {
			return nil, nil, nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, nil, wrapDBErr(err)
	}
	return &conv, added, ev, nil
}

func (s *MySQLStore) RemoveConversationMember(ctx context.Context, in RemoveMemberInput) (*model.Conversation, *model.Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, wrapDBErr(err)
	}
	defer rollbackQuietly(tx)

	conv, err := scanConversation(tx.QueryRowContext(ctx, selectConversationSQL+" WHERE id = ? FOR UPDATE", in.ConversationID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, model.NewError(model.CodeNotFound, "Conversation not found.")
	}
	if err != nil {
		return nil, nil, wrapDBErr(err)
	}
	if err := ensureMemberInConvTx(ctx, tx, in.ConversationID, in.ActingMemberID); err != nil {
		return nil, nil, err
	}
	if conv.Kind == model.ConversationKindDM {
		return nil, nil, model.NewError(model.CodeDMMutationNotAllowed, "Cannot remove members from a DM conversation.")
	}

	res, err := tx.ExecContext(ctx, "DELETE FROM conversation_members WHERE conversation_id = ? AND member_id = ?", conv.ID, in.TargetMemberID)
	if err != nil {
		return nil, nil, wrapDBErr(err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, nil, wrapDBErr(err)
	}
	if affected == 0 {
		return nil, nil, model.NewError(model.CodeNotFound, "Member is not in this conversation.")
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	conv.UpdatedAt = model.NewTimestamp(now)
	if _, err := tx.ExecContext(ctx, "UPDATE conversations SET updated_at = ? WHERE id = ?", now, conv.ID); err != nil {
		return nil, nil, wrapDBErr(err)
	}

	mids, err := loadConversationMemberIDs(ctx, tx, conv.ID)
	if err != nil {
		return nil, nil, err
	}
	conv.MemberIDs = mids

	convID := conv.ID
	actorID := in.ActingMemberID
	targetID := in.TargetMemberID
	ev, err := insertEventTx(ctx, tx, model.EventConversationUpdated, &convID, &actorID, &targetID, model.ConversationUpdatedPayload{
		Conversation:    conv,
		ActorMemberID:   actorID,
		Change:          model.ConversationChangeMemberRemoved,
		RemovedMemberID: &targetID,
	}, now)
	if err != nil {
		return nil, nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, wrapDBErr(err)
	}
	return &conv, ev, nil
}

func (s *MySQLStore) ListMessages(ctx context.Context, in ListMessagesInput) ([]model.Message, bool, error) {
	if err := s.verifyConvVisible(ctx, in.ConversationID, in.VisibilityMemberIDs); err != nil {
		return nil, false, err
	}

	if in.RootID != nil {
		var exists string
		err := s.db.QueryRowContext(ctx, "SELECT id FROM messages WHERE id = ? AND conversation_id = ?", *in.RootID, in.ConversationID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, model.NewError(model.CodeNotFound, "Root message not found in conversation.")
		}
		if err != nil {
			return nil, false, wrapDBErr(err)
		}
	}

	var conds []string
	var args []any
	conds = append(conds, "conversation_id = ?")
	args = append(args, in.ConversationID)
	if in.RootID == nil {
		conds = append(conds, "root_id IS NULL")
	} else {
		conds = append(conds, "root_id = ?")
		args = append(args, *in.RootID)
	}

	descending := true
	if in.BeforeID != nil {
		anchorTime, err := s.messageCreatedAt(ctx, in.ConversationID, *in.BeforeID)
		if err != nil {
			return nil, false, err
		}
		conds = append(conds, "(created_at < ? OR (created_at = ? AND id < ?))")
		args = append(args, anchorTime, anchorTime, *in.BeforeID)
		descending = true
	} else if in.AfterID != nil {
		anchorTime, err := s.messageCreatedAt(ctx, in.ConversationID, *in.AfterID)
		if err != nil {
			return nil, false, err
		}
		conds = append(conds, "(created_at > ? OR (created_at = ? AND id > ?))")
		args = append(args, anchorTime, anchorTime, *in.AfterID)
		descending = false
	}

	orderClause := "ORDER BY created_at DESC, id DESC"
	if !descending {
		orderClause = "ORDER BY created_at ASC, id ASC"
	}

	q := selectMessageSQL + " WHERE " + strings.Join(conds, " AND ") + " " + orderClause + " LIMIT ?"
	args = append(args, in.Limit+1)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, false, wrapDBErr(err)
	}
	defer rows.Close()

	msgs := []model.Message{}
	for rows.Next() {
		m, err := scanMessageRow(rows)
		if err != nil {
			return nil, false, wrapDBErr(err)
		}
		msgs = append(msgs, *m)
	}
	if err := rows.Err(); err != nil {
		return nil, false, wrapDBErr(err)
	}

	hasMore := len(msgs) > in.Limit
	if hasMore {
		msgs = msgs[:in.Limit]
	}
	if descending {
		for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
			msgs[i], msgs[j] = msgs[j], msgs[i]
		}
	}
	return msgs, hasMore, nil
}

func (s *MySQLStore) SendMessage(ctx context.Context, in SendMessageInput) (*model.Message, bool, *model.Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, nil, wrapDBErr(err)
	}
	defer rollbackQuietly(tx)

	conv, err := scanConversation(tx.QueryRowContext(ctx, selectConversationSQL+" WHERE id = ? FOR UPDATE", in.ConversationID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil, model.NewError(model.CodeNotFound, "Conversation not found.")
	}
	if err != nil {
		return nil, false, nil, wrapDBErr(err)
	}
	if err := ensureMemberInConvTx(ctx, tx, in.ConversationID, in.SenderMemberID); err != nil {
		return nil, false, nil, err
	}

	// Idempotency check.
	existing, err := scanMessageRow(tx.QueryRowContext(ctx,
		selectMessageSQL+" WHERE conversation_id = ? AND sender_member_id = ? AND client_msg_id = ?",
		in.ConversationID, in.SenderMemberID, in.ClientMsgID,
	))
	if err == nil {
		if existing.Body == in.Body && equalStrPtr(existing.RootID, in.RootID) {
			if err := tx.Commit(); err != nil {
				return nil, false, nil, wrapDBErr(err)
			}
			return existing, false, nil, nil
		}
		return nil, false, nil, model.NewError(model.CodeIdempotencyConflict, "client_msg_id was reused with a different body or root_id.")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil, wrapDBErr(err)
	}

	// DM offboarded peer guard.
	if conv.Kind == model.ConversationKindDM {
		var offboardedCount int
		err := tx.QueryRowContext(ctx, `
SELECT COUNT(*) FROM conversation_members cm
JOIN members m ON m.id = cm.member_id
WHERE cm.conversation_id = ? AND cm.member_id <> ? AND m.status = 'offboarded'`,
			conv.ID, in.SenderMemberID,
		).Scan(&offboardedCount)
		if err != nil {
			return nil, false, nil, wrapDBErr(err)
		}
		if offboardedCount > 0 {
			return nil, false, nil, model.NewError(model.CodeMemberOffboarded, "Cannot send message in DM with an offboarded member.")
		}
	}

	// Validate root_id if provided.
	if in.RootID != nil {
		parent, err := scanMessageRow(tx.QueryRowContext(ctx, selectMessageSQL+" WHERE id = ? AND conversation_id = ? FOR UPDATE", *in.RootID, conv.ID))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil, model.NewError(model.CodeNotFound, "Parent root_id message not found in conversation.")
		}
		if err != nil {
			return nil, false, nil, wrapDBErr(err)
		}
		if parent.RootID != nil {
			return nil, false, nil, model.NewError(model.CodeInvalidArgument, "Nested thread replies are not allowed; root_id must reference a top-level message.")
		}
	}

	// Validate mentions belong to conversation.
	mentions := model.DedupStrings(in.Mentions)
	if len(mentions) > 0 {
		mids, err := loadConversationMemberIDs(ctx, tx, conv.ID)
		if err != nil {
			return nil, false, nil, err
		}
		memberSet := toSet(mids)
		for _, mID := range mentions {
			if _, ok := memberSet[mID]; !ok {
				return nil, false, nil, model.NewError(model.CodeInvalidArgument, fmt.Sprintf("Mentioned member %q is not in this conversation.", mID))
			}
		}
	}

	mentionsJSON, err := json.Marshal(mentions)
	if err != nil {
		return nil, false, nil, wrapDBErr(err)
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	msg := model.Message{
		ID:             id.NewMessageID(),
		ConversationID: conv.ID,
		SenderMemberID: in.SenderMemberID,
		SenderDeviceID: in.SenderDeviceID,
		ClientMsgID:    in.ClientMsgID,
		RootID:         in.RootID,
		Body:           in.Body,
		Mentions:       mentions,
		ReplyCount:     0,
		CreatedAt:      model.NewTimestamp(now),
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO messages
  (id, conversation_id, sender_member_id, sender_device_id, client_msg_id, root_id, body, mentions, reply_count, last_reply_at, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, NULL, ?)`,
		msg.ID, msg.ConversationID, msg.SenderMemberID, msg.SenderDeviceID,
		msg.ClientMsgID, msg.RootID, msg.Body, string(mentionsJSON), now,
	)
	if err != nil {
		return nil, false, nil, wrapDBErr(err)
	}

	if in.RootID != nil {
		if _, err := tx.ExecContext(ctx, `
UPDATE messages SET reply_count = reply_count + 1, last_reply_at = ? WHERE id = ?`,
			now, *in.RootID,
		); err != nil {
			return nil, false, nil, wrapDBErr(err)
		}
	}

	if _, err := tx.ExecContext(ctx, `
UPDATE conversations SET last_message_id = ?, last_message_at = ?, updated_at = ? WHERE id = ?`,
		msg.ID, now, now, conv.ID,
	); err != nil {
		return nil, false, nil, wrapDBErr(err)
	}

	convID := conv.ID
	actorID := in.SenderMemberID
	ev, err := insertEventTx(ctx, tx, model.EventMessageCreated, &convID, &actorID, nil, model.MessageCreatedPayload{
		Message: msg,
	}, now)
	if err != nil {
		return nil, false, nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, false, nil, wrapDBErr(err)
	}
	return &msg, true, ev, nil
}

// ImportMessages atomically imports historical messages preserving caller-supplied
// created_at timestamps (UTC, truncated to milliseconds) without emitting events.
func (s *MySQLStore) ImportMessages(ctx context.Context, convID string, items []ImportMessageItem) ([]ImportMessageResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, wrapDBErr(err)
	}
	defer rollbackQuietly(tx)

	conv, err := scanConversation(tx.QueryRowContext(ctx, selectConversationSQL+" WHERE id = ? FOR UPDATE", convID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.NewError(model.CodeNotFound, "Conversation not found.")
	}
	if err != nil {
		return nil, wrapDBErr(err)
	}

	mids, err := loadConversationMemberIDs(ctx, tx, conv.ID)
	if err != nil {
		return nil, err
	}
	memberSet := toSet(mids)

	results := make([]ImportMessageResult, 0, len(items))
	for _, item := range items {
		if _, ok := memberSet[item.SenderMemberID]; !ok {
			return nil, model.NewError(model.CodeNotConversationMember, "Acting member is not a member of this conversation.")
		}

		existing, err := scanMessageRow(tx.QueryRowContext(ctx,
			selectMessageSQL+" WHERE conversation_id = ? AND sender_member_id = ? AND client_msg_id = ?",
			conv.ID, item.SenderMemberID, item.ClientMsgID,
		))
		if err == nil {
			if existing.Body == item.Body && equalStrPtr(existing.RootID, item.RootID) {
				results = append(results, ImportMessageResult{
					ClientMsgID: item.ClientMsgID,
					MessageID:   existing.ID,
					Status:      "existing",
				})
				continue
			}
			return nil, model.NewError(model.CodeIdempotencyConflict, "client_msg_id was reused with a different body or root_id.")
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, wrapDBErr(err)
		}

		if item.RootID != nil {
			parent, err := scanMessageRow(tx.QueryRowContext(ctx, selectMessageSQL+" WHERE id = ? AND conversation_id = ? FOR UPDATE", *item.RootID, conv.ID))
			if errors.Is(err, sql.ErrNoRows) {
				return nil, model.NewError(model.CodeNotFound, "Parent root_id message not found in conversation.")
			}
			if err != nil {
				return nil, wrapDBErr(err)
			}
			if parent.RootID != nil {
				return nil, model.NewError(model.CodeInvalidArgument, "Nested thread replies are not allowed; root_id must reference a top-level message.")
			}
		}

		mentions := model.DedupStrings(item.Mentions)
		for _, mID := range mentions {
			if _, ok := memberSet[mID]; !ok {
				return nil, model.NewError(model.CodeInvalidArgument, fmt.Sprintf("Mentioned member %q is not in this conversation.", mID))
			}
		}
		mentionsJSON, err := json.Marshal(mentions)
		if err != nil {
			return nil, wrapDBErr(err)
		}

		createdAt := item.CreatedAt.UTC().Truncate(time.Millisecond)
		msgID := id.NewMessageID()
		if _, err := tx.ExecContext(ctx, `
INSERT INTO messages
  (id, conversation_id, sender_member_id, sender_device_id, client_msg_id, root_id, body, mentions, reply_count, last_reply_at, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, NULL, ?)`,
			msgID, conv.ID, item.SenderMemberID, item.SenderDeviceID,
			item.ClientMsgID, item.RootID, item.Body, string(mentionsJSON), createdAt,
		); err != nil {
			return nil, wrapDBErr(err)
		}

		if item.RootID != nil {
			if _, err := tx.ExecContext(ctx, `
UPDATE messages
SET reply_count = reply_count + 1,
    last_reply_at = CASE WHEN last_reply_at IS NULL OR ? > last_reply_at THEN ? ELSE last_reply_at END
WHERE id = ?`,
				createdAt, createdAt, *item.RootID,
			); err != nil {
				return nil, wrapDBErr(err)
			}
		}

		if _, err := tx.ExecContext(ctx, `
UPDATE conversations
SET last_message_id = ?, last_message_at = ?
WHERE id = ?
  AND (last_message_at IS NULL OR ? > last_message_at OR (? = last_message_at AND ? > last_message_id))`,
			msgID, createdAt, conv.ID, createdAt, createdAt, msgID,
		); err != nil {
			return nil, wrapDBErr(err)
		}

		results = append(results, ImportMessageResult{
			ClientMsgID: item.ClientMsgID,
			MessageID:   msgID,
			Status:      "created",
		})
	}

	if err := tx.Commit(); err != nil {
		return nil, wrapDBErr(err)
	}
	return results, nil
}

func (s *MySQLStore) MarkRead(ctx context.Context, in MarkReadInput) (*model.ReadCursor, *model.Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, wrapDBErr(err)
	}
	defer rollbackQuietly(tx)

	if _, err := scanConversation(tx.QueryRowContext(ctx, selectConversationSQL+" WHERE id = ?", in.ConversationID)); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, model.NewError(model.CodeNotFound, "Conversation not found.")
		}
		return nil, nil, wrapDBErr(err)
	}
	if err := ensureMemberInConvTx(ctx, tx, in.ConversationID, in.ActingMemberID); err != nil {
		return nil, nil, err
	}

	targetMsg, err := scanMessageRow(tx.QueryRowContext(ctx, selectMessageSQL+" WHERE id = ? AND conversation_id = ?", in.LastReadMessageID, in.ConversationID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, model.NewError(model.CodeNotFound, "Message not found in conversation.")
	}
	if err != nil {
		return nil, nil, wrapDBErr(err)
	}

	existing, err := scanReadCursorRow(tx.QueryRowContext(ctx, `
SELECT conversation_id, member_id, last_read_message_id, last_read_at, updated_at
FROM read_cursors WHERE conversation_id = ? AND member_id = ? FOR UPDATE`,
		in.ConversationID, in.ActingMemberID,
	))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, nil, wrapDBErr(err)
	}

	if existing != nil && existing.LastReadMessageID != nil {
		curMsg, err := scanMessageRow(tx.QueryRowContext(ctx, selectMessageSQL+" WHERE id = ? AND conversation_id = ?", *existing.LastReadMessageID, in.ConversationID))
		if err == nil {
			if curMsg.CreatedAt.Time.After(targetMsg.CreatedAt.Time) ||
				(curMsg.CreatedAt.Time.Equal(targetMsg.CreatedAt.Time) && curMsg.ID >= targetMsg.ID) {
				if err := tx.Commit(); err != nil {
					return nil, nil, wrapDBErr(err)
				}
				return existing, nil, nil
			}
		}
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	msgIDCopy := targetMsg.ID
	cursor := model.ReadCursor{
		ConversationID:    in.ConversationID,
		MemberID:          in.ActingMemberID,
		LastReadMessageID: &msgIDCopy,
		LastReadAt:        model.NewTimestamp(now),
		UpdatedAt:         model.NewTimestamp(now),
	}

	if existing == nil {
		_, err = tx.ExecContext(ctx, `
INSERT INTO read_cursors (conversation_id, member_id, last_read_message_id, last_read_at, updated_at)
VALUES (?, ?, ?, ?, ?)`,
			cursor.ConversationID, cursor.MemberID, targetMsg.ID, now, now,
		)
	} else {
		_, err = tx.ExecContext(ctx, `
UPDATE read_cursors SET last_read_message_id = ?, last_read_at = ?, updated_at = ?
WHERE conversation_id = ? AND member_id = ?`,
			targetMsg.ID, now, now, cursor.ConversationID, cursor.MemberID,
		)
	}
	if err != nil {
		return nil, nil, wrapDBErr(err)
	}

	convID := in.ConversationID
	actorID := in.ActingMemberID
	ev, err := insertEventTx(ctx, tx, model.EventReadUpdated, &convID, &actorID, nil, model.ReadUpdatedPayload{
		ReadCursor: cursor,
	}, now)
	if err != nil {
		return nil, nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, wrapDBErr(err)
	}
	return &cursor, ev, nil
}

func (s *MySQLStore) ListVisibleEvents(ctx context.Context, visibilityMemberIDs []string, afterSeq uint64, limit int) (*ListEventsResult, error) {
	latestSeq, err := s.LatestSeq(ctx)
	if err != nil {
		return nil, err
	}

	var (
		q    string
		args []any
	)
	if len(visibilityMemberIDs) == 0 {
		q = `
SELECT e.seq, e.event_id, e.type, e.conversation_id, e.actor_member_id, e.affected_member_id, e.payload, e.occurred_at
FROM events e
WHERE e.seq > ? AND e.type = 'member.updated'
ORDER BY e.seq ASC
LIMIT ?`
		args = []any{afterSeq, limit + 1}
	} else {
		ph, visArgs := inClause(visibilityMemberIDs)
		q = fmt.Sprintf(`
SELECT e.seq, e.event_id, e.type, e.conversation_id, e.actor_member_id, e.affected_member_id, e.payload, e.occurred_at
FROM events e
WHERE e.seq > ?
  AND (
    e.type = 'member.updated'
    OR e.affected_member_id IN (%s)
    OR EXISTS (
      SELECT 1 FROM conversation_members cm
      WHERE cm.conversation_id = e.conversation_id
        AND cm.member_id IN (%s)
    )
  )
ORDER BY e.seq ASC
LIMIT ?`, ph, ph)
		args = append(args, afterSeq)
		args = append(args, visArgs...)
		args = append(args, visArgs...)
		args = append(args, limit+1)
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, wrapDBErr(err)
	}
	defer rows.Close()

	events := []model.Event{}
	for rows.Next() {
		ev, err := scanEventRow(rows)
		if err != nil {
			return nil, wrapDBErr(err)
		}
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, wrapDBErr(err)
	}

	hasMore := len(events) > limit
	if hasMore {
		events = events[:limit]
	}

	var nextSeq uint64
	if len(events) > 0 {
		nextSeq = events[len(events)-1].Seq
	} else {
		nextSeq = max(afterSeq, latestSeq)
	}

	return &ListEventsResult{
		Events:    events,
		NextSeq:   nextSeq,
		LatestSeq: latestSeq,
		HasMore:   hasMore,
	}, nil
}

func (s *MySQLStore) IsEventVisibleToDevice(ctx context.Context, deviceID string, ev model.Event) (bool, error) {
	if ev.Type == model.EventMemberUpdated {
		return true, nil
	}
	vis, err := s.GetVisibilityMemberIDs(ctx, deviceID)
	if err != nil {
		return false, err
	}
	if ev.AffectedMemberID != nil {
		for _, id := range vis {
			if id == *ev.AffectedMemberID {
				return true, nil
			}
		}
	}
	if ev.ConversationID == nil || len(vis) == 0 {
		return false, nil
	}
	ph, visArgs := inClause(vis)
	args := append([]any{*ev.ConversationID}, visArgs...)
	var exists int
	err = s.db.QueryRowContext(ctx,
		fmt.Sprintf("SELECT 1 FROM conversation_members WHERE conversation_id = ? AND member_id IN (%s) LIMIT 1", ph),
		args...,
	).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, wrapDBErr(err)
	}
	return true, nil
}

func (s *MySQLStore) GetIdempotencyRecord(ctx context.Context, deviceID, method, path, key string) (*IdempotencyRecord, error) {
	var (
		rec  IdempotencyRecord
		body string
	)
	err := s.db.QueryRowContext(ctx, `
SELECT device_id, method, path, idempotency_key, request_hash, status_code, response_body, created_at, expires_at
FROM idempotency_keys
WHERE device_id = ? AND method = ? AND path = ? AND idempotency_key = ? AND expires_at > ?`,
		deviceID, method, path, key, time.Now().UTC().Truncate(time.Millisecond),
	).Scan(&rec.DeviceID, &rec.Method, &rec.Path, &rec.IdempotencyKey, &rec.RequestHash, &rec.StatusCode, &body, &rec.CreatedAt, &rec.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, wrapDBErr(err)
	}
	rec.ResponseBody = []byte(body)
	return &rec, nil
}

func (s *MySQLStore) SaveIdempotencyRecord(ctx context.Context, rec IdempotencyRecord) error {
	now := time.Now().UTC().Truncate(time.Millisecond)
	exp := rec.ExpiresAt.UTC().Truncate(time.Millisecond)
	_, err := s.db.ExecContext(ctx, `
INSERT INTO idempotency_keys
  (device_id, method, path, idempotency_key, request_hash, status_code, response_body, created_at, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON DUPLICATE KEY UPDATE
  request_hash = IF(expires_at <= VALUES(created_at), VALUES(request_hash), request_hash),
  status_code = IF(expires_at <= VALUES(created_at), VALUES(status_code), status_code),
  response_body = IF(expires_at <= VALUES(created_at), VALUES(response_body), response_body),
  created_at = IF(expires_at <= VALUES(created_at), VALUES(created_at), created_at),
  expires_at = IF(expires_at <= VALUES(created_at), VALUES(expires_at), expires_at)`,
		rec.DeviceID, rec.Method, rec.Path, rec.IdempotencyKey,
		rec.RequestHash, rec.StatusCode, string(rec.ResponseBody), now, exp,
	)
	if err != nil {
		return wrapDBErr(err)
	}
	return nil
}

// --- SQL helper functions ---

const selectMemberSQL = `
SELECT id, kind, handle, display_name, avatar_url, status,
       owner_member_id, host_device_id, host_label, metadata,
       created_at, updated_at, offboarded_at
FROM members`

const selectConversationSQL = `
SELECT id, kind, name, topic, dm_key, discoverable, created_by_member_id,
       last_message_id, last_message_at, created_at, updated_at, archived_at
FROM conversations`

const selectMessageSQL = `
SELECT id, conversation_id, sender_member_id, sender_device_id, client_msg_id,
       root_id, body, mentions, reply_count, last_reply_at, created_at
FROM messages`

type rowScanner interface {
	Scan(dest ...any) error
}

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func scanMemberRow(r rowScanner) (*model.Member, error) {
	var (
		m                     model.Member
		avatar, owner, hostID sql.NullString
		hostLabel             sql.NullString
		meta                  []byte
		created, updated      time.Time
		offboarded            sql.NullTime
	)
	err := r.Scan(
		&m.ID, &m.Kind, &m.Handle, &m.DisplayName, &avatar, &m.Status,
		&owner, &hostID, &hostLabel, &meta,
		&created, &updated, &offboarded,
	)
	if err != nil {
		return nil, err
	}
	m.AvatarURL = nullStrPtr(avatar)
	m.OwnerMemberID = nullStrPtr(owner)
	m.HostDeviceID = nullStrPtr(hostID)
	m.HostLabel = nullStrPtr(hostLabel)
	m.Metadata = normalizeJSON(meta)
	m.CreatedAt = model.NewTimestamp(created)
	m.UpdatedAt = model.NewTimestamp(updated)
	m.OffboardedAt = nullTimePtr(offboarded)
	return &m, nil
}

func scanEnrollmentCode(r rowScanner) (model.EnrollmentCode, error) {
	var (
		c                           model.EnrollmentCode
		target, handle, displayName sql.NullString
		consumedBy                  sql.NullString
		exp, created                time.Time
		consumedAt, revokedAt       sql.NullTime
	)
	err := r.Scan(
		&c.ID, &c.CodeHash, &c.Mode, &target, &handle, &displayName, &c.IssuedBy,
		&exp, &consumedAt, &consumedBy, &revokedAt, &created,
	)
	if err != nil {
		return c, err
	}
	c.TargetMemberID = nullStrPtr(target)
	c.NewHandle = nullStrPtr(handle)
	c.NewDisplayName = nullStrPtr(displayName)
	c.ExpiresAt = model.NewTimestamp(exp)
	c.ConsumedAt = nullTimePtr(consumedAt)
	c.ConsumedByDeviceID = nullStrPtr(consumedBy)
	c.RevokedAt = nullTimePtr(revokedAt)
	c.CreatedAt = model.NewTimestamp(created)
	return c, nil
}

func scanDevice(r rowScanner) (model.TrustedDevice, error) {
	var (
		d                   model.TrustedDevice
		enrolledVia         sql.NullString
		lastSeen, revokedAt sql.NullTime
		created             time.Time
	)
	err := r.Scan(
		&d.ID, &d.MemberID, &d.DeviceLabel, &d.Platform, &d.PublicKey, &d.Status,
		&enrolledVia, &lastSeen, &created, &revokedAt,
	)
	if err != nil {
		return d, err
	}
	d.EnrolledViaCodeID = nullStrPtr(enrolledVia)
	d.LastSeenAt = nullTimePtr(lastSeen)
	d.CreatedAt = model.NewTimestamp(created)
	d.RevokedAt = nullTimePtr(revokedAt)
	return d, nil
}

func scanConversation(r rowScanner) (model.Conversation, error) {
	var (
		c                     model.Conversation
		name, topic, dmKey    sql.NullString
		lastMsgID             sql.NullString
		lastMsgAt, archivedAt sql.NullTime
		createdAt, updatedAt  time.Time
	)
	err := r.Scan(
		&c.ID, &c.Kind, &name, &topic, &dmKey, &c.Discoverable, &c.CreatedByMemberID,
		&lastMsgID, &lastMsgAt, &createdAt, &updatedAt, &archivedAt,
	)
	if err != nil {
		return c, err
	}
	c.Name = nullStrPtr(name)
	c.Topic = nullStrPtr(topic)
	c.DMKey = nullStrPtr(dmKey)
	c.LastMessageID = nullStrPtr(lastMsgID)
	c.LastMessageAt = nullTimePtr(lastMsgAt)
	c.CreatedAt = model.NewTimestamp(createdAt)
	c.UpdatedAt = model.NewTimestamp(updatedAt)
	c.ArchivedAt = nullTimePtr(archivedAt)
	c.MemberIDs = []string{}
	return c, nil
}

func scanMessageRow(r rowScanner) (*model.Message, error) {
	var (
		m            model.Message
		rootID       sql.NullString
		senderDevice sql.NullString
		mentionsRaw  []byte
		lastReplyAt  sql.NullTime
		createdAt    time.Time
	)
	err := r.Scan(
		&m.ID, &m.ConversationID, &m.SenderMemberID, &senderDevice, &m.ClientMsgID,
		&rootID, &m.Body, &mentionsRaw, &m.ReplyCount, &lastReplyAt, &createdAt,
	)
	if err != nil {
		return nil, err
	}
	m.SenderDeviceID = senderDevice.String
	m.RootID = nullStrPtr(rootID)
	m.Mentions = []string{}
	if len(mentionsRaw) > 0 {
		_ = json.Unmarshal(mentionsRaw, &m.Mentions)
		if m.Mentions == nil {
			m.Mentions = []string{}
		}
	}
	m.LastReplyAt = nullTimePtr(lastReplyAt)
	m.CreatedAt = model.NewTimestamp(createdAt)
	return &m, nil
}

func scanReadCursorRow(r rowScanner) (*model.ReadCursor, error) {
	var (
		rc                model.ReadCursor
		lastMsgID         sql.NullString
		lastRead, updated time.Time
	)
	err := r.Scan(&rc.ConversationID, &rc.MemberID, &lastMsgID, &lastRead, &updated)
	if err != nil {
		return nil, err
	}
	rc.LastReadMessageID = nullStrPtr(lastMsgID)
	rc.LastReadAt = model.NewTimestamp(lastRead)
	rc.UpdatedAt = model.NewTimestamp(updated)
	return &rc, nil
}

func scanEventRow(r rowScanner) (model.Event, error) {
	var (
		ev                        model.Event
		convID, actorID, affected sql.NullString
		payload                   []byte
		occurred                  time.Time
	)
	err := r.Scan(&ev.Seq, &ev.EventID, &ev.Type, &convID, &actorID, &affected, &payload, &occurred)
	if err != nil {
		return ev, err
	}
	ev.ConversationID = nullStrPtr(convID)
	ev.ActorMemberID = nullStrPtr(actorID)
	ev.AffectedMemberID = nullStrPtr(affected)
	ev.Payload = append(json.RawMessage(nil), payload...)
	ev.OccurredAt = model.NewTimestamp(occurred)
	return ev, nil
}

func loadConversationMemberIDs(ctx context.Context, q queryer, convID string) ([]string, error) {
	rows, err := q.QueryContext(ctx, "SELECT member_id FROM conversation_members WHERE conversation_id = ? ORDER BY joined_at ASC, member_id ASC", convID)
	if err != nil {
		return nil, wrapDBErr(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var mid string
		if err := rows.Scan(&mid); err != nil {
			return nil, wrapDBErr(err)
		}
		out = append(out, mid)
	}
	return out, wrapDBErr(rows.Err())
}

func loadConversationMembers(ctx context.Context, q queryer, convID string) ([]model.ConversationMember, error) {
	rows, err := q.QueryContext(ctx, `
SELECT conversation_id, member_id, joined_at, added_by_member_id
FROM conversation_members WHERE conversation_id = ?
ORDER BY joined_at ASC, member_id ASC`, convID)
	if err != nil {
		return nil, wrapDBErr(err)
	}
	defer rows.Close()
	out := []model.ConversationMember{}
	for rows.Next() {
		var cm model.ConversationMember
		var joined time.Time
		if err := rows.Scan(&cm.ConversationID, &cm.MemberID, &joined, &cm.AddedByMemberID); err != nil {
			return nil, wrapDBErr(err)
		}
		cm.JoinedAt = model.NewTimestamp(joined)
		out = append(out, cm)
	}
	return out, wrapDBErr(rows.Err())
}

func loadReadCursors(ctx context.Context, q queryer, convID string) ([]model.ReadCursor, error) {
	rows, err := q.QueryContext(ctx, `
SELECT conversation_id, member_id, last_read_message_id, last_read_at, updated_at
FROM read_cursors WHERE conversation_id = ? ORDER BY member_id ASC`, convID)
	if err != nil {
		return nil, wrapDBErr(err)
	}
	defer rows.Close()
	out := []model.ReadCursor{}
	for rows.Next() {
		rc, err := scanReadCursorRow(rows)
		if err != nil {
			return nil, wrapDBErr(err)
		}
		out = append(out, *rc)
	}
	return out, wrapDBErr(rows.Err())
}

func verifyActiveMembersTx(ctx context.Context, tx *sql.Tx, memberIDs []string) error {
	if len(memberIDs) == 0 {
		return nil
	}
	ph, args := inClause(memberIDs)
	rows, err := tx.QueryContext(ctx, fmt.Sprintf("SELECT id, status FROM members WHERE id IN (%s)", ph), args...)
	if err != nil {
		return wrapDBErr(err)
	}
	defer rows.Close()

	statuses := make(map[string]model.MemberStatus, len(memberIDs))
	for rows.Next() {
		var mid string
		var st model.MemberStatus
		if err := rows.Scan(&mid, &st); err != nil {
			return wrapDBErr(err)
		}
		statuses[mid] = st
	}
	if err := rows.Err(); err != nil {
		return wrapDBErr(err)
	}

	for _, mid := range memberIDs {
		st, ok := statuses[mid]
		if !ok {
			return model.NewError(model.CodeNotFound, fmt.Sprintf("Member %q not found.", mid))
		}
		if st != model.MemberStatusActive {
			return model.NewError(model.CodeMemberOffboarded, fmt.Sprintf("Member %q is offboarded.", mid))
		}
	}
	return nil
}

func ensureMemberInConvTx(ctx context.Context, tx *sql.Tx, convID, memberID string) error {
	var exists int
	err := tx.QueryRowContext(ctx, "SELECT 1 FROM conversation_members WHERE conversation_id = ? AND member_id = ?", convID, memberID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return model.NewError(model.CodeNotConversationMember, "Acting member is not a member of this conversation.")
	}
	if err != nil {
		return wrapDBErr(err)
	}
	return nil
}

func (s *MySQLStore) verifyConvVisible(ctx context.Context, convID string, vis []string) error {
	var exists int
	err := s.db.QueryRowContext(ctx, "SELECT 1 FROM conversations WHERE id = ?", convID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return model.NewError(model.CodeNotFound, "Conversation not found.")
	}
	if err != nil {
		return wrapDBErr(err)
	}
	if len(vis) == 0 {
		return model.NewError(model.CodeNotConversationMember, "Caller is not a member of this conversation.")
	}
	ph, visArgs := inClause(vis)
	args := append([]any{convID}, visArgs...)
	err = s.db.QueryRowContext(ctx,
		fmt.Sprintf("SELECT 1 FROM conversation_members WHERE conversation_id = ? AND member_id IN (%s) LIMIT 1", ph),
		args...,
	).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return model.NewError(model.CodeNotConversationMember, "Caller is not a member of this conversation.")
	}
	if err != nil {
		return wrapDBErr(err)
	}
	return nil
}

func (s *MySQLStore) messageCreatedAt(ctx context.Context, convID, msgID string) (time.Time, error) {
	var created time.Time
	err := s.db.QueryRowContext(ctx, "SELECT created_at FROM messages WHERE id = ? AND conversation_id = ?", msgID, convID).Scan(&created)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, model.NewError(model.CodeNotFound, "Anchor message not found in conversation.")
	}
	if err != nil {
		return time.Time{}, wrapDBErr(err)
	}
	return created, nil
}

func insertEventTx(
	ctx context.Context,
	tx *sql.Tx,
	evType model.EventType,
	convID *string,
	actorID *string,
	affectedID *string,
	payload any,
	occurred time.Time,
) (*model.Event, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, model.WrapError(model.CodeInternalError, "Failed to encode event payload.", err)
	}
	evID := id.NewEventID()
	res, err := tx.ExecContext(ctx, `
INSERT INTO events (event_id, type, conversation_id, actor_member_id, affected_member_id, payload, occurred_at)
VALUES (?, ?, ?, ?, ?, ?, ?)`,
		evID, evType, convID, actorID, affectedID, string(raw), occurred,
	)
	if err != nil {
		return nil, wrapDBErr(err)
	}
	seqID, err := res.LastInsertId()
	if err != nil {
		return nil, wrapDBErr(err)
	}
	return &model.Event{
		Seq:              uint64(seqID),
		EventID:          evID,
		Type:             evType,
		ConversationID:   convID,
		ActorMemberID:    actorID,
		AffectedMemberID: affectedID,
		OccurredAt:       model.NewTimestamp(occurred),
		Payload:          raw,
	}, nil
}

func inClause(items []string) (string, []any) {
	ph := make([]string, len(items))
	args := make([]any, len(items))
	for i, v := range items {
		ph[i] = "?"
		args[i] = v
	}
	return strings.Join(ph, ","), args
}

func toSet(items []string) map[string]struct{} {
	s := make(map[string]struct{}, len(items))
	for _, v := range items {
		s[v] = struct{}{}
	}
	return s
}

func nullStrPtr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}

func nullTimePtr(nt sql.NullTime) *model.Timestamp {
	if !nt.Valid {
		return nil
	}
	ts := model.NewTimestamp(nt.Time)
	return &ts
}

func normalizeJSON(b []byte) json.RawMessage {
	trimmed := strings.TrimSpace(string(b))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	return json.RawMessage(trimmed)
}

// mergeMetadataObject merges an optional JSON object patch (RFC 7396 semantics
// at the top level: null values remove keys) and an optional look object into
// existing metadata, preserving all untouched keys.
func mergeMetadataObject(existing, patch, look json.RawMessage) (json.RawMessage, error) {
	merged := map[string]any{}
	if trimmed := bytes.TrimSpace(existing); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		_ = json.Unmarshal(trimmed, &merged)
		if merged == nil {
			merged = map[string]any{}
		}
	}
	if len(patch) > 0 {
		trimmed := bytes.TrimSpace(patch)
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
			return nil, model.NewError(model.CodeInvalidArgument, "metadata must be a JSON object.")
		}
		for k, rawVal := range obj {
			val := bytes.TrimSpace(rawVal)
			if len(val) == 0 || bytes.Equal(val, []byte("null")) {
				delete(merged, k)
				continue
			}
			merged[k] = append(json.RawMessage(nil), val...)
		}
	}
	if len(look) > 0 {
		trimmed := bytes.TrimSpace(look)
		var obj map[string]any
		if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
			return nil, model.NewError(model.CodeInvalidArgument, "look_json must be a JSON object.")
		}
		merged["look"] = append(json.RawMessage(nil), trimmed...)
	}
	encoded, err := json.Marshal(merged)
	if err != nil {
		return nil, model.WrapError(model.CodeInvalidArgument, "Failed to encode metadata.", err)
	}
	return json.RawMessage(encoded), nil
}

func equalStrPtr(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func isMySQLDupEntry(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == 1062
}

func isMySQLTableMissing(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == 1146
}

func (s *MySQLStore) UpsertDevicePushToken(ctx context.Context, tok model.DevicePushToken) error {
	env := tok.Environment
	if env == "" {
		env = "production"
	}
	platform := tok.Platform
	if platform == "" {
		platform = "ios"
	}
	now := tok.UpdatedAt.Time.UTC().Truncate(time.Millisecond)
	if now.IsZero() {
		now = time.Now().UTC().Truncate(time.Millisecond)
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO device_push_tokens (device_id, environment, member_id, platform, token, bundle_id, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON DUPLICATE KEY UPDATE
  member_id = VALUES(member_id),
  platform = VALUES(platform),
  token = VALUES(token),
  bundle_id = VALUES(bundle_id),
  updated_at = VALUES(updated_at)`,
		tok.DeviceID, env, tok.MemberID, platform, tok.Token, tok.BundleID, now,
	)
	return wrapDBErr(err)
}

func (s *MySQLStore) DeleteDevicePushTokens(ctx context.Context, deviceID string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM device_push_tokens WHERE device_id = ?", deviceID)
	if isMySQLTableMissing(err) {
		return nil
	}
	return wrapDBErr(err)
}

func (s *MySQLStore) DeleteDevicePushTokenByValue(ctx context.Context, token string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM device_push_tokens WHERE token = ?", token)
	if isMySQLTableMissing(err) {
		return nil
	}
	return wrapDBErr(err)
}

func (s *MySQLStore) ListActivePushTokensByMember(ctx context.Context, memberID string) ([]model.DevicePushToken, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT p.device_id, p.member_id, p.platform, p.token, p.environment, p.bundle_id, p.updated_at
FROM device_push_tokens p
JOIN trusted_devices d ON d.id = p.device_id
WHERE p.member_id = ? AND d.status = 'active'
ORDER BY p.updated_at DESC, p.device_id ASC, p.environment ASC`, memberID)
	if err != nil {
		if isMySQLTableMissing(err) {
			return []model.DevicePushToken{}, nil
		}
		return nil, wrapDBErr(err)
	}
	defer rows.Close()
	return scanPushTokens(rows)
}

func (s *MySQLStore) ListActivePushTokens(ctx context.Context, deviceID string) ([]model.DevicePushToken, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if strings.TrimSpace(deviceID) != "" {
		rows, err = s.db.QueryContext(ctx, `
SELECT p.device_id, p.member_id, p.platform, p.token, p.environment, p.bundle_id, p.updated_at
FROM device_push_tokens p
JOIN trusted_devices d ON d.id = p.device_id
WHERE p.device_id = ? AND d.status = 'active'
ORDER BY p.updated_at DESC, p.environment ASC`, deviceID)
	} else {
		rows, err = s.db.QueryContext(ctx, `
SELECT p.device_id, p.member_id, p.platform, p.token, p.environment, p.bundle_id, p.updated_at
FROM device_push_tokens p
JOIN trusted_devices d ON d.id = p.device_id
WHERE d.status = 'active'
ORDER BY p.updated_at DESC, p.device_id ASC, p.environment ASC`)
	}
	if err != nil {
		if isMySQLTableMissing(err) {
			return []model.DevicePushToken{}, nil
		}
		return nil, wrapDBErr(err)
	}
	defer rows.Close()
	return scanPushTokens(rows)
}

func scanPushTokens(rows *sql.Rows) ([]model.DevicePushToken, error) {
	out := []model.DevicePushToken{}
	for rows.Next() {
		var tok model.DevicePushToken
		var updatedAt time.Time
		if err := rows.Scan(&tok.DeviceID, &tok.MemberID, &tok.Platform, &tok.Token, &tok.Environment, &tok.BundleID, &updatedAt); err != nil {
			return nil, wrapDBErr(err)
		}
		tok.UpdatedAt = model.NewTimestamp(updatedAt)
		out = append(out, tok)
	}
	return out, wrapDBErr(rows.Err())
}

func wrapDBErr(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := model.AsAppError(err); ok {
		return err
	}
	return model.WrapError(model.CodeInternalError, "Database error.", err)
}

func rollbackQuietly(tx *sql.Tx) {
	_ = tx.Rollback()
}
