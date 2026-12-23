<script setup lang="ts">
import { computed, nextTick, ref, watch } from 'vue'
import { NAlert, NButton, NTag } from 'naive-ui'
import { useI18n } from 'vue-i18n'
import type { AppConfig, ContainerInfo, EngineInfo, SettingsOperation, SettingsScope } from '@/api/types'
import { canonical, computerTemplatePath, equal, sections } from '@/config/schema'
import { getPath } from '@/config/path'
import { durationSeconds, fieldError, memoryValue, resourceBytes, resourceUnlimited } from '@/config/values'
import { active, busy, dirtyCount, discard, editable, groupProblem, loadDefaults, pending, pollError, retryPending, retryScope, rollbackValues, settings, setValue, stale, submit, value } from '@/stores/settings'
import ConfigField from './ConfigField.vue'
import SettingsReceipt from './SettingsReceipt.vue'
const props = defineProps<{ scope: SettingsScope; inactive?: boolean; docker?: EngineInfo; containers?: ContainerInfo[] }>()
const computerAdvanced = ref(false)
const { t } = useI18n()
const root = ref<HTMLElement>()
const validation = ref(false)
const action = ref<string>()
const blockedReason = computed(() => !editable.value ? t('settings.editUnavailable') : retryPending.value ? t('settings.uncertain') : active.value ? t('settings.globalWorking') : busy.value && busy.value !== props.scope ? t('settings.otherWorking') : '')
const groups = computed(() => sections.filter(s => s.scope === props.scope).map(s => ({ ...s, fields: s.fields.flatMap(field => {
  const meta = settings.value?.fields.find(f => f.path === field.path && f.scope === props.scope)
  return meta ? [{ field, meta }] : []
}) })).filter(s => s.fields.length))
const templates = computed(() => settings.value?.computer_templates ?? [])
const draftTemplate = computed(() => templates.value.find(template => template.id === value('computer', computerTemplatePath)))
const context = computed(() => ({ ...settings.value?.desired.http, services: draftTemplate.value?.ports }))
const count = computed(() => dirtyCount(props.scope))
const units = computed(() => groups.value.flatMap(s => s.fields.filter(({ field, meta }) => !meta.readonly && !equal(saved(field.path), value(props.scope, field.path))).map(f => f.meta)))
const impacts = computed(() => ['H', 'R', 'C'].flatMap(strategy => { const n = units.value.filter(f => f.strategy === strategy).length; return n ? [t('settings.impactCount', { n, status: t(`settings.strategy.${strategy === 'R' && props.scope === 'computer' ? 'rebuild' : strategy}`) })] : [] }))
const rollback = computed(() => rollbackValues(props.scope))
const disabled = computed(() => !editable.value || busy.value === props.scope || retryScope.value === props.scope)
const blockWrite = computed(() => !editable.value || !!busy.value || active.value || retryPending.value)
const serverError = computed(() => groupProblem(props.scope))
function saved(path: string) { return canonical(path, getPath(settings.value?.desired, path)) }
function runtime(path: string) { return canonical(path, getPath(settings.value?.effective, path)) }
function focus(path: string) {
  const el = Array.from(root.value?.querySelectorAll<HTMLElement>('[data-setting]') ?? []).find(f => f.dataset.setting === path)
  const details = el?.closest('details')
  if (details) details.open = true
  if (props.scope === 'computer' && advancedFields.value.some(f => f.field.path === path)) computerAdvanced.value = true
  void nextTick(() => {
    const row = el?.querySelector<HTMLElement>('[aria-invalid="true"], .setting-row-card:has(.setting-error)') ?? el
    const input = 'input:not([disabled]), select:not([disabled]), button:not([disabled]), [tabindex="0"]'
    const target = (row?.matches(input) ? row : row?.querySelector<HTMLElement>(input)) ?? row
    target?.scrollIntoView({ block: 'center' })
    target?.focus({ preventScroll: true })
  })
}
watch([serverError, disabled], ([issue, locked]) => {
  if (!locked && issue?.field) focus(issue.field)
}, { flush: 'post' })
const errors = computed(() => Object.fromEntries(groups.value.flatMap(s => s.fields.flatMap(({ field, meta }) => {
  if (meta.readonly) return []
  const current = value(props.scope, field.path)
  if (equal(saved(field.path), current)) return []
  const code = fieldError(field, current, context.value)
  return code ? [[field.path, t(`settings.${code}`, { min: field.min ?? 0, max: field.max ?? Number.MAX_SAFE_INTEGER })]] : []
}))))
const advancedFields = computed(() => groups.value.filter(g => g.advanced).flatMap(g => g.fields))
const advancedDirty = computed(() => advancedFields.value.filter(({ field }) => !equal(saved(field.path), value(props.scope, field.path))).length)
const advancedPending = computed(() => advancedFields.value.some(({ field, meta }) => pending.value.includes(meta.unit) || (!!settings.value?.effective && !equal(saved(field.path), runtime(field.path)))))
const advancedError = computed(() => !!serverError.value || advancedFields.value.some(({ field }) => !!errors.value[field.path]) || (props.scope === 'computer' && settings.value?.units.some(u => groups.value.some(g => g.fields.some(f => f.meta.unit === u.unit)) && (!!u.error || ['failed', 'unavailable', 'interrupted', 'timed_out'].includes(u.status)))))
watch(advancedError, issue => { if (props.scope === 'computer' && issue) computerAdvanced.value = true }, { immediate: true, flush: 'post' })
function toggleAdvanced(event: Event) { computerAdvanced.value = (event.target as HTMLDetailsElement).open }
const computerExists = computed(() => pollError.value ? undefined : settings.value?.runtime?.computer_exists)
function positive(n: unknown): n is number { return typeof n === 'number' && Number.isFinite(n) && n > 0 }
function memorySummary(raw: unknown) {
  if (resourceUnlimited(raw)) return t('settings.unlimited')
  const memory = memoryValue(raw)
  if (memory.unit === '%' && positive(memory.amount) && memory.amount <= 100) {
    return `${String(raw)} · ${positive(props.docker?.memory_total_bytes) ? t('settings.estimatedMemory', { value: resourceBytes(props.docker.memory_total_bytes * memory.amount / 100) }) : t('settings.capacityMissing')}`
  }
  return String(raw || t('settings.unreported'))
}
const memoryWarning = computed(() => {
  if (props.scope !== 'computer' || !positive(props.docker?.memory_total_bytes)) return ''
  const memory = memoryValue(value('computer', 'docker_execution.memory'))
  if (memory.unit !== '%' || !positive(memory.amount) || memory.amount > 100) return ''
  const bytes = Math.floor(props.docker.memory_total_bytes * memory.amount / 100)
  return bytes < 6 * 1024 ** 2 ? t('settings.memoryBelowMinimum') : bytes < 1024 ** 3 ? t('settings.smallMemoryWarning', { value: resourceBytes(bytes) }) : ''
})
function idleSummary(raw: unknown) {
  const seconds = typeof raw === 'string' ? durationSeconds(raw) : NaN
  return seconds === 0 ? t('settings.never') : seconds > 0 && Number.isFinite(seconds) ? t('settings.minutes', { n: Number((seconds / 60).toFixed(2)) }) : t('settings.unreported')
}
function configSummary(config: AppConfig['docker_execution']) {
  return { cpu: config ? resourceUnlimited(config.cpus ?? '') ? t('settings.unlimited') : `${config.cpus} ${t('settings.cores')}` : t('settings.unreported'),
    memory: config ? memorySummary(config.memory ?? '') : t('settings.unreported'), idle: idleSummary(config?.idle_timeout), network: config?.network || t('settings.unreported') }
}
const computerSummaries = computed(() => {
  const view = settings.value
  if (!view) return []
  const rows: Array<{ key: string; label: string; cpu: string; memory: string; idle: string; network: string }> = []
  const effective = view.effective?.docker_execution
  if (computerExists.value === true) {
    const computers = !pollError.value && view.effective?.mode === 'docker' ? props.containers : undefined
    for (const c of computers?.length ? computers : [undefined]) {
      const resources = c?.resources
      const cpu = positive(resources?.cpu_limit_cores) ? `${resources.cpu_limit_cores} ${t('settings.cores')}` : resources?.cpu_limit_cores === null && typeof resources.cpu_percent === 'number' && Number.isFinite(resources.cpu_percent) ? t('settings.unlimited') : t('settings.unreported')
      const memory = positive(resources?.memory_limit_bytes) ? resourceBytes(resources.memory_limit_bytes) : resources?.memory_limit_bytes === null && typeof resources.memory_used_bytes === 'number' && Number.isFinite(resources.memory_used_bytes) ? t('settings.unlimited') : t('settings.unreported')
      rows.push({ ...configSummary(effective), key: c?.id ?? 'current', label: `${t('settings.effectiveNow')}${c ? ` · ${c.id.slice(0, 12)}` : ''}`, cpu, memory })
    }
  }
  if (computerExists.value !== true || !view.effective || Object.keys(rollback.value).length || advancedPending.value) {
    rows.push({ ...configSummary(view.desired.docker_execution), key: 'saved', label: t(computerExists.value === false ? 'settings.nextCreation' : computerExists.value === true ? 'settings.pendingTarget' : 'settings.savedTargetUnknown') })
  }
  if (count.value) {
    const draft = Object.fromEntries(['cpus', 'memory', 'idle_timeout', 'network'].map(key => [key, value('computer', `docker_execution.${key}`)]))
    rows.push({ ...configSummary(draft), key: 'draft', label: t('settings.unsaved') })
  }
  return rows
})
function visibleError(path: string) {
  const issue = serverError.value
  if (issue?.field === path) {
    // A structured rejection names the exact input; anything else keeps the generic text.
    const ruleKey = issue.details?.rule ? `settings.mountRule.${issue.details.rule}` : ''
    const explained = ruleKey ? t(ruleKey, { path: issue.details?.path ?? '', conflicts: issue.details?.conflicts ?? '' }) : ''
    return explained && explained !== ruleKey ? explained : t('settings.fieldRejected')
  }
  return validation.value ? errors.value[path] : undefined
}
async function save(apply = !props.inactive, done?: (op: SettingsOperation) => void) {
  validation.value = true
  const first = Object.keys(errors.value)[0]
  if (first) { focus(first); return false }
  action.value = apply ? 'apply' : 'save'
  try {
    return await submit(props.scope, { apply, done: op => { discard(props.scope); validation.value = false; done?.(op) } })
  } finally { action.value = undefined }
}
function abort() { discard(props.scope); validation.value = false }
async function fillDefaults() {
  action.value = 'defaults'
  try { await loadDefaults(props.scope) } finally { action.value = undefined }
}
async function undoPending() {
  action.value = 'undo'
  try {
    return await submit(props.scope, { changes: rollback.value, apply: false, notes: ['rollback'] })
  } finally { action.value = undefined }
}
defineExpose({ save })
</script>

