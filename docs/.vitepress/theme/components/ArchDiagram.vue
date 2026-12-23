<script setup lang="ts">
import { computed } from 'vue'

const props = withDefaults(defineProps<{ lang?: 'zh' | 'en' }>(), { lang: 'en' })

const labels = {
  zh: {
    diagram: 'Agent Computer 整体架构：服务、执行环境与浏览器连接',
    callers: '调用方 · 可以在本机或其他机器上',
    skill: 'agentcomputer Skill · 可选',
    skillNote: '加载在 Agent 客户端，指导通过 MCP / agc / REST 使用服务；不是独立的连接或服务端接口。',
    callerGroups: [
      { title: 'MCP 客户端', items: ['Claude Code', 'Cursor', 'Qoder', 'Qwen Code'], connection: 'Streamable HTTP → /mcp' },
      { title: '应用、脚本与终端', items: ['Python SDK', 'agc CLI', 'curl', 'CI'], connection: 'HTTP + Token → /api/v1/*' },
      { title: '浏览器', items: ['管理控制台', '本文档站'], connection: 'HTTP → /admin · /docs' },
    ],
    server: '你的一台服务器',
    serverNote: 'agentcomputer 服务由 systemd 托管',
    binary: '单个 agentcomputer 二进制',
    entry: '入口',
    entryItems: [
      { name: '/mcp', note: 'Streamable HTTP' },
      { name: '/api/v1/*', note: 'REST API' },
      { name: '/admin', note: '管理控制台' },
      { name: '/docs', note: '公开文档站' },
    ],
    governance: '治理',
    governanceItems: ['API Token 鉴权', '控制台会话', '审计日志', '工具门禁', '活跃调用跟踪'],
    tools: '工具',
    toolItems: ['Shell 执行', '多语言代码 / 语言查询', '文件系统操作', 'MCP 工具聚合与代理'],
    execution: '执行模式 · 启动时三选一',
    execItems: [
      { name: 'local', label: '本机直接模式', note: '主机直接执行', detail: '使用主机软件与工具链' },
      { name: 'local-restricted', label: '本机受限模式', note: 'bubblewrap + seccomp', detail: '受限使用主机软件与工具链' },
      { name: 'docker', label: 'Docker 模式', note: '单个持久 Computer', detail: 'Docker 管理，使用 Computer 镜像环境' },
    ],
    fileTitle: '文件访问',
    fileNote: 'MCP 文件工具 / REST 文件 API → 宿主目录',
    fileItems: ['allowed_directories 白名单', '路径校验'],
    proxyTitle: 'MCP 服务接入',
    proxyItems: ['Computer 内置 Playwright · 仅 Docker 模式', '其他 MCP · stdio / Streamable HTTP'],
    proxyNote: '按 modes 接入，工具名加服务器前缀',
    executionRoute: 'Docker 模式执行',
    executionTarget: 'Docker exec → Shell / 代码',
    mcpRoute: '浏览器 MCP 代理',
    computer: 'Computer · 独立容器',
    computerNote: '仅 Docker 模式创建，与 agentcomputer 服务在同一台服务器上',
    lifecycle: ['共享持久环境', '空闲冻结', '调用唤醒'],
    runtime: '命令与代码',
    runtimeItems: ['Shell', 'Python', 'JavaScript', 'Go / 自定义运行时'],
    desktop: '桌面与共享浏览器',
    desktopItems: ['Linux 桌面', '有界面 Chrome', '共享标签页 / profile'],
    gateway: '容器内鉴权网关 · nginx · 默认端口',
    browserServices: [
      { name: 'Playwright MCP', port: ':8931/mcp', protocol: 'HTTP + Bearer · 宿主回环', route: 'Agent Computer MCP 代理 → Playwright → Chrome' },
      { name: 'CDP', port: ':9222', protocol: 'HTTPS / WSS + Bearer · 宿主回环', route: '外部程序经 SSH 隧道 → Chrome' },
      { name: 'noVNC', port: ':6080/vnc.html', protocol: 'HTTPS / WSS + 登录鉴权 · 宿主回环', route: '浏览器经 SSH 隧道 → 桌面' },
    ],
    browserNote: 'CDP / noVNC 默认只发布在宿主回环地址，不经 Agent Computer API 转发，也不保持活跃或唤醒容器。',
    workspace: '共享工作区 · 默认挂载',
    hostWorkspace: '宿主目录 · 文件工具 / 文件 API',
    bind: '卷挂载 ↔ 容器同路径',
    containerWorkspace: '容器目录 · Shell / 代码 / 浏览器下载',
    hostMCP: '其他 stdio MCP · 宿主子进程',
    hostMCPNote: '由 Agent Computer 拉起，不在 Computer 内运行',
    remoteMCP: '其他 HTTP MCP 服务',
    remoteMCPNote: '可以位于本机或其他机器，不由 Computer 管理',
  },
  en: {
    diagram: 'Agent Computer architecture: service, execution environments and browser connections',
    callers: 'Callers · on this machine or another',
    skill: 'agentcomputer Skill · optional',
    skillNote: 'Loaded in the agent client to guide MCP / agc / REST usage; not a separate connection or server endpoint.',
    callerGroups: [
      { title: 'MCP clients', items: ['Claude Code', 'Cursor', 'Qoder', 'Qwen Code'], connection: 'Streamable HTTP → /mcp' },
      { title: 'Apps, scripts & shell', items: ['Python SDK', 'agc CLI', 'curl', 'CI'], connection: 'HTTP + token → /api/v1/*' },
      { title: 'Browser', items: ['Admin console', 'These docs'], connection: 'HTTP → /admin · /docs' },
    ],
    server: 'Your own server',
    serverNote: 'agentcomputer service managed by systemd',
    binary: 'A single agentcomputer binary',
    entry: 'Entry',
    entryItems: [
      { name: '/mcp', note: 'Streamable HTTP' },
      { name: '/api/v1/*', note: 'REST API' },
      { name: '/admin', note: 'Admin console' },
      { name: '/docs', note: 'Public docs' },
    ],
    governance: 'Governance',
    governanceItems: ['API token auth', 'Console sessions', 'Audit log', 'Tool gate', 'Active call tracking'],
    tools: 'Tools',
    toolItems: ['Shell execution', 'Code / language discovery', 'Filesystem operations', 'MCP tool aggregation & proxy'],
    execution: 'Execution mode · one of three, fixed at startup',
    execItems: [
      { name: 'local', label: 'Local direct mode', note: 'Direct host execution', detail: 'Host software & toolchains' },
      { name: 'local-restricted', label: 'Local restricted mode', note: 'bubblewrap + seccomp', detail: 'Restricted host software & toolchains' },
      { name: 'docker', label: 'Docker mode', note: 'One persistent Computer', detail: 'Docker-managed container image environment' },
    ],
    fileTitle: 'File access',
    fileNote: 'MCP file tools / REST file API → host directories',
    fileItems: ['allowed_directories whitelist', 'Path validation'],
    proxyTitle: 'MCP service connections',
    proxyItems: ['Computer Playwright · Docker mode only', 'Other MCP · stdio / Streamable HTTP'],
    proxyNote: 'Filtered by modes; server-prefixed tool names',
    executionRoute: 'Docker mode execution',
    executionTarget: 'Docker exec → shell / code',
    mcpRoute: 'Browser MCP proxy',
    computer: 'Computer · separate container',
    computerNote: 'Created only in Docker mode, on the same server as agentcomputer',
    lifecycle: ['Shared persistent environment', 'Idle freeze', 'Wake on calls'],
    runtime: 'Commands & code',
    runtimeItems: ['Shell', 'Python', 'JavaScript', 'Go / custom runtimes'],
    desktop: 'Desktop & shared browser',
    desktopItems: ['Linux desktop', 'Headed Chrome', 'Shared tabs / profile'],
    gateway: 'In-container auth gateway · nginx · default ports',
    browserServices: [
      { name: 'Playwright MCP', port: ':8931/mcp', protocol: 'HTTP + Bearer · host loopback', route: 'Agent Computer MCP proxy → Playwright → Chrome' },
      { name: 'CDP', port: ':9222', protocol: 'HTTPS / WSS + Bearer · host loopback', route: 'External programs over an SSH tunnel → Chrome' },
      { name: 'noVNC', port: ':6080/vnc.html', protocol: 'HTTPS / WSS + login auth · host loopback', route: 'Browser over an SSH tunnel → desktop' },
    ],
    browserNote: 'CDP / noVNC are published on the host loopback address only by default. They bypass the Agent Computer API and do not keep the container active or wake it.',
    workspace: 'Shared workspace · default mount',
    hostWorkspace: 'Host directory · file tools / file API',
    bind: 'Bind mount ↔ same path in container',
    containerWorkspace: 'Container directory · shell / code / downloads',
    hostMCP: 'Other stdio MCP · host child processes',
    hostMCPNote: 'Launched by Agent Computer, outside the Computer',
    remoteMCP: 'Other HTTP MCP services',
    remoteMCPNote: 'On this host or another machine, not managed by the Computer',
  },
}

