<script setup lang="ts">
import { computed } from 'vue'
import { NButton, NTag } from 'naive-ui'
import { useI18n } from 'vue-i18n'
import type { SettingsScope } from '@/api/types'
import { operationFailed, statusTone } from '@/config/schema'
import { busy, operation, problem, receipts, retryPending, retryScope, retryWrite } from '@/stores/settings'

const props = defineProps<{ scope: SettingsScope; action?: string }>()
const { t, te } = useI18n()
const receipt = computed(() => receipts[props.scope])
const result = computed(() => receipt.value?.operation)
const issue = computed(() => problem.value?.scope === props.scope || props.scope === 'mcp' && problem.value?.scope === 'mcp_reconnect' ? problem.value : undefined)
const working = computed(() => busy.value === props.scope || props.scope === 'mcp' && busy.value === 'mcp_reconnect')
const tone = computed(() => working.value ? 'info' : issue.value ? retryPending.value || issue.value.code === 'mcpModeSaveOnly' ? 'warning' : 'error' : result.value && operationFailed(result.value) ? 'error' : statusTone(result.value?.status ?? ''))
const heading = computed(() => {
  if (working.value) return t(`settings.action.${props.action ?? 'prepare'}`)
  if (issue.value) return t(retryPending.value ? 'settings.resultUnknown' : issue.value.code === 'mcpModeSaveOnly' ? 'settings.resultSaved' : 'settings.resultRejected')
  const op = result.value
  if (!op) return ''
  if (op.details_archived) return t('settings.operationArchived')
  if (op.status === 'canceled') return t('settings.resultCanceled')
  if (operationFailed(op)) return t(receipt.value?.scope === 'mcp_reconnect' ? 'settings.resultReconnectFailed' : 'settings.resultApplyFailed')
  if (op.status === 'pending_restart' || op.units?.some(u => u.status === 'pending_restart')) return t('settings.resultRestart')
  if (op.status === 'applied') return t(receipt.value?.scope === 'mcp_reconnect' ? 'settings.reconnectComplete' : receipt.value?.apply ? 'settings.resultApplied' : 'settings.resultSaved')
  if (['degraded', 'recovered_previous', 'superseded'].includes(op.status)) return t('settings.resultPartial')
  return t(receipt.value?.apply ? 'settings.resultApplying' : 'settings.resultSaved')
})
const description = computed(() => {
  const key = issue.value ? `settings.${issue.value.code}` : ''
  if (issue.value) return t(te(key) ? key : 'settings.requestFailed')
  if (result.value?.status === 'canceled') return t('settings.cancelHelp')
  if (result.value && operationFailed(result.value)) return result.value.units?.find(unit => unit.error)?.error ?? t('settings.failureHelp')
  if (result.value && !receipt.value?.apply) return t('settings.saveOnlyHelp')
  return ''
})
</script>

<template>
  <div v-if="working || issue || receipt" class="settings-receipt" :class="`receipt-${tone}`" role="status" aria-live="polite" aria-atomic="true">
    <div class="receipt-heading"><strong>{{ heading }}</strong><NTag v-if="result && !working && !issue" size="small" :bordered="false" :type="tone">{{ t(result.status === 'applied' && !receipt?.apply ? 'settings.savedTag' : `settings.status.${result.status}`) }}</NTag></div>
    <p v-if="description" class="hint">{{ description }}</p>
    <div class="receipt-actions">
      <span v-if="result" class="hint">{{ t('settings.receiptRevision', { revision: result.target_revision }) }}</span>
      <NButton v-if="issue && (retryScope === scope || scope === 'mcp' && retryScope === 'mcp_reconnect')" size="tiny" :loading="working" :disabled="!!busy" @click="retryWrite">{{ t('settings.retrySame') }}</NButton>
      <a v-if="result && result.operation_id === operation?.operation_id" href="#settings-activity">{{ t('settings.viewResult') }}</a>
      <RouterLink v-if="result && operationFailed(result)" :to="{ name: 'logs' }">{{ t('nav.logs') }}</RouterLink>
    </div>
  </div>
</template>
