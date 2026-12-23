import { describe, it, expect } from 'vitest';
import { initialState, startTurn, applyEvent, canClear, canSend } from './chatStore.js';

describe('chatStore', () => {
  it('maps history and starts a turn', () => {
    const s = startTurn(initialState([{ id: 1, role: 'user', content: 'hi' }]), '你好');
    expect(s.messages).toHaveLength(3);
    expect(s.messages[1].role).toBe('user');
    expect(s.messages[2].content).toEqual([]);
    expect(s.isRunning).toBe(true);
  });
  it('merges text deltas and fills tool results', () => {
    let s = startTurn(initialState([]), 'q');
    s = applyEvent(s, { event: 'text', data: { text: 'a' } });
    s = applyEvent(s, { event: 'text', data: { text: 'b' } });
    expect(s.messages[1].content).toEqual([{ type: 'text', text: 'ab' }]);
    s = applyEvent(s, { event: 'tool_start', data: { id: 'c1', name: 'echo', args: { a: 1 } } });
    s = applyEvent(s, { event: 'tool_end', data: { id: 'c1', name: 'echo', ok: false, result: 'boom' } });
    expect(s.messages[1].content[1]).toMatchObject({ type: 'tool-call', toolCallId: 'c1', result: 'boom', isError: true });
    s = applyEvent(s, { event: 'done', data: {} });
    expect(s.isRunning).toBe(false);
  });
  it('gates sending and clearing on running state', () => {
    expect(canSend({ isRunning: false }, 'hi')).toBe(true);
    expect(canSend({ isRunning: false }, '  ')).toBe(false);
    expect(canSend({ isRunning: true }, 'hi')).toBe(false);
    expect(canClear({ isRunning: true })).toBe(false);
    expect(canClear({ isRunning: false })).toBe(true);
  });
});
