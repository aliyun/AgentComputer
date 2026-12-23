import { test } from 'node:test';
import assert from 'node:assert/strict';
import { loadConfig } from '../server/config.js';

const base = { DASHSCOPE_API_KEY: 'k', AGENT_COMPUTER_API_TOKEN: 't', APP_PASSWORD: 'p' };

test('missing required env throws', () => {
  assert.throws(() => loadConfig({}), /DASHSCOPE_API_KEY/);
  assert.throws(() => loadConfig({ DASHSCOPE_API_KEY: 'k' }), /AGENT_COMPUTER_API_TOKEN/);
});

test('defaults', () => {
  const c = loadConfig(base);
  assert.equal(c.dashscopeModel, 'qwen4-max');
  assert.equal(c.agcUrl, 'http://127.0.0.1:8080');
  assert.equal(c.agcToken, 't');
  assert.equal(c.port, 3000);
  assert.equal(c.dbPath, './data/personal-agent-computer.db');
});

test('agcUrl trailing slash stripped', () => {
  assert.equal(loadConfig({ ...base, AGENT_COMPUTER_API_URL: 'http://x:8080/' }).agcUrl, 'http://x:8080');
});
