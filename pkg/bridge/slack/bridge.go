package slack

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/sdk"
)

// Dependencies supplies explicit collaborators for constructing a Bridge (useful for testing).
type Dependencies struct {
	GianClient  sdk.Client
	Directory   Directory
	Store       *Store
	Slack       *SlackClient
	CompanyID   string
	OwnerMember MemberProfile
	Logger      *log.Logger
}

// ConversationOverview combines Gian-IM conversations, Slack channels, and active mappings.
type ConversationOverview struct {
	GianConversations []GianConversationInfo
	SlackChannels     []SlackChannel
	Mappings          []ChannelMapping
}

// GianConversationInfo describes a Gian-IM conversation with its resolved display label.
type GianConversationInfo struct {
	Conversation   c.Conversation
	DisplayLabel   string
	SlackChannelID string
}

// botAppRuntime pairs a per-bot Slack App configuration with its dedicated SlackClient.
type botAppRuntime struct {
	cfg    BotAppConfig
	client *SlackClient
}

// Bridge runs bidirectional real-time mirroring between Gian-IM and Slack.
type Bridge struct {
	cfg       Config
	gian      sdk.Client
	dir       Directory
	store     *Store
	slack     *SlackClient
	companyID string
	owner     MemberProfile
	logger    *log.Logger

	membersMu sync.RWMutex
	members   map[string]MemberProfile

	chanLocksMu sync.Mutex
	chanLocks   map[string]*sync.Mutex

	botAppsMu        sync.RWMutex
	botAppsList      []*botAppRuntime
	botAppsByGianID  map[string]*botAppRuntime
	botAppsByUserID  map[string]*botAppRuntime
	botAppsByBotID   map[string]*botAppRuntime
	botAppsByDMChan  map[string]*botAppRuntime
	primaryBotUserID string
	primaryBotID     string

	invitedMu   sync.Mutex
	invitedBots map[string]bool

	slackDedupMu sync.Mutex
	slackDedup   map[string]time.Time

	thinkingMu      sync.Mutex
	thinkingActive  map[thinkingKey]*thinkingEntry
	latestOwnerMsgs map[ownerMsgScopeKey]ownerSlackMsg
	convMetaCache   map[string]convMetaCacheEntry
	thinkingTTL     time.Duration
	thinkingGen     uint64
}

// New constructs a Bridge with explicit dependencies.
func New(cfg Config, deps Dependencies) (*Bridge, error) {
	if deps.GianClient == nil {
		return nil, errors.New("gian client is required")
	}
	if deps.Store == nil {
		return nil, errors.New("mapping store is required")
	}
	if deps.Slack == nil {
		return nil, errors.New("slack client is required")
	}
	logger := deps.Logger
	if logger == nil {
		logger = log.Default()
	}
	cfg.ThinkingEmoji = NormalizeThinkingEmoji(cfg.ThinkingEmoji)
	b := &Bridge{
		cfg:             cfg,
		gian:            deps.GianClient,
		dir:             deps.Directory,
		store:           deps.Store,
		slack:           deps.Slack,
		companyID:       strings.TrimSpace(deps.CompanyID),
		owner:           deps.OwnerMember,
		logger:          logger,
		members:         make(map[string]MemberProfile),
		chanLocks:       make(map[string]*sync.Mutex),
		botAppsByGianID: make(map[string]*botAppRuntime),
		botAppsByUserID: make(map[string]*botAppRuntime),
		botAppsByBotID:  make(map[string]*botAppRuntime),
		botAppsByDMChan: make(map[string]*botAppRuntime),
		invitedBots:     make(map[string]bool),
		slackDedup:      make(map[string]time.Time),
		thinkingActive:  make(map[thinkingKey]*thinkingEntry),
		latestOwnerMsgs: make(map[ownerMsgScopeKey]ownerSlackMsg),
		convMetaCache:   make(map[string]convMetaCacheEntry),
		thinkingTTL:     DefaultThinkingTTL,
	}
	if b.owner.ID != "" {
		b.members[b.owner.ID] = b.owner
	}
	for _, bc := range cfg.BotApps {
		if strings.TrimSpace(bc.GianMemberID) == "" || strings.TrimSpace(bc.SlackBotToken) == "" {
			continue
		}
		botClient := NewSlackClient(cfg.SlackAPIBaseURL, bc.SlackBotToken, bc.SlackAppToken, "", deps.Slack.http)
		b.botAppsList = append(b.botAppsList, &botAppRuntime{
			cfg:    bc,
			client: botClient,
		})
	}
	b.rebuildBotAppIndexesLocked()
	return b, nil
}

// NewFromConfig loads persisted device credentials (or enrolls using GIAN_ENROLL_INVITE_CODE),
// opens mapping.db, and constructs a ready-to-run Bridge.
func NewFromConfig(ctx context.Context, cfg Config, logger *log.Logger) (*Bridge, error) {
	if logger == nil {
		logger = log.Default()
	}
	if cfg.StateDir == "" {
		cfg.StateDir = DefaultStateDir()
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}

	identity, err := LoadDeviceIdentity(cfg.StateDir)
	if errors.Is(err, os.ErrNotExist) {
		if cfg.EnrollInviteCode == "" {
			return nil, fmt.Errorf("device not enrolled in %s; run with --enroll <invite-code> or set GIAN_ENROLL_INVITE_CODE", cfg.StateDir)
		}
		logger.Printf("[bridge] enrolling new bridge device into %s", cfg.StateDir)
		identity, err = Enroll(ctx, nil, cfg.GianIMURL, cfg.EnrollInviteCode, cfg.DeviceLabel, cfg.StateDir)
		if err != nil {
			return nil, fmt.Errorf("auto-enroll failed: %w", err)
		}
	} else if err != nil {
		return nil, fmt.Errorf("load device identity: %w", err)
	}

	remote, err := sdk.NewRemote(sdk.RemoteConfig{
		BaseURL:     cfg.GianIMURL,
		SignRequest: identity.SignRequest,
	})
	if err != nil {
		return nil, fmt.Errorf("init gian-im remote sdk: %w", err)
	}

	dir := NewHTTPDirectory(cfg.GianIMURL, identity.SignRequest, nil)
	companyID := identity.CompanyID
	owner := MemberProfile{
		ID:          identity.MemberID,
		Kind:        c.Human,
		Handle:      identity.Handle,
		DisplayName: identity.DisplayName,
	}
	if liveCompany, me, err := dir.Me(ctx); err == nil {
		if liveCompany != "" {
			companyID = liveCompany
		}
		if me.ID != "" {
			owner = me
		}
		if companyID != identity.CompanyID || me.DisplayName != identity.DisplayName {
			identity.CompanyID = companyID
			identity.DisplayName = owner.DisplayName
			identity.Handle = owner.Handle
			_ = SaveDeviceIdentity(cfg.StateDir, identity)
		}
	} else {
		logger.Printf("[bridge] warning: GET /v1/me failed, using cached identity: %v", err)
	}

	storePath := filepath.Join(cfg.StateDir, "mapping.db")
	st, err := OpenStore(storePath)
	if err != nil {
		return nil, fmt.Errorf("open mapping store: %w", err)
	}

	slackClient := NewSlackClient(cfg.SlackAPIBaseURL, cfg.SlackBotToken, cfg.SlackAppToken, cfg.SlackUserToken, nil)

	b, err := New(cfg, Dependencies{
		GianClient:  remote,
		Directory:   dir,
		Store:       st,
		Slack:       slackClient,
		CompanyID:   companyID,
		OwnerMember: owner,
		Logger:      logger,
	})
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	return b, nil
}

// Close stops active thinking timers and closes the bridge's mapping database.
func (b *Bridge) Close() error {
	b.stopAllThinkingTimers()
	if b.store != nil {
		return b.store.Close()
	}
	return nil
}

