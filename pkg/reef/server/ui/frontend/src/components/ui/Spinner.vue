<script setup lang="ts">
import { computed } from 'vue'

const props = withDefaults(
  defineProps<{
    size?: 'sm' | 'md' | 'lg'
  }>(),
  {
    size: 'md',
  },
)

const sizeClasses = {
  sm: 'h-4 w-4 border-2',
  md: 'h-6 w-6 border-2',
  lg: 'h-8 w-8 border-[3px]',
} as const

const classes = computed(() => [
  'inline-block animate-spin rounded-full border-accent/30 border-t-accent',
  sizeClasses[props.size],
])
</script>

<template>
  <span :class="classes" role="status" aria-label="加载中" />
</template>
