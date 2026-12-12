import assert from 'node:assert/strict';
import { execFileSync, spawn, type ChildProcess } from 'node:child_process';
import { existsSync, mkdtempSync, rmSync } from 'node:fs';
import * as net from 'node:net';
import * as os from 'node:os';
import * as path from 'node:path';
import { after, before, describe, it } from 'node:test';
import { fileURLToPath } from 'node:url';
import {
  GianImError,
  LocalFirstImClient,
  LocalImHubClient,
  MemoryCursorStore,
  MemoryKeyStore,
  RemoteImClient,
  type ImEvent,
  type LocalHubClientFrame,
} from '../src/index.js';

const __filename = fileURLToPath(import.meta.url);
const __dirname = path.dirname(__filename);
// dist-test/test/e2e-go-server.test.js -> repo root is 4 levels up (sdk/ts/dist-test/test -> .)
const REPO_ROOT = path.resolve(__dirname, '../../../..');
const SERVER_DIR = path.join(REPO_ROOT, 'server');

const ADMIN_PASSWORD = 'e2e-super-secret-password-2026!';

interface RunningGoServer {
  url: string;
  host: string;
  port: number;
  proc: ChildProcess;
  stop: () => Promise<void>;
}

async function waitFor(predicate: () => boolean | Promise<boolean>, timeoutMs = 8_000): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (await predicate()) return;
    await new Promise((r) => setTimeout(r, 25));
  }
  throw new Error(`Timed out after ${timeoutMs}ms waiting for condition`);
}

async function getFreePort(): Promise<number> {
  return new Promise<number>((resolve, reject) => {
    const srv = net.createServer();
    srv.once('error', reject);
    srv.listen(0, '127.0.0.1', () => {
      const addr = srv.address() as net.AddressInfo;
      const port = addr.port;
      srv.close((err) => (err ? reject(err) : resolve(port)));
    });
  });
}

async function startGoServer(
  serverBin: string,
  adminPasswordHash: string,
  listenAddr = '127.0.0.1:0',
): Promise<RunningGoServer> {
  const proc = spawn(serverBin, [], {
    env: {
      ...process.env,
      GIAN_IM_STORE: 'memory',
      GIAN_IM_LISTEN_ADDR: listenAddr,
      GIAN_IM_ADMIN_WEB_ENABLED: 'true',
      GIAN_IM_ADMIN_PASSWORD_HASH: adminPasswordHash,
      GIAN_IM_ENROLL_RATE_LIMIT_MAX: '200',
      GIAN_IM_WS_HEARTBEAT_INTERVAL: '2s',
    },
    stdio: ['ignore', 'pipe', 'pipe'],
  });

  let logs = '';
  const bound = await new Promise<{ host: string; port: number }>((resolve, reject) => {
    const timeout = setTimeout(() => {
      reject(new Error(`Timed out waiting for gian-im-server startup. Logs:\n${logs}`));
    }, 10_000);

    const onChunk = (chunk: Buffer): void => {
      logs += chunk.toString('utf8');
      const match = logs.match(/listening on (\d+\.\d+\.\d+\.\d+):(\d+)/);
      if (match) {
        clearTimeout(timeout);
        resolve({ host: match[1]!, port: Number(match[2]!) });
      }
    };

    proc.stdout.on('data', onChunk);
    proc.stderr.on('data', onChunk);
    proc.once('exit', (code) => {
      clearTimeout(timeout);
      reject(new Error(`gian-im-server exited early with code ${code}. Logs:\n${logs}`));
    });
  });

  const url = `http://${bound.host}:${bound.port}`;
  const stop = async (): Promise<void> => {
    if (proc.exitCode !== null || proc.killed) {
      return;
    }
    await new Promise<void>((resolve) => {
      proc.once('exit', () => resolve());
      proc.kill('SIGTERM');
      setTimeout(() => {
        if (proc.exitCode === null) {
          proc.kill('SIGKILL');
        }
      }, 3_000);
    });
  };

  return { url, host: bound.host, port: bound.port, proc, stop };
}

/**
 * Helper speaking to the real Go server's embedded `/admin` web console
 * (session cookie + CSRF token) to mint one-time enrollment codes & revoke devices.
 */
class GoAdminWebHelper {
  private readonly baseUrl: string;
  private cookie = '';
  private csrfToken = '';

  public constructor(baseUrl: string) {
    this.baseUrl = baseUrl;
  }

