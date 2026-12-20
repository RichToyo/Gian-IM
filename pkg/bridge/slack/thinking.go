package slack

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
)

// DefaultThinkingTTL is the safety auto-clear timeout so a thinking indicator
// can never remain stuck indefinitely if a bot fails to reply or send idle.
const DefaultThinkingTTL = 5 * time.Minute

const (
	thinkingModeAssistantStatus = "assistant_status"
	thinkingModeReaction        = "reaction"

	defaultAssistantStatus = "is thinking..."
)

var defaultAssistantLoadingMessages = []string{
	"Thinking...",
	"Working on it...",
	"Putting the reply together...",
}

type thinkingKey struct {
	GianConvID  string
	ThreadScope string
	BotMemberID string
}

type thinkingEntry struct {
	Mode           string // "assistant_status" or "reaction"
	SlackChannelID string
	SlackTS        string
	SlackThreadTS  string
	EmojiName      string
	StatusText     string
	BotMemberID    string
	StartedAt      time.Time
	cancelTimer    *time.Timer
	gen            uint64
	isRootMsg      bool
}

type ownerMsgScopeKey struct {
	GianConvID  string
	ThreadScope string
}

type ownerSlackMsg struct {
	SlackChannelID string
	SlackTS        string
	SlackThreadTS  string
	GianMsgID      string
	UpdatedAt      time.Time
}

type convMetaCacheEntry struct {
	Kind        c.ConversationKind
	DMPeerBotID string
}

type workingUpdatedPayload struct {
	ConversationID string `json:"conversation_id,omitempty"`
	ActorID        string `json:"actor_id"`
	RootID         string `json:"root_id,omitempty"`
	Phase          string `json:"phase"`
	Label          string `json:"label,omitempty"`
}

// SetThinkingTTL overrides the safety auto-clear timer duration (primarily for unit tests).
func (b *Bridge) SetThinkingTTL(d time.Duration) {
	b.thinkingMu.Lock()
	b.thinkingTTL = d
	b.thinkingMu.Unlock()
}

func (b *Bridge) thinkingTTLDuration() time.Duration {
	b.thinkingMu.Lock()
	d := b.thinkingTTL
	b.thinkingMu.Unlock()
	if d <= 0 {
		return DefaultThinkingTTL
	}
	return d
}

// thinkingEmoji returns the active Slack shortcode for thinking reactions, or "" when disabled.
func (b *Bridge) thinkingEmoji() string {
	v := NormalizeThinkingEmoji(b.cfg.ThinkingEmoji)
	if v == "off" || v == "none" {
		return ""
	}
	return v
}

// doneEmoji returns the active Slack shortcode for completion reactions, or "" when disabled.
func (b *Bridge) doneEmoji() string {
	v := NormalizeDoneEmoji(b.cfg.DoneEmoji)
	if v == "off" || v == "none" {
		return ""
	}
	return v
}

func (b *Bridge) slackClientForBot(botMemberID string) *SlackClient {
	if ba := b.botAppByGianID(botMemberID); ba != nil && ba.client != nil {
		return ba.client
	}
	return b.slack
}

func (b *Bridge) stopAllThinkingTimers() {
	b.thinkingMu.Lock()
	defer b.thinkingMu.Unlock()
	for k, entry := range b.thinkingActive {
		if entry.cancelTimer != nil {
			entry.cancelTimer.Stop()
		}
		delete(b.thinkingActive, k)
	}
}

func (b *Bridge) recordLatestOwnerMessage(convID, msgID, rootID, slackChannelID, slackTS, slackThreadTS string) {
	if convID == "" || slackChannelID == "" || slackTS == "" {
		return
	}
	rec := ownerSlackMsg{
		SlackChannelID: slackChannelID,
		SlackTS:        slackTS,
		SlackThreadTS:  slackThreadTS,
		GianMsgID:      msgID,
		UpdatedAt:      time.Now(),
	}
	threadScope := rootID
	if threadScope == "" {
		threadScope = msgID
	}

	b.thinkingMu.Lock()
	if threadScope != "" {
		b.latestOwnerMsgs[ownerMsgScopeKey{GianConvID: convID, ThreadScope: threadScope}] = rec
	}
	b.latestOwnerMsgs[ownerMsgScopeKey{GianConvID: convID, ThreadScope: ""}] = rec
	b.thinkingMu.Unlock()
}

