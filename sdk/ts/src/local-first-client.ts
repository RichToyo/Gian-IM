import { randomUUID } from 'node:crypto';
import { BotLoopGuard, evaluateBotWake } from './bot-router.js';
import {
  GianImError,
  type AddConversationMembersRequest,
  type ConversationId,
  type CreateChannelRequest,
  type DeviceId,
  type GetOrCreateDmRequest,
  type ListMembersParams,
  type ListMessagesParams,
  type MarkReadRequest,
  type Member,
  type MemberId,
  type MessageId,
  type OnboardBotRequest,
  type ReadCursor,
  type SendMessageRequest,
  type Unsubscribe,
  type UpdateConversationRequest,
} from './contract.js';
import {
  LocalImHub,
  type LocalHubListener,
  type LocalHubListenerMap,
  type LocalImHubServerOptions,
  type RoutingDecision,
  type RoutingMode,
  type SyncStatusSnapshot,
} from './local-hub.js';
import {
  MemoryLocalStore,
  type LocalConversation,
  type LocalMember,
  type LocalMessage,
  type LocalStore,
  type MemberLocality,
  type OutboxItem,
  type OutboxOperation,
  type SyncState,
} from './local-store.js';
import type { RemoteImClient } from './remote-client.js';
import { RemoteSyncBridge } from './sync-bridge.js';

export interface LocalOwnerIdentity {
  memberId: MemberId;
  handle: string;
  displayName: string;
  deviceId?: DeviceId;
  hostLabel?: string;
}

export interface LocalFirstImClientOptions {
  /** Local human owner identity on this device. */
  owner: LocalOwnerIdentity;
  /** Pluggable persistence store (defaults to `MemoryLocalStore`; SQLite-ready for Gian Host). */
  store?: LocalStore;
  /** Embedded local channel hub (defaults to a new `LocalImHub`). */
  localHub?: LocalImHub;
  /**
   * Optional Remote Channel wire client (`RemoteImClient`).
   * Omit to operate in zero-server local-only mode.
   */
  remoteClient?: RemoteImClient;
  /** Automatically pull remote members & conversations on WS connect (default: true). */
  bootstrapOnConnect?: boolean;
  /** Max consecutive bot-to-bot hops per conversation/thread (default: 5). */
  maxBotHops?: number;
  /** When waking a bot for a top-level channel message, reply in-thread (default: false). */
  replyInThreadForTopLevelChannel?: boolean;
  /** Optional local loopback WebSocket server configuration for `LocalImHub`. */
  localWsServer?: LocalImHubServerOptions;
}

export interface LocalSendMessageInput {
  body: string;
  client_msg_id?: string;
  root_id?: MessageId | null;
  mentions?: MemberId[];
  as_bot_id?: MemberId;
}

export interface LocalSendMessageResult {
  message: LocalMessage;
  routing: RoutingDecision;
}

function nowIso(): string {
  return new Date().toISOString();
}

function makeLocalId(prefix: string): string {
  return `local_${prefix}_${randomUUID().replace(/-/g, '').slice(0, 16)}`;
}

/**
 * Local-First Dual-Channel IM Engine (`LocalFirstImClient`).
 *
 * Combines:
 * - **LocalStore**: Persists all local & synced state locally first (zero network dependency).
 * - **LocalImHub**: Persistent Local Channel (in-process + optional loopback WS) for instant
 *   local UI and local Bot delivery & wake even when no Remote Server is configured or online.
 * - **RemoteSyncBridge** (optional): Persistent Remote Channel (HTTP + `/v1/ws`) with
 *   idempotent Outbox flushing (`client_msg_id` + `Idempotency-Key`), `after_seq` catch-up,
 *   and cross-device/remote-Bot routing.
 */
export class LocalFirstImClient {
  public readonly store: LocalStore;
  public readonly localHub: LocalImHub;

  private ownerMemberId: MemberId;
  private ownerHandle: string;
  private ownerDisplayName: string;
  private localDeviceId: DeviceId;
  private hostLabel: string;

  private readonly loopGuard: BotLoopGuard;
  private readonly replyInThreadForTopLevelChannel: boolean;
  private readonly bootstrapOnConnect: boolean;
  private readonly localWsServerOptions: LocalImHubServerOptions | undefined;