func (b *Bridge) channelLock(slackChannelID string) *sync.Mutex {
	b.chanLocksMu.Lock()
	defer b.chanLocksMu.Unlock()
	mu, ok := b.chanLocks[slackChannelID]
	if !ok {
		mu = &sync.Mutex{}
		b.chanLocks[slackChannelID] = mu
	}
	return mu
}

func (b *Bridge) ownerActor() c.Actor {
	kind := b.owner.Kind
	if kind == "" {
		kind = c.Human
	}
	return c.Actor{Kind: kind, ID: b.owner.ID}
}

// RefreshMembers reloads the active member directory cache from Gian-IM.
func (b *Bridge) RefreshMembers(ctx context.Context) error {
	if b.dir == nil {
		return nil
	}
	list, err := b.dir.ListMembers(ctx)
	if err != nil {
		return err
	}
	b.membersMu.Lock()
	defer b.membersMu.Unlock()
	for _, m := range list {
		if m.ID != "" {
			b.members[m.ID] = m
		}
	}
	if b.owner.ID != "" {
		if refreshed, ok := b.members[b.owner.ID]; ok {
			b.owner = refreshed
		} else {
			b.members[b.owner.ID] = b.owner
		}
	}
	return nil
}

// SetMembers seeds the member cache directly (primarily for unit tests without a V1 directory).
func (b *Bridge) SetMembers(list []MemberProfile) {
	b.membersMu.Lock()
	defer b.membersMu.Unlock()
	for _, m := range list {
		if m.ID != "" {
			b.members[m.ID] = m
		}
	}
}

func (b *Bridge) allMembers() []MemberProfile {
	b.membersMu.RLock()
	defer b.membersMu.RUnlock()
	out := make([]MemberProfile, 0, len(b.members))
	for _, m := range b.members {
		out = append(out, m)
	}
	return out
}

func (b *Bridge) resolveMember(ctx context.Context, memberID string) (MemberProfile, bool) {
	b.membersMu.RLock()
	m, ok := b.members[memberID]
	b.membersMu.RUnlock()
	if ok {
		return m, true
	}
	if b.dir != nil {
		if err := b.RefreshMembers(ctx); err == nil {
			b.membersMu.RLock()
			m, ok = b.members[memberID]
			b.membersMu.RUnlock()
			if ok {
				return m, true
			}
		}
	}
	return MemberProfile{}, false
}

func (b *Bridge) rebuildBotAppIndexesLocked() {
	b.botAppsByGianID = make(map[string]*botAppRuntime, len(b.botAppsList))
	b.botAppsByUserID = make(map[string]*botAppRuntime, len(b.botAppsList))
	b.botAppsByBotID = make(map[string]*botAppRuntime, len(b.botAppsList))
	b.botAppsByDMChan = make(map[string]*botAppRuntime, len(b.botAppsList))
	for _, ba := range b.botAppsList {
		if ba.cfg.GianMemberID != "" {
			b.botAppsByGianID[ba.cfg.GianMemberID] = ba
		}
		if ba.cfg.SlackBotUserID != "" {
			b.botAppsByUserID[ba.cfg.SlackBotUserID] = ba
		}
		if ba.cfg.SlackBotID != "" {
			b.botAppsByBotID[ba.cfg.SlackBotID] = ba
		}
		if ba.cfg.SlackDMChannelID != "" {
			b.botAppsByDMChan[ba.cfg.SlackDMChannelID] = ba
		}
	}
}

// InitBotApps resolves missing bot user IDs / bot IDs via auth.test and native DM channel IDs
// via conversations.open for all configured per-bot native Slack Apps (plus primary auth.test).
func (b *Bridge) InitBotApps(ctx context.Context) error {
	if auth, err := b.slack.AuthTest(ctx); err == nil {
		b.botAppsMu.Lock()
		b.primaryBotUserID = strings.TrimSpace(auth.UserID)
		b.primaryBotID = strings.TrimSpace(auth.BotID)
		b.botAppsMu.Unlock()
	}

	b.botAppsMu.RLock()
	apps := append([]*botAppRuntime(nil), b.botAppsList...)
	b.botAppsMu.RUnlock()

	for _, ba := range apps {
		needAuth := ba.cfg.SlackBotUserID == "" || ba.cfg.SlackBotID == ""
		var authUserID, authBotID string
		if needAuth {
			if auth, err := ba.client.AuthTest(ctx); err == nil {
				authUserID = strings.TrimSpace(auth.UserID)
				authBotID = strings.TrimSpace(auth.BotID)
			} else {
				b.logger.Printf("[bridge] warning: auth.test failed for bot app %s (%q): %v", ba.cfg.GianMemberID, ba.cfg.DisplayName, err)
			}
		}

		dmChannelID := ba.cfg.SlackDMChannelID
		if dmChannelID == "" && b.cfg.SlackOwnerUserID != "" {
			if opened, err := ba.client.OpenDMConversation(ctx, b.cfg.SlackOwnerUserID); err == nil {
				dmChannelID = opened
			} else {
				b.logger.Printf("[bridge] warning: conversations.open failed for bot app %s (%q): %v", ba.cfg.GianMemberID, ba.cfg.DisplayName, err)
			}
		}

		b.botAppsMu.Lock()
		if ba.cfg.SlackBotUserID == "" && authUserID != "" {
			ba.cfg.SlackBotUserID = authUserID
		}
		if ba.cfg.SlackBotID == "" && authBotID != "" {
			ba.cfg.SlackBotID = authBotID
		}
		if ba.cfg.SlackDMChannelID == "" && dmChannelID != "" {
			ba.cfg.SlackDMChannelID = dmChannelID
		}
		b.rebuildBotAppIndexesLocked()
		b.botAppsMu.Unlock()

		b.logger.Printf("[bridge] native bot app ready gian_member_id=%s display_name=%q slack_bot_user_id=%s slack_bot_id=%s dm_channel=%s",
			ba.cfg.GianMemberID, ba.cfg.DisplayName, ba.cfg.SlackBotUserID, ba.cfg.SlackBotID, ba.cfg.SlackDMChannelID)
	}
	return nil
}

func (b *Bridge) botAppByGianID(memberID string) *botAppRuntime {
	if memberID == "" {
		return nil
	}
	b.botAppsMu.RLock()
	defer b.botAppsMu.RUnlock()
	return b.botAppsByGianID[memberID]
}

func (b *Bridge) botAppByDMChannel(slackChannelID string) *botAppRuntime {
	if slackChannelID == "" {
		return nil
	}
	b.botAppsMu.RLock()
	defer b.botAppsMu.RUnlock()
	return b.botAppsByDMChan[slackChannelID]
}

func (b *Bridge) botAppConfigs() []BotAppConfig {
	b.botAppsMu.RLock()
	defer b.botAppsMu.RUnlock()
	if len(b.botAppsList) == 0 {
		return nil
	}
	out := make([]BotAppConfig, 0, len(b.botAppsList))
	for _, ba := range b.botAppsList {
		out = append(out, ba.cfg)
	}
	return out
}

func (b *Bridge) isOwnBotSender(userID, botID string) bool {
	if botID != "" {
		return true
	}
	if userID == "" {
		return false
	}
	b.botAppsMu.RLock()
	defer b.botAppsMu.RUnlock()
	if b.primaryBotUserID != "" && userID == b.primaryBotUserID {
		return true
	}
	if _, ok := b.botAppsByUserID[userID]; ok {
		return true
	}
	return false
}

func (b *Bridge) clientAndUseUserForTokenKind(tokenKind string) (*SlackClient, bool) {
	if tokenKind == TokenKindUser {
		return b.slack, true
	}
	if strings.HasPrefix(tokenKind, TokenKindBotAppPrefix) {
		memberID := strings.TrimPrefix(tokenKind, TokenKindBotAppPrefix)
		if ba := b.botAppByGianID(memberID); ba != nil {
			return ba.client, false
		}
	}
	return b.slack, false
}

