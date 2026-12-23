<script setup lang="ts">
import { computed, ref, useId, watch } from 'vue'
import { NButton, NInput, NInputNumber, NSelect, NSwitch, NTag } from 'naive-ui'
import { useI18n } from 'vue-i18n'
import type { ComputerHostPorts, ComputerTemplate, SettingsField, VolumeMountConfig } from '@/api/types'
import type { Field } from '@/config/schema'
import { cpuCores, durationSeconds, editServiceHostPort, idleChoice, memoryValue, normalRows, resourceUnlimited, rowError, servicePortRows, stringList, updateMap, type EditorRow, type MemoryUnit, type PortContext } from '@/config/values'
import OrderedRows from './OrderedRows.vue'

const props = defineProps<{ field: Field; value: unknown; meta?: SettingsField; disabled?: boolean; error?: string; context?: PortContext; templates?: ComputerTemplate[]; savedValue?: unknown; runningValue?: unknown; different?: boolean; rebasing?: boolean; dirty?: boolean }>()
const emit = defineEmits<{ 'update:value': [unknown] }>()
const { t, te } = useI18n()
const write = (v: unknown) => emit('update:value', v)
const kind = computed(() => props.field.kind)
const label = computed(() => t(props.field.labelKey))
const errorID = useId()
const inputProps = computed(() => ({ 'aria-label': label.value, 'aria-invalid': !!props.error, 'aria-describedby': props.error ? errorID : undefined, spellcheck: false }))
const text = computed(() => typeof props.value === 'string' ? props.value : '')
const num = computed(() => typeof props.value === 'number' ? props.value : null)
const list = computed(() => stringList(props.value))
const volumes = computed(() => Array.isArray(props.value) ? props.value as VolumeMountConfig[] : [])
const rows = computed(() => normalRows(props.value))
const selectedTemplate = computed(() => props.templates?.find(template => template.id === text.value))
const templateOptions = computed(() => props.templates?.map(template => ({ label: template.name, value: template.id })) ?? [])
const services = computed(() => props.context?.services ?? [])
const fixedPorts = computed(() => servicePortRows(props.value, services.value))
function changeHostPort(service: keyof ComputerHostPorts, host: number | null) {
  write(editServiceHostPort(props.value, service, host))
}
const options = computed(() => [...new Set([...(props.field.options ?? []), ...(text.value ? [text.value] : [])])].map(value => ({ label: value, value })))
const errors = computed(() => list.value.map((_, i) => rowError(kind.value, props.value, i)))
const revealed = ref<number[]>([])
watch(() => props.disabled, v => { if (v) revealed.value = [] })
function mapRow(i: number, patch: Partial<EditorRow>) {
  write(updateMap(rows.value.map((row, j) => j === i ? { ...row, ...patch } : row)))
}
function addMap() { write([...rows.value, { key: '', value: '' }]) }
function dropMap(i: number) {
  revealed.value = []
  write(updateMap(rows.value.filter((_, j) => i !== j)))
}
function volumePart(i: number, patch: Partial<VolumeMountConfig>) {
  write(volumes.value.map((row, j) => j === i ? { ...row, ...patch } : row))
}
// Resource editors are projections only. Mounting, expanding or polling must not
// normalize historical strings (e.g. 1.0, 512m, 3m0s) into a dirty draft.
const cpuMode = ref('unlimited')
const memoryUnit = ref<MemoryUnit>('GiB')
const idleMode = ref('custom')
const idleUnit = ref('m')
let lastResourceWrite: unknown = Symbol()
watch(() => props.value, raw => {
  const ownWrite = raw === lastResourceWrite
  lastResourceWrite = Symbol()
  if (ownWrite) return
  cpuMode.value = resourceUnlimited(raw) ? 'unlimited' : 'custom'
  memoryUnit.value = memoryValue(raw).unit
  idleMode.value = idleChoice(raw)
  const seconds = typeof raw === 'string' ? durationSeconds(raw) : NaN
  idleUnit.value = seconds > 0 && seconds % 3600 === 0 ? 'h' : 'm'
}, { immediate: true })
function writeResource(v: unknown) { lastResourceWrite = v; write(v) }
function changeCpuMode(mode: string) {
  cpuMode.value = mode
  writeResource(mode === 'unlimited' ? '0' : String(cpuCores(props.value) ?? 1))
}
function changeMemoryUnit(unit: MemoryUnit) {
  const memory = memoryValue(props.value)
  memoryUnit.value = unit
  const amount = unit === '%' ? (memory.unit === '%' ? memory.amount ?? 50 : 50)
    : memory.bytes !== undefined ? memory.bytes / 1024 ** (unit === 'GiB' ? 3 : 2) : unit === 'GiB' ? 1 : 512
  writeMemory(amount)
}
function writeMemory(amount: number | null) {
  const unit = memoryUnit.value
  writeResource(unit === 'unlimited' ? '0' : amount === null ? null : unit === '%' ? `${amount}%` : String(Math.round(amount * 1024 ** (unit === 'GiB' ? 3 : 2))))
}
function changeMemory(amount: number | null) { writeMemory(amount) }
const memoryNumber = computed(() => {
  const memory = memoryValue(props.value), unit = memoryUnit.value
  return unit === 'unlimited' ? null : unit === '%' ? memory.amount
    : memory.bytes === undefined ? null : memory.bytes / 1024 ** (unit === 'GiB' ? 3 : 2)
})
const idleNumber = computed(() => {
  const seconds = durationSeconds(text.value)
  return Number.isFinite(seconds) ? seconds / (idleUnit.value === 'h' ? 3600 : 60) : null
})
function changeIdleMode(mode: string) {
  idleMode.value = mode
  if (mode !== 'custom') writeResource(mode === 'never' ? '0s' : `${mode}m`)
  else if (idleNumber.value === null || idleNumber.value === 0) writeResource(`1${idleUnit.value}`)
}
function changeIdle(amount: number | null) { writeResource(amount === null ? null : `${amount}${idleUnit.value}`) }
function changeIdleUnit(unit: string) {
  const seconds = durationSeconds(text.value)
  idleUnit.value = unit
  changeIdle(Number.isFinite(seconds) && seconds > 0 ? seconds / (unit === 'h' ? 3600 : 60) : 1)
}
const resourceOptions = (keys: string[]) => keys.map(value => ({ value, label: t(`settings.${value}`) }))
const secondsByUnit: Record<string, number> = { ns: 1e-9, us: 1e-6, ms: .001, s: 1, m: 60, h: 3600 }
const bytesByUnit: Record<string, number> = { B: 1, KiB: 1024, MiB: 1024 ** 2, GiB: 1024 ** 3 }
const durationUnit = ref('s')
const bytesUnit = ref('B')
watch(text, v => {
  const simple = v.match(/^[\d.]+(ns|us|µs|μs|ms|s|m|h)$/)
  if (simple) durationUnit.value = ['µs', 'μs'].includes(simple[1]) ? 'us' : simple[1]
  else if (v && Number.isFinite(durationSeconds(v)) && !Number.isInteger(durationSeconds(v) / secondsByUnit[durationUnit.value])) durationUnit.value = 's'
}, { immediate: true })
watch(num, (v, old) => { if (old === undefined && v && v % bytesByUnit.MiB === 0) bytesUnit.value = 'MiB' }, { immediate: true })
const durationNumber = computed(() => {
  const n = durationSeconds(text.value) / secondsByUnit[durationUnit.value]
  return Number.isFinite(n) ? Number(n.toPrecision(14)) : null
})
function durationChange(v: number | null) {
  write(v === null ? '' : `${v.toLocaleString('en-US', { useGrouping: false, maximumFractionDigits: 20 })}${durationUnit.value}`)
}
function switchDuration(unit: string) { const n = durationNumber.value; durationUnit.value = unit; if (n !== null) durationChange(n) }
function bytesChange(v: number | null) { write(v === null ? null : v * bytesByUnit[bytesUnit.value]) }
const strategy = computed(() => {
  const meta = props.meta
  if (!meta) return ''
  if (meta.readonly) return 'M'
  if (meta.unit === 'computer_creation') return 'rebuild'
  if (meta.unit === 'execution_specs' && meta.strategy === 'R') return 'reinitialize'
  return meta.strategy
})
function display(value: unknown) {
  if (typeof value === 'boolean') return t(`settings.${value ? 'on' : 'off'}`)
  if (value === '' || value == null) return '—'
  return String(value)
}
</script>

