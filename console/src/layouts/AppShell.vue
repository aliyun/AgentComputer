<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { onBeforeRouteLeave, onBeforeRouteUpdate, useRoute, useRouter } from 'vue-router'
import SettingsStatus from '@/components/SettingsStatus.vue'
import { anyDirty } from '@/stores/settings'
import { useI18n } from 'vue-i18n'
import { useAuth } from '@/stores/auth'
import { docsHref, setLang, type Lang } from '@/i18n'
import brandIcon from '@/assets/agentcomputer.svg?no-inline'

const { t, locale } = useI18n()
const route = useRoute()
const router = useRouter()
const { logout } = useAuth()
const menuOpen = ref(false)

const navGroups = [
  {
    key: 'workspace.runtime',
    items: [
      { name: 'overview', key: 'nav.overview', icon: 'M3 3h7v7H3zM14 3h7v7h-7zM3 14h7v7H3zM14 14h7v7h-7z' },
      { name: 'execution', key: 'nav.execution', icon: 'M5 4h14a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V6a2 2 0 0 1 2-2ZM8 21h8M12 17v4' },
    ],
  },
  {
    key: 'workspace.integration',
    items: [
      { name: 'mcp', key: 'nav.mcp', icon: 'M8 3v5M16 3v5M6 8h12v3a6 6 0 0 1-12 0V8ZM12 17v4' },
      { name: 'tools', key: 'nav.tools', icon: 'm14 5 5-2a7 7 0 0 1-9 9l-6 6a2 2 0 0 0 3 3l6-6a7 7 0 0 0 8-10l-4 4-3-4Z' },
      { name: 'api-debug', key: 'nav.apiDebug', icon: 'm4 7 5 5-5 5M13 17h7' },
    ],
  },
  {
    key: 'workspace.management',
    items: [
      { name: 'secrets', key: 'nav.secrets', icon: 'M13 8a5 5 0 1 1-10 0 5 5 0 0 1 10 0ZM12 12l9 9M16 16l3-3M18 18l3-3' },
      { name: 'logs', key: 'nav.logs', icon: 'M6 3h12v18H6zM9 8h6M9 12h6M9 16h4' },
      { name: 'settings', key: 'nav.settings', icon: 'M3 7h3M10 7h11M3 17h11M18 17h3M10 7a2 2 0 1 1-4 0 2 2 0 0 1 4 0ZM18 17a2 2 0 1 1-4 0 2 2 0 0 1 4 0Z' },
    ],
  },
] as const
const currentTitle = computed(() => t(navGroups.flatMap(group => [...group.items]).find(item => item.name === route.name)?.key ?? 'nav.overview'))
const docs = computed(() => docsHref(locale.value as Lang))
watch(() => route.name, () => { menuOpen.value = false })

const editors = new Set(['execution', 'settings', 'mcp', 'tools'])
onBeforeRouteUpdate((to, from) => {
  if (to.name !== from.name && editors.has(String(from.name)) && anyDirty.value) return window.confirm(t('settings.leaveDraft'))
})
onBeforeRouteLeave(to => {
  if (to.name !== 'login' && anyDirty.value) return window.confirm(t('settings.leaveDraft'))
})
function beforeUnload(event: BeforeUnloadEvent) {
  if (!anyDirty.value) return
  event.preventDefault()
  event.returnValue = ''
}
onMounted(() => window.addEventListener('beforeunload', beforeUnload))
onUnmounted(() => window.removeEventListener('beforeunload', beforeUnload))

async function onLogout() {
  if (anyDirty.value && !window.confirm(t('settings.logoutDraft'))) return
  await logout()
  router.replace({ name: 'login' })
}
</script>

<template>
  <div class="shell">
    <a class="skip-link" href="#console-main">{{ t('workspace.skip') }}</a>
    <aside class="rail">
      <div class="brand">
        <img class="mark" :src="brandIcon" alt="" width="32" height="32" />
        <div class="brand-copy"><span class="wordmark">Agent Computer</span><span class="brand-label">{{ t('workspace.console') }}</span></div>
        <button type="button" class="menu-toggle btn btn-sm" aria-controls="console-navigation" :aria-expanded="menuOpen" @click="menuOpen = !menuOpen">{{ t(menuOpen ? 'workspace.closeMenu' : 'workspace.navigation') }}</button>
      </div>
      <nav id="console-navigation" class="rail-nav" :class="{ expanded: menuOpen }" :aria-label="t('workspace.navigation')">
        <div v-for="group in navGroups" :key="group.key" class="nav-group">
          <div class="nav-label">{{ t(group.key) }}</div>
          <RouterLink v-for="item in group.items" :key="item.name" :to="{ name: item.name }" class="nav-item" exact-active-class="active">
            <svg viewBox="0 0 24 24" class="nav-icon" aria-hidden="true"><path :d="item.icon" /></svg>
            <span>{{ t(item.key) }}</span>
          </RouterLink>
        </div>
      </nav>
      <div class="rail-foot" :class="{ expanded: menuOpen }">
        <a :href="docs" class="help-link" target="_blank" rel="noopener noreferrer">{{ t('nav.docs') }}<span aria-hidden="true">↗</span></a>
        <a href="mailto:os@alibabacloud.com" class="help-link">{{ t('common.contact') }}<span aria-hidden="true">↗</span></a>
      </div>
    </aside>
    <div class="workspace">
      <header class="topbar">
        <nav class="breadcrumb" :aria-label="t('workspace.breadcrumb')"><span>{{ t('workspace.console') }}</span><span aria-hidden="true">/</span><span class="current" aria-current="page">{{ currentTitle }}</span></nav>
        <div class="top-actions">
          <div class="lang" role="group" aria-label="Language">
            <button type="button" :class="{ on: locale === 'en' }" :aria-pressed="locale === 'en'" @click="setLang('en')">EN</button>
            <span class="sep" aria-hidden="true">/</span>
            <button type="button" :class="{ on: locale === 'zh' }" :aria-pressed="locale === 'zh'" @click="setLang('zh')">中文</button>
          </div>
          <button type="button" class="logout" @click="onLogout">{{ t('nav.logout') }}</button>
        </div>
      </header>
      <main id="console-main" class="content" tabindex="-1">
        <SettingsStatus />
        <RouterView v-slot="{ Component, route: viewRoute }"><component :is="Component" :key="viewRoute.name" /></RouterView>
      </main>
    </div>
  </div>
