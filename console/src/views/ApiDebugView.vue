<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { NAlert, NButton, NCheckbox, NInput, NInputNumber, NSelect, NUpload } from 'naive-ui'
import type { SelectGroupOption, UploadFileInfo } from 'naive-ui'
import { useI18n } from 'vue-i18n'
import CopyField from '@/components/CopyField.vue'
import OrderedRows from '@/components/OrderedRows.vue'
import { ApiError, api, restRequest } from '@/api/client'
import type { ExecutionFeatures } from '@/api/types'
import {
  debugEndpoints, findEndpoint,
  type DebugEndpoint, type DebugValues, type FieldValue,
} from '@/api/debugCatalog'
import { bodyOf, defaultValues, readBody, requestPath } from '@/api/debugForm'
import { toAgc, toCurl, toPython, type ClientSnippet, type DebugForm } from '@/api/debugSnippets'
import { authed } from '@/stores/auth'

const { t } = useI18n({
  useScope: 'local',
  messages: {
    en: { debugLocal: {
      unknown: 'Capability unknown',
      unknownHint: 'Some capabilities are unknown. Manual debugging is allowed, but availability has not been confirmed.',
      tokenFailed: 'Could not load the Token. Check your connection and retry.',
      featuresFailed: 'Could not load capabilities. Availability is unknown.',
      languagesFailed: 'Could not load languages. You can still enter a language manually.',
      secretsFailed: 'Could not load Secrets. This does not mean that no Secrets are saved.',
      secretsPending: 'Secret names have not been loaded yet.',
      retry: 'Retry',
      staleResult: 'Previous request result: the form, file or body has changed. This response does not describe the current request.',
    } },
    zh: { debugLocal: {
      unknown: '能力未知',
      unknownHint: '部分能力未知，尚未确认可用性；仍可手动调试。',
      tokenFailed: '无法加载 Token，请检查网络后重试。',
      featuresFailed: '能力加载失败，可用性未知。',
      languagesFailed: '语言列表加载失败，仍可手动填写语言。',
      secretsFailed: 'Secret 加载失败，不代表没有保存 Secret。',
      secretsPending: '尚未加载 Secret 名称。',
      retry: '重试',
      staleResult: '旧请求结果：表单、文件或请求体已更改，此响应不对应当前请求。',
    } },
  },
})
let alive = true
const readKinds = ['features', 'languages', 'secrets'] as const
type ReadKind = (typeof readKinds)[number]
const readStates = ref<Record<ReadKind, 'unknown' | 'loading' | 'ready' | 'failed'>>({
  features: 'unknown', languages: 'unknown', secrets: 'unknown',
})
const readErrors = computed(() => readKinds.filter(kind => readStates.value[kind] === 'failed'))
const noSecrets = computed(() => readStates.value.secrets === 'ready' && secretNames.value.length === 0)

// Commands, sources and variable values can hold credentials, so every piece of
// state on this page lives in the component and is dropped on unmount.
const token = ref('')
const features = ref<ExecutionFeatures>()
const languages = ref<string[]>([])
const secretNames = ref<string[]>([])
const loading = ref(true)
const loadError = ref('')

// Undefined means unknown, not enabled. Unknown capabilities allow manual testing.
function enabled(feature?: string): boolean | undefined {
  if (!feature) return true
  const value = features.value?.features?.[feature]?.enabled
  return typeof value === 'boolean' ? value : undefined
}
function disabledKey(feature?: string): string {
  return `debug.disabled.${feature}`
}

const endpointId = ref(debugEndpoints[0].id)
const endpoint = computed(() => findEndpoint(endpointId.value))
const endpointUnavailable = computed(() => enabled(endpoint.value.feature) === false)
const capabilityUnknown = computed(() => [endpoint.value.feature, ...endpoint.value.fields.map(field => field.feature)]
  .some(feature => enabled(feature) === undefined))
