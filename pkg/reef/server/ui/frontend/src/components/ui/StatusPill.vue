<script setup lang="ts">
import { computed } from 'vue'

type State = 'connected' | 'running' | 'completed' | 'failed' | 'queued'

const props = withDefaults(
  defineProps<{
    state?: State
    label?: string
  }>(),
  {
    state: 'queued',
    label: '',
  },
)

const stateMap: Record<State, { dot: string; text: string; label: string }> = {
  connected: { dot: 'bg-success', text: 'text-success', label: '已连接' },
  running: { dot: 'bg-accent animate-pulse', text: 'text-accent', label: '运行中' },
  completed: { dot: 'bg-success', text: 'text-success', label: '已完成' },
  failed: { dot: 'bg-danger', text: 'text-danger', label: '失败' },
  queued: { dot: 'bg-warning', text: 'text-warning', label: '排队中' },
}

const meta = computed(() => stateMap[props.state])
const displayLabel = computed(() => props.label || meta.value.label)
</script>

<template>
  <span
    class="inline-flex items-center gap-1.5 rounded-full border border-border bg-surface px-2.5 py-0.5 text-xs font-medium"
  >
    <span class="h-1.5 w-1.5 rounded-full" :class="meta.dot" />
    <span :class="meta.text">{{ displayLabel }}</span>
  </span>
</template>
