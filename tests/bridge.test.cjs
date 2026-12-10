const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

const source = fs.readFileSync(path.join(__dirname, '../web/bridge.js'), 'utf8');

function bridgeFixture(options = {}) {
  const origin = 'http://cpa.test';
  const auth = options.auth === undefined ? { managementKey:'fixture-key', rememberPassword:true, apiBase:origin } : options.auth;
  const legacy = options.legacy === undefined ? null : options.legacy;
  const listeners = new Map(), timers = new Map();
  const messages = [], fetches = [];
  let now = 0, nextID = 0;
  const parent = { postMessage: (data, target) => {
    assert.equal(target, origin);
    messages.push(data);
  } };
  const window = { parent, addEventListener: (name, listener) => listeners.set(name, listener) };
  vm.runInNewContext(source, {
    window, location: { origin, host:'cpa.test' }, crypto: { randomUUID: () => String(++nextID) }, URL,
    localStorage: { getItem: name => name === 'cli-proxy-auth' ? (auth === null ? null : JSON.stringify({ state:auth }))
      : name === 'managementKey' ? (legacy === null ? null : JSON.stringify(legacy)) : null },
    setTimeout: (callback, delay) => {
      const id = ++nextID;
      timers.set(id, { callback, due:now + delay });
      return id;
    },
    clearTimeout: id => timers.delete(id),
    fetch: async (url, options) => {
      fetches.push({ url, options });
      return { ok:true, json:async () => ({ path:url }) };
    },
  });
  return {
    api:window.customHeaderAPI, reset:window.customHeaderBridge.reset, messages, fetches, timers,
    reply(index, data, status = 200, overrides = {}) {
      listeners.get('message')({ source:parent, origin,
        data:{ type:'cpamp:plugin-api-response', id:messages[index].id, status, data }, ...overrides });
    },
    close() { listeners.get('pagehide')(); },
    async advance(ms) {
      const end = now + ms;
      // Flush promise continuations between timer callbacks, as the browser does.
      await new Promise(setImmediate);
      while (true) {
        const next = [...timers].sort((a, b) => a[1].due - b[1].due)[0];
        if (!next || next[1].due > end) break;
        now = next[1].due;
        timers.delete(next[0]);
        next[1].callback();
        await new Promise(setImmediate);
      }
      now = end;
    },
  };
}

test('a fast initial response gives the slower parallel read the full request timeout', async () => {
  const fixture = bridgeFixture();
  const records = { records:[{ id:'record-1' }] }, status = { applied:{} };
  const result = Promise.allSettled([fixture.api('records'), fixture.api('status')]);
  fixture.reply(0, records);
  await fixture.advance(2500);
  fixture.reply(1, status);
  assert.deepEqual(await result, [
    { status:'fulfilled', value:records }, { status:'fulfilled', value:status },
  ]);
  assert.equal(fixture.fetches.length, 0);
  assert.equal(fixture.timers.size, 0);
});

test('both initial reads fall back when the parent has no bridge', async () => {
  const fixture = bridgeFixture();
  const result = Promise.allSettled([fixture.api('records'), fixture.api('status')]);
  await fixture.advance(1500);
  assert.deepEqual(await result, ['records', 'status'].map(name => ({
    status:'fulfilled', value:{ path:`/v0/management/custom-header/${name}` },
  })));
  assert.equal(fixture.fetches.length, 2);
  for (const { options } of fixture.fetches) {
    assert.equal(options.headers.Authorization, 'Bearer fixture-key');
  }
  assert.equal(fixture.timers.size, 0);
});

test('an HTTP error still confirms that the bridge can answer parallel reads', async () => {
  const fixture = bridgeFixture();
  const result = Promise.allSettled([fixture.api('records'), fixture.api('status')]);
  fixture.reply(0, { message:'Unauthorized' }, 401);
  await fixture.advance(2500);
  fixture.reply(1, { applied:{} });
  const [records, status] = await result;
  assert.equal(records.status, 'rejected');
  assert.equal(records.reason.status, 401);
  assert.equal(status.status, 'fulfilled');
  assert.equal(fixture.fetches.length, 0);
  assert.equal(fixture.timers.size, 0);
});

