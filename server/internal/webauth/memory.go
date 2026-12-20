package webauth

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"
)

type memorySetup struct {
	Setup
	identityID string
	account    *AccountInput
}
type memoryRecovery struct {
	hash       string
	consumedAt *time.Time
}

type memoryInvite struct {
	companyID      string
	targetMemberID string
}
type memoryMember struct {
	id        string
	kind      string
	status    string
	companyID string
}

type MemoryStore struct {
	mu              sync.Mutex
	companies       map[string]Company
	members         map[string]memoryMember
	identities      map[string]Identity
	setups          map[string]*memorySetup
	bootstrapTokens map[string]time.Time
	invites         map[string]memoryInvite
	sessions        map[string]Session
	recovery        map[string]map[string]*time.Time
	failures        map[string]int
	notices         map[string][]SecurityNotice
	events          []Event
	latestSeq       uint64
	unread          map[string]UnreadSummary
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{companies: map[string]Company{}, members: map[string]memoryMember{}, identities: map[string]Identity{}, setups: map[string]*memorySetup{}, bootstrapTokens: map[string]time.Time{}, invites: map[string]memoryInvite{}, sessions: map[string]Session{}, recovery: map[string]map[string]*time.Time{}, failures: map[string]int{}, notices: map[string][]SecurityNotice{}, unread: map[string]UnreadSummary{}}
}

func (m *MemoryStore) AddMember(id, kind, status, companyID string) {
	m.mu.Lock()
	m.members[id] = memoryMember{id: id, kind: kind, status: status, companyID: companyID}
	m.mu.Unlock()
}

func (m *MemoryStore) CreateBootstrapToken(token string, expires time.Time) {
	m.mu.Lock()
	m.bootstrapTokens[HashToken(token)] = expires
	m.mu.Unlock()
}
func (m *MemoryStore) CreateInvite(companyID, code string) {
	m.CreateInviteWithTarget(companyID, code, "")
}
func (m *MemoryStore) CreateInviteWithTarget(companyID, code, targetMemberID string) {
	m.mu.Lock()
	m.invites[HashToken(strings.ToUpper(code))] = memoryInvite{companyID: companyID, targetMemberID: strings.TrimSpace(targetMemberID)}
	m.mu.Unlock()
}
func (m *MemoryStore) AddEvent(event Event) {
	m.mu.Lock()
	m.events = append(m.events, event)
	if event.Seq > m.latestSeq {
		m.latestSeq = event.Seq
	}
	m.mu.Unlock()
}
func (m *MemoryStore) SetLatestSeq(seq uint64) {
	m.mu.Lock()
	m.latestSeq = seq
	m.mu.Unlock()
}
func (m *MemoryStore) SetUnread(memberID string, summary UnreadSummary) {
	m.mu.Lock()
	m.unread[memberID+":"+summary.ConversationID] = summary
	m.mu.Unlock()
}