func (b *Bridge) ensureBotInvited(ctx context.Context, slackChannelID, botUserID string) {
	if slackChannelID == "" || botUserID == "" {
		return
	}
	key := slackChannelID + ":" + botUserID
	b.invitedMu.Lock()
	already := b.invitedBots[key]
	b.invitedMu.Unlock()
	if already {
		return
	}
	if err := b.slack.InviteToConversation(ctx, slackChannelID, botUserID); err != nil {
		b.logger.Printf("[bridge] warning: invite bot %s to channel %s failed: %v", botUserID, slackChannelID, err)
		return
	}
	b.invitedMu.Lock()
	b.invitedBots[key] = true
	b.invitedMu.Unlock()
}

func (b *Bridge) claimSlackEvent(key string) bool {
	if key == "" {
		return true
	}
	now := time.Now()
	const ttl = 10 * time.Minute
	b.slackDedupMu.Lock()
	defer b.slackDedupMu.Unlock()
	if len(b.slackDedup) > 4096 {
		for k, ts := range b.slackDedup {
			if now.Sub(ts) > ttl {
				delete(b.slackDedup, k)
			}
		}
	}
	if ts, ok := b.slackDedup[key]; ok && now.Sub(ts) < ttl {
		return false
	}
	b.slackDedup[key] = now
	return true
}

func (b *Bridge) releaseSlackEvent(key string) {
	if key == "" {
		return
	}
	b.slackDedupMu.Lock()
	delete(b.slackDedup, key)
	b.slackDedupMu.Unlock()
}

// EnsureChannels persists explicit SLACK_CHANNEL_MAP entries, maps native per-bot Slack DMs
// (overriding any previous #dm-xxx mapping), and when AutoChannels is enabled finds or creates
// private Slack channels for unmapped Gian-IM conversations.
func (b *Bridge) EnsureChannels(ctx context.Context) error {
	for gianID, slackID := range b.cfg.ChannelMap {
		if err := b.store.SetChannelMap(gianID, slackID); err != nil {
			return fmt.Errorf("persist channel map %s=%s: %w", gianID, slackID, err)
		}
	}

	b.botAppsMu.RLock()
	hasBotApps := len(b.botAppsList) > 0
	b.botAppsMu.RUnlock()

	if !b.cfg.AutoChannels && !hasBotApps {
		return nil
	}

	convs, err := b.gian.ListConversations(ctx, b.companyID)
	if err != nil {
		return fmt.Errorf("list gian conversations: %w", err)
	}

	var byName map[string]SlackChannel
	if b.cfg.AutoChannels {
		slackChans, err := b.slack.ListConversations(ctx)
		if err != nil {
			return fmt.Errorf("list slack channels: %w", err)
		}
		byName = make(map[string]SlackChannel, len(slackChans))
		for _, ch := range slackChans {
			byName[strings.ToLower(ch.Name)] = ch
		}
	}

	for _, conv := range convs {
		if conv.Archived {
			continue
		}

		// Native 1:1 DM mapping overrides any previous #dm-xxx mapping when the peer bot has
		// a configured native Slack App with a resolved DM channel ID (D...).
		if conv.Kind == c.DM && hasBotApps {
			if peerID := b.dmPeerMemberID(ctx, conv.ID); peerID != "" {
				if ba := b.botAppByGianID(peerID); ba != nil && ba.cfg.SlackDMChannelID != "" {
					prevSlackID, mapped, err := b.store.SlackChannelForGian(conv.ID)
					if err != nil {
						return err
					}
					if !mapped || prevSlackID != ba.cfg.SlackDMChannelID {
						if err := b.store.SetChannelMap(conv.ID, ba.cfg.SlackDMChannelID); err != nil {
							return fmt.Errorf("persist native DM map %s=%s: %w", conv.ID, ba.cfg.SlackDMChannelID, err)
						}
						b.logger.Printf("[bridge] mapped gian DM %s (peer=%s) -> native slack DM %s (previous=%q)",
							conv.ID, peerID, ba.cfg.SlackDMChannelID, prevSlackID)
					}
					continue
				}
			}
		}

		if !b.cfg.AutoChannels {
			continue
		}
		if _, mapped, err := b.store.SlackChannelForGian(conv.ID); err != nil {
			return err
		} else if mapped {
			continue
		}

		slug := b.slugForConversation(ctx, conv)
		if slug == "" {
			continue
		}
		ch, exists := byName[slug]
		if !exists {
			created, err := b.slack.CreateConversation(ctx, slug, true)
			if err != nil {
				return fmt.Errorf("create slack channel %q for %s: %w", slug, conv.ID, err)
			}
			ch = created
			byName[slug] = ch
			b.logger.Printf("[bridge] created private slack channel #%s (%s) for gian conversation %s", ch.Name, ch.ID, conv.ID)
		} else {
			b.logger.Printf("[bridge] reusing slack channel #%s (%s) for gian conversation %s", ch.Name, ch.ID, conv.ID)
		}
		if b.cfg.SlackOwnerUserID != "" {
			if err := b.slack.InviteToConversation(ctx, ch.ID, b.cfg.SlackOwnerUserID); err != nil {
				b.logger.Printf("[bridge] warning: invite owner to #%s (%s) failed: %v", ch.Name, ch.ID, err)
			}
		}
		if err := b.store.SetChannelMap(conv.ID, ch.ID); err != nil {
			return err
		}
	}
	return nil
}

func (b *Bridge) dmPeerMemberID(ctx context.Context, convID string) string {
	members, err := b.gian.ListMembers(ctx, convID)
	if err != nil {
		return ""
	}
	for _, m := range members {
		if m.Actor.ID == "" || m.Actor.ID == b.owner.ID {
			continue
		}
		return m.Actor.ID
	}
	return ""
}

func (b *Bridge) slugForConversation(ctx context.Context, conv c.Conversation) string {
	if conv.Kind == c.DM {
		peerLabel := ""
		if members, err := b.gian.ListMembers(ctx, conv.ID); err == nil {
			for _, m := range members {
				if m.Actor.ID == b.owner.ID {
					continue
				}
				if prof, ok := b.resolveMember(ctx, m.Actor.ID); ok {
					if prof.Handle != "" {
						peerLabel = prof.Handle
					} else if prof.DisplayName != "" {
						peerLabel = prof.DisplayName
					}
				}
				if peerLabel == "" {
					peerLabel = m.Actor.ID
				}
				break
			}
		}
		if peerLabel == "" {
			peerLabel = conv.ID
		}
		return sanitizeSlackChannelName("dm-" + peerLabel)
	}
	name := strings.TrimSpace(conv.Name)
	if name == "" {
		name = conv.ID
	}
	return sanitizeSlackChannelName(name)
}

func sanitizeSlackChannelName(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	var sb strings.Builder
	lastDash := false
	for _, r := range raw {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_':
			sb.WriteRune(r)
			lastDash = false
		case r == '-' || r == '.' || r == ' ' || r == '/':
			if sb.Len() > 0 && !lastDash {
				sb.WriteByte('-')
				lastDash = true
			}
		}
		if sb.Len() >= 80 {
			break
		}
	}
	out := strings.Trim(sb.String(), "-")
	if len(out) > 80 {
		out = strings.TrimRight(out[:80], "-")
	}
	return out
}

