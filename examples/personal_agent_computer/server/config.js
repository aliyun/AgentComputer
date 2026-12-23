export function loadConfig(env = process.env) {
  for (const key of ['DASHSCOPE_API_KEY', 'AGENT_COMPUTER_API_TOKEN', 'APP_PASSWORD']) {
    if (!env[key]) throw new Error(`Missing env ${key}`);
  }
  return {
    dashscopeApiKey: env.DASHSCOPE_API_KEY,
    dashscopeModel: env.DASHSCOPE_MODEL || 'qwen4-max',
    dashscopeBaseUrl: env.DASHSCOPE_BASE_URL || 'https://dashscope.aliyuncs.com/compatible-mode/v1',
    agcUrl: (env.AGENT_COMPUTER_API_URL || 'http://127.0.0.1:8080').replace(/\/+$/, ''),
    agcToken: env.AGENT_COMPUTER_API_TOKEN,
    appPassword: env.APP_PASSWORD,
    port: Number(env.PORT || 3000),
    dbPath: env.DB_PATH || './data/personal-agent-computer.db',
  };
}
