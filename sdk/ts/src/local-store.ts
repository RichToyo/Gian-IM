import type {
  AddConversationMembersRequest,
  ClientMessageId,
  Conversation,
  ConversationId,
  CreateChannelRequest,
  GetOrCreateDmRequest,
  GianImCursorStore,
  IsoTimestamp,
  ListMembersParams,
  ListMessagesParams,
  MarkReadRequest,
  Member,
  MemberId,
  Message,
  MessageId,
  OnboardBotRequest,
  ReadCursor,
  SendMessageRequest,
  UpdateConversationRequest,
} from './contract.js';

/** Whether a member (bot or human) is hosted/present on this local device or on a remote host. */
export type MemberLocality = 'local' | 'remote';

/** Local-first synchronization status for persisted entities and messages. */
export type SyncState = 'local_only' | 'pending_sync' | 'synced' | 'failed';

export interface LocalMember extends Member {
  locality: MemberLocality;
  syncState: SyncState;
  remoteId: MemberId | null;
}

export interface LocalConversation extends Conversation {
  syncState: SyncState;
  remoteId: ConversationId | null;
}

export interface LocalMessage extends Message {
  syncState: SyncState;
  remoteId: MessageId | null;
  serverSeq?: number;
}

export type OutboxOperation =
  | {
      kind: 'onboard_bot';
      localBotId: MemberId;
      request: OnboardBotRequest;
      idempotencyKey: string;
    }
  | {
      kind: 'offboard_bot';
      botId: MemberId;
    }
  | {
      kind: 'create_channel';
      localConversationId: ConversationId;
      request: CreateChannelRequest;
      idempotencyKey: string;
    }
  | {
      kind: 'get_or_create_dm';
      localConversationId: ConversationId;
      request: GetOrCreateDmRequest;
      idempotencyKey: string;
    }
  | {
      kind: 'update_conversation';
      conversationId: ConversationId;
      request: UpdateConversationRequest;
    }
  | {
      kind: 'add_conversation_members';
      conversationId: ConversationId;
      request: AddConversationMembersRequest;
      idempotencyKey: string;
    }
  | {
      kind: 'remove_conversation_member';
      conversationId: ConversationId;
      memberId: MemberId;
      asBotId?: MemberId;
    }
  | {
      kind: 'send_message';
      localMessageId: MessageId;
      conversationId: ConversationId;
      request: SendMessageRequest;
    }
  | {
      kind: 'mark_read';
      conversationId: ConversationId;
      request: MarkReadRequest;
    };

export type OutboxItemStatus = 'pending' | 'in_flight' | 'failed';

export interface OutboxItem {
  id: string;
  op: OutboxOperation;
  status: OutboxItemStatus;
  attempts: number;
  lastError: string | null;
  createdAt: IsoTimestamp;
  updatedAt: IsoTimestamp;
}

export type LocalStoreEntityType = 'member' | 'conversation' | 'message';

/**
 * Pluggable persistence abstraction for the Local-First Dual-Channel Engine.
 * All operations are async so Gian Host can implement a SQLite-backed store
 * while tests and embedded runtimes use `MemoryLocalStore`.
 */
export interface LocalStore extends GianImCursorStore {
  // -- Members --
  upsertMember(member: LocalMember): Promise<LocalMember>;
  getMember(memberId: MemberId): Promise<LocalMember | null>;
  listMembers(filter?: ListMembersParams & { locality?: MemberLocality }): Promise<LocalMember[]>;

  // -- Conversations --
  upsertConversation(conversation: LocalConversation): Promise<LocalConversation>;
  getConversation(conversationId: ConversationId): Promise<LocalConversation | null>;
  findDmConversation(memberA: MemberId, memberB: MemberId): Promise<LocalConversation | null>;
  listConversations(): Promise<LocalConversation[]>;

  // -- Messages --
  upsertMessage(message: LocalMessage): Promise<LocalMessage>;
  getMessage(messageId: MessageId): Promise<LocalMessage | null>;
  findMessageByClientMsgId(
    conversationId: ConversationId,
    senderMemberId: MemberId,
    clientMsgId: ClientMessageId,
  ): Promise<LocalMessage | null>;
  listMessages(conversationId: ConversationId, params?: ListMessagesParams): Promise<LocalMessage[]>;

  // -- Read Cursors --
  upsertReadCursor(cursor: ReadCursor): Promise<ReadCursor>;
  getReadCursor(conversationId: ConversationId, memberId: MemberId): Promise<ReadCursor | null>;
  listReadCursors(conversationId: ConversationId): Promise<ReadCursor[]>;

