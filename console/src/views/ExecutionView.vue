<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { NAlert, NButton, NModal, NSelect, NTag } from 'naive-ui'
import { api } from '@/api/client'
import type { ContainerInfo, ExecutionFeatures, Mode, Overview, SettingsOperation } from '@/api/types'
import ComputerContainers from '@/components/ComputerContainers.vue'
import SettingsGroup from '@/components/SettingsGroup.vue'
import SettingsReceipt from '@/components/SettingsReceipt.vue'
import { modes, operationFailed } from '@/config/schema'
import { active, busy, computerMcpAssociations, dirtyCount, editable, groupProblem, modeSupport, operation, pending, pollError, problem, receipts, retryPending, retryScope, rollbackValues, settings, submit } from '@/stores/settings'
const { t, te, locale } = useI18n()
const route = useRoute(), router = useRouter()
const actual = computed(() => settings.value?.effective?.mode as Mode | undefined)
const desired = computed(() => settings.value?.desired.mode as Mode | undefined)
const browsed = ref<Mode>()
function modeParam(v: unknown): Mode | undefined { return modes.find(m => m === v) }
const tab = computed(() => browsed.value ?? actual.value ?? 'docker')
watch(() => route.query.tab, v => { browsed.value = modeParam(v) }, { immediate: true })
const supportStatus = (mode: Mode) => {
  const support = modeSupport(mode)
  return t(support.supported ? 'settings.modeSupported' : `settings.reason.${support.reason}`)
}
const labels = computed(() => modes.map(value => ({
  value, disabled: !modeSupport(value).supported,
  label: `${t(`settings.mode.${value}`)}${modeSupport(value).supported ? '' : ` · ${supportStatus(value)}`}`,
})))
const switchAvailable = computed(() => modes.some(mode => mode !== actual.value && modeSupport(mode).supported))
const scope = (mode: Mode) => mode === 'docker' ? 'computer' : mode === 'local-restricted' ? 'restricted' : undefined
const computer = ref<InstanceType<typeof SettingsGroup>>()
const restricted = ref<InstanceType<typeof SettingsGroup>>()
const overview = ref<Pick<Overview, 'docker'>>()
const features = ref<ExecutionFeatures>()
const runtime = computed(() => pollError.value ? undefined : settings.value?.runtime)
const restrictedStatus = computed(() => modeSupport('local-restricted').supported
  ? readiness(runtime.value?.restricted_available, runtime.value?.restricted_unavailable_reason)
  : supportStatus('local-restricted'))
const featureLabels = computed(() => features.value?.mode === actual.value ? ['shell', 'code', 'files'].filter(key => features.value?.features?.[key]?.enabled) : [])
const sharedPolicy = computed(() => {
  const policy = settings.value?.effective?.restricted_execution
  if (!policy) return undefined
  return {
    network: policy.network || 'unshare',
    readOnly: policy.readonly_paths?.length ?? 0,
    readWrite: policy.writable_paths?.length ?? 0,
    hidden: policy.hidden_paths?.length ?? 0,
  }
})
const inventory = computed(() => actual.value && !pollError.value ? settings.value?.language_inventory : undefined)
const languageList = computed(() => ['verified', 'stale'].includes(inventory.value?.status ?? '')
  ? inventory.value?.languages?.map(name => ({ python: 'Python', javascript: 'JavaScript', golang: 'Go' })[name.toLowerCase()] ?? name).join(' · ') || t('settings.languageStatus.empty') : '')
const languageStatus = computed(() => pollError.value ? t('settings.unreported') : t(`settings.languageStatus.${inventory.value?.status ?? 'pending'}`))
function computerName(which: 'effective' | 'desired') {
  const target = settings.value?.[which]?.docker_execution
  const template = settings.value?.computer_templates?.find(item => item.id === target?.template_id)
  return template?.name ?? target?.template_id ?? target?.image ?? t('settings.unreported')
}
const computerStatus = computed(() => {
  if (actual.value !== 'docker') return t('settings.computerOutsideDocker')
  if (runtime.value?.computer_exists === false) return t('settings.computerNotCreated')
  const status = runtime.value?.computer_exists === true ? containers.value?.[0]?.status : undefined
  return status && te(`overview.container_states.${status}`) ? t(`overview.container_states.${status}`) : t('settings.unreported')
})
const pendingComputer = computed(() => Object.keys(rollbackValues('computer')).length > 0 ||
  pending.value.some(unit => unit === 'computer_creation' || unit === 'computer_idle'))
