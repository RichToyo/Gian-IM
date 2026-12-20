package webauth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/avatar"
	"github.com/RichToyo/Gian-IM/server/internal/model"
)

type MySQLStore struct {
	db                 *sql.DB
	consumeAdminInvite func(context.Context, string, time.Time) (string, string, error)
}

func NewMySQLStore(db *sql.DB) *MySQLStore { return &MySQLStore{db: db} }

func (s *MySQLStore) SetAdminInviteConsumer(consume func(context.Context, string, time.Time) (string, string, error)) {
	s.consumeAdminInvite = consume
}

type setupPayload struct {
	TargetMemberID string `json:"target_member_id,omitempty"`
}

func (s *MySQLStore) BootstrapRequired(ctx context.Context) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM web_identities WHERE role='owner'").Scan(&count)
	return count == 0, err
}
func (s *MySQLStore) CompanyConfig(ctx context.Context) (bool, bool, error) {
	var allow, member int
	err := s.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(allow_registration),0), (SELECT COUNT(*) FROM web_identities WHERE role='member') FROM web_companies").Scan(&allow, &member)
	return allow > 0, member > 0, err
}

func (s *MySQLStore) VerifyBootstrapToken(ctx context.Context, hash string, now time.Time) (Setup, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Setup{}, err
	}
	defer tx.Rollback()
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM web_identities WHERE role='owner'").Scan(&count); err != nil {
		return Setup{}, err
	}
	if count > 0 {
		return Setup{}, ErrAlreadyInitialized
	}
	var id string
	err = tx.QueryRowContext(ctx, "SELECT id FROM web_bootstrap_tokens WHERE token_hash=? AND consumed_at IS NULL AND expires_at>? FOR UPDATE", hash, now).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return Setup{}, ErrInvalidCredentials
	}
	if err != nil {
		return Setup{}, err
	}
	setup := Setup{ID: randomID(), Kind: "bootstrap", ExpiresAt: now.Add(SetupExpiry)}
	if _, err = tx.ExecContext(ctx, "INSERT INTO web_setups(id,kind,expires_at) VALUES(?,?,?)", setup.ID, setup.Kind, setup.ExpiresAt); err != nil {
		return Setup{}, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE web_bootstrap_tokens SET consumed_at=? WHERE id=?", now, id); err != nil {
		return Setup{}, err
	}
	return setup, tx.Commit()
}

func (s *MySQLStore) VerifyInvite(ctx context.Context, hash string, now time.Time) (Setup, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Setup{}, err
	}
	defer tx.Rollback()
	var id, company string
	var targetMemberNS sql.NullString
	err = tx.QueryRowContext(ctx, "SELECT id,company_id,target_member_id FROM web_invites WHERE code_hash=? AND purpose='web_registration' AND consumed_at IS NULL AND revoked_at IS NULL AND expires_at>? FOR UPDATE", hash, now).Scan(&id, &company, &targetMemberNS)
	targetMemberID := strings.TrimSpace(targetMemberNS.String)
	adminInvite := false
	if errors.Is(err, sql.ErrNoRows) && s.consumeAdminInvite != nil {
		company, targetMemberID, err = s.consumeAdminInvite(ctx, hash, now)
		targetMemberID = strings.TrimSpace(targetMemberID)
		if err == nil {
			adminInvite = true
		}
	}
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrInviteInvalid) {
		return Setup{}, ErrInviteInvalid
	}
	if err != nil {
		return Setup{}, err
	}
	setup := Setup{ID: randomID(), Kind: "registration", CompanyID: company, InviteID: id, TargetMemberID: targetMemberID, ExpiresAt: now.Add(SetupExpiry)}
	var payload any
	if targetMemberID != "" {
		raw, err := json.Marshal(setupPayload{TargetMemberID: targetMemberID})
		if err != nil {
			return Setup{}, err
		}
		payload = raw
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO web_setups(id,kind,company_id,invite_id,payload,expires_at) VALUES(?,?,?,?,?,?)", setup.ID, setup.Kind, company, nullIfEmpty(id), payload, setup.ExpiresAt); err != nil {
		return Setup{}, err
	}
	if !adminInvite {
		if _, err = tx.ExecContext(ctx, "UPDATE web_invites SET consumed_at=? WHERE id=?", now, id); err != nil {
			return Setup{}, err
		}
	}
	return setup, tx.Commit()
}
func (s *MySQLStore) GetSetup(ctx context.Context, id string) (Setup, error) {
	return scanSetup(s.db.QueryRowContext(ctx, "SELECT id,kind,company_id,invite_id,identity_id,secret,payload,expires_at FROM web_setups WHERE id=? AND completed_at IS NULL", id))
}
func (s *MySQLStore) SetSetupSecret(ctx context.Context, id, secret string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE web_setups SET secret=? WHERE id=? AND completed_at IS NULL", secret, id)
	return err
}

