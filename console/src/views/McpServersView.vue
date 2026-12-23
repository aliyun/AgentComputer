<script lang="ts">
import { reactive as sharedReactive, watch as watchSession } from 'vue'
import type { McpEditor } from '@/config/values'
import { equal } from '@/config/schema'
import { authed } from '@/stores/auth'
import { mcpDraftDirty } from '@/stores/settings'
// A drawer is only a view of the MCP drafts. Closing it never serializes them.
interface EditorDraft { name: string; original: string | null; base: number; initial: McpEditor; editor: McpEditor }
const editors = sharedReactive(new Map<string, EditorDraft>())
function dirty(item: EditorDraft) { return item.original === null || item.name !== item.original || !equal(item.initial, item.editor) }
watchSession(editors, () => { mcpDraftDirty.value = [...editors.values()].some(dirty) }, { deep: true, flush: 'sync' })
watchSession(authed, yes => { if (!yes) editors.clear() }, { flush: 'sync' })
</script>

<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, useId, watch } from 'vue'
import { NAlert, NButton, NDrawer, NDrawerContent, NInput, NSelect, NSwitch, NTag } from 'naive-ui'
import { useI18n } from 'vue-i18n'
import { useRoute } from 'vue-router'
import ConfigField from '@/components/ConfigField.vue'
import OrderedRows from '@/components/OrderedRows.vue'
import McpServerCard from '@/components/McpServerCard.vue'
import SettingsReceipt from '@/components/SettingsReceipt.vue'
import { api } from '@/api/client'
import type { MCPServerCfg, MCPServersPayload, Mode } from '@/api/types'
import { clone, modes, parseMcpUnit, serverMap, type Field } from '@/config/schema'
import { fieldError, mcpEditor, serverDefinition } from '@/config/values'
import { active, busy, computerMcpAssociations, discardMcpDefaults, editable, groupProblem, loadDefaults, mcpDefaults, problem, rebaseMcpDefinition, reconnectMcp, retryPending, retryScope, retryWrite, revisionConflict, saveMcpDefaults, settings, submit } from '@/stores/settings'
const { t } = useI18n({ useScope: 'local', missingWarn: false, fallbackWarn: false, messages: {
  en: { mcpEdit: { conflicts: 'Your draft changes these fields, which also changed in the saved definition: {fields}. Confirming will replace the saved values for these fields.', removed: 'This definition was deleted from saved settings. Saving the draft will recreate a definition.' } },
  zh: { mcpEdit: { conflicts: '草稿和已保存配置都更改了这些字段：{fields}。确认后将覆盖这些字段的已保存值。', removed: '此定义已从保存配置中删除。保存草稿将重新创建定义。' } },
} })
const route = useRoute()
const status = ref<MCPServersPayload>()
const statusError = ref(false)
const filter = ref<Mode | 'any'>('any')
const drawerKey = ref<string>()
const root = ref<HTMLElement>()
const draft = computed(() => drawerKey.value === undefined ? undefined : editors.get(drawerKey.value))
const error = ref<{ field: string; code: string }>()
const errorID = useId()
const reconnecting = ref<string>()
const desired = computed(() => serverMap(settings.value?.desired))
const runtime = computed(() => serverMap(settings.value?.effective))
const staleDraft = computed(() => !!draft.value && (draft.value.base !== settings.value?.revision || revisionConflict.has('mcp')))
const latestDefinition = computed(() => draft.value?.original ? desired.value[draft.value.original] : undefined)
const rebased = computed(() => {
  const item = draft.value
  if (!item) return
  const definition = serverDefinition(item.editor)
  return item.original === null ? { definition, conflicts: [] } : rebaseMcpDefinition(serverDefinition(item.initial), definition, latestDefinition.value)
})
const definitionLabels: Record<keyof MCPServerCfg, string> = {
  transport: 'config.mcp_transport', command: 'config.mcp_command', args: 'config.mcp_args', env: 'config.computer_env',
  url: 'config.mcp_url', bearer_token_file: 'config.mcp_token_file', enabled: 'settings.definitionEnabled', modes: 'config.mcp_modes',
  init_timeout: 'config.mcp_init_timeout', call_timeout: 'config.mcp_call_timeout', health_interval: 'settings.healthInterval',
}
const drawerLocked = computed(() => !editable.value || busy.value === 'mcp' || retryScope.value === 'mcp')
const locked = computed(() => !editable.value || !!busy.value || active.value || retryPending.value)
const modeOptions = computed(() => modes.map(value => ({ label: t(`settings.mode.${value}`), value })))
const liveStatus = computed(() => new Map((status.value?.servers ?? []).map(item => [item.name, item])))
const names = computed(() => [...new Set([...Object.keys(desired.value), ...Object.keys(runtime.value), ...liveStatus.value.keys(), ...Array.from(editors.keys()).filter(Boolean)])].sort((a, b) => a.localeCompare(b)).filter(name => {
  const definition = desired.value[name] ?? runtime.value[name]
  return filter.value === 'any' || definition?.modes === undefined || definition.modes.includes(filter.value)
}))
const envField: Field = { path: 'env', kind: 'env', labelKey: 'config.computer_env' }
const durations: Field[] = [
  { path: 'init_timeout', kind: 'duration', labelKey: 'config.mcp_init_timeout', descKey: 'settings.mcpTimeoutHelp' },
  { path: 'call_timeout', kind: 'duration', labelKey: 'config.mcp_call_timeout', descKey: 'settings.mcpTimeoutHelp' },
  { path: 'health_interval', kind: 'duration', labelKey: 'settings.healthInterval', descKey: 'settings.healthHelp' },
]
let live = true
let timer: number | undefined
let statusRequest = 0
async function load() {
  const current = ++statusRequest
  try {
    const next = await api.mcpServers()
    if (live && current === statusRequest) { status.value = next; statusError.value = false }
  } catch { if (live && current === statusRequest) statusError.value = true }
}
async function poll() { await load(); if (live) timer = window.setTimeout(poll, 2000) }
onMounted(poll)
onUnmounted(() => { live = false; clearTimeout(timer) })
function open(name?: string) {
  if (!settings.value) return
  const key = name ?? ''
  if (!editors.has(key)) {
    const initial = mcpEditor(clone(name && Object.hasOwn(desired.value, name) ? desired.value[name] : undefined))
    editors.set(key, { name: key, original: name ?? null, base: settings.value.revision, initial, editor: clone(initial) })
  }
  error.value = undefined
  drawerKey.value = key
}
function close() {
  if (busy.value === 'mcp') return
  if (draft.value && !dirty(draft.value)) editors.delete(drawerKey.value!)
  drawerKey.value = undefined
}
function resetDraft() { if (drawerKey.value !== undefined) editors.delete(drawerKey.value); drawerKey.value = undefined; error.value = undefined }
let openedFromLink = false
watch([() => route.query.server, settings], ([server, view]) => {
  if (typeof server === 'string' && view && Object.hasOwn(view.desired.mcpServers ?? {}, server) && drawerKey.value === undefined && !openedFromLink) {
    openedFromLink = true; open(server)
  }
}, { flush: 'post', immediate: true })
watch(() => route.query.server, () => { openedFromLink = false }, { flush: 'sync' })
function modesText(def?: MCPServerCfg) {
  if (!def) return '—'
  return def.modes === undefined ? t('settings.allModes') : def.modes.length ? def.modes.map(mode => t(`settings.mode.${mode}`)).join(' · ') : t('settings.noModes')
}
function isAssociated(name: string) {
  return computerMcpAssociations.value.has(name)
}
function fail(field: string, code: string) {
  error.value = { field, code }
  void nextTick(() => {
    const element = Array.from(root.value?.querySelectorAll<HTMLElement>('[data-setting]') ?? []).find(el => el.dataset.setting === field)
    const row = element?.querySelector('.setting-row-card:has(.setting-error)') ?? element
    const target = row?.querySelector<HTMLElement>('input:not([disabled]), button:not([disabled]), [tabindex="0"]') ?? row
    target?.scrollIntoView({ block: 'center' })
    if (target && target instanceof HTMLElement) target.focus({ preventScroll: true })
  })
}
const invalidProps = (field: string) => error.value?.field === field ? { 'aria-invalid': true, 'aria-describedby': errorID } : {}
watch([() => groupProblem('mcp'), drawerLocked], ([issue, locked]) => {
  const item = draft.value
  const path = issue?.field
  if (locked || !item || !path) return
  const boundary = path.lastIndexOf('.')
  const field = path.slice(boundary + 1)
  if (path.slice(0, boundary) === `mcpServers.${item.name}` && Object.hasOwn(definitionLabels, field)) fail(field, 'fieldRejected')
}, { flush: 'post' })
function validate(item: EditorDraft) {
  const { editor: e, name, original } = item
  if (name !== original && !/^[A-Za-z0-9_-]{1,128}$/.test(name)) return fail('name', 'serverName')
  if (name !== original && Object.hasOwn(desired.value, name)) return fail('name', 'serverExists')
  if (e.applicability === 'some' && !e.modes.length) return fail('modes', 'pickModes')
  if (e.transport === 'stdio') {
    if (!e.command?.trim()) return fail('command', 'required')
    const envError = fieldError(envField, e.env)
    if (envError) return fail('env', envError)
  } else {
    try {
      const url = new URL(e.url ?? '')
      if (!/^https?:$/.test(url.protocol) || url.username || url.password || url.hash) return fail('url', 'urlInvalid')
      if (e.bearer_token_file && !e.bearer_token_file.startsWith('/')) return fail('bearer_token_file', 'pathInvalid')
      if (e.bearer_token_file && url.protocol !== 'https:' && !/^(?:localhost\.?|127(?:\.\d{1,3}){3}|\[::1\]|\[::ffff:7f[\da-f]{2}:[\da-f]{1,4}\])$/i.test(url.hostname)) return fail('bearer_token_file', 'tokenHTTPS')
    } catch { return fail('url', 'urlInvalid') }
  }
  for (const f of durations) {
    const code = fieldError(f, e[f.path as 'init_timeout' | 'call_timeout' | 'health_interval'] ?? '')
    if (code) return fail(f.path, code)
  }
  return true
}
function finish(key: string | undefined) {
  if (key !== undefined) editors.delete(key)
  revisionConflict.delete('mcp')
  if (drawerKey.value === key) { drawerKey.value = undefined; error.value = undefined }
  if (live) void load()
}
async function save(apply: boolean) {
  const item = draft.value, candidate = rebased.value
  if (!item || !candidate || !validate(item)) return
  error.value = undefined
  const notes: string[] = []
  const key = drawerKey.value
  const entries: [string, MCPServerCfg | null][] = [[item.name, candidate.definition]]
  if (item.original !== null && item.original !== item.name) { entries.push([item.original, null]); notes.push('renameImpact') }
  if (staleDraft.value) notes.push('rebase')
  await submit('mcp', { servers: Object.fromEntries(entries), apply, notes, done: () => finish(key) })
}
function remove() {
  const name = draft.value?.original
  const notes = ['removeService', ...(draft.value?.base !== settings.value?.revision ? ['rebase'] : [])]
  const key = drawerKey.value
  if (name) void submit('mcp', { servers: { [name]: null }, apply: true, notes, done: () => finish(key) })
}
function rollback(name: string) {
  const definition = Object.hasOwn(runtime.value, name) ? runtime.value[name] : null
  return submit('mcp', { servers: { [name]: definition }, apply: false, notes: ['rollback'] })
}
function canApplyDisable(name: string) {
  if (desired.value[name]?.enabled !== false) return false
  const admission = settings.value?.units.filter(u => {
    const parsed = parseMcpUnit(u.unit)
    return parsed?.name === name && parsed.part === 'admission'
  }) ?? []
  if (admission.some(u => u.status === 'pending_cleanup')) return false
  return (!!runtime.value[name] && runtime.value[name].enabled !== false) || admission.some(u => u.status === 'pending')
}
function applyDisable(name: string) {
  if (locked.value || !canApplyDisable(name)) return Promise.resolve(false)
  // Apply only this saved definition; leave mode and every editor draft intact.
  return submit('mcp', { changes: {}, servers: { [name]: desired.value[name] }, apply: true, done: () => { if (live) void load() } })
}
function canReconnect(name: string) {
  const item = liveStatus.value.get(name)
  return !!status.value?.canAct && !!item?.enabled && item.applicable && item.state !== 'connecting'
}
async function requestReconnect(name: string) {
  if (locked.value || reconnecting.value || !canReconnect(name)) return
  reconnecting.value = name
  try { await reconnectMcp(name, () => { if (live) void load() }) }
  finally { reconnecting.value = undefined }
}
function updateDuration(path: string, value: unknown) {
  if (draft.value) draft.value.editor[path as 'call_timeout' | 'init_timeout' | 'health_interval'] = String(value ?? '')
}
</script>

