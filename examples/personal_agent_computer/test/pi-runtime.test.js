import { test } from 'node:test';
import assert from 'node:assert/strict';
import { openDb } from '../server/db.js';
import { INTERRUPTED, MAX_TURNS, SYSTEM_PROMPT, createPiRuntime, mcpResultText, piMessagesToRows, rowsToPiMessages, toPiTool } from '../server/pi-runtime.js';

const config = { dashscopeApiKey: 'sk-test', dashscopeModel: 'qwen4-max', dashscopeBaseUrl: 'https://dashscope.aliyuncs.com/compatible-mode/v1' };

function fakeAgentFactory(script) {
  const factory = (opts) => {
    let listener = () => {};
    const agent = {
      options: opts,
      state: { messages: [] },
      subscribe(fn) { listener = fn; return () => {}; },
      abort() {},
      async prompt(text) {
        agent.state.messages = [...opts.initialState.messages, { role: 'user', content: text, timestamp: 1 }];
        for (const step of script) {
          if (typeof step === 'function') await step(agent, listener);
          else listener(step);
        }
      },
    };
    factory.last = agent;
    return agent;
  };
  factory.last = null;
  return factory;
}

const textDelta = (text) => ({ type: 'message_update', assistantMessageEvent: { type: 'text_delta', delta: text } });
const usage = { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 };

function fakeMcp() {
  return {
    listTools: async () => ({ tools: [{ name: 'echo', description: '回声', inputSchema: { type: 'object', properties: { text: { type: 'string' } } } }] }),
    callTool: async (p) => ({ content: [{ type: 'text', text: `ECHO:${p.arguments.text}` }] }),
  };
}

test('toPiTool maps MCP tool and result', async () => {
  const tool = toPiTool({ name: 'echo', description: '回声', inputSchema: { type: 'object' } }, fakeMcp());
  const result = await tool.execute('call1', { text: 'hi' });
  assert.deepEqual(result.content, [{ type: 'text', text: 'ECHO:hi' }]);
  assert.equal(result.isError, false);
});

test('mcpResultText truncates and flags errors', () => {
  assert.equal(mcpResultText({ content: [{ type: 'text', text: 'x'.repeat(20000) }] }).length < 16100, true);
  assert.equal(mcpResultText({ isError: true, content: [] }), '(工具返回错误，无文本)');
});

test('rowsToPiMessages roundtrip with pending result filled', () => {
  const rows = [
    { role: 'user', content: 'hi', created_at: '2026-12-13 00:00:00' },
    { role: 'assistant', content: '', tool_calls: '[{"id":"c1","type":"function","function":{"name":"echo","arguments":"{\\"text\\":\\"a\\"}"}}]', created_at: '2026-12-13 00:00:01' },
  ];
  const model = { id: 'qwen4-max', api: 'openai-completions', provider: 'dashscope' };
  const pi = rowsToPiMessages(rows, model);
  assert.equal(pi.length, 3);
  assert.equal(pi[2].role, 'toolResult');
  assert.equal(pi[2].content[0].text, INTERRUPTED);
  const back = piMessagesToRows(pi);
  assert.equal(back[2].role, 'tool');
  assert.equal(back[2].content, INTERRUPTED);
});

test('runTurn emits SSE events and persists messages', async () => {
  const db = openDb(':memory:');
  const factory = fakeAgentFactory([
    textDelta('我来'),
    { type: 'tool_execution_start', toolCallId: 'c1', toolName: 'echo', args: { text: 'x' } },
    (agent) => agent.state.messages.push({ role: 'assistant', content: [{ type: 'text', text: '我来' }, { type: 'toolCall', id: 'c1', name: 'echo', arguments: { text: 'x' } }], api: 'openai-completions', provider: 'dashscope', model: 'qwen4-max', usage, stopReason: 'toolUse', timestamp: 2 }),
    { type: 'tool_execution_end', toolCallId: 'c1', toolName: 'echo', isError: false, result: { content: [{ type: 'text', text: 'ECHO:x' }] } },
    textDelta('完成'),
    (agent) => {
      agent.state.messages.push({ role: 'toolResult', toolCallId: 'c1', toolName: 'echo', content: [{ type: 'text', text: 'ECHO:x' }], isError: false, timestamp: 3 });
      agent.state.messages.push({ role: 'assistant', content: [{ type: 'text', text: '完成' }], api: 'openai-completions', provider: 'dashscope', model: 'qwen4-max', usage, stopReason: 'stop', timestamp: 4 });
    },
  ]);
  const runtime = createPiRuntime({ config, db, mcp: fakeMcp(), agentFactory: factory });
  const events = [];
  await runtime.runTurn({ userText: '你好', emit: (ev, data) => events.push({ ev, data }), signal: undefined });
  assert.ok(events.some((e) => e.ev === 'text' && e.data.text === '我来'));
  assert.ok(events.some((e) => e.ev === 'tool_start' && e.data.id === 'c1'));
  assert.ok(events.some((e) => e.ev === 'tool_end' && e.data.ok === true && e.data.result === 'ECHO:x'));
  const rows = db.listMessages();
  assert.deepEqual(rows.map((r) => r.role), ['user', 'assistant', 'tool', 'assistant']);
  assert.equal(factory.last.options.initialState.systemPrompt, SYSTEM_PROMPT);
  assert.equal(factory.last.options.initialState.tools[0].name, 'echo');
  db.close();
});

test('runTurn with abort fills interrupted tool result', async () => {
  const db = openDb(':memory:');
  const ac = new AbortController();
  const factory = fakeAgentFactory([
    (agent) => {
      agent.state.messages.push({ role: 'assistant', content: [{ type: 'toolCall', id: 'c9', name: 'echo', arguments: { text: 'y' } }], api: 'openai-completions', provider: 'dashscope', model: 'qwen4-max', usage, stopReason: 'aborted', timestamp: 2 });
      ac.abort();
    },
  ]);
  const runtime = createPiRuntime({ config, db, mcp: fakeMcp(), agentFactory: factory });
  const out = await runtime.runTurn({ userText: '停', emit: () => {}, signal: ac.signal });
  assert.equal(out.stopped, true);
  const rows = db.listMessages();
  assert.deepEqual(rows.map((r) => r.role), ['user', 'assistant', 'tool']);
  assert.equal(rows[2].content, INTERRUPTED);
  db.close();
});

test('finishTurn ends at MAX_TURNS', async () => {
  const db = openDb(':memory:');
  const factory = fakeAgentFactory([]);
  const runtime = createPiRuntime({ config, db, mcp: fakeMcp(), agentFactory: factory });
  await runtime.runTurn({ userText: 'x', emit: () => {}, signal: undefined });
  const finish = factory.last.options.finishTurn;
  for (let i = 1; i < MAX_TURNS; i++) assert.equal(finish(), undefined);
  assert.deepEqual(finish(), { action: 'end' });
  db.close();
});
