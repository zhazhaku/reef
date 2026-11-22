<script setup lang="ts">
import { computed } from 'vue'

type Tone = 'neutral' | 'success' | 'warning' | 'danger' | 'accent'

const props = withDefaults(
  defineProps<{
    tone?: Tone
  }>(),
  {
    tone: 'neutral',
  },
)

const toneClasses: Record<Tone, string> = {
  neutral: 'bg-border/50 text-text/80',
  success: 'bg-success/15 text-success',
  warning: 'bg-warning/15 text-warning',
  danger: 'bg-danger/15 text-danger',
  accent: 'bg-accent/15 text-accent',
}

const classes = computed(() => [
  'inline-flex items-center gap-1 rounded-full px-2.5 py-0.5 text-xs font-medium',
  toneClasses[props.tone],
])
</script>

<template>
  <span :class="classes">
    <slot />
  </span>
</template>
