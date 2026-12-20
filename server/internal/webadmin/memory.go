package webadmin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/RichToyo/Gian-IM/server/internal/avatar"
)

var testConvNamePattern = regexp.MustCompile(`(?i)^(test|tmp|sandbox)[-_\s]`)

func isTestConversationName(name *string) bool {
	if name == nil {
		return false
	}
	return testConvNamePattern.MatchString(strings.TrimSpace(*name))
}

func normalizeDMVisibility(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "public", "all":
		return "public"
	default:
		return "private"
	}
}

type memoryAPNsDelivery struct {
	DeviceID  *string
	Status    string
	Detail    string
	CreatedAt time.Time
}

type MemoryBackend struct {
	mu                sync.Mutex
	Members           map[string][]AdminMember
	Devices           map[string][]Device
	Invites           map[string][]Invite
	InviteHashes      map[string]string
	Channels          map[string][]ConversationSummary
	ConversationFlags map[string]map[string]bool
	Bots              map[string][]Bot
	APNsConfigs       map[string]APNsStoredConfig
	APNsDeliveries    map[string][]memoryAPNsDelivery
	AttachmentRefs    map[string]map[string]string
	DBHealth          *DBStatus
	Audit             map[string][]AuditEvent
	Settings          map[string]Settings
	AvatarMetadata    map[string]json.RawMessage
	Avatars           *avatar.Store
	IsDeviceConnected func(string) bool
}

func NewMemoryBackend() *MemoryBackend {
	return &MemoryBackend{
		Members:           map[string][]AdminMember{},
		Devices:           map[string][]Device{},
		Invites:           map[string][]Invite{},
		InviteHashes:      map[string]string{},
		Channels:          map[string][]ConversationSummary{},
		ConversationFlags: map[string]map[string]bool{},
		Bots:              map[string][]Bot{},
		APNsConfigs:       map[string]APNsStoredConfig{},
		APNsDeliveries:    map[string][]memoryAPNsDelivery{},
		AttachmentRefs:    map[string]map[string]string{},
		Audit:             map[string][]AuditEvent{},
		Settings:          map[string]Settings{},
		AvatarMetadata:    map[string]json.RawMessage{},
	}
}

func (m *MemoryBackend) hasInlineAvatarLocked(memberID string) bool {
	if m.AvatarMetadata == nil {
		return false
	}
	dataURL, isLetter := avatar.ExtractLookDataURL(m.AvatarMetadata[memberID])
	return !isLetter && dataURL != ""
}

func (m *MemoryBackend) ListMembers(_ context.Context, companyID string, filter ListMembersFilter) ([]AdminMember, *string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	query := strings.ToLower(filter.Query)
	items := make([]AdminMember, 0, len(m.Members[companyID]))
	for _, item := range m.Members[companyID] {
		role := ""
		if item.Member.Role != nil {
			role = *item.Member.Role
		}
		if query != "" && !strings.Contains(strings.ToLower(item.Member.DisplayName), query) && !strings.Contains(strings.ToLower(item.Member.Handle), query) {
			continue
		}
		if filter.Role != "" && !strings.EqualFold(role, filter.Role) && !(filter.Role == "bot" && item.Member.Kind == "bot") {
			continue
		}
		if filter.Status != "" && item.Member.Status != filter.Status {
			continue
		}
		item.Member.AvatarURL = resolveAdminAvatarURL(item.Member.ID, item.Member.AvatarURL, m.hasInlineAvatarLocked(item.Member.ID), m.Avatars)
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Member.ID < items[j].Member.ID })
	page, next := paginate(items, filter.Cursor, filter.Limit)
	return page, next, nil
}

func (m *MemoryBackend) ListDevices(_ context.Context, companyID, memberID string) ([]Device, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.getMemberLocked(companyID, memberID); err != nil {
		return nil, err
	}
	items := []Device{}
	for _, device := range m.Devices[companyID] {
		if device.MemberID == memberID {
			device.Online = device.RevokedAt == nil && m.IsDeviceConnected != nil && m.IsDeviceConnected(device.ID)
			items = append(items, device)
		}
	}
	return items, nil
}

