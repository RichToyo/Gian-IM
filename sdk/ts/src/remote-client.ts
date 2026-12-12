import {
  GIAN_IM_IDEMPOTENCY_HEADER,
  GianImError,
  type AddConversationMembersRequest,
  type AddConversationMembersResponse,
  type BotResponse,
  type ConnectionState,
  type ConnectOptions,
  type ConversationId,
  type ConversationResponse,
  type CreateChannelRequest,
  type CreateGianImClient,
  type EnrollRequest,
  type EnrollResponse,
  type EnrollWireRequest,
  type GetConversationResponse,
  type GetOrCreateDmRequest,
  type GetOrCreateDmResponse,
  type GianImClient,
  type GianImClientEventMap,
  type GianImClientOptions,
  type GianImCursorStore,
  type GianImErrorEnvelope,
  type GianImEventListener,
  type GianImKeyStore,
  type GianImServerErrorCode,
  type HealthResponse,
  type ImEvent,
  type ListConversationsResponse,
  type ListEventsParams,
  type ListEventsResponse,
  type ListMembersParams,
  type ListMembersResponse,
  type ListMessagesParams,
  type ListMessagesResponse,
  type MarkReadRequest,
  type MarkReadResponse,
  type MemberId,
  type MeResponse,
  type OnboardBotRequest,
  type RemoveConversationMemberParams,
  type RemoveConversationMemberResponse,
  type RequestOptions,
  type SendMessageRequest,
  type SendMessageResponse,
  type StoredDeviceCredentials,
  type Unsubscribe,
  type UpdateConversationRequest,
  type WsServerFrame,
} from './contract.js';
import { generateEd25519KeyPair, signGianImRequest } from './crypto.js';
import { connectRawWebSocket, RawWebSocket, WebSocketUpgradeError } from './ws-transport.js';

const DEFAULT_REQUEST_TIMEOUT_MS = 15_000;
const DEFAULT_RECONNECT_BASE_DELAY_MS = 1_000;
const DEFAULT_RECONNECT_MAX_DELAY_MS = 30_000;
const DEFAULT_PONG_TIMEOUT_MS = 10_000;
const DEFAULT_HEARTBEAT_INTERVAL_MS = 25_000;

const FATAL_AUTH_ERROR_CODES = new Set<GianImServerErrorCode>([
  'AUTH_DEVICE_REVOKED',
  'AUTH_MEMBER_OFFBOARDED',
  'AUTH_INVALID_SIGNATURE',
]);

function normalizeServerUrl(raw: string): string {
  const trimmed = raw.trim().replace(/\/+$/, '');
  const parsed = new URL(trimmed);
  if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
    throw new GianImError({
      code: 'INVALID_ARGUMENT',
      message: `Unsupported serverUrl protocol "${parsed.protocol}". Expected http: or https:.`,
    });
  }
  return trimmed;
}

function resolveRequestOptions(
  signalOrOptions?: AbortSignal | RequestOptions,
): { signal?: AbortSignal; idempotencyKey?: string } {
  if (!signalOrOptions) {
    return {};
  }
  if (signalOrOptions instanceof AbortSignal) {
    return { signal: signalOrOptions };
  }
  return {
    signal: signalOrOptions.signal,
    idempotencyKey: signalOrOptions.idempotencyKey,
  };
}

function isErrorEnvelope(val: unknown): val is GianImErrorEnvelope {
  if (!val || typeof val !== 'object') return false;
  const errObj = (val as Record<string, unknown>).error;
  if (!errObj || typeof errObj !== 'object') return false;
  const rec = errObj as Record<string, unknown>;
  return typeof rec.code === 'string' && typeof rec.message === 'string';
}

function buildQuery(params: Record<string, string | number | undefined>): string {
  const qs = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) {
    if (v !== undefined && v !== '') {
      qs.set(k, String(v));
    }
  }
  const str = qs.toString();
  return str ? `?${str}` : '';
}

function isDomainEventFrame(frame: WsServerFrame): frame is ImEvent {
  return (
    frame.type === 'message.created' ||
    frame.type === 'conversation.created' ||
    frame.type === 'conversation.updated' ||
    frame.type === 'member.updated' ||
    frame.type === 'read.updated'
  );
}

