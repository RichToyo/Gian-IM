import { createHash, randomBytes } from 'node:crypto';
import { EventEmitter } from 'node:events';
import * as http from 'node:http';
import * as https from 'node:https';
import type { AddressInfo, Socket } from 'node:net';

const WS_MAGIC_GUID = '258EAFA5-E914-47DA-95CA-C5AB0DC85B11';

const OPCODE_CONTINUATION = 0x0;
const OPCODE_TEXT = 0x1;
const OPCODE_BINARY = 0x2;
const OPCODE_CLOSE = 0x8;
const OPCODE_PING = 0x9;
const OPCODE_PONG = 0xa;

export class WebSocketUpgradeError extends Error {
  public readonly statusCode: number;
  public readonly responseBody: string;
  public readonly headers: http.IncomingHttpHeaders;

  public constructor(statusCode: number, responseBody: string, headers: http.IncomingHttpHeaders) {
    super(`WebSocket upgrade failed with HTTP ${statusCode}`);
    this.name = 'WebSocketUpgradeError';
    this.statusCode = statusCode;
    this.responseBody = responseBody;
    this.headers = headers;
  }
}

function computeAcceptKey(secKey: string): string {
  return createHash('sha1').update(secKey + WS_MAGIC_GUID).digest('base64');
}

function encodeWsFrame(opcode: number, payload: Buffer, masked: boolean): Buffer {
  const len = payload.length;
  let headerLen = 2;
  if (len >= 126 && len <= 0xffff) {
    headerLen += 2;
  } else if (len > 0xffff) {
    headerLen += 8;
  }
  if (masked) {
    headerLen += 4;
  }

  const out = Buffer.allocUnsafe(headerLen + len);
  out[0] = 0x80 | (opcode & 0x0f);

  let offset = 2;
  const maskBit = masked ? 0x80 : 0x00;
  if (len < 126) {
    out[1] = maskBit | len;
  } else if (len <= 0xffff) {
    out[1] = maskBit | 126;
    out.writeUInt16BE(len, 2);
    offset = 4;
  } else {
    out[1] = maskBit | 127;
    out.writeBigUInt64BE(BigInt(len), 2);
    offset = 10;
  }

  if (masked) {
    const maskKey = randomBytes(4);
    maskKey.copy(out, offset);
    offset += 4;
    for (let i = 0; i < len; i++) {
      out[offset + i] = payload[i]! ^ maskKey[i & 3]!;
    }
  } else {
    payload.copy(out, offset);
  }
  return out;
}

export interface RawWebSocketEvents {
  message: [text: string];
  close: [code: number, reason: string];
  error: [error: Error];
}

/**
 * Minimal, RFC 6455 compliant WebSocket connection over a Node TCP/TLS socket.
 * Zero external dependencies; supports masking, fragmentation, ping/pong, and close codes.
 */
export class RawWebSocket extends EventEmitter<RawWebSocketEvents> {
  private readonly socket: Socket;
  private readonly isClient: boolean;
  private buffer: Buffer = Buffer.alloc(0);
  private pendingMessages: string[] = [];
  private fragOpcode: number | null = null;
  private fragChunks: Buffer[] = [];
  private closed = false;
  private closeEmitted = false;
  private receivedCloseCode: number | null = null;
  private receivedCloseReason = '';

  public constructor(socket: Socket, isClient: boolean, initialHead?: Buffer) {
    super();
    this.socket = socket;
    this.isClient = isClient;

    socket.setNoDelay(true);

    socket.on('data', (chunk: Buffer) => {
      this.handleData(chunk);
    });
    socket.on('error', (err: Error) => {
      if (!this.closed) {
        this.emit('error', err);
      }
    });
    socket.on('close', () => {
      this.closed = true;
      this.emitCloseOnce(this.receivedCloseCode ?? 1006, this.receivedCloseReason);
    });

    (this as EventEmitter).on('newListener', (eventName: string | symbol) => {
      if (eventName === 'message' && this.pendingMessages.length > 0) {
        queueMicrotask(() => {
          this.flushPendingMessages();
        });
      }
    });

    if (initialHead && initialHead.length > 0) {
      this.handleData(initialHead);
    }
  }