const values = ref<DebugValues>(defaultValues(endpoint.value))
const fileList = ref<UploadFileInfo[]>([])
const uploadFile = computed(() => fileList.value[0]?.file)
const visibleFields = computed(() => endpoint.value.fields.filter(field => enabled(field.feature) !== false))
const selectKinds = new Set(['occurrences', 'encoding', 'language', 'file', 'boolean'])

const endpointOptions = computed<SelectGroupOption[]>(() => (['exec', 'query', 'file'] as const).map((group): SelectGroupOption => ({
  type: 'group', key: group, label: t(`debug.group.${group}`),
  children: debugEndpoints.filter(entry => entry.group === group).map(entry => ({
    value: entry.id,
    label: `${entry.method} ${entry.path}${enabled(entry.feature) === true ? '' : ` · ${t(enabled(entry.feature) === false ? disabledKey(entry.feature) : 'debugLocal.unknown')}`}`,
    disabled: enabled(entry.feature) === false,
  })),
})))

const hideToken = ref(false)

function set(key: string, value: FieldValue) { values.value[key] = value }
const text = (key: string) => String(values.value[key] ?? '')
const number = (key: string) => values.value[key] as number || null
const list = (key: string) => values.value[key] as string[]

type Pair = [string, string]
const pairs = (key: string) => Object.entries((values.value[key] ?? {}) as Record<string, string>)
function editPairs(key: string, next: Pair[]) { set(key, Object.fromEntries(next)) }
function renamePair(key: string, index: number, name: string) {
  editPairs(key, pairs(key).map(([k, value], i) => [i === index ? name : k, value]))
}
function setPairValue(key: string, index: number, value: string) {
  editPairs(key, pairs(key).map(([k, old], i) => [k, i === index ? value : old]))
}
function removePair(key: string, index: number) {
  editPairs(key, pairs(key).filter((_, i) => i !== index))
}
const addPair = (key: string) => editPairs(key, [...pairs(key), ['', '']])

const secretOptions = computed(() => secretNames.value.map(name => ({ label: name, value: name })))
const languageOptions = computed(() => [...new Set([...languages.value, text('language')].filter(Boolean))].map(value => ({ label: value, value })))
const encodingOptions = computed(() => [
  { label: t('debug.encodingAuto'), value: '' }, { label: 'utf-8', value: 'utf-8' }, { label: 'base64', value: 'base64' },
])
const occurrenceOptions = computed(() => [
  { label: t('debug.occurrences.omitted'), value: 'omitted' },
  { label: t('debug.occurrences.all'), value: 'all' },
  { label: t('debug.occurrences.first'), value: 'first' },
])
function occurrence(key: string) {
  const value = values.value[key]
  return value === true ? 'all' : value === false ? 'first' : 'omitted'
}
function setOccurrence(key: string, choice: string) {
  set(key, choice === 'all' ? true : choice === 'first' ? false : '')
}

// The form is the single source of truth. The JSON body is regenerated from it,
// and edited JSON is applied back once it parses.
const hasBody = computed(() => endpoint.value.method === 'POST' && !endpoint.value.upload)
const bodyText = ref('')
const bodyState = ref<'synced' | 'unknown' | 'invalid'>('synced')
const unknownKeys = ref<string[]>([])
let applyingBody = false
watch(values, () => {
  if (applyingBody) return
  bodyText.value = JSON.stringify(bodyOf(endpoint.value, values.value), null, 2)
  bodyState.value = 'synced'
  unknownKeys.value = []
}, { deep: true, flush: 'sync' })

function resetBody() {
  bodyText.value = JSON.stringify(bodyOf(endpoint.value, values.value), null, 2)
  bodyState.value = 'synced'
  unknownKeys.value = []
}
resetBody()

function editBody(value: string) {
  bodyText.value = value
  const edit = readBody(endpoint.value, value)
  if (edit.state !== 'synced') {
    bodyState.value = edit.state
    unknownKeys.value = edit.state === 'unknown' ? edit.keys : []
    return
  }
  applyingBody = true
  values.value = edit.values
  applyingBody = false
  bodyState.value = 'synced'
  unknownKeys.value = []
}