// ListOverview fetches Gian-IM conversations, Slack channels, and current mappings for CLI inspection.
func (b *Bridge) ListOverview(ctx context.Context) (ConversationOverview, error) {
	_ = b.RefreshMembers(ctx)
	convs, err := b.gian.ListConversations(ctx, b.companyID)
	if err != nil {
		return ConversationOverview{}, fmt.Errorf("list gian conversations: %w", err)
	}
	slackChans, err := b.slack.ListConversations(ctx)
	if err != nil {
		return ConversationOverview{}, fmt.Errorf("list slack channels: %w", err)
	}
	mappings, err := b.store.ListChannelMaps()
	if err != nil {
		return ConversationOverview{}, err
	}
	mappedByGian := make(map[string]string, len(mappings))
	for _, m := range mappings {
		mappedByGian[m.GianConvID] = m.SlackChannelID
	}
	for gianID, slackID := range b.cfg.ChannelMap {
		if _, ok := mappedByGian[gianID]; !ok {
			mappedByGian[gianID] = slackID
		}
	}

	infos := make([]GianConversationInfo, 0, len(convs))
	for _, conv := range convs {
		label := conv.Name
		if conv.Kind == c.DM {
			label = b.slugForConversation(ctx, conv)
		}
		infos = append(infos, GianConversationInfo{
			Conversation:   conv,
			DisplayLabel:   label,
			SlackChannelID: mappedByGian[conv.ID],
		})
	}
	return ConversationOverview{
		GianConversations: infos,
		SlackChannels:     slackChans,
		Mappings:          mappings,
	}, nil
}

// Backfill mirrors the latest limit main-timeline messages (and their thread replies) in
// chronological order for every mapped conversation, skipping messages already in message_map.
func (b *Bridge) Backfill(ctx context.Context, limit int) error {
	if limit <= 0 {
		return nil
	}
	mappings, err := b.store.ListChannelMaps()
	if err != nil {
		return err
	}
	for _, cm := range mappings {
		mainMsgs, err := b.gian.ListMessages(ctx, cm.GianConvID, "")
		if err != nil {
			return fmt.Errorf("backfill list messages for %s: %w", cm.GianConvID, err)
		}
		live := make([]c.Message, 0, len(mainMsgs))
		for _, m := range mainMsgs {
			if m.DeletedAt != nil {
				continue
			}
			live = append(live, m)
		}
		sortMessagesChronological(live)
		if len(live) > limit {
			live = live[len(live)-limit:]
		}
		for _, root := range live {
			if err := b.mirrorGianMessage(ctx, root, false); err != nil {
				return fmt.Errorf("backfill message %s: %w", root.ID, err)
			}
			replies, err := b.gian.ListMessages(ctx, cm.GianConvID, root.ID)
			if err != nil {
				return fmt.Errorf("backfill thread %s: %w", root.ID, err)
			}
			liveReplies := make([]c.Message, 0, len(replies))
			for _, r := range replies {
				if r.DeletedAt != nil || r.ID == root.ID {
					continue
				}
				liveReplies = append(liveReplies, r)
			}
			sortMessagesChronological(liveReplies)
			for _, reply := range liveReplies {
				if err := b.mirrorGianMessage(ctx, reply, false); err != nil {
					return fmt.Errorf("backfill reply %s: %w", reply.ID, err)
				}
			}
		}
	}
	return nil
}

func sortMessagesChronological(msgs []c.Message) {
	sort.SliceStable(msgs, func(i, j int) bool {
		if msgs[i].Seq != msgs[j].Seq {
			return msgs[i].Seq < msgs[j].Seq
		}
		return msgs[i].CreatedAt.Before(msgs[j].CreatedAt)
	})
}

// Run starts channel setup, optional backfill, and all real-time sync loops until ctx is cancelled.
func (b *Bridge) Run(ctx context.Context) error {
	b.logger.Printf("[bridge] starting (%s)", b.cfg.RedactedSummary())
	if err := b.RefreshMembers(ctx); err != nil {
		b.logger.Printf("[bridge] warning: initial member directory refresh failed: %v", err)
	}
	if err := b.InitBotApps(ctx); err != nil {
		return err
	}
	if err := b.EnsureChannels(ctx); err != nil {
		return err
	}
	if b.cfg.Backfill > 0 {
		b.logger.Printf("[bridge] running backfill (latest %d messages per mapped conversation)", b.cfg.Backfill)
		if err := b.Backfill(ctx, b.cfg.Backfill); err != nil {
			return fmt.Errorf("backfill failed: %w", err)
		}
	}

	// Initialize last_event_seq on first run so we catch up cleanly across future restarts
	// without unexpectedly replaying ancient history beyond --backfill.
	lastSeq, err := b.store.GetLastEventSeq()
	if err != nil {
		return err
	}
	if lastSeq == 0 {
		if latest, err := b.gian.LatestSeq(ctx, b.companyID); err == nil && latest > 0 {
			if err := b.store.SetLastEventSeq(latest); err != nil {
				return err
			}
		}
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	b.botAppsMu.RLock()
	botApps := append([]*botAppRuntime(nil), b.botAppsList...)
	b.botAppsMu.RUnlock()

	var wg sync.WaitGroup
	errCh := make(chan error, 2+len(botApps))

	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := b.runGianLoop(runCtx); err != nil && !errors.Is(err, context.Canceled) {
			errCh <- fmt.Errorf("gian loop: %w", err)
			cancel()
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		runner := NewNamedSocketModeRunner("slack-ws", b.slack, b.logger, b.handleSlackEvent)
		if err := runner.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
			errCh <- fmt.Errorf("slack socket mode loop: %w", err)
			cancel()
		}
	}()

	for _, ba := range botApps {
		ba := ba
		label := ba.cfg.DisplayName
		if label == "" {
			label = ba.cfg.GianMemberID
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			runner := NewNamedSocketModeRunner("slack-ws:"+label, ba.client, b.logger, b.handleSlackEvent)
			if err := runner.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
				errCh <- fmt.Errorf("bot app socket mode loop (%s): %w", label, err)
				cancel()
			}
		}()
	}

	wg.Wait()
	select {
	case err := <-errCh:
		return err
	default:
		return ctx.Err()
	}
}

