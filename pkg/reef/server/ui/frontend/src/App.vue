<script setup lang="ts">
import { ref } from 'vue'
import { RouterLink, RouterView } from 'vue-router'

const navItems = [
  { to: '/', label: '工作台', icon: '◈' },
  { to: '/lht', label: 'LHT 目标', icon: '◎' },
  { to: '/tasks', label: '任务', icon: '☰' },
  { to: '/board', label: '白板', icon: '▦' },
  { to: '/flow', label: '画布', icon: '❖' },
  { to: '/settings', label: '设置', icon: '⚙' },
] as const

/** 左侧菜单折叠状态（localStorage 持久化，key=reef-ui-sidebar-collapsed）。 */
const SIDEBAR_KEY = 'reef-ui-sidebar-collapsed'
const collapsed = ref(false)

// 初始化读 localStorage（隐私模式/异常时兜底为展开）。
try {
  if (typeof localStorage !== 'undefined') {
    collapsed.value = localStorage.getItem(SIDEBAR_KEY) === '1'
  }
} catch {
  // localStorage 不可用时忽略（默认展开）。
}

/** 切换折叠/展开并持久化。 */
function toggleSidebar(): void {
  collapsed.value = !collapsed.value
  try {
    localStorage.setItem(SIDEBAR_KEY, collapsed.value ? '1' : '0')
  } catch {
    // 忽略持久化失败。
  }
}
</script>

<template>
  <div class="flex h-screen w-screen overflow-hidden">
    <!-- 侧栏：展开 w-56（224px）/ 折叠 w-12（48px 仅图标），transition 平滑。 -->
    <aside
      class="flex shrink-0 flex-col border-r border-border bg-surface transition-all duration-200"
      :class="collapsed ? 'w-12' : 'w-56'"
      aria-label="主导航"
      data-testid="app-sidebar"
    >
      <div
        class="flex h-14 shrink-0 items-center gap-2 px-3 text-lg font-semibold text-text"
        data-testid="app-sidebar-header"
      >
        <!-- 折叠/展开按钮：展开态 ☰（点击收起）；折叠态 »（点击展开）。 -->
        <button
          type="button"
          class="cursor-pointer rounded-md p-1 text-text/60 transition-colors hover:bg-accent/10 hover:text-text"
          :title="collapsed ? '展开菜单' : '收起菜单'"
          data-testid="sidebar-toggle"
          @click="toggleSidebar"
        >
          {{ collapsed ? '»' : '☰' }}
        </button>
        <template v-if="!collapsed">
          <span class="text-accent">🪸</span>
          <span>Reef UI</span>
        </template>
      </div>
      <nav class="flex flex-1 flex-col gap-1 px-2 py-2">
        <RouterLink
          v-for="item in navItems"
          :key="item.to"
          :to="item.to"
          class="flex items-center gap-3 rounded-md px-2 py-2 text-sm text-text/80 transition-colors hover:bg-accent/10 hover:text-text"
          :class="collapsed ? 'justify-center' : ''"
          active-class="bg-accent/15 !text-accent"
        >
          <span class="w-4 text-center">{{ item.icon }}</span>
          <span v-show="!collapsed">{{ item.label }}</span>
        </RouterLink>
      </nav>
      <div
        v-show="!collapsed"
        class="shrink-0 border-t border-border px-4 py-3 text-xs text-text/50"
      >
        Reef UI · v1（R1+R2 已合入）
      </div>
    </aside>

    <!-- 主区：flex-1 自动适应宽度（折叠时随 aside 变窄自动加宽）。 -->
    <main class="flex-1 overflow-auto">
      <RouterView />
    </main>
  </div>
</template>
