import { useCallback, useState } from 'react';
import { AssistantRuntimeProvider, useAuiState } from '@assistant-ui/react';
import { Thread } from './components/assistant-ui/elements/thread.aui';
import { ToolGroupContent, ToolGroupRoot, ToolGroupTrigger } from './components/assistant-ui/elements/tool-group.aui';
import { DesktopPane } from './components/DesktopPane.jsx';
import { Login } from './components/Login.jsx';
import { useAgentRuntime } from './lib/useAgentRuntime.js';
import { cn } from './lib/utils.js';

function toolAction(part) {
  const name = part.toolName ?? '';
  if (name === 'run_shell_cmd') return '执行命令';
  if (name === 'run_code') return '运行代码';
  if (name.includes('navigate')) return '打开网页';
  if (name.includes('browser')) return '操作浏览器';
  return name || '调用工具';
}

function keyArg(part) {
  const a = part.args;
  if (a?.url) return String(a.url);
  if (a?.cmd ?? a?.command) return String(a.cmd ?? a.command).slice(0, 40);
  if (a?.language) return String(a.language);
  return '';
}

function ToolSummaryGroup({ group, children }) {
  const parts = useAuiState((s) => s.message.parts);
  const [open, setOpen] = useState(false);
  const calls = (group.indices ?? []).map((i) => parts?.[i]).filter((p) => p?.type === 'tool-call');
  const running = group.status.type === 'running';
  const first = calls[0];
  const icon = running ? '⏳' : first?.isError ? '❌' : '✅';
  const label = `${icon} ${toolAction(first ?? {})}${calls.length > 1 ? ` 等 ${calls.length} 步` : ''}${keyArg(first ?? {}) ? `：${keyArg(first ?? {})}` : ''}`;
  return (
    <ToolGroupRoot variant="ghost" open={open} onOpenChange={setOpen}>
      <ToolGroupTrigger count={calls.length} active={running} label={label} />
      <ToolGroupContent>{children}</ToolGroupContent>
    </ToolGroupRoot>
  );
}

const THREAD_COMPONENTS = { ToolGroup: ToolSummaryGroup };

function ChatPane({ runtime }) {
  return (
    <AssistantRuntimeProvider runtime={runtime}>
      <Thread components={THREAD_COMPONENTS} />
    </AssistantRuntimeProvider>
  );
}

export default function App() {
  const { runtime, store, ready, unauthorized, clearChat } = useAgentRuntime();
  const [enlarged, setEnlarged] = useState(false);
  const onLayoutChange = useCallback(({ enlarged: next }) => setEnlarged(next), []);

  if (unauthorized) return <Login onLogin={() => location.reload()} />;
  if (!ready) return <div className="flex h-full items-center justify-center text-muted-foreground">加载中…</div>;

  async function handleClear() {
    if (store.isRunning) return;
    if (!window.confirm('仅删除聊天记录，不会重置云电脑。确定清空？')) return;
    await clearChat();
  }

  return (
    <div className="flex h-screen flex-col">
      <header className="flex h-12 items-center justify-between border-b border-[#e5e5e5] px-4">
        <div className="flex items-baseline gap-3">
          <span className="text-sm font-semibold">个人 Agent</span>
          <span className="text-muted-foreground text-xs">云电脑由 Agent Computer 提供</span>
        </div>
        <div className="flex items-center gap-3">
          {store.error && <span className="text-destructive text-xs">{store.error}</span>}
          <button
            type="button"
            onClick={handleClear}
            disabled={store.isRunning}
            className="rounded-lg border border-[#e5e5e5] px-3 py-1 text-xs hover:bg-accent disabled:opacity-40"
          >
            清空会话
          </button>
        </div>
      </header>
      <main className="flex min-h-0 flex-1 max-xl:flex-col">
        <section className="min-h-0 min-w-0 flex-1 max-xl:flex-1">
          <ChatPane runtime={runtime} />
        </section>
        <section
          className={cn(
            'shrink-0 transition-[width] duration-300 max-xl:w-full max-xl:transition-[height]',
            enlarged ? 'w-[66%] max-xl:h-[60dvh] max-xl:shrink-0' : 'w-[26%] min-w-[260px] max-xl:h-auto',
          )}
        >
          <DesktopPane onLayoutChange={onLayoutChange} />
        </section>
      </main>
    </div>
  );
}
