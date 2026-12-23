import Database from 'better-sqlite3';
import { mkdirSync } from 'node:fs';
import path from 'node:path';

export function openDb(filePath) {
  if (filePath !== ':memory:') mkdirSync(path.dirname(filePath), { recursive: true });
  const db = new Database(filePath);
  db.pragma('journal_mode = WAL');
  db.exec(`
    CREATE TABLE IF NOT EXISTS messages (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      role TEXT NOT NULL,
      content TEXT,
      tool_calls TEXT,
      tool_call_id TEXT,
      name TEXT,
      created_at TEXT NOT NULL DEFAULT (datetime('now'))
    )`);
  const insert = db.prepare('INSERT INTO messages (role, content, tool_calls, tool_call_id, name) VALUES (?, ?, ?, ?, ?)');
  const list = db.prepare('SELECT * FROM messages ORDER BY id');
  const clear = db.prepare('DELETE FROM messages');
  return {
    addMessage({ role, content = null, toolCalls = null, toolCallId = null, name = null }) {
      const info = insert.run(role, content, toolCalls ? JSON.stringify(toolCalls) : null, toolCallId, name);
      return Number(info.lastInsertRowid);
    },
    listMessages() { return list.all(); },
    clearMessages() { clear.run(); },
    close() { db.close(); },
  };
}