/**
 * Headless Gian-IM v0.1 Wire Client (`RemoteImClient`), implementing `GianImClient`.
 *
 * Handles device enrollment, Ed25519 request signing (`gian-im-v1`), all 17 REST
 * endpoints, optional `Idempotency-Key` headers for safe outbox retries, and the
 * `/v1/ws` WebSocket sync stream (`hello`, `after_seq` catch-up, `replay.complete`,
 * HTTP paging when `has_more: true`, heartbeat ping/pong, exponential backoff reconnect,
 * and fatal `4001` / auth failure termination).
 */
export class RemoteImClient implements GianImClient {
  private readonly serverUrl: string;
  private readonly keyStore: GianImKeyStore;
  private readonly cursorStore: GianImCursorStore | undefined;
  private readonly requestTimeoutMs: number;
  private readonly reconnectBaseDelayMs: number;
  private readonly reconnectMaxDelayMs: number;
  private readonly pongTimeoutMs: number;
  private readonly fetchImpl: typeof globalThis.fetch;

  private _connectionState: ConnectionState = 'disconnected';
  private readonly listeners = new Map<keyof GianImClientEventMap, Set<(payload: never) => void>>();

  // WebSocket lifecycle state
  private ws: RawWebSocket | null = null;
  private shouldReconnect = false;
  private reconnectAttempt = 0;
  private reconnectTimer: NodeJS.Timeout | null = null;
  private heartbeatTimer: NodeJS.Timeout | null = null;
  private pongTimer: NodeJS.Timeout | null = null;
  private heartbeatIntervalMs = DEFAULT_HEARTBEAT_INTERVAL_MS;
  private lastProcessedSeq = 0;
  private catchUpInProgress = false;
  private bufferedLiveEvents: ImEvent[] = [];
  private wsConnectGen = 0;

  public constructor(options: GianImClientOptions) {
    this.serverUrl = normalizeServerUrl(options.serverUrl);
    this.keyStore = options.keyStore;
    this.cursorStore = options.cursorStore;
    this.requestTimeoutMs = options.requestTimeoutMs ?? DEFAULT_REQUEST_TIMEOUT_MS;
    this.reconnectBaseDelayMs = options.reconnectBaseDelayMs ?? DEFAULT_RECONNECT_BASE_DELAY_MS;
    this.reconnectMaxDelayMs = options.reconnectMaxDelayMs ?? DEFAULT_RECONNECT_MAX_DELAY_MS;
    this.pongTimeoutMs = options.pongTimeoutMs ?? DEFAULT_PONG_TIMEOUT_MS;
    this.fetchImpl = options.fetch ?? globalThis.fetch;
  }

  public get connectionState(): ConnectionState {
    return this._connectionState;
  }

  public get baseUrl(): string {
    return this.serverUrl;
  }

  public get lastSeq(): number {
    return this.lastProcessedSeq;
  }

  // -------------------------------------------------------------------------
  // Typed Event Emitter
  // -------------------------------------------------------------------------

  public on<K extends keyof GianImClientEventMap>(
    event: K,
    listener: GianImEventListener<K>,
  ): Unsubscribe {
    let set = this.listeners.get(event);
    if (!set) {
      set = new Set();
      this.listeners.set(event, set);
    }
    set.add(listener as (payload: never) => void);
    return () => {
      this.off(event, listener);
    };
  }

  public off<K extends keyof GianImClientEventMap>(
    event: K,
    listener: GianImEventListener<K>,
  ): void {
    const set = this.listeners.get(event);
    if (set) {
      set.delete(listener as (payload: never) => void);
    }
  }

  private emitEvent<K extends keyof GianImClientEventMap>(
    event: K,
    payload: GianImClientEventMap[K],
  ): void {
    const set = this.listeners.get(event);
    if (!set || set.size === 0) {
      return;
    }
    for (const listener of Array.from(set)) {
      try {
        (listener as GianImEventListener<K>)(payload);
      } catch {
        // Listener errors must never crash the transport loop.
      }
    }
  }

  private setConnectionState(next: ConnectionState, error?: GianImError): void {
    const previous = this._connectionState;
    if (previous === next && error === undefined) {
      return;
    }
    this._connectionState = next;
    this.emitEvent('connection', { state: next, previous, error });
  }

  // -------------------------------------------------------------------------
  // Health & Enrollment
  // -------------------------------------------------------------------------

  public async health(signal?: AbortSignal): Promise<HealthResponse> {
    return this.requestJson<HealthResponse>('GET', '/healthz', {
      authenticated: false,
      signal,
    });
  }