  private bridge: RemoteSyncBridge | null = null;
  private ownerInitialized = false;
  private outboxSeq = 0;

  public constructor(options: LocalFirstImClientOptions) {
    this.ownerMemberId = options.owner.memberId;
    this.ownerHandle = options.owner.handle;
    this.ownerDisplayName = options.owner.displayName;
    this.localDeviceId = options.owner.deviceId ?? makeLocalId('dev');
    this.hostLabel = options.owner.hostLabel ?? 'Local Device';

    this.store = options.store ?? new MemoryLocalStore();
    this.localHub = options.localHub ?? new LocalImHub();
    this.loopGuard = new BotLoopGuard(options.maxBotHops ?? 5);
    this.replyInThreadForTopLevelChannel = options.replyInThreadForTopLevelChannel ?? false;
    this.bootstrapOnConnect = options.bootstrapOnConnect ?? true;
    this.localWsServerOptions = options.localWsServer;

    if (options.remoteClient) {
      this.attachRemote(options.remoteClient);
    }
  }

  public get hasRemote(): boolean {
    return this.bridge !== null;
  }

  public get remoteBridge(): RemoteSyncBridge | null {
    return this.bridge;
  }

  public get ownerId(): MemberId {
    return this.ownerMemberId;
  }

  public get deviceId(): DeviceId {
    return this.bridge?.deviceId ?? this.localDeviceId;
  }

  // -------------------------------------------------------------------------
  // Lifecycle & Dual-Channel Attachment
  // -------------------------------------------------------------------------

  /**
   * Initializes the local owner record, starts the optional local WS hub server,
   * and (if a Remote Channel is attached) attempts a non-blocking remote connect.
   * Always succeeds even when the Remote Server is offline or not configured.
   */
  public async start(): Promise<{ localWsUrl: string | null; remoteConnected: boolean }> {
    await this.ensureOwnerPersisted();

    let localWsUrl: string | null = null;
    if (this.localWsServerOptions) {
      const bound = await this.localHub.startServer(this.localWsServerOptions);
      localWsUrl = bound.url;
    }

    let remoteConnected = false;
    if (this.bridge) {
      remoteConnected = await this.bridge.tryConnect();
    }

    return { localWsUrl, remoteConnected };
  }

  public async stop(): Promise<void> {
    if (this.bridge) {
      await this.bridge.stop();
    }
    await this.localHub.stopServer();
  }

  /**
   * Attaches (or replaces) the Remote Channel client so a local-only instance can
   * connect to a company Gian-IM server at any time.
   */
  public attachRemote(remoteClient: RemoteImClient): RemoteSyncBridge {
    if (this.bridge) {
      void this.bridge.stop();
    }
    this.bridge = new RemoteSyncBridge({
      store: this.store,
      localHub: this.localHub,
      remoteClient,
      getSelfMemberId: () => this.ownerMemberId,
      bootstrapOnConnect: this.bootstrapOnConnect,
      onRemoteMessage: (conv, msg) => this.handleIncomingRemoteMessageRouting(conv, msg),
    });
    this.bridge.start();
    return this.bridge;
  }

  /** Explicitly connects/reconnects the Remote Channel and syncs state + outbox. */
  public async connectRemote(): Promise<boolean> {
    await this.ensureOwnerPersisted();
    if (!this.bridge) {
      return false;
    }
    const creds = await this.bridge.remoteClient.getStoredCredentials();
    if (creds) {
      this.localDeviceId = creds.device_id;
      if (this.ownerMemberId !== creds.member_id) {
        // Reconcile local placeholder owner ID to enrolled canonical member ID.
        const prevOwner = await this.store.getMember(this.ownerMemberId);
        const now = nowIso();
        await this.store.reconcileBotId(this.ownerMemberId, {
          id: creds.member_id,
          kind: 'human',
          handle: prevOwner?.handle ?? this.ownerHandle,
          display_name: prevOwner?.display_name ?? this.ownerDisplayName,
          avatar_url: prevOwner?.avatar_url ?? null,
          status: 'active',
          owner_member_id: null,
          host_device_id: null,
          host_label: null,
          metadata: prevOwner?.metadata ?? null,
          created_at: prevOwner?.created_at ?? now,
          updated_at: now,
          offboarded_at: null,
        });
        this.ownerMemberId = creds.member_id;
      }
    }
    return this.bridge.tryConnect();
  }