  public async login(password: string): Promise<void> {
    const res = await fetch(`${this.baseUrl}/admin/login`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
      body: new URLSearchParams({ password }).toString(),
      redirect: 'manual',
    });
    assert.equal(res.status, 303, `Expected 303 redirect from /admin/login, got ${res.status}`);
    const setCookie = res.headers.get('set-cookie');
    assert.ok(setCookie, 'Expected Set-Cookie header from /admin/login');
    this.cookie = setCookie.split(';')[0]!;
    await this.refreshCsrf();
  }

  private async refreshCsrf(): Promise<void> {
    const res = await fetch(`${this.baseUrl}/admin`, {
      headers: { Cookie: this.cookie },
    });
    assert.equal(res.status, 200);
    const html = await res.text();
    const match = html.match(/name="csrf_token"\s+value="([^"]+)"/);
    assert.ok(match, 'Could not find csrf_token in /admin dashboard HTML');
    this.csrfToken = match[1]!;
  }

  public async createNewHumanCode(handle: string, displayName: string): Promise<string> {
    const res = await fetch(`${this.baseUrl}/admin/enroll/new-human`, {
      method: 'POST',
      headers: {
        Cookie: this.cookie,
        'Content-Type': 'application/x-www-form-urlencoded',
      },
      body: new URLSearchParams({
        csrf_token: this.csrfToken,
        handle,
        display_name: displayName,
        ttl: '15m',
      }).toString(),
    });
    const html = await res.text();
    assert.equal(res.status, 201, `Expected 201 creating enrollment code, got ${res.status}: ${html.slice(0, 300)}`);
    const match = html.match(/id="generated-enrollment-code">([^<]+)</);
    assert.ok(match, 'Could not extract plaintext enrollment code from /admin response');
    return match[1]!.trim();
  }

  public async createExistingHumanCode(memberId: string): Promise<string> {
    const res = await fetch(`${this.baseUrl}/admin/enroll/existing-human`, {
      method: 'POST',
      headers: {
        Cookie: this.cookie,
        'Content-Type': 'application/x-www-form-urlencoded',
      },
      body: new URLSearchParams({
        csrf_token: this.csrfToken,
        member_id: memberId,
        ttl: '15m',
      }).toString(),
    });
    const html = await res.text();
    assert.equal(res.status, 201, `Expected 201 creating existing-human code, got ${res.status}`);
    const match = html.match(/id="generated-enrollment-code">([^<]+)</);
    assert.ok(match, 'Could not extract plaintext enrollment code');
    return match[1]!.trim();
  }

  public async revokeDevice(deviceId: string): Promise<void> {
    const res = await fetch(`${this.baseUrl}/admin/devices/${encodeURIComponent(deviceId)}/revoke`, {
      method: 'POST',
      headers: {
        Cookie: this.cookie,
        'Content-Type': 'application/x-www-form-urlencoded',
      },
      body: new URLSearchParams({ csrf_token: this.csrfToken }).toString(),
      redirect: 'manual',
    });
    assert.ok(res.status === 303 || res.status === 200, `Unexpected status revoking device: ${res.status}`);
  }
}

/**
 * Controllable loopback TCP proxy in front of the real compiled Go server so tests
 * can simulate true hard network disconnects (ECONNREFUSED) and recovery without
 * resetting the Go server's in-memory enrolled devices.
 */
class ControllableTcpProxy {
  private readonly targetHost: string;
  private readonly targetPort: number;
  private readonly listenPort: number;
  private server: net.Server | null = null;
  private readonly sockets = new Set<net.Socket>();

  public constructor(targetHost: string, targetPort: number, listenPort: number) {
    this.targetHost = targetHost;
    this.targetPort = targetPort;
    this.listenPort = listenPort;
  }

  public get url(): string {
    return `http://127.0.0.1:${this.listenPort}`;
  }

  public async goOnline(): Promise<void> {
    if (this.server) return;
    const srv = net.createServer((clientSocket) => {
      const upstream = net.createConnection({
        host: this.targetHost,
        port: this.targetPort,
      });
      this.sockets.add(clientSocket);
      this.sockets.add(upstream);

      const cleanup = (): void => {
        this.sockets.delete(clientSocket);
        this.sockets.delete(upstream);
        clientSocket.destroy();
        upstream.destroy();
      };
      clientSocket.on('error', cleanup);
      upstream.on('error', cleanup);
      clientSocket.on('close', cleanup);
      upstream.on('close', cleanup);

      clientSocket.pipe(upstream);
      upstream.pipe(clientSocket);
    });

    await new Promise<void>((resolve, reject) => {
      srv.once('error', reject);
      srv.listen(this.listenPort, '127.0.0.1', () => {
        srv.off('error', reject);
        resolve();
      });
    });
    this.server = srv;
  }

