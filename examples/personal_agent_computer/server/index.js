import { fileURLToPath } from 'node:url';
import { loadConfig } from './config.js';
import { openDb } from './db.js';
import { AgcClient } from './agc.js';
import { createMcpClient } from './mcp.js';
import { createPiRuntime } from './pi-runtime.js';
import { createServer } from './app.js';

try {
  process.loadEnvFile(fileURLToPath(new URL('../.env', import.meta.url)));
} catch (err) {
  if (err.code !== 'ENOENT') throw err;
}

const config = loadConfig();
const db = openDb(config.dbPath);
const agc = new AgcClient(config);
const mcp = createMcpClient(config);
const agent = createPiRuntime({ config, db, mcp });
const server = createServer({ config, db, agc, agent });
server.listen(config.port, () => console.log(`personal-agent-computer listening on :${config.port}`));