const form = computed<DebugForm>(() => ({ endpoint: endpointId.value, values: values.value, hasFile: !!uploadFile.value }))
const snippetOptions = computed(() => ({ origin: window.location.origin, token: token.value, maskToken: hideToken.value }))
const bodyUsable = computed(() => bodyState.value !== 'invalid')
const curl = computed(() => toCurl(form.value, {
  ...snippetOptions.value, rawBody: bodyState.value === 'synced' ? undefined : bodyText.value,
}))
// Cache request data so changing the mask cannot reveal an old Token.
const lastValidForm = ref<DebugForm>()
watch([form, bodyUsable], () => {
  if (alive && authed.value && bodyUsable.value) lastValidForm.value = JSON.parse(JSON.stringify(form.value))
}, { deep: true, immediate: true, flush: 'sync' })
const exampleForm = computed(() => bodyUsable.value ? form.value : lastValidForm.value)
const agc = computed(() => exampleForm.value && toAgc(exampleForm.value, snippetOptions.value))
const python = computed(() => exampleForm.value && toPython(exampleForm.value))
const clientExamples = computed(() => [
  { kind: 'agc', snippet: agc.value },
  { kind: 'python', snippet: python.value },
])
function snippetNote(snippet: Extract<ClientSnippet, { unavailable: string }>): string {
  return t(snippet.unavailable, snippet.field ? { field: snippet.field } : {})
}

interface RequestInfo { method: string; path: string }
interface DebugResult extends RequestInfo {
  revision: number
  status: number
  duration: number
  exec?: { stdout: string; stderr: string; exitCode: number }
  text: string
  truncated: boolean
  saved?: { name: string; bytes: number }
}
const SHOWN_LIMIT = 256 * 1024
const result = ref<DebugResult>()
const requestError = ref('')
const running = ref(false)
let controller: AbortController | undefined
let requestId = 0
const requestInfo = ref<RequestInfo>()
const revision = ref(0)
watch([values, fileList, bodyText], () => { revision.value++ }, { deep: true, flush: 'sync' })
const resultStale = computed(() => !!result.value && result.value.revision !== revision.value)
// An edited body is sent as typed, so the server's answer to it can be seen.
const canSend = computed(() => authed.value && !running.value && !!token.value && !endpointUnavailable.value
  && !(endpoint.value.upload && !uploadFile.value))
const statusClass = (status: number) => status < 400 ? 'badge-ok' : status < 500 ? 'badge-warn' : 'badge-danger'

function show(body: string, target: DebugEndpoint): Pick<DebugResult, 'text' | 'truncated' | 'exec'> {
  let exec: DebugResult['exec']
  let text = body
  try {
    const data = JSON.parse(body)
    if (target.group === 'exec' && data && typeof data === 'object' && typeof data.exit_code === 'number') {
      exec = { stdout: String(data.stdout ?? ''), stderr: String(data.stderr ?? ''), exitCode: data.exit_code }
    }
    text = JSON.stringify(data, null, 2)
  } catch {
    // Not JSON, such as a proxy's plain-text error: shown as it arrived.
  }
  return { exec, text: text.slice(0, SHOWN_LIMIT), truncated: text.length > SHOWN_LIMIT }
}

function save(blob: Blob, path: string) {
  const name = path.split('/').filter(Boolean).pop() || 'download'
  const url = URL.createObjectURL(blob)
  const link = document.createElement('a')
  link.href = url
  link.download = name
  document.body.appendChild(link)
  link.click()
  link.remove()
  URL.revokeObjectURL(url)
  return name
}

