export function groupMessages(rows) {
  const out = [];
  for (const r of rows) {
    if (r.role === 'user') {
      out.push({ id: r.id, role: 'user', content: r.content ?? '', created_at: r.created_at });
    } else if (r.role === 'assistant') {
      const content = [];
      if (r.content) content.push({ type: 'text', text: r.content });
      for (const tc of r.tool_calls ? JSON.parse(r.tool_calls) : []) {
        let args = {};
        try { args = JSON.parse(tc.function.arguments || '{}'); } catch { args = {}; }
        content.push({ type: 'tool-call', toolCallId: tc.id, toolName: tc.function.name, args, argsText: tc.function.arguments ?? '' });
      }
      out.push({ id: r.id, role: 'assistant', content, created_at: r.created_at });
    } else if (r.role === 'tool') {
      let part;
      for (let i = out.length - 1; i >= 0 && !part; i--) {
        if (out[i].role !== 'assistant') continue;
        part = out[i].content.find((p) => p.type === 'tool-call' && p.toolCallId === r.tool_call_id);
      }
      if (part) {
        part.result = r.content ?? '';
        part.isError = false;
      } else {
        out.push({
          id: r.id,
          role: 'assistant',
          content: [{ type: 'tool-call', toolCallId: r.tool_call_id, toolName: r.name ?? '', args: {}, argsText: '', result: r.content ?? '', isError: false }],
          created_at: r.created_at,
        });
      }
    }
  }
  return out;
}
