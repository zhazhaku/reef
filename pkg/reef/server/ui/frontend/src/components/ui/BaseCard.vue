<script setup lang="ts">
import { computed } from 'vue'

const props = withDefaults(
  defineProps<{
    padded?: boolean
  }>(),
  {
    padded: true,
  },
)

const classes = computed(() => [
  'rounded-lg border border-border bg-surface shadow-sm',
  props.padded ? 'p-5' : 'p-0',
])
</script>

<template>
  <div :class="classes">
    <header v-if="$slots.header" class="mb-3 flex items-center justify-between">
      <slot name="header" />
    </header>
    <slot />
    <footer v-if="$slots.footer" class="mt-4 border-t border-border pt-3">
      <slot name="footer" />
    </footer>
  </div>
</template>