func (m *MemoryBackend) RenameDevice(_ context.Context, companyID, deviceID, label string) (Device, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	trimmed := strings.TrimSpace(label)
	if trimmed == "" || utf8.RuneCountInString(trimmed) > 80 {
		return Device{}, ErrValidation
	}
	for i := range m.Devices[companyID] {
		if m.Devices[companyID][i].ID == deviceID {
			m.Devices[companyID][i].Label = trimmed
			for j := range m.Bots[companyID] {
				if m.Bots[companyID][j].HostDeviceID == deviceID {
					m.Bots[companyID][j].HostLabel = trimmed
					m.Bots[companyID][j].Member.HostLabel = &trimmed
				}
			}
			dev := m.Devices[companyID][i]
			dev.Online = dev.RevokedAt == nil && m.IsDeviceConnected != nil && m.IsDeviceConnected(dev.ID)
			return dev, nil
		}
	}
	return Device{}, ErrNotFound
}

func (m *MemoryBackend) RevokeDevice(_ context.Context, companyID, deviceID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.Devices[companyID] {
		if m.Devices[companyID][i].ID == deviceID {
			if m.Devices[companyID][i].RevokedAt != nil {
				return ErrConflict
			}
			now := time.Now().UTC().Format(time.RFC3339Nano)
			m.Devices[companyID][i].RevokedAt = &now
			return nil
		}
	}
	return ErrNotFound
}

func (m *MemoryBackend) GetMember(_ context.Context, companyID, memberID string) (Member, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	member, err := m.getMemberLocked(companyID, memberID)
	if err != nil {
		return Member{}, err
	}
	member.AvatarURL = resolveAdminAvatarURL(member.ID, member.AvatarURL, m.hasInlineAvatarLocked(member.ID), m.Avatars)
	return member, nil
}

func (m *MemoryBackend) GetMemberAvatarSource(_ context.Context, companyID, memberID string) (MemberAvatarSource, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	member, err := m.getMemberLocked(companyID, memberID)
	if err != nil {
		return MemberAvatarSource{}, err
	}
	var meta json.RawMessage
	if m.AvatarMetadata != nil {
		if raw, ok := m.AvatarMetadata[member.ID]; ok {
			meta = append(json.RawMessage(nil), raw...)
		}
	}
	return MemberAvatarSource{
		MemberID:  member.ID,
		AvatarURL: member.AvatarURL,
		Metadata:  meta,
	}, nil
}

func (m *MemoryBackend) getMemberLocked(companyID, memberID string) (Member, error) {
	for _, item := range m.Members[companyID] {
		if item.Member.ID == memberID {
			return item.Member, nil
		}
	}
	for _, bot := range m.Bots[companyID] {
		if bot.Member.ID == memberID {
			return bot.Member, nil
		}
	}
	return Member{}, ErrNotFound
}

func (m *MemoryBackend) OffboardMember(_ context.Context, companyID, actorID, memberID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if actorID == memberID {
		return fmt.Errorf("%w: an Owner cannot offboard themselves", ErrConflict)
	}
	targetIndex := -1
	ownerCount := 0
	for i := range m.Members[companyID] {
		item := &m.Members[companyID][i]
		if item.Member.Role != nil && *item.Member.Role == RoleOwner && item.Member.Status == "active" {
			ownerCount++
		}
		if item.Member.ID == memberID {
			targetIndex = i
		}
	}
	if targetIndex < 0 {
		for i := range m.Bots[companyID] {
			if m.Bots[companyID][i].Member.ID == memberID {
				if m.Bots[companyID][i].Member.Status != "active" {
					return ErrConflict
				}
				m.Bots[companyID][i].Member.Status = "offboarded"
				return nil
			}
		}
		return ErrNotFound
	}
	target := &m.Members[companyID][targetIndex]
	if target.Member.Status != "active" {
		return ErrConflict
	}
	if target.Member.Role != nil && *target.Member.Role == RoleOwner && ownerCount <= 1 {
		return fmt.Errorf("%w: the last Owner cannot be removed", ErrConflict)
	}
	target.Member.Status = "offboarded"
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for i := range m.Devices[companyID] {
		if m.Devices[companyID][i].MemberID == memberID {
			m.Devices[companyID][i].RevokedAt = &now
		}
	}
	for i := range m.Bots[companyID] {
		if m.Bots[companyID][i].OwnerMemberID == memberID {
			m.Bots[companyID][i].Member.Status = "offboarded"
		}
	}
	return nil
}