const specsOpen = ref(false)
const specsEnabled = computed(() => pollError.value ? undefined : runtime.value?.execution_specs_enabled ?? settings.value?.effective?.execution_specs?.local_restricted?.enabled)
const specsDirty = computed(() => dirtyCount('execution_specs'))
const specsUnits = computed(() => new Set(['execution_specs', ...(settings.value?.fields.filter(f => f.scope === 'execution_specs').map(f => f.unit) ?? [])]))
const specsPending = computed(() => pending.value.some(unit => specsUnits.value.has(unit)))
const specsError = computed(() => !!groupProblem('execution_specs') || problem.value?.scope === 'execution_specs'
  || !!settings.value?.units.some(u => specsUnits.value.has(u.unit) && (!!u.error || ['failed', 'unavailable', 'interrupted', 'timed_out'].includes(u.status)))
  || !!receipts.execution_specs && operationFailed(receipts.execution_specs.operation))
const specsUnavailable = computed(() => specsEnabled.value === true && runtime.value?.execution_specs_available === false)
const specsUncertain = computed(() => retryScope.value === 'execution_specs')
const specsDocs = computed(() => `/docs/${locale.value === 'zh' ? 'zh/' : ''}guide/sdk/python/exec.html#request-level-environments`)
const specsExample = `from agentcomputer import AgentComputer, LocalRestrictedSpec, ManagedExecutionError
from agentcomputer.local_restricted import FilesystemPolicy, NetworkPolicy

with AgentComputer.from_env() as computer:
    backend = computer.execution_capabilities().spec_types.get("local-restricted")
    if backend is None or not backend.available:
        raise SystemExit("local-restricted is unavailable")

    spec = LocalRestrictedSpec(
        filesystem=FilesystemPolicy(read_write=[]),
        network=NetworkPolicy(mode="unshare"),
    )
    try:
        result = computer.code.run("print(6 * 7)", spec=spec, check=True)
        print(result.stdout, result.cleanup_complete)
    except ManagedExecutionError as err:
        print(err.result.status, err.result.error_code, err.result.cleanup_complete)
        raise`