func (b *Bridge) runGianLoop(ctx context.Context) error {
	backoff := time.Second
	const maxBackoff = 30 * time.Second

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := b.runGianSession(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		b.logger.Printf("[gian-ws] disconnected: %v (reconnecting in %s)", err, backoff)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func (b *Bridge) runGianSession(ctx context.Context) error {
	subCtx, cancelSub := context.WithCancel(ctx)
	defer cancelSub()

	// Subscribe first so no events are missed between catch-up and live streaming.
	rawCh, err := b.gian.Subscribe(subCtx)
	if err != nil {
		return err
	}
	b.logger.Printf("[gian-ws] subscribed to /v2/ws")

	// Buffer incoming WS events in a small relay so channel locks never stall WS reads.
	bufferedCh := make(chan c.Event, 256)
	go func() {
		defer close(bufferedCh)
		for ev := range rawCh {
			select {
			case <-subCtx.Done():
				return
			case bufferedCh <- ev:
			}
		}
	}()

	// Catch up any events missed since last_event_seq.
	lastSeq, err := b.store.GetLastEventSeq()
	if err != nil {
		return err
	}
	if lastSeq > 0 {
		const page = 100
		for {
			batch, err := b.gian.ListEvents(subCtx, b.companyID, lastSeq, page)
			if err != nil {
				return fmt.Errorf("catch-up ListEvents(after=%d): %w", lastSeq, err)
			}
			for _, ev := range batch {
				if ev.Seq <= lastSeq {
					continue
				}
				if err := b.handleGianEvent(subCtx, ev); err != nil {
					b.logger.Printf("[gian-ws] error handling catch-up event seq=%d type=%s: %v", ev.Seq, ev.Type, err)
				}
				lastSeq = ev.Seq
				_ = b.store.SetLastEventSeq(lastSeq)
			}
			if len(batch) < page {
				break
			}
		}
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev, ok := <-bufferedCh:
			if !ok {
				return errors.New("gian websocket stream closed")
			}
			if ev.Seq > 0 && ev.Seq <= lastSeq {
				continue
			}
			if err := b.handleGianEvent(ctx, ev); err != nil {
				b.logger.Printf("[gian-ws] error handling event seq=%d type=%s: %v", ev.Seq, ev.Type, err)
			}
			if ev.Seq > lastSeq {
				lastSeq = ev.Seq
				_ = b.store.SetLastEventSeq(lastSeq)
			}
		}
	}
}

// HandleGianEvent processes a single Gian-IM V2 event (exported for direct unit testing).
func (b *Bridge) HandleGianEvent(ctx context.Context, ev c.Event) error {
	return b.handleGianEvent(ctx, ev)
}

func (b *Bridge) handleGianEvent(ctx context.Context, ev c.Event) error {
	switch ev.Type {
	case c.MessageCreated:
		var msg c.Message
		if err := json.Unmarshal(ev.Payload, &msg); err != nil {
			return err
		}
		return b.mirrorGianMessage(ctx, msg, true)
	case c.MessageUpdated:
		var msg c.Message
		if err := json.Unmarshal(ev.Payload, &msg); err != nil {
			return err
		}
		return b.handleGianMessageUpdated(ctx, msg)
	case c.MessageDeleted:
		var msg c.Message
		if err := json.Unmarshal(ev.Payload, &msg); err != nil {
			return err
		}
		return b.handleGianMessageDeleted(ctx, msg)
	case c.ReactionUpdated:
		var msg c.Message
		if err := json.Unmarshal(ev.Payload, &msg); err != nil {
			return err
		}
		return b.handleGianReactionUpdated(ctx, msg)
	case c.MemberUpdated:
		_ = b.RefreshMembers(ctx)
		return nil
	case c.WorkingUpdated:
		return b.handleGianWorkingUpdated(ctx, ev)
	case c.ConversationCreated:
		if b.cfg.AutoChannels || len(b.botAppConfigs()) > 0 {
			_ = b.EnsureChannels(ctx)
		}
		return nil
	default:
		return nil
	}
}

func (b *Bridge) mirrorGianMessage(ctx context.Context, msg c.Message, live bool) error {
	if msg.ID == "" || msg.DeletedAt != nil {
		return nil
	}
	slackChannelID, mapped, err := b.store.SlackChannelForGian(msg.ConversationID)
	if err != nil || !mapped {
		return err
	}

	// If this is a thread reply and the root message has not been mirrored to the current
	// Slack channel yet, mirror the root first.
	if msg.RootID != "" {
		if _, rootMapped, err := b.store.GetMessageByGianIDInChannel(msg.RootID, slackChannelID); err != nil {
			return err
		} else if !rootMapped {
			if rootMsg, err := b.gian.GetMessage(ctx, msg.ConversationID, msg.RootID); err == nil && rootMsg.DeletedAt == nil {
				if err := b.mirrorGianMessage(ctx, rootMsg, false); err != nil {
					b.logger.Printf("[bridge] warning: failed to lazily mirror root message %s: %v", msg.RootID, err)
				}
			}
		}
	}

	mu := b.channelLock(slackChannelID)
	mu.Lock()
	defer mu.Unlock()

	// 100% loop prevention: skip if already mapped in the current Slack channel.
	if _, exists, err := b.store.GetMessageByGianIDInChannel(msg.ID, slackChannelID); err != nil || exists {
		return err
	}

	threadTS := ""
	replyBroadcast := false
	if msg.RootID != "" {
		if rootMap, ok, err := b.store.GetMessageByGianIDInChannel(msg.RootID, slackChannelID); err == nil && ok {
			threadTS = rootMap.SlackTS
			replyBroadcast = msg.AlsoSend
		}
	}

	slackTS, tokenKind, uploadClient, err := b.postGianMessageToSlack(ctx, slackChannelID, threadTS, replyBroadcast, msg)
	if err != nil {
		return fmt.Errorf("slack chat.postMessage for %s: %w", msg.ID, err)
	}

	mapping := MessageMapping{
		GianMsgID:      msg.ID,
		GianConvID:     msg.ConversationID,
		GianRootID:     msg.RootID,
		SlackChannelID: slackChannelID,
		SlackTS:        slackTS,
		SlackThreadTS:  threadTS,
		Origin:         OriginGian,
		SlackTokenKind: tokenKind,
		LastBody:       msg.Body,
	}
	if err := b.store.PutMessageMap(mapping); err != nil {
		return fmt.Errorf("persist message_map for %s: %w", msg.ID, err)
	}

	// Mirror attachments via Slack's v2 external upload API.
	for _, att := range msg.Attachments {
		ref, rc, err := b.gian.DownloadAttachment(ctx, msg.ConversationID, att.ID)
		if err != nil {
			b.logger.Printf("[bridge] warning: download gian attachment %s failed: %v", att.ID, err)
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(rc, maxAttachmentDownloadBytes))
		_ = rc.Close()
		if readErr != nil {
			b.logger.Printf("[bridge] warning: read gian attachment %s failed: %v", att.ID, readErr)
			continue
		}
		name := strings.TrimSpace(att.Name)
		if name == "" {
			name = strings.TrimSpace(ref.Name)
		}
		if name == "" {
			name = att.ID
		}
		if _, err := uploadClient.UploadFile(ctx, slackChannelID, threadTS, name, data); err != nil {
			b.logger.Printf("[bridge] warning: upload attachment %s to slack failed: %v", name, err)
		}
	}

	if len(msg.Reactions) > 0 {
		if err := b.syncGianReactionsLocked(ctx, mapping, msg.Reactions); err != nil {
			b.logger.Printf("[bridge] warning: sync initial reactions for %s failed: %v", msg.ID, err)
		}
	}

	if live {
		isOwner := msg.Sender.Kind == c.Human && b.owner.ID != "" && msg.Sender.ID == b.owner.ID
		if isOwner {
			b.onOwnerMessageMirrored(ctx, msg.ConversationID, msg.ID, msg.RootID, slackChannelID, slackTS, threadTS, msg.Mentions)
		} else if msg.Sender.Kind == c.Bot || (msg.Sender.ID != "" && msg.Sender.ID != b.owner.ID) {
			b.stopThinking(ctx, msg.ConversationID, msg.RootID, msg.Sender.ID)
		}
	}
	return nil
}

func (b *Bridge) prepareOutboundSlackText(msg c.Message) string {
	text := msg.Body
	if strings.TrimSpace(text) == "" && len(msg.Attachments) > 0 {
		names := make([]string, 0, len(msg.Attachments))
		for _, a := range msg.Attachments {
			if strings.TrimSpace(a.Name) != "" {
				names = append(names, a.Name)
			} else {
				names = append(names, a.ID)
			}
		}
		text = "Shared attachment: " + strings.Join(names, ", ")
	}
	return RewriteGianMentionsForSlack(text, b.allMembers(), b.botAppConfigs())
}

func formatOwnerDMFallbackText(text string) string {
	if strings.Contains(text, "\n") {
		return "> *You (via Gian Desktop):*\n" + text
	}
	return "> *You (via Gian Desktop):* " + text
}

func isSlackUserTokenFallbackError(err error) bool {
	var apiErr *SlackAPIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.Code {
	case "missing_scope", "channel_not_found", "not_in_channel", "not_allowed_token_type", "account_inactive", "invalid_auth":
		return true
	}
	return false
}

func (b *Bridge) postGianMessageToSlack(ctx context.Context, slackChannelID, threadTS string, replyBroadcast bool, msg c.Message) (string, string, *SlackClient, error) {
	outText := b.prepareOutboundSlackText(msg)
	isOwner := msg.Sender.Kind == c.Human && b.owner.ID != "" && msg.Sender.ID == b.owner.ID

	// Case 1: Native per-bot Slack DM (D...).
	if dmBotApp := b.botAppByDMChannel(slackChannelID); dmBotApp != nil {
		botTokenKind := TokenKindBotAppPrefix + dmBotApp.cfg.GianMemberID
		if msg.Sender.ID == dmBotApp.cfg.GianMemberID {
			ts, _, err := dmBotApp.client.PostMessage(ctx, PostMessageRequest{
				Channel:        slackChannelID,
				Text:           outText,
				ThreadTS:       threadTS,
				ReplyBroadcast: replyBroadcast,
			})
			return ts, botTokenKind, dmBotApp.client, err
		}
		if isOwner {
			if b.slack.HasUserToken() {
				ts, tokKind, err := b.slack.PostMessage(ctx, PostMessageRequest{
					Channel:        slackChannelID,
					Text:           outText,
					ThreadTS:       threadTS,
					ReplyBroadcast: replyBroadcast,
					UseUserToken:   true,
				})
				if err == nil {
					return ts, tokKind, dmBotApp.client, nil
				}
				if !isSlackUserTokenFallbackError(err) {
					return "", tokKind, dmBotApp.client, err
				}
				b.logger.Printf("[bridge] owner user-token post to native DM %s failed (%v); falling back to bot app %s",
					slackChannelID, err, dmBotApp.cfg.GianMemberID)
			}
			ts, _, err := dmBotApp.client.PostMessage(ctx, PostMessageRequest{
				Channel:        slackChannelID,
				Text:           formatOwnerDMFallbackText(outText),
				ThreadTS:       threadTS,
				ReplyBroadcast: replyBroadcast,
			})
			return ts, botTokenKind, dmBotApp.client, err
		}
		// Any other sender in a native DM posts via the DM's bot client.
		req := b.buildSlackPostRequest(ctx, slackChannelID, threadTS, replyBroadcast, msg, outText)
		req.UseUserToken = false
		ts, _, err := dmBotApp.client.PostMessage(ctx, req)
		return ts, botTokenKind, dmBotApp.client, err
	}

	// Case 2: Shared Slack channel with a configured per-bot native Slack App sender.
	if senderBotApp := b.botAppByGianID(msg.Sender.ID); senderBotApp != nil {
		botTokenKind := TokenKindBotAppPrefix + senderBotApp.cfg.GianMemberID
		if senderBotApp.cfg.SlackBotUserID != "" {
			b.ensureBotInvited(ctx, slackChannelID, senderBotApp.cfg.SlackBotUserID)
		}
		postReq := PostMessageRequest{
			Channel:        slackChannelID,
			Text:           outText,
			ThreadTS:       threadTS,
			ReplyBroadcast: replyBroadcast,
		}
		ts, _, err := senderBotApp.client.PostMessage(ctx, postReq)
		if err != nil && senderBotApp.cfg.SlackBotUserID != "" {
			var apiErr *SlackAPIError
			if errors.As(err, &apiErr) && apiErr.Code == "not_in_channel" {
				if invErr := b.slack.InviteToConversation(ctx, slackChannelID, senderBotApp.cfg.SlackBotUserID); invErr == nil {
					ts, _, err = senderBotApp.client.PostMessage(ctx, postReq)
				}
			}
		}
		return ts, botTokenKind, senderBotApp.client, err
	}

	// Case 3: Single-app fallback via primary Gian Bridge client (with chat:write.customize or user token).
	postReq := b.buildSlackPostRequest(ctx, slackChannelID, threadTS, replyBroadcast, msg, outText)
	ts, tokenKind, err := b.slack.PostMessage(ctx, postReq)
	return ts, tokenKind, b.slack, err
}

func (b *Bridge) buildSlackPostRequest(ctx context.Context, slackChannelID, threadTS string, replyBroadcast bool, msg c.Message, text string) PostMessageRequest {
	req := PostMessageRequest{
		Channel:        slackChannelID,
		Text:           text,
		ThreadTS:       threadTS,
		ReplyBroadcast: replyBroadcast,
	}

	prof, hasProf := b.resolveMember(ctx, msg.Sender.ID)
	displayName := strings.TrimSpace(prof.DisplayName)
	if displayName == "" {
		displayName = strings.TrimSpace(prof.Handle)
	}
	if displayName == "" {
		displayName = msg.Sender.ID
	}

	isOwner := msg.Sender.Kind == c.Human && b.owner.ID != "" && msg.Sender.ID == b.owner.ID
	if isOwner && b.slack.HasUserToken() {
		req.UseUserToken = true
		return req
	}

	req.Username = displayName
	if hasProf && isPublicHTTPSURL(prof.AvatarURL) {
		req.IconURL = prof.AvatarURL
	} else if msg.Sender.Kind == c.Human {
		req.IconEmoji = ":bust_in_silhouette:"
	} else {
		req.IconEmoji = DeterministicBotEmoji(msg.Sender.ID)
	}
	return req
}

func isPublicHTTPSURL(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		return false
	}
	return true
}