<template>
  <div class="setting-field" :data-setting="field.path" :class="{ 'setting-wide': ['env', 'hostPorts', 'volumes'].includes(kind), 'is-dirty': dirty }">
    <div class="edit-label">
      <span class="field-label">{{ label }}</span>
      <NTag v-if="dirty && !meta?.readonly" size="small" type="warning" :bordered="false">{{ t('settings.unsaved') }}</NTag>
      <NTag v-if="strategy" size="small" :bordered="false">{{ t(`settings.strategy.${strategy}`) }}</NTag>
      <p v-if="field.descKey && te(field.descKey)" class="hint" v-html="t(field.descKey)" />
      <p v-if="kind === 'env'" class="hint">{{ t('settings.envHelp') }} <RouterLink :to="{ name: 'secrets' }">{{ t('nav.secrets') }}</RouterLink></p>
    </div>
    <div class="edit-stack" :aria-label="label" :aria-describedby="error ? errorID : undefined" role="group">
      <span v-if="meta?.readonly" class="mono setting-readonly">{{ display(value) }}</span>
      <template v-else-if="kind === 'template'">
        <NSelect :value="selectedTemplate?.id ?? null" :options="templateOptions" :disabled="disabled || !templateOptions.length" :status="error ? 'error' : undefined" :aria-label="label" :aria-invalid="!!error" :aria-describedby="error ? errorID : undefined" @update:value="write" />
        <details v-if="selectedTemplate" class="template-details">
          <summary>{{ t('settings.templateDetails') }}</summary>
          <dl class="setting-facts">
            <dt>{{ t('config.computer_image') }}</dt><dd class="mono">{{ selectedTemplate.image }}</dd>
            <dt>{{ t('settings.templateImageTag') }}</dt><dd class="mono">{{ selectedTemplate.version }}</dd>
            <template v-if="selectedTemplate.platform"><dt>{{ t('overview.engine_platform') }}</dt><dd>{{ selectedTemplate.platform }}</dd></template>
            <template v-for="service in selectedTemplate.ports" :key="service.service"><dt>{{ service.name }}</dt><dd>{{ service.container_port }} / {{ service.protocol.toUpperCase() }}</dd></template>
          </dl>
        </details>
        <p v-else-if="!templateOptions.length" class="hint">{{ t('settings.templateUnavailable') }}</p>
      </template>
      <NSwitch v-else-if="kind === 'switch'" class="edit-start" :value="value === true" :disabled="disabled" :aria-label="label" @update:value="write" />
      <NSelect v-else-if="kind === 'select'" :value="text || null" :options="options" :disabled="disabled" :status="error ? 'error' : undefined" :aria-label="label" :aria-invalid="!!error" :aria-describedby="error ? errorID : undefined" @update:value="write" />
      <NInputNumber v-else-if="kind === 'number'" :value="num" :disabled="disabled" :input-props="inputProps" :status="error ? 'error' : undefined" :show-button="false" @update:value="write" />
      <template v-else-if="kind === 'cpu'">
        <NSelect :value="cpuMode" :options="resourceOptions(['unlimited', 'custom'])" :disabled="disabled" :aria-label="label" :aria-invalid="!!error" :aria-describedby="error ? errorID : undefined" @update:value="changeCpuMode" />
        <NInputNumber v-if="cpuMode === 'custom'" :value="cpuCores(value)" :disabled="disabled" :input-props="inputProps" :status="error ? 'error' : undefined" :show-button="false" @update:value="v => v === 0 ? changeCpuMode('unlimited') : writeResource(v === null ? null : String(v))" />
      </template>
      <div v-else-if="kind === 'memory'" class="edit-row">
        <NInputNumber v-if="memoryUnit !== 'unlimited'" :value="memoryNumber" :disabled="disabled" :input-props="inputProps" :status="error ? 'error' : undefined" :show-button="false" @update:value="changeMemory" />
        <NSelect :value="memoryUnit" :options="['%', 'GiB', 'MiB'].map(value => ({ value, label: value })).concat([{ value: 'unlimited', label: t('settings.unlimited') }])" :disabled="disabled" :aria-label="`${label} · ${t('settings.unit')}`" :aria-invalid="!!error" :aria-describedby="error ? errorID : undefined" @update:value="changeMemoryUnit" />
      </div>
      <template v-else-if="kind === 'idle'">
        <NSelect :value="idleMode" :options="[{ value: 'never', label: t('settings.never') }, ...[3, 10, 30].map(n => ({ value: String(n), label: t('settings.minutes', { n }) })), { value: 'custom', label: t('settings.custom') }]" :disabled="disabled" :aria-label="label" :aria-invalid="!!error" :aria-describedby="error ? errorID : undefined" @update:value="changeIdleMode" />
        <div v-if="idleMode === 'custom'" class="edit-row">
          <NInputNumber :value="idleNumber" :disabled="disabled" :input-props="inputProps" :status="error ? 'error' : undefined" :show-button="false" @update:value="changeIdle" />
          <NSelect :value="idleUnit" :options="[{ value: 'm', label: t('settings.minuteUnit') }, { value: 'h', label: t('settings.hourUnit') }]" :disabled="disabled" :aria-label="`${label} · ${t('settings.unit')}`" @update:value="changeIdleUnit" />
        </div>
      </template>
      <div v-else-if="kind === 'duration'" class="edit-row">
        <NInputNumber :value="durationNumber" :disabled="disabled" :input-props="inputProps" :status="error ? 'error' : undefined" :show-button="false" :placeholder="field.min === undefined ? t('settings.useDefault') : ''" @update:value="durationChange" />
        <NSelect :value="durationUnit" :options="Object.keys(secondsByUnit).map(value => ({ value, label: value }))" :disabled="disabled" :aria-label="t('settings.unit')" @update:value="switchDuration" />
      </div>
      <template v-else-if="kind === 'bytes'">
        <label class="edit-row edit-start"><NSwitch :value="num === 0" :disabled="disabled" @update:value="v => write(v ? 0 : bytesByUnit[bytesUnit])" /> {{ t('settings.unlimited') }}</label>
        <div v-if="num !== 0" class="edit-row">
          <NInputNumber :value="num === null ? null : num / bytesByUnit[bytesUnit]" :disabled="disabled" :input-props="inputProps" :status="error ? 'error' : undefined" :show-button="false" @update:value="bytesChange" />
          <NSelect v-model:value="bytesUnit" :options="Object.keys(bytesByUnit).map(value => ({ value, label: value }))" :disabled="disabled" :aria-label="t('settings.unit')" />
        </div>
      </template>
      <OrderedRows v-else-if="kind === 'paths' || kind === 'list'" :value="list" :label="label" :disabled="disabled" :errors="errors" @update:value="write" />
      <template v-else-if="kind === 'hostPorts'">
        <div v-for="row in fixedPorts" :key="row.service" class="setting-row-card setting-row-grid">
          <strong>{{ row.name }}</strong>
          <label>{{ t('settings.hostPort') }}
            <NInputNumber :value="row.host" :disabled="disabled" :status="error ? 'error' : undefined" :show-button="false" :input-props="{ ...inputProps, 'aria-label': `${row.name} · ${t('settings.hostPort')}`, inputmode: 'numeric' }" @update:value="v => changeHostPort(row.service, v)" />
          </label>
          <div class="edit-stack fixed-port"><span class="hint">{{ t('settings.fixedContainerPort') }}</span><span>{{ row.container_port }} / {{ row.protocol.toUpperCase() }}</span></div>
        </div>
        <p v-if="!fixedPorts.length" class="hint">{{ t('settings.templateUnavailable') }}</p>
      </template>
      <template v-else-if="kind === 'volumes'">
        <div v-for="(row, i) in volumes" :key="i" class="setting-row-card">
          <div class="setting-row-grid">
            <label>{{ t('settings.hostPath') }} <NInput :value="row.host_path" :disabled="disabled" @update:value="v => volumePart(i, { host_path: v })" /></label>
            <label>{{ t('settings.containerPath') }} <NInput :value="row.container_path" :disabled="disabled" @update:value="v => volumePart(i, { container_path: v })" /></label>
            <label>{{ t('settings.mountMode') }}
              <NSelect :value="row.readonly ? 'ro' : 'rw'" :options="[{ value: 'ro', label: t('settings.strategy.M') }, { value: 'rw', label: t('settings.mountReadWrite') }]" :disabled="disabled" :aria-label="t('settings.mountMode')" @update:value="v => volumePart(i, { readonly: v === 'ro' })" />
            </label>
          </div>
          <small v-if="rowError(kind, value, i)" class="setting-error">{{ t(`settings.${rowError(kind, value, i)}`) }}</small>
          <NButton size="small" class="edit-start" :disabled="disabled" :aria-label="t('settings.removeRow', { n: i + 1 })" @click="write(volumes.filter((_, j) => i !== j))">{{ t('settings.remove') }}</NButton>
        </div>
        <NButton size="small" class="edit-start" :disabled="disabled" @click="write([...volumes, { host_path: '', container_path: '', readonly: true }])">{{ t('settings.addMount') }}</NButton>
      </template>
      <template v-else-if="kind === 'env'">
        <div v-for="(row, i) in rows" :key="i" class="setting-row-card">
          <div class="setting-row-grid env-grid">
            <label>{{ t('settings.key') }} <NInput :value="row.key" :disabled="disabled" @update:value="v => mapRow(i, { key: v })" /></label>
            <label>{{ t('settings.value') }} <NInput :value="row.value" :type="revealed.includes(i) ? 'text' : 'password'" :disabled="disabled" :input-props="{ autocomplete: 'off', spellcheck: false }" @update:value="v => mapRow(i, { value: v })" /></label>
            <NButton size="small" :aria-pressed="revealed.includes(i)" :disabled="disabled" @click="revealed = revealed.includes(i) ? revealed.filter(n => n !== i) : [...revealed, i]">{{ t(revealed.includes(i) ? 'settings.hide' : 'settings.show') }}</NButton>
          </div>
          <small v-if="rowError(kind, value, i)" class="setting-error">{{ t(`settings.${rowError(kind, value, i)}`) }}</small>
          <NButton size="small" class="edit-start" :disabled="disabled" :aria-label="t('settings.removeRow', { n: i + 1 })" @click="dropMap(i)">{{ t('settings.remove') }}</NButton>
        </div>
        <NButton size="small" class="edit-start" :disabled="disabled" @click="addMap">{{ t('settings.addRow') }}</NButton>
      </template>
      <NInput v-else :value="text" :disabled="disabled" :status="error ? 'error' : undefined" :input-props="inputProps" @update:value="write" />
      <small v-if="different" class="hint" :aria-label="t('settings.runtimeComparison')">
        <template v-if="!meta?.sensitive && ['number', 'text', 'switch', 'select', 'duration', 'bytes', 'cpu', 'memory', 'idle'].includes(kind)">{{ t('settings.runningValue', { value: display(runningValue) }) }} · {{ t('settings.savedValue', { value: display(savedValue) }) }}</template>
        <template v-else>{{ t('settings.valuesDiffer') }}</template>
      </small>
      <small v-else-if="rebasing" class="hint">
        {{ !meta?.sensitive && ['number', 'text', 'switch', 'select', 'duration', 'bytes', 'cpu', 'memory', 'idle'].includes(kind) ? t('settings.baselineValue', { value: display(savedValue) }) : t('settings.baselineMasked') }}
      </small>
      <small v-if="error" :id="errorID" class="setting-error" role="alert">{{ error }}</small>
    </div>
  </div>
</template>

<style scoped>
.template-details summary { cursor: pointer; }
.template-details .setting-facts { margin-top: var(--sp-2); }
.fixed-port { gap: var(--sp-1); }
</style>