  public async enroll(request: EnrollRequest, signal?: AbortSignal): Promise<EnrollResponse> {
    const keyPair = generateEd25519KeyPair();
    const wireBody: EnrollWireRequest = {
      enrollment_code: request.enrollment_code,
      public_key: keyPair.publicKey,
      device_label: request.device_label,
      ...(request.platform !== undefined ? { platform: request.platform } : {}),
    };

    const res = await this.requestJson<EnrollResponse>('POST', '/v1/enroll', {
      authenticated: false,
      body: wireBody,
      signal,
    });

    const creds: StoredDeviceCredentials = {
      server_url: this.serverUrl,
      device_id: res.device_id,
      member_id: res.member_id,
      public_key: keyPair.publicKey,
      private_key: keyPair.privateKey,
    };

    try {
      await this.keyStore.save(creds);
    } catch (cause) {
      throw new GianImError({
        code: 'KEY_STORE_ERROR',
        message: 'Failed to persist enrolled device credentials to keyStore.',
        cause,
      });
    }

    return res;
  }

  public async getStoredCredentials(): Promise<StoredDeviceCredentials | null> {
    try {
      return await this.keyStore.load();
    } catch (cause) {
      throw new GianImError({
        code: 'KEY_STORE_ERROR',
        message: 'Failed to load credentials from keyStore.',
        cause,
      });
    }
  }

  public async clearCredentials(): Promise<void> {
    await this.disconnect();
    try {
      await this.keyStore.clear();
    } catch (cause) {
      throw new GianImError({
        code: 'KEY_STORE_ERROR',
        message: 'Failed to clear credentials from keyStore.',
        cause,
      });
    }
  }

  // -------------------------------------------------------------------------
  // Identity & Directory
  // -------------------------------------------------------------------------

  public async getMe(signal?: AbortSignal): Promise<MeResponse> {
    return this.requestJson<MeResponse>('GET', '/v1/me', {
      authenticated: true,
      signal,
    });
  }

  public async listMembers(
    params?: ListMembersParams,
    signal?: AbortSignal,
  ): Promise<ListMembersResponse> {
    const query = buildQuery({
      kind: params?.kind,
      status: params?.status,
      host_device_id: params?.host_device_id,
    });
    return this.requestJson<ListMembersResponse>('GET', `/v1/members${query}`, {
      authenticated: true,
      signal,
    });
  }

  // -------------------------------------------------------------------------
  // Hosted Bot Lifecycle
  // -------------------------------------------------------------------------

  public async onboardBot(
    request: OnboardBotRequest,
    signalOrOptions?: AbortSignal | RequestOptions,
  ): Promise<BotResponse> {
    const opts = resolveRequestOptions(signalOrOptions);
    return this.requestJson<BotResponse>('POST', '/v1/bots', {
      authenticated: true,
      body: request,
      signal: opts.signal,
      idempotencyKey: opts.idempotencyKey,
    });
  }

  public async offboardBot(botId: MemberId, signal?: AbortSignal): Promise<BotResponse> {
    return this.requestJson<BotResponse>('DELETE', `/v1/bots/${encodeURIComponent(botId)}`, {
      authenticated: true,
      signal,
    });
  }

  // -------------------------------------------------------------------------
  // Conversations & Membership
  // -------------------------------------------------------------------------

  public async listConversations(signal?: AbortSignal): Promise<ListConversationsResponse> {
    return this.requestJson<ListConversationsResponse>('GET', '/v1/conversations', {
      authenticated: true,
      signal,
    });
  }

  public async createChannel(
    request: CreateChannelRequest,
    signalOrOptions?: AbortSignal | RequestOptions,
  ): Promise<ConversationResponse> {
    const opts = resolveRequestOptions(signalOrOptions);
    return this.requestJson<ConversationResponse>('POST', '/v1/conversations', {
      authenticated: true,
      body: request,
      signal: opts.signal,
      idempotencyKey: opts.idempotencyKey,
    });
  }

  public async getOrCreateDm(
    request: GetOrCreateDmRequest,
    signalOrOptions?: AbortSignal | RequestOptions,
  ): Promise<GetOrCreateDmResponse> {
    const opts = resolveRequestOptions(signalOrOptions);
    return this.requestJson<GetOrCreateDmResponse>('POST', '/v1/conversations/dm', {
      authenticated: true,
      body: request,
      signal: opts.signal,
      idempotencyKey: opts.idempotencyKey,
    });
  }

