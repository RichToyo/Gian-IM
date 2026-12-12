import type {
  Conversation,
  DeviceId,
  Member,
  MemberId,
  Message,
  MessageId,
} from './contract.js';

export type BotWakeReason = 'dm' | 'channel_mention';

export interface BotWakeDecision {
  bot: Member;
  conversation: Conversation;
  message: Message;
  reason: BotWakeReason;
  /** Recommended `root_id` to preserve 1-level thread semantics per PROTOCOL.md §7.6. */
  replyRootId: MessageId | null;
}

export interface EvaluateBotWakeOptions {
  /** Active bots hosted on this local device (or marked locality === 'local'). */
  localBots: readonly Member[];
  /** Optional current device ID to additionally enforce `bot.host_device_id === selfDeviceId`. */
  selfDeviceId?: DeviceId;
  conversation: Conversation;
  message: Message;
  /** Optional sender lookup so bot-to-bot hop loop guard can detect bot senders. */
  sender?: Member | null;
  /**
   * Consecutive bot-authored messages already seen in this conversation/thread
   * immediately prior to `message` (used for PROTOCOL.md §7.7 loop guard).
   */
  consecutiveBotMessages?: number;
  /** Maximum consecutive bot turns allowed without human intervention (default: 5). */
  maxBotHops?: number;
  /**
   * When woken by a top-level channel message, whether `replyRootId` should default
   * to `message.id` (thread reply) or `null` (top-level). Default: `false` (keep `message.root_id`).
   */
  replyInThreadForTopLevelChannel?: boolean;
}

/**
 * Evaluates which locally hosted bots should be woken for an incoming message
 * per PROTOCOL.md §7.7:
 * 1. Self-echo avoidance: NEVER wake bot B if `message.sender_member_id === B.id`.
 * 2. Offboarded guard: NEVER wake bot B if `B.status !== 'active'` or `B.kind !== 'bot'`.
 * 3. Host ownership guard: if `selfDeviceId` is provided and `B.host_device_id` is set,
 *    require `B.host_device_id === selfDeviceId`.
 * 4. DM rule: if `conversation.kind === 'dm'` and B is in `conversation.member_ids`, wake B.
 * 5. Channel rule: if `conversation.kind === 'channel'`, B is in `conversation.member_ids`,
 *    and `message.mentions.includes(B.id)`, wake B.
 * 6. Loop guard: if sender is a bot and `consecutiveBotMessages >= maxBotHops`, suppress wake.
 */
export function evaluateBotWake(options: EvaluateBotWakeOptions): BotWakeDecision[] {
  const {
    localBots,
    selfDeviceId,
    conversation,
    message,
    sender,
    consecutiveBotMessages = 0,
    maxBotHops = 5,
    replyInThreadForTopLevelChannel = false,
  } = options;

  // Rule 6: Bot-to-bot hop limit guard
  if (sender?.kind === 'bot' && consecutiveBotMessages >= maxBotHops) {
    return [];
  }

  const memberSet = new Set<MemberId>(conversation.member_ids);
  const mentionSet = new Set<MemberId>(message.mentions);
  const decisions: BotWakeDecision[] = [];

  for (const bot of localBots) {
    // Rule 2: Active bot check
    if (bot.kind !== 'bot' || bot.status !== 'active') {
      continue;
    }
    // Rule 3: Host device check (when remote device ID is known and bot has a host_device_id)
    if (selfDeviceId && bot.host_device_id !== null && bot.host_device_id !== selfDeviceId) {
      continue;
    }
    // Rule 1: Self-echo avoidance
    if (message.sender_member_id === bot.id) {
      continue;
    }
    // Membership check
    if (!memberSet.has(bot.id)) {
      continue;
    }

    let reason: BotWakeReason | null = null;
    if (conversation.kind === 'dm') {
      reason = 'dm';
    } else if (conversation.kind === 'channel' && mentionSet.has(bot.id)) {
      reason = 'channel_mention';
    }
    if (!reason) {
      continue;
    }

    const replyRootId = resolveBotReplyRootId(
      conversation,
      message,
      replyInThreadForTopLevelChannel,
    );

    decisions.push({
      bot,
      conversation,
      message,
      reason,
      replyRootId,
    });
  }

  return decisions;
}

/**
 * Resolves the `root_id` a Bot should use when replying, strictly maintaining
 * 1-level thread semantics per PROTOCOL.md §7.6.
 */
export function resolveBotReplyRootId(
  conversation: Conversation,
  incomingMessage: Message,
  replyInThreadForTopLevelChannel = false,
): MessageId | null {
  if (incomingMessage.root_id !== null) {
    return incomingMessage.root_id;
  }
  if (conversation.kind === 'channel' && replyInThreadForTopLevelChannel) {
    return incomingMessage.id;
  }
  return null;
}

/**
 * Returns true if the message is a self-echo authored by the specified member
 * (and optionally signed by this device).
 */
export function isSelfEchoMessage(
  message: Message,
  actingMemberId: MemberId,
  selfDeviceId?: DeviceId,
): boolean {
  if (message.sender_member_id !== actingMemberId) {
    return false;
  }
  if (selfDeviceId !== undefined && message.sender_device_id !== selfDeviceId) {
    return false;
  }
  return true;
}

/**
 * Tracks consecutive bot-authored message counts per conversation/thread scope
 * to enforce PROTOCOL.md §7.7 bounded bot-to-bot hop guard.
 */
export class BotLoopGuard {
  private readonly maxHops: number;
  private readonly counts = new Map<string, number>();

  public constructor(maxHops = 5) {
    this.maxHops = Math.max(1, Math.floor(maxHops));
  }

  private scopeKey(conversationId: string, rootId: MessageId | null): string {
    return rootId ? `${conversationId}|${rootId}` : conversationId;
  }

  /**
   * Records a message and returns the updated consecutive bot count (0 when sender is human).
   */
  public recordMessage(message: Message, senderKind: 'human' | 'bot'): number {
    const key = this.scopeKey(message.conversation_id, message.root_id);
    if (senderKind === 'human') {
      this.counts.delete(key);
      return 0;
    }
    const next = (this.counts.get(key) ?? 0) + 1;
    this.counts.set(key, next);
    return next;
  }

  public getConsecutiveBotCount(conversationId: string, rootId: MessageId | null): number {
    return this.counts.get(this.scopeKey(conversationId, rootId)) ?? 0;
  }

  public isLimitExceeded(conversationId: string, rootId: MessageId | null): boolean {
    return this.getConsecutiveBotCount(conversationId, rootId) >= this.maxHops;
  }

  public get limit(): number {
    return this.maxHops;
  }

  public reset(conversationId?: string): void {
    if (conversationId === undefined) {
      this.counts.clear();
      return;
    }
    for (const key of this.counts.keys()) {
      if (key === conversationId || key.startsWith(`${conversationId}|`)) {
        this.counts.delete(key);
      }
    }
  }
}