func (m *MemoryBackend) CreateInvite(_ context.Context, companyID string, invite Invite, codeHash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, hash := range m.InviteHashes {
		if hash == codeHash {
			return ErrConflict
		}
	}
	m.Invites[companyID] = append(m.Invites[companyID], invite)
	m.InviteHashes[companyID+":"+invite.ID] = codeHash
	return nil
}

func (m *MemoryBackend) ListInvites(_ context.Context, companyID string, filter ListInvitesFilter) ([]Invite, *string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := []Invite{}
	for _, invite := range m.Invites[companyID] {
		invite.Status = inviteStatus(invite, time.Now().UTC())
		if filter.Status == "all" || invite.Status == filter.Status {
			items = append(items, invite)
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].CreatedAt > items[j].CreatedAt })
	page, next := paginate(items, filter.Cursor, filter.Limit)
	return page, next, nil
}

func (m *MemoryBackend) RevokeInvite(_ context.Context, companyID, inviteID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.Invites[companyID] {
		invite := &m.Invites[companyID][i]
		if invite.ID == inviteID {
			if invite.Status != "active" {
				return ErrConflict
			}
			invite.Status = "revoked"
			return nil
		}
	}
	return ErrNotFound
}

func (m *MemoryBackend) ConsumeInvite(_ context.Context, companyID, codeHash, purpose string, now time.Time) (Invite, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.Invites[companyID] {
		invite := &m.Invites[companyID][i]
		if m.InviteHashes[companyID+":"+invite.ID] != codeHash {
			continue
		}
		if invite.Purpose != purpose || inviteStatus(*invite, now) != "active" {
			return Invite{}, ErrValidation
		}
		invite.UseCount++
		if invite.UseCount >= invite.MaxUses {
			invite.Status = "used"
		}
		return *invite, nil
	}
	return Invite{}, ErrNotFound
}

func inviteStatus(invite Invite, now time.Time) string {
	if invite.Status == "revoked" || invite.Status == "used" {
		return invite.Status
	}
	if expires, err := time.Parse(time.RFC3339Nano, invite.ExpiresAt); err == nil && !expires.After(now) {
		return "expired"
	}
	if invite.UseCount >= invite.MaxUses {
		return "used"
	}
	return "active"
}

func (m *MemoryBackend) decorateConversationLocked(companyID string, ch ConversationSummary) ConversationSummary {
	if ch.MemberCount == 0 && len(ch.Members) > 0 {
		ch.MemberCount = len(ch.Members)
	}
	if flags, ok := m.ConversationFlags[companyID]; ok {
		if override, exists := flags[ch.ID]; exists {
			ch.IsTest = override
			return ch
		}
	}
	if !ch.IsTest {
		ch.IsTest = isTestConversationName(ch.Name)
	}
	return ch
}

func (m *MemoryBackend) ListChannels(_ context.Context, companyID, cursor string, limit int) ([]ConversationSummary, *string, error) {
	return m.ListConversations(context.Background(), companyID, "channel", cursor, limit)
}