func (m *MemoryStore) BootstrapRequired(context.Context) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range m.identities {
		if id.Role == "owner" {
			return false, nil
		}
	}
	return true, nil
}
func (m *MemoryStore) CompanyConfig(context.Context) (bool, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	allow := false
	members := false
	for _, c := range m.companies {
		allow = allow || c.AllowRegistration
	}
	for _, id := range m.identities {
		if id.Role == "member" {
			members = true
		}
	}
	return allow, members, nil
}
func (m *MemoryStore) VerifyBootstrapToken(_ context.Context, hash string, now time.Time) (Setup, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	expires, ok := m.bootstrapTokens[hash]
	if !ok || !now.Before(expires) {
		return Setup{}, ErrInvalidCredentials
	}
	delete(m.bootstrapTokens, hash)
	setup := &memorySetup{Setup: Setup{ID: randomID(), Kind: "bootstrap", ExpiresAt: now.Add(SetupExpiry)}}
	m.setups[setup.ID] = setup
	return setup.Setup, nil
}
func (m *MemoryStore) VerifyInvite(_ context.Context, hash string, now time.Time) (Setup, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	invite, ok := m.invites[hash]
	if !ok {
		return Setup{}, ErrInviteInvalid
	}
	delete(m.invites, hash)
	setup := &memorySetup{Setup: Setup{ID: randomID(), Kind: "registration", CompanyID: invite.companyID, TargetMemberID: invite.targetMemberID, ExpiresAt: now.Add(SetupExpiry)}}
	m.setups[setup.ID] = setup
	return setup.Setup, nil
}
func (m *MemoryStore) GetSetup(_ context.Context, id string) (Setup, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	setup := m.setups[id]
	if setup == nil {
		return Setup{}, ErrValidation
	}
	return setup.Setup, nil
}
func (m *MemoryStore) SetSetupSecret(_ context.Context, id, secret string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	setup := m.setups[id]
	if setup == nil {
		return ErrValidation
	}
	setup.Secret = secret
	return nil
}
func (m *MemoryStore) CompleteAccount(_ context.Context, setupID string, in AccountInput) (Identity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	setup := m.setups[setupID]
	if setup == nil || setup.identityID != "" {
		return Identity{}, ErrConflict
	}
	companyID := setup.CompanyID
	role := "member"
	if setup.Kind == "bootstrap" {
		for _, id := range m.identities {
			if id.Role == "owner" {
				return Identity{}, ErrAlreadyInitialized
			}
		}
		companyID = randomID()
		normalized := strings.ToLower(strings.TrimSpace(in.CompanyName))
		for _, c := range m.companies {
			if strings.ToLower(c.Name) == normalized {
				return Identity{}, ErrConflict
			}
		}
		m.companies[companyID] = Company{ID: companyID, Name: strings.TrimSpace(in.CompanyName), AllowRegistration: true}
		role = "owner"
	}
	identityID := randomID()
	targetMemberID := ""
	if setup.Kind == "bootstrap" {
		targetMemberID = strings.TrimSpace(in.TargetMemberID)
	} else {
		targetMemberID = strings.TrimSpace(setup.TargetMemberID)
	}
	memberID := "mem_" + identityID
	var updatedMember memoryMember
	if targetMemberID != "" {
		existingMember, ok := m.members[targetMemberID]
		if !ok || existingMember.kind != "human" || existingMember.status != "active" {
			return Identity{}, ErrConflict
		}
		if existingMember.companyID != "" && existingMember.companyID != companyID {
			return Identity{}, ErrConflict
		}
		for _, existing := range m.identities {
			if existing.MemberID == targetMemberID {
				return Identity{}, ErrConflict
			}
		}
		memberID = targetMemberID
		existingMember.companyID = companyID
		updatedMember = existingMember
	} else {
		updatedMember = memoryMember{id: memberID, kind: "human", status: "active", companyID: companyID}
	}
	identity := Identity{ID: identityID, Company: m.companies[companyID], MemberID: memberID, Role: role, DisplayName: strings.TrimSpace(in.DisplayName), Handle: in.Handle, Email: in.Email, PasswordHash: in.PasswordHash}
	if role == "member" {
		identity.Identifier = in.Handle
		identity.NormalizedIdentifier = strings.ToLower(in.Handle)
		for _, existing := range m.identities {
			if existing.Company.ID == companyID && existing.NormalizedIdentifier == identity.NormalizedIdentifier {
				return Identity{}, ErrConflict
			}
		}
	}
	m.members[memberID] = updatedMember
	m.identities[identityID] = identity
	setup.identityID = identityID
	setup.IdentityID = identityID
	copy := in
	setup.account = &copy
	return identity, nil
}
func (m *MemoryStore) FindIdentity(_ context.Context, company string, identifier *string) (Identity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	normalizedCompany := strings.ToLower(strings.TrimSpace(company))
	normalizedID := strings.ToLower(strings.TrimSpace(stringValue(identifier)))
	for _, id := range m.identities {
		if strings.ToLower(id.Company.Name) != normalizedCompany {
			continue
		}
		if identifier == nil {
			if id.Role == "owner" {
				return id, nil
			}
		} else if id.NormalizedIdentifier == normalizedID || strings.ToLower(id.Handle) == normalizedID || (id.Email != nil && strings.ToLower(*id.Email) == normalizedID) {
			return id, nil
		}
	}
	return Identity{}, ErrInvalidCredentials
}
func (m *MemoryStore) FindIdentityByID(_ context.Context, id string) (Identity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	identity, ok := m.identities[id]
	if !ok {
		for _, candidate := range m.identities {
			if candidate.MemberID == id {
				return candidate, nil
			}
		}
		return Identity{}, ErrInvalidCredentials
	}
	return identity, nil
}
func (m *MemoryStore) BeginRebind(_ context.Context, id, secret string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	identity, ok := m.identities[id]
	if !ok {
		return ErrInvalidCredentials
	}
	identity.TOTPPendingSecret = secret
	m.identities[id] = identity
	return nil
}
func (m *MemoryStore) ConfirmTOTP(_ context.Context, identityID string, setupID *string, secret string, step int64, codes []string, session *Session, now time.Time) (ConfirmResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	identity, ok := m.identities[identityID]
	if !ok {
		return ConfirmResult{}, ErrInvalidCredentials
	}
	if identity.TOTPSecret == secret && identity.TOTPLastStep != nil && step <= *identity.TOTPLastStep {
		return ConfirmResult{}, ErrInvalidCredentials
	}
	identity.TOTPSecret = secret
	identity.TOTPPendingSecret = ""
	identity.TOTPLastStep = &step
	identity.MustRebindTOTP = false
	m.identities[identityID] = identity
	m.recovery[identityID] = map[string]*time.Time{}
	for _, code := range codes {
		m.recovery[identityID][HashToken(NormalizeRecoveryCode(code))] = nil
	}
	for key, existing := range m.sessions {
		if existing.IdentityID == identityID {
			revoked := now
			existing.RevokedAt = &revoked
			m.sessions[key] = existing
		}
	}
	if session != nil {
		m.sessions[session.TokenHash] = *session
	}
	if setupID != nil {
		delete(m.setups, *setupID)
	}
	return ConfirmResult{Identity: identity, Session: session}, nil
}
func (m *MemoryStore) CompleteLogin(_ context.Context, identityID string, recoveryHash *string, session Session, now time.Time, code string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	identity, ok := m.identities[identityID]
	if !ok {
		return ErrInvalidCredentials
	}
	if recoveryHash != nil {
		consumed, ok := m.recovery[identityID][*recoveryHash]
		if !ok || consumed != nil {
			return ErrInvalidCredentials
		}
		m.recovery[identityID][*recoveryHash] = &now
		identity.MustRebindTOTP = true
		identity.TOTPSecret = ""
		identity.TOTPPendingSecret = ""
		identity.TOTPLastStep = nil
		session.Restricted = true
		for key, existing := range m.sessions {
			if existing.IdentityID == identityID {
				existing.RevokedAt = &now
				m.sessions[key] = existing
			}
		}
	} else {
		step, valid := MatchTOTP(identity.TOTPSecret, code, now)
		if !valid || (identity.TOTPLastStep != nil && step <= *identity.TOTPLastStep) {
			return ErrInvalidCredentials
		}
		identity.TOTPLastStep = &step
	}
	m.identities[identityID] = identity
	m.sessions[session.TokenHash] = session
	m.failures[identityID] = 0
	kind := "login"
	body := "New Web login"
	if recoveryHash != nil {
		kind = "recovery_login"
		body = "Recovery-code login; authenticator rebind required"
	}
	m.addNoticeLocked(identityID, kind, body, now)
	return nil
}
func (m *MemoryStore) RecordLoginFailure(_ context.Context, id string, _ time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.identities[id]; !ok {
		return 0, ErrInvalidCredentials
	}
	m.failures[id]++
	return m.failures[id], nil
}
func (m *MemoryStore) InsertSecurityNotice(_ context.Context, id, kind, body string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.identities[id]; !ok {
		return ErrInvalidCredentials
	}
	m.addNoticeLocked(id, kind, body, now)
	return nil
}
func (m *MemoryStore) addNoticeLocked(id, kind, body string, now time.Time) {
	identity := m.identities[id]
	m.notices[id] = append(m.notices[id], SecurityNotice{ID: randomID(), MemberID: identity.MemberID, Kind: kind, Body: body, CreatedAt: now})
}
func (m *MemoryStore) SecurityNotices(_ context.Context, id string) ([]SecurityNotice, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]SecurityNotice(nil), m.notices[id]...), nil
}
func (m *MemoryStore) GetSession(_ context.Context, hash string, now time.Time, touch bool) (Session, Identity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	session, ok := m.sessions[hash]
	if !ok {
		return Session{}, Identity{}, ErrSessionExpired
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
		m.sessions[hash] = session
	}
	return session, m.identities[session.IdentityID], nil
}
func (m *MemoryStore) RotateSession(_ context.Context, old string, next Session, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	session, ok := m.sessions[old]
	if !ok || session.RevokedAt != nil || !now.Before(session.ExpiresAt) {
		return ErrSessionExpired
	}
	session.RevokedAt = &now
	m.sessions[old] = session
	next.ExpiresAt = minTime(now.Add(IdleExpiry), next.AbsoluteExpiresAt)
	m.sessions[next.TokenHash] = next
	return nil
}
func (m *MemoryStore) RevokeSession(_ context.Context, hash string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	session, ok := m.sessions[hash]
	if !ok {
		return ErrSessionExpired
	}
	session.RevokedAt = &now
	m.sessions[hash] = session
	return nil
}
func (m *MemoryStore) RevokeAll(_ context.Context, id string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, session := range m.sessions {
		if session.IdentityID == id && session.RevokedAt == nil {
			session.RevokedAt = &now
			m.sessions[key] = session
		}
	}
	return nil
}
func (m *MemoryStore) UpdatePassword(_ context.Context, id, passwordHash, keepSessionID string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	identity, ok := m.identities[id]
	if !ok {
		return ErrInvalidCredentials
	}
	identity.PasswordHash = passwordHash
	m.identities[id] = identity
	for key, session := range m.sessions {
		if session.IdentityID == id && session.ID != keepSessionID && session.RevokedAt == nil {
			revoked := now
			session.RevokedAt = &revoked
			m.sessions[key] = session
		}
	}
	m.addNoticeLocked(id, "password_changed", "Web account password changed", now)
	return nil
}
func (m *MemoryStore) RegenerateRecovery(_ context.Context, id, _ string, step int64, codes []string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	identity, ok := m.identities[id]
	if !ok {
		return ErrInvalidCredentials
	}
	if identity.TOTPLastStep != nil && step <= *identity.TOTPLastStep {
		return ErrInvalidCredentials
	}
	identity.TOTPLastStep = &step
	m.identities[id] = identity
	if codes != nil {
		m.recovery[id] = map[string]*time.Time{}
		for _, code := range codes {
			m.recovery[id][HashToken(NormalizeRecoveryCode(code))] = nil
		}
	}
	_ = now
	return nil
}
func (m *MemoryStore) LatestSeq(_ context.Context, _ string) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	latest := m.latestSeq
	for _, event := range m.events {
		if event.Seq > latest {
			latest = event.Seq
		}
	}
	return latest, nil
}
func (m *MemoryStore) Events(_ context.Context, _ Identity, after uint64, limit int) ([]Event, uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	events := make([]Event, 0)
	latest := m.latestSeq
	for _, event := range m.events {
		if event.Seq > latest {
			latest = event.Seq
		}
		if event.Seq > after && len(events) < limit {
			events = append(events, event)
		}
	}
	sort.Slice(events, func(i, j int) bool { return events[i].Seq < events[j].Seq })
	return events, latest, nil
}
func (m *MemoryStore) Unread(_ context.Context, id Identity) ([]UnreadSummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := []UnreadSummary{}
	for key, value := range m.unread {
		if strings.HasPrefix(key, id.MemberID+":") {
			result = append(result, value)
		}
	}
	return result, nil
}
func randomID() string {
	token, err := NewOpaqueToken()
	if err != nil {
		panic(err)
	}
	return HashToken(token)[:32]
}
func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
