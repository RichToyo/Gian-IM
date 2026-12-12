import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import * as http from 'node:http';
import type { AddressInfo, Socket } from 'node:net';
import { describe, it } from 'node:test';
import {
  GIAN_IM_AUTH_HEADERS,
  MemoryCursorStore,
  MemoryKeyStore,
  RawWebSocket,
  RemoteImClient,
  generateEd25519KeyPair,
  verifyGianImSignature,
  type ConnectionState,
  type ImEvent,
  type StoredDeviceCredentials,
} from '../src/index.js';

const WS_MAGIC = '258EAFA5-E914-47DA-95CA-C5AB0DC85B11';

function makeMessageEvent(seq: number, body: string): ImEvent {
  return {
    seq,
    event_id: `evt_${seq}`,
    type: 'message.created',
    occurred_at: '2026-12-12T10:00:00.000Z',
    payload: {
      message: {
        id: `msg_${seq}`,
        conversation_id: 'conv_1',
        sender_member_id: 'mem_bob',
        sender_device_id: 'dev_bob',
        client_msg_id: `cmsg_${seq}`,
        root_id: null,
        body,
        mentions: [],
        reply_count: 0,
        last_reply_at: null,
        created_at: '2026-12-12T10:00:00.000Z',
      },
    },
  };
}

async function startMockImServer(handlers: {
  onHttp?: (req: http.IncomingMessage, res: http.ServerResponse) => void;
  onWsUpgrade?: (
    req: http.IncomingMessage,
    socket: Socket,
    head: Buffer,
    accept: () => RawWebSocket,
  ) => void;
}): Promise<{ url: string; close: () => Promise<void> }> {
  const openSockets = new Set<RawWebSocket>();
  const server = http.createServer((req, res) => {
    if (handlers.onHttp) {
      handlers.onHttp(req, res);
    } else {
      res.writeHead(404).end();
    }
  });

  server.on('upgrade', (req, socket, head) => {
    const accept = (): RawWebSocket => {
      const key = String(req.headers['sec-websocket-key'] ?? '');
      const acceptKey = createHash('sha1')
        .update(key + WS_MAGIC)
        .digest('base64');
      socket.write(
        [
          'HTTP/1.1 101 Switching Protocols',
          'Upgrade: websocket',
          'Connection: Upgrade',
          `Sec-WebSocket-Accept: ${acceptKey}`,
          '\r\n',
        ].join('\r\n'),
      );
      const ws = new RawWebSocket(socket as Socket, false, head);
      openSockets.add(ws);
      ws.on('close', () => openSockets.delete(ws));
      return ws;
    };

    if (handlers.onWsUpgrade) {
      handlers.onWsUpgrade(req, socket as Socket, head, accept);
    } else {
      socket.destroy();
    }
  });

  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', () => resolve()));
  const addr = server.address() as AddressInfo;
  return {
    url: `http://127.0.0.1:${addr.port}`,
    close: async () => {
      for (const s of Array.from(openSockets)) {
        s.terminate();
      }
      server.closeAllConnections();
      await new Promise<void>((resolve) => server.close(() => resolve()));
    },
  };
}

async function waitFor(predicate: () => boolean, timeoutMs = 3_000): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (predicate()) return;
    await new Promise((r) => setTimeout(r, 15));
  }
  throw new Error(`Timed out after ${timeoutMs}ms waiting for condition`);
}