  public async getConversation(
    conversationId: ConversationId,
    signal?: AbortSignal,
  ): Promise<GetConversationResponse> {
    return this.requestJson<GetConversationResponse>(
      'GET',
      `/v1/conversations/${encodeURIComponent(conversationId)}`,
      { authenticated: true, signal },
    );
  }

  public async updateConversation(
    conversationId: ConversationId,
    request: UpdateConversationRequest,
    signal?: AbortSignal,
  ): Promise<ConversationResponse> {
    return this.requestJson<ConversationResponse>(
      'PATCH',
      `/v1/conversations/${encodeURIComponent(conversationId)}`,
      { authenticated: true, body: request, signal },
    );
  }

  public async addConversationMembers(
    conversationId: ConversationId,
    request: AddConversationMembersRequest,
    signalOrOptions?: AbortSignal | RequestOptions,
  ): Promise<AddConversationMembersResponse> {
    const opts = resolveRequestOptions(signalOrOptions);
    return this.requestJson<AddConversationMembersResponse>(
      'POST',
      `/v1/conversations/${encodeURIComponent(conversationId)}/members`,
      {
        authenticated: true,
        body: request,
        signal: opts.signal,
        idempotencyKey: opts.idempotencyKey,
      },
    );
  }

  public async removeConversationMember(
    conversationId: ConversationId,
    memberId: MemberId,
    params?: RemoveConversationMemberParams,
    signal?: AbortSignal,
  ): Promise<RemoveConversationMemberResponse> {
    const query = buildQuery({ as_bot_id: params?.as_bot_id });
    return this.requestJson<RemoveConversationMemberResponse>(
      'DELETE',
      `/v1/conversations/${encodeURIComponent(conversationId)}/members/${encodeURIComponent(memberId)}${query}`,
      { authenticated: true, signal },
    );
  }

  // -------------------------------------------------------------------------
  // Messages & Read Cursors
  // -------------------------------------------------------------------------

  public async listMessages(
    conversationId: ConversationId,
    params?: ListMessagesParams,
    signal?: AbortSignal,
  ): Promise<ListMessagesResponse> {
    const query = buildQuery({
      root_id: params?.root_id,
      before_id: params?.before_id,
      after_id: params?.after_id,
      limit: params?.limit,
    });
    return this.requestJson<ListMessagesResponse>(
      'GET',
      `/v1/conversations/${encodeURIComponent(conversationId)}/messages${query}`,
      { authenticated: true, signal },
    );
  }

  public async sendMessage(
    conversationId: ConversationId,
    request: SendMessageRequest,
    signal?: AbortSignal,
  ): Promise<SendMessageResponse> {
    return this.requestJson<SendMessageResponse>(
      'POST',
      `/v1/conversations/${encodeURIComponent(conversationId)}/messages`,
      { authenticated: true, body: request, signal },
    );
  }

  public async markRead(
    conversationId: ConversationId,
    request: MarkReadRequest,
    signal?: AbortSignal,
  ): Promise<MarkReadResponse> {
    return this.requestJson<MarkReadResponse>(
      'POST',
      `/v1/conversations/${encodeURIComponent(conversationId)}/read`,
      { authenticated: true, body: request, signal },
    );
  }

  // -------------------------------------------------------------------------
  // Event Catch-Up
  // -------------------------------------------------------------------------

  public async listEvents(
    params?: ListEventsParams,
    signal?: AbortSignal,
  ): Promise<ListEventsResponse> {
    const query = buildQuery({
      after_seq: params?.after_seq,
      limit: params?.limit,
    });
    return this.requestJson<ListEventsResponse>('GET', `/v1/events${query}`, {
      authenticated: true,
      signal,
    });
  }

  // -------------------------------------------------------------------------
  // Real-Time WebSocket Sync (`/v1/ws`)
  // -------------------------------------------------------------------------

  public async connect(options?: ConnectOptions): Promise<void> {
    // Load credentials up front so NOT_ENROLLED surfaces immediately.
    await this.requireCredentials();

    if (options?.after_seq !== undefined) {
      this.lastProcessedSeq = Math.max(0, Math.floor(options.after_seq));
    } else if (this.cursorStore) {
      const persisted = await this.cursorStore.loadLastSeq();
      if (persisted > this.lastProcessedSeq) {
        this.lastProcessedSeq = persisted;
      }
    }

    this.shouldReconnect = true;
    this.reconnectAttempt = 0;
    this.clearReconnectTimer();

    if (this.ws && this.ws.isOpen) {
      return;
    }

    await this.openWebSocketOnce(false);
  }

