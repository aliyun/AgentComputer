<script setup lang="ts">
import { NButton, NInput } from 'naive-ui'
import { useI18n } from 'vue-i18n'
const props = defineProps<{ value: string[]; label: string; disabled?: boolean; errors?: (string | undefined)[] }>()
const emit = defineEmits<{ 'update:value': [string[]] }>()
const { t } = useI18n()
function edit(index: number, next: string) { emit('update:value', props.value.map((v, i) => i === index ? next : v)) }
function move(index: number, delta: number) {
  const next = [...props.value]; [next[index], next[index + delta]] = [next[index + delta], next[index]]
  emit('update:value', next)
}
</script>

<template>
  <div class="edit-stack" role="group" :aria-label="label">
    <div v-for="(row, i) in value" :key="i" class="edit-stack">
      <div class="edit-row">
        <NInput :value="row" :disabled="disabled" :status="errors?.[i] ? 'error' : undefined" :input-props="{ 'aria-label': `${label} ${i + 1}`, 'aria-invalid': !!errors?.[i], spellcheck: false }" @update:value="v => edit(i, v)" />
        <div class="edit-actions">
          <NButton size="small" :disabled="disabled || i === 0" :aria-label="t('settings.moveUp', { n: i + 1 })" @click="move(i, -1)">↑</NButton>
          <NButton size="small" :disabled="disabled || i === value.length - 1" :aria-label="t('settings.moveDown', { n: i + 1 })" @click="move(i, 1)">↓</NButton>
          <NButton size="small" :disabled="disabled" :aria-label="t('settings.removeRow', { n: i + 1 })" @click="emit('update:value', value.filter((_, j) => i !== j))">{{ t('settings.remove') }}</NButton>
        </div>
      </div>
      <small v-if="errors?.[i]" class="setting-error">{{ t(`settings.${errors[i]}`) }}</small>
    </div>
    <NButton class="edit-start" size="small" :disabled="disabled" @click="emit('update:value', [...value, ''])">{{ t('settings.addRow') }}</NButton>
  </div>
</template>
