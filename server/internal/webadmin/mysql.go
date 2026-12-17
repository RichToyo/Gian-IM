package webadmin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/id"
)

type SQLBackend struct {
	DB                *sql.DB
	Now               func() time.Time
	IsDeviceConnected func(string) bool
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
		(SELECT MAX(ws.last_active_at) FROM web_sessions ws JOIN web_identities wi3 ON wi3.id=ws.identity_id WHERE wi3.company_id=r.company_id AND wi3.member_id=m.id)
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
		var avatar, role sql.NullString
		var maxDeviceSeen, maxSessionActive sql.NullTime
		if err := rows.Scan(&item.Member.ID, &item.Member.Kind, &item.Member.Handle, &item.Member.DisplayName, &avatar, &role, &item.Member.Status, &item.DeviceCount, &item.SessionCount, &maxDeviceSeen, &maxSessionActive); err != nil {
			return nil, nil, err
		}
		item.Member.AvatarURL = nullStringPointer(avatar)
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
		items = append(items, item)
	}
	return items, rows.Err()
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
	return nil
}

func (s *SQLBackend) GetMember(ctx context.Context, companyID, memberID string) (Member, error) {
	var member Member
	var avatar, role sql.NullString
	err := s.DB.QueryRowContext(ctx, `SELECT m.id,m.kind,m.handle,m.display_name,m.avatar_url,LOWER(COALESCE(r.role, wi.role)),m.status
		FROM company_member_roles r JOIN members m ON m.id=r.member_id
		LEFT JOIN web_identities wi ON wi.company_id=r.company_id AND wi.member_id=m.id
		WHERE r.company_id=? AND m.id=?`, companyID, memberID).
		Scan(&member.ID, &member.Kind, &member.Handle, &member.DisplayName, &avatar, &role, &member.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return Member{}, ErrNotFound
	}
	if err != nil {
		return Member{}, err
	}
	member.AvatarURL = nullStringPointer(avatar)
	member.Role = nullStringPointer(role)
	return member, nil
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
	err = tx.QueryRowContext(ctx, `SELECT m.status,r.role FROM members m JOIN company_member_roles r ON r.member_id=m.id AND r.company_id=? WHERE m.id=? FOR UPDATE`, companyID, memberID).Scan(&status, &role)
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

func (s *SQLBackend) ListChannels(ctx context.Context, companyID, cursor string, limit int) ([]ConversationSummary, *string, error) {
	offset, limit, err := cursorPage(cursor, limit)
	if err != nil {
		return nil, nil, err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT c.id,c.name,c.topic,c.discoverable,c.archived_at FROM admin_channel_companies a
		JOIN conversations c ON c.id=a.conversation_id WHERE a.company_id=? AND a.deleted_at IS NULL AND c.kind='channel'
		ORDER BY c.id LIMIT ? OFFSET ?`, companyID, limit+1, offset)
	if err != nil {
		return nil, nil, err
	}
	items, err := s.scanChannels(ctx, rows)
	if err != nil {
		return nil, nil, err
	}
	items, next := trimPage(items, offset, limit)
	return items, next, nil
}

func (s *SQLBackend) GetChannel(ctx context.Context, companyID, channelID string) (ConversationSummary, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT c.id,c.name,c.topic,c.discoverable,c.archived_at FROM admin_channel_companies a
		JOIN conversations c ON c.id=a.conversation_id WHERE a.company_id=? AND a.conversation_id=? AND a.deleted_at IS NULL AND c.kind='channel'`, companyID, channelID)
	if err != nil {
		return ConversationSummary{}, err
	}
	items, err := s.scanChannels(ctx, rows)
	if err != nil {
		return ConversationSummary{}, err
	}
	if len(items) == 0 {
		return ConversationSummary{}, ErrNotFound
	}
	return items[0], nil
}

func (s *SQLBackend) scanChannels(ctx context.Context, rows *sql.Rows) ([]ConversationSummary, error) {
	defer rows.Close()
	items := []ConversationSummary{}
	for rows.Next() {
		var item ConversationSummary
		var name, topic sql.NullString
		var archived sql.NullTime
		if err := rows.Scan(&item.ID, &name, &topic, &item.Discoverable, &archived); err != nil {
			return nil, err
		}
		item.Kind = "channel"
		item.Name = nullStringPointer(name)
		item.Topic = nullStringPointer(topic)
		item.ArchivedAt = nullTimePointer(archived)
		members, err := s.channelMembers(ctx, item.ID)
		if err != nil {
			return nil, err
		}
		item.Members = members
		items = append(items, item)
	}
	return items, rows.Err()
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
		if _, err := s.DB.ExecContext(ctx, `UPDATE conversations SET name=? WHERE id=? AND kind='channel'`, name, channelID); err != nil {
			return ConversationSummary{}, err
		}
	}
	if req.Topic != nil {
		if len(*req.Topic) > 512 {
			return ConversationSummary{}, ErrValidation
		}
		if _, err := s.DB.ExecContext(ctx, `UPDATE conversations SET topic=? WHERE id=? AND kind='channel'`, *req.Topic, channelID); err != nil {
			return ConversationSummary{}, err
		}
	}
	if req.Discoverable != nil {
		if _, err := s.DB.ExecContext(ctx, `UPDATE conversations SET discoverable=? WHERE id=? AND kind='channel'`, *req.Discoverable, channelID); err != nil {
			return ConversationSummary{}, err
		}
	}
	return s.GetChannel(ctx, companyID, channelID)
}