func (m *MemoryBackend) ListConversations(_ context.Context, companyID, kind, cursor string, limit int) ([]ConversationSummary, *string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := make([]ConversationSummary, 0, len(m.Channels[companyID]))
	for _, ch := range m.Channels[companyID] {
		if kind != "" && kind != "all" && ch.Kind != kind {
			continue
		}
		items = append(items, m.decorateConversationLocked(companyID, ch))
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	page, next := paginate(items, cursor, limit)
	return page, next, nil
}

func (m *MemoryBackend) GetChannel(_ context.Context, companyID, channelID string) (ConversationSummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.getChannelLocked(companyID, channelID)
}

func (m *MemoryBackend) getChannelLocked(companyID, channelID string) (ConversationSummary, error) {
	for _, channel := range m.Channels[companyID] {
		if channel.ID == channelID {
			return m.decorateConversationLocked(companyID, channel), nil
		}
	}
	return ConversationSummary{}, ErrNotFound
}

func (m *MemoryBackend) CreateChannel(_ context.Context, companyID, actorID string, req CreateConversationRequest) (ConversationSummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 128 || len(req.TopicValue()) > 512 {
		return ConversationSummary{}, ErrValidation
	}
	for _, channel := range m.Channels[companyID] {
		if channel.Name != nil && strings.EqualFold(*channel.Name, name) {
			return ConversationSummary{}, ErrConflict
		}
	}
	members, err := m.channelMembersLocked(companyID, append(req.MemberIDs, actorID))
	if err != nil {
		return ConversationSummary{}, err
	}
	channel := ConversationSummary{ID: fmt.Sprintf("channel-%d", len(m.Channels[companyID])+1), Kind: "channel", Name: &name, Topic: req.Topic, Discoverable: req.Discoverable, Members: members}
	m.Channels[companyID] = append(m.Channels[companyID], channel)
	return channel, nil
}

func (r CreateConversationRequest) TopicValue() string {
	if r.Topic == nil {
		return ""
	}
	return *r.Topic
}

func (m *MemoryBackend) UpdateChannel(_ context.Context, companyID, channelID string, req UpdateConversationRequest) (ConversationSummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.Channels[companyID] {
		channel := &m.Channels[companyID][i]
		if channel.ID != channelID {
			continue
		}
		if req.Name != nil {
			name := strings.TrimSpace(*req.Name)
			if name == "" || len(name) > 128 {
				return ConversationSummary{}, ErrValidation
			}
			channel.Name = &name
		}
		if req.Topic != nil {
			if len(*req.Topic) > 512 {
				return ConversationSummary{}, ErrValidation
			}
			channel.Topic = req.Topic
		}
		if req.Discoverable != nil {
			channel.Discoverable = *req.Discoverable
		}
		if req.IsTest != nil {
			if m.ConversationFlags[companyID] == nil {
				m.ConversationFlags[companyID] = map[string]bool{}
			}
			m.ConversationFlags[companyID][channelID] = *req.IsTest
			channel.IsTest = *req.IsTest
		}
		return m.decorateConversationLocked(companyID, *channel), nil
	}
	return ConversationSummary{}, ErrNotFound
}

func (m *MemoryBackend) SetChannelArchived(_ context.Context, companyID, channelID string, archived bool) (ConversationSummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.Channels[companyID] {
		channel := &m.Channels[companyID][i]
		if channel.ID == channelID {
			channel.ArchivedAt = nil
			if archived {
				now := time.Now().UTC().Format(time.RFC3339Nano)
				channel.ArchivedAt = &now
			}
			return *channel, nil
		}
	}
	return ConversationSummary{}, ErrNotFound
}

func (m *MemoryBackend) DeleteChannel(_ context.Context, companyID, channelID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.Channels[companyID] {
		if m.Channels[companyID][i].ID == channelID {
			m.Channels[companyID] = append(m.Channels[companyID][:i], m.Channels[companyID][i+1:]...)
			if m.ConversationFlags[companyID] != nil {
				delete(m.ConversationFlags[companyID], channelID)
			}
			return nil
		}
	}
	return ErrNotFound
}

func (m *MemoryBackend) AddChannelMembers(_ context.Context, companyID, channelID, actorID string, memberIDs []string) (ConversationSummary, []string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.Channels[companyID] {
		channel := &m.Channels[companyID][i]
		if channel.ID != channelID {
			continue
		}
		added := []string{}
		for _, memberID := range memberIDs {
			member, err := m.getMemberLocked(companyID, memberID)
			if err != nil || member.Status != "active" {
				return ConversationSummary{}, nil, ErrValidation
			}
			found := false
			for _, existing := range channel.Members {
				if existing.ID == memberID {
					found = true
					break
				}
			}
			if !found {
				channel.Members = append(channel.Members, member)
				added = append(added, memberID)
			}
		}
		return *channel, added, nil
	}
	return ConversationSummary{}, nil, ErrNotFound
}

func (m *MemoryBackend) RemoveChannelMember(_ context.Context, companyID, channelID, memberID string) (ConversationSummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.Channels[companyID] {
		channel := &m.Channels[companyID][i]
		if channel.ID != channelID {
			continue
		}
		for j := range channel.Members {
			if channel.Members[j].ID == memberID {
				channel.Members = append(channel.Members[:j], channel.Members[j+1:]...)
				return *channel, nil
			}
		}
		return ConversationSummary{}, ErrNotFound
	}
	return ConversationSummary{}, ErrNotFound
}

func (m *MemoryBackend) channelMembersLocked(companyID string, memberIDs []string) ([]Member, error) {
	seen := map[string]bool{}
	members := []Member{}
	for _, memberID := range memberIDs {
		if seen[memberID] {
			continue
		}
		seen[memberID] = true
		member, err := m.getMemberLocked(companyID, memberID)
		if err != nil || member.Status != "active" {
			return nil, ErrValidation
		}
		members = append(members, member)
	}
	return members, nil
}

func (m *MemoryBackend) ListBots(_ context.Context, companyID string) ([]Bot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	convCounts := map[string]int{}
	for _, ch := range m.Channels[companyID] {
		for _, member := range ch.Members {
			convCounts[member.ID]++
		}
	}
	bots := append([]Bot{}, m.Bots[companyID]...)
	for i := range bots {
		bots[i].DMVisibility = normalizeDMVisibility(bots[i].DMVisibility)
		if count, ok := convCounts[bots[i].Member.ID]; ok {
			bots[i].ConversationCount = count
		}
		if m.IsDeviceConnected != nil {
			presence := "offline"
			if bots[i].HostDeviceID != "" && m.IsDeviceConnected(bots[i].HostDeviceID) {
				presence = "online"
			}
			bots[i].Presence = presence
			bots[i].Member.Presence = presence
		}
		bots[i].Member.AvatarURL = resolveAdminAvatarURL(bots[i].Member.ID, bots[i].Member.AvatarURL, m.hasInlineAvatarLocked(bots[i].Member.ID), m.Avatars)
	}
	return bots, nil
}

func (m *MemoryBackend) SetBotExternalChannels(_ context.Context, companyID, botID, actorID string, allowed bool) (Bot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.Bots[companyID] {
		bot := &m.Bots[companyID][i]
		if bot.Member.ID == botID {
			bot.ExternalChannelsAllowed = allowed
			bot.ExternalChannelsPending = true
			out := *bot
			out.DMVisibility = normalizeDMVisibility(out.DMVisibility)
			return out, nil
		}
	}
	return Bot{}, ErrNotFound
}

func (m *MemoryBackend) ConfirmBotExternalChannels(_ context.Context, companyID, botID string, allowed bool) (Bot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.Bots[companyID] {
		bot := &m.Bots[companyID][i]
		if bot.Member.ID != botID {
			continue
		}
		if !bot.ExternalChannelsPending || bot.ExternalChannelsAllowed != allowed {
			return Bot{}, ErrConflict
		}
		bot.ExternalChannelsPending = false
		out := *bot
		out.DMVisibility = normalizeDMVisibility(out.DMVisibility)
		return out, nil
	}
	return Bot{}, ErrNotFound
}

func (m *MemoryBackend) SetBotDMVisibility(_ context.Context, companyID, botID, visibility string) (Bot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if visibility != "private" && visibility != "public" {
		return Bot{}, ErrValidation
	}
	for i := range m.Bots[companyID] {
		bot := &m.Bots[companyID][i]
		if bot.Member.ID == botID {
			bot.DMVisibility = visibility
			out := *bot
			count := 0
			for _, ch := range m.Channels[companyID] {
				for _, member := range ch.Members {
					if member.ID == botID {
						count++
						break
					}
				}
			}
			if count > 0 {
				out.ConversationCount = count
			}
			return out, nil
		}
	}
	return Bot{}, ErrNotFound
}

func (m *MemoryBackend) GetAPNsConfig(_ context.Context, companyID string) (APNsStoredConfig, APNsStats24h, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg := m.APNsConfigs[companyID]
	return cfg, m.apnsStats24hLocked(companyID), nil
}

func (m *MemoryBackend) UpsertAPNsConfig(_ context.Context, companyID string, cfg APNsStoredConfig) (APNsStoredConfig, APNsStats24h, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	cfg.Configured = true
	cfg.UpdatedAt = &now
	if len(cfg.P8KeyEnc) == 0 {
		if existing, ok := m.APNsConfigs[companyID]; ok && len(existing.P8KeyEnc) > 0 {
			cfg.P8KeyEnc = append([]byte(nil), existing.P8KeyEnc...)
		}
	} else {
		cfg.P8KeyEnc = append([]byte(nil), cfg.P8KeyEnc...)
	}
	m.APNsConfigs[companyID] = cfg
	return cfg, m.apnsStats24hLocked(companyID), nil
}

func (m *MemoryBackend) RecordAPNsDelivery(_ context.Context, companyID string, deviceID *string, status, detail string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.APNsDeliveries[companyID] = append(m.APNsDeliveries[companyID], memoryAPNsDelivery{
		DeviceID:  deviceID,
		Status:    status,
		Detail:    detail,
		CreatedAt: at.UTC(),
	})
	return nil
}

func (m *MemoryBackend) apnsStats24hLocked(companyID string) APNsStats24h {
	cutoff := time.Now().UTC().Add(-24 * time.Hour)
	var stats APNsStats24h
	for _, d := range m.APNsDeliveries[companyID] {
		if d.CreatedAt.Before(cutoff) {
			continue
		}
		if d.Status == "sent" {
			stats.Sent++
		} else if d.Status == "failed" {
			stats.Failed++
		}
	}
	return stats
}

func (m *MemoryBackend) DBStatus(_ context.Context) DBStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.DBHealth != nil {
		return *m.DBHealth
	}
	return DBStatus{Status: "ok", PingMs: 0, SizeBytes: 0}
}

