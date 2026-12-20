package store

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/id"
	"github.com/RichToyo/Gian-IM/server/internal/model"
)

// MemoryStore is a concurrency-safe in-memory implementation of Store mirroring
// MySQLStore's exact transactional semantics for fast unit & end-to-end testing.
type MemoryStore struct {
	mu          sync.RWMutex
	members     map[string]model.Member
	handles     map[string]string // handle -> memberID
	codes       map[string]model.EnrollmentCode
	codeByHash  map[string]string // hash -> codeID
	devices     map[string]model.TrustedDevice
	devByPubKey map[string]string // pubKey -> deviceID
	convs       map[string]model.Conversation
	convByDMKey map[string]string
	convMembers map[string][]model.ConversationMember // convID -> members
	messages    map[string]model.Message
	convMsgs    map[string][]string         // convID -> ordered msgIDs
	msgIdemp    map[string]string           // convID|senderID|clientMsgID -> msgID
	readCursors map[string]model.ReadCursor // convID|memberID -> cursor
	idempKeys   map[string]IdempotencyRecord
	pushTokens  map[string]model.DevicePushToken // deviceID|env -> token
	events      []model.Event
	nextSeq     uint64
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		members:     make(map[string]model.Member),
		handles:     make(map[string]string),
		codes:       make(map[string]model.EnrollmentCode),
		codeByHash:  make(map[string]string),
		devices:     make(map[string]model.TrustedDevice),
		devByPubKey: make(map[string]string),
		convs:       make(map[string]model.Conversation),
		convByDMKey: make(map[string]string),
		convMembers: make(map[string][]model.ConversationMember),
		messages:    make(map[string]model.Message),
		convMsgs:    make(map[string][]string),
		msgIdemp:    make(map[string]string),
		readCursors: make(map[string]model.ReadCursor),
		idempKeys:   make(map[string]IdempotencyRecord),
		pushTokens:  make(map[string]model.DevicePushToken),
	}
}

func (s *MemoryStore) Ping(ctx context.Context) error { return nil }

func (s *MemoryStore) LatestSeq(ctx context.Context) (uint64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.nextSeq, nil
}

func (s *MemoryStore) GetDeviceWithMember(ctx context.Context, deviceID string) (*model.TrustedDevice, *model.Member, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	dev, ok := s.devices[deviceID]
	if !ok {
		return nil, nil, model.NewError(model.CodeNotFound, "Trusted device not found.")
	}
	mem, ok := s.members[dev.MemberID]
	if !ok {
		return nil, nil, model.NewError(model.CodeNotFound, "Member not found.")
	}
	return cloneDevice(dev), cloneMember(mem), nil
}

func (s *MemoryStore) UpdateDeviceLastSeen(ctx context.Context, deviceID string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	dev, ok := s.devices[deviceID]
	if !ok {
		return nil
	}
	ts := model.NewTimestamp(at)
	dev.LastSeenAt = &ts
	s.devices[deviceID] = dev
	return nil
}

func (s *MemoryStore) GetVisibilityMemberIDs(ctx context.Context, deviceID string) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.visibilityLocked(deviceID)
}

func (s *MemoryStore) visibilityLocked(deviceID string) ([]string, error) {
	dev, ok := s.devices[deviceID]
	if !ok {
		return nil, model.NewError(model.CodeNotFound, "Trusted device not found.")
	}
	ids := []string{dev.MemberID}
	var botIDs []string
	for _, m := range s.members {
		if m.Kind == model.MemberKindBot && m.Status == model.MemberStatusActive && m.HostDeviceID != nil && *m.HostDeviceID == deviceID {
			botIDs = append(botIDs, m.ID)
		}
	}
	sort.Strings(botIDs)
	return append(ids, botIDs...), nil
}

func (s *MemoryStore) ResolveBotActor(ctx context.Context, botID, hostDeviceID string) (*model.Member, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	m, ok := s.members[botID]
	if !ok || m.Kind != model.MemberKindBot {
		return nil, model.NewError(model.CodeBotNotFound, "Bot not found.")
	}
	if m.HostDeviceID == nil || *m.HostDeviceID != hostDeviceID {
		return nil, model.NewError(model.CodeBotHostMismatch, "Bot is hosted on a different trusted device.")
	}
	if m.Status != model.MemberStatusActive {
		return nil, model.NewError(model.CodeBotOffboarded, "Bot has been offboarded and cannot act.")
	}
	return cloneMember(m), nil
}

