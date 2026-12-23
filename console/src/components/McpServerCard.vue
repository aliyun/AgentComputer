<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import type { MCPStatus } from '@/api/types'

const props = defineProps<{
  status: MCPStatus
  canAct: boolean
  busy?: boolean
  /** Hides the command line and counts, for the compact form used as a Tools
   * page group header. */
  compact?: boolean
}>()

const emit = defineEmits<{
  action: [name: string, action: 'reconnect' | 'enable' | 'disable']
}>()

const { t } = useI18n()

const tone = computed(() => {
  switch (props.status.state) {
    case 'connected':
      return 'badge-ok'
    case 'connecting':
      return 'badge-accent badge-pulse'
    case 'disabled':
    case 'not_applicable':
    case 'suspended':
      return 'badge-idle'
    default:
      return 'badge-danger'
  }
})
</script>

<template>
  <div class="server" :class="{ compact }">
    <div class="head">
      <h3 class="mono">{{ status.name }}</h3>
      <span class="badge" :class="tone">{{ t(`mcp.state.${status.state}`) }}</span>

      <span v-if="status.uptime" class="meta">{{ status.uptime }}</span>
      <span v-if="status.version" class="meta mono">v{{ status.version }}</span>
      <span v-if="status.retryIn" class="meta">
        {{ t('mcp.retry_in') }} {{ status.retryIn }}
      </span>
      <span v-if="status.attempts > 0" class="meta">
        {{ status.attempts }} {{ t('mcp.attempts') }}
      </span>

      <div v-if="canAct" class="actions">
        <button
          v-if="status.enabled"
          type="button"
          class="btn btn-sm"
          :disabled="busy || status.state === 'connecting'"
          @click="emit('action', status.name, 'reconnect')"
        >
          {{ t('mcp.reconnect') }}
        </button>
        <button
          type="button"
          class="btn btn-sm"
          :class="{ 'btn-danger': status.enabled }"
          :disabled="busy"
          @click="emit('action', status.name, status.enabled ? 'disable' : 'enable')"
        >
          {{ status.enabled ? t('mcp.disable') : t('mcp.enable') }}
        </button>
      </div>
    </div>

    <dl v-if="!compact" class="facts">
      <div>
        <dt class="field-label">{{ t('mcp.transport') }}</dt>
        <dd class="mono cmd">{{ status.transport }}</dd>
      </div>
      <div>
        <dt class="field-label">{{ t('mcp.endpoint') }}</dt>
        <dd class="mono cmd">{{ status.endpoint || status.command || '—' }}</dd>
      </div>
      <div>
        <dt class="field-label">{{ t('mcp.computer') }}</dt>
        <dd class="mono cmd">
          {{ status.associated ? (status.containerId || t('mcp.associated')) : t('mcp.not_associated') }}
        </dd>
      </div>
      <div>
        <dt class="field-label">{{ t('mcp.tools_registered') }}</dt>
        <dd>
          {{ t('mcp.registered_of', { registered: status.registered, total: status.toolCount }) }}
        </dd>
      </div>
    </dl>

    <!-- Skipped and lastError are the two things an operator opens this page
         for, so they sit outside the fold-away detail. -->
    <p v-if="status.skipped.length > 0" class="note warn">
      <span class="note-label">{{ t('mcp.skipped') }}</span>
      <span class="mono">{{ status.skipped.join(', ') }}</span>
    </p>
    <p v-if="status.lastError" class="note danger">
      <span class="note-label">{{ t('mcp.last_error') }}</span>
      <span class="mono">{{ status.lastError }}</span>
    </p>
  </div>
</template>

<style scoped>
.server {
  padding: var(--sp-4) var(--sp-5);
}

.head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--sp-3);
}

h3 {
  font-size: 13.5px;
  font-weight: 600;
}

.meta {
  color: var(--ink-faint);
  font-size: 11.5px;
}

.actions {
  display: flex;
  gap: var(--sp-2);
  margin-left: auto;
}

.facts {
  display: grid;
  grid-template-columns: minmax(0, 2fr) minmax(0, 1fr);
  gap: var(--sp-5);
  margin: var(--sp-4) 0 0;
}

.facts dd {
  margin: 0;
  font-size: 12.5px;
}

.cmd {
  overflow-wrap: anywhere;
  color: var(--ink-muted);
  font-size: 12px;
}

.note {
  display: flex;
  flex-wrap: wrap;
  gap: var(--sp-2);
  margin: var(--sp-3) 0 0;
  padding: var(--sp-2) var(--sp-3);
  border-left: 2px solid;
  border-radius: 0 var(--radius) var(--radius) 0;
  font-size: 12px;
  overflow-wrap: anywhere;
}

.note-label {
  font-weight: 500;
}

.note.warn {
  border-color: var(--warn);
  background: var(--warn-soft);
  color: var(--warn);
}

.note.danger {
  border-color: var(--danger);
  background: var(--danger-soft);
  color: var(--danger);
}

.compact {
  padding: var(--sp-3) var(--sp-5);
}

@media (max-width: 700px) {
  .facts {
    grid-template-columns: 1fr;
    gap: var(--sp-3);
  }

  .actions {
    margin-left: 0;
  }
}
</style>
