import { Client } from '@modelcontextprotocol/sdk/client/index.js';
import { StreamableHTTPClientTransport } from '@modelcontextprotocol/sdk/client/streamableHttp.js';

export function createMcpClient({ agcUrl, agcToken }) {
  let client = null;
  async function connect() {
    const transport = new StreamableHTTPClientTransport(new URL(`${agcUrl}/mcp`), {
      requestInit: { headers: { Authorization: agcToken } },
    });
    const c = new Client({ name: 'personal-agent-computer', version: '0.1.0' });
    await c.connect(transport);
    client = c;
    return c;
  }
  return {
    async listTools() { return (client ?? await connect()).listTools(); },
    async callTool(params) {
      const c = client ?? await connect();
      try {
        return await c.callTool(params);
      } catch {
        client = null;
        return (await connect()).callTool(params);
      }
    },
  };
}
