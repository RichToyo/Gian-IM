import {
  GianImError,
  type ConnectionState,
  type Conversation,
  type DeviceId,
  type ImEvent,
  type Member,
  type MemberId,
  type Message,
  type Unsubscribe,
} from './contract.js';
import type { LocalImHub, RoutingDecision, SyncStatusSnapshot } from './local-hub.js';
import type {
  LocalConversation,
  LocalMember,
  LocalMessage,
  LocalStore,
  MemberLocality,
  OutboxItem,
} from './local-store.js';
import type { RemoteImClient } from './remote-client.js';

export interface RemoteSyncBridgeOptions {
  store: LocalStore;
  localHub: LocalImHub;
  remoteClient: RemoteImClient;
  /** Local human member ID on this device (used to classify self vs remote members). */
  getSelfMemberId: () => MemberId;
  /** Optional callback invoked when a genuinely new remote message arrives (for local Bot wake). */
  onRemoteMessage?: (conversation: LocalConversation, message: LocalMessage) => Promise<RoutingDecision>;
  /** Automatically pull members & conversations upon connecting (default: true). */
  bootstrapOnConnect?: boolean;
  /** Retry interval in ms for flushing pending outbox items when connected (default: 2_000). */
  outboxRetryIntervalMs?: number;
}

/**
 * Bridges the Local-First engine (`LocalStore` + `LocalImHub`) with the persistent
 * Remote Channel (`RemoteImClient`).
 *
 * Responsibilities:
 * 1. Idempotently flushes local Outbox mutations (bots, channels, DMs, members, messages,
 *    read cursors) using `client_msg_id` and `Idempotency-Key` headers with local->remote
 *    ID reconciliation.
 * 2. Merges remote `/v1/ws` & `after_seq` catch-up events into `LocalStore` while
 *    deduplicating locally originated messages by `client_msg_id` and canonical ID.
 * 3. Tracks member locality (`local` vs `remote`) based on `host_device_id === selfDeviceId`.
 */
export class RemoteSyncBridge {
  private readonly store: LocalStore;
  private readonly localHub: LocalImHub;
  private readonly remote: RemoteImClient;
  private readonly getSelfMemberId: () => MemberId;
  private readonly onRemoteMessage:
    | ((conversation: LocalConversation, message: LocalMessage) => Promise<RoutingDecision>)
    | undefined;
  private readonly bootstrapOnConnect: boolean;
  private readonly outboxRetryIntervalMs: number;

  private readonly unsubs: Unsubscribe[] = [];
  private selfDeviceId: DeviceId | null = null;
  private flushing = false;
  private flushScheduled = false;
  private retryTimer: NodeJS.Timeout | null = null;
  private lastSyncedAt: string | null = null;
  private lastError: string | null = null;
  private started = false;

  public constructor(options: RemoteSyncBridgeOptions) {
    this.store = options.store;
    this.localHub = options.localHub;
    this.remote = options.remoteClient;
    this.getSelfMemberId = options.getSelfMemberId;
    this.onRemoteMessage = options.onRemoteMessage;
    this.bootstrapOnConnect = options.bootstrapOnConnect ?? true;
    this.outboxRetryIntervalMs = options.outboxRetryIntervalMs ?? 2_000;
  }

  public get remoteClient(): RemoteImClient {
    return this.remote;
  }

  public get deviceId(): DeviceId | null {
    return this.selfDeviceId;
  }

  public start(): void {
    if (this.started) {
      return;
    }
    this.started = true;

    this.unsubs.push(
      this.remote.on('event', (ev) => {
        void this.handleRemoteEvent(ev);
      }),
    );

    this.unsubs.push(
      this.remote.on('connection', ({ state, error }) => {
        if (error) {
          this.lastError = error.message;
        }
        void this.emitSyncStatus();
        if (state === 'connected') {
          this.lastError = null;
          void this.onRemoteConnected();
        }
      }),
    );

    this.unsubs.push(
      this.remote.on('error', (err) => {
        this.lastError = err.message;
        void this.emitSyncStatus();
      }),
    );
  }

  public async stop(): Promise<void> {
    this.started = false;
    if (this.retryTimer) {
      clearTimeout(this.retryTimer);
      this.retryTimer = null;
    }
    for (const unsub of this.unsubs.splice(0)) {
      unsub();
    }
    await this.remote.disconnect();
    await this.emitSyncStatus();
  }