  public async disconnect(): Promise<void> {
    this.shouldReconnect = false;
    this.wsConnectGen++;
    this.clearReconnectTimer();
    this.clearHeartbeatTimers();
    this.catchUpInProgress = false;
    this.bufferedLiveEvents = [];

    const existing = this.ws;
    this.ws = null;
    if (existing) {
      existing.close(1000, 'client_disconnect');
    }

    this.setConnectionState('disconnected');
  }

  private async openWebSocketOnce(isReconnect: boolean): Promise<void> {
    const gen = ++this.wsConnectGen;
    this.setConnectionState(isReconnect ? 'reconnecting' : 'connecting');

    const creds = await this.requireCredentials();
    const afterSeq = this.lastProcessedSeq;
    const pathAndQuery = `/v1/ws?after_seq=${afterSeq}`;
    const wsUrl = this.buildWsUrl(pathAndQuery);

    const authHeaders = signGianImRequest({
      method: 'GET',
      requestPathAndQuery: pathAndQuery,
      deviceId: creds.device_id,
      privateKey: creds.private_key,
      body: null,
    });

    let socket: RawWebSocket;
    try {
      socket = await connectRawWebSocket({
        url: wsUrl,
        headers: { ...authHeaders },
        timeoutMs: this.requestTimeoutMs,
      });
    } catch (err) {
      if (gen !== this.wsConnectGen) {
        return;
      }
      const gianErr = this.mapWsUpgradeError(err);
      if (this.isFatalAuthError(gianErr)) {
        this.shouldReconnect = false;
        this.setConnectionState('auth_failed', gianErr);
        this.emitEvent('error', gianErr);
        throw gianErr;
      }
      this.emitEvent('error', gianErr);
      if (this.shouldReconnect) {
        this.scheduleReconnect(gianErr);
      } else {
        this.setConnectionState('disconnected', gianErr);
      }
      if (!isReconnect) {
        throw gianErr;
      }
      return;
    }

    if (gen !== this.wsConnectGen || !this.shouldReconnect) {
      socket.close(1000, 'superseded');
      return;
    }

    this.ws = socket;
    this.reconnectAttempt = 0;
    this.catchUpInProgress = false;
    this.bufferedLiveEvents = [];
    this.setConnectionState('syncing');

    let initialSyncedResolve: (() => void) | null = null;
    let initialSyncedReject: ((err: Error) => void) | null = null;
    const initialSyncDone = new Promise<void>((resolve, reject) => {
      initialSyncedResolve = resolve;
      initialSyncedReject = reject;
    });
    // Prevent unhandled rejections if caller is reconnecting in background.
    initialSyncDone.catch(() => {});

    let fatalCloseError: GianImError | null = null;

    socket.on('message', (text) => {
      if (gen !== this.wsConnectGen) {
        return;
      }
      this.resetPongTimer();
      let frame: WsServerFrame;
      try {
        frame = JSON.parse(text) as WsServerFrame;
      } catch {
        return;
      }

      if (frame.type === 'hello') {
        this.heartbeatIntervalMs =
          frame.heartbeat_interval_ms > 0
            ? frame.heartbeat_interval_ms
            : DEFAULT_HEARTBEAT_INTERVAL_MS;
        this.startHeartbeat(socket, gen);
        return;
      }

      if (frame.type === 'pong') {
        return;
      }

      if (frame.type === 'error') {
        const wsErr = new GianImError({
          code: frame.code,
          message: frame.message,
          retryable: !frame.fatal,
        });
        if (frame.fatal) {
          fatalCloseError = wsErr;
          this.shouldReconnect = false;
          this.setConnectionState('auth_failed', wsErr);
          this.emitEvent('error', wsErr);
          initialSyncedReject?.(wsErr);
          initialSyncedResolve = null;
          initialSyncedReject = null;
        } else {
          this.emitEvent('error', wsErr);
        }
        return;
      }

      if (frame.type === 'replay.complete') {
        void this.handleReplayComplete(frame.through_seq, frame.has_more, gen).then(
          () => {
            if (gen === this.wsConnectGen && this._connectionState === 'syncing') {
              this.setConnectionState('connected');
            }
            initialSyncedResolve?.();
            initialSyncedResolve = null;
            initialSyncedReject = null;
          },
          (err: unknown) => {
            const gErr =
              err instanceof GianImError
                ? err
                : new GianImError({
                    code: 'NETWORK_ERROR',
                    message: err instanceof Error ? err.message : 'Catch-up sync failed',
                    cause: err,
                  });
            this.emitEvent('error', gErr);
            initialSyncedReject?.(gErr);
            initialSyncedResolve = null;
            initialSyncedReject = null;
            if (this.ws === socket) {
              socket.terminate();
            }
          },
        );
        return;
      }

      if (isDomainEventFrame(frame)) {
        if (this.catchUpInProgress) {
          this.bufferedLiveEvents.push(frame);
        } else {
          void this.deliverDomainEvent(frame);
        }
      }
    });

    socket.on('error', (err) => {
      if (gen !== this.wsConnectGen) {
        return;
      }
      const gErr = new GianImError({
        code: 'NETWORK_ERROR',
        message: err.message || 'WebSocket transport error',
        cause: err,
      });
      this.emitEvent('error', gErr);
    });

    socket.on('close', (code, reason) => {
      if (gen !== this.wsConnectGen) {
        return;
      }
      this.clearHeartbeatTimers();
      if (this.ws === socket) {
        this.ws = null;
      }

      if (code === 4001) {
        const authErr =
          fatalCloseError ??
          new GianImError({
            code:
              reason === 'AUTH_MEMBER_OFFBOARDED'
                ? 'AUTH_MEMBER_OFFBOARDED'
                : 'AUTH_DEVICE_REVOKED',
            message: reason || 'WebSocket closed: device revoked or member offboarded (4001).',
            retryable: false,
          });
        this.shouldReconnect = false;
        this.setConnectionState('auth_failed', authErr);
        if (!fatalCloseError) {
          this.emitEvent('error', authErr);
        }
        initialSyncedReject?.(authErr);
        return;
      }

      if (code === 4002) {
        const protoErr =
          fatalCloseError ??
          new GianImError({
            code: 'INVALID_ARGUMENT',
            message: reason || 'WebSocket closed due to protocol error (4002).',
            retryable: false,
          });
        this.shouldReconnect = false;
        this.setConnectionState('auth_failed', protoErr);
        if (!fatalCloseError) {
          this.emitEvent('error', protoErr);
        }
        initialSyncedReject?.(protoErr);
        return;
      }

      if (fatalCloseError) {
        initialSyncedReject?.(fatalCloseError);
        return;
      }

      const closeErr = new GianImError({
        code: 'WS_CLOSED',
        message: `WebSocket closed (code ${code}${reason ? `: ${reason}` : ''})`,
        retryable: true,
      });

      if (this.shouldReconnect) {
        initialSyncedReject?.(closeErr);
        this.scheduleReconnect(closeErr);
      } else {
        this.setConnectionState('disconnected');
        initialSyncedResolve?.();
      }
    });

    if (!isReconnect) {
      await initialSyncDone;
    }
  }

