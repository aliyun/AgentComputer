<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { NAlert, NButton, NModal, NProgress, NTag, useMessage } from 'naive-ui'
import type { ComputerPreparation } from '@/api/types'
import { useI18n } from 'vue-i18n'
import { computerTemplatePath, fieldLabel, operationFailed, parseMcpUnit, statusTone } from '@/config/schema'
import { useRoute } from 'vue-router'
import { active, answerPreparation, answerReview, busy, cancelComputerPreparation, cancelingPreparation, cancelOperation, canApplySaved, canRestart, canResumePreparation, computerPreparation, dialogPreparation, editable, isLivePreparation, needsRestart, operation, pending, pollComputerPreparation, pollError, preparationDialog, preparationIsCurrent, preparationIssue, problem, receipts, refreshSettings, restartSettings, resumeComputerPreparation, retryPending, retryWrite, review, settings, submit } from '@/stores/settings'
const { locale, t, te } = useI18n()
const message = useMessage()
const tt = (key: string, fallback: string) => te(key) ? t(key) : fallback
function unit(key: string) {
  const mcp = parseMcpUnit(key)
  return mcp ? `${t('nav.mcp')} · ${mcp.name} · ${tt(`settings.units.${mcp.part}`, mcp.part)}` : tt(`settings.units.${key}`, key)
}
const code = (status: string) => tt(`settings.status.${status}`, status || t('settings.status.pending'))
const problemText = computed(() => problem.value && tt(`settings.${problem.value.code}`, t(problem.value.status === 422 ? 'settings.fieldRejected' : 'settings.requestFailed')))
const reviewBlockers = computed(() => review.value?.plan.groups.flatMap(group => group.blocking_mcp ?? []) ?? [])
const reviewBlocked = computed(() => !!review.value && 'apply' in review.value.request && review.value.request.apply && reviewBlockers.value.length > 0)
const operationUnits = computed(() => operation.value?.units ?? [])
const failure = computed(() => operationFailed(operation.value))
const summaryStatus = computed(() => pending.value.length && !active.value && !failure.value ? needsRestart.value ? 'pending_restart' : 'pending' : operation.value?.status)
const route = useRoute()
const routeScopes: Record<string, string[]> = { settings: ['filesystem', 'system'], execution: ['computer', 'restricted', 'execution_specs', 'mode'], tools: ['tools'], mcp: ['mcp', 'mcp_reconnect'] }
const visibleScopes = computed(() => routeScopes[String(route.name)] ?? [])
const globalProblem = computed(() => problem.value && (!visibleScopes.value.includes(problem.value.scope) || retryPending.value))
const notified = new Set<string>()
watch(operation, (current, previous) => {
  if (!current || notified.has(current.operation_id)) return
  const receipt = Object.values(receipts).find(r => r?.operation.operation_id === current.operation_id)
  if (!receipt && (previous === undefined || previous.operation_id === current.operation_id && operationFailed(previous))) return
  if (operationFailed(current)) {
    const failed = current.units?.find(u => u.error || u.reason) ?? current.units?.find(u => u.status !== 'applied')
    const parts = [t('settings.applyFailed')]
    if (failed) parts.push(unit(failed.unit), unitErrorText(failed))
    message.error(parts.join(' — '), { duration: 10000, closable: true })
  } else if (receipt && (current.status === 'applied' || !receipt.apply)) {
    const key = receipt.scope === 'mcp_reconnect' ? 'reconnectComplete' : receipt.scope === 'restart' ? 'restarted' : receipt.apply ? 'resultApplied' : 'resultSaved'
    message.success(t(`settings.${key}`), { duration: 3500 })
  } else if (receipt && current.status === 'canceled') message.info(t('settings.resultCanceled'))
  else if (receipt && ['degraded', 'recovered_previous', 'superseded'].includes(current.status)) message.warning(t('settings.resultPartial'), { duration: 6000, closable: true })
  else return
  notified.add(current.operation_id)
})
// A structured rejection is explained in the console language, naming the
// rejected input; anything else falls back to the server's message.
function unitErrorText(u: { status: string; error?: string; reason?: string; details?: { rule?: string; path?: string; conflicts?: string } }) {
  const ruleKey = u.reason === 'invalid_defaults' && u.details?.rule ? `settings.mountRule.${u.details.rule}` : ''
  if (ruleKey && te(ruleKey)) return `${t('settings.unitReason.invalid_defaults')} · ${t(ruleKey, { path: u.details?.path ?? '', conflicts: u.details?.conflicts ?? '' })}`
  return u.error ?? code(u.status)
}
const otherPending = computed(() => pending.value.filter(key => !operationUnits.value.some(u => u.unit === key && u.status !== 'applied')).map(key => {
  const current = settings.value?.units.find(u => u.unit === key)
  return { key, status: current?.status === 'applied' ? 'pending' : current?.status ?? 'pending', error: current?.error }
}))
const rebuildConfirmed = ref(false)
const prepareReview = computed(() => review.value?.plan.prepare_computer === true && 'apply' in review.value.request && review.value.request.apply)
const stageHeading = computed(() => t(preparationDialog.value ? 'settings.computerPrepareTitle' : 'settings.review'))
const currentPreparation = computed(() => computerPreparation.value?.revision === settings.value?.revision ? computerPreparation.value : undefined)
const canConfirmPreparation = computed(() => dialogPreparation.value?.status === 'ready' && preparationIsCurrent.value && !cancelingPreparation.value && !preparationIssue.value && (!dialogPreparation.value.has_computer || rebuildConfirmed.value))
const templateName = (which: 'desired' | 'effective') => {
  const config = settings.value?.[which]?.docker_execution
  return settings.value?.computer_templates?.find(template => template.id === config?.template_id)?.name ?? config?.template_id ?? config?.image ?? '—'
}
function preparationStatus(prep?: ComputerPreparation) {
  if (prep?.status === 'pulling') {
    const layers = prep.progress?.layers ?? []
    const downloading = layers.some(layer => layer.status === 'downloading')
    const extracting = layers.some(layer => layer.status === 'extracting')
    if (downloading && extracting) return t('settings.preparation.downloadAndExtract')
    if (downloading) return t('settings.preparation.downloading')
    if (extracting) return t('settings.preparation.extracting')
  }
  return t(`settings.preparation.${prep?.status ?? 'checking'}`)
}
function preparationError(prep?: ComputerPreparation) {
  return prep?.error_code ? tt(`settings.preparationFailure.${prep.error_code}`, prep.error ?? '') : prep?.error
}
function preparationHint(prep?: ComputerPreparation) {
  return t(prep?.status === 'failed' && prep.has_computer ? 'settings.preparationFailedExisting' : 'settings.computerNotApplied')
}
function layerCount(prep?: ComputerPreparation) {
  const progress = prep?.progress
  if (!progress || (prep.status !== 'pulling' && prep.status !== 'verifying')) return ''
  return t('settings.preparationLayerCount', { done: progress.completed_layers, observed: progress.observed_layers })
}
const byteFormatter = computed(() => new Intl.NumberFormat(locale.value, { maximumFractionDigits: 1 }))
function formatBytes(bytes: number) {
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB']
  let index = 0
  while (bytes >= 1024 && index < units.length - 1) {
    bytes /= 1024
    index++
  }
  return `${byteFormatter.value.format(bytes)} ${units[index]}`
}
const measuredLayers = computed(() => {
  const prep = dialogPreparation.value
  if (prep?.status !== 'pulling') return []
  return (prep.progress?.layers ?? []).flatMap(({ id, status, current = 0, total }) => {
    if (status !== 'downloading' && status !== 'extracting') return []
    if (total === undefined || !Number.isFinite(current) || !Number.isFinite(total) || current < 0 || total <= 0 || current > total) return []
    return [{
      id, percentage: 100 * (current / total),
      label: t(`settings.preparationLayerProgress.${status}`, { id }),
      amount: t('settings.preparationLayerProgress.amount', { current: formatBytes(current), total: formatBytes(total) }),
    }]
  })
})
function closeReview() {
  if (preparationDialog.value) answerPreparation()
  else answerReview(false)
}
watch([() => preparationDialog.value, () => dialogPreparation.value?.has_computer], () => { rebuildConfirmed.value = false })
watch(() => !!preparationDialog.value, open => {
  if (open && typeof document !== 'undefined') document.getElementById('preparation-back')?.focus()
}, { flush: 'post' })
let previousTrigger: HTMLElement | undefined
watch([review, preparationDialog, busy], ([current, prep, pending]) => {
  if (current || prep) previousTrigger = (current ?? prep)?.trigger
  else if (!pending) {
    if (previousTrigger?.isConnected && document.activeElement === document.body) previousTrigger.focus({ preventScroll: true })
    previousTrigger = undefined
  }
}, { flush: 'post' })
const showRestart = ref(false)
const restartTarget = ref<{ revision: number; boot_id: string; running: string; saved: string; origin?: string; accessChanges: boolean }>()
const reconnectOutcome = computed(() => operation.value?.mcp_reconnect)
const resultCode = (status: string) => reconnectOutcome.value && status === 'applied' ? t('settings.reconnectComplete') : code(status)
const restartOutcome = computed(() => operation.value?.restart)
const restartFailure = computed(() => restartOutcome.value?.error_type && tt(`settings.restartError.${restartOutcome.value.error_type}`, t('settings.requestFailed')))
const oldAddr = computed(() => listener(settings.value?.effective?.http))
const savedAddr = computed(() => listener(settings.value?.desired.http))
const reviewChanges = computed(() => {
  const current = review.value
  if (!current) return []
  const changes = current.plan.changes
  if (!current.notes.includes('linked')) return [{ key: 'local', changes }]
  return [
    { key: 'local', changes: changes.filter(change => !change.path.startsWith('mcpServers.')) },
    { key: 'linked', changes: changes.filter(change => change.path.startsWith('mcpServers.')) },
  ]
})
function listener(http?: { addr?: string; port?: number }) {
  if (http?.port === undefined) return '—'
  const addr = http.addr || '*'
  return `${addr.includes(':') && !addr.startsWith('[') ? `[${addr}]` : addr}:${http.port}`
}
let timer: number | undefined
let disposed = false
async function poll() {
  await refreshSettings(true)
  if (disposed) return
  await pollComputerPreparation()
  if (!disposed) timer = window.setTimeout(poll, active.value || pending.value.length || preparationDialog.value ? 1500 : 2000)
}
onMounted(poll)
onUnmounted(() => { disposed = true; clearTimeout(timer); answerReview(false); answerPreparation() })
function openRestart() {
  const view = settings.value
  if (!view?.restart_available || !canRestart.value) return
  const origin = view.desired.auth?.admin_origin
  restartTarget.value = {
    revision: view.revision, boot_id: view.boot_id, running: oldAddr.value, saved: savedAddr.value, origin,
    accessChanges: oldAddr.value !== savedAddr.value || (origin ?? '') !== (view.effective?.auth?.admin_origin ?? ''),
  }
  showRestart.value = true
}
function confirmRestart() {
  const target = restartTarget.value
  showRestart.value = false
  if (target) void restartSettings({ revision: target.revision, boot_id: target.boot_id })
}
function comparison(value: unknown, path: string) {
  if (path === computerTemplatePath && typeof value === 'string') {
    return settings.value?.computer_templates?.find(template => template.id === value)?.name ?? value
  }
  if (typeof value === 'boolean') return t(value ? 'settings.on' : 'settings.off')
  if (value === undefined || value === null || value === '') return '—'
  const text = typeof value === 'object' ? JSON.stringify(value) : String(value)
  return text.length > 300 ? `${text.slice(0, 300)}…` : text
}
function changeLabel(path: string, key: string) {
  if (path.startsWith('mcpServers.')) return unit(key)
  const label = fieldLabel(path)
  return tt(label, label)
}
const warningLabels: Record<string, string> = {
  'New requests': 'drain', 'Computer replacement': 'computerRisk', 'Direct local': 'localRisk',
  'This change requires': 'coldHelp', 'Shared defaults': 'sharedHelp',
  'Request-level execution specifications use': 'impactWarning.v2',
  'No Computer was observed': 'impactWarning.onDemand',
  'A Computer is retained outside the default execution mode and': 'impactWarning.retainedRebuild',
  'A Computer is retained outside the default execution mode.': 'impactWarning.retainedPolicy',
  'Current Computer state could not be verified': 'impactWarning.unverified',
  'Switching the default execution mode does not remove': 'impactWarning.retainedMode',
  'The target HTTP port is assigned dynamically': 'impactWarning.fixedPort',
  'A target Computer port overlaps': 'impactWarning.targetComputerPort',
  'A target wildcard Computer port overlaps': 'impactWarning.wildcardPort',
  'The target HTTP listener overlaps': 'impactWarning.targetListener',
}
function warning(text: string) {
  if (prepareReview.value && text.startsWith('No Computer was observed')) return t('settings.preparationCreateNotice')
  const prefix = Object.keys(warningLabels).find(key => text.startsWith(key))
  return prefix ? t(`settings.${warningLabels[prefix]}`) : text
}
</script>

