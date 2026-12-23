export function initialState(history) {
  return {
    messages: (history ?? []).map((m) => ({ id: String(m.id), role: m.role, content: m.content })),
    isRunning: false,
    error: null,
  };
}

export function startTurn(state, text) {
  const stamp = Date.now();
  return {
    ...state,
    error: null,
    isRunning: true,
    messages: [
      ...state.messages,
      { id: `u-${stamp}`, role: 'user', content: text },
      { id: `a-${stamp}`, role: 'assistant', content: [] },
    ],
  };
}

function updateLast(state, update) {
  const messages = [...state.messages];
  messages[messages.length - 1] = update(messages[messages.length - 1]);
  return { ...state, messages };
}

export function applyEvent(state, { event, data }) {
  switch (event) {
    case 'text':
      return updateLast(state, (m) => {
        const parts = [...m.content];
        const last = parts[parts.length - 1];
        if (last?.type === 'text') parts[parts.length - 1] = { ...last, text: last.text + data.text };
        else parts.push({ type: 'text', text: data.text });
        return { ...m, content: parts };
      });
    case 'thinking':
      return updateLast(state, (m) => {
        const parts = [...m.content];
        const last = parts[parts.length - 1];
        if (last?.type === 'reasoning') parts[parts.length - 1] = { ...last, text: last.text + data.text };
        else parts.push({ type: 'reasoning', text: data.text });
        return { ...m, content: parts };
      });
    case 'tool_start':
      return updateLast(state, (m) => ({
        ...m,
        content: [
          ...m.content,
          { type: 'tool-call', toolCallId: data.id, toolName: data.name, args: data.args, argsText: JSON.stringify(data.args ?? {}) },
        ],
      }));
    case 'tool_end':
      return updateLast(state, (m) => ({
        ...m,
        content: m.content.map((p) => (p.type === 'tool-call' && p.toolCallId === data.id ? { ...p, result: data.result, isError: !data.ok } : p)),
      }));
    case 'error':
      return { ...state, isRunning: false, error: data.message };
    case 'done':
      return { ...state, isRunning: false };
    default:
      return state;
  }
}

export function canClear(state) {
  return !state.isRunning;
}

export function canSend(state, text) {
  return !!String(text ?? '').trim() && !state?.isRunning;
}