func (s *MySQLStore) CompleteAccount(ctx context.Context, setupID string, in AccountInput) (Identity, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Identity{}, err
	}
	defer tx.Rollback()
	setup, err := getSetupTx(ctx, tx, setupID)
	if err != nil {
		return Identity{}, err
	}
	role := "member"
	companyID := setup.CompanyID
	bootstrapLocked := false
	defer func() {
		if bootstrapLocked {
			_, _ = tx.ExecContext(context.Background(), "SELECT RELEASE_LOCK('gian_im_web_bootstrap')")
		}
	}()
	if setup.Kind == "bootstrap" {
		var acquired int
		if err := tx.QueryRowContext(ctx, "SELECT GET_LOCK('gian_im_web_bootstrap',10)").Scan(&acquired); err != nil || acquired != 1 {
			return Identity{}, ErrConflict
		}
		bootstrapLocked = true
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM web_identities WHERE role='owner' FOR UPDATE").Scan(&count); err != nil {
			return Identity{}, err
		}
		if count > 0 {
			return Identity{}, ErrAlreadyInitialized
		}
		companyID = randomID()
		if _, err := tx.ExecContext(ctx, "INSERT INTO web_companies(id,name,normalized_name) VALUES(?,?,?)", companyID, strings.TrimSpace(in.CompanyName), strings.ToLower(strings.TrimSpace(in.CompanyName))); err != nil {
			return Identity{}, err
		}
		role = "owner"
	}
	identityID := randomID()
	targetMemberID := ""
	if setup.Kind == "bootstrap" {
		targetMemberID = strings.TrimSpace(in.TargetMemberID)
	} else {
		targetMemberID = strings.TrimSpace(setup.TargetMemberID)
		if targetMemberID == "" && setup.InviteID != "" {
			var inviteTarget sql.NullString
			if err := tx.QueryRowContext(ctx, "SELECT target_member_id FROM web_invites WHERE id=?", setup.InviteID).Scan(&inviteTarget); err == nil {
				targetMemberID = strings.TrimSpace(inviteTarget.String)
			} else if !errors.Is(err, sql.ErrNoRows) {
				return Identity{}, err
			}
		}
	}
	memberID := ""
	if targetMemberID != "" {
		if err := verifyReusableTargetMemberTx(ctx, tx, companyID, targetMemberID); err != nil {
			return Identity{}, err
		}
		memberID = targetMemberID
	} else {
		memberID = "mem_" + randomID()
		baseHandle := in.Handle
		if len(baseHandle) > 55 {
			baseHandle = baseHandle[:55]
		}
		memberHandle := baseHandle + "_" + identityID[:8]
		if _, err := tx.ExecContext(ctx, "INSERT INTO members(id,kind,handle,display_name) VALUES(?,'human',?,?)", memberID, memberHandle, strings.TrimSpace(in.DisplayName)); err != nil {
			return Identity{}, err
		}
	}
	identifier := in.Handle
	if role == "owner" {
		identifier = ""
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO web_identities(id,company_id,member_id,role,identifier,normalized_identifier,email,display_name,handle,password_hash) VALUES(?,?,?,?,?,?,?,?,?,?)", identityID, companyID, memberID, role, identifier, strings.ToLower(identifier), in.Email, strings.TrimSpace(in.DisplayName), in.Handle, in.PasswordHash)
	if err != nil {
		return Identity{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO company_member_roles(company_id,member_id,role) VALUES(?,?,IF(?='owner','Owner','Member')) ON DUPLICATE KEY UPDATE role=role", companyID, memberID, role); err != nil {
		return Identity{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE web_setups SET identity_id=? WHERE id=?", identityID, setupID); err != nil {
		return Identity{}, err
	}
	if bootstrapLocked {
		if _, err := tx.ExecContext(ctx, "SELECT RELEASE_LOCK('gian_im_web_bootstrap')"); err != nil {
			return Identity{}, err
		}
		bootstrapLocked = false
	}
	if err := tx.Commit(); err != nil {
		return Identity{}, err
	}
	return s.FindIdentityByID(ctx, identityID)
}
func verifyReusableTargetMemberTx(ctx context.Context, tx *sql.Tx, companyID, targetMemberID string) error {
	var kind, status string
	err := tx.QueryRowContext(ctx, "SELECT kind,status FROM members WHERE id=? FOR UPDATE", targetMemberID).Scan(&kind, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if kind != "human" || status != "active" {
		return ErrConflict
	}
	var otherCompany int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM company_member_roles WHERE member_id=? AND company_id<>?", targetMemberID, companyID).Scan(&otherCompany); err != nil {
		return err
	}
	if otherCompany > 0 {
		return ErrConflict
	}
	var bound int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM web_identities WHERE member_id=? FOR UPDATE", targetMemberID).Scan(&bound); err != nil {
		return err
	}
	if bound > 0 {
		return ErrConflict
	}
	return nil
}

func scanSetup(row interface{ Scan(...any) error }) (Setup, error) {
	var setup Setup
	var company, invite, identity, secret, payload sql.NullString
	err := row.Scan(&setup.ID, &setup.Kind, &company, &invite, &identity, &secret, &payload, &setup.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Setup{}, ErrValidation
	}
	setup.CompanyID = company.String
	setup.InviteID = invite.String
	setup.IdentityID = identity.String
	setup.Secret = secret.String
	if payload.Valid && strings.TrimSpace(payload.String) != "" {
		var parsed setupPayload
		if json.Unmarshal([]byte(payload.String), &parsed) == nil {
			setup.TargetMemberID = strings.TrimSpace(parsed.TargetMemberID)
		}
	}
	return setup, err
}

func getSetupTx(ctx context.Context, tx *sql.Tx, id string) (Setup, error) {
	return scanSetup(tx.QueryRowContext(ctx, "SELECT id,kind,company_id,invite_id,identity_id,secret,payload,expires_at FROM web_setups WHERE id=? AND completed_at IS NULL FOR UPDATE", id))
}

const identitySelect = `SELECT i.id,i.company_id,i.member_id,i.role,COALESCE(i.identifier,''),COALESCE(i.normalized_identifier,''),i.email,i.display_name,i.handle,i.password_hash,COALESCE(i.totp_secret,''),COALESCE(i.totp_pending_secret,''),i.totp_last_step,i.must_rebind_totp,c.name,c.normalized_name,c.logo_url,c.allow_registration,m.avatar_url,COALESCE(JSON_CONTAINS_PATH(m.metadata, 'one', '$.look.dataUrl'), 0) FROM web_identities i JOIN web_companies c ON c.id=i.company_id JOIN members m ON m.id=i.member_id AND m.status='active' `

func scanIdentity(row interface{ Scan(...any) error }) (Identity, error) {
	var id Identity
	var email, logo, avatarVal sql.NullString
	var normalizedCompany string
	var last sql.NullInt64
	var allow, hasInlineAvatar bool
	err := row.Scan(&id.ID, &id.Company.ID, &id.MemberID, &id.Role, &id.Identifier, &id.NormalizedIdentifier, &email, &id.DisplayName, &id.Handle, &id.PasswordHash, &id.TOTPSecret, &id.TOTPPendingSecret, &last, &id.MustRebindTOTP, &id.Company.Name, &normalizedCompany, &logo, &allow, &avatarVal, &hasInlineAvatar)
	if errors.Is(err, sql.ErrNoRows) {
		return Identity{}, ErrInvalidCredentials
	}
	if last.Valid {
		id.TOTPLastStep = &last.Int64
	}
	id.Email = nullString(email)
	id.Company.LogoURL = nullString(logo)
	id.Company.AllowRegistration = allow
	id.AvatarURL = resolveIdentityAvatarURL(id.MemberID, id.Role, avatarVal, hasInlineAvatar)
	return id, err
}

func resolveIdentityAvatarURL(memberID, role string, stored sql.NullString, hasInlineAvatar bool) *string {
	if stored.Valid {
		trimmed := strings.TrimSpace(stored.String)
		if trimmed != "" {
			if strings.HasPrefix(trimmed, "https://") || strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "/") {
				return &trimmed
			}
			if strings.EqualFold(role, "owner") {
				u := avatar.AdminAvatarPath(memberID)
				return &u
			}
		}
	}
	if hasInlineAvatar && strings.EqualFold(role, "owner") {
		u := avatar.AdminAvatarPath(memberID)
		return &u
	}
	return nil
}
func nullString(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	value := v.String
	return &value
}
func (s *MySQLStore) FindIdentity(ctx context.Context, company string, identifier *string) (Identity, error) {
	if identifier == nil {
		return scanIdentity(s.db.QueryRowContext(ctx, identitySelect+"WHERE c.normalized_name=? AND i.role='owner'", strings.ToLower(strings.TrimSpace(company))))
	}
	normalized := strings.ToLower(strings.TrimSpace(*identifier))
	return scanIdentity(s.db.QueryRowContext(ctx, identitySelect+"WHERE c.normalized_name=? AND (i.normalized_identifier=? OR LOWER(i.handle)=? OR LOWER(i.email)=?)", strings.ToLower(strings.TrimSpace(company)), normalized, normalized, normalized))
}
func (s *MySQLStore) FindIdentityByID(ctx context.Context, id string) (Identity, error) {
	return scanIdentity(s.db.QueryRowContext(ctx, identitySelect+"WHERE i.id=? OR i.member_id=? LIMIT 1", id, id))
}
func (s *MySQLStore) BeginRebind(ctx context.Context, id, secret string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE web_identities SET totp_pending_secret=? WHERE id=?", secret, id)
	return err
}

