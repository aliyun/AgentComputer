import { defineConfig } from 'vitepress'

// The site is served from the Go binary at /docs/, by http.FileServer over an
// embedded FS. Two consequences are baked into this config:
//
//   base:     without it Vite emits root-absolute /assets/... URLs that 404
//             under the sub-path.
//   outDir:   the default .vitepress/dist is invisible to //go:embed, which
//             silently skips path elements beginning with a dot.
//
// cleanUrls is also left at its default (false) on purpose: http.FileServer
// resolves directories to index.html and redirects /dir to /dir/, but it never
// probes /foo for foo.html, which is what cleanUrls output would require.

const sidebarEn = [
  {
    text: 'Getting Started',
    items: [
      { text: 'Introduction', link: '/guide/start/introduction' },
      { text: 'Quick Start', link: '/guide/start/quick-start' },
    ],
  },
  { text: 'Agent Integration', link: '/guide/integration/overview' },
  { text: 'MCP Tools', link: '/guide/tools' },
  {
    text: 'Computer',
    items: [
      { text: 'Computer Images', link: '/guide/computer/image' },
      { text: 'Lifecycle', link: '/guide/computer/lifecycle' },
      { text: 'Browser Usage', link: '/guide/computer/browser' },
      { text: 'Computer Use', link: '/guide/computer/computer-use' },
    ],
  },
  { text: 'Admin Console', link: '/guide/console' },
  { text: 'Secrets', link: '/guide/secrets' },
  {
    text: 'CLI (agc)',
    items: [
      { text: 'Overview', link: '/guide/cli/overview' },
      { text: 'Commands & Code', link: '/guide/cli/exec' },
      { text: 'Files', link: '/guide/cli/files' },
      { text: 'Secrets', link: '/guide/cli/secrets' },
    ],
  },
  {
    text: 'Confine (Standalone Tool)',
    items: [
      { text: 'Overview', link: '/guide/confine/overview' },
      { text: 'Basic Usage', link: '/guide/confine/usage' },
    ],
  },
  {
    text: 'Python SDK',
    items: [
      { text: 'Overview', link: '/guide/sdk/python/overview' },
      { text: 'Commands & Code', link: '/guide/sdk/python/exec' },
      { text: 'Files', link: '/guide/sdk/python/files' },
      { text: 'Secrets', link: '/guide/sdk/python/secrets' },
      { text: 'Errors', link: '/guide/sdk/python/errors' },
    ],
  },
  {
    text: 'REST API',
    items: [
      { text: 'Overview', link: '/guide/api/overview' },
      { text: 'Shell Execution', link: '/guide/api/exec-shell' },
      { text: 'Code Execution', link: '/guide/api/exec-code' },
      { text: 'Languages', link: '/guide/api/languages' },
      { text: 'Capabilities', link: '/guide/api/capabilities' },
      { text: 'File API', link: '/guide/api/file' },
      { text: 'Secrets API', link: '/guide/api/secrets' },
    ],
  },
  {
    text: 'Console Configuration',
    items: [
      { text: 'Configuration Guide', link: '/guide/config/basics' },
      { text: 'Execution Environment', link: '/guide/config/execution' },
      { text: 'Tools & Integrations', link: '/guide/config/integrations' },
      { text: 'Configuration Walkthrough', link: '/guide/config/example' },
    ],
  },
  { text: 'FAQ', link: '/guide/faq' },
]

