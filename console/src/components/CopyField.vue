<script setup lang="ts">
import { onUnmounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'

const props = defineProps<{
  label: string
  value: string
  /** Renders the value in a scrollable block rather than one line. */
  block?: boolean
  /** Masks the value until revealed. For the auth token. */
  secret?: boolean
}>()

const { t } = useI18n({
  useScope: 'local',
  messages: {
    en: { copyFailed: 'Copy failed. Try again, or select the value and copy it manually.' },
    zh: { copyFailed: '复制失败。请重试，或选中内容手动复制。' },
  },
})
const copied = ref(false)
const copying = ref(false)
const copyError = ref(false)
const revealed = ref(false)
let timer: number | undefined
let request = 0
let alive = true

function resetCopy() {
  request++
  clearTimeout(timer)
  timer = undefined
  copied.value = false
  copying.value = false
  copyError.value = false
}

watch(() => props.value, () => {
  resetCopy()
  revealed.value = false
}, { flush: 'sync' })
onUnmounted(() => {
  alive = false
  resetCopy()
})

function fallbackCopy(value: string) {
  // Clipboard access needs a secure context; LAN HTTP consoles need a fallback.
  const focused = document.activeElement
  const ta = document.createElement('textarea')
  ta.value = value
  ta.style.position = 'fixed'
  ta.style.opacity = '0'
  ta.setAttribute('aria-hidden', 'true')
  try {
    document.body.appendChild(ta)
    ta.select()
    if (!document.execCommand('copy')) throw new Error('Copy was not confirmed')
  } finally {
    ta.remove()
    if (focused instanceof HTMLElement) focused.focus({ preventScroll: true })
  }
}

async function copy() {
  if (!alive || copying.value) return
  resetCopy()
  const id = request
  const value = props.value
  const current = () => alive && id === request && value === props.value
  copying.value = true
  try {
    try {
      await navigator.clipboard.writeText(value)
    } catch {
      if (!current()) return
      fallbackCopy(value)
    }
    if (!current()) return
    copied.value = true
    timer = window.setTimeout(() => {
      copied.value = false
      timer = undefined
    }, 1600)
  } catch {
    if (current()) copyError.value = true
  } finally {
    if (current()) copying.value = false
  }
}
</script>

<template>
  <div class="copy-field">
    <div class="head">
      <span class="field-label">{{ label }}</span>
      <div class="actions">
        <button
          v-if="secret"
          type="button"
          class="link"
          :aria-pressed="revealed"
          :aria-label="`${revealed ? t('settings.hide') : t('settings.show')}: ${label}`"
          @click="revealed = !revealed"
        >
          {{ revealed ? t('settings.hide') : t('settings.show') }}
        </button>
        <button type="button" class="link" :disabled="copying" :aria-label="`${t('common.copy')}: ${label}`" @click="copy">
          <span role="status" aria-live="polite">{{ copied ? t('common.copied') : t('common.copy') }}</span>
        </button>
      </div>
    </div>
    <p v-if="copyError" class="copy-error" role="alert">{{ t('copyFailed') }}</p>
    <pre v-if="block" class="well value block" tabindex="0">{{ secret && !revealed ? '•'.repeat(Math.min(value.length, 48)) : value }}</pre>
    <div v-else class="well value line" tabindex="0">
      {{ secret && !revealed ? '•'.repeat(Math.min(value.length, 48)) : value }}
    </div>
  </div>
</template>

<style scoped>
.copy-field {
  display: grid;
  gap: var(--sp-2);
  min-width: 0;
}

.head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: var(--sp-1) var(--sp-3);
  min-width: 0;
}

.head .field-label {
  margin: 0;
  overflow-wrap: anywhere;
}

.actions {
  display: flex;
  flex-wrap: wrap;
  gap: var(--sp-1);
  min-width: 0;
}

.link {
  min-height: var(--control-height-sm);
  padding: var(--sp-1) var(--sp-2);
  border: 1px solid var(--rule);
  border-radius: var(--radius);
  background: var(--surface-raised);
  color: var(--ink-muted);
  font-family: var(--font-sans);
  font-size: 12px;
  font-weight: 500;
  line-height: 1.5;
  cursor: pointer;
  transition: background 0.12s, border-color 0.12s, color 0.12s;
}

.link:hover,
.link[aria-pressed='true'] {
  border-color: color-mix(in srgb, var(--accent) 30%, var(--rule));
  background: var(--accent-soft);
  color: var(--accent);
}

.link:disabled {
  cursor: wait;
  opacity: 0.6;
}

.copy-error {
  margin: 0;
  color: var(--danger);
  font-size: 13px;
  line-height: 1.5;
}

.link:focus-visible,
.value:focus-visible {
  outline: 2px solid var(--accent);
  outline-offset: 3px;
}

.value {
  max-width: 100%;
  padding: var(--sp-3);
  color: var(--ink);
  font-family: var(--font-mono);
  font-size: 13px;
  line-height: 1.65;
}

.line {
  overflow-x: auto;
  white-space: nowrap;
}

.block {
  max-height: 240px;
  margin: 0;
  overflow: auto;
  tab-size: 2;
}

@media (max-width: 420px) {
  .head {
    align-items: flex-start;
  }

  .actions {
    margin-inline-start: auto;
  }

  .value {
    font-size: 12px;
  }
}
</style>
