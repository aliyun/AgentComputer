import { useEffect, useRef, useState } from 'react';
import RFB from '@novnc/novnc/core/rfb.js';
import { cn } from '../lib/utils.js';

const STATE_LABEL = {
  running: '运行中',
  frozen: '已休眠',
  exited: '已停止',
  none: '未创建',
  unreachable: '不可达',
  quarantined: '已隔离',
};

const STATE_CLASS = {
  running: 'bg-emerald-100 text-emerald-800',
  frozen: 'bg-amber-100 text-amber-800',
  exited: 'bg-amber-100 text-amber-800',
  unreachable: 'bg-rose-100 text-rose-800',
  quarantined: 'bg-rose-100 text-rose-800',
};

function overlayText(state, connected) {
  if (state === 'frozen' || state === 'exited') return '云电脑已休眠';
  if (state === 'none') return '云电脑尚未创建，给 Agent 一个任务，它会在这台电脑上工作';
  if (state === 'unreachable') return 'Agent Computer 服务不可达';
  return connected ? '' : '云电脑运行中';
}

export function DesktopPane({ onLayoutChange }) {
  const containerRef = useRef(null);
  const rfbRef = useRef(null);
  const connectIntentRef = useRef(true);
  const viewOnlyRef = useRef(true);
  const [state, setState] = useState('none');
  const [connected, setConnected] = useState(false);
  const [viewOnly, setViewOnly] = useState(true);
  const [enlarged, setEnlarged] = useState(false);
  const [waking, setWaking] = useState(false);

  useEffect(() => {
    onLayoutChange?.({ enlarged });
  }, [enlarged, onLayoutChange]);

  async function poll() {
    try {
      const resp = await fetch('/api/computer');
      if (resp.status === 401) return 'unauthorized';
      const next = (await resp.json()).state;
      setState(next);
      return next;
    } catch {
      setState('unreachable');
      return 'unreachable';
    }
  }

  function applyViewOnly(value) {
    viewOnlyRef.current = value;
    setViewOnly(value);
    if (rfbRef.current) rfbRef.current.viewOnly = value;
  }

  function disconnect() {
    connectIntentRef.current = false;
    rfbRef.current?.disconnect();
    rfbRef.current = null;
    setConnected(false);
    applyViewOnly(true);
    setEnlarged(false);
  }

  function connect() {
    if (rfbRef.current || !containerRef.current) return;
    connectIntentRef.current = true;
    const scheme = location.protocol === 'https:' ? 'wss' : 'ws';
    const rfb = new RFB(containerRef.current, `${scheme}://${location.host}/api/desktop`);
    rfb.viewOnly = viewOnlyRef.current;
    rfb.scaleViewport = true;
    rfb.addEventListener('connect', () => setConnected(true));
    rfb.addEventListener('disconnect', () => {
      rfbRef.current = null;
      setConnected(false);
      applyViewOnly(true);
      setEnlarged(false);
      poll();
    });
    rfbRef.current = rfb;
  }

  useEffect(() => {
    let cancelled = false;
    poll().then((next) => {
      if (!cancelled && next === 'running') connect();
    });
    const timer = setInterval(async () => {
      const next = await poll();
      if (next === 'running' && connectIntentRef.current && !rfbRef.current) connect();
    }, 5000);
    return () => {
      cancelled = true;
      clearInterval(timer);
      rfbRef.current?.disconnect();
      rfbRef.current = null;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  async function wake() {
    setWaking(true);
    try {
      const resp = await fetch('/api/computer/wake', { method: 'POST' });
      if (!resp.ok) {
        const body = await resp.json().catch(() => ({}));
        alert(body.error ?? '唤醒失败');
      }
      const next = await poll();
      if (next === 'running') {
        connectIntentRef.current = true;
        connect();
      }
    } finally {
      setWaking(false);
    }
  }

  function takeover() {
    applyViewOnly(false);
    setEnlarged(true);
  }

  function handBack() {
    applyViewOnly(true);
    setEnlarged(false);
  }

  const connectionText = connected ? '已连接' : state === 'running' && connectIntentRef.current ? '连接中' : '未连接';
  const takeoverActive = connected && !viewOnly;

  return (
    <section className="flex h-full flex-col bg-background">
      <header className="flex items-center justify-between gap-2 border-b border-[#e5e5e5] px-3 py-2">
        <div className="flex min-w-0 items-center gap-2">
          <span className={cn('rounded-full px-2.5 py-0.5 text-xs whitespace-nowrap', STATE_CLASS[state] ?? 'bg-muted text-muted-foreground')}>
            {STATE_LABEL[state] ?? state}
          </span>
          <span className="text-muted-foreground truncate text-xs">{connectionText}</span>
        </div>
        <div className="flex items-center gap-1.5">
          {connected && viewOnly && (
            <button
              type="button"
              onClick={() => setEnlarged((v) => !v)}
              className="rounded-lg border border-[#e5e5e5] px-2.5 py-1 text-xs hover:bg-accent"
              aria-label={enlarged ? '还原桌面' : '放大查看桌面'}
            >
              {enlarged ? '还原' : '放大查看'}
            </button>
          )}
          <button
            type="button"
            onClick={() => (takeoverActive ? handBack() : takeover())}
            disabled={!connected}
            className="rounded-lg bg-primary px-2.5 py-1 text-xs text-primary-foreground hover:opacity-90 disabled:opacity-40"
          >
            {takeoverActive ? '交还' : '接管'}
          </button>
          <button
            type="button"
            onClick={() => setEnlarged((v) => !v)}
            className="rounded-lg border border-[#e5e5e5] px-2 py-1 text-xs hover:bg-accent xl:hidden"
            aria-label={enlarged ? '收起桌面' : '展开桌面'}
          >
            {enlarged ? '收起' : '展开'}
          </button>
        </div>
      </header>
      <div className={cn('relative min-h-0 flex-1 bg-black', !enlarged && 'max-xl:hidden')}>
        <div ref={containerRef} className="absolute inset-0" />
        {(!connected || state !== 'running') && (
          <div className="absolute inset-0 flex flex-col items-center justify-center gap-4 bg-white/85 px-4 text-center text-foreground">
            <p className="text-sm">{overlayText(state, connected)}</p>
            {(state === 'frozen' || state === 'exited') && (
              <button type="button" onClick={wake} disabled={waking} className="rounded-lg bg-primary px-4 py-2 text-sm text-primary-foreground hover:opacity-90 disabled:opacity-40">
                {waking ? '唤醒中…' : '点击唤醒'}
              </button>
            )}
            {state === 'running' && !connected && (
              <button type="button" onClick={connect} className="rounded-lg bg-primary px-4 py-2 text-sm text-primary-foreground hover:opacity-90">
                连接桌面
              </button>
            )}
          </div>
        )}
        {takeoverActive && (
          <div className="pointer-events-none absolute top-2 left-1/2 -translate-x-1/2 rounded-full bg-black/70 px-3 py-1 text-xs text-white">
            手动操作不会暂停 Agent，请避免同时操作
          </div>
        )}
      </div>
      <footer className="flex items-center justify-center border-t border-[#e5e5e5] px-4 py-2">
        <button
          type="button"
          onClick={() => (connected ? disconnect() : connect())}
          disabled={!connected && state !== 'running'}
          className="rounded-lg bg-primary px-5 py-1.5 text-xs text-primary-foreground hover:opacity-90 disabled:opacity-40"
        >
          {connected ? '断开' : '连接桌面'}
        </button>
      </footer>
    </section>
  );
}