const t = computed(() => labels[props.lang])
</script>

<template>
  <figure class="arch" :aria-label="t.diagram">
    <div class="callers box">
      <div class="cap">{{ t.callers }}</div>
      <div class="skill-guide">
        <span class="chip accent">{{ t.skill }}</span>
        <span class="note">{{ t.skillNote }}</span>
      </div>
      <div class="cols three">
        <div v-for="group in t.callerGroups" :key="group.title" class="col">
          <div class="col-title">{{ group.title }}</div>
          <div class="chips">
            <span v-for="item in group.items" :key="item" class="chip">{{ item }}</span>
          </div>
          <div class="connection">{{ group.connection }}</div>
        </div>
      </div>
    </div>

    <div class="arrow" aria-hidden="true" />

    <div class="box server">
      <div class="box-heading">
        <span class="box-title">{{ t.server }}</span>
        <span class="note">{{ t.serverNote }}</span>
      </div>

      <div class="box binary">
        <div class="box-title">{{ t.binary }}</div>
        <div class="band">
          <div class="cap">{{ t.entry }}</div>
          <div class="chips">
            <span v-for="entry in t.entryItems" :key="entry.name" class="chip stack accent">
              <code>{{ entry.name }}</code><small>{{ entry.note }}</small>
            </span>
          </div>
        </div>
        <div class="band">
          <div class="cap">{{ t.governance }}</div>
          <div class="chips">
            <span v-for="item in t.governanceItems" :key="item" class="chip">{{ item }}</span>
          </div>
        </div>
        <div class="band">
          <div class="cap">{{ t.tools }}</div>
          <div class="chips">
            <span v-for="item in t.toolItems" :key="item" class="chip">{{ item }}</span>
          </div>
        </div>

        <div class="section">
          <div class="cap">{{ t.execution }}</div>
          <div class="cols three modes">
            <div v-for="mode in t.execItems" :key="mode.name" class="mode" :class="{ selected: mode.name === 'docker' }">
              <strong class="mode-label">{{ mode.label }}</strong>
              <code>{{ mode.name }}</code>
              <div>{{ mode.note }}</div>
              <small>{{ mode.detail }}</small>
            </div>
          </div>
        </div>

        <div class="section cols two">
          <div class="col">
            <div class="col-title">{{ t.fileTitle }}</div>
            <div class="note">{{ t.fileNote }}</div>
            <div class="chips">
              <span v-for="item in t.fileItems" :key="item" class="chip">{{ item }}</span>
            </div>
          </div>
          <div class="col">
            <div class="col-title">{{ t.proxyTitle }}</div>
            <div class="chips">
              <span v-for="item in t.proxyItems" :key="item" class="chip">{{ item }}</span>
            </div>
            <div class="note">{{ t.proxyNote }}</div>
          </div>
        </div>
      </div>

      <div class="routes cols two">
        <div class="route">
          <span>{{ t.executionRoute }}</span>
          <small>{{ t.executionTarget }}</small>
          <span class="arrow" aria-hidden="true" />
        </div>
        <div class="route">
          <span>{{ t.mcpRoute }}</span>
          <small>HTTP → 127.0.0.1:8931/mcp</small>
          <span class="arrow" aria-hidden="true" />
        </div>
      </div>

      <div class="box computer">
        <div class="box-title">{{ t.computer }}</div>
        <div class="note">{{ t.computerNote }}</div>
        <div class="chips lifecycle">
          <span v-for="item in t.lifecycle" :key="item" class="chip accent">{{ item }}</span>
        </div>
        <div class="section cols two workloads">
          <div class="col">
            <div class="col-title">{{ t.runtime }}</div>
            <div class="chips">
              <span v-for="item in t.runtimeItems" :key="item" class="chip">{{ item }}</span>
            </div>
          </div>
          <div class="col">
            <div class="col-title">{{ t.desktop }}</div>
            <div class="chips">
              <span v-for="item in t.desktopItems" :key="item" class="chip">{{ item }}</span>
            </div>
          </div>
        </div>
        <div class="section">
          <div class="cap">{{ t.gateway }}</div>
          <div class="cols three services">
            <div v-for="service in t.browserServices" :key="service.name" class="service">
              <div class="service-heading"><strong>{{ service.name }}</strong><code>{{ service.port }}</code></div>
              <small>{{ service.protocol }}</small>
              <div class="connection">{{ service.route }}</div>
            </div>
          </div>
          <div class="note browser-note">{{ t.browserNote }}</div>
        </div>
      </div>

      <div class="section workspace">
        <div class="cap">{{ t.workspace }}</div>
        <code>/home/agentcomputer/workspace</code>
        <div class="workspace-flow">
          <span>{{ t.hostWorkspace }}</span>
          <strong>{{ t.bind }}</strong>
          <span>{{ t.containerWorkspace }}</span>
        </div>
      </div>
      <div class="section">
        <div class="col-title">Agent Computer → stdio → {{ t.hostMCP }}</div>
        <div class="note">{{ t.hostMCPNote }}</div>
      </div>
    </div>

    <div class="box external">
      <div class="col-title">Agent Computer → Streamable HTTP → {{ t.remoteMCP }}</div>
      <div class="note">{{ t.remoteMCPNote }}</div>
    </div>
  </figure>
