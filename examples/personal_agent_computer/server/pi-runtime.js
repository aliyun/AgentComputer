import { Agent } from '@earendil-works/pi-agent-core';
import { createModels, createProvider } from '@earendil-works/pi-ai';
import { openAICompletionsApi } from '@earendil-works/pi-ai/api/openai-completions.lazy';

export const SYSTEM_PROMPT = '你是用户的个人 Agent。Agent Computer 为你提供了一台持久的云电脑，作为你处理日常工作的工具：你可以在里面管理文件、运行命令和代码、使用浏览器和已安装的应用，文件和登录状态在多次对话之间都会保留，整个工作区是你的“家”。只有当任务需要文件、命令、浏览器或应用时才使用这台电脑；能直接从对话中回答的就直接回答。请实际动手完成任务，而不是只给建议；涉及删除、覆盖、付款或对外提交的操作，先向用户说明再做。用户能在页面右侧看到云电脑桌面，也可以随时接管鼠标键盘。回答使用中文，简洁直接。';
export const MAX_TURNS = 25;
export const TOOL_RESULT_LIMIT = 16000;
export const INTERRUPTED = '（用户中断，未执行）';

const ZERO_USAGE = { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 } };

function textOf(content) {
  return (content ?? []).filter((p) => p.type === 'text').map((p) => p.text).join('');
}

function safeParse(text) {
  try { return JSON.parse(text || '{}'); } catch { return {}; }
}

function timestamp(row) {
  const t = Date.parse(row.created_at ?? '');
  return Number.isNaN(t) ? 0 : t;
}

export function mcpResultText(result) {
  const text = textOf(result.content);
  let out = text || (result.isError ? '(工具返回错误，无文本)' : '(空结果)');
  if (out.length > TOOL_RESULT_LIMIT) out = out.slice(0, TOOL_RESULT_LIMIT) + '\n…(截断)';
  return out;
}

export function toPiTool(tool, mcp) {
  return {
    name: tool.name,
    label: tool.name,
    description: tool.description ?? '',
    parameters: tool.inputSchema ?? { type: 'object', properties: {} },
    execute: async (_toolCallId, params) => {
      const result = await mcp.callTool({ name: tool.name, arguments: params });
      return {
        content: [{ type: 'text', text: mcpResultText(result) }],
        details: { isError: !!result.isError },
        isError: !!result.isError,
      };
    },
  };
}

export function createDashScope(config) {
  const baseUrl = config.dashscopeBaseUrl;
  const model = {
    id: config.dashscopeModel,
    name: config.dashscopeModel,
    api: 'openai-completions',
    provider: 'dashscope',
    baseUrl,
    input: ['text'],
    cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
    reasoning: false,
    contextWindow: 131072,
    maxTokens: 8192,
  };
  const provider = createProvider({
    id: 'dashscope',
    name: 'DashScope',
    baseUrl,
    auth: { apiKey: { name: 'DashScope API Key', resolve: async () => ({ auth: { apiKey: config.dashscopeApiKey } }) } },
    models: [model],
    api: { 'openai-completions': openAICompletionsApi() },
  });
  const models = createModels();
  models.setProvider(provider);
  return { model, streamFn: (m, ctx, opts) => models.streamSimple(m, ctx, opts) };
}

export function withPendingResults(messages) {
  const results = new Set(messages.filter((m) => m.role === 'toolResult').map((m) => m.toolCallId));
  const out = [...messages];
  for (const m of messages) {
    if (m.role !== 'assistant') continue;
    for (const p of m.content) {
      if (p.type === 'toolCall' && !results.has(p.id)) {
        out.push({ role: 'toolResult', toolCallId: p.id, toolName: p.name, content: [{ type: 'text', text: INTERRUPTED }], isError: true, timestamp: 0 });
      }
    }
  }
  return out;
}

