<script setup lang="ts">
import { NAlert, NButton, NInput } from 'naive-ui'
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import SettingsGroup from '@/components/SettingsGroup.vue'
import { active, busy, editable, retryPending, settings, submit } from '@/stores/settings'

const revisionInput = ref('')
const sourceRevision = computed(() => /^\d+$/.test(revisionInput.value.trim()) ? Number(revisionInput.value.trim()) : NaN)
const restoreLocked = computed(() => !editable.value || active.value || !!busy.value || retryPending.value)
const canPreviewRestore = computed(() => Number.isSafeInteger(sourceRevision.value) && sourceRevision.value > 0 && sourceRevision.value < (settings.value?.revision ?? 0))
const invalidRevision = computed(() => !!revisionInput.value && !canPreviewRestore.value)
function previewRestore() {
  if (!restoreLocked.value && canPreviewRestore.value) void submit('restore', { sourceRevision: sourceRevision.value })
}
const { t } = useI18n({ useScope: 'local', missingWarn: false, fallbackWarn: false, messages: {
  en: { recoveryMode: 'Agent Computer is in management recovery. The saved startup target was not activated. Check the service logs and review the running and saved values below before retrying.' },
  zh: { recoveryMode: 'Agent Computer 正处于管理恢复模式，保存的启动目标尚未生效。重试前请查看服务日志，并核对下方的运行值和保存值。' },
} })
</script>

<template>
  <div class="reveal settings-stack">
    <header class="page-head"><h1>{{ t('nav.settings') }}</h1><p>{{ t('settings.systemIntro') }}</p></header>
    <nav class="settings-section-nav" :aria-label="t('settings.sectionNavigation')">
      <a href="#settings-filesystem">{{ t('settings.scope.filesystem') }}</a>
      <a href="#settings-system">{{ t('settings.scope.system') }}</a>
      <a href="#settings-maintenance">{{ t('settings.maintenance') }}</a>
    </nav>
    <NAlert v-if="settings?.recovery" type="warning" role="status">{{ t('recoveryMode') }} <RouterLink :to="{ name: 'logs' }">{{ t('nav.logs') }}</RouterLink></NAlert>
    <SettingsGroup scope="filesystem" />
    <SettingsGroup scope="system" />
    <details v-if="settings" id="settings-maintenance" class="panel">
      <summary class="panel-head setting-summary">{{ t('settings.maintenance') }}</summary>
      <div class="panel-body settings-stack">
        <section class="edit-stack">
          <h2>{{ t('settings.storage') }}</h2>
          <dl class="setting-facts">
            <dt>{{ t('settings.database') }}</dt><dd>{{ t(settings.storage_ready ? 'settings.ready' : 'settings.unavailable') }}</dd>
            <dt>{{ t('settings.schema') }}</dt><dd class="mono">{{ settings.schema_version }}</dd>
            <dt>{{ t('settings.revision') }}</dt><dd class="mono">{{ settings.revision }}</dd>
            <dt>{{ t('settings.boot') }}</dt><dd class="mono">{{ settings.boot_id }}</dd>
            <dt>{{ t('settings.generation') }}</dt><dd class="mono">{{ settings.generation }}</dd>
          </dl>
          <p class="hint">{{ t('settings.storageHelp') }} <RouterLink :to="{ name: 'secrets' }">{{ t('nav.secrets') }}</RouterLink></p>
        </section>
        <section v-if="settings.revision > 1" class="edit-stack">
          <h2>{{ t('settings.historyRestore') }}</h2>
          <form class="edit-stack" @submit.prevent="previewRestore">
            <p id="settings-restore-help" class="hint">{{ t('settings.historyRestoreHelp') }}</p>
            <label for="settings-source-revision">{{ t('settings.historyRestoreSource') }}</label>
            <NInput v-model:value="revisionInput" :disabled="restoreLocked" :status="invalidRevision ? 'error' : undefined" :input-props="{ id: 'settings-source-revision', inputmode: 'numeric', 'aria-invalid': invalidRevision, 'aria-describedby': invalidRevision ? 'settings-restore-error' : 'settings-restore-help' }" />
            <p v-if="invalidRevision" id="settings-restore-error" class="setting-error" role="status">{{ t('settings.restoreRange', { max: settings.revision - 1 }) }}</p>
            <div class="edit-actions"><NButton size="small" attr-type="submit" :disabled="restoreLocked || !canPreviewRestore" :loading="busy === 'restore'">{{ t('settings.historyRestorePreview') }}</NButton></div>
          </form>
        </section>
      </div>
    </details>
  </div>
</template>