  private async handleReplayComplete(
    throughSeq: number,
    hasMore: boolean,
    gen: number,
  ): Promise<void> {
    if (throughSeq > this.lastProcessedSeq) {
      await this.advanceCursor(throughSeq);
    }

    if (!hasMore) {
      return;
    }

    this.catchUpInProgress = true;
    try {
      let cursor = this.lastProcessedSeq;
      let more = true;
      while (more) {
        if (gen !== this.wsConnectGen) {
          return;
        }
        const page = await this.listEvents({ after_seq: cursor, limit: 500 });
        for (const ev of page.events) {
          await this.deliverDomainEvent(ev);
        }
        if (page.next_seq > this.lastProcessedSeq) {
          await this.advanceCursor(page.next_seq);
        }
        cursor = Math.max(cursor, page.next_seq);
        more = page.has_more;
      }

      // Drain any live events buffered while HTTP paging was running, in strict seq order.
      if (this.bufferedLiveEvents.length > 0) {
        const buffered = this.bufferedLiveEvents.sort((a, b) => a.seq - b.seq);
        this.bufferedLiveEvents = [];
        for (const ev of buffered) {
          await this.deliverDomainEvent(ev);
        }
      }
    } finally {
      this.catchUpInProgress = false;
    }
  }

  private async deliverDomainEvent(ev: ImEvent): Promise<void> {
    if (ev.seq <= this.lastProcessedSeq) {
      return;
    }
    await this.advanceCursor(ev.seq);
    this.emitEvent('event', ev);
    switch (ev.type) {
      case 'message.created':
        this.emitEvent('message.created', ev);
        break;
      case 'conversation.created':
        this.emitEvent('conversation.created', ev);
        break;
      case 'conversation.updated':
        this.emitEvent('conversation.updated', ev);
        break;
      case 'member.updated':
        this.emitEvent('member.updated', ev);
        break;
      case 'read.updated':
        this.emitEvent('read.updated', ev);
        break;
    }
  }