  // -- Local-to-Remote ID Reconciliation --
  resolveCanonicalId(entityType: LocalStoreEntityType, id: string): Promise<string>;
  reconcileBotId(localBotId: MemberId, remoteBot: Member): Promise<LocalMember>;
  reconcileConversationId(
    localConversationId: ConversationId,
    remoteConversation: Conversation,
  ): Promise<LocalConversation>;
  reconcileMessageId(
    localMessageId: MessageId,
    remoteMessage: Message,
    serverSeq?: number,
  ): Promise<LocalMessage>;

  // -- Sync Outbox --
  enqueueOutbox(item: OutboxItem): Promise<OutboxItem>;
  listOutbox(statuses?: OutboxItemStatus[]): Promise<OutboxItem[]>;
  updateOutboxItem(
    id: string,
    patch: Partial<Pick<OutboxItem, 'status' | 'attempts' | 'lastError' | 'updatedAt'>>,
  ): Promise<OutboxItem | null>;
  removeOutboxItem(id: string): Promise<void>;
}

function cloneMember(m: LocalMember): LocalMember {
  return {
    ...m,
    metadata: m.metadata ? { ...m.metadata } : null,
  };
}

function cloneConversation(c: LocalConversation): LocalConversation {
  return {
    ...c,
    member_ids: [...c.member_ids],
  };
}

function cloneMessage(m: LocalMessage): LocalMessage {
  return {
    ...m,
    mentions: [...m.mentions],
  };
}

function cloneOutboxItem(item: OutboxItem): OutboxItem {
  return {
    ...item,
    op: structuredClone(item.op),
  };
}

function makeDmPairKey(a: MemberId, b: MemberId): string {
  return a < b ? `${a}:${b}` : `${b}:${a}`;
}

export interface MemoryLocalStoreSnapshot {
  members: LocalMember[];
  conversations: LocalConversation[];
  messages: LocalMessage[];
  readCursors: ReadCursor[];
  outbox: OutboxItem[];
  lastRemoteSeq: number;
}

/**
 * Built-in in-memory `LocalStore` for unit tests, E2E suites, and lightweight embedding.
 * Supports snapshot export for inspection or persistence hooks.
 */
export class MemoryLocalStore implements LocalStore {
  private readonly members = new Map<MemberId, LocalMember>();
  private readonly conversations = new Map<ConversationId, LocalConversation>();
  private readonly messages = new Map<MessageId, LocalMessage>();
  private readonly readCursors = new Map<string, ReadCursor>(); // convId|memberId
  private readonly outbox = new Map<string, OutboxItem>();
  private readonly idAliases = new Map<string, string>(); // `${type}|${localId}` -> canonicalId
  private lastSeq = 0;

  public async loadLastSeq(): Promise<number> {
    return this.lastSeq;
  }

  public async saveLastSeq(seq: number): Promise<void> {
    if (Number.isFinite(seq) && seq > this.lastSeq) {
      this.lastSeq = Math.floor(seq);
    }
  }

  private aliasKey(type: LocalStoreEntityType, id: string): string {
    return `${type}|${id}`;
  }

  public async resolveCanonicalId(entityType: LocalStoreEntityType, id: string): Promise<string> {
    let cur = id;
    const seen = new Set<string>();
    while (this.idAliases.has(this.aliasKey(entityType, cur)) && !seen.has(cur)) {
      seen.add(cur);
      cur = this.idAliases.get(this.aliasKey(entityType, cur))!;
    }
    return cur;
  }

  private resolveSync(entityType: LocalStoreEntityType, id: string): string {
    let cur = id;
    const seen = new Set<string>();
    while (this.idAliases.has(this.aliasKey(entityType, cur)) && !seen.has(cur)) {
      seen.add(cur);
      cur = this.idAliases.get(this.aliasKey(entityType, cur))!;
    }
    return cur;
  }

  // -- Members --

  public async upsertMember(member: LocalMember): Promise<LocalMember> {
    const canonicalId = this.resolveSync('member', member.id);
    const stored = cloneMember({ ...member, id: canonicalId });
    this.members.set(canonicalId, stored);
    return cloneMember(stored);
  }

  public async getMember(memberId: MemberId): Promise<LocalMember | null> {
    const canonicalId = this.resolveSync('member', memberId);
    const m = this.members.get(canonicalId);
    return m ? cloneMember(m) : null;
  }

