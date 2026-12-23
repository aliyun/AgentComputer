<script setup lang="ts">
import { computed, onUnmounted, ref, watch } from 'vue'
import { NAlert, NButton, NInput } from 'naive-ui'
import { active, busy, dirtyCount, discard, editable, loadDefaults, retryPending, retryScope, rollbackValues, settings, setValue, stale, submit, value } from '@/stores/settings'
import { useI18n } from 'vue-i18n'
import ToolCard from '@/components/ToolCard.vue'
import SettingsReceipt from '@/components/SettingsReceipt.vue'
import McpServerCard from '@/components/McpServerCard.vue'
import { api, ApiError } from '@/api/client'
import type { ToolGroup, ToolsPayload } from '@/api/types'

const { t } = useI18n()
const loading = ref(false)
const loadError = ref(false)
const action = ref<string>()

const payload = ref<ToolsPayload | null>(null)
const filter = ref('')
const path = 'disabled_tools'
const disabledNames = computed(() => new Set(value('tools', path) as string[]))
const hasField = computed(() => settings.value?.fields.some(f => f.scope === 'tools' && f.path === path && !f.readonly))
const changes = computed(() => dirtyCount('tools'))
const changedTools = computed(() => {
  const saved = new Set(settings.value?.desired.disabled_tools ?? [])
  return new Set([...saved, ...disabledNames.value].filter(name => saved.has(name) !== disabledNames.value.has(name))).size
})
const rollback = computed(() => rollbackValues('tools'))
const writeLocked = computed(() => !editable.value || !!busy.value || active.value || retryPending.value)
const draftLocked = computed(() => !editable.value || busy.value === 'tools' || retryScope.value === 'tools')
const absentTools = computed(() => {
  const listed = new Set(payload.value?.groups.flatMap(g => g.tools.map(tool => tool.name)) ?? [])
  return payload.value ? [...disabledNames.value].filter(name => !listed.has(name)) : []
})

// The server settles asynchronously after a reconnect, so the page polls while
// any server is mid-connection and stops once nothing is in flight. Deliberately
// not polling through a backoff wait, which can last a minute.
let timer: number | undefined

function schedule() {
  clearTimeout(timer)
  if (payload.value?.settling) {
    timer = window.setTimeout(load, 2000)
  }
}

let mounted = true
let loadVersion = 0
onUnmounted(() => { mounted = false; clearTimeout(timer) })
watch(() => settings.value?.generation, generation => { if (generation !== undefined) void load() })

async function load() {
  if (!mounted) return
  const version = ++loadVersion
  clearTimeout(timer)
  loading.value = true
  try {
    const result = await api.tools()
    if (!mounted || version !== loadVersion) return
    payload.value = result
    loadError.value = false
  } catch (err) {
    if (mounted && version === loadVersion && (!(err instanceof ApiError) || !err.unauthorized)) loadError.value = true
    return
  } finally {
    if (mounted && version === loadVersion) loading.value = false
  }
  schedule()
}

/** Group titles come from the server as an i18n key for built-ins and a plain
 * server name for MCP groups, so exactly one of the two is translated. */
function groupTitle(g: ToolGroup): string {
  return g.titleKey ? t(g.titleKey) : g.title
}

const groups = computed<ToolGroup[]>(() => {
  const all = payload.value?.groups ?? []
  const q = filter.value.trim().toLowerCase()
  if (!q) return all
  return all
    .map((g) => ({
      ...g,
      tools: g.tools.filter(
        (tool) =>
          tool.name.toLowerCase().includes(q) || tool.description.toLowerCase().includes(q),
      ),
    }))
    // While filtering, an empty group is noise rather than information — the
    // "configured but contributed nothing" message only means something in the
    // unfiltered view.
    .filter((g) => g.tools.length > 0)
})

const anyMatch = computed(() => groups.value.some((g) => g.tools.length > 0))

function toggle(name: string, disabled: boolean) {
  const next = new Set(disabledNames.value)
  if (disabled) next.add(name)
  else next.delete(name)
  const original = settings.value?.desired.disabled_tools ?? []
  const ordered = [...original.filter(n => next.has(n)), ...[...next].filter(n => !original.includes(n))]
  setValue('tools', path, ordered)
}
async function save(apply: boolean) {
  action.value = apply ? 'apply' : 'save'
  try { return await submit('tools', { apply, done: () => { discard('tools'); void load() } }) } finally { action.value = undefined }
}
async function undo() {
  action.value = 'undo'
  try { return await submit('tools', { apply: false, changes: rollback.value, notes: ['rollback'], done: () => void load() }) } finally { action.value = undefined }
}
async function defaults() {
  action.value = 'defaults'
  try { await loadDefaults('tools') } finally { action.value = undefined }
}