func (b *Bridge) latestOwnerMessage(convID, rootID string) (ownerSlackMsg, bool) {
	if convID == "" {
		return ownerSlackMsg{}, false
	}
	b.thinkingMu.Lock()
	defer b.thinkingMu.Unlock()
	if rootID != "" {
		if msg, ok := b.latestOwnerMsgs[ownerMsgScopeKey{GianConvID: convID, ThreadScope: rootID}]; ok {
			return msg, true
		}
	}
	msg, ok := b.latestOwnerMsgs[ownerMsgScopeKey{GianConvID: convID, ThreadScope: ""}]
	return msg, ok
}

func (b *Bridge) resolveConvMeta(ctx context.Context, convID string) (convMetaCacheEntry, bool) {
	if convID == "" {
		return convMetaCacheEntry{}, false
	}
	b.thinkingMu.Lock()
	cached, ok := b.convMetaCache[convID]
	b.thinkingMu.Unlock()
	if ok {
		return cached, true
	}

	conv, err := b.gian.GetConversation(ctx, convID)
	if err != nil {
		return convMetaCacheEntry{}, false
	}
	entry := convMetaCacheEntry{Kind: conv.Kind}
	if conv.Kind == c.DM {
		entry.DMPeerBotID = b.dmPeerBotID(ctx, convID)
	}
	b.thinkingMu.Lock()
	b.convMetaCache[convID] = entry
	b.thinkingMu.Unlock()
	return entry, true
}

func (b *Bridge) dmPeerBotID(ctx context.Context, convID string) string {
	members, err := b.gian.ListMembers(ctx, convID)
	if err != nil {
		return ""
	}
	for _, m := range members {
		if m.Actor.ID == "" || m.Actor.ID == b.owner.ID {
			continue
		}
		if m.Actor.Kind == c.Bot {
			return m.Actor.ID
		}
		if prof, ok := b.resolveMember(ctx, m.Actor.ID); ok && prof.Kind == c.Bot {
			return m.Actor.ID
		}
		if m.Actor.Kind == "" {
			return m.Actor.ID
		}
	}
	return ""
}

func (b *Bridge) resolveTargetBotsForOwnerMessage(ctx context.Context, convID, slackChannelID string, mentions []c.Actor) []string {
	// Fast path: native per-bot Slack DM channel (D...).
	if ba := b.botAppByDMChannel(slackChannelID); ba != nil && ba.cfg.GianMemberID != "" {
		return []string{ba.cfg.GianMemberID}
	}

	meta, ok := b.resolveConvMeta(ctx, convID)
	if !ok {
		return nil
	}
	if meta.Kind == c.DM {
		if meta.DMPeerBotID != "" {
			return []string{meta.DMPeerBotID}
		}
		return nil
	}

	// Channel: only target bot members explicitly listed in resolved mentions.
	if len(mentions) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(mentions))
	targets := make([]string, 0, len(mentions))
	for _, m := range mentions {
		if m.ID == "" || m.ID == b.owner.ID {
			continue
		}
		isBot := m.Kind == c.Bot
		if !isBot && m.Kind == "" {
			if prof, ok := b.resolveMember(ctx, m.ID); ok && prof.Kind == c.Bot {
				isBot = true
			}
		}
		if !isBot {
			continue
		}
		if _, dup := seen[m.ID]; dup {
			continue
		}
		seen[m.ID] = struct{}{}
		targets = append(targets, m.ID)
	}
	return targets
}

// onOwnerMessageMirrored records the owner message as the latest owner message for its scope
// and immediately triggers thinking indicators for target bots (Trigger A).
func (b *Bridge) onOwnerMessageMirrored(ctx context.Context, convID, msgID, rootID, slackChannelID, slackTS, slackThreadTS string, mentions []c.Actor) {
	b.recordLatestOwnerMessage(convID, msgID, rootID, slackChannelID, slackTS, slackThreadTS)
	if b.thinkingEmoji() == "" {
		return
	}
	targets := b.resolveTargetBotsForOwnerMessage(ctx, convID, slackChannelID, mentions)
	if len(targets) == 0 {
		return
	}
	threadScope := rootID
	isRoot := false
	if threadScope == "" {
		threadScope = msgID
		isRoot = true
	}
	for _, botID := range targets {
		b.startThinking(ctx, convID, threadScope, botID, slackChannelID, slackTS, slackThreadTS, "", isRoot)
	}
}