func (m *MemoryBackend) AttachmentReferences(_ context.Context, companyID string) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]string, len(m.AttachmentRefs[companyID]))
	for k, v := range m.AttachmentRefs[companyID] {
		out[k] = v
	}
	return out, nil
}

func (m *MemoryBackend) DeleteAttachmentReferences(_ context.Context, companyID string, ids []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	refs := m.AttachmentRefs[companyID]
	if refs == nil {
		return nil
	}
	for _, id := range ids {
		delete(refs, id)
	}
	return nil
}

func (m *MemoryBackend) DumpDatabase(_ context.Context, w io.Writer) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, err := fmt.Fprintf(w, "-- Gian-IM Memory Store Snapshot\n-- Generated at %s\n-- Companies: %d\n", time.Now().UTC().Format(time.RFC3339), len(m.Members))
	return err
}

func (m *MemoryBackend) AppendAudit(_ context.Context, entry AuditEntry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	encoded, _ := json.Marshal(SanitizeChanges(entry.Changes))
	m.Audit[entry.CompanyID] = append(m.Audit[entry.CompanyID], AuditEvent{ID: entry.ID, ActorID: stringPointer(entry.ActorID), Action: entry.Action, TargetType: stringPointer(entry.TargetType), TargetID: stringPointer(entry.TargetID), Result: entry.Result, IP: stringPointer(entry.IP), UserAgent: stringPointer(entry.UserAgent), Changes: encoded, CreatedAt: entry.CreatedAt.Format(time.RFC3339Nano)})
	return nil
}