func (s *MemoryStore) CreateEnrollmentCode(ctx context.Context, in CreateEnrollmentCodeInput) (*model.EnrollmentCode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if in.Mode == model.EnrollmentModeNewHuman {
		if in.NewHandle == nil || in.NewDisplayName == nil {
			return nil, model.NewError(model.CodeInvalidArgument, "new_handle and new_display_name are required.")
		}
		if _, exists := s.handles[*in.NewHandle]; exists {
			return nil, model.NewError(model.CodeHandleAlreadyTaken, "Handle is already taken.")
		}
	} else if in.Mode == model.EnrollmentModeExistingHuman {
		if in.TargetMemberID == nil {
			return nil, model.NewError(model.CodeInvalidArgument, "target_member_id is required.")
		}
		m, ok := s.members[*in.TargetMemberID]
		if !ok {
			return nil, model.NewError(model.CodeNotFound, "Target human member not found.")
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

	now := model.Now()
	code := model.EnrollmentCode{
		ID:             id.NewEnrollmentCodeID(),
		CodeHash:       in.CodeHash,
		Mode:           in.Mode,
		TargetMemberID: copyStrPtr(in.TargetMemberID),
		NewHandle:      copyStrPtr(in.NewHandle),
		NewDisplayName: copyStrPtr(in.NewDisplayName),
		IssuedBy:       in.IssuedBy,
		ExpiresAt:      model.NewTimestamp(in.ExpiresAt),
		CreatedAt:      now,
	}
	s.codes[code.ID] = code
	s.codeByHash[code.CodeHash] = code.ID
	return cloneCode(code), nil
}

func (s *MemoryStore) ListEnrollmentCodes(ctx context.Context) ([]model.EnrollmentCode, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]model.EnrollmentCode, 0, len(s.codes))
	for _, c := range s.codes {
		out = append(out, *cloneCode(c))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Time.Equal(out[j].CreatedAt.Time) {
			return out[i].CreatedAt.Time.After(out[j].CreatedAt.Time)
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

func (s *MemoryStore) RevokeEnrollmentCode(ctx context.Context, codeID string) (*model.EnrollmentCode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.codes[codeID]
	if !ok {
		return nil, model.NewError(model.CodeNotFound, "Enrollment code not found.")
	}
	if c.ConsumedAt != nil {
		return nil, model.NewError(model.CodeConflict, "Enrollment code has already been consumed.")
	}
	if c.RevokedAt == nil {
		now := model.Now()
		c.RevokedAt = &now
		s.codes[codeID] = c
	}
	return cloneCode(c), nil
}

func (s *MemoryStore) EnrollDevice(ctx context.Context, in EnrollInput) (*EnrollResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	codeID, ok := s.codeByHash[in.CodeHash]
	if !ok {
		return nil, model.NewError(model.CodeEnrollmentCodeInvalid, "Enrollment code is invalid.")
	}
	code := s.codes[codeID]
	now := model.Now()

	if code.RevokedAt != nil {
		return nil, model.NewError(model.CodeEnrollmentCodeInvalid, "Enrollment code has been revoked.")
	}
	if code.ConsumedAt != nil {
		return nil, model.NewError(model.CodeEnrollmentCodeConsumed, "Enrollment code has already been consumed.")
	}
	if !code.ExpiresAt.Time.After(now.Time) {
		return nil, model.NewError(model.CodeEnrollmentCodeExpired, "Enrollment code has expired.")
	}
	if _, dupKey := s.devByPubKey[in.PublicKey]; dupKey {
		return nil, model.NewError(model.CodePublicKeyAlreadyRegistered, "Submitted Ed25519 public key is already registered.")
	}

	var member model.Member
	var emitted *model.Event

	if code.Mode == model.EnrollmentModeNewHuman {
		if _, dupHandle := s.handles[*code.NewHandle]; dupHandle {
			return nil, model.NewError(model.CodeHandleAlreadyTaken, "Handle is already taken.")
		}
		member = model.Member{
			ID:          id.NewMemberID(),
			Kind:        model.MemberKindHuman,
			Handle:      *code.NewHandle,
			DisplayName: *code.NewDisplayName,
			Status:      model.MemberStatusActive,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		s.members[member.ID] = member
		s.handles[member.Handle] = member.ID
		ev := s.appendEventLocked(model.EventMemberUpdated, nil, nil, nil, model.MemberUpdatedPayload{
			Member: member,
			Reason: model.MemberReasonOnboarded,
		}, now)
		emitted = &ev
	} else {
		m, exists := s.members[*code.TargetMemberID]
		if !exists {
			return nil, model.NewError(model.CodeEnrollmentCodeInvalid, "Target member does not exist.")
		}
		if m.Kind != model.MemberKindHuman || m.Status != model.MemberStatusActive {
			return nil, model.NewError(model.CodeMemberOffboarded, "Target human member is not active.")
		}
		member = m
	}

	cid := code.ID
	dev := model.TrustedDevice{
		ID:                id.NewDeviceID(),
		MemberID:          member.ID,
		DeviceLabel:       in.DeviceLabel,
		Platform:          in.Platform,
		PublicKey:         in.PublicKey,
		Status:            model.DeviceStatusActive,
		EnrolledViaCodeID: &cid,
		CreatedAt:         now,
	}
	s.devices[dev.ID] = dev
	s.devByPubKey[dev.PublicKey] = dev.ID

	devID := dev.ID
	code.ConsumedAt = &now
	code.ConsumedByDeviceID = &devID
	s.codes[code.ID] = code

	return &EnrollResult{
		Member: *cloneMember(member),
		Device: *cloneDevice(dev),
		Event:  emitted,
	}, nil
}

func (s *MemoryStore) ListDevices(ctx context.Context, memberID string) ([]model.TrustedDevice, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []model.TrustedDevice{}
	for _, d := range s.devices {
		if memberID != "" && d.MemberID != memberID {
			continue
		}
		out = append(out, *cloneDevice(d))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Time.Equal(out[j].CreatedAt.Time) {
			return out[i].CreatedAt.Time.After(out[j].CreatedAt.Time)
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

func (s *MemoryStore) RevokeDevice(ctx context.Context, deviceID string) (*model.TrustedDevice, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.devices[deviceID]
	if !ok {
		return nil, model.NewError(model.CodeNotFound, "Trusted device not found.")
	}
	if d.Status != model.DeviceStatusRevoked {
		now := model.Now()
		d.Status = model.DeviceStatusRevoked
		d.RevokedAt = &now
		s.devices[deviceID] = d
	}
	for k, tok := range s.pushTokens {
		if tok.DeviceID == deviceID {
			delete(s.pushTokens, k)
		}
	}
	return cloneDevice(d), nil
}

func (s *MemoryStore) OffboardMember(ctx context.Context, memberID string) (*OffboardMemberResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.members[memberID]
	if !ok {
		return nil, model.NewError(model.CodeNotFound, "Member not found.")
	}
	now := model.Now()
	res := &OffboardMemberResult{
		Member:           m,
		RevokedDeviceIDs: []string{},
		OffboardedBots:   []model.Member{},
		Events:           []model.Event{},
	}

	if m.Status == model.MemberStatusActive {
		m.Status = model.MemberStatusOffboarded
		m.OffboardedAt = &now
		m.UpdatedAt = now
		s.members[memberID] = m
		res.Member = *cloneMember(m)
		ev := s.appendEventLocked(model.EventMemberUpdated, nil, nil, nil, model.MemberUpdatedPayload{
			Member: res.Member,
			Reason: model.MemberReasonOffboarded,
		}, now)
		res.Events = append(res.Events, ev)
	}

	if m.Kind == model.MemberKindHuman {
		for idKey, d := range s.devices {
			if d.MemberID == memberID && d.Status == model.DeviceStatusActive {
				d.Status = model.DeviceStatusRevoked
				d.RevokedAt = &now
				s.devices[idKey] = d
				res.RevokedDeviceIDs = append(res.RevokedDeviceIDs, d.ID)
			}
		}
		sort.Strings(res.RevokedDeviceIDs)
		for k, tok := range s.pushTokens {
			if tok.MemberID == memberID {
				delete(s.pushTokens, k)
			}
		}

		var botIDs []string
		for idKey, b := range s.members {
			if b.Kind == model.MemberKindBot && b.OwnerMemberID != nil && *b.OwnerMemberID == memberID && b.Status == model.MemberStatusActive {
				botIDs = append(botIDs, idKey)
			}
		}
		sort.Strings(botIDs)
		for _, bid := range botIDs {
			b := s.members[bid]
			b.Status = model.MemberStatusOffboarded
			b.OffboardedAt = &now
			b.UpdatedAt = now
			s.members[bid] = b
			res.OffboardedBots = append(res.OffboardedBots, *cloneMember(b))
			ev := s.appendEventLocked(model.EventMemberUpdated, nil, nil, nil, model.MemberUpdatedPayload{
				Member: *cloneMember(b),
				Reason: model.MemberReasonOffboarded,
			}, now)
			res.Events = append(res.Events, ev)
		}
	}
	return res, nil
}

func (s *MemoryStore) GetMe(ctx context.Context, deviceID string) (*MeResult, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	dev, ok := s.devices[deviceID]
	if !ok {
		return nil, model.NewError(model.CodeNotFound, "Trusted device not found.")
	}
	mem := s.members[dev.MemberID]
	bots := []model.Member{}
	for _, m := range s.members {
		if m.Kind == model.MemberKindBot && m.Status == model.MemberStatusActive && m.HostDeviceID != nil && *m.HostDeviceID == deviceID {
			bots = append(bots, *cloneMember(m))
		}
	}
	sortMembersAsc(bots)
	return &MeResult{
		Member:     *cloneMember(mem),
		Device:     *cloneDevice(dev),
		HostedBots: bots,
		LatestSeq:  s.nextSeq,
	}, nil
}

func (s *MemoryStore) GetMember(ctx context.Context, memberID string) (*model.Member, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	m, ok := s.members[memberID]
	if !ok {
		return nil, model.NewError(model.CodeNotFound, "Member not found.")
	}
	return cloneMember(m), nil
}

func (s *MemoryStore) ListMembers(ctx context.Context, filter ListMembersFilter) ([]model.Member, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []model.Member{}
	for _, m := range s.members {
		if filter.Kind != nil && m.Kind != *filter.Kind {
			continue
		}
		if filter.Status != nil && m.Status != *filter.Status {
			continue
		}
		if filter.HostDeviceID != nil && (m.HostDeviceID == nil || *m.HostDeviceID != *filter.HostDeviceID) {
			continue
		}
		out = append(out, *cloneMember(m))
	}
	sortMembersAsc(out)
	return out, nil
}

func (s *MemoryStore) UpdateMemberProfile(ctx context.Context, in UpdateMemberProfileInput) (*model.Member, *model.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	member, ok := s.members[in.MemberID]
	if !ok || member.Kind != model.MemberKindHuman || member.Status != model.MemberStatusActive {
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
		if existingID, exists := s.handles[*in.Handle]; exists && existingID != member.ID {
			return nil, nil, model.NewError(model.CodeHandleAlreadyTaken, "Handle is already taken.")
		}
		delete(s.handles, member.Handle)
		s.handles[*in.Handle] = member.ID
		member.Handle = *in.Handle
	}
	member.DisplayName = in.DisplayName
	member.AvatarURL = copyStrPtr(in.AvatarURL)
	now := model.Now()
	member.UpdatedAt = now
	s.members[member.ID] = member
	ev := s.appendEventLocked(model.EventMemberUpdated, nil, &member.ID, nil, model.MemberUpdatedPayload{
		Member: *cloneMember(member), Reason: model.MemberReasonProfileUpdated,
	}, now)
	return cloneMember(member), &ev, nil
}

func (s *MemoryStore) OnboardBot(ctx context.Context, in OnboardBotInput) (*model.Member, *model.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.handles[in.Handle]; exists {
		return nil, nil, model.NewError(model.CodeHandleAlreadyTaken, "Bot handle is already taken.")
	}
	now := model.Now()
	ownerID := in.OwnerMemberID
	hostDevID := in.HostDeviceID
	hostLabel := in.HostLabel
	bot := model.Member{
		ID:            id.NewMemberID(),
		Kind:          model.MemberKindBot,
		Handle:        in.Handle,
		DisplayName:   in.DisplayName,
		AvatarURL:     copyStrPtr(in.AvatarURL),
		Status:        model.MemberStatusActive,
		OwnerMemberID: &ownerID,
		HostDeviceID:  &hostDevID,
		HostLabel:     &hostLabel,
		Metadata:      normalizeJSON(in.Metadata),
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	s.members[bot.ID] = bot
	s.handles[bot.Handle] = bot.ID
	ev := s.appendEventLocked(model.EventMemberUpdated, nil, &ownerID, nil, model.MemberUpdatedPayload{
		Member: *cloneMember(bot),
		Reason: model.MemberReasonOnboarded,
	}, now)
	return cloneMember(bot), &ev, nil
}

func (s *MemoryStore) UpdateBot(ctx context.Context, in UpdateBotInput) (*model.Member, *model.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bot, ok := s.members[in.BotID]
	if !ok || bot.Kind != model.MemberKindBot {
		return nil, nil, model.NewError(model.CodeBotNotFound, "Bot not found.")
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
		bot.AvatarURL = copyStrPtr(in.AvatarURL)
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
	now := model.Now()
	bot.UpdatedAt = now
	s.members[bot.ID] = bot
	ev := s.appendEventLocked(model.EventMemberUpdated, nil, bot.OwnerMemberID, nil, model.MemberUpdatedPayload{
		Member: *cloneMember(bot),
		Reason: model.MemberReasonProfileUpdated,
	}, now)
	return cloneMember(bot), &ev, nil
}

func (s *MemoryStore) OffboardBot(ctx context.Context, botID, hostDeviceID string) (*model.Member, *model.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bot, ok := s.members[botID]
	if !ok || bot.Kind != model.MemberKindBot {
		return nil, nil, model.NewError(model.CodeBotNotFound, "Bot not found.")
	}
	if bot.HostDeviceID == nil || *bot.HostDeviceID != hostDeviceID {
		return nil, nil, model.NewError(model.CodeBotHostMismatch, "Bot is hosted on a different trusted device.")
	}
	if bot.Status == model.MemberStatusOffboarded {
		return cloneMember(bot), nil, nil
	}
	now := model.Now()
	bot.Status = model.MemberStatusOffboarded
	bot.OffboardedAt = &now
	bot.UpdatedAt = now
	s.members[botID] = bot
	ev := s.appendEventLocked(model.EventMemberUpdated, nil, bot.OwnerMemberID, nil, model.MemberUpdatedPayload{
		Member: *cloneMember(bot),
		Reason: model.MemberReasonOffboarded,
	}, now)
	return cloneMember(bot), &ev, nil
}

func (s *MemoryStore) ListConversations(ctx context.Context, visibilityMemberIDs []string, humanMemberID string) ([]model.ConversationSummary, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	visSet := toSet(visibilityMemberIDs)
	var convs []model.Conversation
	for _, c := range s.convs {
		if !s.isConvVisibleLocked(c.ID, visSet) {
			continue
		}
		convs = append(convs, s.materializeConvLocked(c))
	}
	sort.Slice(convs, func(i, j int) bool {
		ti := convs[i].CreatedAt.Time
		if convs[i].LastMessageAt != nil {
			ti = convs[i].LastMessageAt.Time
		}
		tj := convs[j].CreatedAt.Time
		if convs[j].LastMessageAt != nil {
			tj = convs[j].LastMessageAt.Time
		}
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return convs[i].ID > convs[j].ID
	})

	out := make([]model.ConversationSummary, 0, len(convs))
	for _, c := range convs {
		var lastMsg *model.Message
		if c.LastMessageID != nil {
			if m, ok := s.messages[*c.LastMessageID]; ok {
				lastMsg = cloneMessage(m)
			}
		}
		var rc *model.ReadCursor
		if cur, ok := s.readCursors[c.ID+"|"+humanMemberID]; ok {
			rc = cloneReadCursor(cur)
		}
		out = append(out, model.ConversationSummary{
			Conversation: c,
			LastMessage:  lastMsg,
			ReadCursor:   rc,
		})
	}
	return out, nil
}

func (s *MemoryStore) ListDiscoverableChannels(ctx context.Context, humanMemberID, query string) ([]model.PublicChannel, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	needle := strings.ToLower(strings.TrimSpace(query))
	out := []model.PublicChannel{}
	for _, conversation := range s.convs {
		if conversation.Kind != model.ConversationKindChannel || !conversation.Discoverable {
			continue
		}
		name, topic := "", ""
		if conversation.Name != nil {
			name = *conversation.Name
		}
		if conversation.Topic != nil {
			topic = *conversation.Topic
		}
		if needle != "" && !strings.Contains(strings.ToLower(name), needle) && !strings.Contains(strings.ToLower(topic), needle) && !strings.Contains(strings.ToLower(conversation.ID), needle) {
			continue
		}
		members := s.convMembers[conversation.ID]
		joined := false
		for _, member := range members {
			if member.MemberID == humanMemberID {
				joined = true
				break
			}
		}
		out = append(out, model.PublicChannel{Conversation: s.materializeConvLocked(conversation), MemberCount: len(members), Joined: joined})
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(*out[i].Conversation.Name) < strings.ToLower(*out[j].Conversation.Name)
	})
	return out, nil
}

func (s *MemoryStore) CreateChannel(ctx context.Context, in CreateChannelInput) (*model.Conversation, *model.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	memberIDs := model.DedupStrings(append([]string{in.ActingMemberID}, in.MemberIDs...))
	for _, mid := range memberIDs {
		m, ok := s.members[mid]
		if !ok {
			return nil, nil, model.NewError(model.CodeNotFound, fmt.Sprintf("Member %q not found.", mid))
		}
		if m.Status != model.MemberStatusActive {
			return nil, nil, model.NewError(model.CodeMemberOffboarded, fmt.Sprintf("Member %q is offboarded.", mid))
		}
	}

	now := model.Now()
	name := in.Name
	conv := model.Conversation{
		ID:                id.NewConversationID(),
		Kind:              model.ConversationKindChannel,
		Name:              &name,
		Topic:             copyStrPtr(in.Topic),
		CreatedByMemberID: in.ActingMemberID,
		Discoverable:      in.Discoverable,
		MemberIDs:         memberIDs,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	s.convs[conv.ID] = conv
	cms := make([]model.ConversationMember, 0, len(memberIDs))
	for _, mid := range memberIDs {
		cms = append(cms, model.ConversationMember{
			ConversationID:  conv.ID,
			MemberID:        mid,
			JoinedAt:        now,
			AddedByMemberID: in.ActingMemberID,
		})
	}
	s.convMembers[conv.ID] = cms

	convID := conv.ID
	actorID := in.ActingMemberID
	mat := s.materializeConvLocked(conv)
	ev := s.appendEventLocked(model.EventConversationCreated, &convID, &actorID, nil, model.ConversationCreatedPayload{
		Conversation:  mat,
		ActorMemberID: actorID,
	}, now)
	return &mat, &ev, nil
}

func (s *MemoryStore) GetOrCreateDM(ctx context.Context, actingMemberID, peerMemberID string) (*model.Conversation, bool, *model.Event, error) {
	if actingMemberID == peerMemberID {
		return nil, false, nil, model.NewError(model.CodeInvalidArgument, "Self-DM is not allowed.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	dmKey := model.CanonicalDMKey(actingMemberID, peerMemberID)
	if existingID, ok := s.convByDMKey[dmKey]; ok {
		mat := s.materializeConvLocked(s.convs[existingID])
		return &mat, false, nil, nil
	}

	peer, ok := s.members[peerMemberID]
	if !ok {
		return nil, false, nil, model.NewError(model.CodeNotFound, "Peer member not found.")
	}
	if peer.Status != model.MemberStatusActive {
		return nil, false, nil, model.NewError(model.CodeMemberOffboarded, "Cannot start a DM with an offboarded member.")
	}

	now := model.Now()
	memberIDs := []string{actingMemberID, peerMemberID}
	conv := model.Conversation{
		ID:                id.NewConversationID(),
		Kind:              model.ConversationKindDM,
		DMKey:             &dmKey,
		CreatedByMemberID: actingMemberID,
		MemberIDs:         memberIDs,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	s.convs[conv.ID] = conv
	s.convByDMKey[dmKey] = conv.ID
	cms := make([]model.ConversationMember, 0, 2)
	for _, mid := range memberIDs {
		cms = append(cms, model.ConversationMember{
			ConversationID:  conv.ID,
			MemberID:        mid,
			JoinedAt:        now,
			AddedByMemberID: actingMemberID,
		})
	}
	s.convMembers[conv.ID] = cms

	convID := conv.ID
	actorID := actingMemberID
	mat := s.materializeConvLocked(conv)
	ev := s.appendEventLocked(model.EventConversationCreated, &convID, &actorID, nil, model.ConversationCreatedPayload{
		Conversation:  mat,
		ActorMemberID: actorID,
	}, now)
	return &mat, true, &ev, nil
}

func (s *MemoryStore) GetConversation(ctx context.Context, convID string, visibilityMemberIDs []string) (*GetConversationResult, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.convs[convID]
	if !ok {
		return nil, model.NewError(model.CodeNotFound, "Conversation not found.")
	}
	if !s.isConvVisibleLocked(convID, toSet(visibilityMemberIDs)) {
		return nil, model.NewError(model.CodeNotConversationMember, "Caller is not a member of this conversation.")
	}

	cms := append([]model.ConversationMember(nil), s.convMembers[convID]...)
	sort.Slice(cms, func(i, j int) bool {
		if !cms[i].JoinedAt.Time.Equal(cms[j].JoinedAt.Time) {
			return cms[i].JoinedAt.Time.Before(cms[j].JoinedAt.Time)
		}
		return cms[i].MemberID < cms[j].MemberID
	})

	cursors := []model.ReadCursor{}
	for _, rc := range s.readCursors {
		if rc.ConversationID == convID {
			cursors = append(cursors, *cloneReadCursor(rc))
		}
	}
	sort.Slice(cursors, func(i, j int) bool { return cursors[i].MemberID < cursors[j].MemberID })

	return &GetConversationResult{
		Conversation: s.materializeConvLocked(c),
		Members:      cms,
		ReadCursors:  cursors,
	}, nil
}

func (s *MemoryStore) UpdateConversation(ctx context.Context, in UpdateConversationInput) (*model.Conversation, *model.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.convs[in.ConversationID]
	if !ok {
		return nil, nil, model.NewError(model.CodeNotFound, "Conversation not found.")
	}
	if !s.isMemberInConvLocked(in.ConversationID, in.ActingMemberID) {
		return nil, nil, model.NewError(model.CodeNotConversationMember, "Acting member is not a member of this conversation.")
	}
	if c.Kind == model.ConversationKindDM {
		return nil, nil, model.NewError(model.CodeDMMutationNotAllowed, "DM conversations cannot be modified.")
	}
	if in.HasName {
		n := in.Name
		c.Name = &n
	}
	if in.HasTopic {
		c.Topic = copyStrPtr(in.Topic)
	}
	now := model.Now()
	c.UpdatedAt = now
	s.convs[c.ID] = c

	mat := s.materializeConvLocked(c)
	convID := c.ID
	actorID := in.ActingMemberID
	ev := s.appendEventLocked(model.EventConversationUpdated, &convID, &actorID, nil, model.ConversationUpdatedPayload{
		Conversation:  mat,
		ActorMemberID: actorID,
		Change:        model.ConversationChangeMetadata,
	}, now)
	return &mat, &ev, nil
}

func (s *MemoryStore) AddConversationMembers(ctx context.Context, in AddMembersInput) (*model.Conversation, []string, *model.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.convs[in.ConversationID]
	if !ok {
		return nil, nil, nil, model.NewError(model.CodeNotFound, "Conversation not found.")
	}
	uniqueIDs := model.DedupStrings(in.MemberIDs)
	selfJoin := c.Discoverable && len(uniqueIDs) == 1 && uniqueIDs[0] == in.ActingMemberID
	if !s.isMemberInConvLocked(in.ConversationID, in.ActingMemberID) && !selfJoin {
		return nil, nil, nil, model.NewError(model.CodeNotConversationMember, "Acting member is not a member of this conversation.")
	}
	if c.Kind == model.ConversationKindDM {
		return nil, nil, nil, model.NewError(model.CodeDMMutationNotAllowed, "Cannot add members to a DM conversation.")
	}
	for _, mid := range uniqueIDs {
		m, exists := s.members[mid]
		if !exists {
			return nil, nil, nil, model.NewError(model.CodeNotFound, fmt.Sprintf("Member %q not found.", mid))
		}
		if m.Status != model.MemberStatusActive {
			return nil, nil, nil, model.NewError(model.CodeMemberOffboarded, fmt.Sprintf("Member %q is offboarded.", mid))
		}
	}

	now := model.Now()
	added := []string{}
	for _, mid := range uniqueIDs {
		if s.isMemberInConvLocked(c.ID, mid) {
			continue
		}
		s.convMembers[c.ID] = append(s.convMembers[c.ID], model.ConversationMember{
			ConversationID:  c.ID,
			MemberID:        mid,
			JoinedAt:        now,
			AddedByMemberID: in.ActingMemberID,
		})
		added = append(added, mid)
	}

	var ev *model.Event
	if len(added) > 0 {
		c.UpdatedAt = now
		s.convs[c.ID] = c
		mat := s.materializeConvLocked(c)
		convID := c.ID
		actorID := in.ActingMemberID
		e := s.appendEventLocked(model.EventConversationUpdated, &convID, &actorID, nil, model.ConversationUpdatedPayload{
			Conversation:   mat,
			ActorMemberID:  actorID,
			Change:         model.ConversationChangeMemberAdded,
			AddedMemberIDs: added,
		}, now)
		ev = &e
		return &mat, added, ev, nil
	}

	mat := s.materializeConvLocked(c)
	return &mat, added, nil, nil
}

func (s *MemoryStore) RemoveConversationMember(ctx context.Context, in RemoveMemberInput) (*model.Conversation, *model.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.convs[in.ConversationID]
	if !ok {
		return nil, nil, model.NewError(model.CodeNotFound, "Conversation not found.")
	}
	if !s.isMemberInConvLocked(in.ConversationID, in.ActingMemberID) {
		return nil, nil, model.NewError(model.CodeNotConversationMember, "Acting member is not a member of this conversation.")
	}
	if c.Kind == model.ConversationKindDM {
		return nil, nil, model.NewError(model.CodeDMMutationNotAllowed, "Cannot remove members from a DM conversation.")
	}

	cms := s.convMembers[c.ID]
	idx := -1
	for i, cm := range cms {
		if cm.MemberID == in.TargetMemberID {
			idx = i
			break
		}
	}
	if idx == -1 {
		return nil, nil, model.NewError(model.CodeNotFound, "Member is not in this conversation.")
	}
	s.convMembers[c.ID] = append(cms[:idx], cms[idx+1:]...)

	now := model.Now()
	c.UpdatedAt = now
	s.convs[c.ID] = c
	mat := s.materializeConvLocked(c)

	convID := c.ID
	actorID := in.ActingMemberID
	targetID := in.TargetMemberID
	ev := s.appendEventLocked(model.EventConversationUpdated, &convID, &actorID, &targetID, model.ConversationUpdatedPayload{
		Conversation:    mat,
		ActorMemberID:   actorID,
		Change:          model.ConversationChangeMemberRemoved,
		RemovedMemberID: &targetID,
	}, now)
	return &mat, &ev, nil
}

func (s *MemoryStore) ListMessages(ctx context.Context, in ListMessagesInput) ([]model.Message, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, ok := s.convs[in.ConversationID]; !ok {
		return nil, false, model.NewError(model.CodeNotFound, "Conversation not found.")
	}
	if !s.isConvVisibleLocked(in.ConversationID, toSet(in.VisibilityMemberIDs)) {
		return nil, false, model.NewError(model.CodeNotConversationMember, "Caller is not a member of this conversation.")
	}
	if in.RootID != nil {
		root, ok := s.messages[*in.RootID]
		if !ok || root.ConversationID != in.ConversationID {
			return nil, false, model.NewError(model.CodeNotFound, "Root message not found in conversation.")
		}
	}

	var all []model.Message
	for _, mid := range s.convMsgs[in.ConversationID] {
		m := s.messages[mid]
		if in.RootID == nil {
			if m.RootID != nil {
				continue
			}
		} else {
			if m.RootID == nil || *m.RootID != *in.RootID {
				continue
			}
		}
		all = append(all, *cloneMessage(m))
	}
	sort.Slice(all, func(i, j int) bool {
		if !all[i].CreatedAt.Time.Equal(all[j].CreatedAt.Time) {
			return all[i].CreatedAt.Time.Before(all[j].CreatedAt.Time)
		}
		return all[i].ID < all[j].ID
	})

	if in.BeforeID != nil {
		anchor, ok := s.messages[*in.BeforeID]
		if !ok || anchor.ConversationID != in.ConversationID {
			return nil, false, model.NewError(model.CodeNotFound, "Anchor message not found in conversation.")
		}
		var filtered []model.Message
		for _, m := range all {
			if m.CreatedAt.Time.Before(anchor.CreatedAt.Time) ||
				(m.CreatedAt.Time.Equal(anchor.CreatedAt.Time) && m.ID < anchor.ID) {
				filtered = append(filtered, m)
			}
		}
		hasMore := len(filtered) > in.Limit
		if hasMore {
			filtered = filtered[len(filtered)-in.Limit:]
		}
		if filtered == nil {
			filtered = []model.Message{}
		}
		return filtered, hasMore, nil
	}

	if in.AfterID != nil {
		anchor, ok := s.messages[*in.AfterID]
		if !ok || anchor.ConversationID != in.ConversationID {
			return nil, false, model.NewError(model.CodeNotFound, "Anchor message not found in conversation.")
		}
		var filtered []model.Message
		for _, m := range all {
			if m.CreatedAt.Time.After(anchor.CreatedAt.Time) ||
				(m.CreatedAt.Time.Equal(anchor.CreatedAt.Time) && m.ID > anchor.ID) {
				filtered = append(filtered, m)
			}
		}
		hasMore := len(filtered) > in.Limit
		if hasMore {
			filtered = filtered[:in.Limit]
		}
		if filtered == nil {
			filtered = []model.Message{}
		}
		return filtered, hasMore, nil
	}

	hasMore := len(all) > in.Limit
	if hasMore {
		all = all[len(all)-in.Limit:]
	}
	if all == nil {
		all = []model.Message{}
	}
	return all, hasMore, nil
}

func (s *MemoryStore) SendMessage(ctx context.Context, in SendMessageInput) (*model.Message, bool, *model.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.convs[in.ConversationID]
	if !ok {
		return nil, false, nil, model.NewError(model.CodeNotFound, "Conversation not found.")
	}
	if !s.isMemberInConvLocked(in.ConversationID, in.SenderMemberID) {
		return nil, false, nil, model.NewError(model.CodeNotConversationMember, "Acting member is not a member of this conversation.")
	}

	idempKey := in.ConversationID + "|" + in.SenderMemberID + "|" + in.ClientMsgID
	if existingID, exists := s.msgIdemp[idempKey]; exists {
		existing := s.messages[existingID]
		if existing.Body == in.Body && equalStrPtr(existing.RootID, in.RootID) {
			return cloneMessage(existing), false, nil, nil
		}
		return nil, false, nil, model.NewError(model.CodeIdempotencyConflict, "client_msg_id was reused with a different body or root_id.")
	}

	if c.Kind == model.ConversationKindDM {
		for _, cm := range s.convMembers[c.ID] {
			if cm.MemberID != in.SenderMemberID {
				if peer, exists := s.members[cm.MemberID]; exists && peer.Status == model.MemberStatusOffboarded {
					return nil, false, nil, model.NewError(model.CodeMemberOffboarded, "Cannot send message in DM with an offboarded member.")
				}
			}
		}
	}

	if in.RootID != nil {
		parent, exists := s.messages[*in.RootID]
		if !exists || parent.ConversationID != c.ID {
			return nil, false, nil, model.NewError(model.CodeNotFound, "Parent root_id message not found in conversation.")
		}
		if parent.RootID != nil {
			return nil, false, nil, model.NewError(model.CodeInvalidArgument, "Nested thread replies are not allowed; root_id must reference a top-level message.")
		}
	}

	mentions := model.DedupStrings(in.Mentions)
	for _, mid := range mentions {
		if !s.isMemberInConvLocked(c.ID, mid) {
			return nil, false, nil, model.NewError(model.CodeInvalidArgument, fmt.Sprintf("Mentioned member %q is not in this conversation.", mid))
		}
	}

	now := model.Now()
	msg := model.Message{
		ID:             id.NewMessageID(),
		ConversationID: c.ID,
		SenderMemberID: in.SenderMemberID,
		SenderDeviceID: in.SenderDeviceID,
		ClientMsgID:    in.ClientMsgID,
		RootID:         copyStrPtr(in.RootID),
		Body:           in.Body,
		Mentions:       mentions,
		ReplyCount:     0,
		CreatedAt:      now,
	}
	s.messages[msg.ID] = msg
	s.convMsgs[c.ID] = append(s.convMsgs[c.ID], msg.ID)
	s.msgIdemp[idempKey] = msg.ID

	if in.RootID != nil {
		parent := s.messages[*in.RootID]
		parent.ReplyCount++
		parent.LastReplyAt = &now
		s.messages[parent.ID] = parent
	}

	msgID := msg.ID
	c.LastMessageID = &msgID
	c.LastMessageAt = &now
	c.UpdatedAt = now
	s.convs[c.ID] = c

	convID := c.ID
	actorID := in.SenderMemberID
	ev := s.appendEventLocked(model.EventMessageCreated, &convID, &actorID, nil, model.MessageCreatedPayload{
		Message: *cloneMessage(msg),
	}, now)
	return cloneMessage(msg), true, &ev, nil
}

func (s *MemoryStore) ImportMessages(_ context.Context, convID string, items []ImportMessageItem) ([]ImportMessageResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	c, ok := s.convs[convID]
	if !ok {
		return nil, model.NewError(model.CodeNotFound, "Conversation not found.")
	}

	origConv := c
	origParents := make(map[string]model.Message)
	origConvMsgsLen := len(s.convMsgs[c.ID])
	insertedMsgIDs := make([]string, 0, len(items))
	insertedIdempKeys := make([]string, 0, len(items))
	rollback := func() {
		for pid, pmsg := range origParents {
			s.messages[pid] = pmsg
		}
		for _, mid := range insertedMsgIDs {
			delete(s.messages, mid)
		}
		for _, key := range insertedIdempKeys {
			delete(s.msgIdemp, key)
		}
		s.convMsgs[c.ID] = s.convMsgs[c.ID][:origConvMsgsLen]
		s.convs[c.ID] = origConv
	}

	results := make([]ImportMessageResult, 0, len(items))
	for _, item := range items {
		if !s.isMemberInConvLocked(c.ID, item.SenderMemberID) {
			rollback()
			return nil, model.NewError(model.CodeNotConversationMember, "Acting member is not a member of this conversation.")
		}

		idempKey := c.ID + "|" + item.SenderMemberID + "|" + item.ClientMsgID
		if existingID, exists := s.msgIdemp[idempKey]; exists {
			existing := s.messages[existingID]
			if existing.Body == item.Body && equalStrPtr(existing.RootID, item.RootID) {
				results = append(results, ImportMessageResult{
					ClientMsgID: item.ClientMsgID,
					MessageID:   existing.ID,
					Status:      "existing",
				})
				continue
			}
			rollback()
			return nil, model.NewError(model.CodeIdempotencyConflict, "client_msg_id was reused with a different body or root_id.")
		}

		if item.RootID != nil {
			parent, exists := s.messages[*item.RootID]
			if !exists || parent.ConversationID != c.ID {
				rollback()
				return nil, model.NewError(model.CodeNotFound, "Parent root_id message not found in conversation.")
			}
			if parent.RootID != nil {
				rollback()
				return nil, model.NewError(model.CodeInvalidArgument, "Nested thread replies are not allowed; root_id must reference a top-level message.")
			}
		}

		mentions := model.DedupStrings(item.Mentions)
		for _, mid := range mentions {
			if !s.isMemberInConvLocked(c.ID, mid) {
				rollback()
				return nil, model.NewError(model.CodeInvalidArgument, fmt.Sprintf("Mentioned member %q is not in this conversation.", mid))
			}
		}

		ts := model.NewTimestamp(item.CreatedAt)
		msg := model.Message{
			ID:             id.NewMessageID(),
			ConversationID: c.ID,
			SenderMemberID: item.SenderMemberID,
			SenderDeviceID: item.SenderDeviceID,
			ClientMsgID:    item.ClientMsgID,
			RootID:         copyStrPtr(item.RootID),
			Body:           item.Body,
			Mentions:       mentions,
			ReplyCount:     0,
			CreatedAt:      ts,
		}
		s.messages[msg.ID] = msg
		s.convMsgs[c.ID] = append(s.convMsgs[c.ID], msg.ID)
		s.msgIdemp[idempKey] = msg.ID
		insertedMsgIDs = append(insertedMsgIDs, msg.ID)
		insertedIdempKeys = append(insertedIdempKeys, idempKey)

		if item.RootID != nil {
			parent := s.messages[*item.RootID]
			if _, saved := origParents[parent.ID]; !saved {
				origParents[parent.ID] = parent
			}
			parent.ReplyCount++
			if parent.LastReplyAt == nil || ts.Time.After(parent.LastReplyAt.Time) {
				tsCopy := ts
				parent.LastReplyAt = &tsCopy
			}
			s.messages[parent.ID] = parent
		}

		if c.LastMessageAt == nil || ts.Time.After(c.LastMessageAt.Time) ||
			(ts.Time.Equal(c.LastMessageAt.Time) && (c.LastMessageID == nil || msg.ID > *c.LastMessageID)) {
			msgIDCopy := msg.ID
			tsCopy := ts
			c.LastMessageID = &msgIDCopy
			c.LastMessageAt = &tsCopy
		}

		results = append(results, ImportMessageResult{
			ClientMsgID: item.ClientMsgID,
			MessageID:   msg.ID,
			Status:      "created",
		})
	}

	s.convs[c.ID] = c
	return results, nil
}

func (s *MemoryStore) MarkRead(ctx context.Context, in MarkReadInput) (*model.ReadCursor, *model.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.convs[in.ConversationID]; !ok {
		return nil, nil, model.NewError(model.CodeNotFound, "Conversation not found.")
	}
	if !s.isMemberInConvLocked(in.ConversationID, in.ActingMemberID) {
		return nil, nil, model.NewError(model.CodeNotConversationMember, "Acting member is not a member of this conversation.")
	}
	targetMsg, ok := s.messages[in.LastReadMessageID]
	if !ok || targetMsg.ConversationID != in.ConversationID {
		return nil, nil, model.NewError(model.CodeNotFound, "Message not found in conversation.")
	}

	rcKey := in.ConversationID + "|" + in.ActingMemberID
	if existing, exists := s.readCursors[rcKey]; exists && existing.LastReadMessageID != nil {
		if curMsg, ok := s.messages[*existing.LastReadMessageID]; ok {
			if curMsg.CreatedAt.Time.After(targetMsg.CreatedAt.Time) ||
				(curMsg.CreatedAt.Time.Equal(targetMsg.CreatedAt.Time) && curMsg.ID >= targetMsg.ID) {
				return cloneReadCursor(existing), nil, nil
			}
		}
	}

	now := model.Now()
	msgID := targetMsg.ID
	rc := model.ReadCursor{
		ConversationID:    in.ConversationID,
		MemberID:          in.ActingMemberID,
		LastReadMessageID: &msgID,
		LastReadAt:        now,
		UpdatedAt:         now,
	}
	s.readCursors[rcKey] = rc

	convID := in.ConversationID
	actorID := in.ActingMemberID
	ev := s.appendEventLocked(model.EventReadUpdated, &convID, &actorID, nil, model.ReadUpdatedPayload{
		ReadCursor: *cloneReadCursor(rc),
	}, now)
	return cloneReadCursor(rc), &ev, nil
}

func (s *MemoryStore) ListVisibleEvents(ctx context.Context, visibilityMemberIDs []string, afterSeq uint64, limit int) (*ListEventsResult, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	visSet := toSet(visibilityMemberIDs)
	events := []model.Event{}
	for _, ev := range s.events {
		if ev.Seq <= afterSeq {
			continue
		}
		if !s.isEventVisibleLocked(visSet, ev) {
			continue
		}
		events = append(events, ev)
		if len(events) > limit {
			break
		}
	}

	hasMore := len(events) > limit
	if hasMore {
		events = events[:limit]
	}

	var nextSeq uint64
	if len(events) > 0 {
		nextSeq = events[len(events)-1].Seq
	} else {
		nextSeq = max(afterSeq, s.nextSeq)
	}
	return &ListEventsResult{
		Events:    events,
		NextSeq:   nextSeq,
		LatestSeq: s.nextSeq,
		HasMore:   hasMore,
	}, nil
}

func (s *MemoryStore) IsEventVisibleToDevice(ctx context.Context, deviceID string, ev model.Event) (bool, error) {
	if ev.Type == model.EventMemberUpdated {
		return true, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	vis, err := s.visibilityLocked(deviceID)
	if err != nil {
		return false, err
	}
	return s.isEventVisibleLocked(toSet(vis), ev), nil
}

func (s *MemoryStore) GetIdempotencyRecord(ctx context.Context, deviceID, method, path, key string) (*IdempotencyRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	k := deviceID + "|" + method + "|" + path + "|" + key
	rec, ok := s.idempKeys[k]
	if !ok || !rec.ExpiresAt.After(time.Now().UTC()) {
		return nil, nil
	}
	cp := rec
	cp.ResponseBody = append([]byte(nil), rec.ResponseBody...)
	return &cp, nil
}

func (s *MemoryStore) SaveIdempotencyRecord(ctx context.Context, rec IdempotencyRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := rec.DeviceID + "|" + rec.Method + "|" + rec.Path + "|" + rec.IdempotencyKey
	now := time.Now().UTC()
	if existing, ok := s.idempKeys[k]; ok && existing.ExpiresAt.After(now) {
		return nil
	}
	cp := rec
	cp.CreatedAt = now
	cp.ResponseBody = append([]byte(nil), rec.ResponseBody...)
	s.idempKeys[k] = cp
	return nil
}

// --- MemoryStore internal helpers ---

func (s *MemoryStore) appendEventLocked(
	evType model.EventType,
	convID, actorID, affectedID *string,
	payload any,
	occurred model.Timestamp,
) model.Event {
	s.nextSeq++
	raw, _ := json.Marshal(payload)
	ev := model.Event{
		Seq:              s.nextSeq,
		EventID:          id.NewEventID(),
		Type:             evType,
		ConversationID:   copyStrPtr(convID),
		ActorMemberID:    copyStrPtr(actorID),
		AffectedMemberID: copyStrPtr(affectedID),
		OccurredAt:       occurred,
		Payload:          raw,
	}
	s.events = append(s.events, ev)
	return ev
}

func (s *MemoryStore) isMemberInConvLocked(convID, memberID string) bool {
	for _, cm := range s.convMembers[convID] {
		if cm.MemberID == memberID {
			return true
		}
	}
	return false
}

func (s *MemoryStore) isConvVisibleLocked(convID string, visSet map[string]struct{}) bool {
	for _, cm := range s.convMembers[convID] {
		if _, ok := visSet[cm.MemberID]; ok {
			return true
		}
	}
	return false
}

func (s *MemoryStore) isEventVisibleLocked(visSet map[string]struct{}, ev model.Event) bool {
	if ev.Type == model.EventMemberUpdated {
		return true
	}
	if ev.AffectedMemberID != nil {
		if _, ok := visSet[*ev.AffectedMemberID]; ok {
			return true
		}
	}
	if ev.ConversationID != nil && s.isConvVisibleLocked(*ev.ConversationID, visSet) {
		return true
	}
	return false
}

func (s *MemoryStore) materializeConvLocked(c model.Conversation) model.Conversation {
	cms := append([]model.ConversationMember(nil), s.convMembers[c.ID]...)
	sort.Slice(cms, func(i, j int) bool {
		if !cms[i].JoinedAt.Time.Equal(cms[j].JoinedAt.Time) {
			return cms[i].JoinedAt.Time.Before(cms[j].JoinedAt.Time)
		}
		return cms[i].MemberID < cms[j].MemberID
	})
	mids := make([]string, 0, len(cms))
	for _, cm := range cms {
		mids = append(mids, cm.MemberID)
	}
	c.MemberIDs = mids
	return c
}

func sortMembersAsc(ms []model.Member) {
	sort.Slice(ms, func(i, j int) bool {
		if !ms[i].CreatedAt.Time.Equal(ms[j].CreatedAt.Time) {
			return ms[i].CreatedAt.Time.Before(ms[j].CreatedAt.Time)
		}
		return ms[i].ID < ms[j].ID
	})
}

func copyStrPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneMember(m model.Member) *model.Member {
	c := m
	c.AvatarURL = copyStrPtr(m.AvatarURL)
	c.OwnerMemberID = copyStrPtr(m.OwnerMemberID)
	c.HostDeviceID = copyStrPtr(m.HostDeviceID)
	c.HostLabel = copyStrPtr(m.HostLabel)
	if len(m.Metadata) > 0 {
		c.Metadata = append(json.RawMessage(nil), m.Metadata...)
	}
	return &c
}

func cloneDevice(d model.TrustedDevice) *model.TrustedDevice {
	c := d
	c.EnrolledViaCodeID = copyStrPtr(d.EnrolledViaCodeID)
	return &c
}

func cloneCode(ec model.EnrollmentCode) *model.EnrollmentCode {
	c := ec
	c.TargetMemberID = copyStrPtr(ec.TargetMemberID)
	c.NewHandle = copyStrPtr(ec.NewHandle)
	c.NewDisplayName = copyStrPtr(ec.NewDisplayName)
	c.ConsumedByDeviceID = copyStrPtr(ec.ConsumedByDeviceID)
	return &c
}

func cloneMessage(m model.Message) *model.Message {
	c := m
	c.RootID = copyStrPtr(m.RootID)
	c.Mentions = append([]string{}, m.Mentions...)
	return &c
}

func cloneReadCursor(rc model.ReadCursor) *model.ReadCursor {
	c := rc
	c.LastReadMessageID = copyStrPtr(rc.LastReadMessageID)
	return &c
}

func pushTokenKey(deviceID, env string) string {
	return deviceID + "|" + env
}

func (s *MemoryStore) UpsertDevicePushToken(_ context.Context, tok model.DevicePushToken) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tok.Environment == "" {
		tok.Environment = "production"
	}
	if tok.Platform == "" {
		tok.Platform = "ios"
	}
	if tok.UpdatedAt.Time.IsZero() {
		tok.UpdatedAt = model.Now()
	}
	s.pushTokens[pushTokenKey(tok.DeviceID, tok.Environment)] = tok
	return nil
}

func (s *MemoryStore) DeleteDevicePushTokens(_ context.Context, deviceID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, tok := range s.pushTokens {
		if tok.DeviceID == deviceID {
			delete(s.pushTokens, k)
		}
	}
	return nil
}

func (s *MemoryStore) DeleteDevicePushTokenByValue(_ context.Context, token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, tok := range s.pushTokens {
		if tok.Token == token {
			delete(s.pushTokens, k)
		}
	}
	return nil
}

func (s *MemoryStore) ListActivePushTokensByMember(_ context.Context, memberID string) ([]model.DevicePushToken, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []model.DevicePushToken{}
	for _, tok := range s.pushTokens {
		if tok.MemberID != memberID {
			continue
		}
		if dev, ok := s.devices[tok.DeviceID]; !ok || dev.Status != model.DeviceStatusActive {
			continue
		}
		out = append(out, tok)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Time.Equal(out[j].UpdatedAt.Time) {
			return out[i].UpdatedAt.Time.After(out[j].UpdatedAt.Time)
		}
		if out[i].DeviceID != out[j].DeviceID {
			return out[i].DeviceID < out[j].DeviceID
		}
		return out[i].Environment < out[j].Environment
	})
	return out, nil
}

func (s *MemoryStore) ListActivePushTokens(_ context.Context, deviceID string) ([]model.DevicePushToken, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []model.DevicePushToken{}
	for _, tok := range s.pushTokens {
		if deviceID != "" && tok.DeviceID != deviceID {
			continue
		}
		if dev, ok := s.devices[tok.DeviceID]; !ok || dev.Status != model.DeviceStatusActive {
			continue
		}
		out = append(out, tok)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Time.Equal(out[j].UpdatedAt.Time) {
			return out[i].UpdatedAt.Time.After(out[j].UpdatedAt.Time)
		}
		if out[i].DeviceID != out[j].DeviceID {
			return out[i].DeviceID < out[j].DeviceID
		}
		return out[i].Environment < out[j].Environment
	})
	return out, nil
}
