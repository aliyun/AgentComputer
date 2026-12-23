<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import type { JSONSchema } from '@/api/types'

const props = defineProps<{ schema: JSONSchema }>()
const { t } = useI18n()

interface Row {
  name: string
  type: string
  required: boolean
  description: string
}

/** Renders a type the way an operator reading the docs would write it, so an
 * array of strings shows as "string[]" rather than just "array". */
function typeLabel(s: JSONSchema): string {
  const base = Array.isArray(s.type) ? s.type.join(' | ') : (s.type ?? 'any')
  if (base === 'array' && s.items) {
    return `${typeLabel(s.items)}[]`
  }
  if (Array.isArray(s.enum) && s.enum.length > 0) {
    return s.enum.map((v) => String(v)).join(' | ')
  }
  return base
}

const rows = computed<Row[]>(() => {
  const props_ = props.schema.properties
  if (!props_) return []
  const required = new Set(props.schema.required ?? [])
  return Object.entries(props_).map(([name, sub]) => ({
    name,
    type: typeLabel(sub),
    required: required.has(name),
    description: sub.description ?? '',
  }))
})
</script>

<template>
  <p v-if="rows.length === 0" class="hint no-params">{{ t('tools.no_params') }}</p>
  <table v-else class="grid-table">
    <thead>
      <tr>
        <th>{{ t('tools.col_name') }}</th>
        <th>{{ t('tools.col_type') }}</th>
        <th>{{ t('tools.col_required') }}</th>
        <th>{{ t('tools.col_desc') }}</th>
      </tr>
    </thead>
    <tbody>
      <tr v-for="row in rows" :key="row.name">
        <td class="mono name">{{ row.name }}</td>
        <td class="mono type">{{ row.type }}</td>
        <td>
          <span class="badge plain" :class="row.required ? 'badge-warn' : 'badge-idle'">
            {{ row.required ? t('tools.required') : t('tools.optional') }}
          </span>
        </td>
        <td class="desc">{{ row.description }}</td>
      </tr>
    </tbody>
  </table>
</template>

<style scoped>
.no-params {
  margin: 0;
}

.name {
  font-size: 12.5px;
  white-space: nowrap;
}

.type {
  max-width: 22ch;
  color: var(--ink-muted);
  font-size: 12px;
  overflow-wrap: anywhere;
}

.desc {
  color: var(--ink-muted);
  font-size: 12.5px;
}
</style>
