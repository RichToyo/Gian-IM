import assert from 'node:assert/strict';
import { describe, it } from 'node:test';
import {
  BotLoopGuard,
  LocalFirstImClient,
  LocalImHubClient,
  MemoryKeyStore,
  MemoryLocalStore,
  RemoteImClient,
  evaluateBotWake,
  isSelfEchoMessage,
  resolveBotReplyRootId,
  type Conversation,
  type LocalHubClientFrame,
  type Member,
  type Message,
} from '../src/index.js';

function makeMember(partial: Partial<Member> & Pick<Member, 'id' | 'kind' | 'handle'>): Member {
  return {
    id: partial.id,
    kind: partial.kind,
    handle: partial.handle,
    display_name: partial.display_name ?? partial.handle,
    avatar_url: null,
    status: partial.status ?? 'active',
    owner_member_id: partial.owner_member_id ?? null,
    host_device_id: partial.host_device_id ?? null,
    host_label: partial.host_label ?? null,
    metadata: null,
    created_at: '2026-12-12T10:00:00.000Z',
    updated_at: '2026-12-12T10:00:00.000Z',
    offboarded_at: null,
  };
}

describe('Bot wake routing, self-echo avoidance & loop guard (PROTOCOL.md §7.7)', () => {
  const localBot = makeMember({
    id: 'mem_bot_local',
    kind: 'bot',
    handle: 'local-bot',
    owner_member_id: 'mem_alice',
    host_device_id: 'dev_macbook',
  });
  const offboardedBot = makeMember({
    id: 'mem_bot_off',
    kind: 'bot',
    handle: 'old-bot',
    status: 'offboarded',
    owner_member_id: 'mem_alice',
    host_device_id: 'dev_macbook',
  });
  const remoteBot = makeMember({
    id: 'mem_bot_remote',
    kind: 'bot',
    handle: 'remote-bot',
    owner_member_id: 'mem_bob',
    host_device_id: 'dev_macmini',
  });

  const dmConv: Conversation = {
    id: 'conv_dm',
    kind: 'dm',
    name: null,
    topic: null,
    created_by_member_id: 'mem_alice',
    member_ids: ['mem_alice', 'mem_bot_local'],
    last_message_id: null,
    last_message_at: null,
    created_at: '2026-12-12T10:00:00.000Z',
    updated_at: '2026-12-12T10:00:00.000Z',
    archived_at: null,
  };

  const chanConv: Conversation = {
    id: 'conv_chan',
    kind: 'channel',
    name: 'engineering',
    topic: null,
    created_by_member_id: 'mem_alice',
    member_ids: ['mem_alice', 'mem_bot_local', 'mem_bot_off', 'mem_bot_remote'],
    last_message_id: null,
    last_message_at: null,
    created_at: '2026-12-12T10:00:00.000Z',
    updated_at: '2026-12-12T10:00:00.000Z',
    archived_at: null,
  };

  it('wakes local bot in DM, ignores self-echo, and enforces channel @mention + offboarded + host guards', () => {
    const humanDmMsg: Message = {
      id: 'msg_1',
      conversation_id: 'conv_dm',
      sender_member_id: 'mem_alice',
      sender_device_id: 'dev_macbook',
      client_msg_id: 'c1',
      root_id: null,
      body: 'hi bot',
      mentions: [],
      reply_count: 0,
      last_reply_at: null,
      created_at: '2026-12-12T10:00:01.000Z',
    };

    const dmWakes = evaluateBotWake({
      localBots: [localBot, offboardedBot, remoteBot],
      selfDeviceId: 'dev_macbook',
      conversation: dmConv,
      message: humanDmMsg,
    });
    assert.equal(dmWakes.length, 1);
    assert.equal(dmWakes[0]?.bot.id, 'mem_bot_local');
    assert.equal(dmWakes[0]?.reason, 'dm');

    // Self-echo must NEVER wake the bot
    const botSelfMsg: Message = { ...humanDmMsg, id: 'msg_2', sender_member_id: 'mem_bot_local' };
    assert.equal(isSelfEchoMessage(botSelfMsg, 'mem_bot_local', 'dev_macbook'), true);
    const echoWakes = evaluateBotWake({
      localBots: [localBot],
      selfDeviceId: 'dev_macbook',
      conversation: dmConv,
      message: botSelfMsg,
    });
    assert.equal(echoWakes.length, 0);

    // Channel message without mention wakes nobody
    const chanUnmentioned: Message = { ...humanDmMsg, id: 'msg_3', conversation_id: 'conv_chan', mentions: [] };
    assert.equal(
      evaluateBotWake({
        localBots: [localBot, offboardedBot, remoteBot],
        selfDeviceId: 'dev_macbook',
        conversation: chanConv,
        message: chanUnmentioned,
      }).length,
      0,
    );

    // Channel message mentioning all three only wakes active local bot on dev_macbook
    const chanMentioned: Message = {
      ...chanUnmentioned,
      id: 'msg_4',
      mentions: ['mem_bot_local', 'mem_bot_off', 'mem_bot_remote'],
    };
    const chanWakes = evaluateBotWake({
      localBots: [localBot, offboardedBot, remoteBot],
      selfDeviceId: 'dev_macbook',
      conversation: chanConv,
      message: chanMentioned,
      replyInThreadForTopLevelChannel: true,
    });
    assert.equal(chanWakes.length, 1);
    assert.equal(chanWakes[0]?.bot.id, 'mem_bot_local');
    assert.equal(chanWakes[0]?.reason, 'channel_mention');
    assert.equal(chanWakes[0]?.replyRootId, 'msg_4');

    // Thread reply preserves top-level root_id (1-level threads)
    const threadMsg: Message = { ...chanMentioned, id: 'msg_5', root_id: 'msg_4' };
    assert.equal(resolveBotReplyRootId(chanConv, threadMsg, true), 'msg_4');
  });

  it('enforces bounded bot-to-bot hop limit and resets on human intervention', () => {
    const guard = new BotLoopGuard(3);
    const msg: Message = {
      id: 'msg_b',
      conversation_id: 'conv_chan',
      sender_member_id: 'mem_bot_remote',
      sender_device_id: 'dev_macmini',
      client_msg_id: 'cb',
      root_id: null,
      body: '@local-bot ping',
      mentions: ['mem_bot_local'],
      reply_count: 0,
      last_reply_at: null,
      created_at: '2026-12-12T10:00:01.000Z',
    };

    assert.equal(guard.recordMessage(msg, 'bot'), 1);
    assert.equal(guard.recordMessage(msg, 'bot'), 2);
    const hop3 = guard.recordMessage(msg, 'bot');
    assert.equal(hop3, 3);
    assert.equal(guard.isLimitExceeded('conv_chan', null), true);

    const suppressed = evaluateBotWake({
      localBots: [localBot],
      conversation: chanConv,
      message: msg,
      sender: remoteBot,
      consecutiveBotMessages: hop3,
      maxBotHops: guard.limit,
    });
    assert.equal(suppressed.length, 0);

    // Human message resets consecutive bot counter
    assert.equal(guard.recordMessage({ ...msg, sender_member_id: 'mem_alice' }, 'human'), 0);
    assert.equal(guard.isLimitExceeded('conv_chan', null), false);
  });
});