func (b *Bridge) handleGianMessageUpdated(ctx context.Context, msg c.Message) error {
	slackChannelID, mapped, err := b.store.SlackChannelForGian(msg.ConversationID)
	if err != nil || !mapped {
		return err
	}
	mu := b.channelLock(slackChannelID)
	mu.Lock()
	defer mu.Unlock()

	mapping, ok, err := b.store.GetMessageByGianIDInChannel(msg.ID, slackChannelID)
	if err != nil || !ok || mapping.Deleted {
		return err
	}
	if mapping.LastBody == msg.Body {
		return nil
	}
	outText := RewriteGianMentionsForSlack(msg.Body, b.allMembers(), b.botAppConfigs())
	isOwner := msg.Sender.Kind == c.Human && b.owner.ID != "" && msg.Sender.ID == b.owner.ID
	if b.botAppByDMChannel(mapping.SlackChannelID) != nil && isOwner && mapping.SlackTokenKind != TokenKindUser {
		outText = formatOwnerDMFallbackText(outText)
	}
	client, useUser := b.clientAndUseUserForTokenKind(mapping.SlackTokenKind)
	if err := client.UpdateMessage(ctx, UpdateMessageRequest{
		Channel:      mapping.SlackChannelID,
		TS:           mapping.SlackTS,
		Text:         outText,
		UseUserToken: useUser,
	}); err != nil {
		return err
	}
	return b.store.UpdateMessageBody(msg.ID, msg.Body)
}

func (b *Bridge) handleGianMessageDeleted(ctx context.Context, msg c.Message) error {
	slackChannelID, mapped, err := b.store.SlackChannelForGian(msg.ConversationID)
	if err != nil || !mapped {
		return err
	}
	mu := b.channelLock(slackChannelID)
	mu.Lock()
	defer mu.Unlock()

	mapping, ok, err := b.store.GetMessageByGianIDInChannel(msg.ID, slackChannelID)
	if err != nil || !ok || mapping.Deleted {
		return err
	}
	client, useUser := b.clientAndUseUserForTokenKind(mapping.SlackTokenKind)
	if err := client.DeleteMessage(ctx, DeleteMessageRequest{
		Channel:      mapping.SlackChannelID,
		TS:           mapping.SlackTS,
		UseUserToken: useUser,
	}); err != nil {
		return err
	}
	return b.store.MarkMessageDeleted(msg.ID)
}

func (b *Bridge) handleGianReactionUpdated(ctx context.Context, msg c.Message) error {
	slackChannelID, mapped, err := b.store.SlackChannelForGian(msg.ConversationID)
	if err != nil || !mapped {
		return err
	}
	mu := b.channelLock(slackChannelID)
	mu.Lock()
	defer mu.Unlock()

	mapping, ok, err := b.store.GetMessageByGianIDInChannel(msg.ID, slackChannelID)
	if err != nil || !ok || mapping.Deleted {
		return err
	}
	return b.syncGianReactionsLocked(ctx, mapping, msg.Reactions)
}