func (m *MemoryBackend) ListAudit(_ context.Context, companyID string, filter ListAuditFilter) ([]AuditEvent, *string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := []AuditEvent{}
	for _, event := range m.Audit[companyID] {
		created, _ := time.Parse(time.RFC3339Nano, event.CreatedAt)
		if filter.Actor != "" && (event.ActorID == nil || *event.ActorID != filter.Actor) {
			continue
		}
		if filter.Action != "" && event.Action != filter.Action {
			continue
		}
		if filter.Result != "" && event.Result != filter.Result {
			continue
		}
		if filter.From != nil && created.Before(*filter.From) {
			continue
		}
		if filter.To != nil && !created.Before(*filter.To) {
			continue
		}
		items = append(items, event)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].CreatedAt > items[j].CreatedAt })
	page, next := paginate(items, filter.Cursor, filter.Limit)
	return page, next, nil
}

func (m *MemoryBackend) CountAudit(_ context.Context, companyID, action, result string, from, to time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, event := range m.Audit[companyID] {
		created, _ := time.Parse(time.RFC3339Nano, event.CreatedAt)
		if event.Action == action && event.Result == result && !created.Before(from) && created.Before(to) {
			count++
		}
	}
	return count, nil
}

func (m *MemoryBackend) GetSettings(_ context.Context, companyID string) (Settings, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if settings, ok := m.Settings[companyID]; ok {
		return settings, nil
	}
	return Settings{Name: "Company", AllowRegistration: true, AllowNewDevices: true, MaxAttachmentBytes: 25 * 1024 * 1024}, nil
}