load()
</script>

<template>
  <div class="reveal">
    <header class="page-head">
      <h1>{{ t('tools.title') }}</h1>
      <p>{{ t('settings.toolsIntro') }} <RouterLink :to="{ name: 'mcp' }">{{ t('nav.mcp') }}</RouterLink></p>
    </header>
    <NAlert v-if="stale('tools') && changes" class="group" type="warning">{{ t('settings.rebase') }}</NAlert>

    <NAlert v-if="loadError" type="warning" class="group" role="status">{{ t('settings.toolsLoadFailed') }} <NButton size="tiny" :disabled="loading" @click="load">{{ t('common.retry') }}</NButton></NAlert>
    <p v-if="loading && !payload" class="panel empty" role="status">{{ t('common.loading') }}</p>
    <p v-else-if="payload && !payload.total && !loadError" class="panel empty">{{ t('settings.toolsEmpty') }}</p>
    <div class="bar">
      <NInput
        v-model:value="filter"
        size="small"
        clearable
        :placeholder="t('tools.filter')"
        :aria-label="t('tools.filter')"
        class="filter"
      />
      <NButton size="small" :loading="loading" :disabled="loading" @click="load">{{ t('logs.refresh') }}</NButton>
      <span v-if="payload && !loadError" class="count mono">
        {{ t('tools.counter', { enabled: payload.enabled, total: payload.total }) }}
      </span>
    </div>

    <p v-if="payload && !anyMatch && filter" class="empty panel">{{ t('tools.no_match') }}</p>

    <section v-for="group in groups" :key="group.kind + group.title" class="panel group">
      <!-- An MCP group's header is the server's status card: its state and its
           tools cannot drift apart on screen because they are one block. -->
      <McpServerCard
        v-if="group.status"
        :status="group.status"
        :can-act="false"
        compact
        class="group-head mcp"
      />
      <div v-else class="panel-head group-head">
        <h2>{{ groupTitle(group) }}</h2>
        <span class="hint mono">{{ group.tools.length }}</span>
      </div>

      <p v-if="group.tools.length === 0" class="empty">{{ t('tools.group_empty') }}</p>
      <div v-else>
        <ToolCard
          v-for="tool in group.tools"
          :key="tool.name"
          :tool="{ ...tool, disabled: disabledNames.has(tool.name) }"
          :can-toggle="!!hasField && !draftLocked"
          @toggle="toggle"
        />
      </div>
    </section>
    <section v-if="absentTools.length" class="panel panel-body group edit-stack">
      <p class="hint">{{ t('settings.absentTools') }}</p>
      <div class="edit-actions" v-for="name in absentTools" :key="name"><code>{{ name }}</code><NButton size="tiny" :disabled="draftLocked" @click="toggle(name, false)">{{ t('settings.removeRule') }}</NButton></div>
    </section>
    <SettingsReceipt scope="tools" :action="action" />
    <div v-if="changes || Object.keys(rollback).length || hasField" class="settings-bar">
      <strong aria-live="polite">{{ t('settings.scope.tools') }} · {{ t(changes ? 'settings.toolChanges' : 'settings.noDraft', { n: changedTools }) }}</strong>
      <div class="edit-actions">
        <NButton size="small" :disabled="!changes || draftLocked" @click="discard('tools')">{{ t('settings.discard') }}</NButton>
        <NButton size="small" :loading="busy === 'tools' && action === 'defaults'" :disabled="writeLocked" @click="defaults">{{ t('settings.defaults') }}</NButton>
        <NButton v-if="Object.keys(rollback).length" size="small" :loading="busy === 'tools' && action === 'undo'" :disabled="writeLocked" @click="undo">{{ t('settings.undoPending') }}</NButton>
        <NButton size="small" :loading="busy === 'tools' && action === 'save'" :disabled="!changes || writeLocked" @click="save(false)">{{ t('settings.saveOnly') }}</NButton>
        <NButton size="small" type="primary" :disabled="!changes || writeLocked" :loading="busy === 'tools' && action === 'apply'" @click="save(true)">{{ t('settings.saveApply') }}</NButton>
      </div>
    </div>
  </div>
</template>

<style scoped>
.bar {
  display: flex;
  align-items: center;
  gap: var(--sp-3);
  flex-wrap: wrap;
  margin-bottom: var(--sp-4);
}

.filter {
  max-width: 280px;
}

.count {
  color: var(--ink-faint);
  font-size: 12px;
}

.group {
  margin-bottom: var(--sp-5);
  overflow: hidden;
}

.group-head {
  background: var(--surface-sunk);
}

.group-head.mcp {
  border-bottom: 1px solid var(--rule);
}
</style>