function toggleSpecs(event: Event) { specsOpen.value = (event.target as HTMLDetailsElement).open }
const occupancy = computed(() => runtime.value?.execution_specs_occupied ?? t('settings.unreported'))
const modeAffected = computed(() => Object.entries(settings.value?.effective?.mcpServers ?? {}).flatMap(([name, def]) => {
  const enabled = def.enabled !== false
  const before = enabled && (def.modes === undefined || (actual.value && def.modes.includes(actual.value)))
  const after = enabled && (def.modes === undefined || def.modes.includes(target.value))
  return before === after ? [] : [{ name, after }]
}))
const containers = ref<ContainerInfo[]>()
const showSwitch = ref(false)
const switching = ref(false)
const modeNotice = ref('')
const target = ref<Mode>('docker')
const targetDraft = computed(() => { const s = scope(target.value); return s ? dirtyCount(s) : 0 })
const targetPending = computed(() => {
  const s = scope(target.value)
  return !!s && Object.keys(rollbackValues(s)).length > 0
})
const disabled = computed(() => !editable.value || !!busy.value || active.value || retryPending.value || switching.value)
const targetSupported = computed(() => modeSupport(target.value).supported)
const switchDisabled = computed(() => disabled.value || target.value === actual.value || !targetSupported.value)
const pendingMode = computed(() => rollbackValues('mode'))
const computerInactive = computed(() => actual.value !== 'docker')
const restrictedInactive = computed(() => !!actual.value && actual.value !== 'local-restricted' && settings.value?.effective?.execution_specs?.local_restricted?.enabled === false && !settings.value.desired.execution_specs?.local_restricted?.enabled)
function choose(mode: Mode) {
  browsed.value = mode
  if (route.query.tab !== mode) void router.replace({ name: 'execution', query: { tab: mode } })
}
function tabKeys(event: KeyboardEvent, mode: Mode) {
  const at = modes.indexOf(mode)
  const i = event.key === 'Home' ? 0 : event.key === 'End' ? modes.length - 1 : event.key === 'ArrowRight' ? (at + 1) % modes.length : event.key === 'ArrowLeft' ? (at + modes.length - 1) % modes.length : -1
  if (i < 0) return
  event.preventDefault()
  choose(modes[i])
  document.getElementById(`execution-tab-${modes[i]}`)?.focus()
}
function shared() {
  choose('local-restricted')
  void nextTick(() => document.getElementById('execution-tab-local-restricted')?.focus())
}
let live = true
let timer: number | undefined
let stopWait: (() => void) | undefined
async function load() {
  try {
    const data = await api.overview()
    if (!live) return
    overview.value = { docker: data.docker }
    const exposed = await api.executionFeatures(data.token)
    if (live) features.value = exposed
  } catch { if (live) { overview.value = undefined; features.value = undefined } }
  if (live) timer = window.setTimeout(load, 6500)
}
onMounted(load)
onUnmounted(() => { live = false; clearTimeout(timer); stopWait?.() })
function reason(key?: string | null) {
  if (!key) return t('settings.unreported')
  return te(`settings.reason.${key}`) ? t(`settings.reason.${key}`) : t('settings.unavailable')
}
function availability(v?: boolean) { return t(v === undefined ? 'settings.unreported' : v ? 'settings.available' : 'settings.unavailable') }
function discovery(v?: boolean) { return t(v === undefined ? 'settings.unreported' : v ? 'settings.executableFound' : 'settings.executableNotFound') }
function readiness(v?: boolean, code?: string) {
  if (!code) return availability(v)
  return v === undefined ? reason(code) : `${availability(v)} · ${reason(code)}`
}
function openSwitch() {
  if (disabled.value || !actual.value || !switchAvailable.value) return
  target.value = actual.value
  modeNotice.value = ''
  showSwitch.value = true
}
function checkSupport(mode: Mode) {
  const support = modeSupport(mode)
  if (support.supported) return true
  if (live) modeNotice.value = `reason.${support.reason}`
  return false
}
function waitForApply(id: string): Promise<boolean> {
  if (operation.value?.operation_id !== id) return Promise.resolve(false)
  if (!active.value) return Promise.resolve(operation.value.status === 'applied')
  return new Promise(resolve => {
    const finish = (result: boolean) => { stop(); clearTimeout(timeout); stopWait = undefined; resolve(result) }
    const timeout = window.setTimeout(() => finish(false), 60_000)
    const stop = watch([operation, active], ([op, running]) => {
      if (op?.operation_id !== id) finish(false)
      else if (!running) finish(op.status === 'applied')
    })
    stopWait = () => finish(false)
  })
}
async function switchMode(saveDraft: boolean) {
  const baseline = settings.value, mode = target.value
  if (!baseline || disabled.value || actual.value === mode || !checkSupport(mode)) return
  showSwitch.value = false
  modeNotice.value = ''
  // Docker mode applies saved Computer settings in the mode plan.
  const applyScope = mode === 'local-restricted' ? 'restricted' : undefined
  let revision = baseline.revision
  const current = () => live && settings.value?.boot_id === baseline.boot_id && settings.value.revision === revision
  const guard = () => current() && checkSupport(mode)
  switching.value = true
  try {
    if (saveDraft) {
      choose(mode)
      await nextTick()
      const group = mode === 'docker' ? computer.value : restricted.value
      let saved: SettingsOperation | undefined
      if (!guard() || !await group?.save(false, op => { saved = op }) || !saved) return
      revision = saved.target_revision
    }
    if (!current()) { if (live) modeNotice.value = 'switchNotDone'; return }
    if (!checkSupport(mode)) return
    if (applyScope && Object.keys(rollbackValues(applyScope)).length) {
      let attempt: SettingsOperation | undefined
      if (!await submit('apply', { apply: true, applyScope, base: revision, guard, notes: ['applyTargetMode'], done: op => { attempt = op } }) || !live || !attempt) return
      const applied = await waitForApply(attempt.operation_id)
      if (!current() || !applied || Object.keys(rollbackValues(applyScope)).length) {
        if (live) modeNotice.value = operation.value?.operation_id === attempt.operation_id && operation.value.units?.some(u => u.status === 'pending_restart') ? 'switchNeedsRestart' : 'switchNotDone'
        return
      }
    }
    if (!guard() || actual.value === mode) return
    const notes = mode === 'local' ? ['localRisk', 'usingSaved']
      : mode === 'docker' && pendingComputer.value ? ['usingSaved', 'applyComputerWithMode'] : ['usingSaved']
    const switchGuard = () => live && checkSupport(mode)
    if (desired.value === mode) await submit('apply', { apply: true, applyScope: 'mode', base: revision, notes, guard: switchGuard })
    else await submit('mode', { changes: { mode }, apply: true, base: revision, notes, guard: switchGuard })
  } finally { if (live) switching.value = false }
}
</script>

