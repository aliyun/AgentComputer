<script setup lang="ts">
import { computed, onUnmounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import MetricStrip from '@/components/MetricStrip.vue'
import type { Metric } from '@/components/metrics'
import CopyField from '@/components/CopyField.vue'
import { pending, settings } from '@/stores/settings'
import { api } from '@/api/client'
import type { ContainerInfo, MCPStatus, Overview, ResourceSample } from '@/api/types'
import { clientPresets, defaultClientId, findPreset } from './overview/clients'

const { t, te, locale } = useI18n()
const overview = ref<Overview | null>(null)
const services = ref<MCPStatus[] | null>(null)
const containers = ref<ContainerInfo[] | null>(null)
const loading = ref(false)
const overviewError = ref(false)
const servicesError = ref(false)
const computerError = ref(false)
const actualMode = computed(() => settings.value?.effective?.mode ?? overview.value?.mode)
const computer = computed(() => containers.value?.[0])
const modeLabel = computed(() => actualMode.value && te(`settings.mode.${actualMode.value}`) ? t(`settings.mode.${actualMode.value}`) : '—')
const connected = computed(() => services.value?.filter(server => server.state === 'connected').length ?? 0)
const serviceLabel = computed(() => overviewError.value ? t('overview.service_unknown') : settings.value?.recovery ? t('overview.recovery') : t('overview.running'))
const serviceTone = computed(() => overviewError.value || settings.value?.recovery ? 'badge-warn' : 'badge-ok')
const computerLabel = computed(() => {
  if (computerError.value) return t('overview.service_unknown')
  if (actualMode.value === 'docker' && containers.value === null) return t('common.loading')
  if (!computer.value) return t('settings.onDemand')
  const key = `overview.container_states.${computer.value.status}`
  return te(key) ? t(key) : computer.value.status
})
const computerTone = computed(() => computerError.value ? 'badge-warn' : computer.value?.status === 'running' ? 'badge-ok' : 'badge-idle')

const sampleClock = ref(Date.now())
const resourceReasons = new Set([
  'sampling', 'unsupported_platform', 'cpu_sample_unavailable',
  'memory_sample_unavailable', 'stats_unavailable', 'not_running',
])
function resourceReason(reason?: string) {
  return t(resourceReasons.has(reason ?? '') ? `overview.resources.reason.${reason}` : 'overview.resources.unavailable')
}
function validNumber(value: unknown): number | null {
  return typeof value === 'number' && Number.isFinite(value) && value >= 0 ? value : null
}
function formatBytes(value: number, host: boolean) {
  const gib = host || value >= 1024 ** 3
  return `${(value / 1024 ** (gib ? 3 : 2)).toFixed(1)} ${gib ? 'GiB' : 'MiB'}`
}
function resourceView(sample: ResourceSample | undefined, total: number | null | undefined, host = false) {
  const rawCPU = validNumber(sample?.cpu_percent)
  const cpu = host && rawCPU !== null && rawCPU > 100 ? null : rawCPU
  const used = validNumber(sample?.memory_used_bytes)
  const rawLimit = validNumber(total)
  const limit = rawLimit !== null && rawLimit > 0 ? rawLimit : null
  const unlimited = !host && total === null && used !== null
  const missing = (reason?: string) => reason === 'sampling' ? t('overview.resources.sampling') : '—'
  const usedLabel = used !== null ? formatBytes(used, host) : missing(sample?.memory_unavailable_reason)
  const limitLabel = unlimited ? t('overview.resources.unlimited') : limit !== null ? formatBytes(limit, host) : '—'
  const timestamp = typeof sample?.sampled_at === 'string' ? Date.parse(sample.sampled_at) : NaN
  const sampled = Number.isFinite(timestamp) ? {
    iso: new Date(timestamp).toISOString(),
    time: new Date(timestamp).toLocaleString(locale.value === 'zh' ? 'zh-CN' : 'en-US'),
    // Three missed 15-second refreshes make a retained reading visibly old.
    stale: sampleClock.value - timestamp > 45_000,
  } : null
  return {
    cpu: cpu !== null ? `${cpu.toFixed(1)}%` : missing(sample?.cpu_unavailable_reason),
    cpuNote: cpu === null && sample?.cpu_unavailable_reason !== 'sampling' ? resourceReason(sample?.cpu_unavailable_reason) : '',
    memory: used === null && limit === null ? usedLabel : `${usedLabel} / ${limitLabel}`,
    memoryNote: (used === null || (limit === null && !unlimited)) && (used !== null || sample?.memory_unavailable_reason !== 'sampling')
      ? resourceReason(sample?.memory_unavailable_reason) : '',
    memoryPercent: host && used !== null && limit !== null ? Math.min(100, used / limit * 100) : null,
    sampled,
  }
}
const hostResources = computed(() => {
  const sample = overviewError.value ? undefined : overview.value?.host
  return resourceView(sample, sample?.memory_total_bytes, true)
})
const computerResources = computed(() => {
  const sample = overviewError.value || computerError.value ? undefined : computer.value?.resources
  return resourceView(sample, sample?.memory_limit_bytes)
})

// Use the viewing origin so connection recipes also work through an SSH tunnel.
const endpoint = `${window.location.protocol}//${window.location.host}/mcp`
const CLIENT_KEY = 'agentcomputer.console.client'
function storedClient(): string {
  try {
    return findPreset(localStorage.getItem(CLIENT_KEY)).id
  } catch {
    return defaultClientId
  }
}
const clientId = ref(storedClient())
watch(clientId, id => {
  try { localStorage.setItem(CLIENT_KEY, id) } catch { /* Selection still works without persistence. */ }
})
const preset = computed(() => findPreset(clientId.value))
const clientConfig = computed(() => preset.value.build?.(endpoint, overview.value?.token ?? '') ?? '')
const snippetLabel = computed(() => preset.value.kind === 'bash' ? t('overview.command') : t('overview.client_config'))
const clientOptions = computed(() => clientPresets.map(client => ({ id: client.id, label: client.labelKey ? t(client.labelKey) : client.label })))
const metrics = computed<Metric[]>(() => overview.value ? [
  { label: t('overview.uptime'), value: overview.value.uptime, mono: true },
  { label: t('overview.mode'), value: modeLabel.value },
  { label: t('overview.mcp_connections'), value: !servicesError.value && services.value ? `${connected.value} / ${services.value.length}` : '—', mono: true },
] : [])
function serverTone(state: MCPStatus['state']) {
  if (state === 'connected') return 'badge-ok'
  if (state === 'connecting') return 'badge-accent'
  if (state === 'disconnected') return 'badge-warn'
  return 'badge-idle'
}

let mounted = true
let sequence = 0
let request: AbortController | undefined
let requestTimeout: number | undefined
async function load() {
  if (!mounted || document.hidden) return
  request?.abort()
  clearTimeout(requestTimeout)
  sampleClock.value = Date.now()
  const controller = new AbortController()
  request = controller
  const id = ++sequence, generation = settings.value?.generation
  const current = () => mounted && !document.hidden && id === sequence && generation === settings.value?.generation
  const timeout = window.setTimeout(() => controller.abort(), 30_000)
  requestTimeout = timeout
  loading.value = true
  const runtime = async () => {
    try {
      const result = await api.overview(controller.signal)
      if (!current()) return
      overview.value = result
      overviewError.value = false
      if (actualMode.value === 'docker') {
        try {
          const result = await api.containers(controller.signal)
          if (!current()) return
          containers.value = result
          computerError.value = false
        } catch { if (current()) computerError.value = true }
      } else {
        containers.value = null
        computerError.value = false
      }
    } catch {
      if (current()) {
        overviewError.value = true
        computerError.value = actualMode.value === 'docker'
      }
    }
  }
  const mcp = async () => {
    try {
      const result = await api.mcpServers(controller.signal)
      if (!current()) return
      services.value = result.servers
      servicesError.value = false
    } catch { if (current()) servicesError.value = true }
  }
  try { await Promise.all([runtime(), mcp()]) }
  finally {
    clearTimeout(timeout)
    if (current()) loading.value = false
    if (request === controller) { request = undefined; requestTimeout = undefined }
  }
}
watch(() => settings.value?.generation, (generation, previous) => {
  if (generation !== previous) void load()
})
function pause() {
  sequence++
  request?.abort()
  request = undefined
  clearTimeout(requestTimeout)
  requestTimeout = undefined
  if (mounted) loading.value = false
}
function visibilityChanged() {
  if (document.hidden) pause()
  else void load()
}
document.addEventListener('visibilitychange', visibilityChanged)
void load()
const timer = window.setInterval(() => {
  if (document.hidden) return
  sampleClock.value = Date.now()
  if (!loading.value) void load()
}, 15_000)
onUnmounted(() => {
  mounted = false
  pause()
  clearInterval(timer)
  document.removeEventListener('visibilitychange', visibilityChanged)
})
</script>

<template>
  <div class="overview-page reveal">
    <header class="page-head overview-head">
      <div><h1>{{ t('overview.title') }}</h1><p>{{ t('overview.intro') }}</p></div>
      <span v-if="overview" class="badge" :class="serviceTone">{{ serviceLabel }}</span>
    </header>
    <div v-if="overviewError" class="overview-notice" role="alert"><span>{{ t('overview.load_error') }}</span><button type="button" class="btn btn-sm" :disabled="loading" @click="load">{{ t('common.retry') }}</button></div>
    <p v-if="!overview && loading" class="panel empty" role="status">{{ t('common.loading') }}</p>

    <section v-if="overview || overviewError" class="panel host-resources" :aria-label="t('overview.resources.host')">
      <header class="panel-head resource-head"><h2>{{ t('overview.resources.host') }}</h2><span class="hint resource-sample"><time v-if="hostResources.sampled" :datetime="hostResources.sampled.iso">{{ t('overview.resources.sampled_at', { time: hostResources.sampled.time }) }}</time><template v-else>{{ t('overview.resources.sample_unknown') }}</template><span v-if="hostResources.sampled?.stale" class="resource-warning">{{ t('overview.resources.stale') }}</span></span></header>
      <div class="resource-grid">
        <div class="resource-reading"><span class="field-label">{{ t('overview.resources.cpu') }}</span><strong class="mono resource-value">{{ hostResources.cpu }}</strong><span class="hint">{{ t('overview.resources.host_cpu_hint') }}</span><span v-if="hostResources.cpuNote" class="resource-warning">{{ hostResources.cpuNote }}</span></div>
        <div class="resource-reading"><span class="field-label">{{ t('overview.resources.memory') }}</span><strong class="mono resource-value">{{ hostResources.memory }}</strong><div v-if="hostResources.memoryPercent !== null" class="resource-progress" role="progressbar" :aria-label="t('overview.resources.memory')" :aria-valuenow="Number(hostResources.memoryPercent.toFixed(1))" :aria-valuemin="0" :aria-valuemax="100" :aria-valuetext="hostResources.memory"><span :style="{ width: `${hostResources.memoryPercent.toFixed(1)}%` }" /></div><span class="hint">{{ t('overview.resources.memory_hint') }}</span><span v-if="hostResources.memoryNote" class="resource-warning">{{ hostResources.memoryNote }}</span></div>
      </div>
    </section>

    <section v-if="overview" class="panel runtime-panel">
      <header class="panel-head runtime-head"><div><h2>{{ t('overview.runtime_title') }}</h2><p class="hint">{{ modeLabel }}</p></div><span v-if="actualMode === 'docker'" class="badge" :class="computerTone">{{ computerLabel }}</span></header>
      <MetricStrip :metrics="metrics" class="runtime-metrics" />
      <div class="runtime-body">
        <div class="computer-preview">
          <svg viewBox="0 0 280 160" fill="none" role="img" :aria-label="t('overview.runtime_illustration')">
            <rect x="35" y="16" width="210" height="118" rx="10" class="monitor-frame" />
            <path d="M35 40h210M115 150h50M140 134v16" class="monitor-rule" />
            <circle cx="48" cy="28" r="2" class="monitor-dot" /><circle cx="58" cy="28" r="2" class="monitor-dot" /><circle cx="68" cy="28" r="2" class="monitor-dot" />
            <path d="m63 64 9 8-9 8M83 80h32" class="monitor-command" />
            <path d="M63 96h146M63 109h113" class="monitor-lines" />
          </svg>
          <span class="hint">{{ t(actualMode === 'docker' ? 'overview.computer' : 'overview.mode') }} · {{ modeLabel }}</span>
        </div>
        <div class="runtime-info">
          <p v-if="computerError" class="runtime-warning" role="status">{{ t('overview.computer_error') }}</p>
          <dl class="runtime-facts">
            <template v-if="actualMode === 'docker' && computer && !computerError"><dt>{{ t('overview.computer') }}</dt><dd class="mono">{{ computer.id.slice(0, 12) }}</dd><dt>{{ t('overview.col_image') }}</dt><dd class="mono">{{ computer.image }}</dd><dt>{{ t('overview.active') }}</dt><dd>{{ computer.active }}</dd></template>
            <dt>{{ t('overview.transport') }}</dt><dd class="mono">{{ overview.transport }}</dd>
            <dt>{{ t('overview.version') }}</dt><dd class="mono">{{ overview.version || '—' }}</dd>
            <dt>{{ t('overview.listen') }}</dt><dd class="mono">{{ overview.addr }}:{{ overview.port }}</dd>
          </dl>
          <div v-if="actualMode === 'docker' && computer" class="computer-resources" role="group" :aria-label="t('overview.resources.computer')">
            <dl class="runtime-facts">
              <dt>{{ t('overview.resources.cpu') }}</dt><dd><span class="mono">{{ computerResources.cpu }}</span><span v-if="computerResources.cpuNote" class="resource-warning resource-note">{{ computerResources.cpuNote }}</span></dd>
              <dt>{{ t('overview.resources.memory') }}</dt><dd><span class="mono">{{ computerResources.memory }}</span><span v-if="computerResources.memoryNote" class="resource-warning resource-note">{{ computerResources.memoryNote }}</span></dd>
            </dl>
            <p class="hint">{{ t('overview.resources.container_cpu_hint') }} · {{ t('overview.resources.container_memory_hint') }}</p>
            <p class="hint resource-sample"><time v-if="computerResources.sampled" :datetime="computerResources.sampled.iso">{{ t('overview.resources.sampled_at', { time: computerResources.sampled.time }) }}</time><template v-else>{{ t('overview.resources.sample_unknown') }}</template><span v-if="computerResources.sampled?.stale" class="resource-warning">{{ t('overview.resources.stale') }}</span></p>
          </div>
          <p v-if="actualMode === 'docker' && containers?.length === 0 && !computerError" class="hint">{{ t('settings.onDemand') }}</p>
          <p v-if="pending.length" class="runtime-warning">{{ t('settings.pendingSummary', { n: pending.length }) }}</p>
          <RouterLink :to="{ name: 'execution' }" class="btn btn-primary open-runtime">{{ t('settings.openExecution') }}<span aria-hidden="true">→</span></RouterLink>
          <p class="hint">{{ t('overview.runtime_desc') }}</p>
        </div>
      </div>
    </section>

    <div v-if="overview" class="overview-grid">
      <section class="panel connect-panel">
        <header class="panel-head"><h2>{{ t('overview.connect') }}</h2><span class="hint mono">MCP</span></header>
        <div class="panel-body stack">
          <label class="client-picker" for="overview-client"><span class="field-label">{{ t('overview.client') }}</span><select id="overview-client" v-model="clientId"><option v-for="client in clientOptions" :key="client.id" :value="client.id">{{ client.label }}</option></select></label>
          <p class="hint desc">{{ t(preset.hintKey) }}</p>
          <CopyField v-if="clientConfig" :label="snippetLabel" :value="clientConfig" block secret />
          <dl v-else class="facts"><div><dt class="field-label">{{ t('overview.facts_protocol') }}</dt><dd>{{ t('overview.facts_protocol_val') }}</dd></div><div><dt class="field-label">{{ t('overview.facts_auth') }}</dt><dd>{{ t('overview.facts_auth_val') }}</dd></div><div><dt class="field-label">{{ t('overview.facts_url_field') }}</dt><dd>{{ t('overview.facts_url_field_val') }}</dd></div></dl>
          <CopyField :label="t('overview.mcp_endpoint')" :value="endpoint" />
          <CopyField :label="t('overview.auth_token')" :value="overview.token" secret />
          <p class="hint desc">{{ t('overview.connect_desc') }}</p>
        </div>
      </section>
      <section class="panel services-panel">
        <header class="panel-head"><h2>{{ t('nav.mcp') }}</h2><RouterLink :to="{ name: 'mcp' }" class="services-link">{{ t('overview.mcp_summary') }}<span aria-hidden="true"> ↗</span></RouterLink></header>
        <div v-if="servicesError" class="empty" role="status"><p>{{ t('overview.mcp_error') }}</p><button type="button" class="btn btn-sm" :disabled="loading" @click="load">{{ t('common.retry') }}</button></div>
        <p v-else-if="!services" class="empty" role="status">{{ t('common.loading') }}</p>
        <p v-else-if="!services.length" class="empty">{{ t('overview.mcp_empty') }}</p>
        <ul v-else class="services-list"><li v-for="server in services" :key="server.name"><div class="service-row"><RouterLink :to="{ name: 'mcp', query: { server: server.name } }" class="mono service-name">{{ server.name }}</RouterLink><span class="badge" :class="serverTone(server.state)">{{ t(`mcp.state.${server.state}`) }}</span></div><span class="hint">{{ server.transport }} · {{ t('mcp.registered_of', { registered: server.registered, total: server.toolCount }) }}</span></li></ul>
      </section>
    </div>
  </div>
</template>

<style scoped>
.overview-page { display: grid; gap: var(--sp-5); }
.overview-head { display: flex; align-items: flex-start; justify-content: space-between; gap: var(--sp-4); margin-bottom: 0; }
.overview-head .badge { margin-top: var(--sp-2); }
.overview-notice { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: var(--sp-3); padding: var(--sp-4); border: 1px solid var(--warn); border-radius: var(--radius); background: var(--warn-soft); color: var(--warn); font-size: 13px; }
.resource-head { justify-content: space-between; align-items: center; flex-wrap: wrap; gap: var(--sp-2) var(--sp-4); }
.resource-sample { display: flex; flex-wrap: wrap; gap: var(--sp-2) var(--sp-3); }
.resource-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: var(--sp-5); padding: var(--sp-4) var(--sp-5); }
.resource-reading { display: grid; align-content: start; gap: var(--sp-2); min-width: 0; }
.resource-reading .field-label { margin: 0; }
.resource-value { font-size: 20px; font-weight: 500; overflow-wrap: anywhere; }
.resource-warning { color: var(--warn); font-size: 12px; }
.resource-note { display: block; margin-top: var(--sp-1); }
.resource-progress { height: 6px; overflow: hidden; border-radius: var(--radius); background: var(--surface-sunk); }
.resource-progress span { display: block; height: 100%; background: var(--accent); }
.computer-resources { display: grid; gap: var(--sp-2); padding-top: var(--sp-3); border-top: 1px solid var(--rule); }
.runtime-head { align-items: center; justify-content: space-between; }
.runtime-head .hint { margin: var(--sp-1) 0 0; }
.runtime-metrics { border: 0; border-radius: 0; border-bottom: 1px solid var(--rule); }
.runtime-body { display: grid; grid-template-columns: minmax(0, 1.1fr) minmax(0, 1fr); gap: var(--sp-6); padding: var(--sp-5); align-items: center; }
.computer-preview { display: grid; gap: var(--sp-3); justify-items: center; padding: var(--sp-5); border: 1px solid var(--rule); border-radius: var(--radius-lg); background: var(--surface-sunk); text-align: center; }
.computer-preview svg { display: block; width: 100%; max-width: 280px; }
.monitor-frame { fill: var(--surface-raised); stroke: var(--rule-strong); stroke-width: 1.5; }
.monitor-rule { stroke: var(--rule-strong); stroke-width: 1.5; }
.monitor-dot { fill: var(--ink-faint); }
.monitor-command { stroke: var(--accent); stroke-width: 2.5; stroke-linecap: round; stroke-linejoin: round; }
.monitor-lines { stroke: var(--rule); stroke-width: 5; stroke-linecap: round; }
.runtime-info { display: grid; gap: var(--sp-4); min-width: 0; }
.runtime-facts { display: grid; grid-template-columns: max-content minmax(0, 1fr); gap: var(--sp-2) var(--sp-4); margin: 0; font-size: 13px; }
.runtime-facts dt { color: var(--ink-faint); }
.runtime-facts dd { margin: 0; overflow-wrap: anywhere; }
.runtime-info p { margin: 0; }
.runtime-warning { color: var(--warn); font-size: 13px; }
.open-runtime { justify-self: start; text-decoration: none; }
.overview-grid { display: grid; grid-template-columns: minmax(0, 1.15fr) minmax(0, 1fr); gap: var(--sp-5); align-items: start; }
.stack { display: grid; gap: var(--sp-4); }
.client-picker { display: flex; flex-wrap: wrap; align-items: center; gap: var(--sp-3); }
.client-picker .field-label { margin: 0; }
.client-picker select { max-width: 100%; min-height: 34px; padding: 6px 32px 6px 10px; border: 1px solid var(--rule-strong); border-radius: var(--radius); background: var(--surface-raised); color: var(--ink); font: inherit; cursor: pointer; }
.desc { margin: 0; }
.facts { display: grid; gap: var(--sp-3); margin: 0; }
.facts dd { margin: 0; font-size: 13px; overflow-wrap: anywhere; }
.services-panel .panel-head { justify-content: space-between; flex-wrap: wrap; align-items: center; }
.services-link { font-size: 12px; }
.services-list { list-style: none; padding: 0 var(--sp-5); margin: 0; }
.services-list li { display: grid; gap: var(--sp-2); padding: var(--sp-4) 0; border-bottom: 1px solid var(--rule); }
.services-list li:last-child { border-bottom: 0; }
.service-row { display: flex; justify-content: space-between; align-items: center; flex-wrap: wrap; gap: var(--sp-3); }
.service-name { color: var(--ink); min-width: 0; overflow-wrap: anywhere; }
.service-name:hover { color: var(--accent); }
.services-panel .empty p { margin: 0 0 var(--sp-3); }
@media (max-width: 1100px) { .overview-grid { grid-template-columns: minmax(0, 1fr); } }
@media (max-width: 900px) { .runtime-body { grid-template-columns: minmax(0, 1fr); gap: var(--sp-5); } .computer-preview { padding: var(--sp-4); } }
@media (max-width: 480px) { .resource-grid { grid-template-columns: minmax(0, 1fr); padding: var(--sp-4); } .overview-head { flex-wrap: wrap; } .runtime-body { padding: var(--sp-4); } .runtime-facts { grid-template-columns: 1fr; gap: var(--sp-1); } .runtime-facts dd { margin-bottom: var(--sp-2); } .client-picker { align-items: flex-start; flex-direction: column; } }
</style>