  private async advanceCursor(seq: number): Promise<void> {
    if (seq <= this.lastProcessedSeq) {
      return;
    }
    this.lastProcessedSeq = seq;
    if (this.cursorStore) {
      try {
        await this.cursorStore.saveLastSeq(seq);
      } catch {
        // Cursor persistence failure should not drop live delivery.
      }
    }
  }

  private startHeartbeat(socket: RawWebSocket, gen: number): void {
    this.clearHeartbeatTimers();
    this.heartbeatTimer = setInterval(() => {
      if (gen !== this.wsConnectGen || !socket.isOpen) {
        return;
      }
      socket.sendText(JSON.stringify({ type: 'ping', ts: Date.now() }));
      this.resetPongTimer();
      this.pongTimer = setTimeout(() => {
        if (gen !== this.wsConnectGen) {
          return;
        }
        const timeoutErr = new GianImError({
          code: 'TIMEOUT',
          message: `WebSocket heartbeat pong not received within ${this.pongTimeoutMs}ms.`,
          retryable: true,
        });
        this.emitEvent('error', timeoutErr);
        socket.terminate();
      }, this.pongTimeoutMs);
    }, this.heartbeatIntervalMs);
  }

  private resetPongTimer(): void {
    if (this.pongTimer) {
      clearTimeout(this.pongTimer);
      this.pongTimer = null;
    }
  }

  private clearHeartbeatTimers(): void {
    if (this.heartbeatTimer) {
      clearInterval(this.heartbeatTimer);
      this.heartbeatTimer = null;
    }
    this.resetPongTimer();
  }

  private scheduleReconnect(error?: GianImError): void {
    if (!this.shouldReconnect) {
      return;
    }
    this.clearReconnectTimer();
    this.setConnectionState('reconnecting', error);

    const expDelay = Math.min(
      this.reconnectMaxDelayMs,
      this.reconnectBaseDelayMs * 2 ** this.reconnectAttempt,
    );
    this.reconnectAttempt++;
    // Apply 20% symmetric jitter (clamped >= 10ms) to avoid thundering herds.
    const jitterFactor = 0.8 + Math.random() * 0.4;
    const delayMs = Math.max(10, Math.round(expDelay * jitterFactor));

    this.reconnectTimer = setTimeout(() => {
      this.reconnectTimer = null;
      if (!this.shouldReconnect) {
        return;
      }
      void this.openWebSocketOnce(true).catch(() => {
        // Error and next reconnect attempt are already handled inside openWebSocketOnce.
      });
    }, delayMs);
  }