<template>
  <div class="reveal settings-stack">
    <header class="page-head"><h1>{{ t('nav.execution') }}</h1><p>{{ t('settings.executionIntro') }}</p></header>
    <section class="panel execution-summary">
      <div class="panel-body edit-stack">
        <div class="edit-actions"><strong>{{ t('settings.runningMode', { mode: actual ? t(`settings.mode.${actual}`) : '—' }) }}</strong>
          <NButton size="small" type="primary" :disabled="disabled || !actual || !switchAvailable" @click="openSwitch">{{ t('settings.switchMode') }}</NButton>
          <NButton v-if="Object.keys(pendingMode).length" size="small" :disabled="disabled" @click="submit('mode', { changes: pendingMode, apply: false, notes: ['rollback'] })">{{ t('settings.undoMode') }}</NButton>
        </div>
        <p class="hint">{{ t('settings.capabilitySummary', { features: featureLabels.length ? featureLabels.map(name => t(`settings.feature.${name}`)).join(' · ') : t(features?.mode === actual ? 'settings.noCapabilities' : 'settings.unreported') }) }}</p>
        <p v-if="actual" class="hint" role="status"><strong>{{ t('settings.availableLanguages') }}:</strong> {{ languageList ? `${languageList} · ${languageStatus}` : languageStatus }}</p>
        <p v-if="desired && desired !== actual" class="hint">{{ t('settings.targetMode', { mode: t(`settings.mode.${desired}`) }) }}</p>
        <div class="hint" role="status">
          <strong>{{ t('settings.modeSupport') }}</strong>
          <ul class="mode-support"><li v-for="mode in modes" :key="mode">{{ t(`settings.mode.${mode}`) }} · {{ supportStatus(mode) }}</li></ul>
        </div>
        <p v-if="pending.length"><a href="#settings-activity">{{ t('settings.pendingSummary', { n: pending.length }) }}</a></p>
        <p v-if="switching" class="hint" role="status">{{ t('settings.switchWorking') }}</p>
        <NAlert v-if="modeNotice" type="warning">{{ t(`settings.${modeNotice}`) }}</NAlert>
      </div>
    </section>
    <SettingsReceipt scope="mode" />
    <div role="tablist" :aria-label="t('settings.modeTabs')" class="mode-tabs">
      <button v-for="mode in modes" :id="`execution-tab-${mode}`" :key="mode" class="mode-tab" type="button" role="tab" :tabindex="tab === mode ? 0 : -1" :aria-selected="tab === mode" :aria-controls="`execution-panel-${mode}`" @click="choose(mode)" @keydown="tabKeys($event, mode)">
        {{ t(`settings.mode.${mode}`) }}
        <NTag v-if="actual === mode" size="small" type="success">{{ t('settings.current') }}</NTag>
        <NTag v-if="scope(mode) && dirtyCount(scope(mode)!)" size="small" type="warning">{{ t('settings.unsaved') }}</NTag>
      </button>
    </div>
    <section id="execution-panel-docker" v-show="tab === 'docker'" role="tabpanel" aria-labelledby="execution-tab-docker" class="settings-stack" tabindex="0">
      <div v-if="settings?.computer_templates" class="panel panel-body edit-stack">
        <dl class="setting-facts">
          <dt>{{ t(actual === 'docker' && runtime?.computer_exists ? 'settings.runningComputer' : 'settings.computerEffective') }}</dt>
          <dd>{{ computerName('effective') }} · {{ computerStatus }}</dd>
          <template v-if="pendingComputer"><dt>{{ t('settings.pendingTarget') }}</dt><dd>{{ computerName('desired') }} · {{ t('settings.computerPending') }}</dd></template>
        </dl>
      </div>
      <ComputerContainers v-if="actual === 'docker'" :loaded="!!containers" :unavailable="runtime ? runtime.computer_available !== true : !!overview && !overview.docker" @loaded="containers = $event" />
      <p v-else-if="computerInactive" class="hint">{{ t('settings.onDemand') }}</p>
      <p class="hint">{{ t('settings.availability') }}: {{ readiness(runtime?.computer_available, runtime?.computer_unavailable_reason) }}</p>
      <p v-if="computerMcpAssociations.size" class="hint">{{ t('settings.boundMcp') }} <RouterLink v-for="name in computerMcpAssociations" :key="name" :to="{ name: 'mcp', query: { server: name } }" class="bound-server">{{ name }}</RouterLink></p>
      <SettingsGroup ref="computer" scope="computer" :inactive="computerInactive" :docker="overview?.docker" :containers="containers">
        <template #advanced>
          <div v-if="overview?.docker" class="panel-body">
            <dl class="setting-facts">
              <dt>{{ t('overview.engine_version') }}</dt><dd>{{ overview.docker.version }}</dd>
              <dt>{{ t('overview.engine_api') }}</dt><dd>{{ overview.docker.api_version }}</dd>
              <dt>{{ t('overview.engine_platform') }}</dt><dd>{{ overview.docker.os }}/{{ overview.docker.arch }}</dd>
              <dt>{{ t('overview.engine_images') }}</dt><dd>{{ overview.docker.images }}</dd>
              <dt>{{ t('overview.col_id') }}</dt><dd class="mono">{{ containers?.map(c => c.id).join(', ') || '—' }}</dd>
            </dl>
          </div>
        </template>
      </SettingsGroup>
    </section>
    <section id="execution-panel-local-restricted" v-show="tab === 'local-restricted'" role="tabpanel" aria-labelledby="execution-tab-local-restricted" class="settings-stack" tabindex="0">
      <div class="panel panel-body edit-stack">
        <p>{{ t('settings.sharedHelp') }}</p>
        <p>{{ t('settings.probe', { program: 'confine', status: discovery(runtime?.confine_available) }) }} · {{ t('settings.probe', { program: 'bwrap', status: discovery(runtime?.bwrap_available) }) }}</p>
        <p>{{ t('settings.availability') }}: {{ restrictedStatus }}</p>
      </div>
      <SettingsGroup ref="restricted" scope="restricted" :inactive="restrictedInactive" />
    </section>
    <section id="execution-panel-local" v-show="tab === 'local'" role="tabpanel" aria-labelledby="execution-tab-local" class="panel" tabindex="0">
      <div class="panel-head"><h2>{{ t('settings.mode.local') }}</h2></div>
      <div class="panel-body edit-stack">
        <NAlert type="warning">{{ t('settings.localRisk') }}</NAlert>
        <dl class="setting-facts">
          <dt>{{ t('settings.hostIdentity') }}</dt><dd>{{ runtime?.host_identity || t('settings.unreported') }}</dd>
        </dl>
      </div>
    </section>
    <section class="settings-stack" :aria-label="t('settings.specsAdvanced')">
      <details class="panel specs-disclosure" :open="specsOpen" @toggle="toggleSpecs">
        <summary class="panel-head setting-summary specs-summary">
          <strong>{{ t('settings.specsAdvanced') }}</strong>
          <span class="hint specs-summary-help">{{ t('settings.specsSummary') }}</span>
          <span class="specs-badges" aria-live="polite">
            <NTag size="small" :type="specsEnabled && runtime?.execution_specs_available ? 'success' : 'default'">{{ t(specsEnabled === undefined ? 'settings.unreported' : specsEnabled ? 'settings.on' : 'settings.off') }}</NTag>
            <NTag v-if="specsDirty" size="small" type="warning">{{ t('settings.dirtyCount', { n: specsDirty }) }}</NTag>
            <NTag v-if="specsPending" size="small" type="warning">{{ t('settings.pendingTarget') }}</NTag>
            <NTag v-if="busy === 'execution_specs'" size="small" type="info">{{ t('settings.action.prepare') }}</NTag>
            <NTag v-if="specsUncertain" size="small" type="warning">{{ t('settings.resultUnknown') }}</NTag>
            <NTag v-if="specsError" size="small" type="error">{{ t('common.error') }}</NTag>
            <NTag v-if="specsUnavailable" size="small" type="warning">{{ readiness(runtime?.execution_specs_available, runtime?.execution_specs_unavailable_reason) }}</NTag>
            <NTag v-if="runtime?.execution_specs_residue" size="small" type="warning">{{ t('settings.specsResidue', { n: runtime.execution_specs_residue }) }}</NTag>
          </span>
        </summary>
        <div class="panel-body settings-stack specs-content">
          <section class="edit-stack specs-guide">
            <h2>{{ t('settings.specs') }}</h2>
            <p>{{ t('settings.specsIntro') }}</p>
            <p class="hint">{{ t('settings.specsOptional') }}</p>
            <h3>{{ t('settings.specsScenarios') }}</h3>
            <ul>
              <li>{{ t('settings.specsScenarioTemporary') }}</li>
              <li>{{ t('settings.specsScenarioPolicy') }}</li>
            </ul>
            <p class="hint">{{ t('settings.specsNotFor') }}</p>
          </section>
          <section class="edit-stack specs-guide">
            <h3>{{ t('settings.specsSdk') }}</h3>
            <ol>
              <li>{{ t('settings.specsSdkReady') }}</li>
              <li>{{ t('settings.specsSdkSpec') }}</li>
              <li>{{ t('settings.specsSdkResult') }}</li>
            </ol>
            <p class="hint">{{ t('settings.specsSdkEnv') }}</p>
            <pre class="specs-code" tabindex="0" :aria-label="t('settings.specsSdk')"><code>{{ specsExample }}</code></pre>
            <h3>{{ t('settings.specsPractices') }}</h3>
            <ul>
              <li>{{ t('settings.specsLeastPrivilege') }}</li>
              <li>{{ t('settings.specsLifecycle') }}</li>
              <li>{{ t('settings.specsNoRetry') }}</li>
            </ul>
            <a :href="specsDocs" target="_blank" rel="noopener noreferrer">{{ t('settings.specsDocs') }}</a>
          </section>
          <section class="edit-stack specs-guide">
            <h3>{{ t('settings.specsRuntime') }}</h3>
            <dl class="setting-facts">
              <dt>{{ t('settings.specsStatus') }}</dt><dd>{{ t(specsEnabled === undefined ? 'settings.unreported' : specsEnabled ? 'settings.on' : 'settings.off') }}</dd>
              <dt>{{ t('settings.availability') }}</dt><dd>{{ readiness(runtime?.execution_specs_available, runtime?.execution_specs_unavailable_reason) }}</dd>
              <dt>{{ t('settings.occupied') }}</dt><dd>{{ occupancy }} / {{ runtime?.execution_specs_maximum ?? settings?.effective?.execution_specs?.max_active_executions ?? '—' }}</dd>
              <template v-if="runtime?.execution_specs_residue">
                <dt>{{ t('settings.residualOccupancy') }}</dt><dd>{{ runtime.execution_specs_residue }}</dd>
              </template>
            </dl>
            <p v-if="sharedPolicy" class="hint">{{ t('settings.sharedSummary', sharedPolicy) }}</p>
            <p v-if="runtime?.execution_specs_filtered_paths" class="hint">{{ t('settings.filteredPaths', { n: runtime.execution_specs_filtered_paths }) }}</p>
            <p class="hint">{{ t('settings.sharedHelp') }}</p>
            <NButton class="edit-start" size="small" @click="shared">{{ t('settings.editShared') }}</NButton>
          </section>
          <SettingsGroup scope="execution_specs" />
        </div>
      </details>
      <SettingsReceipt v-if="!specsOpen" scope="execution_specs" />
    </section>
    <NModal v-model:show="showSwitch" preset="card" :title="t('settings.switchMode')" class="settings-modal" role="dialog" aria-modal="true" :aria-label="t('settings.switchMode')">
      <div class="edit-stack">
        <NSelect v-model:value="target" :options="labels" :disabled="disabled || !switchAvailable" :aria-label="t('settings.switchMode')" aria-describedby="execution-mode-support" />
        <p id="execution-mode-support" class="hint" role="status">{{ t('settings.modeSupport') }}: {{ supportStatus(target) }}</p>
        <p v-if="target === actual">{{ t('settings.alreadyRunning') }}</p>
        <p v-else-if="targetDraft">{{ t('settings.modeDraftChoice') }}</p>
        <p v-if="target !== actual && (target === 'docker' ? pendingComputer : targetPending)" class="hint">{{ t(target === 'docker' ? 'settings.applyComputerWithMode' : 'settings.applyTargetMode') }}</p>
        <p v-if="target !== actual">{{ t('settings.modeCheck') }}</p>
        <p v-if="target !== actual && target !== 'local'" class="hint" role="status">{{ t('settings.availability') }}: {{ target === 'docker' ? readiness(runtime?.computer_available, runtime?.computer_unavailable_reason) : restrictedStatus }}</p>
        <ul v-if="modeAffected.length" class="operation-units"><li v-for="entry in modeAffected" :key="entry.name">{{ entry.name }} · {{ t(entry.after ? 'settings.becomesApplicable' : 'settings.noLongerApplicable') }}</li></ul>
        <NAlert v-if="target === 'local'" type="warning">{{ t('settings.localRisk') }}</NAlert>
      </div>
      <template #footer><div class="edit-actions">
        <NButton autofocus @click="showSwitch = false">{{ t('common.cancel') }}</NButton>
        <NButton :disabled="switchDisabled" @click="switchMode(false)">{{ t('settings.useSaved') }}</NButton>
        <NButton v-if="targetDraft" type="primary" :disabled="switchDisabled" @click="switchMode(true)">{{ t('settings.saveThenSwitch') }}</NButton>
      </div></template>
    </NModal>
  </div>