  private emitTextMessage(text: string): void {
    if (this.listenerCount('message') === 0) {
      this.pendingMessages.push(text);
      return;
    }
    if (this.pendingMessages.length > 0) {
      this.flushPendingMessages();
    }
    this.emit('message', text);
  }

  private flushPendingMessages(): void {
    if (this.listenerCount('message') === 0 || this.pendingMessages.length === 0) {
      return;
    }
    const queued = this.pendingMessages.splice(0);
    for (const msg of queued) {
      this.emit('message', msg);
    }
  }

  public get isOpen(): boolean {
    return !this.closed && !this.socket.destroyed;
  }

  public sendText(text: string): void {
    if (!this.isOpen) {
      return;
    }
    const frame = encodeWsFrame(OPCODE_TEXT, Buffer.from(text, 'utf8'), this.isClient);
    this.socket.write(frame);
  }

  public sendPong(payload: Buffer = Buffer.alloc(0)): void {
    if (!this.isOpen) {
      return;
    }
    const frame = encodeWsFrame(OPCODE_PONG, payload, this.isClient);
    this.socket.write(frame);
  }

  public close(code = 1000, reason = ''): void {
    if (this.closed) {
      return;
    }
    this.closed = true;
    const reasonBuf = Buffer.from(reason, 'utf8');
    const payload = Buffer.allocUnsafe(2 + reasonBuf.length);
    payload.writeUInt16BE(code, 0);
    reasonBuf.copy(payload, 2);

    if (!this.socket.destroyed && this.socket.writable) {
      try {
        this.socket.write(encodeWsFrame(OPCODE_CLOSE, payload, this.isClient));
      } catch {
        // Ignore write errors during shutdown.
      }
      this.socket.end();
    }
    this.emitCloseOnce(code, reason);
  }

  public terminate(): void {
    if (!this.closed) {
      this.closed = true;
    }
    this.socket.destroy();
    this.emitCloseOnce(this.receivedCloseCode ?? 1006, this.receivedCloseReason);
  }

  private emitCloseOnce(code: number, reason: string): void {
    if (this.closeEmitted) {
      return;
    }
    this.closeEmitted = true;
    this.emit('close', code, reason);
  }

  private handleData(chunk: Buffer): void {
    if (chunk.length === 0) {
      return;
    }
    this.buffer = this.buffer.length === 0 ? chunk : Buffer.concat([this.buffer, chunk]);

    while (this.buffer.length >= 2) {
      const b0 = this.buffer[0]!;
      const b1 = this.buffer[1]!;
      const fin = (b0 & 0x80) !== 0;
      const opcode = b0 & 0x0f;
      const masked = (b1 & 0x80) !== 0;
      let payloadLen = b1 & 0x7f;
      let offset = 2;

      if (payloadLen === 126) {
        if (this.buffer.length < offset + 2) {
          return;
        }
        payloadLen = this.buffer.readUInt16BE(offset);
        offset += 2;
      } else if (payloadLen === 127) {
        if (this.buffer.length < offset + 8) {
          return;
        }
        const bigLen = this.buffer.readBigUInt64BE(offset);
        if (bigLen > BigInt(64 * 1024 * 1024)) {
          this.close(1009, 'frame_too_large');
          return;
        }
        payloadLen = Number(bigLen);
        offset += 8;
      }

      let maskKey: Buffer | null = null;
      if (masked) {
        if (this.buffer.length < offset + 4) {
          return;
        }
        maskKey = this.buffer.subarray(offset, offset + 4);
        offset += 4;
      }

      if (this.buffer.length < offset + payloadLen) {
        return;
      }

      const rawPayload = this.buffer.subarray(offset, offset + payloadLen);
      this.buffer = this.buffer.subarray(offset + payloadLen);

      let payload: Buffer;
      if (maskKey) {
        payload = Buffer.allocUnsafe(payloadLen);
        for (let i = 0; i < payloadLen; i++) {
          payload[i] = rawPayload[i]! ^ maskKey[i & 3]!;
        }
      } else {
        payload = Buffer.from(rawPayload);
      }

      this.dispatchFrame(fin, opcode, payload);
    }
  }