func (b *Bridge) startThinking(ctx context.Context, convID, threadScope, botMemberID, slackChannelID, slackTS, slackThreadTS, statusLabel string, isRootMsg bool) {
	if b.thinkingEmoji() == "" || convID == "" || botMemberID == "" || slackChannelID == "" || slackTS == "" {
		return
	}
	effectiveThreadTS := strings.TrimSpace(slackThreadTS)
	if effectiveThreadTS == "" {
		effectiveThreadTS = strings.TrimSpace(slackTS)
	}
	trimmedLabel := strings.TrimSpace(statusLabel)
	statusText := trimmedLabel
	if statusText == "" {
		statusText = defaultAssistantStatus
	}

	ba := b.botAppByGianID(botMemberID)
	hasNativeBotApp := ba != nil && ba.client != nil

	key := thinkingKey{
		GianConvID:  convID,
		ThreadScope: threadScope,
		BotMemberID: botMemberID,
	}
	ttl := b.thinkingTTLDuration()

	var staleEntry *thinkingEntry
	b.thinkingMu.Lock()
	// Idempotency: if this bot already has an active thinking indicator on the exact same
	// Slack message in this conversation (regardless of whether threadScope was msgID or ""),
	// refresh its safety timer (and update assistant status text if a new custom label arrived).
	for k, existing := range b.thinkingActive {
		if k.GianConvID == convID && k.BotMemberID == botMemberID &&
			existing.SlackChannelID == slackChannelID && existing.SlackTS == slackTS {
			if existing.cancelTimer != nil {
				existing.cancelTimer.Stop()
			}
			b.thinkingGen++
			gen := b.thinkingGen
			existing.gen = gen
			existing.StartedAt = time.Now()
			keyCopy := k
			existing.cancelTimer = time.AfterFunc(ttl, func() {
				b.expireThinking(keyCopy, gen)
			})
			updateStatus := false
			targetThreadTS := existing.SlackThreadTS
			if targetThreadTS == "" {
				targetThreadTS = effectiveThreadTS
			}
			if existing.Mode == thinkingModeAssistantStatus && trimmedLabel != "" && trimmedLabel != existing.StatusText {
				existing.StatusText = trimmedLabel
				updateStatus = true
			}
			b.thinkingMu.Unlock()
			if updateStatus && hasNativeBotApp && targetThreadTS != "" {
				if err := ba.client.SetAssistantThreadStatus(ctx, existing.SlackChannelID, targetThreadTS, trimmedLabel, defaultAssistantLoadingMessages); err != nil {
					b.logger.Printf("[bridge] warning: update assistant thread status for bot=%s on %s/%s failed: %v",
						botMemberID, existing.SlackChannelID, targetThreadTS, err)
				}
			}
			return
		}
	}

	// If an older entry exists for the same (conv, threadScope, bot) on a different message,
	// cancel its timer and clear the old indicator before placing the new one.
	if existing, ok := b.thinkingActive[key]; ok {
		if existing.cancelTimer != nil {
			existing.cancelTimer.Stop()
		}
		staleCopy := *existing
		staleEntry = &staleCopy
		delete(b.thinkingActive, key)
	}
	b.thinkingMu.Unlock()

	if staleEntry != nil {
		b.clearThinkingIndicator(ctx, staleEntry)
	}

	mode := thinkingModeReaction
	actualEmoji := ""
	activeStatus := ""

	if hasNativeBotApp && effectiveThreadTS != "" {
		if err := ba.client.SetAssistantThreadStatus(ctx, slackChannelID, effectiveThreadTS, statusText, defaultAssistantLoadingMessages); err == nil {
			mode = thinkingModeAssistantStatus
			activeStatus = statusText
		} else {
			b.logger.Printf("[bridge] warning: assistant.threads.setStatus for bot=%s on %s/%s failed (%v); falling back to reaction emoji",
				botMemberID, slackChannelID, effectiveThreadTS, err)
		}
	}

	// Always attach the seen/thinking reaction (e.g. :eyes:) on the owner's message,
	// even when native assistant.threads.setStatus is active, so the owner gets an
	// immediate visual receipt (:eyes:) that cleanly transitions to :white_check_mark: on reply.
	if b.thinkingEmoji() != "" {
		var err error
		actualEmoji, err = b.addThinkingReaction(ctx, botMemberID, slackChannelID, slackTS)
		if err != nil {
			b.logger.Printf("[bridge] warning: add thinking reaction for bot=%s on %s/%s failed: %v",
				botMemberID, slackChannelID, slackTS, err)
			if mode == thinkingModeReaction {
				return
			}
		} else if actualEmoji == "" && mode == thinkingModeReaction {
			return
		}
	}

	b.thinkingMu.Lock()
	if prev, ok := b.thinkingActive[key]; ok && prev.cancelTimer != nil {
		prev.cancelTimer.Stop()
	}
	b.thinkingGen++
	gen := b.thinkingGen
	entry := &thinkingEntry{
		Mode:           mode,
		SlackChannelID: slackChannelID,
		SlackTS:        slackTS,
		SlackThreadTS:  effectiveThreadTS,
		EmojiName:      actualEmoji,
		StatusText:     activeStatus,
		BotMemberID:    botMemberID,
		StartedAt:      time.Now(),
		gen:            gen,
		isRootMsg:      isRootMsg,
	}
	entry.cancelTimer = time.AfterFunc(ttl, func() {
		b.expireThinking(key, gen)
	})
	b.thinkingActive[key] = entry
	b.thinkingMu.Unlock()
}

