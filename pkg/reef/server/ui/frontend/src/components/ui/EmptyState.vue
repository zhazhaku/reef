<script setup lang="ts">
withDefaults(
  defineProps<{
    title?: string
    description?: string
  }>(),
  {
    title: '暂无内容',
    description: '',
  },
)
</script>

<template>
  <div class="flex flex-col items-center justify-center gap-2 rounded-lg border border-dashed border-border bg-surface/50 px-6 py-12 text-center">
    <div class="text-3xl" aria-hidden="true">🗂️</div>
    <p class="text-sm font-medium text-text">{{ title }}</p>
    <p v-if="description" class="max-w-sm text-xs text-text/60">
      {{ description }}
    </p>
  </div>
</template>