  public async listMembers(
    filter?: ListMembersParams & { locality?: MemberLocality },
  ): Promise<LocalMember[]> {
    const result: LocalMember[] = [];
    for (const m of this.members.values()) {
      if (filter?.kind && m.kind !== filter.kind) continue;
      if (filter?.status && m.status !== filter.status) continue;
      if (filter?.host_device_id && m.host_device_id !== filter.host_device_id) continue;
      if (filter?.locality && m.locality !== filter.locality) continue;
      result.push(cloneMember(m));
    }
    result.sort((a, b) => a.created_at.localeCompare(b.created_at) || a.id.localeCompare(b.id));
    return result;
  }

  // -- Conversations --

  public async upsertConversation(conversation: LocalConversation): Promise<LocalConversation> {
    const canonicalId = this.resolveSync('conversation', conversation.id);
    const normalizedMemberIds = Array.from(
      new Set(conversation.member_ids.map((id) => this.resolveSync('member', id))),
    );
    const stored = cloneConversation({
      ...conversation,
      id: canonicalId,
      created_by_member_id: this.resolveSync('member', conversation.created_by_member_id),
      member_ids: normalizedMemberIds,
      last_message_id: conversation.last_message_id
        ? this.resolveSync('message', conversation.last_message_id)
        : null,
    });
    this.conversations.set(canonicalId, stored);
    return cloneConversation(stored);
  }

  public async getConversation(conversationId: ConversationId): Promise<LocalConversation | null> {
    const canonicalId = this.resolveSync('conversation', conversationId);
    const c = this.conversations.get(canonicalId);
    return c ? cloneConversation(c) : null;
  }

  public async findDmConversation(
    memberA: MemberId,
    memberB: MemberId,
  ): Promise<LocalConversation | null> {
    const canonA = this.resolveSync('member', memberA);
    const canonB = this.resolveSync('member', memberB);
    const targetKey = makeDmPairKey(canonA, canonB);
    for (const c of this.conversations.values()) {
      if (c.kind !== 'dm' || c.member_ids.length !== 2) continue;
      const key = makeDmPairKey(c.member_ids[0]!, c.member_ids[1]!);
      if (key === targetKey) {
        return cloneConversation(c);
      }
    }
    return null;
  }

  public async listConversations(): Promise<LocalConversation[]> {
    const list = Array.from(this.conversations.values()).map(cloneConversation);
    list.sort((a, b) => {
      const aTs = a.last_message_at ?? a.created_at;
      const bTs = b.last_message_at ?? b.created_at;
      const cmp = bTs.localeCompare(aTs);
      return cmp !== 0 ? cmp : b.id.localeCompare(a.id);
    });
    return list;
  }

  // -- Messages --

  public async upsertMessage(message: LocalMessage): Promise<LocalMessage> {
    const canonicalId = this.resolveSync('message', message.id);
    const convId = this.resolveSync('conversation', message.conversation_id);
    const senderId = this.resolveSync('member', message.sender_member_id);
    const rootId = message.root_id ? this.resolveSync('message', message.root_id) : null;
    const mentions = Array.from(
      new Set(message.mentions.map((id) => this.resolveSync('member', id))),
    );

    const isNew = !this.messages.has(canonicalId);
    const stored = cloneMessage({
      ...message,
      id: canonicalId,
      conversation_id: convId,
      sender_member_id: senderId,
      root_id: rootId,
      mentions,
    });
    this.messages.set(canonicalId, stored);

    // Update parent thread reply counters & conversation last_message pointers for new messages.
    if (isNew) {
      if (rootId) {
        const parent = this.messages.get(rootId);
        if (parent) {
          parent.reply_count += 1;
          if (!parent.last_reply_at || stored.created_at > parent.last_reply_at) {
            parent.last_reply_at = stored.created_at;
          }
        }
      }
      const conv = this.conversations.get(convId);
      if (conv) {
        if (!conv.last_message_at || stored.created_at >= conv.last_message_at) {
          conv.last_message_id = stored.id;
          conv.last_message_at = stored.created_at;
          conv.updated_at = stored.created_at;
        }
      }
    }

    return cloneMessage(stored);
  }

  public async getMessage(messageId: MessageId): Promise<LocalMessage | null> {
    const canonicalId = this.resolveSync('message', messageId);
    const m = this.messages.get(canonicalId);
    return m ? cloneMessage(m) : null;
  }

  public async findMessageByClientMsgId(
    conversationId: ConversationId,
    senderMemberId: MemberId,
    clientMsgId: ClientMessageId,
  ): Promise<LocalMessage | null> {
    const convId = this.resolveSync('conversation', conversationId);
    const senderId = this.resolveSync('member', senderMemberId);
    for (const m of this.messages.values()) {
      if (
        m.conversation_id === convId &&
        m.sender_member_id === senderId &&
        m.client_msg_id === clientMsgId
      ) {
        return cloneMessage(m);
      }
    }
    return null;
  }