  private dispatchFrame(fin: boolean, opcode: number, payload: Buffer): void {
    // Control frames
    if (opcode === OPCODE_PING) {
      this.sendPong(payload);
      return;
    }
    if (opcode === OPCODE_PONG) {
      return;
    }
    if (opcode === OPCODE_CLOSE) {
      let code = 1005;
      let reason = '';
      if (payload.length >= 2) {
        code = payload.readUInt16BE(0);
        reason = payload.subarray(2).toString('utf8');
      }
      this.receivedCloseCode = code;
      this.receivedCloseReason = reason;
      if (!this.closed) {
        this.closed = true;
        if (!this.socket.destroyed && this.socket.writable) {
          try {
            this.socket.write(encodeWsFrame(OPCODE_CLOSE, payload, this.isClient));
          } catch {
            // Ignore write errors during peer close.
          }
          this.socket.end();
        }
      }
      this.emitCloseOnce(code, reason);
      return;
    }

    // Data frames
    if (opcode === OPCODE_TEXT || opcode === OPCODE_BINARY) {
      if (fin) {
        if (opcode === OPCODE_TEXT) {
          this.emitTextMessage(payload.toString('utf8'));
        }
      } else {
        this.fragOpcode = opcode;
        this.fragChunks = [payload];
      }
      return;
    }

    if (opcode === OPCODE_CONTINUATION && this.fragOpcode !== null) {
      this.fragChunks.push(payload);
      if (fin) {
        const full = Buffer.concat(this.fragChunks);
        const origOpcode = this.fragOpcode;
        this.fragOpcode = null;
        this.fragChunks = [];
        if (origOpcode === OPCODE_TEXT) {
          this.emitTextMessage(full.toString('utf8'));
        }
      }
    }
  }
}

export interface ConnectRawWebSocketOptions {
  url: string;
  headers?: Record<string, string>;
  timeoutMs?: number;
  signal?: AbortSignal;
}

/**
 * Opens an RFC 6455 WebSocket connection with arbitrary custom HTTP Upgrade headers.
 * Rejects with `WebSocketUpgradeError` when the server responds with a non-101 HTTP status.
 */
export function connectRawWebSocket(options: ConnectRawWebSocketOptions): Promise<RawWebSocket> {
  return new Promise<RawWebSocket>((resolve, reject) => {
    const parsed = new URL(options.url);
    const isSecure = parsed.protocol === 'wss:' || parsed.protocol === 'https:';
    const secKey = randomBytes(16).toString('base64');
    const expectedAccept = computeAcceptKey(secKey);

    let settled = false;
    const finishResolve = (ws: RawWebSocket): void => {
      if (settled) return;
      settled = true;
      cleanup();
      resolve(ws);
    };
    const finishReject = (err: Error): void => {
      if (settled) return;
      settled = true;
      cleanup();
      reject(err);
    };

    const req = (isSecure ? https : http).request({
      protocol: isSecure ? 'https:' : 'http:',
      hostname: parsed.hostname,
      port: parsed.port ? Number(parsed.port) : isSecure ? 443 : 80,
      path: `${parsed.pathname}${parsed.search}`,
      method: 'GET',
      headers: {
        ...options.headers,
        Upgrade: 'websocket',
        Connection: 'Upgrade',
        'Sec-WebSocket-Key': secKey,
        'Sec-WebSocket-Version': '13',
      },
    });

    let timer: NodeJS.Timeout | null = null;
    const onAbort = (): void => {
      req.destroy(new Error('WebSocket connection aborted'));
      finishReject(new Error('WebSocket connection aborted'));
    };

    const cleanup = (): void => {
      if (timer) {
        clearTimeout(timer);
        timer = null;
      }
      options.signal?.removeEventListener('abort', onAbort);
    };

    if (options.signal) {
      if (options.signal.aborted) {
        req.destroy();
        finishReject(new Error('WebSocket connection aborted'));
        return;
      }
      options.signal.addEventListener('abort', onAbort, { once: true });
    }

    if (options.timeoutMs && options.timeoutMs > 0) {
      timer = setTimeout(() => {
        req.destroy(new Error('WebSocket handshake timed out'));
        finishReject(new Error('WebSocket handshake timed out'));
      }, options.timeoutMs);
    }

    req.on('upgrade', (res, socket, head) => {
      const accept = res.headers['sec-websocket-accept'];
      if (accept !== expectedAccept) {
        socket.destroy();
        finishReject(new Error('Invalid Sec-WebSocket-Accept header from server.'));
        return;
      }
      const ws = new RawWebSocket(socket, true, head);
      finishResolve(ws);
    });

    req.on('response', (res) => {
      const chunks: Buffer[] = [];
      res.on('data', (c: Buffer) => chunks.push(c));
      res.on('end', () => {
        const body = Buffer.concat(chunks).toString('utf8');
        finishReject(new WebSocketUpgradeError(res.statusCode ?? 0, body, res.headers));
      });
    });

    req.on('error', (err) => {
      finishReject(err);
    });

    req.end();
  });
}