<template>
  <section v-if="groups.length" :id="`settings-${scope}`" ref="root" class="settings-stack settings-section" :aria-label="t(`settings.scope.${scope}`)">
    <header class="settings-group-head"><div><h2>{{ t(`settings.scope.${scope}`) }}</h2><p class="hint">{{ t('settings.groupHelp') }}</p></div><NTag v-if="count" size="small" type="warning">{{ t('settings.dirtyCount', { n: count }) }}</NTag></header>
    <nav v-if="scope !== 'computer' && groups.length > 1" class="settings-section-nav" :aria-label="t('settings.sectionNavigation')"><a v-for="(section, i) in groups" :key="section.title" :href="`#settings-${scope}-${i}`">{{ t(section.title) }}</a></nav>
    <NAlert v-if="stale(scope) && count" type="warning" role="status">{{ t('settings.rebase') }}</NAlert>
    <NAlert v-if="serverError?.status === 422 && !serverError.field" type="error">{{ t('settings.fieldRejected') }}</NAlert>
    <component :is="section.advanced ? 'details' : 'section'" v-for="(section, i) in groups" :id="`settings-${scope}-${i}`" :key="section.title" class="panel"
      :open="scope === 'computer' && section.advanced ? computerAdvanced : undefined" @toggle="scope === 'computer' && section.advanced && toggleAdvanced($event)">
      <summary v-if="section.advanced" class="panel-head setting-summary">{{ t(section.title) }}
        <template v-if="scope === 'computer'">
          <NTag v-if="advancedDirty" size="small" type="warning">{{ t('settings.dirtyCount', { n: advancedDirty }) }}</NTag>
          <NTag v-if="advancedPending" size="small" type="warning">{{ t('settings.pendingTarget') }}</NTag>
          <NTag v-if="advancedError" size="small" type="error">{{ t('common.error') }}</NTag>
        </template>
      </summary>
      <div v-else class="panel-head"><h2>{{ t(section.title) }}</h2></div>
      <template v-for="{ field, meta } in section.fields" :key="field.path">
        <h3 v-if="scope === 'computer' && field.heading" class="computer-subheading">{{ t(field.heading) }}</h3>
        <ConfigField v-if="!field.hidden" :field="field" :meta="meta" :value="value(scope, field.path)"
          :disabled="disabled" :dirty="!equal(saved(field.path), value(scope, field.path))" :context="context" :templates="scope === 'computer' ? templates : undefined" :error="visibleError(field.path)" :saved-value="saved(field.path)" :running-value="runtime(field.path)"
          :different="!!settings?.effective && !equal(saved(field.path), runtime(field.path))" :rebasing="stale(scope) && !equal(saved(field.path), value(scope, field.path))" @update:value="v => setValue(scope, field.path, v)" />
        <p v-else-if="visibleError(field.path)" class="panel-body setting-error" role="alert" tabindex="-1" :data-setting="field.path">{{ t(field.labelKey) }} · {{ visibleError(field.path) }}</p>
      </template>
      <template v-if="scope === 'computer' && section.advanced">
        <div class="panel-body edit-stack computer-config-summary" aria-live="polite">
          <h3>{{ t('settings.resources') }}</h3>
          <p v-if="computerExists === undefined" class="hint">{{ t('settings.computerStateUnknown') }}</p>
          <div v-for="summary in computerSummaries" :key="summary.key" class="edit-stack">
            <strong>{{ summary.label }}</strong>
            <dl class="setting-facts">
              <dt>{{ t('config.cpu') }}</dt><dd>{{ summary.cpu }}</dd>
              <dt>{{ t('config.memory') }}</dt><dd>{{ summary.memory }}</dd>
              <dt>{{ t('config.idle_timeout') }}</dt><dd>{{ summary.idle }}</dd>
              <dt>{{ t('config.network') }}</dt><dd>{{ summary.network }}</dd>
            </dl>
          </div>
          <NAlert v-if="memoryWarning" type="warning" role="status">{{ memoryWarning }}</NAlert>
          <p class="hint">{{ t('settings.computerSummaryHelp') }}</p>
          <p class="hint">{{ t('settings.engineCapacity') }} · CPU: {{ positive(docker?.cpu_count) ? `${docker.cpu_count} ${t('settings.cores')}` : t('settings.unreported') }} · {{ t('config.memory') }}: {{ positive(docker?.memory_total_bytes) ? resourceBytes(docker.memory_total_bytes) : t('settings.unreported') }}</p>
        </div>
      </template>
      <slot v-if="section.advanced" name="advanced" />
    </component>
    <SettingsReceipt :scope="scope" :action="action" />
    <div class="settings-bar">
      <div aria-live="polite">
        <strong>{{ t(`settings.scope.${scope}`) }} · {{ t(count ? 'settings.dirtyCount' : 'settings.noDraft', { n: count }) }}</strong>
        <div class="hint" v-if="impacts.length">{{ impacts.join(' · ') }}</div>
        <div class="hint" v-if="inactive">{{ t('settings.nextUse') }}</div>
      </div>
      <div class="edit-actions">
        <NButton size="small" :disabled="!count || !!busy || retryScope === scope" @click="abort">{{ t('settings.discard') }}</NButton>
        <NButton size="small" :loading="busy === scope && action === 'defaults'" :disabled="blockWrite" @click="fillDefaults">{{ t('settings.defaults') }}</NButton>
        <NButton v-if="Object.keys(rollback).length" size="small" :loading="busy === scope && action === 'undo'" :disabled="blockWrite" @click="undoPending">{{ t('settings.undoPending') }}</NButton>
        <NButton v-if="!inactive" size="small" :loading="busy === scope && action === 'save'" :disabled="!count || blockWrite" @click="save(false)">{{ t('settings.saveOnly') }}</NButton>
        <NButton v-if="scope === 'computer' && !inactive && !count && groups.some(g => g.fields.some(f => pending.includes(f.meta.unit)))" size="small" type="primary" :disabled="blockWrite" @click="submit('apply', { apply: true, applyScope: 'computer' })">{{ t('settings.computerPreviewApply') }}</NButton>
        <NButton v-else size="small" type="primary" :loading="busy === scope && action === (inactive ? 'save' : 'apply')" :disabled="!count || blockWrite" @click="save()">{{ t(inactive ? 'settings.saveConfig' : scope === 'computer' ? 'settings.computerPreviewApply' : 'settings.saveApply') }}</NButton>
      </div>
      <p v-if="blockedReason" class="hint settings-blocked" role="status">{{ blockedReason }}</p>
    </div>
  </section>
</template>