  public async goOffline(): Promise<void> {
    for (const s of Array.from(this.sockets)) {
      s.destroy();
    }
    this.sockets.clear();
    if (!this.server) return;
    const srv = this.server;
    this.server = null;
    await new Promise<void>((resolve) => srv.close(() => resolve()));
  }
}

function resolveGoBinary(): string {
  if (process.env.GO_BIN && existsSync(process.env.GO_BIN)) {
    return process.env.GO_BIN;
  }
  const candidates = ['/opt/homebrew/bin/go', '/usr/local/go/bin/go', '/usr/local/bin/go', '/usr/bin/go'];
  for (const c of candidates) {
    if (existsSync(c)) return c;
  }
  return 'go';
}

describe('Real Go<->TS Cross-Language E2E against compiled gian-im-server binary', () => {
  let tmpDir: string;
  let serverBin: string;
  let adminBin: string;
  let adminPasswordHash: string;

  before(() => {
    tmpDir = mkdtempSync(path.join(os.tmpdir(), 'gian-im-e2e-'));
    serverBin = path.join(tmpDir, 'gian-im-server');
    adminBin = path.join(tmpDir, 'gian-im-admin');
    const goBin = resolveGoBinary();

    execFileSync(goBin, ['build', '-o', serverBin, './cmd/gian-im-server'], {
      cwd: SERVER_DIR,
      stdio: 'pipe',
    });
    execFileSync(goBin, ['build', '-o', adminBin, './cmd/gian-im-admin'], {
      cwd: SERVER_DIR,
      stdio: 'pipe',
    });

    adminPasswordHash = execFileSync(adminBin, ['hash-password', '--password', ADMIN_PASSWORD], {
      cwd: SERVER_DIR,
      encoding: 'utf8',
    }).trim();
    assert.ok(adminPasswordHash.startsWith('$argon2id$'), 'Expected valid Argon2id hash');
  });

  after(() => {
    if (tmpDir) {
      rmSync(tmpDir, { recursive: true, force: true });
    }
  });

  it('exercises full REST contract, Ed25519 auth, Idempotency-Key retries, live WS, after_seq replay, bot lifecycle & fatal 4001 revocation', async () => {
    const srv = await startGoServer(serverBin, adminPasswordHash);
    const aliceClient = new RemoteImClient({
      serverUrl: srv.url,
      keyStore: new MemoryKeyStore(),
      cursorStore: new MemoryCursorStore(0),
      reconnectBaseDelayMs: 50,
      reconnectMaxDelayMs: 100,
    });
    const bobCursor = new MemoryCursorStore(0);
    const bobClient = new RemoteImClient({
      serverUrl: srv.url,
      keyStore: new MemoryKeyStore(),
      cursorStore: bobCursor,
      reconnectBaseDelayMs: 50,
      reconnectMaxDelayMs: 100,
    });

    try {
      // 1. Unauthenticated health check
      const health = await aliceClient.health();
      assert.equal(health.status, 'ok');
      assert.equal(health.version, '0.1.0');
      assert.equal(health.db, 'ok');

      // 2. Admin mints enrollment codes -> TS SDK enrolls with Ed25519 keys
      const admin = new GoAdminWebHelper(srv.url);
      await admin.login(ADMIN_PASSWORD);

      const aliceCode = await admin.createNewHumanCode('alice', 'Alice Chen');
      const bobCode = await admin.createNewHumanCode('bob', 'Bob Lin');

      const aliceEnroll = await aliceClient.enroll({
        enrollment_code: aliceCode,
        device_label: 'Alice MacBook Pro',
        platform: 'macos',
      });
      const bobEnroll = await bobClient.enroll({
        enrollment_code: bobCode,
        device_label: 'Bob Linux Workstation',
        platform: 'linux',
      });
      assert.equal(aliceEnroll.member.handle, 'alice');
      assert.equal(bobEnroll.member.handle, 'bob');

      // 3. Authenticated Ed25519 calls: getMe, listMembers
      const me = await aliceClient.getMe();
      assert.equal(me.member.id, aliceEnroll.member_id);
      assert.equal(me.device.id, aliceEnroll.device_id);

      const membersRes = await aliceClient.listMembers({ kind: 'human' });
      assert.equal(membersRes.members.length, 2);

      // 4. Bot onboarding + Idempotency-Key replay check
      const botIdempKey = 'e2e-onboard-reviewer-1';
      const bot1 = await aliceClient.onboardBot(
        {
          handle: 'reviewer-bot',
          display_name: 'Code Reviewer',
          host_label: 'Alice MacBook Pro',
          metadata: { local_bot_id: 'rev-1' },
        },
        { idempotencyKey: botIdempKey },
      );
      const bot1Replay = await aliceClient.onboardBot(
        {
          handle: 'reviewer-bot',
          display_name: 'Code Reviewer',
          host_label: 'Alice MacBook Pro',
          metadata: { local_bot_id: 'rev-1' },
        },
        { idempotencyKey: botIdempKey },
      );
      assert.equal(bot1.bot.id, bot1Replay.bot.id);
      assert.equal(bot1.bot.host_device_id, aliceEnroll.device_id);

      // 5. Channel creation (with Idempotency-Key replay), update, membership, DM
      const chanIdempKey = 'e2e-chan-eng-1';
      const chanRes = await aliceClient.createChannel(
        {
          name: 'engineering',
          topic: 'Milestone 2',
          member_ids: [bot1.bot.id],
        },
        { idempotencyKey: chanIdempKey },
      );
      const chanReplay = await aliceClient.createChannel(
        {
          name: 'engineering',
          topic: 'Milestone 2',
          member_ids: [bot1.bot.id],
        },
        { idempotencyKey: chanIdempKey },
      );
      assert.equal(chanRes.conversation.id, chanReplay.conversation.id);

      const updatedChan = await aliceClient.updateConversation(chanRes.conversation.id, {
        topic: 'Milestone 2 Go<->TS E2E',
      });
      assert.equal(updatedChan.conversation.topic, 'Milestone 2 Go<->TS E2E');

      const addedRes = await aliceClient.addConversationMembers(chanRes.conversation.id, {
        member_ids: [bobEnroll.member_id],
      });
      assert.deepEqual(addedRes.added_member_ids, [bobEnroll.member_id]);

      const convDetail = await bobClient.getConversation(chanRes.conversation.id);
      assert.equal(convDetail.conversation.member_ids.length, 3);

      const dm1 = await aliceClient.getOrCreateDm({ peer_member_id: bobEnroll.member_id });
      assert.equal(dm1.created, true);
      const dm2 = await aliceClient.getOrCreateDm({ peer_member_id: bobEnroll.member_id });
      assert.equal(dm2.created, false);
      assert.equal(dm2.conversation.id, dm1.conversation.id);

      // 6. Connect both devices over real /v1/ws and verify live delivery
      const bobEvents: ImEvent[] = [];
      bobClient.on('event', (ev) => bobEvents.push(ev));
      await aliceClient.connect();
      await bobClient.connect();
      assert.equal(aliceClient.connectionState, 'connected');
      assert.equal(bobClient.connectionState, 'connected');

      const rootMsg = await aliceClient.sendMessage(chanRes.conversation.id, {
        client_msg_id: 'e2e-msg-root-1',
        body: 'Hey @reviewer-bot please check PR #42',
        mentions: [bot1.bot.id],
      });
      // Idempotent message retry via client_msg_id
      const rootMsgRetry = await aliceClient.sendMessage(chanRes.conversation.id, {
        client_msg_id: 'e2e-msg-root-1',
        body: 'Hey @reviewer-bot please check PR #42',
        mentions: [bot1.bot.id],
      });
      assert.equal(rootMsg.message.id, rootMsgRetry.message.id);

      // Hosted bot replies in 1-level thread via as_bot_id
      const botReply = await aliceClient.sendMessage(chanRes.conversation.id, {
        client_msg_id: 'e2e-msg-bot-reply-1',
        root_id: rootMsg.message.id,
        body: 'LGTM! Zero regressions detected.',
        as_bot_id: bot1.bot.id,
      });
      assert.equal(botReply.message.sender_member_id, bot1.bot.id);
      assert.equal(botReply.message.root_id, rootMsg.message.id);

      await waitFor(() =>
        bobEvents.some(
          (e) => e.type === 'message.created' && e.payload.message.id === botReply.message.id,
        ),
      );

      // List top-level + thread messages + markRead + listConversations + listEvents
      const topMsgs = await bobClient.listMessages(chanRes.conversation.id);
      assert.equal(topMsgs.messages.length, 1);
      assert.equal(topMsgs.messages[0]?.reply_count, 1);

      const threadMsgs = await bobClient.listMessages(chanRes.conversation.id, {
        root_id: rootMsg.message.id,
      });
      assert.equal(threadMsgs.messages.length, 1);
      assert.equal(threadMsgs.messages[0]?.id, botReply.message.id);

      const readRes = await bobClient.markRead(chanRes.conversation.id, {
        last_read_message_id: rootMsg.message.id,
      });
      assert.equal(readRes.read_cursor.last_read_message_id, rootMsg.message.id);

      const convList = await bobClient.listConversations();
      assert.ok(convList.conversations.length >= 2);

      // 7. Disconnect Bob -> Alice sends 2 messages while Bob is offline -> Bob reconnects & catches up via after_seq
      await bobClient.disconnect();
      const seqBeforeOffline = await bobCursor.loadLastSeq();
      assert.ok(seqBeforeOffline > 0);

      const offlineMsg1 = await aliceClient.sendMessage(chanRes.conversation.id, {
        client_msg_id: 'e2e-offline-1',
        body: 'Missed while Bob was offline #1',
      });
      const offlineMsg2 = await aliceClient.sendMessage(chanRes.conversation.id, {
        client_msg_id: 'e2e-offline-2',
        body: 'Missed while Bob was offline #2',
      });

      const replayedMsgIds: string[] = [];
      bobClient.on('message.created', (ev) => {
        replayedMsgIds.push(ev.payload.message.id);
      });

      await bobClient.connect();
      await waitFor(() => replayedMsgIds.includes(offlineMsg2.message.id));
      assert.deepEqual(replayedMsgIds, [offlineMsg1.message.id, offlineMsg2.message.id]);

      // Verify HTTP catch-up endpoint as well
      const eventsFeed = await bobClient.listEvents({ after_seq: seqBeforeOffline, limit: 50 });
      assert.ok(eventsFeed.events.length >= 2);

      // 8. Offboard bot & verify offboarded bot cannot send
      const offboarded = await aliceClient.offboardBot(bot1.bot.id);
      assert.equal(offboarded.bot.status, 'offboarded');

      await assert.rejects(
        () =>
          aliceClient.sendMessage(chanRes.conversation.id, {
            client_msg_id: 'e2e-offboarded-send',
            body: 'Should fail',
            as_bot_id: bot1.bot.id,
          }),
        (err: unknown) => err instanceof GianImError && err.code === 'BOT_OFFBOARDED',
      );

      // Remove Bob from channel
      const removed = await aliceClient.removeConversationMember(
        chanRes.conversation.id,
        bobEnroll.member_id,
      );
      assert.equal(removed.removed_member_id, bobEnroll.member_id);

      // 9. Admin revokes Bob's device -> live WS gets fatal 4001 -> auth_failed + HTTP rejected
      await admin.revokeDevice(bobEnroll.device_id);
      await waitFor(() => bobClient.connectionState === 'auth_failed', 5_000);
      assert.equal(bobClient.connectionState, 'auth_failed');

      await assert.rejects(
        () => bobClient.getMe(),
        (err: unknown) => err instanceof GianImError && err.code === 'AUTH_DEVICE_REVOKED',
      );
    } finally {
      await aliceClient.disconnect();
      await bobClient.disconnect();
      await srv.stop();
    }
  });

  it('Local-First Dual-Channel E2E: offline local owner<->local Bot chat -> Go server starts -> idempotent outbox flush -> second device syncs via /v1/ws', async () => {
    // 1. Reserve a port where NO Go server is running yet (genuine ECONNREFUSED!)
    const reservedPort = await getFreePort();
    const serverUrl = `http://127.0.0.1:${reservedPort}`;

    const aliceRemote = new RemoteImClient({
      serverUrl,
      keyStore: new MemoryKeyStore(),
      requestTimeoutMs: 1_000,
    });

    const aliceLocalFirst = new LocalFirstImClient({
      owner: {
        memberId: 'local_owner_alice',
        handle: 'alice',
        displayName: 'Alice MacBook',
        hostLabel: 'Alice MacBook',
      },
      remoteClient: aliceRemote,
      localWsServer: { host: '127.0.0.1', port: 0 },
    });

    const { localWsUrl, remoteConnected } = await aliceLocalFirst.start();
    assert.ok(localWsUrl);
    assert.equal(remoteConnected, false, 'Server is stopped; remoteConnected must be false');

    // Connect local UI subscriber over loopback WS while Go server is completely stopped
    const localWsUi = new LocalImHubClient();
    const localWsFrames: LocalHubClientFrame[] = [];
    localWsUi.onFrame((f) => localWsFrames.push(f));
    await localWsUi.connect(localWsUrl);

    let srv: RunningGoServer | null = null;
    const iphoneRemote = new RemoteImClient({
      serverUrl,
      keyStore: new MemoryKeyStore(),
    });

    try {
      // 2. While Go server is STOPPED: onboard local Bot, open DM, chat locally!
      const localBot = await aliceLocalFirst.onboardLocalBot({
        handle: 'local-helper',
        display_name: 'Local Helper Bot',
        host_label: 'Alice MacBook',
      });
      assert.equal(localBot.locality, 'local');
      assert.equal(localBot.syncState, 'pending_sync');

      const { conversation: dm } = await aliceLocalFirst.getOrCreateDm({
        peer_member_id: localBot.id,
      });

      const localBotWakes: string[] = [];
      aliceLocalFirst.on('bot.wake', async ({ decision }) => {
        localBotWakes.push(decision.message.body);
        await aliceLocalFirst.sendMessage(decision.conversation.id, {
          body: `Ack locally while offline: ${decision.message.body}`,
          as_bot_id: decision.bot.id,
        });
      });

      const firstSend = await aliceLocalFirst.sendMessage(dm.id, {
        body: 'Draft release notes offline',
      });
      assert.equal(firstSend.message.syncState, 'pending_sync');
      assert.equal(firstSend.routing.mode, 'local_only');
      assert.deepEqual(firstSend.routing.wokenLocalBots, [localBot.id]);

      await waitFor(async () => (await aliceLocalFirst.listMessages(dm.id)).length === 2);
      assert.deepEqual(localBotWakes, ['Draft release notes offline']);

      // Confirm all 4 local ops are queued in Outbox while server is offline
      const outboxOffline = await aliceLocalFirst.getOutbox();
      assert.equal(outboxOffline.length, 4);
      assert.deepEqual(
        outboxOffline.map((o) => o.op.kind),
        ['onboard_bot', 'get_or_create_dm', 'send_message', 'send_message'],
      );
      assert.ok(localWsFrames.some((f) => f.type === 'message.created'));

      // 3. Now START the real compiled Go gian-im-server binary on that port!
      srv = await startGoServer(serverBin, adminPasswordHash, `127.0.0.1:${reservedPort}`);
      const admin = new GoAdminWebHelper(srv.url);
      await admin.login(ADMIN_PASSWORD);

      // Enroll Alice Device A (MacBook) and Device A2 (iPhone)
      const macCode = await admin.createNewHumanCode('alice', 'Alice Chen');
      const macEnroll = await aliceRemote.enroll({
        enrollment_code: macCode,
        device_label: 'Alice MacBook',
        platform: 'macos',
      });
      const iphoneCode = await admin.createExistingHumanCode(macEnroll.member_id);
      await iphoneRemote.enroll({
        enrollment_code: iphoneCode,
        device_label: 'Alice iPhone',
        platform: 'ios',
      });

      // Connect Device A2 (iPhone) to /v1/ws so it receives the synced history live/via replay
      const iphoneMessages: Array<{ sender: string; body: string; id: string }> = [];
      iphoneRemote.on('message.created', (ev) => {
        iphoneMessages.push({
          sender: ev.payload.message.sender_member_id,
          body: ev.payload.message.body,
          id: ev.payload.message.id,
        });
      });
      await iphoneRemote.connect({ after_seq: 0 });

      // 4. Device A connects Remote Channel -> reconciles owner ID + flushes Outbox idempotently
      const connected = await aliceLocalFirst.connectRemote();
      assert.equal(connected, true);

      await waitFor(async () => (await aliceLocalFirst.getOutbox()).length === 0, 5_000);
      // Extra syncNow() is a no-op with zero duplicates
      const secondFlush = await aliceLocalFirst.syncNow();
      assert.equal(secondFlush.flushed, 0);
      assert.equal(secondFlush.remaining, 0);

      // Local store messages reconciled to canonical server IDs with zero duplicates!
      const localHistory = await aliceLocalFirst.listMessages(dm.id);
      assert.equal(localHistory.length, 2);
      assert.ok(localHistory.every((m) => m.syncState === 'synced' && m.id.startsWith('msg_')));

      // Second enrolled device (iPhone) receives both synced messages via /v1/ws!
      await waitFor(() => iphoneMessages.length >= 2, 5_000);
      assert.equal(iphoneMessages.length, 2);
      assert.equal(iphoneMessages[0]?.body, 'Draft release notes offline');
      assert.equal(iphoneMessages[1]?.body, 'Ack locally while offline: Draft release notes offline');

      // Local bot was NOT double-woken when remote WS echoed the flushed messages!
      assert.equal(localBotWakes.length, 1);
    } finally {
      localWsUi.disconnect();
      await iphoneRemote.disconnect();
      await aliceLocalFirst.stop();
      if (srv) {
        await srv.stop();
      }
    }
  });

  it('Local-First Mixed Group Channel E2E: local Bot wakes immediately while server is offline; remote Bot wakes & replies once server reconnects', async () => {
    const srv = await startGoServer(serverBin, adminPasswordHash);
    const proxyPort = await getFreePort();
    const proxy = new ControllableTcpProxy(srv.host, srv.port, proxyPort);
    await proxy.goOnline();

    const aliceRemote = new RemoteImClient({
      serverUrl: proxy.url,
      keyStore: new MemoryKeyStore(),
      requestTimeoutMs: 1_500,
      reconnectBaseDelayMs: 50,
      reconnectMaxDelayMs: 150,
    });
    const bobRemote = new RemoteImClient({
      serverUrl: srv.url,
      keyStore: new MemoryKeyStore(),
      requestTimeoutMs: 1_500,
    });

    let aliceEngine: LocalFirstImClient | null = null;
    let bobEngine: LocalFirstImClient | null = null;

    try {
      const admin = new GoAdminWebHelper(srv.url);
      await admin.login(ADMIN_PASSWORD);

      const aliceCode = await admin.createNewHumanCode('alice', 'Alice MacBook');
      const bobCode = await admin.createNewHumanCode('bob', 'Bob Mac mini');

      const aliceEnroll = await aliceRemote.enroll({
        enrollment_code: aliceCode,
        device_label: 'Alice MacBook',
        platform: 'macos',
      });
      const bobEnroll = await bobRemote.enroll({
        enrollment_code: bobCode,
        device_label: 'Bob Mac mini',
        platform: 'macos',
      });

      aliceEngine = new LocalFirstImClient({
        owner: {
          memberId: aliceEnroll.member_id,
          handle: 'alice',
          displayName: 'Alice MacBook',
          deviceId: aliceEnroll.device_id,
          hostLabel: 'Alice MacBook',
        },
        remoteClient: aliceRemote,
      });
      bobEngine = new LocalFirstImClient({
        owner: {
          memberId: bobEnroll.member_id,
          handle: 'bob',
          displayName: 'Bob Mac mini',
          deviceId: bobEnroll.device_id,
          hostLabel: 'Bob Mac mini',
        },
        remoteClient: bobRemote,
      });

      await aliceEngine.start();
      await bobEngine.start();

      // Onboard local-bot on Device A (Alice) and remote-bot on Device B (Bob)
      const localBot = await aliceEngine.onboardLocalBot({
        handle: 'local-bot',
        display_name: 'Alice Local Bot',
        host_label: 'Alice MacBook',
      });
      const remoteBot = await bobEngine.onboardLocalBot({
        handle: 'remote-bot',
        display_name: 'Mac mini Remote Bot',
        host_label: 'Bob Mac mini',
      });

      await waitFor(
        async () =>
          (await aliceEngine!.getOutbox()).length === 0 &&
          (await bobEngine!.getOutbox()).length === 0,
        5_000,
      );

      // Wait for cross-device directory sync so Alice sees remote-bot as locality='remote'
      const canonicalLocalBotId = await aliceEngine.store.resolveCanonicalId('member', localBot.id);
      const canonicalRemoteBotId = await bobEngine.store.resolveCanonicalId('member', remoteBot.id);

      await waitFor(
        async () => (await aliceEngine!.getMember(canonicalRemoteBotId)) !== null,
        5_000,
      );
      assert.equal(await aliceEngine.getMemberLocality(canonicalLocalBotId), 'local');
      assert.equal(await aliceEngine.getMemberLocality(canonicalRemoteBotId), 'remote');

      // Create mixed group channel containing Alice, Bob, local-bot, remote-bot
      const mixedChan = await aliceEngine.createChannel({
        name: 'mixed-ops',
        member_ids: [bobEnroll.member_id, canonicalLocalBotId, canonicalRemoteBotId],
      });
      await waitFor(async () => (await aliceEngine!.getOutbox()).length === 0, 5_000);
      const canonicalChanId = await aliceEngine.store.resolveCanonicalId('conversation', mixedChan.id);
      await waitFor(
        async () => (await bobEngine!.getConversation(canonicalChanId)) !== null,
        5_000,
      );

      // Wire Bot wake handlers on BOTH hosts
      const localBotWakes: string[] = [];
      aliceEngine.on('bot.wake', async ({ decision }) => {
        localBotWakes.push(decision.message.body);
        await aliceEngine!.sendMessage(decision.conversation.id, {
          body: 'Local Bot immediate offline ack',
          as_bot_id: decision.bot.id,
        });
      });

      const remoteBotWakes: string[] = [];
      bobEngine.on('bot.wake', async ({ decision }) => {
        remoteBotWakes.push(decision.message.body);
        await bobEngine!.sendMessage(decision.conversation.id, {
          body: 'Remote Bot Mac mini online reply',
          as_bot_id: decision.bot.id,
        });
      });

      // HARD OFFLINE: cut Alice's TCP link to Go server!
      await proxy.goOffline();
      await waitFor(() => aliceRemote.connectionState !== 'connected', 3_000);

      // Alice mentions BOTH local-bot and remote-bot while server is offline
      const sent = await aliceEngine.sendMessage(canonicalChanId, {
        body: '@local-bot @remote-bot report status',
        mentions: [canonicalLocalBotId, canonicalRemoteBotId],
      });

      assert.equal(sent.message.syncState, 'pending_sync');
      assert.equal(sent.routing.mode, 'dual');
      assert.deepEqual(sent.routing.wokenLocalBots, [canonicalLocalBotId]);
      assert.deepEqual(sent.routing.remotePendingBots, [canonicalRemoteBotId]);

      // Local Bot wakes IMMEDIATELY while server is offline and posts local reply!
      await waitFor(async () => (await aliceEngine!.listMessages(canonicalChanId)).length === 2);
      assert.deepEqual(localBotWakes, ['@local-bot @remote-bot report status']);
      // Remote Bot on Mac mini has NOT received anything yet while Alice is offline!
      assert.equal(remoteBotWakes.length, 0);
      assert.equal((await aliceEngine.getOutbox()).length, 2);

      // RESTORE SERVER LINK: Alice reconnects -> Outbox flushes -> Remote Bot wakes & replies!
      await proxy.goOnline();
      await waitFor(async () => (await aliceEngine!.getOutbox()).length === 0, 8_000);

      // Remote Bot on Device B wakes and replies; Alice receives all 3 messages with zero duplicates!
      await waitFor(() => remoteBotWakes.length === 1, 8_000);
      assert.deepEqual(remoteBotWakes, ['@local-bot @remote-bot report status']);

      await waitFor(
        async () => (await aliceEngine!.listMessages(canonicalChanId)).length === 3,
        8_000,
      );

      const finalAliceMsgs = await aliceEngine.listMessages(canonicalChanId);
      assert.equal(finalAliceMsgs.length, 3);
      assert.ok(finalAliceMsgs.every((m) => m.syncState === 'synced'));
      const bodies = finalAliceMsgs.map((m) => m.body);
      assert.ok(bodies.includes('@local-bot @remote-bot report status'));
      assert.ok(bodies.includes('Local Bot immediate offline ack'));
      assert.ok(bodies.includes('Remote Bot Mac mini online reply'));
      assert.equal(localBotWakes.length, 1); // No duplicate local bot wake on echo!
    } finally {
      if (aliceEngine) await aliceEngine.stop();
      if (bobEngine) await bobEngine.stop();
      await proxy.goOffline();
      await srv.stop();
    }
  });
});