  /**
   * Attempts to connect the Remote Channel. If credentials are not enrolled yet or
   * the remote server is unreachable, records status and returns `false` instead of
   * blocking local operations.
   */
  public async tryConnect(): Promise<boolean> {
    this.start();
    const creds = await this.remote.getStoredCredentials();
    if (!creds) {
      await this.emitSyncStatus();
      return false;
    }
    this.selfDeviceId = creds.device_id;

    try {
      const lastSeq = await this.store.loadLastSeq();
      await this.remote.connect({ after_seq: lastSeq });
      return true;
    } catch (err) {
      this.lastError = err instanceof Error ? err.message : String(err);
      await this.emitSyncStatus();
      return false;
    }
  }

  public async refreshIdentityFromCredentials(): Promise<void> {
    const creds = await this.remote.getStoredCredentials();
    if (creds) {
      this.selfDeviceId = creds.device_id;
    }
  }

  /** Pulls members and conversations from the remote server and merges into `LocalStore`. */
  public async pullRemoteState(): Promise<void> {
    await this.refreshIdentityFromCredentials();
    const [{ members }, { conversations }] = await Promise.all([
      this.remote.listMembers(),
      this.remote.listConversations(),
    ]);

    for (const m of members) {
      await this.mergeRemoteMember(m);
    }
    for (const summary of conversations) {
      await this.mergeRemoteConversation(summary.conversation);
      if (summary.last_message) {
        await this.mergeRemoteMessage(summary.last_message, undefined, false);
      }
      if (summary.read_cursor) {
        await this.store.upsertReadCursor(summary.read_cursor);
      }
    }
    this.lastSyncedAt = new Date().toISOString();
    await this.emitSyncStatus();
  }

  /** Triggers an asynchronous outbox flush without throwing to callers. */
  public scheduleFlush(): void {
    if (this.flushing) {
      this.flushScheduled = true;
      return;
    }
    void this.flushOutbox();
  }

  /**
   * Flushes pending outbox items FIFO against the remote server.
   * Safe to call repeatedly: uses `client_msg_id` and `Idempotency-Key` headers.
   */
  public async flushOutbox(): Promise<{ flushed: number; remaining: number; failed: number }> {
    if (this.flushing) {
      this.flushScheduled = true;
      const pending = await this.store.listOutbox(['pending', 'in_flight']);
      const failed = await this.store.listOutbox(['failed']);
      return { flushed: 0, remaining: pending.length, failed: failed.length };
    }

    const creds = await this.remote.getStoredCredentials();
    if (!creds) {
      const pending = await this.store.listOutbox(['pending', 'in_flight']);
      const failed = await this.store.listOutbox(['failed']);
      return { flushed: 0, remaining: pending.length, failed: failed.length };
    }
    this.selfDeviceId = creds.device_id;

    this.flushing = true;
    let flushed = 0;

    try {
      const items = await this.store.listOutbox(['pending']);
      for (const item of items) {
        const now = new Date().toISOString();
        await this.store.updateOutboxItem(item.id, {
          status: 'in_flight',
          attempts: item.attempts + 1,
          updatedAt: now,
        });

        try {
          await this.executeOutboxItem(item);
          await this.store.removeOutboxItem(item.id);
          flushed++;
          this.lastSyncedAt = new Date().toISOString();
          this.lastError = null;
        } catch (err) {
          const message = err instanceof Error ? err.message : String(err);
          this.lastError = message;
          const retryable = isRetryableOutboxError(err);
          await this.store.updateOutboxItem(item.id, {
            status: retryable ? 'pending' : 'failed',
            lastError: message,
            updatedAt: new Date().toISOString(),
          });
          if (!retryable) {
            await this.markFailedEntityForOutboxItem(item);
          } else {
            // Stop FIFO flush on transient network/server outage so ordering is preserved.
            this.scheduleRetryTimer();
            break;
          }
        }
      }
    } finally {
      this.flushing = false;
      await this.emitSyncStatus();
      if (this.flushScheduled) {
        this.flushScheduled = false;
        void this.flushOutbox();
      }
    }

    const remaining = (await this.store.listOutbox(['pending', 'in_flight'])).length;
    const failed = (await this.store.listOutbox(['failed'])).length;
    return { flushed, remaining, failed };
  }