  public async listMessages(
    conversationId: ConversationId,
    params?: ListMessagesParams,
  ): Promise<LocalMessage[]> {
    const convId = this.resolveSync('conversation', conversationId);
    const rootId = params?.root_id ? this.resolveSync('message', params.root_id) : null;
    const all = Array.from(this.messages.values())
      .filter((m) => m.conversation_id === convId && m.root_id === rootId)
      .sort((a, b) => a.created_at.localeCompare(b.created_at) || a.id.localeCompare(b.id));

    let filtered = all;
    if (params?.before_id) {
      const targetId = this.resolveSync('message', params.before_id);
      const idx = filtered.findIndex((m) => m.id === targetId);
      if (idx >= 0) {
        filtered = filtered.slice(0, idx);
      }
    } else if (params?.after_id) {
      const targetId = this.resolveSync('message', params.after_id);
      const idx = filtered.findIndex((m) => m.id === targetId);
      if (idx >= 0) {
        filtered = filtered.slice(idx + 1);
      }
    }

    const limit = params?.limit ?? 50;
    if (params?.after_id) {
      return filtered.slice(0, limit).map(cloneMessage);
    }
    return filtered.slice(Math.max(0, filtered.length - limit)).map(cloneMessage);
  }

  // -- Read Cursors --

  public async upsertReadCursor(cursor: ReadCursor): Promise<ReadCursor> {
    const convId = this.resolveSync('conversation', cursor.conversation_id);
    const memberId = this.resolveSync('member', cursor.member_id);
    const normalized: ReadCursor = {
      ...cursor,
      conversation_id: convId,
      member_id: memberId,
      last_read_message_id: cursor.last_read_message_id
        ? this.resolveSync('message', cursor.last_read_message_id)
        : null,
    };
    this.readCursors.set(`${convId}|${memberId}`, normalized);
    return { ...normalized };
  }

  public async getReadCursor(
    conversationId: ConversationId,
    memberId: MemberId,
  ): Promise<ReadCursor | null> {
    const convId = this.resolveSync('conversation', conversationId);
    const mId = this.resolveSync('member', memberId);
    const rc = this.readCursors.get(`${convId}|${mId}`);
    return rc ? { ...rc } : null;
  }

  public async listReadCursors(conversationId: ConversationId): Promise<ReadCursor[]> {
    const convId = this.resolveSync('conversation', conversationId);
    const out: ReadCursor[] = [];
    for (const rc of this.readCursors.values()) {
      if (rc.conversation_id === convId) {
        out.push({ ...rc });
      }
    }
    return out;
  }

  // -- Local-to-Remote ID Reconciliation --

  public async reconcileBotId(localBotId: MemberId, remoteBot: Member): Promise<LocalMember> {
    const prevId = this.resolveSync('member', localBotId);
    const existing = this.members.get(prevId);
    const updated: LocalMember = {
      ...remoteBot,
      locality: existing?.locality ?? 'local',
      syncState: 'synced',
      remoteId: remoteBot.id,
    };

    if (prevId !== remoteBot.id) {
      this.idAliases.set(this.aliasKey('member', localBotId), remoteBot.id);
      this.idAliases.set(this.aliasKey('member', prevId), remoteBot.id);
      this.members.delete(prevId);

      // Rewrite references in conversations, messages, and read cursors.
      for (const conv of this.conversations.values()) {
        if (conv.created_by_member_id === prevId) {
          conv.created_by_member_id = remoteBot.id;
        }
        conv.member_ids = Array.from(
          new Set(conv.member_ids.map((id) => (id === prevId ? remoteBot.id : id))),
        );
      }
      for (const msg of this.messages.values()) {
        if (msg.sender_member_id === prevId) {
          msg.sender_member_id = remoteBot.id;
        }
        msg.mentions = Array.from(
          new Set(msg.mentions.map((id) => (id === prevId ? remoteBot.id : id))),
        );
      }
      for (const [key, rc] of Array.from(this.readCursors.entries())) {
        if (rc.member_id === prevId) {
          this.readCursors.delete(key);
          const next = { ...rc, member_id: remoteBot.id };
          this.readCursors.set(`${next.conversation_id}|${next.member_id}`, next);
        }
      }
    }

    this.members.set(remoteBot.id, cloneMember(updated));
    return cloneMember(updated);
  }

