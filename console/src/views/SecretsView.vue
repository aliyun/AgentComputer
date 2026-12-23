<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { NInput, NModal, useMessage } from 'naive-ui'
import { useI18n } from 'vue-i18n'
import CopyField from '@/components/CopyField.vue'
import { api, ApiError } from '@/api/client'
import type { SecretInfo } from '@/api/types'
import { authed } from '@/stores/auth'
import { secretWritePending as saving, secretWriteRecovery as recovery } from '@/stores/secrets'

type Mode = 'detail' | 'create' | 'description' | 'rotate' | 'delete'
type WriteMode = Exclude<Mode, 'detail'>
const { t, locale } = useI18n()
const message = useMessage()
const items = ref<SecretInfo[] | null>(null)
const filter = ref('')
const loading = ref(false)
const reading = ref(false)
const verifying = ref(false)
const listError = ref('')
const issue = ref(recovery.value ? `secrets.${recovery.value.kind === 'unknown' ? 'unknown' : recovery.value.kind === 'conflict' ? 'conflict' : 'missing'}` : '')
const verificationNote = ref('')
const mode = ref<Mode | null>(null)
const selected = ref<SecretInfo | null>(null)
// Value is deliberately not part of any metadata, shared store or cached draft.
const value = ref('')
const name = ref('')
const description = ref('')
const confirmation = ref('')
const multiline = ref(false)
const revealed = ref(false)
const env = ref('API_KEY')
const exampleTab = ref<'cli' | 'python' | 'json'>('cli')
let revealTimer: ReturnType<typeof setTimeout> | undefined
let alive = true
let dialogEpoch = 0
const writeBlocked = computed(() => saving.value || !!recovery.value || !authed.value)
const visible = computed(() => {
  const q = filter.value.trim().toLowerCase()
  return (items.value ?? []).filter((item) =>
    item.name.toLowerCase().includes(q) || item.description.toLowerCase().includes(q),
  )
})
const title = computed(() => {
  if (mode.value === 'detail') return selected.value?.name ?? t('secrets.details')
  const key = { create: 'create', description: 'edit_description', rotate: 'rotate', delete: 'delete' }
  return t(`secrets.${key[mode.value as WriteMode] ?? 'details'}`)
})

function hideValue() {
  clearTimeout(revealTimer)
  revealed.value = false
}
function clearValue() {
  hideValue()
  value.value = ''
  multiline.value = false
}
function clearForm() {
  clearValue()
  name.value = ''
  description.value = ''
  confirmation.value = ''
}
function close() {
  dialogEpoch++
  clearForm()
  mode.value = null
  selected.value = null
}
function revealValue() {
  hideValue()
  revealed.value = true
  revealTimer = setTimeout(hideValue, 15000)
}
function pasteValue(event: ClipboardEvent) {
  const text = event.clipboardData?.getData('text/plain')
  if (!text || writeBlocked.value) return
  // Native inputs normalize pasted line breaks. Insert the clipboard text
  // directly into the local model, keeping whitespace and the final newline.
  event.preventDefault()
  const input = event.target as HTMLInputElement | HTMLTextAreaElement
  const start = input.selectionStart ?? value.value.length
  const end = input.selectionEnd ?? start
  value.value = value.value.slice(0, start) + text + value.value.slice(end)
  if (/[\r\n]/.test(value.value)) multiline.value = true
  hideValue()
}
function tabKey(event: KeyboardEvent) {
  const tabs = ['cli', 'python', 'json'] as const
  let index = tabs.indexOf(exampleTab.value)
  if (event.key === 'ArrowRight') index = (index + 1) % tabs.length
  else if (event.key === 'ArrowLeft') index = (index + tabs.length - 1) % tabs.length
  else if (event.key === 'Home') index = 0
  else if (event.key === 'End') index = tabs.length - 1
  else return
  event.preventDefault()
  exampleTab.value = tabs[index]!
  const parent = (event.currentTarget as HTMLElement).parentElement
  ;(parent?.querySelectorAll('button')[index] as HTMLButtonElement | undefined)?.focus()
}
watch(multiline, hideValue)
watch(authed, (ok) => {
  if (!ok) {
    close()
    items.value = null
  }
}, { flush: 'sync' })
function pageHidden() {
  if (document.hidden) hideValue()
}
function pageLeaving() { clearValue() }
document.addEventListener('visibilitychange', pageHidden)
window.addEventListener('pagehide', pageLeaving)
onBeforeUnmount(() => {
  alive = false
  close()
  document.removeEventListener('visibilitychange', pageHidden)
  window.removeEventListener('pagehide', pageLeaving)
})