func (b *Bridge) addThinkingReaction(ctx context.Context, botMemberID, slackChannelID, slackTS string) (string, error) {
	emoji := b.thinkingEmoji()
	if emoji == "" {
		return "", nil
	}
	client := b.slackClientForBot(botMemberID)
	err := client.AddReaction(ctx, slackChannelID, slackTS, emoji, false)
	if err != nil {
		var apiErr *SlackAPIError
		if errors.As(err, &apiErr) && apiErr.Code == "not_in_channel" {
			if ba := b.botAppByGianID(botMemberID); ba != nil && ba.cfg.SlackBotUserID != "" {
				b.ensureBotInvited(ctx, slackChannelID, ba.cfg.SlackBotUserID)
				err = client.AddReaction(ctx, slackChannelID, slackTS, emoji, false)
			}
		}
	}
	if err != nil {
		var apiErr *SlackAPIError
		if errors.As(err, &apiErr) && apiErr.Code == "invalid_name" && emoji != DefaultFallbackThinkingEmoji {
			b.logger.Printf("[bridge] thinking emoji :%s: rejected with invalid_name; falling back to :%s:",
				emoji, DefaultFallbackThinkingEmoji)
			fallbackErr := client.AddReaction(ctx, slackChannelID, slackTS, DefaultFallbackThinkingEmoji, false)
			if fallbackErr != nil {
				return "", fallbackErr
			}
			return DefaultFallbackThinkingEmoji, nil
		}
		return "", err
	}
	return emoji, nil
}

func (b *Bridge) clearThinkingIndicator(ctx context.Context, entry *thinkingEntry) {
	if entry == nil || entry.SlackChannelID == "" {
		return
	}
	if entry.Mode == thinkingModeAssistantStatus {
		threadTS := entry.SlackThreadTS
		if threadTS == "" {
			threadTS = entry.SlackTS
		}
		if threadTS != "" {
			client := b.slackClientForBot(entry.BotMemberID)
			if err := client.SetAssistantThreadStatus(ctx, entry.SlackChannelID, threadTS, "", nil); err != nil {
				b.logger.Printf("[bridge] warning: clear assistant thread status for bot=%s on %s/%s failed: %v",
					entry.BotMemberID, entry.SlackChannelID, threadTS, err)
			}
		}
		if entry.EmojiName != "" {
			b.removeThinkingReaction(ctx, entry)
		}
		return
	}
	b.removeThinkingReaction(ctx, entry)
}

func (b *Bridge) removeThinkingReaction(ctx context.Context, entry *thinkingEntry) {
	if entry == nil || entry.SlackChannelID == "" || entry.SlackTS == "" || entry.EmojiName == "" {
		return
	}
	client := b.slackClientForBot(entry.BotMemberID)
	if err := client.RemoveReaction(ctx, entry.SlackChannelID, entry.SlackTS, entry.EmojiName, false); err != nil {
		b.logger.Printf("[bridge] warning: remove thinking reaction :%s: for bot=%s on %s/%s failed: %v",
			entry.EmojiName, entry.BotMemberID, entry.SlackChannelID, entry.SlackTS, err)
	}
}

func (b *Bridge) addDoneReaction(ctx context.Context, entry *thinkingEntry) {
	emoji := b.doneEmoji()
	if emoji == "" || entry == nil || entry.SlackChannelID == "" || entry.SlackTS == "" {
		return
	}
	client := b.slackClientForBot(entry.BotMemberID)
	err := client.AddReaction(ctx, entry.SlackChannelID, entry.SlackTS, emoji, false)
	if err != nil {
		var apiErr *SlackAPIError
		if errors.As(err, &apiErr) && apiErr.Code == "not_in_channel" {
			if ba := b.botAppByGianID(entry.BotMemberID); ba != nil && ba.cfg.SlackBotUserID != "" {
				b.ensureBotInvited(ctx, entry.SlackChannelID, ba.cfg.SlackBotUserID)
				err = client.AddReaction(ctx, entry.SlackChannelID, entry.SlackTS, emoji, false)
			}
		}
	}
	if err != nil {
		b.logger.Printf("[bridge] warning: add done reaction :%s: for bot=%s on %s/%s failed: %v",
			emoji, entry.BotMemberID, entry.SlackChannelID, entry.SlackTS, err)
	}
}