export interface LocalWebSocketServerOptions {
  host?: string;
  port?: number;
  path?: string;
}

export interface LocalWebSocketServerEvents {
  connection: [ws: RawWebSocket, req: http.IncomingMessage];
  error: [error: Error];
}

/**
 * Lightweight zero-dependency RFC 6455 loopback WebSocket server used by `LocalImHub`
 * (and unit tests) to stream local IM events over `ws://127.0.0.1:<port>/...`.
 */
export class LocalWebSocketServer extends EventEmitter<LocalWebSocketServerEvents> {
  private readonly server: http.Server;
  private readonly path: string;
  private readonly clients = new Set<RawWebSocket>();
  private boundAddress: AddressInfo | null = null;

  public constructor(options: LocalWebSocketServerOptions = {}) {
    super();
    this.path = options.path ?? '/local-im';
    this.server = http.createServer((_req, res) => {
      res.writeHead(426, { 'Content-Type': 'application/json; charset=utf-8' });
      res.end(JSON.stringify({ error: 'Upgrade Required' }));
    });

    this.server.on('upgrade', (req, socket, head) => {
      const reqUrl = new URL(req.url ?? '/', 'http://127.0.0.1');
      if (this.path && reqUrl.pathname !== this.path) {
        socket.write('HTTP/1.1 404 Not Found\r\nConnection: close\r\n\r\n');
        socket.destroy();
        return;
      }
      const secKey = req.headers['sec-websocket-key'];
      if (typeof secKey !== 'string' || secKey.length === 0) {
        socket.write('HTTP/1.1 400 Bad Request\r\nConnection: close\r\n\r\n');
        socket.destroy();
        return;
      }
      const accept = computeAcceptKey(secKey);
      const responseHeaders = [
        'HTTP/1.1 101 Switching Protocols',
        'Upgrade: websocket',
        'Connection: Upgrade',
        `Sec-WebSocket-Accept: ${accept}`,
        '\r\n',
      ].join('\r\n');
      socket.write(responseHeaders);

      const ws = new RawWebSocket(socket as Socket, false, head);
      this.clients.add(ws);
      ws.on('close', () => {
        this.clients.delete(ws);
      });
      this.emit('connection', ws, req);
    });

    this.server.on('error', (err) => {
      this.emit('error', err);
    });
  }

  public async listen(host = '127.0.0.1', port = 0): Promise<{ host: string; port: number; url: string }> {
    await new Promise<void>((resolve, reject) => {
      this.server.once('error', reject);
      this.server.listen(port, host, () => {
        this.server.off('error', reject);
        resolve();
      });
    });
    const addr = this.server.address();
    if (!addr || typeof addr === 'string') {
      throw new Error('Failed to resolve LocalWebSocketServer address.');
    }
    this.boundAddress = addr;
    return {
      host: addr.address,
      port: addr.port,
      url: `ws://${addr.address}:${addr.port}${this.path}`,
    };
  }

  public get url(): string | null {
    if (!this.boundAddress) {
      return null;
    }
    return `ws://${this.boundAddress.address}:${this.boundAddress.port}${this.path}`;
  }

  public get clientCount(): number {
    return this.clients.size;
  }

  public broadcastText(text: string): void {
    for (const client of this.clients) {
      if (client.isOpen) {
        client.sendText(text);
      }
    }
  }

  public async close(): Promise<void> {
    for (const client of Array.from(this.clients)) {
      client.close(1001, 'server_shutdown');
    }
    this.clients.clear();
    if (!this.boundAddress) {
      return;
    }
    this.boundAddress = null;
    this.server.closeAllConnections();
    await new Promise<void>((resolve) => {
      this.server.close(() => resolve());
    });
  }
}