export function rowsToPiMessages(rows, model) {
  const out = [];
  for (const r of rows) {
    if (r.role === 'user') {
      out.push({ role: 'user', content: r.content ?? '', timestamp: timestamp(r) });
    } else if (r.role === 'assistant') {
      const content = [];
      if (r.content) content.push({ type: 'text', text: r.content });
      for (const tc of r.tool_calls ? JSON.parse(r.tool_calls) : []) {
        content.push({ type: 'toolCall', id: tc.id, name: tc.function.name, arguments: safeParse(tc.function.arguments) });
      }
      out.push({ role: 'assistant', content, api: model.api, provider: model.provider, model: model.id, usage: ZERO_USAGE, stopReason: 'stop', timestamp: timestamp(r) });
    } else if (r.role === 'tool') {
      out.push({ role: 'toolResult', toolCallId: r.tool_call_id, toolName: r.name ?? '', content: [{ type: 'text', text: r.content ?? '' }], isError: false, timestamp: timestamp(r) });
    }
  }
  return withPendingResults(out);
}

export function piMessagesToRows(messages) {
  const rows = [];
  for (const m of messages) {
    if (m.role === 'user') {
      rows.push({ role: 'user', content: typeof m.content === 'string' ? m.content : textOf(m.content) });
    } else if (m.role === 'assistant') {
      const calls = m.content
        .filter((p) => p.type === 'toolCall')
        .map((p) => ({ id: p.id, type: 'function', function: { name: p.name, arguments: JSON.stringify(p.arguments ?? {}) } }));
      rows.push({ role: 'assistant', content: textOf(m.content), toolCalls: calls.length ? calls : null });
    } else if (m.role === 'toolResult') {
      rows.push({ role: 'tool', toolCallId: m.toolCallId, name: m.toolName, content: textOf(m.content) });
    }
  }
  return rows;
}

function resultSummary(result) {
  return (result?.content ?? []).filter((p) => p.type === 'text').map((p) => p.text).join('\n').slice(0, 500);
}

function defaultAgentFactory(options) {
  return new Agent(options);
}

export function createPiRuntime({ config, db, mcp, agentFactory = defaultAgentFactory }) {
  const { model, streamFn } = createDashScope(config);
  let cachedTools = null;

  async function piTools() {
    if (!cachedTools) {
      const { tools } = await mcp.listTools();
      cachedTools = tools.map((t) => toPiTool(t, mcp));
    }
    return cachedTools;
  }

  return {
    async runTurn({ userText, emit, signal }) {
      if (signal?.aborted) return { stopped: true };
      const history = rowsToPiMessages(db.listMessages(), model);
      let turns = 0;
      const agent = agentFactory({
        initialState: { model, systemPrompt: SYSTEM_PROMPT, tools: await piTools(), messages: history, thinkingLevel: 'off' },
        streamFn,
        getApiKey: async () => config.dashscopeApiKey,
        finishTurn: () => (++turns >= MAX_TURNS ? { action: 'end' } : undefined),
      });
      const unsubscribe = agent.subscribe((ev) => {
        if (ev.type === 'message_update') {
          const e = ev.assistantMessageEvent;
          if (e.type === 'text_delta') emit('text', { text: e.delta });
          else if (e.type === 'thinking_delta') emit('thinking', { text: e.delta });
        } else if (ev.type === 'tool_execution_start') {
          emit('tool_start', { id: ev.toolCallId, name: ev.toolName, args: ev.args });
        } else if (ev.type === 'tool_execution_end') {
          emit('tool_end', { id: ev.toolCallId, name: ev.toolName, ok: !ev.isError, result: resultSummary(ev.result) });
        }
      });
      const onAbort = () => agent.abort();
      signal?.addEventListener('abort', onAbort, { once: true });
      try {
        await agent.prompt(userText);
      } finally {
        signal?.removeEventListener('abort', onAbort);
        unsubscribe?.();
      }
      const fresh = agent.state.messages.filter((m) => m.role !== 'system').slice(history.length);
      for (const row of piMessagesToRows(withPendingResults(fresh))) db.addMessage(row);
      return { stopped: !!signal?.aborted };
    },
  };
}