  public async disconnectRemote(): Promise<void> {
    if (this.bridge) {
      await this.bridge.remoteClient.disconnect();
    }
  }

  /** Flushes pending Outbox items to the Remote Channel and returns flush statistics. */
  public async syncNow(): Promise<{ flushed: number; remaining: number; failed: number }> {
    if (!this.bridge) {
      return { flushed: 0, remaining: 0, failed: 0 };
    }
    return this.bridge.flushOutbox();
  }

  public async getSyncStatus(): Promise<SyncStatusSnapshot> {
    if (!this.bridge) {
      return {
        remoteConfigured: false,
        remoteState: 'disabled',
        pendingOutboxCount: 0,
        failedOutboxCount: 0,
        lastSyncedAt: null,
        lastError: null,
      };
    }
    return this.bridge.getSyncStatus();
  }

  public async getOutbox(): Promise<OutboxItem[]> {
    return this.store.listOutbox();
  }

  // -------------------------------------------------------------------------
  // Event Subscription (Proxies LocalImHub)
  // -------------------------------------------------------------------------

  public on<K extends keyof LocalHubListenerMap>(
    event: K,
    listener: LocalHubListener<K>,
  ): Unsubscribe {
    return this.localHub.on(event, listener);
  }

  public off<K extends keyof LocalHubListenerMap>(
    event: K,
    listener: LocalHubListener<K>,
  ): void {
    this.localHub.off(event, listener);
  }

  // -------------------------------------------------------------------------
  // Members & Local/Remote Locality
  // -------------------------------------------------------------------------

  /** Registers or updates a known member with explicit locality (`local` or `remote`). */
  public async registerMember(
    member: Member,
    locality: MemberLocality,
    syncState: SyncState = this.hasRemote ? 'synced' : 'local_only',
  ): Promise<LocalMember> {
    const stored = await this.store.upsertMember({
      ...member,
      locality,
      syncState,
      remoteId: syncState === 'synced' ? member.id : null,
    });
    return stored;
  }

  public async getMember(memberId: MemberId): Promise<LocalMember | null> {
    await this.ensureOwnerPersisted();
    return this.store.getMember(memberId);
  }

  public async listMembers(
    filter?: ListMembersParams & { locality?: MemberLocality },
  ): Promise<LocalMember[]> {
    await this.ensureOwnerPersisted();
    return this.store.listMembers(filter);
  }

  public async getMemberLocality(memberId: MemberId): Promise<MemberLocality | null> {
    const m = await this.getMember(memberId);
    return m ? m.locality : null;
  }

  /**
   * Onboards a locally hosted Bot immediately into `LocalStore` and `LocalImHub`
   * (zero external network dependency). If a Remote Channel is attached, queues an
   * idempotent `POST /v1/bots` outbox entry.
   */
  public async onboardLocalBot(request: OnboardBotRequest): Promise<LocalMember> {
    await this.ensureOwnerPersisted();
    const now = nowIso();
    const localBotId = makeLocalId('bot');
    const syncState: SyncState = this.hasRemote ? 'pending_sync' : 'local_only';

    const bot = await this.store.upsertMember({
      id: localBotId,
      kind: 'bot',
      handle: request.handle,
      display_name: request.display_name,
      avatar_url: request.avatar_url ?? null,
      status: 'active',
      owner_member_id: this.ownerMemberId,
      host_device_id: this.deviceId,
      host_label: request.host_label ?? this.hostLabel,
      metadata: request.metadata ?? null,
      created_at: now,
      updated_at: now,
      offboarded_at: null,
      locality: 'local',
      syncState,
      remoteId: null,
    });

    if (this.hasRemote) {
      await this.enqueueRemoteOp({
        kind: 'onboard_bot',
        localBotId: bot.id,
        request,
        idempotencyKey: `bot-${randomUUID()}`,
      });
    }

    this.localHub.publish('member.updated', {
      type: 'member.updated',
      member: bot,
      reason: 'onboarded',
      source: 'local',
    });

    return bot;
  }

