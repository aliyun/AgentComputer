<script setup lang="ts">
import { computed } from 'vue'
import { useData } from 'vitepress'
import { VPLink } from 'vitepress/theme'

const { lang } = useData()
const zh = computed(() => lang.value.startsWith('zh'))
const cards = computed(() => zh.value ? [
  {
    title: '你的服务器，就是你的 Agent 电脑',
    details: '装一个二进制，Agent 就能在这台机器上执行命令、运行代码、读写文件。按任务选择 Docker 模式、本机受限模式或本机直接模式，分别使用独立容器、受限主机或直接主机执行。',
    action: '快速开始', link: '/zh/guide/start/quick-start',
  },
  {
    title: '用你顺手的方式接入',
    details: 'Agent 用 MCP 直连，脚本和 CI 用 agc 或 REST API，Python 应用用 SDK。再配上 agentcomputer Skill，给 Agent 一份上手指南。',
    action: '选择接入方式', link: '/zh/guide/integration/overview',
  },
  {
    title: '带浏览器的云电脑',
    details: 'Shell、代码与有界面的 Chrome 共用一个持久环境，空闲自动冻结。Agent 操作网页时，你可以用 noVNC 在旁边看着。',
    action: '了解 Computer', link: '/zh/guide/computer/browser',
  },
  {
    title: '把你的 MCP 也接到服务器上',
    details: '在服务器上启动自己的 stdio 服务，或连接已有的 HTTP MCP。Agent 只连一个端点，就能使用聚合后的工具，统一鉴权、记录调用日志。',
    action: '接入自定义 MCP', link: '/zh/guide/config/integrations#mcpservers',
  },
] : [
  {
    title: 'Your server, your agent\'s computer',
    details: 'Install one binary to let your agent run commands, execute code and work with files. Choose Local direct mode, Local restricted mode or Docker mode to suit the task.',
    action: 'Start building', link: '/guide/start/quick-start',
  },
  {
    title: 'Connect your way',
    details: 'Use MCP for your agent, agc or REST for scripts and CI, and the SDK for Python apps. Add the agentcomputer Skill to give your agent a practical getting-started guide.',
    action: 'Choose an integration', link: '/guide/integration/overview',
  },
  {
    title: 'A cloud computer with a browser',
    details: 'Shell, code and a visible Chrome share one persistent environment that freezes when idle. Watch your agent work on the web through noVNC.',
    action: 'Explore the Computer', link: '/guide/computer/browser',
  },
  {
    title: 'Bring your own MCP to your server',
    details: 'Run your own stdio services on your server or connect existing HTTP MCP servers. Your agent gets their tools through one endpoint, with shared authentication and call logging.',
    action: 'Connect an MCP server', link: '/guide/config/integrations#mcpservers',
  },
])
</script>