func (s *SQLBackend) SetChannelArchived(ctx context.Context, companyID, channelID string, archived bool) (ConversationSummary, error) {
	if _, err := s.GetChannel(ctx, companyID, channelID); err != nil {
		return ConversationSummary{}, err
	}
	var value any
	if archived {
		value = s.now()
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE conversations SET archived_at=? WHERE id=? AND kind='channel'`, value, channelID); err != nil {
		return ConversationSummary{}, err
	}
	return s.GetChannel(ctx, companyID, channelID)
}

func (s *SQLBackend) DeleteChannel(ctx context.Context, companyID, channelID string) error {
	result, err := s.DB.ExecContext(ctx, `UPDATE admin_channel_companies SET deleted_at=? WHERE company_id=? AND conversation_id=? AND deleted_at IS NULL`, s.now(), companyID, channelID)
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

func (s *SQLBackend) ListBots(ctx context.Context, companyID string) ([]Bot, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT m.id,m.handle,m.display_name,m.avatar_url,m.status,m.owner_member_id,m.host_device_id,m.host_label,
		d.last_seen_at,COALESCE(p.allowed,FALSE),COALESCE(p.pending,FALSE)
		FROM company_member_roles r JOIN members m ON m.owner_member_id=r.member_id AND m.kind='bot'
		LEFT JOIN trusted_devices d ON d.id=m.host_device_id
		LEFT JOIN admin_bot_external_channels p ON p.company_id=r.company_id AND p.bot_id=m.id
		WHERE r.company_id=? ORDER BY m.id`, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Bot{}
	for rows.Next() {
		var bot Bot
		var avatar, owner, host, label sql.NullString
		var lastSeen sql.NullTime
		if err := rows.Scan(&bot.Member.ID, &bot.Member.Handle, &bot.Member.DisplayName, &avatar, &bot.Member.Status, &owner, &host, &label, &lastSeen, &bot.ExternalChannelsAllowed, &bot.ExternalChannelsPending); err != nil {
			return nil, err
		}
		bot.Member.Kind = "bot"
		bot.Member.AvatarURL = nullStringPointer(avatar)
		bot.OwnerMemberID = owner.String
		bot.HostDeviceID = host.String
		bot.HostLabel = label.String
		bot.Member.HostDeviceID = nullStringPointer(host)
		bot.Member.HostLabel = nullStringPointer(label)
		bot.LastActiveAt = nullTimePointer(lastSeen)
		bot.Member.LastActiveAt = bot.LastActiveAt
		presence := "offline"
		if bot.HostDeviceID != "" && s.IsDeviceConnected != nil && s.IsDeviceConnected(bot.HostDeviceID) {
			presence = "online"
		}
		bot.Presence = presence
		bot.Member.Presence = presence
		items = append(items, bot)
	}
	return items, rows.Err()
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
