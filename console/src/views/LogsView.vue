<script setup lang="ts">
import { onUnmounted, ref } from 'vue'
import { NSwitch } from 'naive-ui'
import { useI18n } from 'vue-i18n'
import LogViewer from '@/components/LogViewer.vue'
import { api } from '@/api/client'
import type { LogType } from '@/api/types'

const { t } = useI18n({
  useScope: 'local',
  messages: {
    en: {
      loadFailed: 'Could not load logs. Retry to get the current output.',
      staleLogs: 'Previously loaded logs are shown below and may be out of date.',
      followPaused: 'Automatic refresh is paused until a retry succeeds.',
    },
    zh: {
      loadFailed: '无法加载日志。请重试以获取当前输出。',
      staleLogs: '下方保留的是之前加载的日志，可能已经过期。',
      followPaused: '自动刷新已暂停，重试成功后恢复。',
    },
  },
})

const tabs: { key: LogType; label: string }[] = [
  { key: 'service', label: 'logs.service' },
  { key: 'audit', label: 'logs.audit' },
]

const active = ref<LogType>('service')
const lines = ref<string[]>([])
const loading = ref(false)
const loaded = ref(false)
const error = ref(false)
const follow = ref(false)

let timer: number | undefined
let request = 0
let alive = true

function clearPoll() {
  clearTimeout(timer)
  timer = undefined
}

function schedulePoll() {
  clearPoll()
  if (alive && follow.value && !loading.value && !error.value) {
    // Wait after completion, rather than overlapping slow requests on an interval.
    timer = window.setTimeout(() => {
      timer = undefined
      void load()
    }, 5000)
  }
}

onUnmounted(() => {
  alive = false
  request++
  clearPoll()
})

async function load() {
  if (!alive || loading.value) return
  clearPoll()
  const id = ++request
  const type = active.value
  const current = () => alive && id === request && type === active.value
  loading.value = true
  try {
    const data = await api.logs(type)
    if (!current()) return
    lines.value = data.lines
    loaded.value = true
    error.value = false
  } catch {
    // Keep the last successful output, with an inline error rather than repeated toasts.
    if (current()) error.value = true
  } finally {
    if (current()) {
      loading.value = false
      schedulePoll()
    }
  }
}

function select(type: LogType) {
  if (!alive || active.value === type) return
  request++
  clearPoll()
  active.value = type
  lines.value = []
  loaded.value = false
  error.value = false
  loading.value = false
  void load()
}

function setFollow(on: boolean) {
  follow.value = on
  schedulePoll()
}

void load()
</script>

<template>
  <div class="reveal">
    <header class="page-head">
      <h1>{{ t('logs.title') }}</h1>
      <p>{{ t('logs.hint') }}</p>
    </header>

    <div class="panel">
      <div class="panel-head bar">
        <div class="tabs" role="tablist">
          <button
            v-for="tab in tabs"
            :key="tab.key"
            type="button"
            role="tab"
            :aria-selected="active === tab.key"
            :class="{ on: active === tab.key }"
            @click="select(tab.key)"
          >
            {{ t(tab.label) }}
          </button>
        </div>

        <div class="right">
          <label class="follow">
            <NSwitch size="small" :value="follow" @update:value="setFollow" />
            <span>{{ t('logs.follow') }}</span>
          </label>
          <button type="button" class="btn btn-sm" :disabled="loading" @click="load">
            {{ t('logs.refresh') }}
          </button>
        </div>
      </div>

      <div :aria-busy="loading">
        <p v-if="loading" class="log-status" role="status">{{ t('common.loading') }}</p>
        <div v-if="error" class="log-error" role="alert">
          <p>{{ t('loadFailed') }}</p>
          <p v-if="loaded && lines.length">{{ t('staleLogs') }}</p>
          <p v-if="follow">{{ t('followPaused') }}</p>
          <button type="button" class="btn btn-sm" :disabled="loading" @click="load">
            {{ t('common.retry') }}
          </button>
        </div>
        <LogViewer v-if="loaded && (lines.length > 0 || !error)" :lines="lines" />
      </div>
    </div>
  </div>
</template>

<style scoped>
.log-status,
.log-error {
  margin: 0;
  padding: var(--sp-3) var(--sp-4);
  font-size: 13px;
  line-height: 1.6;
}

.log-status {
  color: var(--ink-muted);
}

.log-error {
  background: var(--danger-soft);
  color: var(--danger);
}

.log-error p {
  margin: 0 0 var(--sp-2);
}

.bar {
  align-items: center;
  justify-content: space-between;
  gap: var(--sp-3);
  flex-wrap: wrap;
  padding: var(--sp-3) var(--sp-4);
}

.tabs {
  display: flex;
  gap: var(--sp-1);
  padding: var(--sp-1);
  border: 1px solid var(--rule);
  border-radius: var(--radius);
  background: var(--surface-sunk);
}

.tabs button {
  padding: var(--sp-2) var(--sp-3);
  border: 1px solid transparent;
  border-radius: var(--radius);
  background: transparent;
  color: var(--ink-muted);
  font: inherit;
  font-size: 13px;
  cursor: pointer;
}

.tabs button:hover {
  color: var(--accent);
}

.tabs button.on {
  color: var(--ink);
  background: var(--surface-raised);
  border-color: var(--rule);
  font-weight: 500;
}

.right {
  display: flex;
  align-items: center;
  gap: var(--sp-4);
}

.follow {
  display: flex;
  align-items: center;
  gap: var(--sp-2);
  color: var(--ink-muted);
  font-size: 12px;
  cursor: pointer;
}
</style>