  /** Offboards a local Bot immediately locally and queues remote offboarding if configured. */
  public async offboardBot(botId: MemberId): Promise<LocalMember> {
    await this.ensureOwnerPersisted();
    const existing = await this.store.getMember(botId);
    if (!existing || existing.kind !== 'bot') {
      throw new GianImError({
        code: 'BOT_NOT_FOUND',
        message: `Bot "${botId}" not found in local store.`,
      });
    }
    const now = nowIso();
    const updated = await this.store.upsertMember({
      ...existing,
      status: 'offboarded',
      updated_at: now,
      offboarded_at: existing.offboarded_at ?? now,
      syncState: this.hasRemote ? 'pending_sync' : 'local_only',
    });

    this.localHub.publish('member.updated', {
      type: 'member.updated',
      member: updated,
      reason: 'offboarded',
      source: 'local',
    });

    if (this.hasRemote) {
      await this.enqueueRemoteOp({
        kind: 'offboard_bot',
        botId: updated.id,
      });
    }

    return updated;
  }

  // -------------------------------------------------------------------------
  // Conversations (Local-First)
  // -------------------------------------------------------------------------

  public async createChannel(request: CreateChannelRequest): Promise<LocalConversation> {
    await this.ensureOwnerPersisted();
    const actingId = request.as_bot_id
      ? await this.store.resolveCanonicalId('member', request.as_bot_id)
      : this.ownerMemberId;
    const memberSet = new Set<MemberId>([actingId]);
    for (const id of request.member_ids ?? []) {
      memberSet.add(await this.store.resolveCanonicalId('member', id));
    }

    const now = nowIso();
    const localConvId = makeLocalId('conv');
    const syncState: SyncState = this.hasRemote ? 'pending_sync' : 'local_only';

    const conv = await this.store.upsertConversation({
      id: localConvId,
      kind: 'channel',
      name: request.name,
      topic: request.topic ?? null,
      created_by_member_id: actingId,
      member_ids: Array.from(memberSet),
      last_message_id: null,
      last_message_at: null,
      created_at: now,
      updated_at: now,
      archived_at: null,
      syncState,
      remoteId: null,
    });

    if (this.hasRemote) {
      await this.enqueueRemoteOp({
        kind: 'create_channel',
        localConversationId: conv.id,
        request,
        idempotencyKey: `chan-${randomUUID()}`,
      });
    }

    this.localHub.publish('conversation.created', {
      type: 'conversation.created',
      conversation: conv,
      actorMemberId: actingId,
      source: 'local',
    });

    return conv;
  }

  public async getOrCreateDm(
    request: GetOrCreateDmRequest,
  ): Promise<{ conversation: LocalConversation; created: boolean }> {
    await this.ensureOwnerPersisted();
    const actingId = request.as_bot_id
      ? await this.store.resolveCanonicalId('member', request.as_bot_id)
      : this.ownerMemberId;
    const peerId = await this.store.resolveCanonicalId('member', request.peer_member_id);

    if (peerId === actingId) {
      throw new GianImError({
        code: 'INVALID_ARGUMENT',
        message: 'Self-DM is not allowed in Gian-IM v0.1.',
      });
    }

    const existing = await this.store.findDmConversation(actingId, peerId);
    if (existing) {
      return { conversation: existing, created: false };
    }

    const now = nowIso();
    const localConvId = makeLocalId('dm');
    const syncState: SyncState = this.hasRemote ? 'pending_sync' : 'local_only';

    const conv = await this.store.upsertConversation({
      id: localConvId,
      kind: 'dm',
      name: null,
      topic: null,
      created_by_member_id: actingId,
      member_ids: [actingId, peerId],
      last_message_id: null,
      last_message_at: null,
      created_at: now,
      updated_at: now,
      archived_at: null,
      syncState,
      remoteId: null,
    });

    if (this.hasRemote) {
      await this.enqueueRemoteOp({
        kind: 'get_or_create_dm',
        localConversationId: conv.id,
        request,
        idempotencyKey: `dm-${randomUUID()}`,
      });
    }

    this.localHub.publish('conversation.created', {
      type: 'conversation.created',
      conversation: conv,
      actorMemberId: actingId,
      source: 'local',
    });

    return { conversation: conv, created: true };
  }