</template>

<style scoped>
.arch {
  margin: 24px 0;
  font-size: 13px;
  line-height: 1.5;
  overflow-wrap: anywhere;
}

.box {
  border: 1px solid var(--vp-c-divider);
  border-radius: 10px;
  padding: 12px;
}

.server,
.callers {
  background: var(--vp-c-bg-alt);
}

.skill-guide {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px 10px;
  margin-bottom: 10px;
  padding-bottom: 10px;
  border-bottom: 1px dashed var(--vp-c-divider);
}

.skill-guide .note {
  flex: 1 1 240px;
}

.binary {
  background: var(--vp-c-bg);
  border-style: dashed;
}

.box-heading {
  display: flex;
  flex-wrap: wrap;
  justify-content: space-between;
  gap: 4px 12px;
  margin-bottom: 10px;
}

.box-title {
  font-size: 12px;
  font-weight: 600;
  color: var(--vp-c-text-1);
}

.band {
  display: grid;
  grid-template-columns: 7em minmax(0, 1fr);
  gap: 10px;
  align-items: start;
  padding: 8px 0;
}

.band + .band,
.section {
  border-top: 1px solid var(--vp-c-divider);
}

.section {
  margin-top: 10px;
  padding-top: 10px;
}

.cap,
.col-title {
  font-size: 11px;
  font-weight: 600;
  color: var(--vp-c-text-2);
  margin-bottom: 6px;
}