describe('Local-First Dual-Channel Engine (LocalStore + LocalImHub + Outbox + Routing)', () => {
  it('operates in zero-server local-only mode with LocalImHub loopback WS and instant local Bot wake', async () => {
    const store = new MemoryLocalStore();
    const client = new LocalFirstImClient({
      owner: {
        memberId: 'mem_alice_local',
        handle: 'alice',
        displayName: 'Alice Local',
        hostLabel: 'Alice MacBook',
      },
      store,
      localWsServer: { host: '127.0.0.1', port: 0 },
    });

    const { localWsUrl, remoteConnected } = await client.start();
    assert.ok(localWsUrl?.startsWith('ws://127.0.0.1:'));
    assert.equal(remoteConnected, false);

    // Connect a local UI / local Bot worker over loopback WS
    const wsClient = new LocalImHubClient();
    const wsFrames: LocalHubClientFrame[] = [];
    wsClient.onFrame((f) => wsFrames.push(f));
    await wsClient.connect(localWsUrl!);

    try {
      const bot = await client.onboardLocalBot({
        handle: 'assistant',
        display_name: 'Local Assistant',
      });
      assert.equal(bot.locality, 'local');
      assert.equal(bot.syncState, 'local_only');

      const { conversation: dm, created } = await client.getOrCreateDm({
        peer_member_id: bot.id,
      });
      assert.equal(created, true);
      assert.equal(dm.syncState, 'local_only');

      const wokenBotIds: string[] = [];
      client.on('bot.wake', async ({ decision }) => {
        wokenBotIds.push(decision.bot.id);
        await client.sendMessage(decision.conversation.id, {
          body: `Local reply to: ${decision.message.body}`,
          as_bot_id: decision.bot.id,
        });
      });

      const sendRes = await client.sendMessage(dm.id, {
        body: 'Work completely offline!',
      });
      assert.equal(sendRes.message.syncState, 'local_only');
      assert.equal(sendRes.routing.mode, 'local_only');
      assert.deepEqual(sendRes.routing.wokenLocalBots, [bot.id]);
      assert.equal(sendRes.routing.queuedForRemoteSync, false);

      // Wait briefly for async local bot reply and WS frames
      await new Promise((r) => setTimeout(r, 40));

      assert.deepEqual(wokenBotIds, [bot.id]); // No self-echo loop!
      const history = await client.listMessages(dm.id);
      assert.equal(history.length, 2);
      assert.equal(history[0]?.body, 'Work completely offline!');
      assert.equal(history[1]?.sender_member_id, bot.id);
      assert.equal(history[1]?.body, 'Local reply to: Work completely offline!');

      // Zero-server mode produces zero remote outbox items
      assert.equal((await client.getOutbox()).length, 0);
      assert.equal((await client.getSyncStatus()).remoteState, 'disabled');

      // Local loopback WS subscriber received local.hello + domain events
      assert.ok(wsFrames.some((f) => f.type === 'local.hello'));
      assert.ok(wsFrames.some((f) => f.type === 'message.created'));
      assert.ok(wsFrames.some((f) => f.type === 'bot.wake'));
    } finally {
      wsClient.disconnect();
      await client.stop();
    }
  });

  it('distinguishes local vs remote vs mixed group routing and queues remote outbox while offline without blocking', async () => {
    // Point RemoteImClient at a closed localhost port to simulate offline Remote Server
    const remoteClient = new RemoteImClient({
      serverUrl: 'http://127.0.0.1:1',
      keyStore: new MemoryKeyStore(),
      requestTimeoutMs: 200,
    });

    const client = new LocalFirstImClient({
      owner: {
        memberId: 'mem_alice',
        handle: 'alice',
        displayName: 'Alice',
        deviceId: 'dev_macbook',
      },
      remoteClient,
    });

    const { remoteConnected } = await client.start();
    assert.equal(remoteConnected, false);

    try {
      const localBot = await client.onboardLocalBot({
        handle: 'local-coder',
        display_name: 'Local Coder',
      });
      const remoteBot = await client.registerMember(
        makeMember({
          id: 'mem_remote_bot',
          kind: 'bot',
          handle: 'mini-reviewer',
          display_name: 'Mac mini Reviewer',
          owner_member_id: 'mem_bob',
          host_device_id: 'dev_macmini',
          host_label: 'Mac mini',
        }),
        'remote',
        'synced',
      );

      assert.equal(await client.getMemberLocality(localBot.id), 'local');
      assert.equal(await client.getMemberLocality(remoteBot.id), 'remote');

      // 1. Remote-only DM: persists locally as pending_sync & queues outbox, never blocks
      const { conversation: remoteDm } = await client.getOrCreateDm({
        peer_member_id: remoteBot.id,
      });
      const remoteSend = await client.sendMessage(remoteDm.id, {
        body: 'Hey remote bot while server is offline',
      });
      assert.equal(remoteSend.message.syncState, 'pending_sync');
      assert.equal(remoteSend.routing.mode, 'remote_only');
      assert.deepEqual(remoteSend.routing.wokenLocalBots, []);
      assert.deepEqual(remoteSend.routing.remotePendingBots, [remoteBot.id]);
      assert.equal(remoteSend.routing.queuedForRemoteSync, true);

      // 2. Mixed group channel: local bot wakes IMMEDIATELY, remote bot queued for sync
      const mixedChan = await client.createChannel({
        name: 'mixed-team',
        member_ids: [localBot.id, remoteBot.id],
      });

      const localWakes: string[] = [];
      client.on('bot.wake', ({ decision }) => {
        localWakes.push(decision.bot.id);
      });

      const mixedSend = await client.sendMessage(mixedChan.id, {
        body: '@local-coder @mini-reviewer please check build',
        mentions: [localBot.id, remoteBot.id],
      });
      assert.equal(mixedSend.message.syncState, 'pending_sync');
      assert.equal(mixedSend.routing.mode, 'dual');
      assert.deepEqual(mixedSend.routing.wokenLocalBots, [localBot.id]);
      assert.deepEqual(mixedSend.routing.remotePendingBots, [remoteBot.id]);
      assert.deepEqual(localWakes, [localBot.id]);

      // Outbox holds all 5 pending operations: onboard_bot, get_or_create_dm, send_message, create_channel, send_message
      const outbox = await client.getOutbox();
      assert.equal(outbox.length, 5);
      assert.deepEqual(
        outbox.map((i) => i.op.kind),
        ['onboard_bot', 'get_or_create_dm', 'send_message', 'create_channel', 'send_message'],
      );
      const status = await client.getSyncStatus();
      assert.equal(status.remoteConfigured, true);
      assert.equal(status.pendingOutboxCount, 5);
    } finally {
      await client.stop();
    }
  });
});