describe('RemoteImClient WebSocket lifecycle, catch-up, heartbeat & fatal 4001', () => {
  it('verifies WS Ed25519 headers, handles has_more HTTP catch-up paging & buffers live events without gaps', async () => {
    const kp = generateEd25519KeyPair();
    let verifiedUpgradeSig = false;

    const mock = await startMockImServer({
      onHttp: (req, res) => {
        const parsed = new URL(req.url ?? '/', 'http://127.0.0.1');
        if (parsed.pathname === '/v1/events') {
          const afterSeq = Number(parsed.searchParams.get('after_seq') ?? '0');
          if (afterSeq === 2) {
            res.writeHead(200, { 'Content-Type': 'application/json' });
            res.end(
              JSON.stringify({
                events: [makeMessageEvent(3, 'page1-3'), makeMessageEvent(4, 'page1-4')],
                next_seq: 4,
                latest_seq: 6,
                has_more: true,
              }),
            );
            return;
          }
          if (afterSeq === 4) {
            res.writeHead(200, { 'Content-Type': 'application/json' });
            res.end(
              JSON.stringify({
                events: [makeMessageEvent(5, 'page2-5')],
                next_seq: 5,
                latest_seq: 6,
                has_more: false,
              }),
            );
            return;
          }
        }
        res.writeHead(404).end();
      },
      onWsUpgrade: (req, _socket, _head, accept) => {
        verifiedUpgradeSig = verifyGianImSignature({
          method: 'GET',
          requestPathAndQuery: req.url ?? '/v1/ws',
          timestamp: String(req.headers[GIAN_IM_AUTH_HEADERS.TIMESTAMP.toLowerCase()] ?? ''),
          nonce: String(req.headers[GIAN_IM_AUTH_HEADERS.NONCE.toLowerCase()] ?? ''),
          body: null,
          publicKey: kp.publicKey,
          signature: String(req.headers[GIAN_IM_AUTH_HEADERS.SIGNATURE.toLowerCase()] ?? ''),
        });

        const ws = accept();
        ws.sendText(
          JSON.stringify({
            type: 'hello',
            device_id: 'dev_alice',
            member_id: 'mem_alice',
            latest_seq: 6,
            heartbeat_interval_ms: 25_000,
            server_time: '2026-12-12T10:00:00.000Z',
          }),
        );
        ws.sendText(JSON.stringify(makeMessageEvent(1, 'inline-1')));
        ws.sendText(JSON.stringify(makeMessageEvent(2, 'inline-2')));
        ws.sendText(
          JSON.stringify({
            type: 'replay.complete',
            through_seq: 2,
            has_more: true,
          }),
        );
        // Send live seq=6 immediately while HTTP catch-up is running (must be buffered until after seq=5)
        ws.sendText(JSON.stringify(makeMessageEvent(6, 'live-6')));
      },
    });

    try {
      const creds: StoredDeviceCredentials = {
        server_url: mock.url,
        device_id: 'dev_alice',
        member_id: 'mem_alice',
        public_key: kp.publicKey,
        private_key: kp.privateKey,
      };
      const cursorStore = new MemoryCursorStore(0);
      const client = new RemoteImClient({
        serverUrl: mock.url,
        keyStore: new MemoryKeyStore(creds),
        cursorStore,
      });

      const receivedSeqs: number[] = [];
      client.on('message.created', (ev) => {
        receivedSeqs.push(ev.seq);
      });

      await client.connect();
      assert.equal(verifiedUpgradeSig, true);
      assert.equal(client.connectionState, 'connected');
      assert.deepEqual(receivedSeqs, [1, 2, 3, 4, 5, 6]);
      assert.equal(await cursorStore.loadLastSeq(), 6);

      await client.disconnect();
    } finally {
      await mock.close();
    }
  });

  it('reconnects with after_seq after pong timeout or transient drop', async () => {
    const kp = generateEd25519KeyPair();
    const seenAfterSeqs: string[] = [];
    let attempt = 0;

    const mock = await startMockImServer({
      onWsUpgrade: (req, _socket, _head, accept) => {
        attempt++;
        const parsed = new URL(req.url ?? '/v1/ws', 'http://127.0.0.1');
        seenAfterSeqs.push(parsed.searchParams.get('after_seq') ?? '');
        const ws = accept();
        ws.sendText(
          JSON.stringify({
            type: 'hello',
            device_id: 'dev_alice',
            member_id: 'mem_alice',
            latest_seq: attempt === 1 ? 10 : 11,
            heartbeat_interval_ms: 60, // fast heartbeat to trigger pong timeout on attempt 1
            server_time: '2026-12-12T10:00:00.000Z',
          }),
        );
        if (attempt === 1) {
          ws.sendText(JSON.stringify(makeMessageEvent(10, 'before-drop')));
          ws.sendText(JSON.stringify({ type: 'replay.complete', through_seq: 10, has_more: false }));
          // Intentionally ignore ping so client hits pongTimeoutMs and reconnects
        } else {
          ws.on('message', (text) => {
            const frame = JSON.parse(text) as { type: string; ts: number };
            if (frame.type === 'ping') {
              ws.sendText(JSON.stringify({ type: 'pong', ts: frame.ts }));
            }
          });
          ws.sendText(JSON.stringify(makeMessageEvent(11, 'after-reconnect')));
          ws.sendText(JSON.stringify({ type: 'replay.complete', through_seq: 11, has_more: false }));
        }
      },
    });

    try {
      const creds: StoredDeviceCredentials = {
        server_url: mock.url,
        device_id: 'dev_alice',
        member_id: 'mem_alice',
        public_key: kp.publicKey,
        private_key: kp.privateKey,
      };
      const cursorStore = new MemoryCursorStore(0);
      const client = new RemoteImClient({
        serverUrl: mock.url,
        keyStore: new MemoryKeyStore(creds),
        cursorStore,
        reconnectBaseDelayMs: 30,
        reconnectMaxDelayMs: 60,
        pongTimeoutMs: 60,
      });

      const bodies: string[] = [];
      client.on('message.created', (ev) => bodies.push(ev.payload.message.body));

      await client.connect();
      await waitFor(() => bodies.includes('after-reconnect'), 3_000);

      assert.deepEqual(bodies, ['before-drop', 'after-reconnect']);
      assert.equal(seenAfterSeqs[0], '0');
      assert.equal(seenAfterSeqs[1], '10');
      assert.equal(await cursorStore.loadLastSeq(), 11);

      await client.disconnect();
    } finally {
      await mock.close();
    }
  });

  it('transitions to auth_failed without reconnecting on fatal 4001 close', async () => {
    const kp = generateEd25519KeyPair();
    let connectCount = 0;

    const mock = await startMockImServer({
      onWsUpgrade: (_req, _socket, _head, accept) => {
        connectCount++;
        const ws = accept();
        ws.sendText(
          JSON.stringify({
            type: 'hello',
            device_id: 'dev_alice',
            member_id: 'mem_alice',
            latest_seq: 1,
            heartbeat_interval_ms: 25_000,
            server_time: '2026-12-12T10:00:00.000Z',
          }),
        );
        ws.sendText(JSON.stringify({ type: 'replay.complete', through_seq: 1, has_more: false }));

        setTimeout(() => {
          ws.sendText(
            JSON.stringify({
              type: 'error',
              code: 'AUTH_DEVICE_REVOKED',
              message: 'This trusted device has been revoked.',
              fatal: true,
            }),
          );
          ws.close(4001, 'AUTH_DEVICE_REVOKED');
        }, 30);
      },
    });

    try {
      const creds: StoredDeviceCredentials = {
        server_url: mock.url,
        device_id: 'dev_alice',
        member_id: 'mem_alice',
        public_key: kp.publicKey,
        private_key: kp.privateKey,
      };
      const client = new RemoteImClient({
        serverUrl: mock.url,
        keyStore: new MemoryKeyStore(creds),
        reconnectBaseDelayMs: 20,
        reconnectMaxDelayMs: 40,
      });

      const states: ConnectionState[] = [];
      client.on('connection', ({ state }) => states.push(state));

      await client.connect();
      await waitFor(() => client.connectionState === 'auth_failed', 2_000);

      // Give enough time to verify no automatic reconnect happens after auth_failed
      await new Promise((r) => setTimeout(r, 150));
      assert.equal(connectCount, 1);
      assert.equal(client.connectionState, 'auth_failed');
      assert.ok(states.includes('auth_failed'));

      await client.disconnect();
    } finally {
      await mock.close();
    }
  });
});