  public async getSyncStatus(): Promise<SyncStatusSnapshot> {
    const pending = await this.store.listOutbox(['pending', 'in_flight']);
    const failed = await this.store.listOutbox(['failed']);
    const state: ConnectionState = this.remote.connectionState;
    return {
      remoteConfigured: true,
      remoteState: state,
      pendingOutboxCount: pending.length,
      failedOutboxCount: failed.length,
      lastSyncedAt: this.lastSyncedAt,
      lastError: this.lastError,
    };
  }

  private async emitSyncStatus(): Promise<void> {
    const status = await this.getSyncStatus();
    this.localHub.publish('sync.status', {
      type: 'sync.status',
      status,
    });
  }

  private scheduleRetryTimer(): void {
    if (this.retryTimer || !this.started) {
      return;
    }
    this.retryTimer = setTimeout(() => {
      this.retryTimer = null;
      if (this.started && this.remote.connectionState === 'connected') {
        void this.flushOutbox();
      }
    }, this.outboxRetryIntervalMs);
  }

  private async onRemoteConnected(): Promise<void> {
    try {
      await this.refreshIdentityFromCredentials();
      if (this.bootstrapOnConnect) {
        await this.pullRemoteState();
      }
      await this.flushOutbox();
    } catch (err) {
      this.lastError = err instanceof Error ? err.message : String(err);
      await this.emitSyncStatus();
    }
  }

  private async executeOutboxItem(item: OutboxItem): Promise<void> {
    const op = item.op;
    switch (op.kind) {
      case 'onboard_bot': {
        const res = await this.remote.onboardBot(op.request, {
          idempotencyKey: op.idempotencyKey,
        });
        await this.store.reconcileBotId(op.localBotId, res.bot);
        return;
      }
      case 'offboard_bot': {
        const botId = await this.store.resolveCanonicalId('member', op.botId);
        const res = await this.remote.offboardBot(botId);
        await this.mergeRemoteMember(res.bot);
        return;
      }
      case 'create_channel': {
        const resolvedMemberIds = op.request.member_ids
          ? await Promise.all(
              op.request.member_ids.map((id) => this.store.resolveCanonicalId('member', id)),
            )
          : undefined;
        const resolvedAsBot = op.request.as_bot_id
          ? await this.store.resolveCanonicalId('member', op.request.as_bot_id)
          : undefined;
        const res = await this.remote.createChannel(
          {
            ...op.request,
            ...(resolvedMemberIds !== undefined ? { member_ids: resolvedMemberIds } : {}),
            ...(resolvedAsBot !== undefined ? { as_bot_id: resolvedAsBot } : {}),
          },
          { idempotencyKey: op.idempotencyKey },
        );
        await this.store.reconcileConversationId(op.localConversationId, res.conversation);
        return;
      }
      case 'get_or_create_dm': {
        const peerId = await this.store.resolveCanonicalId('member', op.request.peer_member_id);
        const resolvedAsBot = op.request.as_bot_id
          ? await this.store.resolveCanonicalId('member', op.request.as_bot_id)
          : undefined;
        const res = await this.remote.getOrCreateDm(
          {
            peer_member_id: peerId,
            ...(resolvedAsBot !== undefined ? { as_bot_id: resolvedAsBot } : {}),
          },
          { idempotencyKey: op.idempotencyKey },
        );
        await this.store.reconcileConversationId(op.localConversationId, res.conversation);
        return;
      }
      case 'update_conversation': {
        const convId = await this.store.resolveCanonicalId('conversation', op.conversationId);
        const resolvedAsBot = op.request.as_bot_id
          ? await this.store.resolveCanonicalId('member', op.request.as_bot_id)
          : undefined;
        const res = await this.remote.updateConversation(convId, {
          ...op.request,
          ...(resolvedAsBot !== undefined ? { as_bot_id: resolvedAsBot } : {}),
        });
        await this.mergeRemoteConversation(res.conversation);
        return;
      }
      case 'add_conversation_members': {
        const convId = await this.store.resolveCanonicalId('conversation', op.conversationId);
        const memberIds = await Promise.all(
          op.request.member_ids.map((id) => this.store.resolveCanonicalId('member', id)),
        );
        const resolvedAsBot = op.request.as_bot_id
          ? await this.store.resolveCanonicalId('member', op.request.as_bot_id)
          : undefined;
        const res = await this.remote.addConversationMembers(
          convId,
          {
            member_ids: memberIds,
            ...(resolvedAsBot !== undefined ? { as_bot_id: resolvedAsBot } : {}),
          },
          { idempotencyKey: op.idempotencyKey },
        );
        await this.mergeRemoteConversation(res.conversation);
        return;
      }
      case 'remove_conversation_member': {
        const convId = await this.store.resolveCanonicalId('conversation', op.conversationId);
        const memberId = await this.store.resolveCanonicalId('member', op.memberId);
        const resolvedAsBot = op.asBotId
          ? await this.store.resolveCanonicalId('member', op.asBotId)
          : undefined;
        const res = await this.remote.removeConversationMember(
          convId,
          memberId,
          resolvedAsBot ? { as_bot_id: resolvedAsBot } : undefined,
        );
        await this.mergeRemoteConversation(res.conversation);
        return;
      }
      case 'send_message': {
        const convId = await this.store.resolveCanonicalId('conversation', op.conversationId);
        const resolvedAsBot = op.request.as_bot_id
          ? await this.store.resolveCanonicalId('member', op.request.as_bot_id)
          : undefined;
        const resolvedRootId = op.request.root_id
          ? await this.store.resolveCanonicalId('message', op.request.root_id)
          : op.request.root_id;
        const resolvedMentions = op.request.mentions
          ? await Promise.all(
              op.request.mentions.map((id) => this.store.resolveCanonicalId('member', id)),
            )
          : undefined;

        const res = await this.remote.sendMessage(convId, {
          client_msg_id: op.request.client_msg_id,
          body: op.request.body,
          ...(resolvedRootId !== undefined ? { root_id: resolvedRootId } : {}),
          ...(resolvedMentions !== undefined ? { mentions: resolvedMentions } : {}),
          ...(resolvedAsBot !== undefined ? { as_bot_id: resolvedAsBot } : {}),
        });
        await this.store.reconcileMessageId(op.localMessageId, res.message);
        return;
      }
      case 'mark_read': {
        const convId = await this.store.resolveCanonicalId('conversation', op.conversationId);
        const msgId = await this.store.resolveCanonicalId(
          'message',
          op.request.last_read_message_id,
        );
        const resolvedAsBot = op.request.as_bot_id
          ? await this.store.resolveCanonicalId('member', op.request.as_bot_id)
          : undefined;
        const res = await this.remote.markRead(convId, {
          last_read_message_id: msgId,
          ...(resolvedAsBot !== undefined ? { as_bot_id: resolvedAsBot } : {}),
        });
        await this.store.upsertReadCursor(res.read_cursor);
        return;
      }
    }
  }