func (b *Bridge) syncGianReactionsLocked(ctx context.Context, mapping MessageMapping, reactions []c.Reaction) error {
	desired := make(map[string]bool, len(reactions)) // emoji -> ownerReacted
	for _, r := range reactions {
		if r.Count <= 0 || strings.TrimSpace(r.Emoji) == "" {
			continue
		}
		ownerReacted := b.owner.ID != "" && slices.Contains(r.MemberIDs, b.owner.ID)
		desired[r.Emoji] = ownerReacted
	}
	synced, err := b.store.GetSyncedReactions(mapping.GianMsgID)
	if err != nil {
		return err
	}

	dmBotApp := b.botAppByDMChannel(mapping.SlackChannelID)

	for emoji, ownerReacted := range desired {
		if _, already := synced[emoji]; already {
			continue
		}
		sc := UnicodeToSlackShortcode(emoji)
		if sc == "" {
			continue
		}
		useUser := ownerReacted && b.slack.HasUserToken()
		var tokenKind string
		if dmBotApp != nil {
			botTokenKind := TokenKindBotAppPrefix + dmBotApp.cfg.GianMemberID
			if useUser {
				if err := b.slack.AddReaction(ctx, mapping.SlackChannelID, mapping.SlackTS, sc, true); err != nil {
					if !isSlackUserTokenFallbackError(err) {
						return err
					}
					if fbErr := dmBotApp.client.AddReaction(ctx, mapping.SlackChannelID, mapping.SlackTS, sc, false); fbErr != nil {
						return fbErr
					}
					tokenKind = botTokenKind
				} else {
					tokenKind = TokenKindUser
				}
			} else {
				if err := dmBotApp.client.AddReaction(ctx, mapping.SlackChannelID, mapping.SlackTS, sc, false); err != nil {
					return err
				}
				tokenKind = botTokenKind
			}
		} else {
			tokenKind = TokenKindBot
			if useUser {
				tokenKind = TokenKindUser
			}
			if err := b.slack.AddReaction(ctx, mapping.SlackChannelID, mapping.SlackTS, sc, useUser); err != nil {
				return err
			}
		}
		if err := b.store.SetSyncedReaction(mapping.GianMsgID, emoji, tokenKind); err != nil {
			return err
		}
	}

	for emoji, tokenKind := range synced {
		if _, stillPresent := desired[emoji]; stillPresent {
			continue
		}
		sc := UnicodeToSlackShortcode(emoji)
		if sc == "" {
			continue
		}
		client, useUser := b.clientAndUseUserForTokenKind(tokenKind)
		if err := client.RemoveReaction(ctx, mapping.SlackChannelID, mapping.SlackTS, sc, useUser); err != nil {
			return err
		}
		if err := b.store.DeleteSyncedReaction(mapping.GianMsgID, emoji); err != nil {
			return err
		}
	}
	return nil
}

// HandleSlackEvent processes a single Slack Events API event (exported for direct unit testing).
func (b *Bridge) HandleSlackEvent(ctx context.Context, ev SlackEvent) {
	b.handleSlackEvent(ctx, ev)
}

func (b *Bridge) handleSlackEvent(ctx context.Context, ev SlackEvent) {
	switch ev.Type {
	case "message":
		switch ev.Subtype {
		case "", "file_share", "thread_broadcast":
			if err := b.handleSlackMessageCreated(ctx, ev); err != nil {
				b.logger.Printf("[slack-ws] handle message error (chan=%s ts=%s): %v", ev.Channel, ev.TS, err)
			}
		case "message_changed":
			if err := b.handleSlackMessageChanged(ctx, ev); err != nil {
				b.logger.Printf("[slack-ws] handle message_changed error (chan=%s): %v", ev.Channel, err)
			}
		case "message_deleted":
			if err := b.handleSlackMessageDeleted(ctx, ev); err != nil {
				b.logger.Printf("[slack-ws] handle message_deleted error (chan=%s): %v", ev.Channel, err)
			}
		}
	case "reaction_added":
		if err := b.handleSlackReaction(ctx, ev, true); err != nil {
			b.logger.Printf("[slack-ws] handle reaction_added error: %v", err)
		}
	case "reaction_removed":
		if err := b.handleSlackReaction(ctx, ev, false); err != nil {
			b.logger.Printf("[slack-ws] handle reaction_removed error: %v", err)
		}
	}
}

func (b *Bridge) handleSlackMessageCreated(ctx context.Context, ev SlackEvent) error {
	if ev.ChannelType != "" && ev.ChannelType != "channel" && ev.ChannelType != "group" && ev.ChannelType != "im" {
		return nil
	}
	if b.isOwnBotSender(ev.User, ev.BotID) {
		return nil
	}
	if ev.User == "" || ev.User != b.cfg.SlackOwnerUserID {
		return nil
	}
	if ev.Channel == "" || ev.TS == "" {
		return nil
	}

	gianConvID, mapped, err := b.store.GianConvForSlack(ev.Channel)
	if err != nil || !mapped {
		return err
	}

	dedupKey := "msg:" + ev.Channel + ":" + ev.TS
	if !b.claimSlackEvent(dedupKey) {
		return nil
	}
	succeeded := false
	defer func() {
		if !succeeded {
			b.releaseSlackEvent(dedupKey)
		}
	}()

	mu := b.channelLock(ev.Channel)
	mu.Lock()
	defer mu.Unlock()

	// 100% loop prevention: ignore already-mapped Slack ts.
	if _, exists, err := b.store.GetMessageBySlackTS(ev.Channel, ev.TS); err != nil || exists {
		succeeded = err == nil
		return err
	}

	gianRootID := ""
	if ev.ThreadTS != "" && ev.ThreadTS != ev.TS {
		if parent, ok, err := b.store.GetMessageBySlackTS(ev.Channel, ev.ThreadTS); err == nil && ok {
			gianRootID = parent.GianMsgID
			if parent.GianRootID != "" {
				gianRootID = parent.GianRootID
			}
		}
	}
	alsoSend := ev.Subtype == "thread_broadcast" && gianRootID != ""

	dlClient := b.slack
	if dmBotApp := b.botAppByDMChannel(ev.Channel); dmBotApp != nil {
		dlClient = dmBotApp.client
	}

	var attachments []c.AttachmentRef
	for _, f := range ev.Files {
		dlURL := strings.TrimSpace(f.URLPrivateDownload)
		if dlURL == "" {
			dlURL = strings.TrimSpace(f.URLPrivate)
		}
		if dlURL == "" {
			continue
		}
		data, err := dlClient.DownloadFile(ctx, dlURL)
		if err != nil {
			b.logger.Printf("[slack-ws] warning: download slack file %s failed: %v", f.Name, err)
			continue
		}
		name := strings.TrimSpace(f.Name)
		if name == "" {
			name = f.ID
		}
		ref, err := b.gian.UploadAttachment(ctx, gianConvID, name, bytes.NewReader(data))
		if err != nil {
			b.logger.Printf("[slack-ws] warning: upload attachment %s to gian-im failed: %v", name, err)
			continue
		}
		attachments = append(attachments, ref)
	}

	if strings.TrimSpace(ev.Text) == "" && len(attachments) == 0 {
		succeeded = true
		return nil
	}

	body, mentions := ResolveSlackMentions(ev.Text, b.allMembers(), b.botAppConfigs())
	clientMsgID := buildSlackClientMsgID(ev.Channel, ev.TS)

	sent, err := b.gian.SendMessage(ctx, c.SendMessageCmd{
		ClientMsgID:    clientMsgID,
		Actor:          b.ownerActor(),
		ConversationID: gianConvID,
		Body:           body,
		RootID:         gianRootID,
		AlsoSend:       alsoSend,
		Mentions:       mentions,
		Attachments:    attachments,
	})
	if err != nil {
		return fmt.Errorf("gian SendMessage: %w", err)
	}

	if err := b.store.PutMessageMap(MessageMapping{
		GianMsgID:      sent.ID,
		GianConvID:     gianConvID,
		GianRootID:     gianRootID,
		SlackChannelID: ev.Channel,
		SlackTS:        ev.TS,
		SlackThreadTS:  ev.ThreadTS,
		Origin:         OriginSlack,
		SlackTokenKind: TokenKindUser,
		LastBody:       body,
	}); err != nil {
		return err
	}
	b.onOwnerMessageMirrored(ctx, gianConvID, sent.ID, gianRootID, ev.Channel, ev.TS, ev.ThreadTS, mentions)
	succeeded = true
	return nil
}

