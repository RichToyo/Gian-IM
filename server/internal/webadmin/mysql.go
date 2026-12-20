package webadmin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/server/internal/avatar"
	"github.com/RichToyo/Gian-IM/server/internal/id"
	"github.com/go-sql-driver/mysql"
)

type SQLBackend struct {
	DB                *sql.DB
	MySQLDSN          string
	Now               func() time.Time
	IsDeviceConnected func(string) bool
	Avatars           *avatar.Store
}

func resolveAdminAvatarURL(memberID string, stored *string, hasInlineAvatar bool, avatars *avatar.Store) *string {
	if stored != nil {
		trimmed := strings.TrimSpace(*stored)
		if trimmed != "" {
			if strings.HasPrefix(trimmed, "https://") || strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "/") {
				return &trimmed
			}
			u := avatar.AdminAvatarPath(memberID)
			return &u
		}
	}
	if hasInlineAvatar || (avatars != nil && avatars.Has(memberID)) {
		u := avatar.AdminAvatarPath(memberID)
		return &u
	}
	return nil
}

func NewSQLBackend(db *sql.DB) *SQLBackend {
	return &SQLBackend{DB: db, Now: func() time.Time { return time.Now().UTC() }}
}

func (s *SQLBackend) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *SQLBackend) ListMembers(ctx context.Context, companyID string, filter ListMembersFilter) ([]AdminMember, *string, error) {
	where := []string{"r.company_id = ?"}
	args := []any{companyID}
	if filter.Query != "" {
		where = append(where, "(LOWER(m.display_name) LIKE ? OR LOWER(m.handle) LIKE ?)")
		query := "%" + strings.ToLower(filter.Query) + "%"
		args = append(args, query, query)
	}
	if strings.EqualFold(filter.Role, "bot") {
		where = append(where, "m.kind = 'bot'")
	} else if filter.Role != "" {
		where = append(where, "LOWER(COALESCE(r.role, wi.role, '')) = LOWER(?)")
		args = append(args, filter.Role)
	}
	if filter.Status != "" {
		where = append(where, "m.status = ?")
		args = append(args, filter.Status)
	}
	offset, limit, err := cursorPage(filter.Cursor, filter.Limit)
	if err != nil {
		return nil, nil, err
	}
	now := s.now()
	queryArgs := make([]any, 0, len(args)+4)
	queryArgs = append(queryArgs, now, now)
	queryArgs = append(queryArgs, args...)
	queryArgs = append(queryArgs, limit+1, offset)
	rows, err := s.DB.QueryContext(ctx, `SELECT m.id,m.kind,m.handle,m.display_name,m.avatar_url,LOWER(COALESCE(r.role, wi.role)),m.status,
		(SELECT COUNT(*) FROM trusted_devices d WHERE d.member_id=m.id AND d.status='active'),
		(SELECT COUNT(*) FROM web_sessions ws JOIN web_identities wi2 ON wi2.id=ws.identity_id WHERE wi2.company_id=r.company_id AND wi2.member_id=m.id AND ws.revoked_at IS NULL AND ws.expires_at>? AND ws.absolute_expires_at>?),
		(SELECT MAX(d.last_seen_at) FROM trusted_devices d WHERE d.member_id=m.id),
		(SELECT MAX(ws.last_active_at) FROM web_sessions ws JOIN web_identities wi3 ON wi3.id=ws.identity_id WHERE wi3.company_id=r.company_id AND wi3.member_id=m.id),
		COALESCE(JSON_CONTAINS_PATH(m.metadata, 'one', '$.look.dataUrl') = 1 AND COALESCE(JSON_UNQUOTE(JSON_EXTRACT(m.metadata, '$.look.kind')), 'image') != 'letter', 0)
		FROM company_member_roles r JOIN members m ON m.id=r.member_id
		LEFT JOIN web_identities wi ON wi.company_id=r.company_id AND wi.member_id=m.id
		WHERE `+strings.Join(where, " AND ")+` ORDER BY m.id LIMIT ? OFFSET ?`, queryArgs...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	items := []AdminMember{}
	for rows.Next() {
		var item AdminMember
		var avatarVal, role sql.NullString
		var maxDeviceSeen, maxSessionActive sql.NullTime
		var hasInlineAvatar bool
		if err := rows.Scan(&item.Member.ID, &item.Member.Kind, &item.Member.Handle, &item.Member.DisplayName, &avatarVal, &role, &item.Member.Status, &item.DeviceCount, &item.SessionCount, &maxDeviceSeen, &maxSessionActive, &hasInlineAvatar); err != nil {
			return nil, nil, err
		}
		item.Member.AvatarURL = resolveAdminAvatarURL(item.Member.ID, nullStringPointer(avatarVal), hasInlineAvatar, s.Avatars)
		item.Member.Role = nullStringPointer(role)
		item.Member.LastActiveAt = maxNullTimePointer(maxDeviceSeen, maxSessionActive)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	items, next := trimPage(items, offset, limit)
	return items, next, nil
}

func (s *SQLBackend) ListDevices(ctx context.Context, companyID, memberID string) ([]Device, error) {
	if _, err := s.GetMember(ctx, companyID, memberID); err != nil {
		return nil, err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT d.id,d.member_id,d.device_label,d.platform,d.created_at,d.last_seen_at,d.revoked_at,
		(SELECT COUNT(*) FROM members b WHERE b.host_device_id=d.id AND b.status='active')
		FROM trusted_devices d WHERE d.member_id=? ORDER BY d.created_at DESC,d.id DESC`, memberID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Device{}
	for rows.Next() {
		var item Device
		var enrolled, last, revoked sql.NullTime
		if err := rows.Scan(&item.ID, &item.MemberID, &item.Label, &item.Platform, &enrolled, &last, &revoked, &item.BotCount); err != nil {
			return nil, err
		}
		item.EnrolledAt = formatTime(enrolled.Time)
		item.LastActiveAt = nullTimePointer(last)
		item.RevokedAt = nullTimePointer(revoked)
		item.Online = item.RevokedAt == nil && s.IsDeviceConnected != nil && s.IsDeviceConnected(item.ID)
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *SQLBackend) RenameDevice(ctx context.Context, companyID, deviceID, label string) (Device, error) {
	trimmed := strings.TrimSpace(label)
	if trimmed == "" || utf8.RuneCountInString(trimmed) > 80 {
		return Device{}, ErrValidation
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Device{}, err
	}
	defer tx.Rollback()

	var exists int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM trusted_devices d
		JOIN company_member_roles r ON r.member_id=d.member_id AND r.company_id=?
		WHERE d.id=? FOR UPDATE`, companyID, deviceID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return Device{}, ErrNotFound
	}
	if err != nil {
		return Device{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE trusted_devices SET device_label=? WHERE id=?`, trimmed, deviceID); err != nil {
		return Device{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE members SET host_label=? WHERE host_device_id=? AND kind='bot'`, trimmed, deviceID); err != nil {
		return Device{}, err
	}
	var item Device
	var enrolled, last, revoked sql.NullTime
	err = tx.QueryRowContext(ctx, `SELECT d.id,d.member_id,d.device_label,d.platform,d.created_at,d.last_seen_at,d.revoked_at,
		(SELECT COUNT(*) FROM members b WHERE b.host_device_id=d.id AND b.status='active')
		FROM trusted_devices d WHERE d.id=?`, deviceID).
		Scan(&item.ID, &item.MemberID, &item.Label, &item.Platform, &enrolled, &last, &revoked, &item.BotCount)
	if err != nil {
		return Device{}, err
	}
	if err := tx.Commit(); err != nil {
		return Device{}, err
	}
	item.EnrolledAt = formatTime(enrolled.Time)
	item.LastActiveAt = nullTimePointer(last)
	item.RevokedAt = nullTimePointer(revoked)
	item.Online = item.RevokedAt == nil && s.IsDeviceConnected != nil && s.IsDeviceConnected(item.ID)
	return item, nil
}

func (s *SQLBackend) RevokeDevice(ctx context.Context, companyID, deviceID string) error {
	result, err := s.DB.ExecContext(ctx, `UPDATE trusted_devices d JOIN company_member_roles r ON r.member_id=d.member_id AND r.company_id=?
		SET d.status='revoked',d.revoked_at=COALESCE(d.revoked_at,?) WHERE d.id=?`, companyID, s.now(), deviceID)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrNotFound
	}
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM device_push_tokens WHERE device_id=?`, deviceID); err != nil && !isTableMissingErr(err) {
		return err
	}
	return nil
}

func (s *SQLBackend) GetMember(ctx context.Context, companyID, memberID string) (Member, error) {
	var member Member
	var avatarVal, role sql.NullString
	var hasInlineAvatar bool
	err := s.DB.QueryRowContext(ctx, `SELECT m.id,m.kind,m.handle,m.display_name,m.avatar_url,LOWER(COALESCE(r.role, wi.role)),m.status,
		COALESCE(JSON_CONTAINS_PATH(m.metadata, 'one', '$.look.dataUrl') = 1 AND COALESCE(JSON_UNQUOTE(JSON_EXTRACT(m.metadata, '$.look.kind')), 'image') != 'letter', 0)
		FROM members m
		LEFT JOIN company_member_roles r ON r.member_id=m.id AND r.company_id=?
		LEFT JOIN web_identities wi ON wi.company_id=? AND wi.member_id=m.id
		WHERE m.id=? AND (
			r.member_id IS NOT NULL
			OR (m.kind='bot' AND EXISTS (
				SELECT 1 FROM company_member_roles ro
				WHERE ro.company_id=? AND ro.member_id=m.owner_member_id
			))
		)`, companyID, companyID, memberID, companyID).
		Scan(&member.ID, &member.Kind, &member.Handle, &member.DisplayName, &avatarVal, &role, &member.Status, &hasInlineAvatar)
	if errors.Is(err, sql.ErrNoRows) {
		return Member{}, ErrNotFound
	}
	if err != nil {
		return Member{}, err
	}
	member.AvatarURL = resolveAdminAvatarURL(member.ID, nullStringPointer(avatarVal), hasInlineAvatar, s.Avatars)
	member.Role = nullStringPointer(role)
	return member, nil
}

func (s *SQLBackend) GetMemberAvatarSource(ctx context.Context, companyID, memberID string) (MemberAvatarSource, error) {
	var src MemberAvatarSource
	var avatarVal sql.NullString
	var rawMeta []byte
	err := s.DB.QueryRowContext(ctx, `SELECT m.id,m.avatar_url,m.metadata
		FROM members m
		LEFT JOIN company_member_roles r ON r.member_id=m.id AND r.company_id=?
		WHERE m.id=? AND (
			r.member_id IS NOT NULL
			OR (m.kind='bot' AND EXISTS (
				SELECT 1 FROM company_member_roles ro
				WHERE ro.company_id=? AND ro.member_id=m.owner_member_id
			))
		)`, companyID, memberID, companyID).Scan(&src.MemberID, &avatarVal, &rawMeta)
	if errors.Is(err, sql.ErrNoRows) {
		return MemberAvatarSource{}, ErrNotFound
	}
	if err != nil {
		return MemberAvatarSource{}, err
	}
	src.AvatarURL = nullStringPointer(avatarVal)
	if len(rawMeta) > 0 {
		src.Metadata = json.RawMessage(rawMeta)
	}
	return src, nil
}

func (s *SQLBackend) OffboardMember(ctx context.Context, companyID, actorID, memberID string) error {
	if actorID == memberID {
		return fmt.Errorf("%w: an Owner cannot offboard themselves", ErrConflict)
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var status string
	var role sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT m.status,r.role
		FROM members m
		LEFT JOIN company_member_roles r ON r.member_id=m.id AND r.company_id=?
		WHERE m.id=? AND (
			r.member_id IS NOT NULL
			OR (m.kind='bot' AND EXISTS (
				SELECT 1 FROM company_member_roles ro
				WHERE ro.company_id=? AND ro.member_id=m.owner_member_id
			))
		) FOR UPDATE`, companyID, memberID, companyID).Scan(&status, &role)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if status != "active" {
		return ErrConflict
	}
	if role.Valid && strings.EqualFold(role.String, RoleOwner) {
		var owners int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM company_member_roles r JOIN members m ON m.id=r.member_id WHERE r.company_id=? AND LOWER(r.role)='owner' AND m.status='active' FOR UPDATE`, companyID).Scan(&owners); err != nil {
			return err
		}
		if owners <= 1 {
			return fmt.Errorf("%w: the last Owner cannot be removed", ErrConflict)
		}
	}
	now := s.now()
	if _, err := tx.ExecContext(ctx, `UPDATE members SET status='offboarded',offboarded_at=? WHERE id=?`, now, memberID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE trusted_devices SET status='revoked',revoked_at=COALESCE(revoked_at,?) WHERE member_id=?`, now, memberID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM device_push_tokens WHERE member_id=?`, memberID); err != nil && !isTableMissingErr(err) {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE members SET status='offboarded',offboarded_at=? WHERE owner_member_id=? AND kind='bot' AND status='active'`, now, memberID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLBackend) CreateInvite(ctx context.Context, companyID string, invite Invite, codeHash string) error {
	created, err := time.Parse(time.RFC3339Nano, invite.CreatedAt)
	if err != nil {
		return err
	}
	expires, err := time.Parse(time.RFC3339Nano, invite.ExpiresAt)
	if err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `INSERT INTO admin_invites
		(id,company_id,purpose,code_hash,code_suffix,target_name,target_handle,target_member_id,issued_by,max_uses,use_count,expires_at,created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,0,?,?)`, invite.ID, companyID, invite.Purpose, codeHash, invite.CodeSuffix, invite.TargetName, invite.TargetHandle, invite.TargetMemberID, invite.IssuedBy, invite.MaxUses, expires, created)
	return err
}

func (s *SQLBackend) ListInvites(ctx context.Context, companyID string, filter ListInvitesFilter) ([]Invite, *string, error) {
	offset, limit, err := cursorPage(filter.Cursor, filter.Limit)
	if err != nil {
		return nil, nil, err
	}
	status := ""
	args := []any{companyID}
	switch filter.Status {
	case "active":
		status = "AND revoked_at IS NULL AND use_count < max_uses AND expires_at > ?"
		args = append(args, s.now())
	case "used":
		status = "AND use_count >= max_uses"
	case "expired":
		status = "AND revoked_at IS NULL AND use_count < max_uses AND expires_at <= ?"
		args = append(args, s.now())
	case "revoked":
		status = "AND revoked_at IS NOT NULL"
	}
	args = append(args, limit+1, offset)
	rows, err := s.DB.QueryContext(ctx, `SELECT id,purpose,target_name,target_handle,target_member_id,code_suffix,issued_by,created_at,expires_at,max_uses,use_count,revoked_at
		FROM admin_invites WHERE company_id=? `+status+` ORDER BY created_at DESC,id DESC LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	items := []Invite{}
	for rows.Next() {
		invite, err := scanInvite(rows, s.now())
		if err != nil {
			return nil, nil, err
		}
		items = append(items, invite)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	items, next := trimPage(items, offset, limit)
	return items, next, nil
}

type rowScanner interface{ Scan(...any) error }

func scanInvite(scanner rowScanner, now time.Time) (Invite, error) {
	var invite Invite
	var targetName, targetHandle, targetMember sql.NullString
	var created, expires time.Time
	var revoked sql.NullTime
	err := scanner.Scan(&invite.ID, &invite.Purpose, &targetName, &targetHandle, &targetMember, &invite.CodeSuffix, &invite.IssuedBy, &created, &expires, &invite.MaxUses, &invite.UseCount, &revoked)
	if err != nil {
		return Invite{}, err
	}
	invite.TargetName = nullStringPointer(targetName)
	invite.TargetHandle = nullStringPointer(targetHandle)
	invite.TargetMemberID = nullStringPointer(targetMember)
	invite.CreatedAt = formatTime(created)
	invite.ExpiresAt = formatTime(expires)
	switch {
	case revoked.Valid:
		invite.Status = "revoked"
	case invite.UseCount >= invite.MaxUses:
		invite.Status = "used"
	case !expires.After(now):
		invite.Status = "expired"
	default:
		invite.Status = "active"
	}
	return invite, nil
}

func (s *SQLBackend) RevokeInvite(ctx context.Context, companyID, inviteID string) error {
	result, err := s.DB.ExecContext(ctx, `UPDATE admin_invites SET revoked_at=? WHERE id=? AND company_id=? AND revoked_at IS NULL AND use_count<max_uses AND expires_at>?`, s.now(), inviteID, companyID, s.now())
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrConflict
	}
	return nil
}

func (s *SQLBackend) ConsumeInvite(ctx context.Context, companyID, codeHash, purpose string, now time.Time) (Invite, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Invite{}, err
	}
	defer tx.Rollback()
	row := tx.QueryRowContext(ctx, `SELECT id,purpose,target_name,target_handle,target_member_id,code_suffix,issued_by,created_at,expires_at,max_uses,use_count,revoked_at
		FROM admin_invites WHERE company_id=? AND code_hash=? AND purpose=? FOR UPDATE`, companyID, codeHash, purpose)
	invite, err := scanInvite(row, now)
	if errors.Is(err, sql.ErrNoRows) {
		return Invite{}, ErrNotFound
	}
	if err != nil {
		return Invite{}, err
	}
	if invite.Status != "active" {
		return Invite{}, ErrValidation
	}
	result, err := tx.ExecContext(ctx, `UPDATE admin_invites SET use_count=use_count+1 WHERE id=? AND company_id=? AND purpose=? AND revoked_at IS NULL AND use_count<max_uses AND expires_at>?`, invite.ID, companyID, purpose, now)
	if err != nil {
		return Invite{}, err
	}
	count, err := result.RowsAffected()
	if err != nil || count != 1 {
		return Invite{}, ErrConflict
	}
	invite.UseCount++
	if invite.UseCount >= invite.MaxUses {
		invite.Status = "used"
	}
	if err := tx.Commit(); err != nil {
		return Invite{}, err
	}
	return invite, nil
}

func isTableMissingErr(err error) bool {
	if err == nil {
		return false
	}
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) && mysqlErr.Number == 1146 {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "doesn't exist")
}

func (s *SQLBackend) loadConversationFlags(ctx context.Context, companyID string) (map[string]bool, error) {
	flags := map[string]bool{}
	rows, err := s.DB.QueryContext(ctx, `SELECT conversation_id, is_test FROM admin_conversation_flags WHERE company_id=?`, companyID)
	if err != nil {
		if isTableMissingErr(err) {
			return flags, nil
		}
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var convID string
		var isTest bool
		if err := rows.Scan(&convID, &isTest); err != nil {
			return nil, err
		}
		flags[convID] = isTest
	}
	return flags, rows.Err()
}

func (s *SQLBackend) ListChannels(ctx context.Context, companyID, cursor string, limit int) ([]ConversationSummary, *string, error) {
	return s.ListConversations(ctx, companyID, "channel", cursor, limit)
}

func (s *SQLBackend) ListConversations(ctx context.Context, companyID, kind, cursor string, limit int) ([]ConversationSummary, *string, error) {
	offset, limit, err := cursorPage(cursor, limit)
	if err != nil {
		return nil, nil, err
	}
	if kind == "" {
		kind = "all"
	}
	flags, err := s.loadConversationFlags(ctx, companyID)
	if err != nil {
		return nil, nil, err
	}

	byID := map[string]ConversationSummary{}
	v1Items, err := s.listV1Conversations(ctx, companyID, kind, flags)
	if err != nil {
		return nil, nil, err
	}
	for _, item := range v1Items {
		byID[item.ID] = item
	}
	v2Items, err := s.listV2Conversations(ctx, companyID, kind, flags)
	if err != nil {
		return nil, nil, err
	}
	for _, item := range v2Items {
		byID[item.ID] = item
	}

	items := make([]ConversationSummary, 0, len(byID))
	for _, item := range byID {
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	if offset >= len(items) {
		return []ConversationSummary{}, nil, nil
	}
	end := offset + limit
	var next *string
	if end < len(items) {
		token := strconv.Itoa(end)
		next = &token
	} else {
		end = len(items)
	}
	return items[offset:end], next, nil
}

func (s *SQLBackend) listV1Conversations(ctx context.Context, companyID, kind string, flags map[string]bool) ([]ConversationSummary, error) {
	items := []ConversationSummary{}
	if kind == "all" || kind == "channel" {
		rows, err := s.DB.QueryContext(ctx, `SELECT c.id,c.kind,c.name,c.topic,c.discoverable,c.archived_at,
			COALESCE(c.last_message_at, c.updated_at, c.created_at),
			(SELECT COUNT(*) FROM messages m WHERE m.conversation_id=c.id),
			(SELECT COALESCE(SUM(ma.size_bytes), 0) FROM message_attachments ma WHERE ma.conversation_id=c.id)
			FROM admin_channel_companies a
			JOIN conversations c ON c.id=a.conversation_id
			WHERE a.company_id=? AND a.deleted_at IS NULL AND c.kind='channel'
			ORDER BY c.id`, companyID)
		if err != nil {
			return nil, err
		}
		channels, err := s.scanV1Conversations(ctx, rows, flags)
		if err != nil {
			return nil, err
		}
		items = append(items, channels...)
	}
	if kind == "all" || kind == "dm" {
		rows, err := s.DB.QueryContext(ctx, `SELECT c.id,c.kind,c.name,c.topic,c.discoverable,c.archived_at,
			COALESCE(c.last_message_at, c.updated_at, c.created_at),
			(SELECT COUNT(*) FROM messages m WHERE m.conversation_id=c.id),
			(SELECT COALESCE(SUM(ma.size_bytes), 0) FROM message_attachments ma WHERE ma.conversation_id=c.id)
			FROM conversations c
			WHERE c.kind='dm'
			  AND (c.dm_key IS NULL OR c.dm_key NOT LIKE 'security:%')
			  AND EXISTS (
			    SELECT 1 FROM conversation_members cm
			    JOIN company_member_roles r ON r.member_id=cm.member_id
			    WHERE cm.conversation_id=c.id AND r.company_id=?
			  )
			  AND NOT EXISTS (
			    SELECT 1 FROM admin_channel_companies a
			    WHERE a.conversation_id=c.id AND a.deleted_at IS NOT NULL
			  )
			ORDER BY c.id`, companyID)
		if err != nil {
			return nil, err
		}
		dms, err := s.scanV1Conversations(ctx, rows, flags)
		if err != nil {
			return nil, err
		}
		items = append(items, dms...)
	}
	return items, nil
}

func (s *SQLBackend) scanV1Conversations(ctx context.Context, rows *sql.Rows, flags map[string]bool) ([]ConversationSummary, error) {
	defer rows.Close()
	items := []ConversationSummary{}
	for rows.Next() {
		var item ConversationSummary
		var name, topic sql.NullString
		var archived, lastActivity sql.NullTime
		if err := rows.Scan(&item.ID, &item.Kind, &name, &topic, &item.Discoverable, &archived, &lastActivity, &item.MessageCount, &item.AttachmentBytes); err != nil {
			return nil, err
		}
		item.Name = nullStringPointer(name)
		item.Topic = nullStringPointer(topic)
		item.ArchivedAt = nullTimePointer(archived)
		item.LastActivityAt = nullTimePointer(lastActivity)
		members, err := s.channelMembers(ctx, item.ID)
		if err != nil {
			return nil, err
		}
		item.Members = members
		item.MemberCount = len(members)
		if override, ok := flags[item.ID]; ok {
			item.IsTest = override
		} else {
			item.IsTest = isTestConversationName(item.Name)
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *SQLBackend) listV2Conversations(ctx context.Context, companyID, kind string, flags map[string]bool) ([]ConversationSummary, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT data FROM im_v2_conversations WHERE company=?`, companyID)
	if err != nil {
		if isTableMissingErr(err) {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	rawList := []c.Conversation{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var conv c.Conversation
		if err := json.Unmarshal(raw, &conv); err != nil {
			continue
		}
		if kind != "" && kind != "all" && string(conv.Kind) != kind {
			continue
		}
		rawList = append(rawList, conv)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	items := make([]ConversationSummary, 0, len(rawList))
	for _, conv := range rawList {
		summary, err := s.buildV2ConversationSummary(ctx, conv, flags)
		if err != nil {
			return nil, err
		}
		items = append(items, summary)
	}
	return items, nil
}

func (s *SQLBackend) buildV2ConversationSummary(ctx context.Context, conv c.Conversation, flags map[string]bool) (ConversationSummary, error) {
	item := ConversationSummary{
		ID:           conv.ID,
		Kind:         string(conv.Kind),
		Name:         stringPointer(conv.Name),
		Topic:        stringPointer(conv.Topic),
		Discoverable: conv.Discoverable,
	}
	if conv.Archived {
		ts := conv.UpdatedAt
		if ts.IsZero() {
			ts = conv.CreatedAt
		}
		if ts.IsZero() {
			ts = s.now()
		}
		formatted := formatTime(ts)
		item.ArchivedAt = &formatted
	}
	members, err := s.v2ConversationMembers(ctx, conv.ID)
	if err != nil {
		return ConversationSummary{}, err
	}
	item.Members = members
	item.MemberCount = len(members)

	var msgCount int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM im_v2_messages WHERE conv=?`, conv.ID).Scan(&msgCount); err != nil && !isTableMissingErr(err) {
		return ConversationSummary{}, err
	}
	item.MessageCount = msgCount

	var lastMsgData []byte
	var lastActivity time.Time
	if err := s.DB.QueryRowContext(ctx, `SELECT data FROM im_v2_messages WHERE conv=? ORDER BY seq DESC LIMIT 1`, conv.ID).Scan(&lastMsgData); err == nil {
		var msg c.Message
		if json.Unmarshal(lastMsgData, &msg) == nil && !msg.CreatedAt.IsZero() {
			lastActivity = msg.CreatedAt
		}
	}
	if lastActivity.IsZero() {
		if !conv.UpdatedAt.IsZero() {
			lastActivity = conv.UpdatedAt
		} else if !conv.CreatedAt.IsZero() {
			lastActivity = conv.CreatedAt
		}
	}
	if !lastActivity.IsZero() {
		formatted := formatTime(lastActivity)
		item.LastActivityAt = &formatted
	}

	var attBytes int64
	if err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(size_bytes), 0) FROM im_v2_attachments WHERE conv=?`, conv.ID).Scan(&attBytes); err != nil && !isTableMissingErr(err) {
		return ConversationSummary{}, err
	}
	item.AttachmentBytes = attBytes

	if override, ok := flags[item.ID]; ok {
		item.IsTest = override
	} else {
		item.IsTest = isTestConversationName(item.Name)
	}
	return item, nil
}

func (s *SQLBackend) v2ConversationMembers(ctx context.Context, convID string) ([]Member, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT vm.id, vm.data, m.kind, m.handle, m.display_name, m.avatar_url, m.status
		FROM im_v2_members vm
		LEFT JOIN members m ON m.id = CAST(vm.id AS CHAR CHARACTER SET utf8mb4) COLLATE utf8mb4_0900_ai_ci
		WHERE vm.conv=? ORDER BY vm.id`, convID)
	if err != nil {
		if isTableMissingErr(err) {
			return []Member{}, nil
		}
		// Fallback without collation cast in case of non-MySQL driver stubs.
		rows, err = s.DB.QueryContext(ctx, `SELECT id, data FROM im_v2_members WHERE conv=? ORDER BY id`, convID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := []Member{}
		for rows.Next() {
			var memberID string
			var raw []byte
			if err := rows.Scan(&memberID, &raw); err != nil {
				return nil, err
			}
			var vm c.Member
			_ = json.Unmarshal(raw, &vm)
			kind := string(vm.Actor.Kind)
			if kind == "" {
				kind = "human"
			}
			out = append(out, Member{ID: memberID, Kind: kind, Handle: memberID, DisplayName: memberID, Status: "active"})
		}
		return out, rows.Err()
	}
	defer rows.Close()
	members := []Member{}
	for rows.Next() {
		var memberID string
		var raw []byte
		var kind, handle, displayName, avatar, status sql.NullString
		if err := rows.Scan(&memberID, &raw, &kind, &handle, &displayName, &avatar, &status); err != nil {
			return nil, err
		}
		var vm c.Member
		_ = json.Unmarshal(raw, &vm)
		m := Member{
			ID:          memberID,
			Kind:        kind.String,
			Handle:      handle.String,
			DisplayName: displayName.String,
			AvatarURL:   nullStringPointer(avatar),
			Status:      status.String,
		}
		if m.Kind == "" {
			m.Kind = string(vm.Actor.Kind)
			if m.Kind == "" {
				m.Kind = "human"
			}
		}
		if m.Handle == "" {
			m.Handle = memberID
		}
		if m.DisplayName == "" {
			m.DisplayName = m.Handle
		}
		if m.Status == "" {
			m.Status = "active"
		}
		members = append(members, m)
	}
	return members, rows.Err()
}

func (s *SQLBackend) getV2ConversationRaw(ctx context.Context, companyID, convID string) (c.Conversation, bool, error) {
	var raw []byte
	err := s.DB.QueryRowContext(ctx, `SELECT data FROM im_v2_conversations WHERE company=? AND id=?`, companyID, convID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || isTableMissingErr(err) {
		return c.Conversation{}, false, nil
	}
	if err != nil {
		return c.Conversation{}, false, err
	}
	var conv c.Conversation
	if err := json.Unmarshal(raw, &conv); err != nil {
		return c.Conversation{}, false, err
	}
	return conv, true, nil
}

func (s *SQLBackend) GetChannel(ctx context.Context, companyID, channelID string) (ConversationSummary, error) {
	flags, err := s.loadConversationFlags(ctx, companyID)
	if err != nil {
		return ConversationSummary{}, err
	}
	if conv, ok, err := s.getV2ConversationRaw(ctx, companyID, channelID); err != nil {
		return ConversationSummary{}, err
	} else if ok {
		return s.buildV2ConversationSummary(ctx, conv, flags)
	}

	rows, err := s.DB.QueryContext(ctx, `SELECT c.id,c.kind,c.name,c.topic,c.discoverable,c.archived_at,
		COALESCE(c.last_message_at, c.updated_at, c.created_at),
		(SELECT COUNT(*) FROM messages m WHERE m.conversation_id=c.id),
		(SELECT COALESCE(SUM(ma.size_bytes), 0) FROM message_attachments ma WHERE ma.conversation_id=c.id)
		FROM conversations c
		WHERE c.id=? AND (
			EXISTS (SELECT 1 FROM admin_channel_companies a WHERE a.company_id=? AND a.conversation_id=c.id AND a.deleted_at IS NULL)
			OR (
				c.kind='dm'
				AND (c.dm_key IS NULL OR c.dm_key NOT LIKE 'security:%')
				AND EXISTS (SELECT 1 FROM conversation_members cm JOIN company_member_roles r ON r.member_id=cm.member_id WHERE cm.conversation_id=c.id AND r.company_id=?)
				AND NOT EXISTS (SELECT 1 FROM admin_channel_companies a WHERE a.conversation_id=c.id AND a.deleted_at IS NOT NULL)
			)
		)`, channelID, companyID, companyID)
	if err != nil {
		return ConversationSummary{}, err
	}
	items, err := s.scanV1Conversations(ctx, rows, flags)
	if err != nil {
		return ConversationSummary{}, err
	}
	if len(items) == 0 {
		return ConversationSummary{}, ErrNotFound
	}
	return items[0], nil
}

func (s *SQLBackend) channelMembers(ctx context.Context, channelID string) ([]Member, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT m.id,m.kind,m.handle,m.display_name,m.avatar_url,m.status FROM conversation_members cm
		JOIN members m ON m.id=cm.member_id WHERE cm.conversation_id=? ORDER BY m.id`, channelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	members := []Member{}
	for rows.Next() {
		var member Member
		var avatar sql.NullString
		if err := rows.Scan(&member.ID, &member.Kind, &member.Handle, &member.DisplayName, &avatar, &member.Status); err != nil {
			return nil, err
		}
		member.AvatarURL = nullStringPointer(avatar)
		members = append(members, member)
	}
	return members, rows.Err()
}

func (s *SQLBackend) CreateChannel(ctx context.Context, companyID, actorID string, req CreateConversationRequest) (ConversationSummary, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 128 || (req.Topic != nil && len(*req.Topic) > 512) {
		return ConversationSummary{}, ErrValidation
	}
	memberIDs := append(append([]string{}, req.MemberIDs...), actorID)
	memberIDs = uniqueStrings(memberIDs)
	for _, memberID := range memberIDs {
		member, err := s.GetMember(ctx, companyID, memberID)
		if err != nil || member.Status != "active" {
			return ConversationSummary{}, ErrValidation
		}
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return ConversationSummary{}, err
	}
	defer tx.Rollback()
	channelID := id.NewConversationID()
	now := s.now()
	if _, err := tx.ExecContext(ctx, `INSERT INTO conversations (id,kind,name,topic,discoverable,created_by_member_id,created_at,updated_at) VALUES (?,'channel',?,?,?,?,?,?)`, channelID, name, req.Topic, req.Discoverable, actorID, now, now); err != nil {
		return ConversationSummary{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO admin_channel_companies (company_id,conversation_id) VALUES (?,?)`, companyID, channelID); err != nil {
		return ConversationSummary{}, err
	}
	for _, memberID := range memberIDs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO conversation_members (conversation_id,member_id,added_by_member_id,joined_at) VALUES (?,?,?,?)`, channelID, memberID, actorID, now); err != nil {
			return ConversationSummary{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return ConversationSummary{}, err
	}
	return s.GetChannel(ctx, companyID, channelID)
}

func (s *SQLBackend) UpdateChannel(ctx context.Context, companyID, channelID string, req UpdateConversationRequest) (ConversationSummary, error) {
	if _, err := s.GetChannel(ctx, companyID, channelID); err != nil {
		return ConversationSummary{}, err
	}
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" || len(name) > 128 {
			return ConversationSummary{}, ErrValidation
		}
	}
	if req.Topic != nil && len(*req.Topic) > 512 {
		return ConversationSummary{}, ErrValidation
	}

	if conv, ok, err := s.getV2ConversationRaw(ctx, companyID, channelID); err != nil {
		return ConversationSummary{}, err
	} else if ok {
		changed := false
		if req.Name != nil {
			conv.Name = strings.TrimSpace(*req.Name)
			changed = true
		}
		if req.Topic != nil {
			conv.Topic = *req.Topic
			changed = true
		}
		if req.Discoverable != nil {
			conv.Discoverable = *req.Discoverable
			changed = true
		}
		if changed {
			conv.UpdatedAt = s.now()
			encoded, err := json.Marshal(conv)
			if err != nil {
				return ConversationSummary{}, err
			}
			if _, err := s.DB.ExecContext(ctx, `UPDATE im_v2_conversations SET discoverable=?, data=? WHERE company=? AND id=?`, conv.Discoverable, encoded, companyID, channelID); err != nil {
				return ConversationSummary{}, err
			}
		}
	}

	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if _, err := s.DB.ExecContext(ctx, `UPDATE conversations SET name=? WHERE id=? AND kind='channel'`, name, channelID); err != nil {
			return ConversationSummary{}, err
		}
	}
	if req.Topic != nil {
		if _, err := s.DB.ExecContext(ctx, `UPDATE conversations SET topic=? WHERE id=? AND kind='channel'`, *req.Topic, channelID); err != nil {
			return ConversationSummary{}, err
		}
	}
	if req.Discoverable != nil {
		if _, err := s.DB.ExecContext(ctx, `UPDATE conversations SET discoverable=? WHERE id=? AND kind='channel'`, *req.Discoverable, channelID); err != nil {
			return ConversationSummary{}, err
		}
	}
	if req.IsTest != nil {
		if _, err := s.DB.ExecContext(ctx, `INSERT INTO admin_conversation_flags (company_id, conversation_id, is_test, updated_at)
			VALUES (?, ?, ?, ?) ON DUPLICATE KEY UPDATE is_test=VALUES(is_test), updated_at=VALUES(updated_at)`,
			companyID, channelID, *req.IsTest, s.now()); err != nil {
			return ConversationSummary{}, err
		}
	}
	return s.GetChannel(ctx, companyID, channelID)
}

func (s *SQLBackend) SetChannelArchived(ctx context.Context, companyID, channelID string, archived bool) (ConversationSummary, error) {
	if _, err := s.GetChannel(ctx, companyID, channelID); err != nil {
		return ConversationSummary{}, err
	}
	if conv, ok, err := s.getV2ConversationRaw(ctx, companyID, channelID); err != nil {
		return ConversationSummary{}, err
	} else if ok {
		conv.Archived = archived
		conv.UpdatedAt = s.now()
		encoded, err := json.Marshal(conv)
		if err != nil {
			return ConversationSummary{}, err
		}
		if _, err := s.DB.ExecContext(ctx, `UPDATE im_v2_conversations SET data=? WHERE company=? AND id=?`, encoded, companyID, channelID); err != nil {
			return ConversationSummary{}, err
		}
	}
	var value any
	if archived {
		value = s.now()
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE conversations SET archived_at=? WHERE id=?`, value, channelID); err != nil {
		return ConversationSummary{}, err
	}
	return s.GetChannel(ctx, companyID, channelID)
}

func (s *SQLBackend) DeleteChannel(ctx context.Context, companyID, channelID string) error {
	deletedAny := false
	if _, ok, err := s.getV2ConversationRaw(ctx, companyID, channelID); err != nil {
		return err
	} else if ok {
		res, err := s.DB.ExecContext(ctx, `DELETE FROM im_v2_conversations WHERE company=? AND id=?`, companyID, channelID)
		if err != nil {
			return err
		}
		if count, _ := res.RowsAffected(); count > 0 {
			deletedAny = true
		}
	}

	result, err := s.DB.ExecContext(ctx, `UPDATE admin_channel_companies SET deleted_at=? WHERE company_id=? AND conversation_id=? AND deleted_at IS NULL`, s.now(), companyID, channelID)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err == nil && count > 0 {
		deletedAny = true
	} else if !deletedAny {
		// Support deleting V1 DMs belonging to this company as well.
		dmRes, dmErr := s.DB.ExecContext(ctx, `DELETE c FROM conversations c
			WHERE c.id=? AND c.kind='dm'
			  AND (c.dm_key IS NULL OR c.dm_key NOT LIKE 'security:%')
			  AND EXISTS (
			    SELECT 1 FROM conversation_members cm
			    JOIN company_member_roles r ON r.member_id=cm.member_id
			    WHERE cm.conversation_id=c.id AND r.company_id=?
			  )`, channelID, companyID)
		if dmErr != nil {
			return dmErr
		}
		if dmCount, _ := dmRes.RowsAffected(); dmCount > 0 {
			deletedAny = true
		}
	}
	if !deletedAny {
		return ErrNotFound
	}
	_, _ = s.DB.ExecContext(ctx, `DELETE FROM admin_conversation_flags WHERE company_id=? AND conversation_id=?`, companyID, channelID)
	return nil
}

func (s *SQLBackend) AddChannelMembers(ctx context.Context, companyID, channelID, actorID string, memberIDs []string) (ConversationSummary, []string, error) {
	if _, err := s.GetChannel(ctx, companyID, channelID); err != nil {
		return ConversationSummary{}, nil, err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return ConversationSummary{}, nil, err
	}
	defer tx.Rollback()
	added := []string{}
	for _, memberID := range uniqueStrings(memberIDs) {
		member, err := s.GetMember(ctx, companyID, memberID)
		if err != nil || member.Status != "active" {
			return ConversationSummary{}, nil, ErrValidation
		}
		result, err := tx.ExecContext(ctx, `INSERT IGNORE INTO conversation_members (conversation_id,member_id,added_by_member_id,joined_at) VALUES (?,?,?,?)`, channelID, memberID, actorID, s.now())
		if err != nil {
			return ConversationSummary{}, nil, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return ConversationSummary{}, nil, err
		}
		if count == 1 {
			added = append(added, memberID)
		}
	}
	if err := tx.Commit(); err != nil {
		return ConversationSummary{}, nil, err
	}
	channel, err := s.GetChannel(ctx, companyID, channelID)
	return channel, added, err
}

func (s *SQLBackend) RemoveChannelMember(ctx context.Context, companyID, channelID, memberID string) (ConversationSummary, error) {
	if _, err := s.GetChannel(ctx, companyID, channelID); err != nil {
		return ConversationSummary{}, err
	}
	result, err := s.DB.ExecContext(ctx, `DELETE FROM conversation_members WHERE conversation_id=? AND member_id=?`, channelID, memberID)
	if err != nil {
		return ConversationSummary{}, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return ConversationSummary{}, err
	}
	if count == 0 {
		return ConversationSummary{}, ErrNotFound
	}
	channel, err := s.GetChannel(ctx, companyID, channelID)
	return channel, err
}

func extractDMVisibility(raw sql.NullString) string {
	if !raw.Valid {
		return "private"
	}
	trimmed := strings.TrimSpace(raw.String)
	if trimmed == "" {
		return "private"
	}
	if strings.HasPrefix(trimmed, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
			return "private"
		}
		val, _ := obj["dm_visibility"].(string)
		return normalizeDMVisibility(val)
	}
	return normalizeDMVisibility(trimmed)
}

func (s *SQLBackend) botConversationCounts(ctx context.Context, companyID string) map[string]int {
	perBot := map[string]map[string]struct{}{}
	add := func(botID, convID string) {
		if botID == "" || convID == "" {
			return
		}
		if perBot[botID] == nil {
			perBot[botID] = map[string]struct{}{}
		}
		perBot[botID][convID] = struct{}{}
	}

	if rows, err := s.DB.QueryContext(ctx, `SELECT cm.member_id, cm.conversation_id
		FROM conversation_members cm
		JOIN members m ON m.id=cm.member_id AND m.kind='bot'
		JOIN company_member_roles r ON r.member_id=m.owner_member_id AND r.company_id=?
		LEFT JOIN admin_channel_companies a ON a.conversation_id=cm.conversation_id
		WHERE a.deleted_at IS NULL`, companyID); err == nil {
		for rows.Next() {
			var botID, convID string
			if rows.Scan(&botID, &convID) == nil {
				add(botID, convID)
			}
		}
		rows.Close()
	}

	if rows, err := s.DB.QueryContext(ctx, `SELECT vm.id, vm.conv
		FROM im_v2_members vm
		JOIN im_v2_conversations vc ON vc.id=vm.conv
		WHERE vc.company=?`, companyID); err == nil {
		for rows.Next() {
			var memberID, convID string
			if rows.Scan(&memberID, &convID) == nil {
				add(memberID, convID)
			}
		}
		rows.Close()
	}

	counts := make(map[string]int, len(perBot))
	for botID, set := range perBot {
		counts[botID] = len(set)
	}
	return counts
}

func (s *SQLBackend) ListBots(ctx context.Context, companyID string) ([]Bot, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT m.id,m.handle,m.display_name,m.avatar_url,m.status,m.owner_member_id,m.host_device_id,m.host_label,
		d.last_seen_at,COALESCE(p.allowed,FALSE),COALESCE(p.pending,FALSE),COALESCE(JSON_UNQUOTE(JSON_EXTRACT(m.metadata, '$.dm_visibility')), ''),
		COALESCE(JSON_CONTAINS_PATH(m.metadata, 'one', '$.look.dataUrl') = 1 AND COALESCE(JSON_UNQUOTE(JSON_EXTRACT(m.metadata, '$.look.kind')), 'image') != 'letter', 0)
		FROM company_member_roles r JOIN members m ON m.owner_member_id=r.member_id AND m.kind='bot'
		LEFT JOIN trusted_devices d ON d.id=m.host_device_id
		LEFT JOIN admin_bot_external_channels p ON p.company_id=r.company_id AND p.bot_id=m.id
		WHERE r.company_id=?`, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	convCounts := s.botConversationCounts(ctx, companyID)
	items := []Bot{}
	for rows.Next() {
		var bot Bot
		var avatarVal, owner, host, label, dmVisibility sql.NullString
		var lastSeen sql.NullTime
		var hasInlineAvatar bool
		if err := rows.Scan(&bot.Member.ID, &bot.Member.Handle, &bot.Member.DisplayName, &avatarVal, &bot.Member.Status, &owner, &host, &label, &lastSeen, &bot.ExternalChannelsAllowed, &bot.ExternalChannelsPending, &dmVisibility, &hasInlineAvatar); err != nil {
			return nil, err
		}
		bot.Member.Kind = "bot"
		bot.Member.AvatarURL = resolveAdminAvatarURL(bot.Member.ID, nullStringPointer(avatarVal), hasInlineAvatar, s.Avatars)
		bot.OwnerMemberID = owner.String
		bot.HostDeviceID = host.String
		bot.HostLabel = label.String
		bot.Member.HostDeviceID = nullStringPointer(host)
		bot.Member.HostLabel = nullStringPointer(label)
		bot.LastActiveAt = nullTimePointer(lastSeen)
		bot.Member.LastActiveAt = bot.LastActiveAt
		bot.DMVisibility = extractDMVisibility(dmVisibility)
		bot.ConversationCount = convCounts[bot.Member.ID]
		presence := "offline"
		if bot.HostDeviceID != "" && s.IsDeviceConnected != nil && s.IsDeviceConnected(bot.HostDeviceID) {
			presence = "online"
		}
		bot.Presence = presence
		bot.Member.Presence = presence
		items = append(items, bot)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(items, func(a, b Bot) int {
		return strings.Compare(a.Member.ID, b.Member.ID)
	})
	return items, nil
}

func (s *SQLBackend) SetBotExternalChannels(ctx context.Context, companyID, botID, actorID string, allowed bool) (Bot, error) {
	var exists int
	err := s.DB.QueryRowContext(ctx, `SELECT 1 FROM members m JOIN company_member_roles r ON r.member_id=m.owner_member_id WHERE r.company_id=? AND m.id=? AND m.kind='bot'`, companyID, botID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return Bot{}, ErrNotFound
	}
	if err != nil {
		return Bot{}, err
	}
	_, err = s.DB.ExecContext(ctx, `INSERT INTO admin_bot_external_channels (company_id,bot_id,allowed,pending,requested_by) VALUES (?,?,?,TRUE,?)
		ON DUPLICATE KEY UPDATE allowed=VALUES(allowed),pending=TRUE,requested_by=VALUES(requested_by)`, companyID, botID, allowed, actorID)
	if err != nil {
		return Bot{}, err
	}
	bots, err := s.ListBots(ctx, companyID)
	if err != nil {
		return Bot{}, err
	}
	for _, bot := range bots {
		if bot.Member.ID == botID {
			return bot, nil
		}
	}
	return Bot{}, ErrNotFound
}

func (s *SQLBackend) ConfirmBotExternalChannels(ctx context.Context, companyID, botID string, allowed bool) (Bot, error) {
	result, err := s.DB.ExecContext(ctx, `UPDATE admin_bot_external_channels SET pending=FALSE WHERE company_id=? AND bot_id=? AND allowed=? AND pending=TRUE`, companyID, botID, allowed)
	if err != nil {
		return Bot{}, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return Bot{}, err
	}
	if count != 1 {
		return Bot{}, ErrConflict
	}
	bots, err := s.ListBots(ctx, companyID)
	if err != nil {
		return Bot{}, err
	}
	for _, bot := range bots {
		if bot.Member.ID == botID {
			return bot, nil
		}
	}
	return Bot{}, ErrNotFound
}

func (s *SQLBackend) SetBotDMVisibility(ctx context.Context, companyID, botID, visibility string) (Bot, error) {
	if visibility != "private" && visibility != "public" {
		return Bot{}, ErrValidation
	}
	var exists int
	err := s.DB.QueryRowContext(ctx, `SELECT 1 FROM members m JOIN company_member_roles r ON r.member_id=m.owner_member_id WHERE r.company_id=? AND m.id=? AND m.kind='bot'`, companyID, botID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return Bot{}, ErrNotFound
	}
	if err != nil {
		return Bot{}, err
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE members
		SET metadata = CASE
			WHEN metadata IS NULL OR JSON_TYPE(metadata) <> 'OBJECT' THEN JSON_OBJECT('dm_visibility', ?)
			ELSE JSON_SET(metadata, '$.dm_visibility', ?)
		END
		WHERE id=? AND kind='bot'`, visibility, visibility, botID)
	if err != nil {
		return Bot{}, err
	}
	bots, err := s.ListBots(ctx, companyID)
	if err != nil {
		return Bot{}, err
	}
	for _, bot := range bots {
		if bot.Member.ID == botID {
			return bot, nil
		}
	}
	return Bot{}, ErrNotFound
}

func (s *SQLBackend) GetAPNsConfig(ctx context.Context, companyID string) (APNsStoredConfig, APNsStats24h, error) {
	var cfg APNsStoredConfig
	var updatedAt sql.NullTime
	err := s.DB.QueryRowContext(ctx, `SELECT team_id, key_id, topic, environment, p8_key_enc, updated_at
		FROM admin_apns_config WHERE company_id=?`, companyID).
		Scan(&cfg.TeamID, &cfg.KeyID, &cfg.Topic, &cfg.Environment, &cfg.P8KeyEnc, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		stats, statsErr := s.apnsStats24h(ctx, companyID)
		return APNsStoredConfig{Environment: APNsEnvSandbox}, stats, statsErr
	}
	if err != nil {
		return APNsStoredConfig{}, APNsStats24h{}, err
	}
	cfg.Configured = true
	if updatedAt.Valid {
		t := updatedAt.Time.UTC()
		cfg.UpdatedAt = &t
	}
	stats, statsErr := s.apnsStats24h(ctx, companyID)
	return cfg, stats, statsErr
}

func (s *SQLBackend) UpsertAPNsConfig(ctx context.Context, companyID string, cfg APNsStoredConfig) (APNsStoredConfig, APNsStats24h, error) {
	now := s.now()
	if len(cfg.P8KeyEnc) > 0 {
		_, err := s.DB.ExecContext(ctx, `INSERT INTO admin_apns_config
			(company_id, team_id, key_id, topic, environment, p8_key_enc, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON DUPLICATE KEY UPDATE
			team_id=VALUES(team_id), key_id=VALUES(key_id), topic=VALUES(topic),
			environment=VALUES(environment), p8_key_enc=VALUES(p8_key_enc), updated_at=VALUES(updated_at)`,
			companyID, cfg.TeamID, cfg.KeyID, cfg.Topic, cfg.Environment, cfg.P8KeyEnc, now)
		if err != nil {
			return APNsStoredConfig{}, APNsStats24h{}, err
		}
	} else {
		_, err := s.DB.ExecContext(ctx, `UPDATE admin_apns_config
			SET team_id=?, key_id=?, topic=?, environment=?, updated_at=?
			WHERE company_id=?`,
			cfg.TeamID, cfg.KeyID, cfg.Topic, cfg.Environment, now, companyID)
		if err != nil {
			return APNsStoredConfig{}, APNsStats24h{}, err
		}
	}
	return s.GetAPNsConfig(ctx, companyID)
}

func (s *SQLBackend) RecordAPNsDelivery(ctx context.Context, companyID string, deviceID *string, status, detail string, at time.Time) error {
	if len(detail) > 512 {
		detail = detail[:512]
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO admin_apns_deliveries (id, company_id, device_id, status, detail, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`, id.NewULID(), companyID, deviceID, status, nullableString(detail), at.UTC())
	if isTableMissingErr(err) {
		return nil
	}
	return err
}

func (s *SQLBackend) apnsStats24h(ctx context.Context, companyID string) (APNsStats24h, error) {
	var stats APNsStats24h
	since := s.now().Add(-24 * time.Hour)
	err := s.DB.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(CASE WHEN status='sent' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status='failed' THEN 1 ELSE 0 END), 0)
		FROM admin_apns_deliveries WHERE company_id=? AND created_at>=?`, companyID, since).
		Scan(&stats.Sent, &stats.Failed)
	if isTableMissingErr(err) {
		return APNsStats24h{}, nil
	}
	return stats, err
}

func (s *SQLBackend) DBStatus(ctx context.Context) DBStatus {
	if s.DB == nil {
		return DBStatus{Status: "error"}
	}
	pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	start := time.Now()
	err := s.DB.PingContext(pingCtx)
	elapsed := time.Since(start).Milliseconds()
	if err != nil {
		return DBStatus{Status: "error", PingMs: elapsed, SizeBytes: 0}
	}
	var sizeBytes int64
	_ = s.DB.QueryRowContext(pingCtx, `SELECT COALESCE(SUM(data_length + index_length), 0)
		FROM information_schema.tables WHERE table_schema = DATABASE()`).Scan(&sizeBytes)
	return DBStatus{Status: "ok", PingMs: elapsed, SizeBytes: sizeBytes}
}

func (s *SQLBackend) AttachmentReferences(ctx context.Context, companyID string) (map[string]string, error) {
	refs := map[string]string{}
	// V1 attachments
	v1Rows, err := s.DB.QueryContext(ctx, `SELECT ma.id, ma.message_id, c.archived_at, a.deleted_at
		FROM message_attachments ma
		JOIN conversations c ON c.id=ma.conversation_id
		LEFT JOIN admin_channel_companies a ON a.conversation_id=c.id`)
	if err == nil {
		for v1Rows.Next() {
			var attID string
			var msgID sql.NullString
			var archivedAt, deletedAt sql.NullTime
			if v1Rows.Scan(&attID, &msgID, &archivedAt, &deletedAt) == nil {
				if archivedAt.Valid || deletedAt.Valid {
					refs[attID] = StorageCategoryArchivedOrDeleted
				} else if msgID.Valid && msgID.String != "" {
					refs[attID] = StorageCategoryActive
				}
			}
		}
		v1Rows.Close()
	} else if !isTableMissingErr(err) {
		return nil, err
	}

	// V2 attachments
	v2Convs := map[string]bool{} // convID -> archived
	if convRows, err := s.DB.QueryContext(ctx, `SELECT id, data FROM im_v2_conversations WHERE company=?`, companyID); err == nil {
		for convRows.Next() {
			var convID string
			var raw []byte
			if convRows.Scan(&convID, &raw) == nil {
				var conv c.Conversation
				if json.Unmarshal(raw, &conv) == nil {
					v2Convs[convID] = conv.Archived
				}
			}
		}
		convRows.Close()
	}

	activeMsgAtts := map[string]bool{}
	deletedMsgAtts := map[string]bool{}
	if msgRows, err := s.DB.QueryContext(ctx, `SELECT m.data FROM im_v2_messages m JOIN im_v2_conversations c ON c.id=m.conv WHERE c.company=?`, companyID); err == nil {
		for msgRows.Next() {
			var raw []byte
			if msgRows.Scan(&raw) == nil {
				var msg c.Message
				if json.Unmarshal(raw, &msg) == nil && len(msg.Attachments) > 0 {
					for _, att := range msg.Attachments {
						if msg.DeletedAt != nil {
							deletedMsgAtts[att.ID] = true
						} else {
							activeMsgAtts[att.ID] = true
						}
					}
				}
			}
		}
		msgRows.Close()
	}

	if v2Rows, err := s.DB.QueryContext(ctx, `SELECT id, conv FROM im_v2_attachments`); err == nil {
		for v2Rows.Next() {
			var attID, convID string
			if v2Rows.Scan(&attID, &convID) == nil {
				archived := v2Convs[convID]
				if archived || (deletedMsgAtts[attID] && !activeMsgAtts[attID]) {
					refs[attID] = StorageCategoryArchivedOrDeleted
				} else {
					refs[attID] = StorageCategoryActive
				}
			}
		}
		v2Rows.Close()
	} else if !isTableMissingErr(err) {
		return nil, err
	}
	return refs, nil
}

func (s *SQLBackend) DeleteAttachmentReferences(ctx context.Context, _ string, ids []string) error {
	for _, attID := range ids {
		if attID == "" {
			continue
		}
		if _, err := s.DB.ExecContext(ctx, `DELETE FROM im_v2_attachments WHERE id=?`, attID); err != nil && !isTableMissingErr(err) {
			return err
		}
		if _, err := s.DB.ExecContext(ctx, `DELETE FROM message_attachments WHERE id=?`, attID); err != nil && !isTableMissingErr(err) {
			return err
		}
	}
	return nil
}

func (s *SQLBackend) DumpDatabase(ctx context.Context, w io.Writer) error {
	return DumpMySQL(ctx, s.DB, s.MySQLDSN, w)
}

func (s *SQLBackend) AppendAudit(ctx context.Context, entry AuditEntry) error {
	changes, err := json.Marshal(SanitizeChanges(entry.Changes))
	if err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `INSERT INTO audit_logs (id,company_id,actor_id,action,target_type,target_id,result,ip,user_agent,changes,created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		entry.ID, entry.CompanyID, nullableString(entry.ActorID), entry.Action, nullableString(entry.TargetType), nullableString(entry.TargetID), entry.Result, nullableString(entry.IP), nullableString(entry.UserAgent), changes, entry.CreatedAt)
	return err
}

func (s *SQLBackend) ListAudit(ctx context.Context, companyID string, filter ListAuditFilter) ([]AuditEvent, *string, error) {
	offset, limit, err := cursorPage(filter.Cursor, filter.Limit)
	if err != nil {
		return nil, nil, err
	}
	where := []string{"company_id=?"}
	args := []any{companyID}
	if filter.Actor != "" {
		where = append(where, "actor_id=?")
		args = append(args, filter.Actor)
	}
	if filter.Action != "" {
		where = append(where, "action=?")
		args = append(args, filter.Action)
	}
	if filter.Result != "" {
		where = append(where, "result=?")
		args = append(args, filter.Result)
	}
	if filter.From != nil {
		where = append(where, "created_at>=?")
		args = append(args, *filter.From)
	}
	if filter.To != nil {
		where = append(where, "created_at<?")
		args = append(args, *filter.To)
	}
	args = append(args, limit+1, offset)
	rows, err := s.DB.QueryContext(ctx, `SELECT id,actor_id,action,target_type,target_id,result,ip,user_agent,changes,created_at FROM audit_logs WHERE `+strings.Join(where, " AND ")+` ORDER BY created_at DESC,id DESC LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	items := []AuditEvent{}
	for rows.Next() {
		var event AuditEvent
		var actor, targetType, targetID, ip, ua sql.NullString
		var created time.Time
		if err := rows.Scan(&event.ID, &actor, &event.Action, &targetType, &targetID, &event.Result, &ip, &ua, &event.Changes, &created); err != nil {
			return nil, nil, err
		}
		event.ActorID = nullStringPointer(actor)
		event.TargetType = nullStringPointer(targetType)
		event.TargetID = nullStringPointer(targetID)
		event.IP = nullStringPointer(ip)
		event.UserAgent = nullStringPointer(ua)
		event.CreatedAt = formatTime(created)
		items = append(items, event)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	items, next := trimPage(items, offset, limit)
	return items, next, nil
}

func (s *SQLBackend) CountAudit(ctx context.Context, companyID, action, result string, from, to time.Time) (int, error) {
	var count int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE company_id=? AND action=? AND result=? AND created_at>=? AND created_at<?`, companyID, action, result, from, to).Scan(&count)
	return count, err
}

func (s *SQLBackend) GetSettings(ctx context.Context, companyID string) (Settings, error) {
	var settings Settings
	var logo sql.NullString
	err := s.DB.QueryRowContext(ctx, `SELECT name,logo_url,allow_registration,allow_new_devices,max_attachment_bytes FROM company_admin_settings WHERE company_id=?`, companyID).
		Scan(&settings.Name, &logo, &settings.AllowRegistration, &settings.AllowNewDevices, &settings.MaxAttachmentBytes)
	if errors.Is(err, sql.ErrNoRows) {
		return Settings{Name: "Company", AllowRegistration: true, AllowNewDevices: true, MaxAttachmentBytes: 25 * 1024 * 1024}, nil
	}
	if err != nil {
		return Settings{}, err
	}
	settings.LogoURL = nullStringPointer(logo)
	return settings, nil
}

func (s *SQLBackend) UpdateSettings(ctx context.Context, companyID string, req UpdateSettingsRequest) (Settings, error) {
	current, err := s.GetSettings(ctx, companyID)
	if err != nil {
		return Settings{}, err
	}
	if req.Name != nil {
		current.Name = strings.TrimSpace(*req.Name)
	}
	if req.LogoURL != nil {
		if *req.LogoURL == "" {
			current.LogoURL = nil
		} else {
			current.LogoURL = req.LogoURL
		}
	}
	if req.AllowRegistration != nil {
		current.AllowRegistration = *req.AllowRegistration
	}
	if req.AllowNewDevices != nil {
		current.AllowNewDevices = *req.AllowNewDevices
	}
	if req.MaxAttachmentBytes != nil {
		current.MaxAttachmentBytes = *req.MaxAttachmentBytes
	}
	_, err = s.DB.ExecContext(ctx, `INSERT INTO company_admin_settings (company_id,name,logo_url,allow_registration,allow_new_devices,max_attachment_bytes)
		VALUES (?,?,?,?,?,?) ON DUPLICATE KEY UPDATE name=VALUES(name),logo_url=VALUES(logo_url),allow_registration=VALUES(allow_registration),allow_new_devices=VALUES(allow_new_devices),max_attachment_bytes=VALUES(max_attachment_bytes)`,
		companyID, current.Name, current.LogoURL, current.AllowRegistration, current.AllowNewDevices, current.MaxAttachmentBytes)
	if err != nil {
		return Settings{}, err
	}
	return current, nil
}

func nullStringPointer(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	copy := value.String
	return &copy
}
func nullTimePointer(value sql.NullTime) *string {
	if !value.Valid {
		return nil
	}
	copy := formatTime(value.Time)
	return &copy
}
func maxNullTimePointer(a, b sql.NullTime) *string {
	switch {
	case a.Valid && b.Valid:
		if b.Time.After(a.Time) {
			return nullTimePointer(b)
		}
		return nullTimePointer(a)
	case a.Valid:
		return nullTimePointer(a)
	case b.Valid:
		return nullTimePointer(b)
	default:
		return nil
	}
}
func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}
func uniqueStrings(values []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, value := range values {
		if value != "" && !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	return out
}
func cursorPage(cursor string, limit int) (int, int, error) {
	if limit <= 0 {
		limit = 50
	}
	offset := 0
	var err error
	if cursor != "" {
		offset, err = strconv.Atoi(cursor)
		if err != nil || offset < 0 {
			return 0, 0, fail(400, "VALIDATION_ERROR", "cursor is invalid.")
		}
	}
	return offset, limit, nil
}
func trimPage[T any](items []T, offset, limit int) ([]T, *string) {
	if len(items) > limit {
		next := strconv.Itoa(offset + limit)
		return items[:limit], &next
	}
	return items, nil
}