<template>
  <div id="settings-activity" class="settings-activity" tabindex="-1">
    <NAlert v-if="pollError" type="warning">{{ t(restartOutcome && active ? 'settings.restartUnknown' : 'settings.pollFailed') }} <NButton size="tiny" @click="refreshSettings(true)">{{ t('common.retry') }}</NButton></NAlert>
    <NAlert v-else-if="settings && !settings.storage_ready" type="warning">{{ t('settings.storageUnavailable') }}</NAlert>
    <NAlert v-if="globalProblem && problem" :type="retryPending || problem.code === 'mcpModeSaveOnly' ? 'warning' : 'error'">
      {{ problemText }}
      <template v-if="problem.code === 'mcp_mode_blocked' || problem.blockingMcp?.length">
        <ul v-if="problem.blockingMcp?.length" class="operation-units">
          <li v-for="(blocker, index) in problem.blockingMcp" :key="index">{{ blocker.server }} · {{ t(`settings.blockingMcpReason.${blocker.reason}`) }}</li>
        </ul>
        <p>{{ t('settings.mcpModeHelp') }}</p>
        <RouterLink :to="{ name: 'mcp' }">{{ t('settings.openMcp') }}</RouterLink>
      </template>
      <NButton v-if="retryPending" size="tiny" :loading="!!busy" :disabled="!!busy" @click="retryWrite">{{ t('settings.retrySame') }}</NButton>
    </NAlert>
    <NAlert v-if="restartOutcome?.result_boot_id && restartOutcome.result_boot_id !== restartOutcome.boot_id && operation?.status === 'applied'" type="success">{{ t('settings.restarted') }}</NAlert>
    <details v-if="operation || pending.length" class="panel status-details" :open="!!failure">
      <summary class="panel-head setting-summary">
        {{ t(pending.length ? 'settings.pendingSummary' : 'settings.lastOperation', { n: pending.length }) }}
        <NTag v-if="summaryStatus" :type="failure ? 'error' : statusTone(summaryStatus)" size="small">{{ resultCode(summaryStatus) }}</NTag>
      </summary>
      <div class="panel-body edit-stack">
        <div v-if="operation" class="hint mono">{{ t('settings.operation', { id: operation.operation_id, revision: operation.target_revision }) }}</div>
        <p v-if="operation?.details_archived" class="hint">{{ t('settings.operationArchived') }}</p>
        <p v-if="operation?.status === 'draining' && settings?.operation?.operation_id === operation.operation_id && settings.drain_remaining !== undefined" class="hint">{{ t('settings.drainRemaining', { n: settings.drain_remaining }) }}</p>
        <ul class="operation-units" v-if="operationUnits.length">
          <li v-for="u in operationUnits" :key="u.unit">{{ unit(u.unit) }} · {{ resultCode(u.status) }}<template v-if="(u.error || u.reason) && !restartFailure"> — {{ unitErrorText(u) }}</template></li>
        </ul>
        <ul class="operation-units" v-if="otherPending.length">
          <li v-for="u in otherPending" :key="u.key">{{ unit(u.key) }} · {{ code(u.status) }}<template v-if="u.error"> — {{ u.error }}</template></li>
        </ul>
        <p v-if="restartFailure">{{ restartFailure }}</p>
        <p v-if="reconnectOutcome && operation?.status === 'applied'" class="hint">{{ t('settings.reconnectResult') }}</p>
        <p v-if="failure" class="hint"><template v-if="!reconnectOutcome">{{ t('settings.failureHelp') }} </template><RouterLink :to="{ name: 'logs' }">{{ t('nav.logs') }}</RouterLink></p>
        <p v-if="needsRestart" class="hint">{{ t('settings.listenerChange', { running: oldAddr, saved: savedAddr }) }} · {{ t('settings.coldHelp') }}</p>
        <p v-if="canRestart && !settings?.restart_available" class="hint">{{ t('settings.restart_unmanaged') }}</p>
        <p v-if="restartOutcome && active" class="hint">{{ t('settings.restartingNow') }}</p>

        <p v-if="operation?.cancelable" class="hint">{{ t('settings.cancelHelp') }}</p>
      </div>
    </details>
    <section v-if="currentPreparation" class="panel" :aria-label="t('settings.computerPrepareTitle')">
      <div class="panel-body edit-stack">
        <div role="status" class="edit-stack">
          <strong>{{ t('settings.computerPrepareTitle') }} · {{ preparationStatus(currentPreparation) }}</strong>
          <p v-if="layerCount(currentPreparation)" class="hint">{{ layerCount(currentPreparation) }}</p>
          <p v-if="preparationError(currentPreparation)">{{ preparationError(currentPreparation) }}</p>
          <p class="hint">{{ preparationHint(currentPreparation) }}</p>
        </div>
        <p v-if="preparationIssue && !preparationDialog" class="hint" role="status">{{ t(`settings.preparation.${preparationIssue}`) }}</p>
        <div v-if="isLivePreparation(currentPreparation)" class="edit-actions">
          <NButton v-if="canResumePreparation" size="small" :disabled="!editable || !!busy || active || retryPending || cancelingPreparation" @click="resumeComputerPreparation">{{ t('settings.resumePreparation') }}</NButton>
          <NButton size="small" :loading="cancelingPreparation" :disabled="!editable || !!busy || active || retryPending" @click="cancelComputerPreparation">{{ t('settings.cancelPreparation') }}</NButton>
        </div>
      </div>
    </section>
    <div v-if="pending.length || active" class="edit-actions settings-global-actions">
      <span class="hint" role="status">{{ t(active || busy ? 'settings.globalWorking' : needsRestart ? 'settings.resultRestart' : 'settings.savedPending') }}</span>
      <NButton v-if="canApplySaved && !active" size="small" type="primary" :disabled="!editable || !!busy || retryPending" @click="submit('apply', { apply: true })">{{ t('settings.applySaved') }}</NButton>
      <NButton v-if="operation?.cancelable" size="small" :disabled="!!busy" @click="cancelOperation">{{ t('settings.cancelApply') }}</NButton>
      <NButton v-if="canRestart && settings?.restart_available" size="small" type="warning" :disabled="!!busy || active || retryPending || !editable" @click="openRestart">{{ t('settings.restart') }}</NButton>
    </div>
  </div>

  <NModal :show="!!review || !!preparationDialog" preset="card" :title="stageHeading" class="settings-modal" role="dialog" aria-modal="true" :aria-label="stageHeading" @update:show="v => { if (!v) closeReview() }">
    <div v-if="review" class="edit-stack">
      <p v-for="note in review.notes" :key="note">{{ t(`settings.${note}`) }}</p>
      <NAlert v-if="reviewBlockers.length" :type="reviewBlocked ? 'error' : 'warning'">
        <strong v-if="reviewBlocked">{{ t('settings.mcp_mode_blocked') }}</strong>
        <p>{{ t('settings.mcpModeHelp') }}</p>
        <RouterLink :to="{ name: 'mcp' }" @click="answerReview(false)">{{ t('settings.openMcp') }}</RouterLink>
      </NAlert>
      <p v-if="review.request.scope === 'mcp_reconnect'">{{ t('settings.reconnectReview', { name: review.request.server }) }}</p>
      <p v-if="review.request.scope === 'restore'">{{ t('settings.historyRestoreReview', { source: review.request.source_revision, base: review.request.base_revision }) }}</p>
      <p v-if="review.request.scope === 'mode'">{{ t('settings.targetMode', { mode: t(`settings.mode.${review.request.changes?.mode}`) }) }}</p>
      <template v-for="section in reviewChanges" :key="section.key">
        <div v-if="section.changes.length" class="edit-stack">
          <h3 v-if="section.key === 'linked'">{{ t('settings.linkedChanges') }}</h3>
          <ul class="operation-units">
            <li v-for="change in section.changes" :key="change.path" class="review-change">
              <strong>{{ changeLabel(change.path, change.unit) }}</strong> · {{ t(`settings.strategy.${change.unit === 'computer_creation' ? 'rebuild' : change.strategy}`) }}
              <span v-if="review.comparisons?.[change.path]" class="review-values"><span>{{ t('settings.beforeValue') }} <code>{{ comparison(review.comparisons[change.path].before, change.path) }}</code></span><span>{{ t('settings.afterValue') }} <code>{{ comparison(review.comparisons[change.path].after, change.path) }}</code></span></span>
              <span v-else class="hint">{{ t('settings.masked') }}</span>
            </li>
          </ul>
        </div>
      </template>
      <div v-for="group in review.plan.groups" :key="group.key" class="impact-group">
        <strong>{{ group.units.map(unit).join(' · ') }}</strong> · {{ t('settings.activeCount', { n: group.active }) }}
        <ul v-if="group.current_mode || group.computer_state || group.affected_mcp?.length || group.blocking_mcp?.length || group.required_dependencies?.length || group.warnings.length" class="operation-units">
          <li v-if="group.current_mode && group.target_mode">{{ t('settings.impact.environment', { current: t(`settings.mode.${group.current_mode}`), target: t(`settings.mode.${group.target_mode}`) }) }}</li>
          <li v-if="group.computer_state">{{ t('settings.impact.computer', { state: tt(`settings.computerState.${group.computer_state}`, group.computer_state) }) }}</li>
          <li v-if="group.affected_mcp?.length">{{ t('settings.impact.services', { items: group.affected_mcp.join(', ') }) }}</li>
          <li v-for="(blocker, index) in group.blocking_mcp" :key="`blocker-${index}`">{{ blocker.server }} · {{ t(`settings.blockingMcpReason.${blocker.reason}`) }}</li>
          <li v-if="group.required_dependencies?.length">{{ t('settings.impact.dependencies', { items: group.required_dependencies.map(dep => tt(`settings.dependency.${dep}`, dep)).join(', ') }) }}</li>
          <li v-for="item in group.warnings" :key="item">{{ warning(item) }}</li>
        </ul>
      </div>
      <p v-if="review.request.scope !== 'mcp_reconnect'">{{ t(prepareReview ? 'settings.computerPrepareHelp' : review.request.apply ? 'settings.applyHelp' : 'settings.saveOnlyHelp') }}</p>
    </div>
    <div v-else-if="preparationDialog" class="edit-stack">
      <div class="edit-stack" role="status" aria-live="polite">
        <strong>{{ preparationStatus(dialogPreparation) }}</strong>
        <p v-if="layerCount(dialogPreparation)" class="hint">{{ layerCount(dialogPreparation) }}</p>
        <p v-if="preparationError(dialogPreparation)">{{ preparationError(dialogPreparation) }}</p>
      </div>
      <ul v-if="measuredLayers.length" class="edit-stack preparation-layers">
        <li v-for="layer in measuredLayers" :key="layer.id">
          <div class="preparation-layer-label hint"><span>{{ layer.label }}</span><span class="mono">{{ layer.amount }}</span></div>
          <NProgress :percentage="layer.percentage" :show-indicator="false" :height="6" color="var(--accent)" rail-color="var(--surface-sunk)" :aria-label="layer.label" :aria-valuetext="layer.amount" />
        </li>
      </ul>
      <p>{{ preparationHint(dialogPreparation) }}</p>
      <p v-if="isLivePreparation(dialogPreparation) && dialogPreparation?.status !== 'ready'" class="hint">{{ t('settings.preparationContinues') }}</p>
      <NAlert v-if="!preparationIsCurrent" type="warning" role="status">{{ t('settings.preparation.changed') }}</NAlert>
      <NAlert v-else-if="preparationIssue" type="warning" role="status">{{ t(`settings.preparation.${preparationIssue}`) }}</NAlert>
      <dl class="setting-facts">
        <template v-if="dialogPreparation?.has_computer"><dt>{{ t('settings.oldComputer') }}</dt><dd>{{ templateName('effective') }}</dd></template>
        <dt>{{ t('settings.targetComputer') }}</dt><dd>{{ templateName('desired') }}</dd>
      </dl>
      <div v-if="dialogPreparation?.status === 'ready' && preparationDialog.changes.length">
        <strong>{{ t('settings.preparationChanges') }}</strong>
        <ul class="operation-units"><li v-for="change in preparationDialog.changes" :key="change.path">{{ changeLabel(change.path, change.unit) }}</li></ul>
      </div>
      <template v-if="dialogPreparation?.status === 'ready' && dialogPreparation.has_computer">
        <NAlert type="warning">{{ t('settings.rebuildWarning') }}</NAlert>
        <label class="rebuild-consent"><input v-model="rebuildConfirmed" type="checkbox" :disabled="!preparationIsCurrent || cancelingPreparation" /> {{ t('settings.rebuildConsent') }}</label>
      </template>
    </div>
    <template #footer>
      <div v-if="review" class="edit-actions">
        <NButton autofocus @click="answerReview(false)">{{ t('common.cancel') }}</NButton>
        <NButton type="primary" :disabled="reviewBlocked" @click="answerReview(true)">{{ t(prepareReview ? 'settings.computerPrepareAction' : review.request.scope === 'mcp_reconnect' ? 'mcp.reconnect' : review.request.scope === 'restore' ? 'settings.saveOnly' : review.request.apply ? 'settings.confirmApply' : 'settings.confirmSave') }}</NButton>
      </div>
      <div v-else-if="preparationDialog" class="edit-actions">
        <NButton id="preparation-back" autofocus @click="closeReview">{{ t('settings.preparationClose') }}</NButton>
        <NButton v-if="isLivePreparation(dialogPreparation)" :loading="cancelingPreparation" :disabled="!preparationIsCurrent" @click="cancelComputerPreparation">{{ t('settings.cancelPreparation') }}</NButton>
        <NButton v-if="dialogPreparation?.status === 'ready'" :type="dialogPreparation.has_computer ? 'error' : 'primary'" :disabled="!canConfirmPreparation" @click="answerPreparation(rebuildConfirmed)">{{ t(dialogPreparation.has_computer ? 'settings.deleteAndRebuild' : 'settings.createComputer') }}</NButton>
      </div>
    </template>
  </NModal>
  <NModal v-model:show="showRestart" preset="card" :title="t('settings.restart')" class="settings-modal" role="dialog" aria-modal="true" :aria-label="t('settings.restart')">
    <p>{{ t('settings.restartHelp') }}</p>
    <p>{{ t('settings.listenerChange', { running: restartTarget?.running, saved: restartTarget?.saved }) }}</p>
    <p v-if="restartTarget?.origin">{{ t('settings.targetOrigin', { origin: restartTarget.origin }) }}</p>
    <p v-if="restartTarget?.accessChanges">{{ t('settings.restartAccessHelp') }}</p>
    <template #footer><div class="edit-actions"><NButton autofocus @click="showRestart = false">{{ t('common.cancel') }}</NButton><NButton type="warning" @click="confirmRestart">{{ t('settings.restart') }}</NButton></div></template>
  </NModal>
</template>

<style scoped>
.rebuild-consent { display: flex; align-items: baseline; gap: var(--sp-2); }
.preparation-layers { list-style: none; padding: 0; margin: 0; }
.preparation-layer-label { display: flex; flex-wrap: wrap; justify-content: space-between; gap: var(--sp-1) var(--sp-3); margin-bottom: var(--sp-1); overflow-wrap: anywhere; }
</style>
