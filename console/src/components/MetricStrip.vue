<script setup lang="ts">
import type { Metric } from './metrics'

defineProps<{ metrics: Metric[] }>()
</script>

<template>
  <!-- One rule between readings, no card per number: a gauge cluster, not a set
       of unrelated tiles. -->
  <div class="strip panel">
    <div v-for="m in metrics" :key="m.label" class="cell">
      <span class="field-label">{{ m.label }}</span>
      <span class="value" :class="[{ mono: m.mono }, m.tone && `tone-${m.tone}`]">
        <i v-if="m.tone" class="dot" aria-hidden="true" />
        <span class="reading">{{ m.value }}</span>
      </span>
    </div>
  </div>
</template>

<style scoped>
.strip {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(min(180px, 100%), 1fr));
  overflow: hidden;
}

.strip:has(> .cell:only-child) {
  grid-template-columns: minmax(0, 1fr);
}

.cell {
  min-width: 0;
  padding: var(--sp-5);
  margin-inline-end: -1px;
  margin-block-end: -1px;
  border-inline-end: 1px solid var(--rule);
  border-block-end: 1px solid var(--rule);
}

.cell .field-label {
  margin-bottom: var(--sp-2);
  overflow-wrap: anywhere;
}

.value {
  display: flex;
  align-items: center;
  gap: var(--sp-2);
  min-width: 0;
  color: var(--ink);
  font-size: 24px;
  font-weight: 600;
  letter-spacing: -0.02em;
  line-height: 1.35;
}

.reading {
  min-width: 0;
  overflow-wrap: anywhere;
}

.value.mono {
  font-family: var(--font-mono);
  font-size: 18px;
  font-weight: 500;
  letter-spacing: 0;
}

.dot {
  flex-shrink: 0;
  width: 7px;
  height: 7px;
  border-radius: 50%;
  background: currentColor;
}

.tone-ok .dot {
  background: var(--ok);
}
.tone-warn .dot {
  background: var(--warn);
}
.tone-danger .dot {
  background: var(--danger);
}
.tone-idle .dot {
  background: var(--idle);
}

@media (max-width: 660px) {
  .strip {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }

  .cell {
    padding: var(--sp-4);
  }

  .value {
    font-size: 22px;
  }

  .value.mono {
    font-size: 16px;
  }
}

@media (max-width: 380px) {
  .strip {
    grid-template-columns: minmax(0, 1fr);
  }
}
</style>
