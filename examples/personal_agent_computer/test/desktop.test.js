import { test } from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import { WebSocketServer, WebSocket } from 'ws';
import { attachDesktopProxy } from '../server/desktop.js';
import { sessionToken } from '../server/auth.js';

function listen(server) {
  return new Promise((resolve) => server.listen(0, '127.0.0.1', () => resolve(server.address().port)));
}

async function fakeUpstream() {
  const server = http.createServer();
  const wss = new WebSocketServer({ server });
  wss.on('connection', (ws) => ws.on('message', (data) => ws.send(data, { binary: true })));
  const port = await listen(server);
  return { port, close: () => new Promise((r) => { wss.close(); server.close(r); }) };
}

function connect(port, authed = true) {
  return new WebSocket(`ws://127.0.0.1:${port}/api/desktop`, { headers: authed ? { Cookie: `bb_session=${sessionToken('pw')}` } : {} });
}

test('proxies binary frames and rejects unauthenticated upgrades', async () => {
  const up = await fakeUpstream();
  const proxy = http.createServer();
  attachDesktopProxy(proxy, { agc: { baseUrl: `http://127.0.0.1:${up.port}`, cookieHeader: () => 'session=agc', computer: async () => ({ id: 'c1', status: 'running' }) }, password: 'pw' });
  const port = await listen(proxy);
  const client = connect(port);
  const echo = await new Promise((resolve, reject) => {
    client.on('open', () => client.send(Buffer.from('RFB 003.008\n')));
    client.on('message', (data) => resolve(data.toString()));
    client.on('error', reject);
    setTimeout(() => reject(new Error('timeout')), 5000);
  });
  assert.equal(echo, 'RFB 003.008\n');
  client.close();
  const anon = connect(port, false);
  const status = await new Promise((resolve, reject) => {
    anon.on('unexpected-response', (req, res) => resolve(res.statusCode));
    anon.on('open', () => reject(new Error('should not open')));
    setTimeout(() => reject(new Error('timeout')), 5000);
  });
  assert.equal(status, 401);
  await new Promise((r) => proxy.close(r));
  await up.close();
});

test('frozen computer closes with 4001', async () => {
  const proxy = http.createServer();
  attachDesktopProxy(proxy, { agc: { baseUrl: 'http://x', cookieHeader: () => '', computer: async () => ({ id: 'c1', status: 'frozen' }) }, password: 'pw' });
  const port = await listen(proxy);
  const client = connect(port);
  const code = await new Promise((resolve, reject) => {
    client.on('close', (c) => resolve(c));
    client.on('error', () => {});
    setTimeout(() => reject(new Error('timeout')), 5000);
  });
  assert.equal(code, 4001);
  await new Promise((r) => proxy.close(r));
});