function safeError(err: unknown, writing = false): string {
  if (!(err instanceof ApiError)) return writing ? 'secrets.unknown' : 'secrets.error'
  if (err.outcomeUnknown) return err.status === 503 ? 'secrets.unknown_unavailable' : 'secrets.unknown'
  switch (err.status) {
    case 400: return 'secrets.invalid'
    case 403: return 'secrets.forbidden'
    case 404: return 'secrets.missing'
    case 409: return err.errorType === 'secret_limit_exceeded' ? 'secrets.limit' : 'secrets.duplicate'
    case 412: return 'secrets.conflict'
    case 413: return 'secrets.too_large'
    case 503: return 'secrets.unavailable'
    default: return writing ? 'secrets.write_failed' : 'secrets.error'
  }
}
async function load() {
  if (loading.value || !authed.value) return
  loading.value = true
  listError.value = ''
  try {
    const data = await api.secrets()
    if (alive && authed.value) items.value = data.items.sort((a, b) => a.name.localeCompare(b.name))
  } catch (err) {
    if (alive && authed.value) {
      items.value = null
      listError.value = safeError(err)
    }
  } finally {
    if (alive) loading.value = false
  }
}
async function detail(item: SecretInfo) {
  if (reading.value || saving.value || verifying.value) return
  const epoch = ++dialogEpoch
  reading.value = true
  clearForm()
  if (!recovery.value) {
    issue.value = ''
    verificationNote.value = ''
  }
  try {
    const data = await api.secret(item.name)
    if (alive && authed.value && epoch === dialogEpoch) {
      selected.value = data
      mode.value = 'detail'
    }
  } catch (err) {
    if (alive && authed.value) issue.value = safeError(err)
  } finally {
    if (alive) reading.value = false
  }
}
function create() {
  if (writeBlocked.value || reading.value || loading.value) return
  close()
  issue.value = ''
  mode.value = 'create'
}
function edit(next: 'description' | 'rotate' | 'delete') {
  if (!selected.value || writeBlocked.value) return
  clearForm()
  issue.value = ''
  mode.value = next
  if (next === 'description') description.value = selected.value.description
}
function back() {
  clearForm()
  mode.value = 'detail'
}

// TextEncoder silently replaces lone surrogates instead of preserving input.
function validText(text: string): boolean {
  return !/[\uD800-\uDBFF](?![\uDC00-\uDFFF])|(?<![\uD800-\uDBFF])[\uDC00-\uDFFF]/u.test(text)
}
const nameValid = computed(() => /^[a-z][a-z0-9_-]{0,127}$/.test(name.value))
const valueValid = computed(() => validText(value.value) && !value.value.includes('\0') && value.value.length > 0 && new TextEncoder().encode(value.value).length <= 8192)
const descriptionValid = computed(() => validText(description.value) && new TextEncoder().encode(description.value).length <= 1024)
const formValid = computed(() => {
  if (mode.value === 'create') return nameValid.value && valueValid.value && descriptionValid.value
  if (mode.value === 'description') return descriptionValid.value
  if (mode.value === 'rotate') return valueValid.value
  if (mode.value === 'delete') return confirmation.value === selected.value?.name
  return false
})
const envValid = computed(() => /^[A-Za-z_][A-Za-z0-9_]{0,127}$/.test(env.value) && env.value !== 'PWD')
const examples = computed(() => {
  if (!selected.value || !envValid.value) return null
  const mapping = { [env.value]: selected.value.name }
  return {
    cli: `agc run --secret ${env.value}=${selected.value.name} 'python3 sync.py'`,
    python: `from agentcomputer import AgentComputer\n\nwith AgentComputer.from_env() as computer:\n    result = computer.shell.run(\n        "python3 sync.py",\n        secrets=${JSON.stringify(mapping)},\n        check=True,\n    )`,
    json: JSON.stringify({ command: 'python3 sync.py', secrets: mapping }, null, 2),
  }
})
function date(text: string) {
  const d = new Date(text)
  if (Number.isNaN(d.getTime())) return text
  return new Intl.DateTimeFormat(locale.value === 'zh' ? 'zh-CN' : 'en', {
    dateStyle: 'medium', timeStyle: 'short',
  }).format(d)
}

