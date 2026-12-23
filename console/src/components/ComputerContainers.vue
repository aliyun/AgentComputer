<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { NModal } from 'naive-ui'
import ContainerDesktop from '@/components/ContainerDesktop.vue'
import { api, ApiError } from '@/api/client'
import type { ContainerInfo } from '@/api/types'
const { t, te } = useI18n()
defineProps<{ unavailable?: boolean; loaded?: boolean }>()
const emit = defineEmits<{ loaded: [ContainerInfo[]] }>()
const containers = ref<ContainerInfo[]>([])
const stopping = ref<string | null>(null)
const showDestroy = ref(false)
const destroyTarget = ref<string | null>(null)
const checkingDestroy = ref(false)
const destroyRefreshFailed = ref(false)
const destroyError = ref<string | null>(null)
const destroyContainer = computed(() => containers.value.find((c) => c.id === destroyTarget.value))
const canDestroy = computed(() =>
  destroyContainer.value?.active === 0 && !checkingDestroy.value &&
  !destroyRefreshFailed.value && stopping.value === null,
)

async function loadContainers() {
  try {
    containers.value = await api.containers()
    emit('loaded', containers.value)
    destroyRefreshFailed.value = false
  } catch {
    destroyRefreshFailed.value = true
  }
}

async function openDestroy(id: string) {
  destroyTarget.value = id
  destroyError.value = null
  showDestroy.value = true
  await refreshDestroy()
}

async function refreshDestroy() {
  checkingDestroy.value = true
  try {
    await loadContainers()
  } finally {
    checkingDestroy.value = false
  }
}

function closeDestroy() {
  if (stopping.value !== null) return
  showDestroy.value = false
}

async function stop() {
  if (!canDestroy.value || !destroyTarget.value) return
  const id = destroyTarget.value
  stopping.value = id
  destroyError.value = null
  try {
    await api.stopContainer(id)
    showDestroy.value = false
    await loadContainers()
  } catch (err) {
    if (err instanceof ApiError && err.unauthorized) return
    destroyError.value = err instanceof ApiError && err.status === 409
      ? t('overview.destroy_conflict')
      : err instanceof Error ? err.message : t('common.error')
    await refreshDestroy()
  } finally {
    stopping.value = null
  }
}

function shortId(id: string): string {
  return id.slice(0, 12)
}

function containerStatus(status: string): string {
  const key = `overview.container_states.${status}`
  return te(key) ? t(key) : status
}

function when(ts: string): string {
  const d = new Date(ts)
  return Number.isNaN(d.getTime()) ? ts : d.toLocaleString()
}

onMounted(loadContainers)
const timer = window.setInterval(loadContainers, 6500)
onUnmounted(() => clearInterval(timer))
</script>

<template>
  <div>
    <section class="panel">
      <div class="panel-head">
        <h2>{{ t('overview.containers') }}</h2>
        <span class="hint">{{ containers.length }}</span>
      </div>

      <p class="retention-note hint">{{ t('overview.retention_hint') }}</p>
      <p v-if="destroyRefreshFailed" class="empty" role="alert">{{ t('settings.containerUnavailable') }}</p>
      <p v-else-if="!loaded && !containers.length" class="empty">{{ t('common.loading') }}</p>
      <p v-else-if="containers.length === 0" class="empty">{{ t(unavailable ? 'settings.dockerUnavailable' : 'settings.onDemand') }}</p>
      <div v-else class="container-table">
        <table class="grid-table">
          <thead>
            <tr>
              <th>{{ t('overview.col_id') }}</th>
              <th>{{ t('overview.col_image') }}</th>
              <th>{{ t('overview.col_status') }}</th>
              <th>{{ t('overview.col_created') }}</th>
              <th>{{ t('overview.col_last_used') }}</th>
              <th class="right">{{ t('overview.col_action') }}</th>
            </tr>
          </thead>
          <tbody v-for="c in containers" :key="c.id">
            <tr class="container-summary">
              <td class="mono" :data-label="t('overview.col_id')">{{ shortId(c.id) }}</td>
              <td class="mono" :data-label="t('overview.col_image')">{{ c.image }}</td>
              <td :data-label="t('overview.col_status')">
                <span class="badge" :class="c.status === 'running' ? 'badge-ok' : 'badge-idle'">
                  {{ containerStatus(c.status) }}
                </span>
                <small class="detail hint">{{ t('overview.active_refs', { count: c.active }) }}</small>
              </td>
              <td class="ts" :data-label="t('overview.col_created')">{{ when(c.created_at) }}</td>
              <td class="ts" :data-label="t('overview.col_last_used')">{{ when(c.last_used) }}</td>
              <td class="right" :data-label="t('overview.col_action')">
                <button type="button" class="btn btn-sm btn-danger" :disabled="stopping !== null" @click="openDestroy(c.id)">
                  {{ t('overview.stop') }}
                </button>
              </td>
            </tr>
            <tr class="desktop-row">
              <td colspan="6">
                <ContainerDesktop :container-id="c.id" :status="c.status" @refresh="loadContainers" />
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </section>

    <NModal
      :show="showDestroy"
      :mask-closable="stopping === null"
      :close-on-esc="stopping === null"
      @update:show="(show: boolean) => { if (!show) closeDestroy() }"
    >
      <section class="destroy-dialog panel" role="dialog" aria-modal="true" aria-labelledby="destroy-title" aria-describedby="destroy-description">
        <header class="panel-head">
          <h2 id="destroy-title">{{ t('overview.destroy_title', { id: shortId(destroyTarget ?? '') }) }}</h2>
        </header>
        <div id="destroy-description" class="panel-body stack">
          <p class="destroy-copy">{{ t('overview.destroy_confirm') }}</p>
          <p class="destroy-recreate">{{ t('overview.destroy_recreate') }}</p>
          <div aria-live="polite">
            <p v-if="checkingDestroy" class="destroy-copy hint">{{ t('common.loading') }}</p>
            <p v-else-if="destroyRefreshFailed" class="destroy-warning">{{ t('overview.destroy_check_failed') }}</p>
            <p v-else-if="!destroyContainer" class="destroy-warning">{{ t('overview.destroy_missing') }}</p>
            <div v-else-if="destroyContainer.active > 0" class="destroy-warning">
              <strong>{{ t('overview.active_refs', { count: destroyContainer.active }) }}</strong>
              <p class="destroy-copy">{{ t('overview.destroy_busy') }}</p>
            </div>
            <p v-if="destroyError && !(destroyContainer && destroyContainer.active > 0)" class="destroy-warning" role="alert">{{ destroyError }}</p>
          </div>
        </div>
        <footer class="destroy-actions">
          <button v-if="destroyRefreshFailed" type="button" class="btn" :disabled="checkingDestroy || stopping !== null" @click="refreshDestroy">{{ t('common.retry') }}</button>
          <button type="button" class="btn" :disabled="stopping !== null" @click="closeDestroy">{{ t('common.cancel') }}</button>
          <button type="button" class="btn btn-danger" :disabled="!canDestroy" @click="stop">
            {{ stopping !== null ? t('common.loading') : t('overview.destroy_submit') }}
          </button>
        </footer>
      </section>
    </NModal>
  </div>
