import { useCallback, useEffect, useRef, useState } from 'react';
import { useExternalStoreRuntime } from '@assistant-ui/react';
import { applyEvent, canClear, canSend, initialState, startTurn } from './chatStore.js';
import { streamChat } from './sse.js';

function textOf(content) {
  return typeof content === 'string' ? content : (content ?? []).map((p) => p.text ?? '').join('');
}

export function useAgentRuntime() {
  const [store, setStore] = useState({ messages: [], isRunning: false, error: null });
  const [ready, setReady] = useState(false);
  const [unauthorized, setUnauthorized] = useState(false);
  const abortRef = useRef(null);
  const storeRef = useRef(store);
  storeRef.current = store;

  async function load() {
    const resp = await fetch('/api/messages');
    if (resp.status === 401) {
      setUnauthorized(true);
      return;
    }
    setStore(initialState(await resp.json()));
    setReady(true);
  }

  useEffect(() => {
    load().catch(() => setReady(true));
  }, []);

  const send = useCallback(async (text) => {
    const trimmed = String(text ?? '').trim();
    if (!canSend(storeRef.current, trimmed)) return;
    setStore((s) => startTurn(s, trimmed));
    const controller = new AbortController();
    abortRef.current = controller;
    try {
      await streamChat(trimmed, (ev) => setStore((s) => applyEvent(s, ev)), controller.signal);
    } catch (err) {
      if (!controller.signal.aborted) setStore((s) => applyEvent(s, { event: 'error', data: { message: err.message } }));
    } finally {
      setStore((s) => ({ ...s, isRunning: false }));
      abortRef.current = null;
    }
  }, []);

  const cancel = useCallback(async () => {
    abortRef.current?.abort();
    await fetch('/api/chat/stop', { method: 'POST' });
    setStore((s) => ({ ...s, isRunning: false }));
  }, []);

  const clearChat = useCallback(async () => {
    if (!canClear(storeRef.current)) return false;
    const resp = await fetch('/api/messages', { method: 'DELETE' });
    if (!resp.ok) {
      setStore((s) => ({ ...s, error: '清空会话失败，聊天记录已保留' }));
      return false;
    }
    setStore(initialState([]));
    return true;
  }, []);

  const runtime = useExternalStoreRuntime({
    messages: store.messages,
    isRunning: store.isRunning,
    convertMessage: (m) => ({ role: m.role, content: m.content, id: m.id, createdAt: new Date() }),
    onNew: async ({ content }) => send(textOf(content)),
    onCancel: cancel,
    setMessages: (messages) => setStore((s) => ({ ...s, messages })),
  });

  return { runtime, store, ready, unauthorized, reload: load, send, cancel, clearChat };
}