  private async markFailedEntityForOutboxItem(item: OutboxItem): Promise<void> {
    if (item.op.kind === 'send_message') {
      const existing = await this.store.getMessage(item.op.localMessageId);
      if (existing && existing.syncState !== 'synced') {
        await this.store.upsertMessage({ ...existing, syncState: 'failed' });
      }
    }
  }

  // -------------------------------------------------------------------------
  // Remote -> Local Event Merge & Deduplication
  // -------------------------------------------------------------------------

  private async handleRemoteEvent(ev: ImEvent): Promise<void> {
    await this.store.saveLastSeq(ev.seq);

    switch (ev.type) {
      case 'member.updated': {
        const merged = await this.mergeRemoteMember(ev.payload.member);
        this.localHub.publish('member.updated', {
          type: 'member.updated',
          member: merged,
          reason: ev.payload.reason,
          source: 'remote',
        });
        return;
      }
      case 'conversation.created': {
        const merged = await this.mergeRemoteConversation(ev.payload.conversation);
        this.localHub.publish('conversation.created', {
          type: 'conversation.created',
          conversation: merged,
          actorMemberId: ev.payload.actor_member_id,
          source: 'remote',
        });
        return;
      }
      case 'conversation.updated': {
        const merged = await this.mergeRemoteConversation(ev.payload.conversation);
        this.localHub.publish('conversation.updated', {
          type: 'conversation.updated',
          conversation: merged,
          actorMemberId: ev.payload.actor_member_id,
          change: ev.payload.change,
          source: 'remote',
          ...(ev.payload.added_member_ids
            ? { addedMemberIds: ev.payload.added_member_ids }
            : {}),
          ...(ev.payload.removed_member_id
            ? { removedMemberId: ev.payload.removed_member_id }
            : {}),
        });
        return;
      }
      case 'read.updated': {
        const rc = await this.store.upsertReadCursor(ev.payload.read_cursor);
        this.localHub.publish('read.updated', {
          type: 'read.updated',
          readCursor: rc,
          source: 'remote',
        });
        return;
      }
      case 'message.created': {
        await this.mergeRemoteMessage(ev.payload.message, ev.seq, true);
        return;
      }
    }
  }