func (b *Bridge) stopThinking(ctx context.Context, convID, rootID, botMemberID string) {
	if convID == "" || botMemberID == "" {
		return
	}

	var toRemove []*thinkingEntry
	b.thinkingMu.Lock()
	if rootID != "" {
		for _, scope := range []string{rootID, ""} {
			k := thinkingKey{GianConvID: convID, ThreadScope: scope, BotMemberID: botMemberID}
			if entry, ok := b.thinkingActive[k]; ok {
				if entry.cancelTimer != nil {
					entry.cancelTimer.Stop()
				}
				toRemove = append(toRemove, entry)
				delete(b.thinkingActive, k)
			}
		}
	} else {
		latestMsgID := ""
		if latest, ok := b.latestOwnerMsgs[ownerMsgScopeKey{GianConvID: convID, ThreadScope: ""}]; ok {
			latestMsgID = latest.GianMsgID
		}
		for k, entry := range b.thinkingActive {
			if k.GianConvID != convID || k.BotMemberID != botMemberID {
				continue
			}
			if k.ThreadScope == "" || entry.isRootMsg || (latestMsgID != "" && k.ThreadScope == latestMsgID) {
				if entry.cancelTimer != nil {
					entry.cancelTimer.Stop()
				}
				toRemove = append(toRemove, entry)
				delete(b.thinkingActive, k)
			}
		}
	}
	b.thinkingMu.Unlock()

	for _, entry := range toRemove {
		b.clearThinkingIndicator(ctx, entry)
		b.addDoneReaction(ctx, entry)
	}
}

func (b *Bridge) expireThinking(k thinkingKey, gen uint64) {
	b.thinkingMu.Lock()
	entry, ok := b.thinkingActive[k]
	if !ok || entry.gen != gen {
		b.thinkingMu.Unlock()
		return
	}
	delete(b.thinkingActive, k)
	b.thinkingMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b.clearThinkingIndicator(ctx, entry)
}

func (b *Bridge) handleGianWorkingUpdated(ctx context.Context, ev c.Event) error {
	var p workingUpdatedPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return err
	}
	convID := strings.TrimSpace(p.ConversationID)
	if convID == "" {
		convID = strings.TrimSpace(ev.ConversationID)
	}
	actorID := strings.TrimSpace(p.ActorID)
	rootID := strings.TrimSpace(p.RootID)
	phase := strings.ToLower(strings.TrimSpace(p.Phase))

	if convID == "" || actorID == "" {
		return nil
	}
	if b.owner.ID != "" && actorID == b.owner.ID {
		return nil
	}

	switch phase {
	case c.WorkingPhaseWorking, c.WorkingPhaseThinking:
		if b.thinkingEmoji() == "" {
			return nil
		}
		target, ok := b.latestOwnerMessage(convID, rootID)
		if !ok {
			return nil
		}
		b.startThinking(ctx, convID, rootID, actorID, target.SlackChannelID, target.SlackTS, target.SlackThreadTS, strings.TrimSpace(p.Label), rootID == "")
	case c.WorkingPhaseIdle:
		b.stopThinking(ctx, convID, rootID, actorID)
	}
	return nil
}

// isManagedThinkingReaction returns true when the reaction matches the configured thinking emoji
// or an actively tracked thinking reaction (including automatic fallback emojis) on that message.
func (b *Bridge) isManagedThinkingReaction(slackChannelID, slackTS, reactionName string) bool {
	rx := strings.Trim(strings.TrimSpace(reactionName), ":")
	if rx == "" {
		return false
	}
	if te := b.thinkingEmoji(); te != "" && strings.EqualFold(rx, te) {
		return true
	}
	b.thinkingMu.Lock()
	defer b.thinkingMu.Unlock()
	for _, entry := range b.thinkingActive {
		if entry.SlackChannelID == slackChannelID && entry.SlackTS == slackTS && strings.EqualFold(entry.EmojiName, rx) {
			return true
		}
	}
	return false
}
