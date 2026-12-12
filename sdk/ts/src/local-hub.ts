import type { BotWakeDecision } from './bot-router.js';
import type {
  ConnectionState,
  ConversationUpdateChange,
  IsoTimestamp,
  MemberId,
  MemberUpdateReason,
  ReadCursor,
  Unsubscribe,
} from './contract.js';
import type { LocalConversation, LocalMember, LocalMessage } from './local-store.js';
import {
  connectRawWebSocket,
  LocalWebSocketServer,
  type RawWebSocket,
} from './ws-transport.js';

export type DeliverySource = 'local' | 'remote';

export type RoutingMode = 'local_only' | 'remote_only' | 'dual';

export interface RoutingDecision {
  /** Whether recipients are purely local, purely remote, or mixed (dual-channel). */
  mode: RoutingMode;
  /** Other local members (humans/bots) in the conversation. */
  localRecipients: MemberId[];
  /** Other remote members (humans/bots hosted on another device) in the conversation. */
  remoteRecipients: MemberId[];
  /** Local active bots woken immediately via LocalImHub. */
  wokenLocalBots: MemberId[];
  /** Remote active bots targeted by DM or @mention that require Remote Channel delivery. */
  remotePendingBots: MemberId[];
  /** True when the message was enqueued in the remote sync outbox. */
  queuedForRemoteSync: boolean;
}

export interface SyncStatusSnapshot {
  remoteConfigured: boolean;
  remoteState: ConnectionState | 'disabled';
  pendingOutboxCount: number;
  failedOutboxCount: number;
  lastSyncedAt: IsoTimestamp | null;
  lastError: string | null;
}

export interface LocalHubEventMap {
  'message.created': {
    type: 'message.created';
    message: LocalMessage;
    conversation: LocalConversation;
    source: DeliverySource;
    routing: RoutingDecision;
  };
  'conversation.created': {
    type: 'conversation.created';
    conversation: LocalConversation;
    actorMemberId: MemberId;
    source: DeliverySource;
  };
  'conversation.updated': {
    type: 'conversation.updated';
    conversation: LocalConversation;
    actorMemberId: MemberId;
    change: ConversationUpdateChange;
    source: DeliverySource;
    addedMemberIds?: MemberId[];
    removedMemberId?: MemberId;
  };
  'member.updated': {
    type: 'member.updated';
    member: LocalMember;
    reason: MemberUpdateReason;
    source: DeliverySource;
  };
  'read.updated': {
    type: 'read.updated';
    readCursor: ReadCursor;
    source: DeliverySource;
  };
  'bot.wake': {
    type: 'bot.wake';
    decision: BotWakeDecision;
    source: DeliverySource;
  };
  'sync.status': {
    type: 'sync.status';
    status: SyncStatusSnapshot;
  };
}

export type LocalHubEvent = LocalHubEventMap[keyof LocalHubEventMap];

export interface LocalHubListenerMap extends LocalHubEventMap {
  event: LocalHubEvent;
}

export type LocalHubListener<K extends keyof LocalHubListenerMap> = (
  payload: LocalHubListenerMap[K],
) => void;

export interface LocalImHubServerOptions {
  host?: string;
  port?: number;
  path?: string;
}

/**
 * Embedded Local Channel (`LocalImHub`).
 *
 * Provides zero-external-network communication between Local UI and Local Bots:
 * - In-process typed pub/sub event bus (zero latency, works offline or without a server).
 * - Optional loopback WebSocket server (`ws://127.0.0.1:<port>/local-im`) so local
 *   renderer processes or local Bot workers can subscribe over a persistent local channel.
 */
export class LocalImHub {
  private readonly listeners = new Map<
    keyof LocalHubListenerMap,
    Set<(payload: never) => void>
  >();
  private wsServer: LocalWebSocketServer | null = null;

  public on<K extends keyof LocalHubListenerMap>(
    event: K,
    listener: LocalHubListener<K>,
  ): Unsubscribe {
    let set = this.listeners.get(event);
    if (!set) {
      set = new Set();
      this.listeners.set(event, set);
    }
    set.add(listener as (payload: never) => void);
    return () => this.off(event, listener);
  }