<template>
  <section class="home-cards" :aria-label="zh ? '从这里开始' : 'Start here'">
    <div class="cards-container">
      <VPLink v-for="(card, index) in cards" :key="card.link" class="home-card" no-icon
        :class="`card-${index}`" :href="card.link">
        <div class="card-art" aria-hidden="true">
          <svg v-if="index === 0" viewBox="0 0 300 200" class="scene">
            <rect x="54" y="24" width="198" height="130" rx="11" class="art-shadow" />
            <rect x="48" y="18" width="198" height="130" rx="11" class="terminal" />
            <path d="M59 18h176a11 11 0 0 1 11 11v27H48V29a11 11 0 0 1 11-11Z" class="paper" />
            <g transform="translate(60 24)" fill="#52794c">
              <rect x="1" y="3" width="24" height="9" rx="2.5" />
              <rect x="1" y="14" width="24" height="9" rx="2.5" />
              <circle cx="6" cy="7.5" r="1.6" fill="#e0efda" />
              <circle cx="6" cy="18.5" r="1.6" fill="#e0efda" />
              <rect x="11" y="6.5" width="10" height="2" rx="1" fill="#e0efda" />
              <rect x="11" y="17.5" width="10" height="2" rx="1" fill="#e0efda" />
            </g>
            <text x="94" y="42" class="ink label">{{ zh ? '你的云服务器' : 'Your cloud server' }}</text>
            <circle cx="228" cy="37" r="3.5" fill="#59a952" />
            <g class="code light-code">
              <text x="61" y="78"><tspan class="prompt">$ </tspan>make test</text>
              <text x="61" y="97" class="muted-code">ok ./... 3.2s</text>
              <text x="61" y="119"><tspan class="prompt">&gt;&gt;&gt; </tspan>sum(range(10))</text>
              <text x="61" y="138" class="muted-code">45</text>
            </g>
            <rect x="19" y="155" width="262" height="38" rx="7" class="paper outline" />
            <path d="M104 155h107v38H104Z" class="mode-selected" />
            <text x="61.5" text-anchor="middle" class="mode-text">
              <tspan x="61.5" :y="zh ? 178 : 171">{{ zh ? '本机直接模式' : 'Local direct' }}</tspan>
              <tspan v-if="!zh" x="61.5" y="184">mode</tspan>
            </text>
            <text x="157.5" text-anchor="middle" class="mode-active">
              <tspan x="157.5" :y="zh ? 178 : 171">{{ zh ? '本机受限模式' : 'Local restricted' }}</tspan>
              <tspan v-if="!zh" x="157.5" y="184">mode</tspan>
            </text>
            <text x="246" text-anchor="middle" class="mode-text">
              <tspan x="246" :y="zh ? 178 : 171">{{ zh ? 'Docker 模式' : 'Docker' }}</tspan>
              <tspan v-if="!zh" x="246" y="184">mode</tspan>
            </text>
          </svg>

          <svg v-else-if="index === 1" viewBox="0 0 300 200" class="scene">
            <rect x="27" y="23" width="118" height="61" rx="9" class="paper tile selected-tile" />
            <rect x="155" y="23" width="118" height="61" rx="9" class="paper tile" />
            <rect x="27" y="94" width="118" height="61" rx="9" class="paper tile" />
            <rect x="155" y="94" width="118" height="61" rx="9" class="paper tile" />
            <g class="small-label subtle-ink">
              <text x="40" y="44">{{ zh ? 'Agent 直连' : 'For agents' }}</text>
              <text x="168" y="44">{{ zh ? '终端 · 脚本' : 'Terminal · scripts' }}</text>
              <text x="40" y="115">{{ zh ? '任意语言' : 'Any language' }}</text>
              <text x="168" y="115">{{ zh ? 'Python 应用' : 'Python apps' }}</text>
            </g>
            <g class="ink tile-label">
              <text x="40" y="68">MCP</text><text x="168" y="68">agc CLI</text>
              <text x="40" y="139">REST API</text><text x="168" y="139">Python SDK</text>
            </g>
            <circle cx="131" cy="36" r="6.5" class="tile-check" />
            <path d="m128 36 2 2 4-4" stroke="#fff" fill="none" stroke-width="1.4" />
            <rect x="27" y="166" width="246" height="24" rx="7" class="skill-strip" />
            <rect x="35" y="171" width="43" height="14" rx="3" class="tile-check" />
            <text x="56.5" y="181" text-anchor="middle" class="code skill-badge">SKILL</text>
            <text x="88" y="182" class="code skill-text">agentcomputer · SKILL.md</text>
          </svg>

          <svg v-else-if="index === 2" viewBox="0 0 300 200" class="scene">
            <rect x="48" y="49" width="213" height="115" rx="10" class="art-shadow" />
            <rect x="42" y="43" width="213" height="115" rx="10" class="paper browser-outline" />
            <path d="M52 43h193a10 10 0 0 1 10 10v18H42V53a10 10 0 0 1 10-10Z" class="browser-bar" />
            <g class="browser-dot"><circle cx="54" cy="57" r="2.5" /><circle cx="63" cy="57" r="2.5" /><circle cx="72" cy="57" r="2.5" /></g>
            <rect x="85" y="49" width="157" height="15" rx="4" class="paper" />
            <text x="92" y="60" class="code address subtle-ink">example.com/login</text>
            <rect x="57" y="87" width="111" height="7" rx="3" class="browser-line" />
            <rect x="57" y="102" width="174" height="7" rx="3" class="browser-line" />
            <rect x="57" y="121" width="64" height="21" rx="5" fill="#4678b5" />
            <text x="89" y="135" text-anchor="middle" class="small-label browser-button">Sign in</text>
            <path d="m110 130 5 20 4-7 8-2Z" class="cursor" stroke="#fff" stroke-width="1.4" />
            <rect x="141" y="16" width="132" height="23" rx="6" class="browser-tag" />
            <text x="207" y="31" text-anchor="middle" class="code tag-text">{{ zh ? 'noVNC 实时观看' : 'Watch via noVNC' }}</text>
            <rect x="20" y="171" width="218" height="23" rx="6" class="browser-tag" />
            <text x="129" y="186" text-anchor="middle" class="code tag-text">playwright_browser_click</text>
          </svg>

          <svg v-else viewBox="0 0 300 200" class="scene">
            <g class="paper mcp-source">
              <rect x="18" y="43" width="96" height="35" rx="8" />
              <rect x="18" y="88" width="96" height="35" rx="8" />
              <rect x="18" y="133" width="96" height="35" rx="8" class="custom-source" />
            </g>
            <g class="code ink source-label">
              <text x="30" y="65">stdio · git</text>
              <text x="30" y="110">HTTP · data</text>
              <text x="30" y="155">{{ zh ? '+ 你的 MCP' : '+ your MCP' }}</text>
            </g>
            <path d="M114 60h14v45h17m-31 0h31m-31 45h14v-45m11-5 5 5-5 5" class="connector" />
            <rect x="146" y="51" width="139" height="112" rx="10" class="art-shadow" />
            <rect x="140" y="45" width="139" height="112" rx="10" class="mcp-hub" />
            <text x="153" y="66" class="code hub-title">Agent Computer · /mcp</text>
            <path d="M153 78h113" class="hub-rule" />
            <g class="code hub-code">
              <text x="153" y="99">git_status</text>
              <text x="153" y="119">data_query</text>
              <text x="153" y="140" class="hub-muted">run_shell_cmd …</text>
            </g>
            <text x="150" y="183" text-anchor="middle" class="small-label subtle-ink">{{ zh ? '你的工具，一个入口' : 'Your tools, one endpoint' }}</text>
          </svg>
        </div>
        <div class="card-body">
          <h2>{{ card.title }}</h2>
          <p>{{ card.details }}</p>
          <span class="card-action">{{ card.action }}
            <svg viewBox="0 0 16 16" aria-hidden="true"><path d="m6 3 5 5-5 5" /></svg>
          </span>
        </div>
      </VPLink>
    </div>
  </section>
