import http from 'node:http';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import express from 'express';
import { checkPassword, sessionToken, isAuthed } from './auth.js';
import { attachDesktopProxy } from './desktop.js';
import { groupMessages } from './history.js';

const __dirname = path.dirname(fileURLToPath(import.meta.url));

export function createServer({ config, db, agc, agent }) {
  const app = express();
  app.use(express.json());
  let busy = null;

  app.get('/api/health', (req, res) => res.json({ ok: true }));

  app.post('/api/login', (req, res) => {
    if (!checkPassword(req.body?.password, config.appPassword)) return res.status(401).json({ error: 'wrong password' });
    res.setHeader('Set-Cookie', `bb_session=${sessionToken(config.appPassword)}; HttpOnly; Path=/; SameSite=Strict; Max-Age=604800`);
    res.json({ ok: true });
  });

  app.use('/api', (req, res, next) => {
    if (req.path === '/health' || req.path === '/login') return next();
    if (!isAuthed(req, config.appPassword)) return res.status(401).json({ error: 'unauthorized' });
    next();
  });

  app.get('/api/messages', (req, res) => res.json(groupMessages(db.listMessages())));
  app.delete('/api/messages', (req, res) => { db.clearMessages(); res.json({ ok: true }); });

  app.get('/api/computer', async (req, res) => {
    try {
      const c = await agc.computer();
      res.json({ state: c ? c.status : 'none', id: c?.id ?? null });
    } catch {
      res.json({ state: 'unreachable' });
    }
  });

  app.post('/api/computer/wake', async (req, res) => {
    try {
      const c = await agc.computer();
      if (!c) return res.status(409).json({ error: '云电脑尚未创建，给 Agent 一个任务，它会在这台电脑上工作' });
      await agc.wake(c.id);
      res.status(204).end();
    } catch (err) {
      res.status(502).json({ error: err.message });
    }
  });

  app.post('/api/chat', async (req, res) => {
    const text = req.body?.text;
    if (!text || typeof text !== 'string') return res.status(400).json({ error: 'text required' });
    if (busy) return res.status(409).json({ error: 'Agent 正在处理上一个任务' });
    res.writeHead(200, { 'Content-Type': 'text/event-stream', 'Cache-Control': 'no-cache', Connection: 'keep-alive', 'X-Accel-Buffering': 'no' });
    const ac = new AbortController();
    busy = ac;
    const emit = (event, data) => res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);
    res.on('close', () => { if (!res.writableEnded) ac.abort(); });
    try {
      await agent.runTurn({ userText: text, emit, signal: ac.signal });
      emit('done', {});
    } catch (err) {
      if (ac.signal.aborted) emit('done', { stopped: true });
      else emit('error', { message: err.message });
    } finally {
      busy = null;
      res.end();
    }
  });

  app.post('/api/chat/stop', (req, res) => { busy?.abort(); res.json({ ok: true }); });

  const webDist = path.join(__dirname, '../web/dist');
  app.use(express.static(webDist));
  app.use((req, res, next) => {
    if (req.method !== 'GET' || !req.accepts('html')) return next();
    res.sendFile(path.join(webDist, 'index.html'));
  });

  const server = http.createServer(app);
  attachDesktopProxy(server, { agc, password: config.appPassword });
  return server;
}