func (b *Bridge) handleSlackMessageChanged(ctx context.Context, ev SlackEvent) error {
	if ev.Message == nil {
		return nil
	}
	if b.isOwnBotSender(ev.Message.User, ev.Message.BotID) {
		return nil
	}
	if ev.Message.User != b.cfg.SlackOwnerUserID {
		return nil
	}
	if _, mapped, err := b.store.GianConvForSlack(ev.Channel); err != nil || !mapped {
		return err
	}

	dedupKey := "edit:" + ev.Channel + ":" + ev.Message.TS + ":" + ev.Message.Text
	if !b.claimSlackEvent(dedupKey) {
		return nil
	}
	succeeded := false
	defer func() {
		if !succeeded {
			b.releaseSlackEvent(dedupKey)
		}
	}()

	mu := b.channelLock(ev.Channel)
	mu.Lock()
	defer mu.Unlock()

	mapping, ok, err := b.store.GetMessageBySlackTS(ev.Channel, ev.Message.TS)
	if err != nil || !ok || mapping.Deleted {
		succeeded = err == nil
		return err
	}
	body, _ := ResolveSlackMentions(ev.Message.Text, b.allMembers(), b.botAppConfigs())
	if mapping.LastBody == body {
		succeeded = true
		return nil
	}

	if err := b.gian.EditMessage(ctx, c.EditMessageCmd{
		OpID:           newOpID("slk-edit"),
		Actor:          b.ownerActor(),
		ConversationID: mapping.GianConvID,
		MessageID:      mapping.GianMsgID,
		Body:           body,
	}); err != nil {
		return err
	}
	if err := b.store.UpdateMessageBody(mapping.GianMsgID, body); err != nil {
		return err
	}
	succeeded = true
	return nil
}

func (b *Bridge) handleSlackMessageDeleted(ctx context.Context, ev SlackEvent) error {
	deletedTS := ev.DeletedTS
	if deletedTS == "" && ev.PreviousMessage != nil {
		deletedTS = ev.PreviousMessage.TS
	}
	if deletedTS == "" {
		return nil
	}
	if ev.PreviousMessage != nil {
		if b.isOwnBotSender(ev.PreviousMessage.User, ev.PreviousMessage.BotID) {
			return nil
		}
		if ev.PreviousMessage.User != "" && ev.PreviousMessage.User != b.cfg.SlackOwnerUserID {
			return nil
		}
	}
	if _, mapped, err := b.store.GianConvForSlack(ev.Channel); err != nil || !mapped {
		return err
	}

	dedupKey := "del:" + ev.Channel + ":" + deletedTS
	if !b.claimSlackEvent(dedupKey) {
		return nil
	}
	succeeded := false
	defer func() {
		if !succeeded {
			b.releaseSlackEvent(dedupKey)
		}
	}()

	mu := b.channelLock(ev.Channel)
	mu.Lock()
	defer mu.Unlock()

	mapping, ok, err := b.store.GetMessageBySlackTS(ev.Channel, deletedTS)
	if err != nil || !ok || mapping.Deleted {
		succeeded = err == nil
		return err
	}

	if err := b.gian.DeleteMessage(ctx, c.DeleteMessageCmd{
		OpID:           newOpID("slk-del"),
		Actor:          b.ownerActor(),
		ConversationID: mapping.GianConvID,
		MessageID:      mapping.GianMsgID,
	}); err != nil {
		return err
	}
	if err := b.store.MarkMessageDeleted(mapping.GianMsgID); err != nil {
		return err
	}
	succeeded = true
	return nil
}

func (b *Bridge) handleSlackReaction(ctx context.Context, ev SlackEvent, added bool) error {
	if b.isOwnBotSender(ev.User, ev.BotID) {
		return nil
	}
	if ev.User == "" || ev.User != b.cfg.SlackOwnerUserID {
		return nil
	}
	if ev.Item == nil || ev.Item.Type != "message" || ev.Item.Channel == "" || ev.Item.TS == "" {
		return nil
	}
	if b.isManagedThinkingReaction(ev.Item.Channel, ev.Item.TS, ev.Reaction) {
		return nil
	}
	if _, mapped, err := b.store.GianConvForSlack(ev.Item.Channel); err != nil || !mapped {
		return err
	}
	emoji := SlackShortcodeToUnicode(ev.Reaction)
	if emoji == "" {
		return nil
	}

	dedupKey := ""
	if ev.EventTS != "" {
		dedupKey = "react:" + ev.Type + ":" + ev.Item.Channel + ":" + ev.Item.TS + ":" + ev.User + ":" + ev.Reaction + ":" + ev.EventTS
		if !b.claimSlackEvent(dedupKey) {
			return nil
		}
	}
	succeeded := false
	defer func() {
		if dedupKey != "" && !succeeded {
			b.releaseSlackEvent(dedupKey)
		}
	}()

	mu := b.channelLock(ev.Item.Channel)
	mu.Lock()
	defer mu.Unlock()

	mapping, ok, err := b.store.GetMessageBySlackTS(ev.Item.Channel, ev.Item.TS)
	if err != nil || !ok || mapping.Deleted {
		succeeded = err == nil
		return err
	}

	gianMsg, err := b.gian.GetMessage(ctx, mapping.GianConvID, mapping.GianMsgID)
	if err != nil {
		return err
	}
	ownerID := b.ownerActor().ID
	ownerHas := false
	othersHave := false
	for _, r := range gianMsg.Reactions {
		if r.Emoji != emoji {
			continue
		}
		for _, mid := range r.MemberIDs {
			if mid == ownerID {
				ownerHas = true
			} else {
				othersHave = true
			}
		}
	}

	if added && ownerHas {
		succeeded = true
		return nil
	}
	if !added && !ownerHas {
		succeeded = true
		return nil
	}

	if added {
		if err := b.store.SetSyncedReaction(mapping.GianMsgID, emoji, TokenKindUser); err != nil {
			return err
		}
	} else if !othersHave {
		if err := b.store.DeleteSyncedReaction(mapping.GianMsgID, emoji); err != nil {
			return err
		}
	}

	if err := b.gian.ToggleReaction(ctx, c.ToggleReactionCmd{
		OpID:           newOpID("slk-react"),
		Actor:          b.ownerActor(),
		ConversationID: mapping.GianConvID,
		MessageID:      mapping.GianMsgID,
		Emoji:          emoji,
	}); err != nil {
		return err
	}
	succeeded = true
	return nil
}

func buildSlackClientMsgID(channelID, slackTS string) string {
	raw := "slk-" + channelID + "-" + slackTS
	var sb strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '~' || r == '-' {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('_')
		}
	}
	out := sb.String()
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}

func newOpID(prefix string) string {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	return prefix + "-" + hex.EncodeToString(raw[:])
}
