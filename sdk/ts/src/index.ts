/**
 * `@gian/im-client` — Headless TypeScript SDK & Local-First Dual-Channel Engine for Gian-IM v0.1.
 *
 * Strictly zero UI and zero external runtime dependencies.
 */

// Canonical Gian-IM v0.1 wire contract types, errors, and constants
export * from './contract.js';

// Ed25519 cryptography & gian-im-v1 canonical request/WS signing helpers
export * from './crypto.js';

// Built-in key & cursor stores
export * from './stores.js';

// Bot wake & self-echo avoidance helpers (PROTOCOL.md §7.7)
export * from './bot-router.js';

// Wire-level Remote Channel client (implements GianImClient)
export * from './remote-client.js';

// Zero-dependency RFC 6455 WebSocket transport primitives
export {
  RawWebSocket,
  LocalWebSocketServer,
  WebSocketUpgradeError,
  connectRawWebSocket,
  type ConnectRawWebSocketOptions,
  type LocalWebSocketServerOptions,
} from './ws-transport.js';

// Local-First Dual-Channel Engine (LocalStore + LocalImHub + RemoteSyncBridge + LocalFirstImClient)
export * from './local-store.js';
export * from './local-hub.js';
export * from './sync-bridge.js';
export * from './local-first-client.js';