</template>

<style scoped>
.execution-summary .edit-actions { justify-content: flex-start; }
.mode-support { display: flex; flex-wrap: wrap; gap: var(--sp-2) var(--sp-4); list-style: none; padding: 0; margin: var(--sp-2) 0 0; }
.mode-support li { padding: var(--sp-2) var(--sp-3); border: 1px solid var(--rule); border-radius: var(--radius); background: var(--surface-sunk); }
.mode-tabs { display: flex; flex-wrap: wrap; gap: var(--sp-1); padding: var(--sp-1); border: 1px solid var(--rule); border-radius: var(--radius-lg); background: var(--surface-sunk); }
.mode-tab { display: inline-flex; flex: 1; align-items: center; justify-content: center; gap: var(--sp-2); min-height: 40px; white-space: nowrap; color: var(--ink-muted); background: transparent; border: 1px solid transparent; border-radius: var(--radius); padding: var(--sp-2) var(--sp-3); font: inherit; font-size: 13px; cursor: pointer; }
.mode-tab[aria-selected='true'] { color: var(--ink); background: var(--surface-raised); border-color: var(--rule); font-weight: 500; }
.mode-tab:hover { color: var(--accent); }
.bound-server { margin-inline-start: var(--sp-2); }
.specs-disclosure:not([open]) > summary { border-bottom: 0; }
.specs-summary-help { margin-inline-start: var(--sp-3); font-size: 12px; }
.specs-badges { display: inline-flex; flex-wrap: wrap; gap: var(--sp-2); max-width: 100%; vertical-align: middle; }
.specs-badges .n-tag { margin-inline-start: 0; height: auto; min-height: 22px; }
.specs-badges :deep(.n-tag__content) { white-space: normal; overflow-wrap: anywhere; }
.specs-content { min-width: 0; }
.specs-guide h2 { margin: 0; font-size: 16px; font-weight: 500; }
.specs-guide h3 { margin: 0; font-size: 14px; font-weight: 500; }
.specs-guide ul, .specs-guide ol { margin: 0; padding-inline-start: var(--sp-5); }
.specs-guide li + li { margin-top: var(--sp-2); }
.specs-guide + .specs-guide { border-top: 1px solid var(--rule); padding-top: var(--sp-4); }
.specs-code { margin: 0; padding: var(--sp-4); border: 1px solid var(--rule); border-radius: var(--radius); background: var(--surface-sunk); font-size: 12px; line-height: 1.7; overflow: auto; max-width: 100%; }
@media (max-width: 640px) {
  .specs-summary-help { display: block; margin: var(--sp-1) 0 var(--sp-2); }
}
</style>