func (s *MySQLStore) ConfirmTOTP(ctx context.Context, identityID string, setupID *string, secret string, step int64, codes []string, session *Session, now time.Time) (ConfirmResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ConfirmResult{}, err
	}
	defer tx.Rollback()
	var last sql.NullInt64
	var previousSecret sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT totp_secret,totp_last_step FROM web_identities WHERE id=? FOR UPDATE", identityID).Scan(&previousSecret, &last); err != nil {
		return ConfirmResult{}, ErrInvalidCredentials
	}
	if previousSecret.Valid && previousSecret.String == secret && last.Valid && step <= last.Int64 {
		return ConfirmResult{}, ErrInvalidCredentials
	}
	if _, err := tx.ExecContext(ctx, "UPDATE web_identities SET totp_secret=?,totp_pending_secret=NULL,totp_last_step=?,must_rebind_totp=FALSE WHERE id=?", secret, step, identityID); err != nil {
		return ConfirmResult{}, err
	}
	if err := replaceRecoveryTx(ctx, tx, identityID, codes); err != nil {
		return ConfirmResult{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE web_sessions SET revoked_at=? WHERE identity_id=? AND revoked_at IS NULL", now, identityID); err != nil {
		return ConfirmResult{}, err
	}
	if session != nil {
		if err := insertSessionTx(ctx, tx, *session); err != nil {
			return ConfirmResult{}, err
		}
	}
	if setupID != nil {
		if _, err := tx.ExecContext(ctx, "UPDATE web_setups SET completed_at=? WHERE id=?", now, *setupID); err != nil {
			return ConfirmResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return ConfirmResult{}, err
	}
	identity, err := s.FindIdentityByID(ctx, identityID)
	return ConfirmResult{Identity: identity, Session: session}, err
}
func replaceRecoveryTx(ctx context.Context, tx *sql.Tx, id string, codes []string) error {
	if codes == nil {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM web_recovery_codes WHERE identity_id=?", id); err != nil {
		return err
	}
	for _, code := range codes {
		if _, err := tx.ExecContext(ctx, "INSERT INTO web_recovery_codes(identity_id,code_hash) VALUES(?,?)", id, HashToken(NormalizeRecoveryCode(code))); err != nil {
			return err
		}
	}
	return nil
}
func insertSessionTx(ctx context.Context, tx *sql.Tx, s Session) error {
	if _, err := tx.ExecContext(ctx, "INSERT INTO web_sessions(id,identity_id,token_hash,csrf_hash,restricted,created_at,last_active_at,expires_at,absolute_expires_at,ip,user_agent) VALUES(?,?,?,?,?,?,?,?,?,?,?)", s.ID, s.IdentityID, s.TokenHash, s.CSRFHash, s.Restricted, s.CreatedAt, s.LastActiveAt, s.ExpiresAt, s.AbsoluteExpiresAt, nullIfEmpty(s.IP), nullIfEmpty(s.UserAgent)); err != nil {
		return err
	}
	var memberID string
	if err := tx.QueryRowContext(ctx, "SELECT member_id FROM web_identities WHERE id=?", s.IdentityID).Scan(&memberID); err != nil {
		return err
	}
	publicKey, err := NewOpaqueToken()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO trusted_devices(id,member_id,device_label,platform,public_key,last_seen_at,created_at) VALUES(?,?, 'Remote Web', 'unknown', ?, ?, ?)", WebDeviceID(s.ID), memberID, publicKey, s.LastActiveAt, s.CreatedAt); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO web_clients(session_id,member_id,connected_at) VALUES(?,?,?)", s.ID, memberID, s.CreatedAt)
	return err
}