  public off<K extends keyof LocalHubListenerMap>(
    event: K,
    listener: LocalHubListener<K>,
  ): void {
    const set = this.listeners.get(event);
    if (set) {
      set.delete(listener as (payload: never) => void);
    }
  }

  public publish<K extends keyof LocalHubEventMap>(
    event: K,
    payload: LocalHubEventMap[K],
  ): void {
    this.dispatch(event, payload as LocalHubListenerMap[K]);
    this.dispatch('event', payload);

    if (this.wsServer && this.wsServer.clientCount > 0) {
      this.wsServer.broadcastText(JSON.stringify(payload));
    }
  }

  private dispatch<K extends keyof LocalHubListenerMap>(
    event: K,
    payload: LocalHubListenerMap[K],
  ): void {
    const set = this.listeners.get(event);
    if (!set || set.size === 0) {
      return;
    }
    for (const listener of Array.from(set)) {
      try {
        (listener as LocalHubListener<K>)(payload);
      } catch {
        // Isolate subscriber failures so local bus stays healthy.
      }
    }
  }

  /** Starts the optional local loopback WebSocket server (`127.0.0.1`). */
  public async startServer(
    options: LocalImHubServerOptions = {},
  ): Promise<{ host: string; port: number; url: string }> {
    if (this.wsServer && this.wsServer.url) {
      const parsed = new URL(this.wsServer.url);
      return {
        host: parsed.hostname,
        port: Number(parsed.port),
        url: this.wsServer.url,
      };
    }

    const host = options.host ?? '127.0.0.1';
    const port = options.port ?? 0;
    const path = options.path ?? '/local-im';

    const server = new LocalWebSocketServer({ host, port, path });
    server.on('connection', (ws: RawWebSocket) => {
      ws.sendText(
        JSON.stringify({
          type: 'local.hello',
          server_time: new Date().toISOString(),
        }),
      );
      ws.on('message', (text) => {
        try {
          const parsed = JSON.parse(text) as { type?: string; ts?: number };
          if (parsed.type === 'ping') {
            ws.sendText(JSON.stringify({ type: 'pong', ts: parsed.ts ?? Date.now() }));
          }
        } catch {
          // Ignore malformed local control frames.
        }
      });
    });

    const bound = await server.listen(host, port);
    this.wsServer = server;
    return bound;
  }

  public get serverUrl(): string | null {
    return this.wsServer?.url ?? null;
  }

  public get wsClientCount(): number {
    return this.wsServer?.clientCount ?? 0;
  }

  public async stopServer(): Promise<void> {
    if (!this.wsServer) {
      return;
    }
    const srv = this.wsServer;
    this.wsServer = null;
    await srv.close();
  }
}

export type LocalHubClientFrame =
  | LocalHubEvent
  | { type: 'local.hello'; server_time: IsoTimestamp }
  | { type: 'pong'; ts: number };

/**
 * Lightweight client for connecting to `LocalImHub`'s optional local loopback WebSocket
 * transport from a local UI process or local Bot worker.
 */
export class LocalImHubClient {
  private ws: RawWebSocket | null = null;
  private readonly listeners = new Set<(frame: LocalHubClientFrame) => void>();

  public async connect(url: string, timeoutMs = 5_000): Promise<void> {
    if (this.ws && this.ws.isOpen) {
      return;
    }
    const ws = await connectRawWebSocket({ url, timeoutMs });
    this.ws = ws;
    ws.on('message', (text) => {
      try {
        const frame = JSON.parse(text) as LocalHubClientFrame;
        for (const l of Array.from(this.listeners)) {
          try {
            l(frame);
          } catch {
            // Isolate listener errors.
          }
        }
      } catch {
        // Ignore non-JSON frames.
      }
    });
    ws.on('close', () => {
      if (this.ws === ws) {
        this.ws = null;
      }
    });
  }

  public ping(ts = Date.now()): void {
    this.ws?.sendText(JSON.stringify({ type: 'ping', ts }));
  }

  public onFrame(listener: (frame: LocalHubClientFrame) => void): Unsubscribe {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  }

  public disconnect(): void {
    if (this.ws) {
      const s = this.ws;
      this.ws = null;
      s.close(1000, 'client_disconnect');
    }
  }
}