</template>

<style scoped>
.shell { display: grid; grid-template-columns: var(--sidebar-w) minmax(0, 1fr); min-height: 100%; }
.skip-link { position: fixed; top: 8px; left: 8px; z-index: 10; padding: 10px 16px; border-radius: var(--radius); background: var(--surface-raised); transform: translateY(-150%); }
.skip-link:focus { transform: none; }
.rail { position: sticky; top: 0; display: flex; flex-direction: column; height: 100dvh; padding: var(--sp-5) var(--sp-3) var(--sp-4); border-right: 1px solid var(--rule); background: var(--surface-sunk); }
.brand { display: flex; align-items: center; gap: var(--sp-3); padding: 0 var(--sp-2) var(--sp-6); }
.mark { display: block; flex-shrink: 0; width: 32px; height: 32px; }
.brand-copy { display: grid; gap: 2px; }
.wordmark { font-size: 14px; font-weight: 600; letter-spacing: -0.02em; }
.brand-label { font-size: 12px; color: var(--ink-faint); }
.menu-toggle { display: none; margin-left: auto; }
.rail-nav { flex: 1; min-height: 0; overflow-y: auto; }
.nav-group { display: grid; gap: var(--sp-1); margin-bottom: var(--sp-5); }
.nav-label { padding: 0 var(--sp-3) var(--sp-2); color: var(--ink-faint); font-size: 12px; }
.nav-item { display: flex; align-items: center; gap: var(--sp-3); min-height: 40px; padding: 9px var(--sp-3); border-radius: var(--radius); color: var(--ink-muted); font-size: 13px; text-decoration: none; transition: color 0.15s, background 0.15s; }
.nav-item:hover { background: var(--surface-inset); color: var(--ink); text-decoration: none; }
.nav-item.active { background: var(--accent-soft); color: var(--accent); font-weight: 500; }
.nav-icon { width: 18px; height: 18px; flex-shrink: 0; fill: none; stroke: currentColor; stroke-width: 1.6; stroke-linecap: round; stroke-linejoin: round; }
.rail-foot { display: grid; gap: var(--sp-2); margin-top: auto; padding: var(--sp-4) var(--sp-3) 0; border-top: 1px solid var(--rule); }
.help-link { display: flex; align-items: center; justify-content: space-between; min-height: 32px; color: var(--ink-muted); font-size: 12px; }
.workspace { min-width: 0; }
.topbar { position: sticky; top: 0; z-index: 3; display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: var(--sp-3); min-height: 60px; padding: var(--sp-3) var(--sp-6); border-bottom: 1px solid var(--rule); background: var(--surface-raised); }
.breadcrumb { display: flex; align-items: center; gap: var(--sp-3); font-size: 12px; color: var(--ink-faint); }
.breadcrumb .current { color: var(--ink); font-weight: 500; }
.top-actions, .lang { display: flex; align-items: center; }
.top-actions { gap: var(--sp-4); }
.lang { gap: 2px; }
.lang button, .logout { min-height: 32px; padding: 4px 6px; border: 0; border-radius: var(--radius); background: none; color: var(--ink-muted); font-family: inherit; font-size: 12px; cursor: pointer; }
.lang button:hover, .logout:hover { background: var(--surface-inset); color: var(--accent); }
.lang button.on { color: var(--ink); font-weight: 500; }
.lang .sep { color: var(--rule-strong); }
.logout { border-left: 1px solid var(--rule); padding-left: var(--sp-4); border-radius: 0; }
.content { min-width: 0; padding: var(--sp-6); outline: none; }
.content > :deep(*) { max-width: var(--content-max); margin: 0 auto; }
.content > :deep(.settings-activity:not(:empty)) { margin-bottom: var(--sp-4); }
@media (max-width: 760px) {
  .shell { grid-template-columns: minmax(0, 1fr); }
  .rail { position: static; height: auto; padding: var(--sp-4); border-right: 0; border-bottom: 1px solid var(--rule); }
  .brand { padding: 0; }
  .menu-toggle { display: inline-flex; }
  .rail-nav, .rail-foot { display: none; }
  .rail-nav.expanded { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: var(--sp-3); margin-top: var(--sp-5); }
  .nav-group { margin-bottom: var(--sp-3); }
  .nav-item { padding: var(--sp-2); font-size: 12px; }
  .nav-icon { width: 16px; height: 16px; }
  .nav-label { padding-left: var(--sp-2); }
  .rail-foot.expanded { display: flex; justify-content: space-between; }
  .topbar { position: static; min-height: 52px; padding: var(--sp-2) var(--sp-4); }
  .content { padding: var(--sp-5) var(--sp-4); }
}
@media (max-width: 480px) {
  .rail-nav.expanded { grid-template-columns: 1fr; }
  .nav-group { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .nav-label { grid-column: 1 / -1; }
  .top-actions { gap: var(--sp-2); }
  .topbar { gap: var(--sp-2); }
  .breadcrumb { gap: var(--sp-2); }
}
</style>