  private classifyMemberLocality(member: Member, existing: LocalMember | null): MemberLocality {
    if (member.kind === 'bot') {
      if (this.selfDeviceId && member.host_device_id === this.selfDeviceId) {
        return 'local';
      }
      if (member.host_device_id && this.selfDeviceId && member.host_device_id !== this.selfDeviceId) {
        return 'remote';
      }
      return existing?.locality ?? 'remote';
    }
    if (member.id === this.getSelfMemberId()) {
      return 'local';
    }
    return existing?.locality ?? 'remote';
  }

  private async mergeRemoteMember(member: Member): Promise<LocalMember> {
    const existing = await this.store.getMember(member.id);
    const locality = this.classifyMemberLocality(member, existing);
    return this.store.upsertMember({
      ...member,
      locality,
      syncState: 'synced',
      remoteId: member.id,
    });
  }

  private async mergeRemoteConversation(conv: Conversation): Promise<LocalConversation> {
    const existing = await this.store.getConversation(conv.id);
    return this.store.upsertConversation({
      ...conv,
      last_message_id: conv.last_message_id ?? existing?.last_message_id ?? null,
      last_message_at: conv.last_message_at ?? existing?.last_message_at ?? null,
      syncState: 'synced',
      remoteId: conv.id,
    });
  }

  private async mergeRemoteMessage(
    msg: Message,
    serverSeq: number | undefined,
    emitIfNew: boolean,
  ): Promise<{ message: LocalMessage; deduplicated: boolean }> {
    // 1. Deduplicate by canonical message ID first.
    const byId = await this.store.getMessage(msg.id);
    if (byId) {
      const updated = await this.store.upsertMessage({
        ...msg,
        syncState: 'synced',
        remoteId: msg.id,
        ...(serverSeq !== undefined
          ? { serverSeq }
          : byId.serverSeq !== undefined
            ? { serverSeq: byId.serverSeq }
            : {}),
      });
      return { message: updated, deduplicated: true };
    }

    // 2. Deduplicate locally originated messages by (conversation_id, sender_member_id, client_msg_id).
    const byClientId = await this.store.findMessageByClientMsgId(
      msg.conversation_id,
      msg.sender_member_id,
      msg.client_msg_id,
    );
    if (byClientId) {
      const reconciled = await this.store.reconcileMessageId(byClientId.id, msg, serverSeq);
      return { message: reconciled, deduplicated: true };
    }

    // 3. Brand-new remote message: ensure conversation exists locally (fetch if missing).
    let conv = await this.store.getConversation(msg.conversation_id);
    if (!conv) {
      try {
        const fetched = await this.remote.getConversation(msg.conversation_id);
        conv = await this.mergeRemoteConversation(fetched.conversation);
      } catch {
        // Construct a minimal placeholder if conversation fetch fails mid-disconnect.
        conv = await this.store.upsertConversation({
          id: msg.conversation_id,
          kind: 'channel',
          name: null,
          topic: null,
          created_by_member_id: msg.sender_member_id,
          member_ids: [msg.sender_member_id],
          last_message_id: msg.id,
          last_message_at: msg.created_at,
          created_at: msg.created_at,
          updated_at: msg.created_at,
          archived_at: null,
          syncState: 'synced',
          remoteId: msg.conversation_id,
        });
      }
    }

    const stored = await this.store.upsertMessage({
      ...msg,
      syncState: 'synced',
      remoteId: msg.id,
      ...(serverSeq !== undefined ? { serverSeq } : {}),
    });

    if (emitIfNew) {
      let routing: RoutingDecision = {
        mode: 'remote_only',
        localRecipients: [],
        remoteRecipients: [],
        wokenLocalBots: [],
        remotePendingBots: [],
        queuedForRemoteSync: false,
      };
      if (this.onRemoteMessage) {
        routing = await this.onRemoteMessage(conv, stored);
      }
      this.localHub.publish('message.created', {
        type: 'message.created',
        message: stored,
        conversation: conv,
        source: 'remote',
        routing,
      });
    }

    return { message: stored, deduplicated: false };
  }
}

function isRetryableOutboxError(err: unknown): boolean {
  if (err instanceof GianImError) {
    return err.retryable;
  }
  return true;
}
