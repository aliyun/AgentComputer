<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import type RFB from '@novnc/novnc'
import { api } from '@/api/client'

const props = defineProps<{
  containerId: string
  status?: string
}>()
const emit = defineEmits<{ refresh: [] }>()
const { t, te } = useI18n()

type ConnectionState = 'idle' | 'connecting' | 'connected' | 'disconnected' | 'failed'
const state = ref<ConnectionState>('idle')
const viewport = ref<HTMLDivElement | null>(null)
const disconnectButton = ref<HTMLButtonElement | null>(null)
const waking = ref(false)
const wakeError = ref<string | null>(null)
const connectionError = ref<string | null>(null)
const hiddenDisconnect = ref(false)
const pageHidden = ref(document.hidden)
const running = computed(() => props.status === 'running')
const frozen = computed(() => props.status === 'frozen')
const busy = computed(() => state.value === 'connecting' || state.value === 'connected')
const canConnect = computed(() => running.value && !busy.value && !waking.value && !pageHidden.value)
const containerLabel = computed(() => {
  if (!props.status) return t('overview.desktop.missing')
  const key = `overview.container_states.${props.status}`
  return te(key) ? t(key) : props.status
})

let mounted = false
let generation = 0
let client: RFB | null = null
let connectTimeout: number | undefined
let removeClientListeners: (() => void) | null = null

function clearConnectTimeout() {
  window.clearTimeout(connectTimeout)
  connectTimeout = undefined
}

function finish(next: ConnectionState, error: string | null = null, notify = true, closeClient = true) {
  const hadAttempt = busy.value || client !== null
  generation++
  clearConnectTimeout()
  removeClientListeners?.()
  removeClientListeners = null
  const previous = client
  client = null
  if (closeClient) previous?.disconnect()
  state.value = next
  connectionError.value = error
  if (notify && hadAttempt) emit('refresh')
}

async function connect() {
  if (!mounted || !canConnect.value || !viewport.value || document.hidden) return
  const attempt = ++generation
  state.value = 'connecting'
  connectionError.value = null
  wakeError.value = null
  hiddenDisconnect.value = false
  const isCurrent = () => mounted && generation === attempt
  connectTimeout = window.setTimeout(() => {
    if (isCurrent()) finish('failed', 'overview.desktop.timeout')
  }, 20_000)

  try {
    // The package exports RFB directly. Only an explicit click loads the client.
    const { default: RFBClient } = await import('@novnc/novnc')
    if (!isCurrent()) return
    if (!running.value || document.hidden || !viewport.value) {
      hiddenDisconnect.value = document.hidden
      finish('disconnected')
      return
    }
    const url = new URL(`/admin/api/containers/${encodeURIComponent(props.containerId)}/desktop`, window.location.href)
    url.protocol = window.location.protocol === 'https:' ? 'wss:' : 'ws:'
    const rfb = new RFBClient(viewport.value, url.href)
    client = rfb
    rfb.scaleViewport = true
    rfb.resizeSession = false
    rfb.background = 'var(--surface-sunk)'

    const onConnect = () => {
      if (!isCurrent()) return
      clearConnectTimeout()
      state.value = 'connected'
    }
    const onDisconnect = (event: CustomEvent<{ clean: boolean }>) => {
      if (!isCurrent()) return
      const failed = state.value === 'connecting' || !event.detail.clean
      // RFB has already released its socket, input handlers and ResizeObserver.
      finish(failed ? 'failed' : 'disconnected', failed ? 'overview.desktop.connection_failed' : null, true, false)
    }
    const onCredentialsRequired = () => {
      if (isCurrent()) finish('failed', 'overview.desktop.credentials_required')
    }
    const onSecurityFailure = () => {
      if (isCurrent()) finish('failed', 'overview.desktop.security_failed')
    }
    rfb.addEventListener('connect', onConnect)
    rfb.addEventListener('disconnect', onDisconnect)
    rfb.addEventListener('credentialsrequired', onCredentialsRequired)
    rfb.addEventListener('securityfailure', onSecurityFailure)
    removeClientListeners = () => {
      rfb.removeEventListener('connect', onConnect)
      rfb.removeEventListener('disconnect', onDisconnect)
      rfb.removeEventListener('credentialsrequired', onCredentialsRequired)
      rfb.removeEventListener('securityfailure', onSecurityFailure)
    }
  } catch {
    if (isCurrent()) finish('failed', 'overview.desktop.connection_failed')
  }
}

function disconnect() {
  hiddenDisconnect.value = false
  finish('disconnected')
}

async function wake() {
  if (!mounted || !frozen.value || waking.value || document.hidden) return
  const id = props.containerId
  waking.value = true
  wakeError.value = null
  try {
    await api.wakeContainer(id)
  } catch (error) {
    if (mounted && props.containerId === id) {
      wakeError.value = error instanceof Error ? error.message : t('common.error')
    }
  } finally {
    if (mounted && props.containerId === id) {
      waking.value = false
      // A successful wake never opens a WebSocket. The refreshed status enables Connect.
      emit('refresh')
    }
  }
}

function onVisibilityChange() {
  pageHidden.value = document.hidden
  if (document.hidden && busy.value) {
    hiddenDisconnect.value = true
    finish('disconnected')
  }
}

function focusDesktop() {
  if (state.value === 'connected') client?.focus({ preventScroll: true })
}

