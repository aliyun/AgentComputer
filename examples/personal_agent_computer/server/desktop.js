import { WebSocketServer, WebSocket } from 'ws';
import { isAuthed } from './auth.js';

export function attachDesktopProxy(server, { agc, password, path = '/api/desktop' }) {
  const wss = new WebSocketServer({ noServer: true });
  server.on('upgrade', (req, socket, head) => {
    const { pathname } = new URL(req.url, 'http://localhost');
    if (pathname !== path) return;
    if (!isAuthed(req, password)) {
      socket.write('HTTP/1.1 401 Unauthorized\r\n\r\n');
      socket.destroy();
      return;
    }
    wss.handleUpgrade(req, socket, head, (client) => {
      handle(client, req).catch(() => client.close(4002, 'unreachable'));
    });
  });

  async function handle(client, req) {
    let computer;
    try { computer = await agc.computer(); } catch { client.close(4002, 'unreachable'); return; }
    if (!computer) { client.close(4001, 'none'); return; }
    if (computer.status !== 'running') { client.close(4001, computer.status); return; }
    const url = `${agc.baseUrl.replace(/^http/, 'ws')}/admin/api/containers/${computer.id}/desktop`;
    const protocols = (req.headers['sec-websocket-protocol'] ?? '').split(',').map((s) => s.trim()).filter(Boolean);
    const upstream = new WebSocket(url, protocols.length ? protocols : undefined, {
      headers: { Cookie: agc.cookieHeader(), Origin: agc.baseUrl },
    });
    upstream.binaryType = 'nodebuffer';
    let opened = false;
    const pending = [];
    upstream.on('open', () => {
      opened = true;
      for (const { data, isBinary } of pending) upstream.send(data, { binary: isBinary });
      pending.length = 0;
    });
    upstream.on('message', (data, isBinary) => {
      if (client.readyState === WebSocket.OPEN) client.send(data, { binary: isBinary });
    });
    upstream.on('close', (code, reason) => {
      client.close(opened ? 4000 : 4002, reason.toString().slice(0, 100) || 'upstream closed');
    });
    upstream.on('error', () => client.close(4002, 'upstream error'));
    client.on('message', (data, isBinary) => {
      if (opened) upstream.send(data, { binary: isBinary });
      else pending.push({ data, isBinary });
    });
    client.on('close', () => upstream.close());
    client.on('error', () => upstream.close());
  }
  return wss;
}