// Aborting stops waiting, not the remote operation.
function waitFor<T>(pending: Promise<T>, signal: AbortSignal): Promise<T> {
  return new Promise((resolve, reject) => {
    const abort = () => reject(new DOMException('Stopped waiting', 'AbortError'))
    signal.addEventListener('abort', abort, { once: true })
    pending.then(resolve, reject).finally(() => signal.removeEventListener('abort', abort))
    if (signal.aborted) abort()
  })
}
function invalidateRequest() {
  requestId++
  controller?.abort()
  controller = undefined
  running.value = false
}
async function send() {
  const target = endpoint.value
  if (!alive || !canSend.value) return
  const body = bodyText.value
  const path = requestPath(target, values.value)
  const downloadPath = text('path')
  const file = uploadFile.value
  const sentRevision = revision.value
  const info = { method: target.method, path }
  requestInfo.value = info
  running.value = true
  requestError.value = ''
  result.value = undefined
  const id = ++requestId
  const current = new AbortController()
  controller = current
  const isCurrent = () => alive && authed.value && id === requestId
  const started = performance.now()
  try {
    let pending: Promise<Response>
    if (target.upload) {
      const data = new FormData()
      data.append('file', file!)
      pending = restRequest(token.value, 'POST', path, { formData: data, signal: current.signal })
    } else if (target.method === 'POST') {
      pending = restRequest(token.value, 'POST', path, { body, signal: current.signal })
    } else {
      pending = restRequest(target.anonymous ? null : token.value, 'GET', path, { signal: current.signal })
    }
    const res = await waitFor(pending, current.signal)
    if (!isCurrent()) return
    if (target.download && res.ok) {
      const blob = await waitFor(res.blob(), current.signal)
      if (!isCurrent()) return
      result.value = { ...info, revision: sentRevision, status: res.status, duration: Math.round(performance.now() - started), text: '', truncated: false,
        saved: { name: save(blob, downloadPath), bytes: blob.size } }
    } else {
      const responseBody = await waitFor(res.text(), current.signal)
      if (!isCurrent()) return
      result.value = { ...info, revision: sentRevision, status: res.status, duration: Math.round(performance.now() - started), ...show(responseBody, target) }
    }
  } catch {
    if (isCurrent()) requestError.value = current.signal.aborted ? 'debug.cancelled' : 'debug.network'
  } finally {
    if (isCurrent()) {
      controller = undefined
      running.value = false
    }
  }
}
function cancel() {
  if (!running.value) return
  invalidateRequest()
  requestError.value = 'debug.cancelled'
}

watch(endpointId, () => {
  invalidateRequest()
  values.value = defaultValues(endpoint.value)
  fileList.value = []
  resetBody()
  result.value = undefined
  requestInfo.value = undefined
  requestError.value = ''
}, { flush: 'sync' })