test('an unanswered read on a confirmed bridge times out after 15 seconds without replay', async () => {
  const fixture = bridgeFixture();
  let settled = false;
  const result = Promise.allSettled([fixture.api('records'), fixture.api('status')]);
  result.then(() => { settled = true; });
  fixture.reply(0, { records:[] });
  await fixture.advance(14999);
  assert.equal(settled, false);
  await fixture.advance(1);
  const [, status] = await result;
  assert.equal(status.status, 'rejected');
  assert.equal(status.reason.bridgeUnavailable, false);
  fixture.reply(1, { applied:{} }); // A late reply must not revive the expired request.
  assert.equal(fixture.fetches.length, 0);
  assert.equal(fixture.timers.size, 0);
});

for (const confirmed of [false, true]) {
  test(`a mutation gets 15 seconds and is never replayed (bridge confirmed: ${confirmed})`, async () => {
    const fixture = bridgeFixture();
    if (confirmed) {
      const read = fixture.api('records');
      fixture.reply(0, { records:[] });
      await read;
    }
    let settled = false;
    const result = Promise.allSettled([fixture.api('apply', { record_id:'record-1' })]);
    result.then(() => { settled = true; });
    await fixture.advance(14999);
    assert.equal(settled, false);
    await fixture.advance(1);
    const [outcome] = await result;
    assert.equal(outcome.status, 'rejected');
    assert.equal(outcome.reason.bridgeUnavailable, false);
    assert.match(outcome.reason.message, /请刷新后检查操作状态/);
    assert.equal(fixture.messages.filter(message => message.method === 'POST').length, 1);
    assert.equal(fixture.fetches.length, 0);
    assert.equal(fixture.timers.size, 0);
  });
}

test('pagehide cancels the extended timeout and rejects pending reads without fallback', async () => {
  const fixture = bridgeFixture();
  const result = Promise.allSettled([fixture.api('records'), fixture.api('status')]);
  fixture.reply(0, { records:[] });
  await fixture.advance(2500);
  fixture.close();
  const [, status] = await result;
  assert.equal(status.status, 'rejected');
  assert.match(status.reason.message, /页面已关闭/);
  assert.equal(fixture.timers.size, 0);
  assert.equal(fixture.fetches.length, 0);
});

test('messages from a different origin or window cannot establish the bridge', async () => {
  const fixture = bridgeFixture();
  const result = Promise.allSettled([fixture.api('records'), fixture.api('status')]);
  fixture.reply(0, { records:[] }, 200, { origin:'http://untrusted.test' });
  fixture.reply(1, { applied:{} }, 200, { source:{} });
  await fixture.advance(1500);
  assert.deepEqual((await result).map(outcome => outcome.status), ['fulfilled', 'fulfilled']);
  assert.equal(fixture.fetches.length, 2);
});

test('rememberPassword false does not reuse a stale legacy key', async () => {
  const fixture = bridgeFixture({ auth:{ managementKey:'new-key', rememberPassword:false, apiBase:'http://cpa.test' }, legacy:'legacy-key' });
  const result = fixture.api('records');
  await fixture.advance(1500);
  await result;
  assert.equal(fixture.fetches.length, 1);
  assert.equal(fixture.fetches[0].options.headers.Authorization, undefined);
});

test('an explicit refresh re-probes after the bridge was marked unavailable', async () => {
  const fixture = bridgeFixture();
  const first = fixture.api('records');
  await fixture.advance(1500);
  await first;
  assert.equal(fixture.fetches.length, 1);
  fixture.reset();
  const second = fixture.api('status');
  assert.equal(fixture.messages.length, 2);
  fixture.reply(1, { applied:{} });
  assert.deepEqual(await second, { applied:{} });
  assert.equal(fixture.fetches.length, 1);
});