async function submit() {
  if (writeBlocked.value || !formValid.value || !mode.value || mode.value === 'detail') return
  const operation = mode.value
  const target = operation === 'create' ? name.value : selected.value!.name
  const etag = selected.value?.etag ?? ''
  const epoch = dialogEpoch
  saving.value = true
  issue.value = ''
  hideValue()
  try {
    let result: SecretInfo | null = null
    // Each method has a deliberately narrow DTO. Description cannot rotate.
    if (operation === 'create') result = await api.createSecret({ name: target, value: value.value, description: description.value })
    if (operation === 'description') result = await api.describeSecret(target, description.value, etag)
    if (operation === 'rotate') result = await api.rotateSecret(target, { value: value.value }, etag)
    if (operation === 'delete') await api.deleteSecret(target, etag)
    clearForm()
    if (!alive || !authed.value) return
    message.success(t(operation === 'create' ? 'secrets.created_success' : operation === 'delete' ? 'secrets.deleted_success' : 'secrets.saved'))
    if (epoch === dialogEpoch) {
      if (result) {
        selected.value = result
        mode.value = 'detail'
      } else close()
    }
    await load()
  } catch (err) {
    clearValue()
    const unknown = !(err instanceof ApiError) || err.outcomeUnknown
    if (unknown || (err instanceof ApiError && (err.status === 412 || err.status === 404))) {
      recovery.value = { kind: unknown ? 'unknown' : err instanceof ApiError && err.status === 412 ? 'conflict' : 'missing', name: target, checked: false }
    }
    if (!alive || !authed.value) return
    issue.value = safeError(err, true)
    if (recovery.value) {
      description.value = ''
      confirmation.value = ''
      if (epoch === dialogEpoch && selected.value) mode.value = 'detail'
    }
  } finally {
    clearValue()
    saving.value = false
  }
}

async function verify() {
  const pending = recovery.value
  if (!pending || verifying.value || saving.value) return
  verifying.value = true
  verificationNote.value = ''
  clearForm()
  let current: SecretInfo | null = null
  try {
    try {
      current = await api.secret(pending.name)
    } catch (err) {
      if (!(err instanceof ApiError && err.status === 404)) throw err
    }
    if (!alive || !authed.value || recovery.value !== pending) return
    pending.checked = true
    selected.value = current
    dialogEpoch++
    mode.value = current ? 'detail' : null
    verificationNote.value = current ? 'secrets.verified' : 'secrets.verified_missing'
    if (pending.kind !== 'unknown') {
      recovery.value = null
      issue.value = ''
    }
    await load()
  } catch (err) {
    if (alive && authed.value) {
      pending.checked = false
      verificationNote.value = 'secrets.verification_failed'
      if (err instanceof ApiError && err.status === 503) {
        issue.value = pending.kind === 'unknown' ? 'secrets.unknown_unavailable' : 'secrets.unavailable'
      }
    }
  } finally {
    if (alive) verifying.value = false
  }
}
watch(saving, (pending) => {
  if (alive && !pending) load()
})
watch(recovery, (pending) => {
  if (alive && pending) issue.value = `secrets.${pending.kind === 'unknown' ? 'unknown' : pending.kind === 'conflict' ? 'conflict' : 'missing'}`
}, { flush: 'sync' })
function acknowledge() {
  if (!recovery.value?.checked || verifying.value) return
  recovery.value = null
  issue.value = ''
  verificationNote.value = ''
  clearForm()
}
load()
</script>