.band > .cap {
  padding-top: 4px;
  margin-bottom: 0;
}

.cols {
  display: grid;
  gap: 10px;
}

.three {
  grid-template-columns: repeat(3, minmax(0, 1fr));
}

.two {
  grid-template-columns: repeat(2, minmax(0, 1fr));
}

.col {
  min-width: 0;
}

.chips {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}

.chip {
  border: 1px solid var(--vp-c-divider);
  border-radius: 6px;
  padding: 3px 7px;
  background: var(--vp-c-bg);
  color: var(--vp-c-text-1);
  max-width: 100%;
}

.accent {
  background: var(--vp-c-brand-soft);
  border-color: transparent;
}

.stack {
  display: inline-flex;
  flex-direction: column;
  line-height: 1.4;
}

.arch code {
  background: none;
  padding: 0;
  font-size: 12px;
  color: inherit;
  white-space: normal;
}

.note,
.arch small,
.connection {
  font-size: 11px;
  color: var(--vp-c-text-2);
}

.col > .note {
  margin: 4px 0;
}

.connection {
  margin-top: 7px;
}

.mode,
.service {
  border: 1px solid var(--vp-c-divider);
  border-radius: 6px;
  padding: 8px;
  background: var(--vp-c-bg);
}

.mode,
.service {
  min-width: 0;
}

.mode-label {
  display: block;
  margin-bottom: 4px;
  line-height: 1.4;
}

.mode > code {
  display: block;
  margin-bottom: 4px;
}

.mode.selected {
  border-color: var(--vp-c-brand-1);
}

.arrow {
  width: 1px;
  height: 16px;
  background: var(--vp-c-text-3);
  position: relative;
  margin: 6px auto;
}

.arrow::after {
  content: '';
  position: absolute;
  left: -3px;
  bottom: -1px;
  border-left: 3.5px solid transparent;
  border-right: 3.5px solid transparent;
  border-top: 5px solid var(--vp-c-text-3);
}

.routes {
  padding: 5px 0 0;
}

.route {
  display: flex;
  flex-direction: column;
  align-items: center;
  text-align: center;
  font-size: 11px;
  color: var(--vp-c-text-2);
}

.computer {
  border-color: var(--vp-c-brand-1);
  background: var(--vp-c-bg);
}

.computer > .note {
  margin-top: 4px;
}

.lifecycle {
  margin-top: 8px;
}

.service-heading {
  display: flex;
  flex-direction: column;
  gap: 2px;
  margin-bottom: 4px;
}

.service-heading strong {
  font-size: 12px;
}

.browser-note {
  margin-top: 8px;
}

.workspace > code {
  display: block;
  margin-bottom: 6px;
}

.workspace-flow {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 4px 10px;
  font-size: 11px;
  color: var(--vp-c-text-2);
}

.workspace-flow strong {
  color: var(--vp-c-brand-1);
  font-weight: 500;
}

.external {
  margin-top: 10px;
  border-style: dashed;
}

@media (max-width: 640px) {
  .band,
  .three,
  .two {
    grid-template-columns: minmax(0, 1fr);
  }

  .band {
    gap: 4px;
  }

  .routes {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }

  .workspace-flow {
    flex-direction: column;
    align-items: flex-start;
  }
}
</style>