  public async updateConversation(
    conversationId: ConversationId,
    request: UpdateConversationRequest,
  ): Promise<LocalConversation> {
    await this.ensureOwnerPersisted();
    const conv = await this.store.getConversation(conversationId);
    if (!conv) {
      throw new GianImError({
        code: 'NOT_FOUND',
        message: `Conversation "${conversationId}" not found.`,
      });
    }
    if (conv.kind === 'dm') {
      throw new GianImError({
        code: 'DM_MUTATION_NOT_ALLOWED',
        message: 'Cannot update metadata on a DM conversation.',
      });
    }
    const actingId = request.as_bot_id
      ? await this.store.resolveCanonicalId('member', request.as_bot_id)
      : this.ownerMemberId;
    const now = nowIso();
    const updated = await this.store.upsertConversation({
      ...conv,
      name: request.name !== undefined ? request.name : conv.name,
      topic: request.topic !== undefined ? request.topic : conv.topic,
      updated_at: now,
      syncState: this.hasRemote ? 'pending_sync' : 'local_only',
    });

    this.localHub.publish('conversation.updated', {
      type: 'conversation.updated',
      conversation: updated,
      actorMemberId: actingId,
      change: 'metadata',
      source: 'local',
    });

    if (this.hasRemote) {
      await this.enqueueRemoteOp({
        kind: 'update_conversation',
        conversationId: updated.id,
        request,
      });
    }

    return updated;
  }

  public async addConversationMembers(
    conversationId: ConversationId,
    request: AddConversationMembersRequest,
  ): Promise<{ conversation: LocalConversation; added_member_ids: MemberId[] }> {
    await this.ensureOwnerPersisted();
    const conv = await this.store.getConversation(conversationId);
    if (!conv) {
      throw new GianImError({
        code: 'NOT_FOUND',
        message: `Conversation "${conversationId}" not found.`,
      });
    }
    if (conv.kind === 'dm') {
      throw new GianImError({
        code: 'DM_MUTATION_NOT_ALLOWED',
        message: 'Cannot add members to a DM conversation.',
      });
    }

    const actingId = request.as_bot_id
      ? await this.store.resolveCanonicalId('member', request.as_bot_id)
      : this.ownerMemberId;
    const existingSet = new Set(conv.member_ids);
    const added: MemberId[] = [];
    for (const rawId of request.member_ids) {
      const resolved = await this.store.resolveCanonicalId('member', rawId);
      if (!existingSet.has(resolved)) {
        existingSet.add(resolved);
        added.push(resolved);
      }
    }

    const updated = await this.store.upsertConversation({
      ...conv,
      member_ids: Array.from(existingSet),
      updated_at: nowIso(),
      syncState: this.hasRemote ? 'pending_sync' : 'local_only',
    });

    if (added.length > 0) {
      this.localHub.publish('conversation.updated', {
        type: 'conversation.updated',
        conversation: updated,
        actorMemberId: actingId,
        change: 'member_added',
        addedMemberIds: added,
        source: 'local',
      });
    }

    if (this.hasRemote) {
      await this.enqueueRemoteOp({
        kind: 'add_conversation_members',
        conversationId: updated.id,
        request,
        idempotencyKey: `addmem-${randomUUID()}`,
      });
    }

    return { conversation: updated, added_member_ids: added };
  }