<template>
  <div class="reveal secrets-page">
    <header class="page-head heading">
      <div>
        <h1>{{ t('secrets.title') }}</h1>
        <p>{{ t('secrets.desc') }}</p>
      </div>
      <button class="btn btn-primary" type="button" :disabled="writeBlocked || reading || loading" @click="create">
        {{ t('secrets.create') }}
      </button>
    </header>

    <p v-if="saving && !mode" class="notice" role="status">{{ t('secrets.saving') }} {{ t('secrets.pending') }}</p>

    <div v-if="issue || verificationNote" class="notice" :class="{ warning: recovery }" role="status" aria-live="polite">
      <p v-if="issue">{{ t(issue) }}</p>
      <template v-if="recovery">
        <p class="mono">{{ recovery.name }}</p>
        <p v-if="recovery.kind === 'unknown'">{{ t('secrets.verify_caveat') }}</p>
        <div class="actions">
          <button class="btn" type="button" :disabled="verifying || saving" @click="verify">
            {{ verifying ? t('secrets.loading') : t(recovery.kind === 'unknown' ? 'secrets.verify' : 'secrets.reload') }}
          </button>
          <button v-if="recovery.kind === 'unknown' && recovery.checked" class="btn" type="button" :disabled="verifying" @click="acknowledge">
            {{ t('secrets.acknowledge') }}
          </button>
        </div>
      </template>
      <p v-if="verificationNote">{{ t(verificationNote) }}</p>
    </div>

    <div class="bar">
      <NInput v-model:value="filter" size="small" clearable :placeholder="t('secrets.search')" :input-props="{ 'aria-label': t('secrets.search') }" class="filter" />
      <span v-if="items" class="count mono">{{ t('secrets.count', { count: items.length }) }}</span>
      <button class="btn btn-sm refresh" type="button" :disabled="loading || saving" @click="load">{{ t('secrets.refresh') }}</button>
    </div>

    <section class="panel records" :aria-busy="loading">
      <p v-if="loading" class="empty" role="status">{{ t('secrets.loading') }}</p>
      <div v-else-if="listError" class="empty error" role="alert">
        <p>{{ t(listError) }}</p>
        <button class="btn" type="button" @click="load">{{ t('secrets.refresh') }}</button>
      </div>
      <div v-else-if="items && !items.length" class="empty">
        <h2>{{ t('secrets.empty') }}</h2>
        <p>{{ t('secrets.empty_desc') }}</p>
        <button class="btn btn-primary" type="button" :disabled="writeBlocked" @click="create">{{ t('secrets.create') }}</button>
      </div>
      <p v-else-if="!visible.length" class="empty">{{ t('secrets.no_match') }}</p>
      <div v-else class="table-scroll">
        <table class="grid-table">
          <thead><tr>
            <th>{{ t('secrets.name') }}</th>
            <th>{{ t('secrets.description') }}</th>
            <th>{{ t('secrets.version') }}</th>
            <th>{{ t('secrets.created') }}</th>
            <th>{{ t('secrets.updated') }}</th>
            <th>{{ t('secrets.actions') }}</th>
          </tr></thead>
          <tbody>
            <tr v-for="item in visible" :key="item.id" :class="{ selected: selected?.id === item.id }">
              <td class="mono record-name">{{ item.name }}</td>
              <td class="record-description"><span :title="item.description">{{ item.description || t('secrets.no_description') }}</span></td>
              <td class="mono">{{ item.version }}</td>
              <td class="record-date"><time :datetime="item.created_at" :title="item.created_at">{{ date(item.created_at) }}</time></td>
              <td class="record-date"><time :datetime="item.updated_at" :title="item.updated_at">{{ date(item.updated_at) }}</time></td>
              <td><button class="btn btn-sm" type="button" :disabled="reading || saving || verifying" :aria-label="`${t('secrets.details')}: ${item.name}`" @click="detail(item)">{{ t('secrets.details') }}</button></td>
            </tr>
          </tbody>
        </table>
      </div>
    </section>
    <p class="boundary">{{ t('secrets.output_warning') }}</p>
    <p class="boundary">{{ t('secrets.transport_warning') }}</p>

    <NModal :show="mode !== null" preset="card" :title="title" :style="{ width: 'min(680px, calc(100vw - 32px))', maxHeight: 'calc(100dvh - 48px)', overflowY: 'auto' }" class="secret-modal" role="dialog" aria-modal="true" :aria-label="title" :auto-focus="true" :mask-closable="true" @update:show="(show: boolean) => { if (!show) close() }" @close="close">
      <div v-if="issue" class="notice" :class="{ warning: recovery }" role="alert">
        <p>{{ t(issue) }}</p>
        <template v-if="recovery">
          <p v-if="recovery.kind === 'unknown'">{{ t('secrets.verify_caveat') }}</p>
          <div class="actions">
            <button class="btn" type="button" :disabled="verifying || saving" @click="verify">{{ verifying ? t('secrets.loading') : t(recovery.kind === 'unknown' ? 'secrets.verify' : 'secrets.reload') }}</button>
            <button v-if="recovery.kind === 'unknown' && recovery.checked" class="btn" type="button" :disabled="verifying" @click="acknowledge">{{ t('secrets.acknowledge') }}</button>
          </div>
          <p v-if="verificationNote">{{ t(verificationNote) }}</p>
        </template>
      </div>
      <template v-if="mode === 'detail' && selected">
        <span class="badge badge-idle plain">{{ t('secrets.metadata_only') }}</span>
        <p class="boundary">{{ t('secrets.value_boundary') }}</p>
        <CopyField :label="t('secrets.name')" :value="selected.name" />
        <dl class="metadata">
          <div><dt>ID</dt><dd class="mono">{{ selected.id }}</dd></div>
          <div><dt>{{ t('secrets.description') }}</dt><dd class="description">{{ selected.description || t('secrets.no_description') }}</dd></div>
          <div><dt>{{ t('secrets.version') }}</dt><dd class="mono">{{ selected.version }}</dd></div>
          <div><dt>{{ t('secrets.created') }}</dt><dd><time :datetime="selected.created_at">{{ selected.created_at }}</time></dd></div>
          <div><dt>{{ t('secrets.updated') }}</dt><dd><time :datetime="selected.updated_at">{{ selected.updated_at }}</time></dd></div>
          <div><dt>ETag</dt><dd class="mono">{{ selected.etag }}</dd></div>
        </dl>
        <div class="actions detail-actions">
          <button class="btn" type="button" :disabled="writeBlocked" @click="edit('description')">{{ t('secrets.edit_description') }}</button>
          <button class="btn" type="button" :disabled="writeBlocked" @click="edit('rotate')">{{ t('secrets.rotate') }}</button>
          <button class="btn btn-danger" type="button" :disabled="writeBlocked" @click="edit('delete')">{{ t('secrets.delete') }}</button>
        </div>
        <section class="examples">
          <h2>{{ t('secrets.examples') }}</h2>
          <label class="field-label" for="secret-env">{{ t('secrets.env') }}</label>
          <NInput v-model:value="env" size="small" :input-props="{ id: 'secret-env', spellcheck: false, autocomplete: 'off', 'aria-describedby': 'secret-env-help' }" />
          <p id="secret-env-help" class="boundary">{{ t(envValid ? 'secrets.env_hint' : 'secrets.invalid_env') }}</p>
          <div class="tabs" role="tablist" :aria-label="t('secrets.examples')">
            <button v-for="tab in (['cli', 'python', 'json'] as const)" :id="`secret-tab-${tab}`" :key="tab" type="button" role="tab" :aria-selected="exampleTab === tab" :tabindex="exampleTab === tab ? 0 : -1" aria-controls="secret-example" :class="{ on: exampleTab === tab }" @keydown="tabKey" @click="exampleTab = tab">{{ tab === 'cli' ? 'CLI' : tab === 'python' ? 'Python' : 'JSON' }}</button>
          </div>
          <div v-if="examples" id="secret-example" role="tabpanel" :aria-labelledby="`secret-tab-${exampleTab}`">
            <CopyField :label="exampleTab === 'cli' ? 'CLI' : exampleTab === 'python' ? 'Python' : 'JSON'" :value="examples[exampleTab]" block />
          </div>
          <p class="boundary">{{ t('secrets.example_hint') }}</p>
          <p class="boundary">{{ t('secrets.output_warning') }}</p>
        </section>
        <div class="actions footer"><button class="btn" type="button" @click="close">{{ t('secrets.close') }}</button></div>
      </template>
      <form v-else autocomplete="off" @submit.prevent="submit">
        <p v-if="selected" class="mono form-name">{{ selected.name }}</p>
        <div v-if="mode === 'create'" class="form-field">
          <label class="field-label" for="secret-name">{{ t('secrets.name') }}</label>
          <NInput v-model:value="name" :disabled="writeBlocked" :input-props="{ id: 'secret-name', spellcheck: false, autocomplete: 'off', 'aria-describedby': 'secret-name-help', 'aria-invalid': !!name && !nameValid }" />
          <p id="secret-name-help" class="boundary" :class="{ error: name && !nameValid }">{{ t(name && !nameValid ? 'secrets.invalid_name' : 'secrets.name_hint') }}</p>
        </div>
        <template v-if="mode === 'create' || mode === 'rotate'">
          <p v-if="mode === 'rotate'" class="notice">{{ t('secrets.rotate_desc') }}</p>
          <div class="form-field">
            <label class="field-label" for="secret-value">{{ t('secrets.value') }}</label>
            <div class="value-options">
              <label><input v-model="multiline" type="checkbox" :disabled="writeBlocked || /[\r\n]/.test(value)" /> {{ t('secrets.multiline') }}</label>
              <button v-if="revealed" class="btn btn-sm" type="button" :disabled="writeBlocked" :aria-pressed="true" @click="hideValue">{{ t('secrets.hide') }}</button>
              <button v-else class="btn btn-sm" type="button" :disabled="writeBlocked" :aria-pressed="false" @click="revealValue">{{ t('secrets.reveal') }}</button>
            </div>
            <NInput v-model:value="value" :disabled="writeBlocked" :type="multiline ? 'textarea' : revealed ? 'text' : 'password'" :show-password-toggle="false" :autosize="multiline ? { minRows: 4, maxRows: 10 } : undefined" :class="{ 'masked-multiline': multiline && !revealed }" :input-props="{ id: 'secret-value', autocomplete: 'new-password', spellcheck: false, autocapitalize: 'off', autocorrect: 'off', 'aria-describedby': 'secret-value-help', 'aria-invalid': !!value && !valueValid }" @paste="pasteValue" @blur="hideValue" />
            <p id="secret-value-help" class="boundary" :class="{ error: value && !valueValid }">{{ t(value && !valueValid ? 'secrets.invalid_value' : 'secrets.value_hint') }}</p>
            <p class="boundary">{{ t('secrets.local_only') }}</p>
          </div>
        </template>
        <div v-if="mode === 'create' || mode === 'description'" class="form-field">
          <label class="field-label" for="secret-description">{{ t('secrets.description') }}</label>
          <NInput v-model:value="description" type="textarea" :disabled="writeBlocked" :autosize="{ minRows: 3, maxRows: 6 }" :input-props="{ id: 'secret-description', 'aria-describedby': 'secret-description-help', 'aria-invalid': !descriptionValid }" />
          <p id="secret-description-help" class="boundary" :class="{ error: !descriptionValid }">{{ t(descriptionValid ? 'secrets.description_hint' : 'secrets.invalid_description') }}</p>
          <button v-if="mode === 'description'" class="btn btn-sm" type="button" :disabled="writeBlocked || !description" @click="description = ''">{{ t('secrets.clear_description') }}</button>
        </div>
        <template v-if="mode === 'delete'">
          <p class="notice warning">{{ t('secrets.delete_desc') }}</p>
          <label class="field-label" for="secret-confirmation">{{ t('secrets.confirm_name') }}</label>
          <NInput v-model:value="confirmation" :disabled="writeBlocked" :input-props="{ id: 'secret-confirmation', autocomplete: 'off', spellcheck: false }" />
        </template>
        <p v-if="saving" class="boundary" role="status">{{ t('secrets.pending') }}</p>
        <div class="actions footer">
          <button class="btn" :class="mode === 'delete' ? 'btn-danger' : 'btn-primary'" type="submit" :disabled="writeBlocked || !formValid">{{ saving ? t('secrets.saving') : t(mode === 'create' ? 'secrets.create' : mode === 'description' ? 'secrets.save' : mode === 'rotate' ? 'secrets.rotate' : 'secrets.delete') }}</button>
          <button class="btn" type="button" @click="close">{{ t('secrets.cancel') }}</button>
          <button v-if="selected && !saving" class="btn" type="button" @click="back">{{ t('secrets.back') }}</button>
        </div>
      </form>
    </NModal>
  </div>