func WebDeviceID(sessionID string) string { return "webdev_" + sessionID }

func (s *MySQLStore) WebSenderDeviceID(ctx context.Context, sessionID, memberID string) (string, error) {
	var persisted string
	err := s.db.QueryRowContext(ctx, "SELECT session_id FROM web_clients WHERE session_id=? AND member_id=?", sessionID, memberID).Scan(&persisted)
	if err != nil {
		return "", err
	}
	return WebDeviceID(persisted), nil
}
func nullIfEmpty(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func (s *MySQLStore) CompleteLogin(ctx context.Context, identityID string, recoveryHash *string, session Session, now time.Time, code string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var secret string
	var last sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT totp_secret,totp_last_step FROM web_identities WHERE id=? FOR UPDATE", identityID).Scan(&secret, &last); err != nil {
		return ErrInvalidCredentials
	}
	if recoveryHash != nil {
		var found string
		err := tx.QueryRowContext(ctx, "SELECT code_hash FROM web_recovery_codes WHERE identity_id=? AND code_hash=? AND consumed_at IS NULL FOR UPDATE", identityID, *recoveryHash).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrInvalidCredentials
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE web_recovery_codes SET consumed_at=? WHERE identity_id=? AND code_hash=?", now, identityID, *recoveryHash); err != nil {
			return err
		}
		session.Restricted = true
		if _, err := tx.ExecContext(ctx, "UPDATE web_identities SET must_rebind_totp=TRUE,totp_secret=NULL,totp_pending_secret=NULL,totp_last_step=NULL WHERE id=?", identityID); err != nil {
			return err
		}
	} else {
		step, ok := MatchTOTP(secret, code, now)
		if !ok || (last.Valid && step <= last.Int64) {
			return ErrInvalidCredentials
		}
		if _, err := tx.ExecContext(ctx, "UPDATE web_identities SET totp_last_step=? WHERE id=?", step, identityID); err != nil {
			return err
		}
	}
	if recoveryHash != nil {
		if _, err := tx.ExecContext(ctx, "UPDATE web_sessions SET revoked_at=? WHERE identity_id=? AND revoked_at IS NULL", now, identityID); err != nil {
			return err
		}
	}
	if err := insertSessionTx(ctx, tx, session); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO web_login_failures(identity_id,failures) VALUES(?,0) ON DUPLICATE KEY UPDATE failures=0", identityID); err != nil {
		return err
	}
	if err := insertSecurityNoticeTx(ctx, tx, identityID, map[bool]string{true: "recovery_login", false: "login"}[recoveryHash != nil], map[bool]string{true: "Recovery-code login; authenticator rebind required", false: "New Web login"}[recoveryHash != nil], now); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *MySQLStore) RecordLoginFailure(ctx context.Context, id string, now time.Time) (int, error) {
	_, err := s.db.ExecContext(ctx, "INSERT INTO web_login_failures(identity_id,failures,updated_at) VALUES(?,1,?) ON DUPLICATE KEY UPDATE failures=failures+1,updated_at=?", id, now, now)
	if err != nil {
		return 0, err
	}
	var count int
	err = s.db.QueryRowContext(ctx, "SELECT failures FROM web_login_failures WHERE identity_id=?", id).Scan(&count)
	return count, err
}
func (s *MySQLStore) InsertSecurityNotice(ctx context.Context, id, kind, body string, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := insertSecurityNoticeTx(ctx, tx, id, kind, body, now); err != nil {
		return err
	}
	return tx.Commit()
}
func insertSecurityNoticeTx(ctx context.Context, tx *sql.Tx, identityID, kind, body string, now time.Time) error {
	var memberID string
	if err := tx.QueryRowContext(ctx, "SELECT member_id FROM web_identities WHERE id=?", identityID).Scan(&memberID); err != nil {
		return err
	}
	dmKey := "security:" + memberID
	var conversationID string
	err := tx.QueryRowContext(ctx, "SELECT id FROM conversations WHERE dm_key=?", dmKey).Scan(&conversationID)
	if errors.Is(err, sql.ErrNoRows) {
		conversationID = "conv_" + randomID()
		if _, err = tx.ExecContext(ctx, "INSERT INTO conversations(id,kind,dm_key,created_by_member_id) VALUES(?,'dm',?,?)", conversationID, dmKey, memberID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO conversation_members(conversation_id,member_id,added_by_member_id) VALUES(?,?,?)", conversationID, memberID, memberID); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	messageID := "msg_" + randomID()
	clientMsgID := randomID()
	createdAt := now.UTC().Truncate(time.Millisecond)
	payload, _ := json.Marshal(map[string]any{"notice": kind, "description": body})
	if _, err := tx.ExecContext(ctx, "INSERT INTO messages(id,conversation_id,sender_member_id,sender_device_id,client_msg_id,kind,body,data,mentions,created_at) VALUES(?,?,?,NULL,?,'security_notice',?,?,'[]',?)", messageID, conversationID, memberID, clientMsgID, body, payload, createdAt); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE conversations SET last_message_id=?,last_message_at=? WHERE id=?", messageID, createdAt, conversationID); err != nil {
		return err
	}
	eventPayload, err := json.Marshal(model.MessageCreatedPayload{
		Message: model.Message{
			ID:             messageID,
			ConversationID: conversationID,
			SenderMemberID: memberID,
			ClientMsgID:    clientMsgID,
			Body:           body,
			Mentions:       []string{},
			CreatedAt:      model.NewTimestamp(createdAt),
		},
	})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO events(event_id,type,conversation_id,actor_member_id,payload,occurred_at) VALUES(?,'message.created',?,?,?,? )", "evt_"+randomID(), conversationID, memberID, eventPayload, createdAt)
	return err
}
func (s *MySQLStore) SecurityNotices(ctx context.Context, id string) ([]SecurityNotice, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT m.id,m.sender_member_id,JSON_UNQUOTE(JSON_EXTRACT(m.data,'$.notice')),m.body,m.created_at FROM messages m JOIN web_identities i ON i.member_id=m.sender_member_id WHERE i.id=? AND m.kind='security_notice' ORDER BY m.created_at", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []SecurityNotice{}
	for rows.Next() {
		var n SecurityNotice
		if err := rows.Scan(&n.ID, &n.MemberID, &n.Kind, &n.Body, &n.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, n)
	}
	return result, rows.Err()
}

func scanSession(row interface{ Scan(...any) error }) (Session, error) {
	var s Session
	var revoked sql.NullTime
	var ip, ua sql.NullString
	err := row.Scan(&s.ID, &s.IdentityID, &s.TokenHash, &s.CSRFHash, &s.Restricted, &s.CreatedAt, &s.LastActiveAt, &s.ExpiresAt, &s.AbsoluteExpiresAt, &revoked, &ip, &ua)
	if revoked.Valid {
		s.RevokedAt = &revoked.Time
	}
	s.IP = ip.String
	s.UserAgent = ua.String
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrSessionExpired
	}
	return s, err
}