let loadId = 0
let loadController: AbortController | undefined
const readIds: Record<ReadKind, number> = { features: 0, languages: 0, secrets: 0 }
const readControllers: Partial<Record<ReadKind, AbortController>> = {}
function invalidateReads() {
  loadId++
  loadController?.abort()
  loadController = undefined
  for (const kind of readKinds) {
    readIds[kind]++
    readControllers[kind]?.abort()
    delete readControllers[kind]
  }
}
async function loadRead(kind: ReadKind) {
  if (!alive || !authed.value || !token.value) return
  const id = ++readIds[kind]
  readControllers[kind]?.abort()
  const current = new AbortController()
  readControllers[kind] = current
  const generation = loadId
  const isCurrent = () => alive && authed.value && generation === loadId && id === readIds[kind]
  readStates.value[kind] = 'loading'
  if (kind === 'features') features.value = undefined
  if (kind === 'languages') languages.value = []
  if (kind === 'secrets') secretNames.value = []
  try {
    if (kind === 'features') {
      const data = await waitFor(api.executionFeatures(token.value), current.signal)
      if (!data || typeof data.features !== 'object' || !data.features || Array.isArray(data.features)) throw new Error('Invalid capabilities')
      if (isCurrent()) features.value = data
    } else if (kind === 'languages') {
      const data = await waitFor(api.executionLanguages(token.value), current.signal)
      if (data.languages !== null && (!Array.isArray(data.languages) || !data.languages.every(language => typeof language === 'string'))) throw new Error('Invalid languages')
      if (isCurrent()) languages.value = data.languages ?? []
    } else {
      const data = await waitFor(api.secrets(), current.signal)
      if (isCurrent()) secretNames.value = data.items.map(item => item.name)
    }
    if (isCurrent()) readStates.value[kind] = 'ready'
  } catch {
    if (isCurrent()) readStates.value[kind] = 'failed'
  } finally {
    if (isCurrent()) delete readControllers[kind]
  }
}
async function load() {
  if (!alive || !authed.value) return
  invalidateReads()
  const id = loadId
  const current = new AbortController()
  loadController = current
  const isCurrent = () => alive && authed.value && id === loadId
  loading.value = true
  loadError.value = ''
  token.value = ''
  try {
    const overview = await waitFor(api.overview(current.signal), current.signal)
    if (!isCurrent()) return
    if (typeof overview.token !== 'string' || !overview.token) throw new Error('Invalid Token')
    token.value = overview.token
    await Promise.all(readKinds.map(loadRead))
  } catch (err) {
    if (isCurrent() && !(err instanceof ApiError && err.unauthorized)) loadError.value = 'debugLocal.tokenFailed'
  } finally {
    if (isCurrent()) {
      loading.value = false
      loadController = undefined
    }
  }
}
watch(authed, ok => {
  if (ok) return
  invalidateRequest()
  invalidateReads()
  loading.value = false
  loadError.value = ''
  values.value = {}
  fileList.value = []
  token.value = ''
  features.value = undefined
  languages.value = []
  secretNames.value = []
  for (const kind of readKinds) readStates.value[kind] = 'unknown'
  bodyText.value = ''
  lastValidForm.value = undefined
  result.value = undefined
  requestInfo.value = undefined
  requestError.value = ''
}, { flush: 'sync' })
onBeforeUnmount(() => {
  alive = false
  invalidateRequest()
  invalidateReads()
  token.value = ''
  lastValidForm.value = undefined
})
load()
</script>