</template>

<style scoped>
.heading, .bar, .actions, .value-options { display: flex; align-items: center; gap: var(--sp-3); }
.heading { justify-content: space-between; align-items: flex-start; gap: var(--sp-5); }
.heading > .btn { flex-shrink: 0; margin-top: var(--sp-1); }
.bar { margin-bottom: var(--sp-4); }
.filter { max-width: 320px; }
.count { color: var(--ink-muted); font-size: 11.5px; white-space: nowrap; }
.refresh { margin-left: auto; flex-shrink: 0; }
.records { overflow: hidden; }
.table-scroll { overflow-x: auto; }
.grid-table { min-width: 760px; }
.grid-table th:first-child, .grid-table td:first-child { padding-left: var(--sp-5); }
.grid-table th:last-child, .grid-table td:last-child { padding-right: var(--sp-5); }
.record-name { max-width: 240px; overflow-wrap: anywhere; font-size: 12px; }
.record-description { min-width: 150px; max-width: 290px; white-space: pre-wrap; overflow-wrap: anywhere; }
.record-description span { display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; }
.record-date { color: var(--ink-muted); font-size: 12px; min-width: 130px; }
.selected { background: var(--accent-soft); box-shadow: inset 2px 0 var(--accent); }
.empty h2 { color: var(--ink); font-size: 16px; }
.empty p { margin-top: var(--sp-2); }
.boundary { color: var(--ink-muted); font-size: 12px; margin: var(--sp-2) 0; }
.secrets-page > .boundary { max-width: 90ch; margin-top: var(--sp-4); }
.notice { padding: var(--sp-3) var(--sp-4); margin: 0 0 var(--sp-4); border: 1px solid var(--rule-strong); border-radius: var(--radius); background: var(--surface-sunk); font-size: 13px; overflow-wrap: anywhere; }
.notice p { margin: 0 0 var(--sp-2); }
.notice p:last-child { margin-bottom: 0; }
.notice.warning { color: var(--warn); border-color: color-mix(in srgb, var(--warn) 35%, var(--rule)); background: var(--warn-soft); }
.error { color: var(--danger); }
.actions { flex-wrap: wrap; }
.metadata { margin: var(--sp-4) 0; font-size: 12px; }
.metadata > div { display: grid; grid-template-columns: 110px minmax(0, 1fr); gap: var(--sp-3); padding: var(--sp-2) 0; border-bottom: 1px solid var(--rule); }
.metadata dt { color: var(--ink-muted); }
.metadata dd { margin: 0; overflow-wrap: anywhere; }
.description { white-space: pre-wrap; }
.detail-actions { margin-bottom: var(--sp-5); }
.examples { border-top: 1px solid var(--rule); padding-top: var(--sp-4); }
.examples h2 { font-size: 14px; margin-bottom: var(--sp-4); }
.tabs { display: flex; gap: var(--sp-1); border-bottom: 1px solid var(--rule); margin: var(--sp-4) 0 var(--sp-3); flex-wrap: wrap; }
.tabs button { border: none; border-bottom: 2px solid transparent; background: none; padding: var(--sp-2) var(--sp-3); font: inherit; font-size: 12px; color: var(--ink-muted); cursor: pointer; }
.tabs button.on { border-bottom-color: var(--accent); color: var(--ink); font-weight: 500; }
.tabs button:focus-visible { outline: 2px solid var(--accent); outline-offset: 1px; }
.form-field { margin-bottom: var(--sp-5); }
.form-name { overflow-wrap: anywhere; margin-top: 0; }
.value-options { justify-content: space-between; flex-wrap: wrap; margin-bottom: var(--sp-2); font-size: 12px; color: var(--ink-muted); }
.value-options label { display: flex; align-items: center; gap: var(--sp-1); }
.value-options input { accent-color: var(--accent); }
/* No replacement mask string is ever put in the model or submitted. The real
   local textarea value remains editable while its glyphs are visually masked. */
.masked-multiline :deep(textarea) { -webkit-text-security: disc; }
@supports not (-webkit-text-security: disc) {
  .masked-multiline :deep(textarea) { color: transparent; caret-color: var(--ink); }
  .masked-multiline :deep(textarea)::selection { color: transparent; background: var(--accent-soft); }
}
.footer { border-top: 1px solid var(--rule); padding-top: var(--sp-4); margin-top: var(--sp-4); }
@media (max-width: 600px) {
  .heading { flex-direction: column; gap: var(--sp-3); }
  .bar { flex-wrap: wrap; }
  .filter { max-width: none; flex-basis: 100%; }
  .metadata > div { grid-template-columns: 85px minmax(0, 1fr); }
}
</style>
