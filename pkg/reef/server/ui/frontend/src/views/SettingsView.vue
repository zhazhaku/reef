<script setup lang="ts">
/**
 * views/SettingsView.vue — 简单设置页。
 *
 * 占位设置 + 主题切换 demo（浅色/深色 data-theme 切换，复用 R1 CSS 变量 token）。
 */
import { ref, onMounted } from 'vue'
import BaseCard from '@/components/ui/BaseCard.vue'
import BaseBadge from '@/components/ui/BaseBadge.vue'
import EmptyState from '@/components/ui/EmptyState.vue'

const THEME_STORAGE_KEY = 'reef-ui-theme'
const theme = ref<'light' | 'dark'>('dark')

function applyTheme(t: 'light' | 'dark') {
  theme.value = t
  document.documentElement.dataset.theme = t
  // R1 token 使用 .dark class 切换深浅主题
  document.documentElement.classList.toggle('dark', t === 'dark')
}

function toggleTheme() {
  applyTheme(theme.value === 'dark' ? 'light' : 'dark')
}

onMounted(() => {
  const saved = localStorage.getItem(THEME_STORAGE_KEY)
  if (saved === 'light' || saved === 'dark') {
    applyTheme(saved)
  } else {
    applyTheme('dark')
  }
})
</script>

<template>
  <div class="p-6">
    <BaseCard class="mb-4">
      <template #header>设置</template>
      <p class="text-sm text-text/70">Reef UI 设置页（R2 会扩展更多配置项）。</p>
    </BaseCard>

    <BaseCard class="mb-4">
      <template #header>外观</template>
      <div class="flex items-center justify-between">
        <div>
          <p class="text-sm text-text">主题切换</p>
          <p class="mt-0.5 text-xs text-text/50">
            当前：<BaseBadge :tone="theme === 'dark' ? 'accent' : 'neutral'">
              {{ theme === 'dark' ? '深色' : '浅色' }}
            </BaseBadge>
          </p>
        </div>
        <button
          class="rounded-md border border-border bg-surface px-4 py-2 text-sm text-text transition-colors hover:bg-border/40"
          role="switch"
          :aria-checked="theme === 'dark'"
          @click="toggleTheme"
        >
          {{ theme === 'dark' ? '切换到浅色' : '切换到深色' }}
        </button>
      </div>
    </BaseCard>

    <EmptyState title="设置功能开发中" description="更多设置项将在后续迭代提供。" />
  </div>
</template>