  public async reconcileConversationId(
    localConversationId: ConversationId,
    remoteConversation: Conversation,
  ): Promise<LocalConversation> {
    const prevId = this.resolveSync('conversation', localConversationId);
    const existing = this.conversations.get(prevId);

    const merged: LocalConversation = {
      ...remoteConversation,
      last_message_id: existing?.last_message_id ?? remoteConversation.last_message_id,
      last_message_at: existing?.last_message_at ?? remoteConversation.last_message_at,
      syncState: 'synced',
      remoteId: remoteConversation.id,
    };

    if (prevId !== remoteConversation.id) {
      this.idAliases.set(this.aliasKey('conversation', localConversationId), remoteConversation.id);
      this.idAliases.set(this.aliasKey('conversation', prevId), remoteConversation.id);
      this.conversations.delete(prevId);

      for (const msg of this.messages.values()) {
        if (msg.conversation_id === prevId) {
          msg.conversation_id = remoteConversation.id;
        }
      }
      for (const [key, rc] of Array.from(this.readCursors.entries())) {
        if (rc.conversation_id === prevId) {
          this.readCursors.delete(key);
          const next = { ...rc, conversation_id: remoteConversation.id };
          this.readCursors.set(`${next.conversation_id}|${next.member_id}`, next);
        }
      }
    }

    this.conversations.set(remoteConversation.id, cloneConversation(merged));
    return cloneConversation(merged);
  }

  public async reconcileMessageId(
    localMessageId: MessageId,
    remoteMessage: Message,
    serverSeq?: number,
  ): Promise<LocalMessage> {
    const prevId = this.resolveSync('message', localMessageId);
    const existing = this.messages.get(prevId);

    const updated: LocalMessage = {
      ...remoteMessage,
      reply_count: Math.max(existing?.reply_count ?? 0, remoteMessage.reply_count),
      last_reply_at: existing?.last_reply_at ?? remoteMessage.last_reply_at,
      syncState: 'synced',
      remoteId: remoteMessage.id,
      ...(serverSeq !== undefined ? { serverSeq } : existing?.serverSeq !== undefined ? { serverSeq: existing.serverSeq } : {}),
    };

    if (prevId !== remoteMessage.id) {
      this.idAliases.set(this.aliasKey('message', localMessageId), remoteMessage.id);
      this.idAliases.set(this.aliasKey('message', prevId), remoteMessage.id);
      this.messages.delete(prevId);

      for (const msg of this.messages.values()) {
        if (msg.root_id === prevId) {
          msg.root_id = remoteMessage.id;
        }
      }
      for (const conv of this.conversations.values()) {
        if (conv.last_message_id === prevId) {
          conv.last_message_id = remoteMessage.id;
        }
      }
      for (const rc of this.readCursors.values()) {
        if (rc.last_read_message_id === prevId) {
          rc.last_read_message_id = remoteMessage.id;
        }
      }
    }

    this.messages.set(remoteMessage.id, cloneMessage(updated));
    return cloneMessage(updated);
  }

  // -- Sync Outbox --

  public async enqueueOutbox(item: OutboxItem): Promise<OutboxItem> {
    const stored = cloneOutboxItem(item);
    this.outbox.set(stored.id, stored);
    return cloneOutboxItem(stored);
  }

  public async listOutbox(statuses?: OutboxItemStatus[]): Promise<OutboxItem[]> {
    const allowed = statuses ? new Set(statuses) : null;
    const items: OutboxItem[] = [];
    // Preserve exact FIFO insertion order (Map iteration order).
    for (const item of this.outbox.values()) {
      if (allowed && !allowed.has(item.status)) continue;
      items.push(cloneOutboxItem(item));
    }
    return items;
  }

  public async updateOutboxItem(
    id: string,
    patch: Partial<Pick<OutboxItem, 'status' | 'attempts' | 'lastError' | 'updatedAt'>>,
  ): Promise<OutboxItem | null> {
    const existing = this.outbox.get(id);
    if (!existing) {
      return null;
    }
    const updated: OutboxItem = {
      ...existing,
      ...patch,
    };
    this.outbox.set(id, updated);
    return cloneOutboxItem(updated);
  }

  public async removeOutboxItem(id: string): Promise<void> {
    this.outbox.delete(id);
  }

  public snapshot(): MemoryLocalStoreSnapshot {
    return {
      members: Array.from(this.members.values()).map(cloneMember),
      conversations: Array.from(this.conversations.values()).map(cloneConversation),
      messages: Array.from(this.messages.values()).map(cloneMessage),
      readCursors: Array.from(this.readCursors.values()).map((r) => ({ ...r })),
      outbox: Array.from(this.outbox.values()).map(cloneOutboxItem),
      lastRemoteSeq: this.lastSeq,
    };
  }
}
