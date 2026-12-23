import { test } from 'node:test';
import assert from 'node:assert/strict';
import { openDb } from '../server/db.js';
import { groupMessages } from '../server/history.js';

test('message roundtrip and clear', () => {
  const db = openDb(':memory:');
  db.addMessage({ role: 'user', content: '你好' });
  const calls = [{ id: 'c1', type: 'function', function: { name: 'run_shell_cmd', arguments: '{"cmd":"pwd"}' } }];
  db.addMessage({ role: 'assistant', content: '', toolCalls: calls });
  db.addMessage({ role: 'tool', toolCallId: 'c1', name: 'run_shell_cmd', content: '/home' });
  db.addMessage({ role: 'assistant', content: '完成' });
  const rows = db.listMessages();
  assert.equal(rows.length, 4);
  assert.deepEqual(JSON.parse(rows[1].tool_calls), calls);
  db.clearMessages();
  assert.equal(db.listMessages().length, 0);
  db.close();
});

test('groups rows into thread messages with tool-call parts', () => {
  const db = openDb(':memory:');
  db.addMessage({ role: 'user', content: '打开 example.com' });
  db.addMessage({ role: 'assistant', content: '我来打开', toolCalls: [{ id: 'c1', type: 'function', function: { name: 'playwright_browser_navigate', arguments: '{"url":"https://example.com"}' } }] });
  db.addMessage({ role: 'tool', toolCallId: 'c1', name: 'playwright_browser_navigate', content: 'Page Title: Example Domain' });
  const grouped = groupMessages(db.listMessages());
  assert.equal(grouped.length, 2);
  const part = grouped[1].content[1];
  assert.equal(part.type, 'tool-call');
  assert.equal(part.toolCallId, 'c1');
  assert.deepEqual(part.args, { url: 'https://example.com' });
  assert.equal(part.result, 'Page Title: Example Domain');
  db.close();
});

test('orphan tool row becomes its own tool-call message', () => {
  const grouped = groupMessages([{ id: 7, role: 'tool', tool_call_id: 'x', name: 't', content: 'r', created_at: '2026-12-13 00:00:00' }]);
  assert.equal(grouped.length, 1);
  assert.equal(grouped[0].content[0].toolCallId, 'x');
  assert.equal(grouped[0].content[0].result, 'r');
});
