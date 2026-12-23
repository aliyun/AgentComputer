<script setup lang="ts">
import { ref } from 'vue'
import { NSwitch } from 'naive-ui'
import { useI18n } from 'vue-i18n'
import SchemaTable from './SchemaTable.vue'
import type { Tool } from '@/api/types'

const props = defineProps<{
  tool: Tool
  canToggle: boolean
  /** Set while the parent's toggle request is in flight. */
  busy?: boolean
}>()

const emit = defineEmits<{ toggle: [name: string, disabled: boolean] }>()

const { t } = useI18n()
const open = ref(false)

function onToggle(enabled: boolean) {
  emit('toggle', props.tool.name, !enabled)
}
</script>

<template>
  <div class="tool" :class="{ off: tool.disabled }">
    <button
      type="button"
      class="row"
      :aria-expanded="open"
      @click="open = !open"
    >
      <span class="caret" :class="{ open }" aria-hidden="true">▸</span>
      <span class="name mono">{{ tool.name }}</span>
      <span class="desc">{{ tool.description }}</span>
    </button>

    <div class="control" @click.stop>
      <NSwitch
        size="small"
        :value="!tool.disabled"
        :disabled="!canToggle || busy"
        :title="canToggle ? undefined : t('tools.toggle_locked')"
        :aria-label="tool.name"
        @update:value="onToggle"
      />
    </div>

    <div v-if="open" class="detail">
      <span class="field-label">{{ t('tools.parameters') }}</span>
      <SchemaTable :schema="tool.schema" />
    </div>
  </div>
</template>

<style scoped>
.tool {
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto;
  align-items: start;
  border-bottom: 1px solid var(--rule);
}

.tool:last-child {
  border-bottom: none;
}

/* Disabled tools stay legible but visibly out of service — greyed, not hidden,
 * because the operator needs to find them again to switch them back on. */
.tool.off {
  background: var(--surface-sunk);
}

.tool.off .name,
.tool.off .desc {
  color: var(--ink-faint);
}

.row {
  display: flex;
  align-items: baseline;
  gap: var(--sp-3);
  width: 100%;
  padding: var(--sp-3) var(--sp-5);
  border: none;
  background: none;
  font-family: inherit;
  font-size: 13px;
  text-align: left;
  cursor: pointer;
}

.row:hover .name {
  color: var(--accent);
}

.caret {
  flex: none;
  color: var(--ink-faint);
  font-size: 9px;
  transition: transform 0.15s;
}

.caret.open {
  transform: rotate(90deg);
}

.name {
  flex: none;
  font-size: 12.5px;
  font-weight: 500;
}

.desc {
  overflow: hidden;
  color: var(--ink-muted);
  font-size: 12.5px;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.control {
  padding: var(--sp-3) var(--sp-5) var(--sp-3) 0;
}

.detail {
  grid-column: 1 / -1;
  padding: var(--sp-2) var(--sp-5) var(--sp-5);
  border-top: 1px dashed var(--rule);
}

.detail .field-label {
  margin-bottom: var(--sp-3);
}

@media (max-width: 700px) {
  .desc {
    display: none;
  }
}
</style>