const sessionSelect = "SELECT id,identity_id,token_hash,csrf_hash,restricted,created_at,last_active_at,expires_at,absolute_expires_at,revoked_at,ip,user_agent FROM web_sessions "

func (s *MySQLStore) GetSession(ctx context.Context, hash string, now time.Time, touch bool) (Session, Identity, error) {
	session, err := scanSession(s.db.QueryRowContext(ctx, sessionSelect+"WHERE token_hash=?", hash))
	if err != nil {
		return Session{}, Identity{}, err
	}
	if session.RevokedAt != nil {
		return Session{}, Identity{}, ErrSessionRevoked
	}
	if !now.Before(session.ExpiresAt) || !now.Before(session.AbsoluteExpiresAt) {
		return Session{}, Identity{}, ErrSessionExpired
	}
	if touch {
		session.LastActiveAt = now
		session.ExpiresAt = minTime(now.Add(IdleExpiry), session.AbsoluteExpiresAt)
		if _, err := s.db.ExecContext(ctx, "UPDATE web_sessions SET last_active_at=?,expires_at=? WHERE id=? AND revoked_at IS NULL", session.LastActiveAt, session.ExpiresAt, session.ID); err != nil {
			return Session{}, Identity{}, err
		}
		_, _ = s.db.ExecContext(ctx, "UPDATE trusted_devices SET last_seen_at=? WHERE id=?", session.LastActiveAt, WebDeviceID(session.ID))
	}
	identity, err := s.FindIdentityByID(ctx, session.IdentityID)
	return session, identity, err
}
func (s *MySQLStore) RotateSession(ctx context.Context, old string, next Session, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := scanSession(tx.QueryRowContext(ctx, sessionSelect+"WHERE token_hash=? FOR UPDATE", old))
	if err != nil {
		return err
	}
	if current.RevokedAt != nil {
		return ErrSessionRevoked
	}
	if !now.Before(current.ExpiresAt) {
		return ErrSessionExpired
	}
	next.ExpiresAt = minTime(now.Add(IdleExpiry), next.AbsoluteExpiresAt)
	if _, err := tx.ExecContext(ctx, "UPDATE web_sessions SET revoked_at=? WHERE id=?", now, current.ID); err != nil {
		return err
	}
	if err := insertSessionTx(ctx, tx, next); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *MySQLStore) RevokeSession(ctx context.Context, hash string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, "UPDATE web_sessions SET revoked_at=? WHERE token_hash=?", now, hash)
	return err
}
func (s *MySQLStore) RevokeAll(ctx context.Context, id string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, "UPDATE web_sessions SET revoked_at=? WHERE identity_id=? AND revoked_at IS NULL", now, id)
	return err
}
func (s *MySQLStore) UpdatePassword(ctx context.Context, id, passwordHash, keepSessionID string, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE web_identities SET password_hash=? WHERE id=?", passwordHash, id)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrInvalidCredentials
	}
	if _, err := tx.ExecContext(ctx, "UPDATE web_sessions SET revoked_at=? WHERE identity_id=? AND id<>? AND revoked_at IS NULL", now, id, keepSessionID); err != nil {
		return err
	}
	if err := insertSecurityNoticeTx(ctx, tx, id, "password_changed", "Web account password changed", now); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *MySQLStore) RegenerateRecovery(ctx context.Context, id, _ string, step int64, codes []string, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var last sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT totp_last_step FROM web_identities WHERE id=? FOR UPDATE", id).Scan(&last); err != nil {
		return ErrInvalidCredentials
	}
	if last.Valid && step <= last.Int64 {
		return ErrInvalidCredentials
	}
	if _, err := tx.ExecContext(ctx, "UPDATE web_identities SET totp_last_step=? WHERE id=?", step, id); err != nil {
		return err
	}
	if err := replaceRecoveryTx(ctx, tx, id, codes); err != nil {
		return err
	}
	_ = now
	return tx.Commit()
}
func (s *MySQLStore) LatestSeq(ctx context.Context, _ string) (uint64, error) {
	var seq uint64
	err := s.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq),0) FROM events").Scan(&seq)
	return seq, err
}
func (s *MySQLStore) Events(ctx context.Context, id Identity, after uint64, limit int) ([]Event, uint64, error) {
	latest, err := s.LatestSeq(ctx, id.Company.ID)
	if err != nil {
		return nil, 0, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT e.seq,e.type,e.conversation_id,JSON_UNQUOTE(JSON_EXTRACT(e.payload,'$.message.id')),e.payload,e.occurred_at FROM events e WHERE e.seq>? AND (e.type='member.updated' OR e.affected_member_id=? OR (e.conversation_id IS NOT NULL AND EXISTS(SELECT 1 FROM conversation_members cm WHERE cm.conversation_id=e.conversation_id AND cm.member_id=?))) ORDER BY e.seq ASC LIMIT ?`, after, id.MemberID, id.MemberID, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	events := []Event{}
	for rows.Next() {
		var event Event
		var conv, message sql.NullString
		if err := rows.Scan(&event.Seq, &event.Type, &conv, &message, &event.Data, &event.CreatedAt); err != nil {
			return nil, 0, err
		}
		event.ConversationID = nullString(conv)
		event.MessageID = nullString(message)
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return events, latest, nil
}
func (s *MySQLStore) Unread(ctx context.Context, id Identity) ([]UnreadSummary, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT c.id,COUNT(m.id),COALESCE(SUM(JSON_CONTAINS(m.mentions,JSON_QUOTE(?))),0) FROM conversations c JOIN conversation_members cm ON cm.conversation_id=c.id AND cm.member_id=? LEFT JOIN read_cursors rc ON rc.conversation_id=c.id AND rc.member_id=? LEFT JOIN messages mr ON mr.id=rc.last_read_message_id LEFT JOIN messages m ON m.conversation_id=c.id AND m.sender_member_id<>? AND (mr.id IS NULL OR m.created_at>mr.created_at OR (m.created_at=mr.created_at AND m.id>mr.id)) GROUP BY c.id`, id.MemberID, id.MemberID, id.MemberID, id.MemberID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []UnreadSummary{}
	for rows.Next() {
		var item UnreadSummary
		if err := rows.Scan(&item.ConversationID, &item.UnreadCount, &item.MentionCount); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (s *MySQLStore) CreateBootstrapToken(ctx context.Context, token string, expires time.Time) error {
	required, err := s.BootstrapRequired(ctx)
	if err != nil {
		return err
	}
	if !required {
		return ErrAlreadyInitialized
	}
	_, err = s.db.ExecContext(ctx, "INSERT INTO web_bootstrap_tokens(id,token_hash,expires_at) VALUES(?,?,?)", randomID(), HashToken(token), expires)
	return err
}
func (s *MySQLStore) CreateInvite(ctx context.Context, companyID, issuer, code string, expires time.Time) error {
	if len(code) < 8 {
		return fmt.Errorf("invite too short")
	}
	_, err := s.db.ExecContext(ctx, "INSERT INTO web_invites(id,company_id,code_hash,code_suffix,issued_by,expires_at) VALUES(?,?,?,?,?,?)", randomID(), companyID, HashToken(strings.ToUpper(code)), code[len(code)-4:], issuer, expires)
	return err
}