</template>

<style scoped>
.stack { display: grid; gap: var(--sp-4); }
.grid-table th,
.grid-table td {
  padding-left: var(--sp-5);
}

.grid-table th:last-child,
.grid-table td:last-child {
  padding-right: var(--sp-5);
}

.retention-note {
  margin: 0;
  padding: var(--sp-3) var(--sp-5);
  border-bottom: 1px solid var(--rule);
}

.container-table {
  min-width: 0;
}

.container-table .grid-table {
  table-layout: fixed;
}

.container-summary td {
  overflow-wrap: anywhere;
}

.grid-table .desktop-row td {
  padding: 0 var(--sp-5) var(--sp-5);
  border-bottom: 1px solid var(--rule-strong);
}

.grid-table tbody:last-child .desktop-row td {
  border-bottom: none;
}

.detail {
  display: block;
  margin-top: var(--sp-1);
  font-size: 11px;
}

.right {
  text-align: right;
}

.ts {
  color: var(--ink-muted);
  font-size: 12px;
}

@media (max-width: 1100px) {
  .container-table table,
  .container-table tbody,
  .desktop-row,
  .desktop-row td {
    display: block;
    width: 100%;
  }

  .container-table thead {
    display: none;
  }

  .container-summary {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: var(--sp-3) var(--sp-4);
    padding: var(--sp-4);
  }

  .grid-table .container-summary td {
    padding: 0;
    border: none;
    text-align: left;
  }

  .container-summary td::before {
    display: block;
    margin-bottom: var(--sp-1);
    color: var(--ink-muted);
    font-family: var(--font-sans);
    font-size: 11px;
    font-weight: 500;
    content: attr(data-label);
  }

  .grid-table .desktop-row td {
    padding: 0 var(--sp-4) var(--sp-4);
  }
}

.destroy-dialog {
  width: min(520px, calc(100vw - 32px));
}

.destroy-dialog .panel-head h2 {
  color: var(--danger);
  letter-spacing: 0;
  text-transform: none;
  font-size: 16px;
}

.destroy-copy {
  margin: 0;
}

.destroy-recreate,
.destroy-warning {
  margin: 0;
  padding: var(--sp-3) var(--sp-4);
  border-radius: var(--radius);
  font-size: 13px;
}

.destroy-recreate {
  background: var(--surface-sunk);
  border-left: 2px solid var(--accent);
}

.destroy-warning {
  color: var(--warn);
  background: var(--warn-soft);
}

.destroy-warning strong {
  display: block;
  margin-bottom: var(--sp-1);
}

.destroy-actions {
  display: flex;
  justify-content: flex-end;
  flex-wrap: wrap;
  gap: var(--sp-2);
  padding: var(--sp-4) var(--sp-5);
  border-top: 1px solid var(--rule);
}
</style>
