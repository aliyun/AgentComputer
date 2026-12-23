import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createServer } from '../server/app.js';
import { openDb } from '../server/db.js';
import { sessionToken } from '../server/auth.js';

const config = { appPassword: 'pw', port: 0, dbPath: ':memory:' };

function setup({ agc, agent } = {}) {
  const db = openDb(':memory:');
  const server = createServer({
    config,
    db,
    agc: agc ?? { computer: async () => null, wake: async () => {} },
    agent: agent ?? { runTurn: async ({ emit }) => { emit('text', { text: 'hi' }); } },
  });
  return new Promise((resolve) => {
    server.listen(0, '127.0.0.1', () => {
      resolve({ base: `http://127.0.0.1:${server.address().port}`, db, server, cookie: `bb_session=${sessionToken('pw')}` });
    });
  });
}

test('health is open, messages need auth', async () => {
  const { base, server } = await setup();
  assert.equal((await fetch(`${base}/api/health`)).status, 200);
  assert.equal((await fetch(`${base}/api/messages`)).status, 401);
  server.close();
});

test('login flow and grouped history', async () => {
  const { base, server, cookie, db } = await setup();
  assert.equal((await fetch(`${base}/api/login`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{"password":"wrong"}' })).status, 401);
  const ok = await fetch(`${base}/api/login`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{"password":"pw"}' });
  assert.equal(ok.status, 200);
  assert.match(ok.headers.get('set-cookie'), /bb_session=/);
  db.addMessage({ role: 'user', content: 'hi' });
  db.addMessage({ role: 'assistant', content: 'ok' });
  const body = await (await fetch(`${base}/api/messages`, { headers: { Cookie: cookie } })).json();
  assert.equal(body.length, 2);
  assert.deepEqual(body[1].content, [{ type: 'text', text: 'ok' }]);
  server.close();
});

test('chat streams SSE, computer state, clear', async () => {
  const { base, server, cookie, db } = await setup({ agc: { computer: async () => ({ id: 'c1', status: 'frozen' }), wake: async () => {} } });
  const resp = await fetch(`${base}/api/chat`, { method: 'POST', headers: { 'Content-Type': 'application/json', Cookie: cookie }, body: '{"text":"hello"}' });
  assert.match(resp.headers.get('content-type'), /text\/event-stream/);
  const body = await resp.text();
  assert.match(body, /event: text/);
  assert.match(body, /event: done/);
  const state = await (await fetch(`${base}/api/computer`, { headers: { Cookie: cookie } })).json();
  assert.deepEqual(state, { state: 'frozen', id: 'c1' });
  assert.equal((await fetch(`${base}/api/messages`, { method: 'DELETE', headers: { Cookie: cookie } })).status, 200);
  assert.equal(db.listMessages().length, 0);
  server.close();
});

test('computer unreachable', async () => {
  const { base, server, cookie } = await setup({ agc: { computer: async () => { throw new Error('ECONNREFUSED'); }, wake: async () => {} } });
  assert.deepEqual(await (await fetch(`${base}/api/computer`, { headers: { Cookie: cookie } })).json(), { state: 'unreachable' });
  server.close();
});
