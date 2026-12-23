<script setup lang="ts">
import { computed } from 'vue'
import { useData } from 'vitepress'
import skill from '../../../../skills/agentcomputer/SKILL.md?raw'

const { lang } = useData()
const zh = computed(() => lang.value.startsWith('zh'))
// Bundle the canonical source, rather than maintaining a second copy in docs.
const downloadUrl = `data:text/markdown;charset=utf-8,${encodeURIComponent(skill)}`
</script>

<template>
  <a class="skill-download" :href="downloadUrl" download="SKILL.md">
    <svg viewBox="0 0 20 20" aria-hidden="true"><path d="M10 2v10m-4-4 4 4 4-4M3 13v4h14v-4" /></svg>
    {{ zh ? '下载 agentcomputer Skill（SKILL.md）' : 'Download the agentcomputer Skill (SKILL.md)' }}
  </a>
</template>

<style scoped>
.skill-download {
  display: inline-flex; align-items: center; gap: 8px; padding: 9px 14px;
  border: 1px solid var(--vp-c-brand-1); border-radius: 8px;
  background: var(--vp-c-brand-soft); font-size: 14px; text-decoration: none;
}
.skill-download svg { width: 18px; height: 18px; fill: none; stroke: currentColor; stroke-width: 1.5; }
.skill-download:focus-visible { outline: 3px solid var(--vp-c-brand-1); outline-offset: 3px; }
</style>
