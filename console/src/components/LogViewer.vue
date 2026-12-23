<script setup lang="ts">
import { nextTick, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'

const props = defineProps<{ lines: string[] }>()
const { t } = useI18n()

const pane = ref<HTMLElement | null>(null)
/** Whether new output should scroll into view. Turned off the moment the
 * operator scrolls up, so reading history is not fought by the next refresh. */
const pinned = ref(true)

function onScroll() {
  const el = pane.value
  if (!el) return
  pinned.value = el.scrollHeight - el.scrollTop - el.clientHeight < 24
}

watch(
  () => props.lines,
  async () => {
    if (!pinned.value) return
    await nextTick()
    const el = pane.value
    if (el) el.scrollTop = el.scrollHeight
  },
  { immediate: true },
)

/** Colours the severity word only. Log lines are not structured, so this is a
 * reading aid rather than parsing: a line that does not match stays plain. */
function toneOf(line: string): string {
  if (/\b(ERROR|FATAL|panic:)\b/i.test(line)) return 'err'
  if (/\bWARN(ING)?\b/i.test(line)) return 'warn'
  return ''
}
</script>

<template>
  <div ref="pane" class="pane well" @scroll.passive="onScroll">
    <p v-if="lines.length === 0" class="empty">{{ t('logs.empty') }}</p>
    <ol v-else>
      <li v-for="(line, i) in lines" :key="i" :class="toneOf(line)">{{ line }}</li>
    </ol>
  </div>
</template>

<style scoped>
.pane {
  max-height: 62vh;
  overflow: auto;
}

ol {
  margin: 0;
  padding: var(--sp-3) 0;
  list-style: none;
  counter-reset: line;
}

li {
  padding: 1px var(--sp-4) 1px 0;
  color: var(--ink-muted);
  font-family: var(--font-mono);
  font-size: 13px;
  line-height: 1.7;
  white-space: pre-wrap;
  overflow-wrap: anywhere;
}

/* A gutter of right-aligned line numbers, so an operator can say "line 217"
 * when quoting output at someone. */
li::before {
  display: inline-block;
  width: 4.5ch;
  margin-right: var(--sp-3);
  color: var(--ink-faint);
  counter-increment: line;
  content: counter(line);
  opacity: 0.6;
  text-align: right;
  user-select: none;
}

li.warn {
  background: var(--warn-soft);
  color: var(--warn);
}

li.err {
  background: var(--danger-soft);
  color: var(--danger);
}
</style>