<template>
  <div class="reveal debug-page">
    <header class="page-head">
      <h1>{{ t('nav.apiDebug') }}</h1>
      <p>{{ t('debug.desc') }}</p>
    </header>

    <p v-if="loading" class="hint" role="status">{{ t('debug.loading') }}</p>
    <div v-if="loadError" class="notice warning" role="alert">
      <p>{{ t(loadError) }}</p>
      <button class="btn" type="button" :disabled="loading || !authed" @click="load">{{ t('debugLocal.retry') }}</button>
    </div>
    <div v-for="kind in readErrors" :key="kind" class="notice warning" role="alert">
      <p>{{ t(`debugLocal.${kind}Failed`) }}</p>
      <button class="btn" type="button" :disabled="!token || !authed" @click="loadRead(kind)">{{ t('debugLocal.retry') }}</button>
    </div>

    <div class="debug-layout">
      <div class="debug-work">
        <section class="panel">
          <header class="panel-head">
            <h2>{{ t('debug.request') }}</h2>
            <span class="mono request-path">{{ endpoint.method }} {{ endpoint.path }}</span>
          </header>
          <div class="panel-body edit-stack">
            <div class="form-field">
              <span class="field-label">{{ t('debug.endpointLabel') }}</span>
              <NSelect v-model:value="endpointId" :options="endpointOptions" :aria-label="t('debug.endpointLabel')" />
            </div>
            <p class="hint">
              {{ t(endpoint.desc) }}<template v-if="endpointUnavailable"> · {{ t(disabledKey(endpoint.feature)) }}</template>
            </p>
            <NAlert v-if="endpointUnavailable" type="warning">{{ t(disabledKey(endpoint.feature)) }}</NAlert>
            <NAlert v-else-if="capabilityUnknown" type="warning">{{ t('debugLocal.unknownHint') }}</NAlert>

            <div v-for="field in visibleFields" :key="field.key" class="form-field">
              <!-- NSelect gives its aria-label to the control; the others take a label. -->
              <component :is="selectKinds.has(field.kind) ? 'span' : 'label'" class="field-label" :for="selectKinds.has(field.kind) ? undefined : `debug-${field.key}`">{{ field.key }}<span v-if="field.required" class="required" aria-hidden="true">*</span></component>
              <NInput
                v-if="field.kind === 'text' || field.kind === 'code'"
                :value="text(field.key)"
                :type="field.kind === 'code' ? 'textarea' : 'text'"
                :autosize="field.kind === 'code' ? { minRows: 3, maxRows: 12 } : undefined"
                class="mono-input"
                :input-props="{ id: `debug-${field.key}`, spellcheck: false, autocomplete: 'off', autocapitalize: 'off' }"
                @update:value="set(field.key, $event)"
              />
              <NInputNumber
                v-else-if="field.kind === 'number'"
                :value="number(field.key)"
                :show-button="false"
                :clearable="true"
                :min="0"
                :input-props="{ id: `debug-${field.key}` }"
                @update:value="set(field.key, $event ?? 0)"
              />
              <NCheckbox
                v-else-if="field.kind === 'boolean'"
                :checked="values[field.key] === true"
                @update:checked="set(field.key, $event)"
              >{{ t(`debug.flag.${field.key}`) }}</NCheckbox>
              <NSelect
                v-else-if="field.kind === 'occurrences'"
                :value="occurrence(field.key)"
                :options="occurrenceOptions"
                :aria-label="field.key"
                @update:value="setOccurrence(field.key, $event)"
              />
              <NSelect
                v-else-if="field.kind === 'encoding'"
                :value="text(field.key)"
                :options="encodingOptions"
                :aria-label="field.key"
                @update:value="set(field.key, $event)"
              />
              <NSelect
                v-else-if="field.kind === 'language'"
                :value="text(field.key)"
                :options="languageOptions"
                filterable
                tag
                :aria-label="field.key"
                @update:value="set(field.key, $event)"
              />
              <NUpload v-else-if="field.kind === 'file'" v-model:file-list="fileList" :max="1" :default-upload="false">
                {{ t('debug.chooseFile') }}
              </NUpload>
              <OrderedRows
                v-else-if="field.kind === 'paths'"
                :value="list(field.key)"
                :label="field.key"
                @update:value="set(field.key, $event)"
              />
              <div v-else class="edit-stack" role="group" :aria-label="field.key">
                <div v-for="(pair, index) in pairs(field.key)" :key="index" class="edit-row">
                  <NInput
                    :value="pair[0]"
                    class="pair-name"
                    :placeholder="t('debug.namePlaceholder')"
                    :input-props="{ spellcheck: false, autocomplete: 'off', 'aria-label': t('debug.namePlaceholder') }"
                    @update:value="renamePair(field.key, index, $event)"
                  />
                  <NSelect
                    v-if="field.kind === 'secrets'"
                    :value="pair[1] || null"
                    :options="secretOptions"
                    :placeholder="t('debug.secretPlaceholder')"
                    @update:value="setPairValue(field.key, index, $event)"
                  />
                  <NInput
                    v-else
                    :value="pair[1]"
                    :placeholder="t('debug.valuePlaceholder')"
                    :input-props="{ spellcheck: false, autocomplete: 'off', 'aria-label': t('debug.valuePlaceholder') }"
                    @update:value="setPairValue(field.key, index, $event)"
                  />
                  <button class="btn btn-sm" type="button" :aria-label="t('debug.remove')" @click="removePair(field.key, index)">×</button>
                </div>
                <NButton
                  class="edit-start"
                  size="small"
                  :disabled="field.kind === 'secrets' && !secretNames.length"
                  @click="addPair(field.key)"
                >{{ t(field.kind === 'secrets' ? 'debug.addSecret' : 'debug.addEnv') }}</NButton>
                <template v-if="field.kind === 'secrets'">
                  <p v-if="noSecrets" class="hint">{{ t('debug.noSecrets') }}</p>
                  <p v-else-if="readStates.secrets === 'failed'" class="hint">{{ t('debugLocal.secretsFailed') }}</p>
                  <p v-else-if="readStates.secrets !== 'ready'" class="hint" role="status">{{ t('debugLocal.secretsPending') }}</p>
                </template>
              </div>
              <p v-if="field.hint" class="hint">{{ t(field.hint) }}</p>
            </div>
          </div>
          <div class="panel-body edit-stack request-body">
            <template v-if="hasBody">
              <label class="field-label" for="debug-body">{{ t('debug.body') }}</label>
              <NInput
                :value="bodyText"
                type="textarea"
                class="mono-input"
                :autosize="{ minRows: 3, maxRows: 16 }"
                :status="bodyState === 'synced' ? undefined : 'warning'"
                :input-props="{ id: 'debug-body', spellcheck: false, autocomplete: 'off' }"
                @update:value="editBody"
              />
              <p v-if="bodyState === 'invalid'" class="setting-error" role="alert">{{ t('debug.bodyInvalid') }}</p>
              <p v-else-if="bodyState === 'unknown'" class="setting-error" role="status">{{ t('debug.bodyUnknown', { keys: unknownKeys.join(', ') }) }}</p>
              <p v-else class="hint">{{ t('debug.bodyHint') }}</p>
            </template>
            <p v-else class="hint">{{ t(endpoint.upload ? 'debug.uploadHint' : 'debug.noBody') }}</p>
            <p class="notice">{{ t('debug.audit') }}</p>
            <div class="edit-actions">
              <NButton type="primary" :disabled="!canSend" :loading="running" @click="send">{{ t('debug.send') }}</NButton>
              <NButton v-if="running" @click="cancel">{{ t('common.cancel') }}</NButton>
            </div>
          </div>
        </section>

        <section v-if="result || requestError" class="panel">
          <header class="panel-head">
            <h2>{{ t('debug.response') }}</h2>
            <span v-if="requestInfo" class="mono request-path">{{ requestInfo.method }} {{ requestInfo.path }}</span>
            <template v-if="result">
              <span class="badge plain" :class="statusClass(result.status)">{{ result.status }}</span>
              <span class="hint">{{ t('debug.ms', { ms: result.duration }) }}</span>
            </template>
          </header>
          <div class="panel-body edit-stack">
            <p v-if="requestError" class="notice warning" role="alert">{{ t(requestError) }}</p>
            <template v-if="result">
              <p v-if="resultStale" class="notice warning" role="status">{{ t('debugLocal.staleResult') }}</p>
              <template v-if="result.exec">
                <p class="hint">{{ t('debug.exitHint') }}</p>
                <div>
                  <span class="field-label">{{ t('debug.exitCode') }}</span>
                  <span class="badge plain" :class="result.exec.exitCode === 0 ? 'badge-ok' : 'badge-warn'">{{ result.exec.exitCode }}</span>
                </div>
                <div>
                  <span class="field-label">{{ t('debug.stdout') }}</span>
                  <pre class="well out">{{ result.exec.stdout || '—' }}</pre>
                </div>
                <div>
                  <span class="field-label">{{ t('debug.stderr') }}</span>
                  <pre class="well out">{{ result.exec.stderr || '—' }}</pre>
                </div>
              </template>
              <p v-else-if="result.saved">{{ t('debug.saved', result.saved) }}</p>
              <template v-else>
                <p v-if="result.truncated" class="hint">{{ t('debug.truncated', { count: SHOWN_LIMIT }) }}</p>
                <pre class="well out">{{ result.text || '—' }}</pre>
              </template>
            </template>
          </div>
        </section>
      </div>

      <section class="panel debug-examples">
        <header class="panel-head examples-head">
          <h2>{{ t('debug.examples') }}</h2>
          <label class="token-toggle"><input v-model="hideToken" type="checkbox" /> {{ t('debug.hideToken') }}</label>
        </header>
        <div class="panel-body example-list">
          <div class="edit-stack snippet">
            <CopyField :value="curl" :label="t('debug.tab.curl')" block />
            <p class="hint">{{ t(hideToken ? 'debug.tokenHidden' : 'debug.tokenReal') }}</p>
          </div>
          <p v-if="!bodyUsable" class="notice warning" role="status">{{ t('debug.stale') }}</p>
          <div v-for="{ kind, snippet } in clientExamples" :key="kind" class="edit-stack snippet">
            <template v-if="snippet && 'text' in snippet">
              <CopyField :value="snippet.text" :label="t(`debug.tab.${kind}`)" block />
              <template v-if="snippet.exports.length">
                <p class="hint">{{ t('debug.exports') }}</p>
                <pre class="well mono exports">{{ snippet.exports.join('\n') }}</pre>
                <p class="hint">{{ t('debug.shell') }}</p>
              </template>
            </template>
            <template v-else>
              <h3 class="field-label">{{ t(`debug.tab.${kind}`) }}</h3>
              <p v-if="snippet && 'unavailable' in snippet" class="empty">{{ snippetNote(snippet) }}</p>
            </template>
          </div>
        </div>
      </section>
    </div>
  </div>