function releaseKeyboard(event: KeyboardEvent) {
  if (state.value !== 'connected' || !event.shiftKey || event.key !== 'Escape') return
  event.preventDefault()
  event.stopImmediatePropagation()
  client?.blur()
  disconnectButton.value?.focus()
}

watch(() => [props.containerId, props.status] as const, ([id, status], [previousId]) => {
  if (id !== previousId) {
    finish('idle')
    waking.value = false
    wakeError.value = null
    hiddenDisconnect.value = false
  } else if (status !== 'running') {
    finish('idle')
  }
}, { flush: 'sync' })

onMounted(() => {
  mounted = true
  document.addEventListener('visibilitychange', onVisibilityChange)
})
onBeforeUnmount(() => {
  mounted = false
  document.removeEventListener('visibilitychange', onVisibilityChange)
  finish('disconnected', null, false)
})
</script>

<template>
  <section
    class="desktop"
    :aria-label="t('overview.desktop.region', { id: containerId.slice(0, 12) })"
    @keydown.capture="releaseKeyboard"
  >
    <header class="desktop-head">
      <h3>{{ t('overview.desktop.title') }}</h3>
      <span v-if="busy" class="connection-status" :class="{ live: state === 'connected' }" role="status">
        {{ t(`overview.desktop.states.${state}`) }}
      </span>
      <button v-if="busy" ref="disconnectButton" type="button" class="btn btn-sm" @click="disconnect">
        {{ t('overview.desktop.disconnect') }}
      </button>
    </header>
    <div class="desktop-screen" :aria-busy="state === 'connecting' || waking">
      <div
        ref="viewport"
        class="desktop-viewport"
        role="group"
        :aria-label="t('overview.desktop.viewport')"
        :tabindex="state === 'connected' ? 0 : -1"
        :inert="state !== 'connected'"
        @focus.self="focusDesktop"
      />
      <div v-if="state !== 'connected'" class="desktop-placeholder">
        <svg class="desktop-icon" viewBox="0 0 48 48" fill="none" aria-hidden="true">
          <rect x="5" y="8" width="38" height="26" rx="1" />
          <path d="M17 41h14M24 34v7" />
        </svg>
        <div class="desktop-copy" aria-live="polite">
          <strong v-if="!running">{{ containerLabel }}</strong>
          <strong v-else-if="state !== 'connecting'">{{ t(`overview.desktop.states.${state}`) }}</strong>
          <p v-if="connectionError" class="desktop-error" role="alert">{{ t(connectionError) }}</p>
          <p v-else-if="frozen">{{ t('overview.desktop.frozen_hint') }}</p>
          <p v-else-if="!running">{{ t('overview.desktop.unavailable') }}</p>
          <p v-else-if="hiddenDisconnect && state !== 'connecting'">{{ t('overview.desktop.hidden') }}</p>
          <p v-if="wakeError" class="desktop-error" role="alert">{{ t('overview.desktop.wake_failed', { message: wakeError }) }}</p>
        </div>
        <button v-if="frozen" type="button" class="btn btn-primary" :disabled="waking || pageHidden" @click="wake">
          {{ t(waking ? 'overview.desktop.waking' : 'overview.desktop.wake') }}
        </button>
        <button v-else-if="running && state !== 'connecting'" type="button" class="btn btn-primary" :disabled="!canConnect" @click="connect">
          {{ t(state === 'idle' ? 'overview.desktop.connect' : 'overview.desktop.reconnect') }}
        </button>
      </div>
    </div>
  </section>
</template>

<style scoped>
.desktop {
  overflow: hidden;
  border: 1px solid var(--rule);
  border-radius: var(--radius-lg);
  color: var(--ink);
}

.desktop-head {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: var(--sp-3);
  min-height: 44px;
  padding: var(--sp-2) var(--sp-4);
  border-bottom: 1px solid var(--rule);
  background: var(--surface-raised);
}

.desktop-head h3 {
  margin-right: auto;
  font-size: 12px;
  font-weight: 500;
}

.connection-status {
  color: var(--ink-muted);
  font-family: var(--font-mono);
  font-size: 11px;
}

.connection-status.live {
  color: var(--accent);
}

.desktop-screen {
  position: relative;
  height: clamp(320px, 48vw, 620px);
  background: var(--surface-sunk);
}

.desktop-viewport,
.desktop-placeholder {
  position: absolute;
  inset: 0;
}

.desktop-viewport:focus-visible {
  outline: 2px solid var(--accent);
  outline-offset: -2px;
}

.desktop-placeholder {
  display: flex;
  align-items: center;
  justify-content: center;
  flex-direction: column;
  gap: var(--sp-4);
  padding: var(--sp-5);
  overflow-y: auto;
  background: var(--surface-sunk);
  text-align: center;
}

.desktop-icon {
  flex-shrink: 0;
  width: 48px;
  height: 48px;
  stroke: var(--ink-faint);
  stroke-width: 1.25;
}

.desktop-copy {
  max-width: 48ch;
  font-size: 13px;
  overflow-wrap: anywhere;
}

.desktop-copy strong {
  font-weight: 500;
}

.desktop-copy p {
  margin: var(--sp-2) 0 0;
  color: var(--ink-muted);
  font-size: 12px;
}

.desktop-copy .desktop-error {
  color: var(--danger);
}

@media (max-width: 600px) {
  .desktop-screen {
    height: clamp(280px, 70vw, 420px);
  }
}
</style>