</template>

<style scoped>
.home-cards { padding: 0 24px 80px; }
.cards-container { max-width: 1152px; margin: 0 auto; display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 20px; }
.home-card {
  --card-ink: #30382f; --card-subtle: #798474; --card-paper: #fffdf6;
  --card-outline: #809777; --card-shadow: #b6cbb0;
  display: flex; flex-direction: column; overflow: hidden;
  border: 1px solid var(--vp-c-divider); border-radius: 18px;
  background: var(--vp-c-bg); color: var(--vp-c-text-1); text-decoration: none;
  transition: transform .2s ease, box-shadow .2s ease, border-color .2s ease;
}
.home-card:hover { transform: translateY(-4px); border-color: var(--vp-c-brand-1); box-shadow: 0 12px 28px #20304012; }
.home-card:focus-visible { outline: 3px solid var(--vp-c-brand-1); outline-offset: 4px; }
.card-art { background-color: #e4eddf; background-image: radial-gradient(#55644817 .65px, transparent .65px); background-size: 12px 12px; }
.scene { display: block; width: 100%; height: auto; }
.card-1 { --card-ink: #49382c; --card-subtle: #947961; --card-paper: #fffaf2; --card-outline: #ddcbb8; --card-shadow: #d9bea7; }
.card-1 .card-art { background-color: #f3e7d9; }
.card-2 { --card-ink: #3c536b; --card-subtle: #73869c; --card-paper: #fcfdff; --card-outline: #9dafc4; --card-shadow: #bbcddd; }
.card-2 .card-art { background-color: #e1eaf2; }
.card-3 { --card-ink: #59476a; --card-subtle: #8e7b9e; --card-paper: #fffbff; --card-outline: #c9bad6; --card-shadow: #cdbed9; }
.card-3 .card-art { background-color: #ece4f1; }
.card-body { display: flex; flex-direction: column; flex: 1; padding: 25px 23px 23px; }
.card-body h2 { margin: 0 0 12px; border: 0; padding: 0; letter-spacing: -.02em; font-size: 19px; font-weight: 650; line-height: 1.45; }
.card-body p { margin: 0; color: var(--vp-c-text-2); font-size: 15px; line-height: 1.8; }
.card-action { display: flex; align-items: center; gap: 8px; margin-top: auto; padding-top: 28px; font-size: 14px; font-weight: 500; }
.card-action svg { width: 16px; height: 16px; fill: none; stroke: currentColor; stroke-width: 1.5; transition: transform .2s; }
.home-card:hover .card-action { color: var(--vp-c-brand-1); }
.home-card:hover .card-action svg { transform: translateX(3px); }
.ink { fill: var(--card-ink); }
.subtle-ink { fill: var(--card-subtle); }
.paper { fill: var(--card-paper); }
.art-shadow { fill: var(--card-shadow); opacity: .7; }
.label { font-size: 12px; font-weight: 600; }
.small-label { font-size: 10px; }
.code { font-family: var(--vp-font-family-mono); font-size: 12px; }
.terminal { fill: #24372a; stroke: #65815c; stroke-width: 1.5; }
.light-code { fill: #e0efda; }
.prompt { fill: #aad29e; }
.muted-code { fill: #a1b699; }
.outline { stroke: var(--card-outline); stroke-width: 1.3; }
.mode-selected { fill: #52794c; }
.mode-text { fill: #53714c; font-size: 10px; }
.mode-active { fill: #fff; font-size: 10px; }
.tile { stroke: var(--card-outline); stroke-width: 1.3; }
.selected-tile { stroke: #cc895f; stroke-width: 2; }
.tile-label { font-size: 16px; font-weight: 600; }
.tile-check { fill: #c8845f; }
.skill-strip { fill: #47372c; }
.skill-badge { fill: #fff; font-size: 8px; font-weight: 700; }
.skill-text { fill: #f4dfcd; font-size: 11px; }
.browser-outline { stroke: var(--card-outline); stroke-width: 1.4; }
.browser-bar { fill: #edf2f8; }
.browser-dot { fill: #b0bfd1; }
.address { font-size: 9px; }
.browser-line { fill: #e1e9f2; }
.browser-button { fill: #fff; }
.cursor { fill: #22394e; }
.browser-tag { fill: #2b4158; }
.tag-text { fill: #deebf6; font-size: 10px; }
.mcp-source { stroke: var(--card-outline); stroke-width: 1.2; }
.custom-source { fill: none; stroke-dasharray: 3 3; }
.source-label { font-size: 10px; }
.connector { fill: none; stroke: #a48bba; stroke-width: 1.5; stroke-linejoin: round; }
.mcp-hub { fill: #3f304e; }
.hub-title { fill: #d5c1e7; font-size: 11px; }
.hub-rule { stroke: #665274; }
.hub-code { fill: #d3ecca; font-size: 11px; }
.hub-muted { fill: #d5c1e7; }
.dark .home-card { --card-paper: #27372c; --card-ink: #e0ebdb; --card-subtle: #afc1a8; --card-outline: #5d7356; --card-shadow: #111e14; }
.dark .card-art { background-color: #233128; background-image: radial-gradient(#bed0b510 .65px, transparent .65px); }
.dark .card-1 { --card-paper: #3b3029; --card-ink: #f2e2d1; --card-subtle: #cfb397; --card-outline: #79604d; --card-shadow: #261c14; }
.dark .card-1 .card-art { background-color: #302821; }
.dark .card-2 { --card-paper: #293a4c; --card-ink: #dde9f5; --card-subtle: #afc2d5; --card-outline: #5d7895; --card-shadow: #17222d; }
.dark .card-2 .card-art { background-color: #24323f; }
.dark .card-3 { --card-paper: #3a2d45; --card-ink: #eadcf4; --card-subtle: #c6b0d7; --card-outline: #806791; --card-shadow: #24192d; }
.dark .card-3 .card-art { background-color: #30263a; }
.dark .mode-text { fill: #cee0c6; }
.dark .browser-bar { fill: #354b61; }
.dark .browser-line { fill: #455c72; }
@media (min-width: 640px) { .home-cards { padding-right: 48px; padding-left: 48px; } }
@media (min-width: 960px) { .home-cards { padding-right: 64px; padding-left: 64px; } }
@media (max-width: 1199px) { .cards-container { grid-template-columns: repeat(2, minmax(0, 1fr)); } .scene { max-height: 240px; } }
@media (max-width: 639px) { .cards-container { grid-template-columns: 1fr; gap: 24px; } .home-cards { padding-bottom: 48px; } .card-body { padding: 22px; } .scene { max-height: 220px; } }
@media (prefers-reduced-motion: reduce) { .home-card, .card-action svg { transition: none; } .home-card:hover, .home-card:hover .card-action svg { transform: none; } }
</style>