  public async removeConversationMember(
    conversationId: ConversationId,
    memberId: MemberId,
    asBotId?: MemberId,
  ): Promise<{ conversation: LocalConversation; removed_member_id: MemberId }> {
    await this.ensureOwnerPersisted();
    const conv = await this.store.getConversation(conversationId);
    if (!conv) {
      throw new GianImError({
        code: 'NOT_FOUND',
        message: `Conversation "${conversationId}" not found.`,
      });
    }
    if (conv.kind === 'dm') {
      throw new GianImError({
        code: 'DM_MUTATION_NOT_ALLOWED',
        message: 'Cannot remove members from a DM conversation.',
      });
    }

    const actingId = asBotId
      ? await this.store.resolveCanonicalId('member', asBotId)
      : this.ownerMemberId;
    const targetId = await this.store.resolveCanonicalId('member', memberId);

    const updated = await this.store.upsertConversation({
      ...conv,
      member_ids: conv.member_ids.filter((id) => id !== targetId),
      updated_at: nowIso(),
      syncState: this.hasRemote ? 'pending_sync' : 'local_only',
    });

    this.localHub.publish('conversation.updated', {
      type: 'conversation.updated',
      conversation: updated,
      actorMemberId: actingId,
      change: 'member_removed',
      removedMemberId: targetId,
      source: 'local',
    });

    if (this.hasRemote) {
      await this.enqueueRemoteOp({
        kind: 'remove_conversation_member',
        conversationId: updated.id,
        memberId: targetId,
        asBotId,
      });
    }

    return { conversation: updated, removed_member_id: targetId };
  }

  public async getConversation(conversationId: ConversationId): Promise<LocalConversation | null> {
    await this.ensureOwnerPersisted();
    return this.store.getConversation(conversationId);
  }

  public async listConversations(): Promise<LocalConversation[]> {
    await this.ensureOwnerPersisted();
    return this.store.listConversations();
  }

  // -------------------------------------------------------------------------
  // Messages & Location-Aware Dual-Channel Routing
  // -------------------------------------------------------------------------

  /**
   * Sends a message Local-First:
   * 1. Persists immediately to `LocalStore` (zero external network dependency).
   * 2. Evaluates location-aware routing (`local` vs `remote` vs mixed group).
   * 3. Delivers immediately on `LocalImHub` and wakes local `@mention`/DM Bots right away.
   * 4. If a Remote Channel is configured, enqueues an idempotent outbox operation
   *    (`client_msg_id`) and triggers background flush without ever blocking local chat.
   */
  public async sendMessage(
    conversationId: ConversationId,
    input: LocalSendMessageInput,
  ): Promise<LocalSendMessageResult> {
    await this.ensureOwnerPersisted();
    const conv = await this.store.getConversation(conversationId);
    if (!conv) {
      throw new GianImError({
        code: 'NOT_FOUND',
        message: `Conversation "${conversationId}" not found in local store.`,
      });
    }

    const senderId = input.as_bot_id
      ? await this.store.resolveCanonicalId('member', input.as_bot_id)
      : this.ownerMemberId;

    const sender = await this.store.getMember(senderId);
    if (input.as_bot_id) {
      if (!sender || sender.kind !== 'bot') {
        throw new GianImError({
          code: 'BOT_NOT_FOUND',
          message: `Bot "${input.as_bot_id}" not found.`,
        });
      }
      if (sender.status !== 'active') {
        throw new GianImError({
          code: 'BOT_OFFBOARDED',
          message: `Bot "${sender.id}" is offboarded and cannot send messages.`,
        });
      }
      if (sender.locality !== 'local') {
        throw new GianImError({
          code: 'BOT_HOST_MISMATCH',
          message: `Bot "${sender.id}" is hosted remotely and cannot send from this device.`,
        });
      }
    }

    const clientMsgId = input.client_msg_id ?? randomUUID();

    // Local idempotency check before inserting
    const existingByClientId = await this.store.findMessageByClientMsgId(
      conv.id,
      senderId,
      clientMsgId,
    );
    if (existingByClientId) {
      const routing = await this.computeRouting(conv, existingByClientId, false);
      return { message: existingByClientId, routing };
    }

    const resolvedMentions = input.mentions
      ? Array.from(
          new Set(
            await Promise.all(
              input.mentions.map((id) => this.store.resolveCanonicalId('member', id)),
            ),
          ),
        )
      : [];

    const resolvedRootId = input.root_id
      ? await this.store.resolveCanonicalId('message', input.root_id)
      : null;

    const now = nowIso();
    const syncState: SyncState = this.hasRemote ? 'pending_sync' : 'local_only';

    const message = await this.store.upsertMessage({
      id: makeLocalId('msg'),
      conversation_id: conv.id,
      sender_member_id: senderId,
      sender_device_id: this.deviceId,
      client_msg_id: clientMsgId,
      root_id: resolvedRootId,
      body: input.body,
      mentions: resolvedMentions,
      reply_count: 0,
      last_reply_at: null,
      created_at: now,
      syncState,
      remoteId: null,
    });

    // Update bot-to-bot hop loop guard
    const senderKind = sender?.kind ?? 'human';
    const consecutiveBots = this.loopGuard.recordMessage(message, senderKind);

    // Location-aware routing & immediate local bot wake
    const routing = await this.computeRouting(
      conv,
      message,
      this.hasRemote,
      sender,
      consecutiveBots,
    );

    const freshConv = (await this.store.getConversation(conv.id)) ?? conv;

    // Enqueue in remote outbox BEFORE waking local bots so causal FIFO ordering
    // is strictly preserved (triggering message always precedes bot reply in outbox).
    if (this.hasRemote) {
      const wireReq: SendMessageRequest = {
        client_msg_id: clientMsgId,
        body: input.body,
        ...(resolvedRootId !== null ? { root_id: resolvedRootId } : {}),
        ...(resolvedMentions.length > 0 ? { mentions: resolvedMentions } : {}),
        ...(input.as_bot_id ? { as_bot_id: senderId } : {}),
      };
      await this.enqueueRemoteOp({
        kind: 'send_message',
        localMessageId: message.id,
        conversationId: conv.id,
        request: wireReq,
      });
    }

    // Deliver immediately via Local Channel
    this.localHub.publish('message.created', {
      type: 'message.created',
      message,
      conversation: freshConv,
      source: 'local',
      routing,
    });

    // Wake local bots immediately (even when Remote Server is offline or absent!)
    await this.dispatchLocalBotWakes(freshConv, message, sender, consecutiveBots, 'local');

    return { message, routing };
  }