<template>
  <div class="reveal settings-stack">
    <header class="page-head"><h1>{{ t('mcp.title') }}</h1><p>{{ t('settings.mcpIntro') }}</p></header>
    <div class="edit-actions">
      <NButton type="primary" :disabled="!editable" @click="open()">{{ t('config.mcp_add') }}<template v-if="editors.has('')"> · {{ t('settings.unsaved') }}</template></NButton>
      <NSelect class="mode-filter" :value="filter" :options="[{ label: t('settings.anyFilter'), value: 'any' }, ...modeOptions]" :aria-label="t('settings.filterModes')" @update:value="v => filter = v" />
      <NButton :disabled="locked || !!mcpDefaults" @click="loadDefaults('mcp')">{{ t('settings.defaults') }}</NButton>
    </div>
    <SettingsReceipt scope="mcp" />
    <section v-if="mcpDefaults" class="panel" aria-live="polite">
      <div class="panel-head"><h2>{{ t('settings.mcpDefaultsDraft') }}</h2></div>
      <div class="panel-body edit-stack">
        <NAlert v-if="mcpDefaults.revision !== settings?.revision || revisionConflict.has('mcp')" type="warning">{{ t('settings.rebase') }}</NAlert>
        <template v-if="Object.keys(mcpDefaults.servers).length">
          <p class="hint">{{ t('settings.mcpDefaultsReview') }}</p>
          <ul class="operation-units"><li v-for="(def, name) in mcpDefaults.servers" :key="name"><code>{{ name }}</code> · {{ t(def === null ? 'settings.mcpDefaultsDelete' : 'settings.mcpDefaultsUpdate') }}</li></ul>
        </template>
        <p v-else class="hint">{{ t('settings.no_changes') }}</p>
        <div class="edit-actions">
          <NButton size="small" :disabled="drawerLocked" @click="discardMcpDefaults">{{ t('settings.discard') }}</NButton>
          <NButton size="small" :disabled="locked || !Object.keys(mcpDefaults.servers).length" @click="saveMcpDefaults(false)">{{ t('settings.saveOnly') }}</NButton>
          <NButton size="small" type="primary" :disabled="locked || !Object.keys(mcpDefaults.servers).length" @click="saveMcpDefaults(true)">{{ t('settings.saveApply') }}</NButton>
        </div>
      </div>
    </section>
    <NAlert v-if="statusError" type="warning">{{ t('settings.mcpStatusUnavailable') }}</NAlert>
    <p v-if="settings && !names.length" class="panel empty">{{ t(filter === 'any' ? 'mcp.none' : 'settings.noMatchingServices') }}</p>
    <section v-for="name in names" :key="name" class="panel">
      <McpServerCard v-if="liveStatus.has(name)" :status="liveStatus.get(name)!" :can-act="false" />
      <div v-else class="panel-head"><h2 class="mono">{{ name }}</h2><span class="hint">{{ t('settings.mcpNoConnection') }}</span></div>
      <div class="panel-body edit-stack service-actions">
        <div class="edit-actions">
          <NTag size="small" :type="desired[name] && desired[name].enabled !== false ? 'success' : 'default'">{{ t(!desired[name] ? 'settings.deletedTarget' : desired[name].enabled !== false ? 'settings.definitionEnabled' : 'settings.definitionDisabled') }}</NTag>
          <span>{{ modesText(desired[name] ?? runtime[name]) }}</span>
          <span v-if="desired[name]?.modes && !desired[name].modes!.includes(settings?.effective?.mode as Mode)" class="hint">{{ t('mcp.state.not_applicable') }}</span>
          <RouterLink v-if="isAssociated(name)" :to="{ name: 'execution', query: { tab: 'docker' } }">{{ t('mcp.associated') }}</RouterLink>
        </div>
        <div class="edit-actions">
          <NButton v-if="desired[name]" size="small" :disabled="!editable" @click="open(name)">{{ t('settings.editService') }}<template v-if="editors.has(name) && dirty(editors.get(name)!)"> · {{ t('settings.unsaved') }}</template></NButton>
          <NButton v-if="editors.has(name) && !desired[name]" size="small" @click="open(name)">{{ t('settings.unsaved') }}</NButton>
          <NButton v-if="canApplyDisable(name)" size="small" type="primary" :disabled="locked" @click="applyDisable(name)">{{ t('settings.applyDisable') }}</NButton>
          <NButton v-if="status?.canAct && liveStatus.get(name)?.enabled && liveStatus.get(name)?.applicable" size="small" :loading="reconnecting === name" :disabled="locked || !!reconnecting || !canReconnect(name)" @click="requestReconnect(name)">{{ t('mcp.reconnect') }}</NButton>
          <NButton v-if="!equal(desired[name], runtime[name]) && !!settings?.effective" size="small" :disabled="locked" @click="rollback(name)">{{ t('settings.undoPending') }}</NButton>
        </div>
      </div>
    </section>
    <NDrawer :show="drawerKey !== undefined" :width="560" style="max-width: 100vw" :mask-closable="busy !== 'mcp'" :close-on-esc="busy !== 'mcp'" @update:show="v => { if (!v) close() }">
      <NDrawerContent :title="draft?.original ? t('settings.editService') : t('config.mcp_add')" closable>
        <div v-if="draft" ref="root" class="edit-stack" :key="drawerKey">
          <NAlert v-if="staleDraft" type="warning" role="status">
            {{ t('settings.rebase') }}
            <p v-if="draft.original && !latestDefinition">{{ t('mcpEdit.removed') }}</p>
            <p v-else-if="rebased?.conflicts.length">{{ t('mcpEdit.conflicts', { fields: rebased.conflicts.map(key => t(definitionLabels[key])).join(' · ') }) }}</p>
          </NAlert>
          <NAlert v-if="problem?.scope === 'mcp'" type="warning">{{ t(problem.code === 'uncertain' ? 'settings.uncertain' : problem.code === 'revision_conflict' ? 'settings.revision_conflict' : problem.code === 'preview_expired' ? 'settings.preview_expired' : 'settings.fieldRejected') }}</NAlert>
          <NButton v-if="retryScope === 'mcp'" size="small" class="edit-start" :disabled="!!busy" @click="retryWrite">{{ t('settings.retrySame') }}</NButton>
          <NAlert v-if="error" :id="errorID" type="error" role="alert">{{ t(`settings.${error.code}`) }}</NAlert>
          <label class="edit-stack" data-setting="name">{{ t('config.mcp_name') }} <NInput v-model:value="draft.name" :disabled="drawerLocked" :input-props="invalidProps('name')" /></label>
          <NAlert v-if="draft.original && draft.original !== draft.name" type="warning">{{ t('settings.renameImpact') }} <code>{{ draft.original }}_… → {{ draft.name }}_…</code></NAlert>
          <label class="edit-actions">{{ t('settings.definitionEnabled') }} <NSwitch :value="draft.editor.enabled !== false" :disabled="drawerLocked" @update:value="v => { if (draft) draft.editor.enabled = v }" /></label>
          <div class="edit-stack" data-setting="modes">
            <span>{{ t('config.mcp_modes') }}</span>
            <NSelect v-model:value="draft.editor.applicability" :disabled="drawerLocked" :aria-label="t('config.mcp_modes')" :options="['all', 'some', 'none'].map((value, i) => ({ value, label: t(`settings.${['allModes', 'someModes', 'noModes'][i]}`) }))" />
            <NSelect v-if="draft.editor.applicability === 'some'" v-model:value="draft.editor.modes" multiple :disabled="drawerLocked" :options="modeOptions" :aria-label="t('settings.someModes')" />
          </div>
          <div class="edit-stack">
            <span>{{ t('config.mcp_transport') }}</span>
            <NSelect v-model:value="draft.editor.transport" :disabled="drawerLocked" :aria-label="t('config.mcp_transport')" :options="['stdio', 'streamable-http'].map(value => ({ label: value, value }))" />
            <p class="hint">{{ t('settings.transportDraft') }}</p>
          </div>
          <template v-if="draft.editor.transport === 'stdio'">
            <label class="edit-stack" data-setting="command">{{ t('config.mcp_command') }} <NInput v-model:value="draft.editor.command" :disabled="drawerLocked" :input-props="invalidProps('command')" /></label>
            <OrderedRows :value="draft.editor.args ?? []" :label="t('config.mcp_args')" :disabled="drawerLocked" @update:value="v => { if (draft) draft.editor.args = v }" />
            <ConfigField :field="envField" :value="draft.editor.env" :disabled="drawerLocked" @update:value="v => { if (draft) draft.editor.env = v }" />
          </template>
          <template v-else>
            <label class="edit-stack" data-setting="url">{{ t('config.mcp_url') }} <NInput v-model:value="draft.editor.url" :disabled="drawerLocked" :input-props="invalidProps('url')" /></label>
            <label class="edit-stack" data-setting="bearer_token_file">{{ t('config.mcp_token_file') }} <NInput v-model:value="draft.editor.bearer_token_file" :disabled="drawerLocked" :input-props="invalidProps('bearer_token_file')" /></label>
          </template>
          <ConfigField v-for="f in durations" :key="f.path" :field="f" :value="draft.editor[f.path as 'call_timeout' | 'init_timeout' | 'health_interval'] ?? ''" :disabled="drawerLocked" @update:value="v => updateDuration(f.path, v)" />
        </div>
        <template #footer>
          <div v-if="draft" class="edit-actions">
            <NButton v-if="draft.original" size="small" type="error" secondary :disabled="locked" @click="remove">{{ t('config.mcp_remove') }}</NButton>
            <NButton size="small" :disabled="busy === 'mcp' || retryPending || !dirty(draft)" @click="resetDraft">{{ t('settings.discard') }}</NButton>
            <NButton size="small" :disabled="locked || !dirty(draft)" @click="save(false)">{{ t('settings.saveOnly') }}</NButton>
            <NButton size="small" type="primary" :loading="busy === 'mcp'" :disabled="locked || !dirty(draft)" @click="save(true)">{{ t('settings.saveApply') }}</NButton>
          </div>
        </template>
      </NDrawerContent>
    </NDrawer>
  </div>
</template>

<style scoped>
.mode-filter { width: min(235px, 100%); }
.service-actions { border-top: 1px solid var(--rule); }
</style>
