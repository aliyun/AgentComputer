import { test } from 'node:test';
import assert from 'node:assert/strict';
import { AgcClient } from '../server/agc.js';

function resp({ status = 200, body = {}, cookies = [] }) {
  return { ok: status >= 200 && status < 300, status, headers: { getSetCookie: () => cookies }, json: async () => body, text: async () => JSON.stringify(body) };
}

function fakeFetch(queue) {
  const calls = [];
  return { calls, fetchImpl: async (url, opts) => { calls.push({ url, opts }); return queue.shift(); } };
}

test('login then list containers', async () => {
  const { calls, fetchImpl } = fakeFetch([resp({ cookies: ['session=abc; Path=/'] }), resp({ body: [{ id: 'c1', status: 'running' }] })]);
  const agc = new AgcClient({ agcUrl: 'http://x', agcToken: 't', fetchImpl });
  const c = await agc.computer();
  assert.equal(c.id, 'c1');
  assert.equal(calls[0].url, 'http://x/admin/api/login');
  assert.equal(calls[1].opts.headers.Cookie, 'session=abc');
});

test('401 triggers relogin and retry once', async () => {
  const { calls, fetchImpl } = fakeFetch([resp({ cookies: ['session=old; Path=/'] }), resp({ status: 401 }), resp({ cookies: ['session=new; Path=/'] }), resp({ body: [] })]);
  const agc = new AgcClient({ agcUrl: 'http://x', agcToken: 't', fetchImpl });
  assert.equal(await agc.computer(), null);
  assert.equal(calls.length, 4);
  assert.equal(calls[3].opts.headers.Cookie, 'session=new');
});

test('wake posts with origin and expects 204', async () => {
  const { calls, fetchImpl } = fakeFetch([resp({ cookies: ['session=abc; Path=/'] }), resp({ status: 204 })]);
  const agc = new AgcClient({ agcUrl: 'http://x', agcToken: 't', fetchImpl });
  await agc.wake('c1');
  assert.equal(calls[1].url, 'http://x/admin/api/containers/c1/wake');
  assert.equal(calls[1].opts.method, 'POST');
  assert.equal(calls[1].opts.headers.Origin, 'http://x');
});

test('wake failure throws', async () => {
  const { fetchImpl } = fakeFetch([resp({ cookies: ['session=abc; Path=/'] }), resp({ status: 409, body: { error: 'not available' } })]);
  const agc = new AgcClient({ agcUrl: 'http://x', agcToken: 't', fetchImpl });
  await assert.rejects(() => agc.wake('c1'), /wake failed/);
});