  public async listMessages(
    conversationId: ConversationId,
    params?: ListMessagesParams,
  ): Promise<LocalMessage[]> {
    await this.ensureOwnerPersisted();
    return this.store.listMessages(conversationId, params);
  }

  public async markRead(
    conversationId: ConversationId,
    request: MarkReadRequest,
  ): Promise<ReadCursor> {
    await this.ensureOwnerPersisted();
    const conv = await this.store.getConversation(conversationId);
    if (!conv) {
      throw new GianImError({
        code: 'NOT_FOUND',
        message: `Conversation "${conversationId}" not found.`,
      });
    }
    const actingId = request.as_bot_id
      ? await this.store.resolveCanonicalId('member', request.as_bot_id)
      : this.ownerMemberId;
    const now = nowIso();
    const cursor = await this.store.upsertReadCursor({
      conversation_id: conv.id,
      member_id: actingId,
      last_read_message_id: request.last_read_message_id,
      last_read_at: now,
      updated_at: now,
    });

    this.localHub.publish('read.updated', {
      type: 'read.updated',
      readCursor: cursor,
      source: 'local',
    });

    if (this.hasRemote) {
      await this.enqueueRemoteOp({
        kind: 'mark_read',
        conversationId: conv.id,
        request,
      });
    }

    return cursor;
  }

  // -------------------------------------------------------------------------
  // Internal Routing, Wake, & Outbox Helpers
  // -------------------------------------------------------------------------

  private async ensureOwnerPersisted(): Promise<void> {
    if (this.ownerInitialized) {
      return;
    }
    const existing = await this.store.getMember(this.ownerMemberId);
    if (!existing) {
      const now = nowIso();
      await this.store.upsertMember({
        id: this.ownerMemberId,
        kind: 'human',
        handle: this.ownerHandle,
        display_name: this.ownerDisplayName,
        avatar_url: null,
        status: 'active',
        owner_member_id: null,
        host_device_id: null,
        host_label: null,
        metadata: null,
        created_at: now,
        updated_at: now,
        offboarded_at: null,
        locality: 'local',
        syncState: this.hasRemote ? 'synced' : 'local_only',
        remoteId: this.hasRemote ? this.ownerMemberId : null,
      });
    }
    this.ownerInitialized = true;
  }

