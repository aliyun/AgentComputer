import { useState } from 'react';

export function Login({ onLogin }) {
  const [password, setPassword] = useState('');
  const [error, setError] = useState('');

  async function submit(e) {
    e.preventDefault();
    const resp = await fetch('/api/login', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ password }),
    });
    if (resp.ok) onLogin();
    else setError('密码错误');
  }

  return (
    <div className="flex h-full items-center justify-center bg-background">
      <form onSubmit={submit} className="flex w-80 flex-col gap-4 rounded-xl border border-[#e5e5e5] bg-card p-8 text-center shadow-sm">
        <h1 className="text-lg font-semibold">个人 Agent</h1>
        <p className="text-muted-foreground text-sm">你的个人 Agent 与它的云电脑</p>
        <input
          type="password"
          value={password}
          onChange={(e) => setPassword(e.target.value)}
          placeholder="访问密码"
          autoFocus
          aria-label="访问密码"
          className="rounded-lg border border-[#e5e5e5] bg-background px-3 py-2 text-sm outline-none focus:border-ring"
        />
        <button type="submit" className="rounded-lg bg-primary py-2 text-sm text-primary-foreground hover:opacity-90">
          进入
        </button>
        <div className="text-destructive h-4 text-xs">{error}</div>
      </form>
    </div>
  );
}