func (m *MemoryBackend) UpdateSettings(_ context.Context, companyID string, req UpdateSettingsRequest) (Settings, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	settings, ok := m.Settings[companyID]
	if !ok {
		settings = Settings{Name: "Company", AllowRegistration: true, AllowNewDevices: true, MaxAttachmentBytes: 25 * 1024 * 1024}
	}
	if req.Name != nil {
		settings.Name = strings.TrimSpace(*req.Name)
	}
	if req.LogoURL != nil {
		if *req.LogoURL == "" {
			settings.LogoURL = nil
		} else {
			settings.LogoURL = req.LogoURL
		}
	}
	if req.AllowRegistration != nil {
		settings.AllowRegistration = *req.AllowRegistration
	}
	if req.AllowNewDevices != nil {
		settings.AllowNewDevices = *req.AllowNewDevices
	}
	if req.MaxAttachmentBytes != nil {
		settings.MaxAttachmentBytes = *req.MaxAttachmentBytes
	}
	m.Settings[companyID] = settings
	return settings, nil
}

func paginate[T any](items []T, cursor string, limit int) ([]T, *string) {
	if limit <= 0 {
		limit = 50
	}
	start := 0
	if cursor != "" {
		if parsed, err := strconv.Atoi(cursor); err == nil && parsed >= 0 && parsed <= len(items) {
			start = parsed
		}
	}
	end := start + limit
	if end > len(items) {
		end = len(items)
	}
	page := items[start:end]
	if end < len(items) {
		next := strconv.Itoa(end)
		return page, &next
	}
	return page, nil
}

func stringPointer(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