  private async enqueueRemoteOp(op: OutboxOperation): Promise<OutboxItem> {
    const now = nowIso();
    const seqStr = String(++this.outboxSeq).padStart(12, '0');
    const item: OutboxItem = {
      id: `outbox_${seqStr}_${randomUUID().slice(0, 8)}`,
      op,
      status: 'pending',
      attempts: 0,
      lastError: null,
      createdAt: now,
      updatedAt: now,
    };
    await this.store.enqueueOutbox(item);
    if (this.bridge && this.bridge.remoteClient.connectionState === 'connected') {
      this.bridge.scheduleFlush();
    }
    return item;
  }

  private async handleIncomingRemoteMessageRouting(
    conv: LocalConversation,
    message: LocalMessage,
  ): Promise<RoutingDecision> {
    const sender = await this.store.getMember(message.sender_member_id);
    const senderKind = sender?.kind ?? 'human';
    const consecutiveBots = this.loopGuard.recordMessage(message, senderKind);
    const routing = await this.computeRouting(conv, message, false, sender, consecutiveBots);
    await this.dispatchLocalBotWakes(conv, message, sender, consecutiveBots, 'remote');
    return routing;
  }

  private async computeRouting(
    conv: LocalConversation,
    message: LocalMessage,
    queuedForRemoteSync: boolean,
    sender?: LocalMember | null,
    consecutiveBotMessages = 0,
  ): Promise<RoutingDecision> {
    const allMembers = await this.store.listMembers();
    const memberById = new Map<MemberId, LocalMember>(allMembers.map((m) => [m.id, m]));

    const localRecipients: MemberId[] = [];
    const remoteRecipients: MemberId[] = [];
    const localBots: LocalMember[] = [];
    const remoteBots: LocalMember[] = [];

    for (const memberId of conv.member_ids) {
      const m = memberById.get(memberId);
      if (m?.kind === 'bot' && m.status === 'active') {
        if (m.locality === 'local') {
          localBots.push(m);
        } else {
          remoteBots.push(m);
        }
      }
      if (memberId === message.sender_member_id) {
        continue;
      }
      if (m?.locality === 'local') {
        localRecipients.push(memberId);
      } else {
        remoteRecipients.push(memberId);
      }
    }

    const localWakeDecisions = evaluateBotWake({
      localBots,
      conversation: conv,
      message,
      sender,
      consecutiveBotMessages,
      maxBotHops: this.loopGuard.limit,
      replyInThreadForTopLevelChannel: this.replyInThreadForTopLevelChannel,
    });

    // Identify remote active bots that would be woken on their remote host device.
    const remoteWakeDecisions = evaluateBotWake({
      localBots: remoteBots,
      conversation: conv,
      message,
      sender,
      consecutiveBotMessages,
      maxBotHops: this.loopGuard.limit,
      replyInThreadForTopLevelChannel: this.replyInThreadForTopLevelChannel,
    });

    let mode: RoutingMode;
    if (localRecipients.length > 0 && remoteRecipients.length > 0) {
      mode = 'dual';
    } else if (remoteRecipients.length > 0) {
      mode = 'remote_only';
    } else {
      mode = 'local_only';
    }

    return {
      mode,
      localRecipients,
      remoteRecipients,
      wokenLocalBots: localWakeDecisions.map((d) => d.bot.id),
      remotePendingBots: remoteWakeDecisions.map((d) => d.bot.id),
      queuedForRemoteSync,
    };
  }

  private async dispatchLocalBotWakes(
    conv: LocalConversation,
    message: LocalMessage,
    sender: LocalMember | null,
    consecutiveBotMessages: number,
    source: 'local' | 'remote',
  ): Promise<void> {
    const localBots = await this.store.listMembers({
      kind: 'bot',
      status: 'active',
      locality: 'local',
    });

    const decisions = evaluateBotWake({
      localBots,
      conversation: conv,
      message,
      sender,
      consecutiveBotMessages,
      maxBotHops: this.loopGuard.limit,
      replyInThreadForTopLevelChannel: this.replyInThreadForTopLevelChannel,
    });

    for (const decision of decisions) {
      this.localHub.publish('bot.wake', {
        type: 'bot.wake',
        decision,
        source,
      });
    }
  }
}
