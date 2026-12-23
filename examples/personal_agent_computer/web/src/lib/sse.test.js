import { describe, it, expect } from 'vitest';
import { parseSseBlock, streamChat } from './sse.js';

describe('parseSseBlock', () => {
  it('parses event and json data', () => {
    expect(parseSseBlock('event: text\ndata: {"text":"hi"}')).toEqual({ event: 'text', data: { text: 'hi' } });
  });
  it('returns null when no data', () => {
    expect(parseSseBlock('event: ping')).toBeNull();
  });
});

describe('streamChat', () => {
  it('emits events from chunked SSE body', async () => {
    const chunks = ['event: text\ndata: {"te', 'xt":"a"}\n\nevent: done\ndata: {}\n\n'];
    globalThis.fetch = async () => ({
      ok: true,
      body: new ReadableStream({
        start(controller) {
          for (const c of chunks) controller.enqueue(new TextEncoder().encode(c));
          controller.close();
        },
      }),
    });
    const events = [];
    await streamChat('hello', (ev) => events.push(ev));
    expect(events).toEqual([
      { event: 'text', data: { text: 'a' } },
      { event: 'done', data: {} },
    ]);
  });
  it('throws on non-ok response', async () => {
    globalThis.fetch = async () => ({ ok: false, status: 409, json: async () => ({ error: 'busy' }) });
    await expect(streamChat('x', () => {})).rejects.toThrow('busy');
  });
});