</template>

<style scoped>
.debug-page { container-type: inline-size; }
.debug-page, .debug-layout, .debug-work, .example-list {
  display: grid;
  gap: var(--sp-4);
  grid-template-columns: minmax(0, 1fr);
  align-items: start;
}
@container (min-width: 52rem) {
  .debug-layout { grid-template-columns: minmax(0, 3fr) minmax(0, 2fr); }
}
.debug-page .edit-stack > * { min-width: 0; }
.debug-page > .hint, .example-list > .notice { margin: 0; }
.form-field { display: grid; gap: var(--sp-2); min-width: 0; }
.required { margin-inline-start: var(--sp-1); color: var(--accent); }
.pair-name { flex: 0 1 200px !important; }
.request-path { min-width: 0; overflow-wrap: anywhere; }
.request-body { border-top: 1px solid var(--rule); }
.examples-head { justify-content: space-between; }
.token-toggle { display: flex; align-items: center; gap: var(--sp-2); color: var(--ink-muted); font-size: 12px; cursor: pointer; }
.token-toggle input { accent-color: var(--accent); }
.snippet:not(:first-child) { padding-top: var(--sp-4); border-top: 1px solid var(--rule); }
.snippet .field-label { margin: 0; }
.debug-examples :deep(.copy-field .value.block) {
  max-height: none;
  overflow: visible;
  white-space: pre-wrap;
  overflow-wrap: anywhere;
}
.exports { margin: 0; padding: var(--sp-3); font-size: 12px; line-height: 1.6; white-space: pre-wrap; overflow-wrap: anywhere; }
.notice { padding: var(--sp-3) var(--sp-4); border: 1px solid var(--rule-strong); border-radius: var(--radius); background: var(--surface-sunk); color: var(--ink-muted); font-size: 13px; overflow-wrap: anywhere; }
.notice.warning { color: var(--warn); border-color: color-mix(in srgb, var(--warn) 35%, var(--rule)); background: var(--warn-soft); }
.out { max-height: 420px; margin: 0; padding: var(--sp-3); font-family: var(--font-mono); font-size: 12px; line-height: 1.6; white-space: pre-wrap; overflow-wrap: anywhere; overflow: auto; }
.edit-stack > .hint { margin: 0; }
.mono-input :deep(.n-input__input-el), .mono-input :deep(.n-input__textarea-el) { font-family: var(--font-mono); font-size: 12px; }
</style>