  private clearReconnectTimer(): void {
    if (this.reconnectTimer) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }
  }

  private buildWsUrl(pathAndQuery: string): string {
    const parsed = new URL(this.serverUrl);
    const protocol = parsed.protocol === 'https:' ? 'wss:' : 'ws:';
    const basePath = parsed.pathname.replace(/\/+$/, '');
    return `${protocol}//${parsed.host}${basePath}${pathAndQuery}`;
  }

  private mapWsUpgradeError(err: unknown): GianImError {
    if (err instanceof GianImError) {
      return err;
    }
    if (err instanceof WebSocketUpgradeError) {
      try {
        const parsed: unknown = JSON.parse(err.responseBody);
        if (isErrorEnvelope(parsed)) {
          return new GianImError({
            code: parsed.error.code,
            message: parsed.error.message,
            statusCode: err.statusCode,
            details: parsed.error.details,
          });
        }
      } catch {
        // Fall through to generic error mapping.
      }
      if (err.statusCode === 401 || err.statusCode === 403) {
        return new GianImError({
          code: 'AUTH_INVALID_SIGNATURE',
          message: err.message,
          statusCode: err.statusCode,
          retryable: false,
        });
      }
      return new GianImError({
        code: err.statusCode >= 500 ? 'SERVICE_UNAVAILABLE' : 'NETWORK_ERROR',
        message: err.message,
        statusCode: err.statusCode,
      });
    }
    const msg = err instanceof Error ? err.message : String(err);
    if (msg.toLowerCase().includes('timed out')) {
      return new GianImError({ code: 'TIMEOUT', message: msg, cause: err });
    }
    return new GianImError({ code: 'NETWORK_ERROR', message: msg, cause: err });
  }

  private isFatalAuthError(err: GianImError): boolean {
    return FATAL_AUTH_ERROR_CODES.has(err.code as GianImServerErrorCode);
  }

  // -------------------------------------------------------------------------
  // Signed HTTP Transport
  // -------------------------------------------------------------------------

  private async requireCredentials(): Promise<StoredDeviceCredentials> {
    const creds = await this.getStoredCredentials();
    if (!creds) {
      throw new GianImError({
        code: 'NOT_ENROLLED',
        message: 'Device is not enrolled. Call enroll() before making authenticated requests.',
        retryable: false,
      });
    }
    return creds;
  }

  private async requestJson<T>(
    method: string,
    pathAndQuery: string,
    options: {
      authenticated: boolean;
      body?: unknown;
      signal?: AbortSignal;
      idempotencyKey?: string;
    },
  ): Promise<T> {
    const fullUrl = new URL(`${this.serverUrl}${pathAndQuery}`);
    const requestTarget = `${fullUrl.pathname}${fullUrl.search}`;

    const headers: Record<string, string> = {
      Accept: 'application/json',
    };

    let rawBody: string | undefined;
    if (options.body !== undefined) {
      rawBody = JSON.stringify(options.body);
      headers['Content-Type'] = 'application/json; charset=utf-8';
    }

    if (options.idempotencyKey) {
      headers[GIAN_IM_IDEMPOTENCY_HEADER] = options.idempotencyKey;
    }

    if (options.authenticated) {
      const creds = await this.requireCredentials();
      const signed = signGianImRequest({
        method,
        requestPathAndQuery: requestTarget,
        deviceId: creds.device_id,
        privateKey: creds.private_key,
        body: rawBody ?? null,
      });
      Object.assign(headers, signed);
    }

    const controller = new AbortController();
    let timedOut = false;
    const timeout = setTimeout(() => {
      timedOut = true;
      controller.abort();
    }, this.requestTimeoutMs);

    const onExternalAbort = (): void => {
      controller.abort();
    };
    if (options.signal) {
      if (options.signal.aborted) {
        clearTimeout(timeout);
        throw new GianImError({
          code: 'NETWORK_ERROR',
          message: 'Request aborted by caller.',
          retryable: false,
        });
      }
      options.signal.addEventListener('abort', onExternalAbort, { once: true });
    }

    let response: Response;
    try {
      response = await this.fetchImpl(fullUrl.toString(), {
        method,
        headers,
        body: rawBody,
        signal: controller.signal,
      });
    } catch (cause) {
      if (timedOut) {
        throw new GianImError({
          code: 'TIMEOUT',
          message: `${method} ${requestTarget} timed out after ${this.requestTimeoutMs}ms.`,
          cause,
        });
      }
      throw new GianImError({
        code: 'NETWORK_ERROR',
        message: `${method} ${requestTarget} network failure: ${cause instanceof Error ? cause.message : String(cause)}`,
        cause,
      });
    } finally {
      clearTimeout(timeout);
      options.signal?.removeEventListener('abort', onExternalAbort);
    }

    const text = await response.text();
    let parsed: unknown = null;
    if (text.length > 0) {
      try {
        parsed = JSON.parse(text);
      } catch {
        parsed = null;
      }
    }

    if (!response.ok) {
      if (isErrorEnvelope(parsed)) {
        throw new GianImError({
          code: parsed.error.code,
          message: parsed.error.message,
          statusCode: response.status,
          details: parsed.error.details,
        });
      }
      throw new GianImError({
        code: response.status >= 500 ? 'SERVICE_UNAVAILABLE' : 'INTERNAL_ERROR',
        message: `HTTP ${response.status} from ${method} ${requestTarget}${text ? `: ${text.slice(0, 200)}` : ''}`,
        statusCode: response.status,
      });
    }

    return parsed as T;
  }
}

/** Factory function matching `CreateGianImClient` from `protocol/sdk-ts-contract.ts`. */
export const createGianImClient: CreateGianImClient = (options) => new RemoteImClient(options);