const sidebarZh = [
  {
    text: '开始使用',
    items: [
      { text: '产品概述', link: '/zh/guide/start/introduction' },
      { text: '快速开始', link: '/zh/guide/start/quick-start' },
    ],
  },
  { text: 'Agent 接入', link: '/zh/guide/integration/overview' },
  { text: 'MCP 工具列表', link: '/zh/guide/tools' },
  {
    text: 'Computer',
    items: [
      { text: 'Computer 镜像', link: '/zh/guide/computer/image' },
      { text: '生命周期', link: '/zh/guide/computer/lifecycle' },
      { text: '浏览器使用', link: '/zh/guide/computer/browser' },
      { text: 'Computer Use', link: '/zh/guide/computer/computer-use' },
    ],
  },
  { text: '管理控制台', link: '/zh/guide/console' },
  { text: 'Secrets', link: '/zh/guide/secrets' },
  {
    text: '命令行客户端 (agc)',
    items: [
      { text: '概览', link: '/zh/guide/cli/overview' },
      { text: '执行命令与代码', link: '/zh/guide/cli/exec' },
      { text: '文件操作', link: '/zh/guide/cli/files' },
      { text: 'Secrets 管理', link: '/zh/guide/cli/secrets' },
    ],
  },
  {
    text: 'Confine（独立工具）',
    items: [
      { text: '概述', link: '/zh/guide/confine/overview' },
      { text: '基础用法', link: '/zh/guide/confine/usage' },
    ],
  },
  {
    text: 'Python SDK',
    items: [
      { text: '概览', link: '/zh/guide/sdk/python/overview' },
      { text: '执行命令与代码', link: '/zh/guide/sdk/python/exec' },
      { text: '文件操作', link: '/zh/guide/sdk/python/files' },
      { text: 'Secrets 管理', link: '/zh/guide/sdk/python/secrets' },
      { text: '错误处理', link: '/zh/guide/sdk/python/errors' },
    ],
  },
  {
    text: 'REST API',
    items: [
      { text: '概览', link: '/zh/guide/api/overview' },
      { text: '执行 Shell 命令', link: '/zh/guide/api/exec-shell' },
      { text: '执行代码', link: '/zh/guide/api/exec-code' },
      { text: '查询语言', link: '/zh/guide/api/languages' },
      { text: '查询能力', link: '/zh/guide/api/capabilities' },
      { text: '文件 API', link: '/zh/guide/api/file' },
      { text: 'Secrets API', link: '/zh/guide/api/secrets' },
    ],
  },
  {
    text: '控制台配置',
    items: [
      { text: '配置指南', link: '/zh/guide/config/basics' },
      { text: '执行环境', link: '/zh/guide/config/execution' },
      { text: '工具与集成', link: '/zh/guide/config/integrations' },
      { text: '配置操作示例', link: '/zh/guide/config/example' },
    ],
  },
  { text: '常见问题', link: '/zh/guide/faq' },
]

export default defineConfig({
  title: 'Agent Computer',
  description: 'A cloud computer for AI agents, exposed over MCP and REST',
  base: '/docs/',
  outDir: '../web/docsite/dist',
  head: [
    ['link', { rel: 'icon', type: 'image/svg+xml', href: 'data:image/svg+xml,%3Csvg xmlns=%22http://www.w3.org/2000/svg%22 viewBox=%220 0 32 32%22%3E%3Crect width=%2232%22 height=%2232%22 rx=%227%22 fill=%22%233455db%22/%3E%3Cpath d=%22m9 23 7-14 7 14M12 18h8%22 fill=%22none%22 stroke=%22white%22 stroke-width=%222.5%22 stroke-linecap=%22round%22 stroke-linejoin=%22round%22/%3E%3C/svg%3E' }],
  ],
  themeConfig: {
    search: {
      provider: 'local',
      options: {
        locales: {
          zh: {
            translations: {
              button: { buttonText: '搜索文档', buttonAriaLabel: '搜索文档' },
              modal: {
                displayDetails: '显示详细列表',
                resetButtonTitle: '清除查询条件',
                noResultsText: '无法找到相关结果',
                footer: { selectText: '选择', navigateText: '切换', closeText: '关闭' },
              },
            },
          },
        },
      },
    },
    outline: [2, 3],
  },
  locales: {
    root: {
      label: 'English',
      lang: 'en-US',
      themeConfig: {
        nav: [
          { text: 'Guide', link: '/guide/start/introduction', activeMatch: '/guide/' },
          { text: 'REST API', link: '/guide/api/overview', activeMatch: '/guide/api/' },
          { text: 'Console Configuration', link: '/guide/config/basics', activeMatch: '/guide/config/' },
        ],
        sidebar: sidebarEn,
        footer: {
          message:
            'Admin console: /admin · Contact us: <a href="mailto:os@alibabacloud.com">os@alibabacloud.com</a>',
        },
      },
    },
    zh: {
      label: '中文',
      lang: 'zh-CN',
      link: '/zh/',
      description: '为 AI Agent 准备的云电脑，通过 MCP 与 REST API 开放',
      themeConfig: {
        nav: [
          { text: '指南', link: '/zh/guide/start/introduction', activeMatch: '/zh/guide/' },
          { text: 'REST API', link: '/zh/guide/api/overview', activeMatch: '/zh/guide/api/' },
          { text: '控制台配置', link: '/zh/guide/config/basics', activeMatch: '/zh/guide/config/' },
        ],
        sidebar: sidebarZh,
        outlineTitle: '本页目录',
        darkModeSwitchLabel: '外观',
        lightModeSwitchTitle: '切换到浅色模式',
        darkModeSwitchTitle: '切换到深色模式',
        sidebarMenuLabel: '菜单',
        returnToTopLabel: '回到顶部',
        langMenuLabel: '切换语言',
        docFooter: { prev: '上一页', next: '下一页' },
        footer: {
          message:
            '管理控制台：/admin · 联系我们：<a href="mailto:os@alibabacloud.com">os@alibabacloud.com</a>',
        },
      },
    },
  },
})
