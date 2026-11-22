<script setup lang="ts">
/**
 * WorkspaceView.vue — 工作台首页（对标 t3code /chat）。
 *
 * 布局：ThreadSidebar（左）+ 当前会话内容区；无选中会话时显示 EmptyState。
 * 顶部显示集群状态（客户端数/运行中任务数）。
 */
import { onMounted, ref } from 'vue'
import { useClusterStore } from '@/stores/clusterStore'
import ThreadSidebar from '@/components/thread/ThreadSidebar.vue'
import StatusPill from '@/components/ui/StatusPill.vue'
import EmptyState from '@/components/ui/EmptyState.vue'
import Spinner from '@/components/ui/Spinner.vue'

const cluster = useClusterStore()
const initialLoading = ref(true)

onMounted(async () => {
  await cluster.refreshAll()
  initialLoading.value = false
})

function handleSelect(_taskId: string): void {
  // ThreadSidebar 内部已通过 router.push 跳转。
}
</script>

<template>
  <div class="flex h-full">
    <ThreadSidebar
      :tasks="cluster.tasks"
      :loading="cluster.loading || initialLoading"
      @select="handleSelect"
    />

    <div class="flex flex-1 flex-col">
      <!-- 集群状态栏 -->
      <div class="flex h-14 items-center gap-4 border-b border-border px-4">
        <h1 class="text-base font-semibold text-text">工作台</h1>
        <div class="flex items-center gap-2">
          <StatusPill
            state="connected"
            :label="`${cluster.connectedClients} 客户端`"
          />
          <StatusPill
            state="running"
            :label="`${cluster.runningTasks} 运行中`"
          />
        </div>
      </div>

      <!-- 内容区 -->
      <div class="flex flex-1 items-center justify-center">
        <Spinner v-if="initialLoading" />
        <EmptyState
          v-else
          title="选择一个会话开始"
          description="从左侧选择一个任务会话查看消息时间线。"
        />
      </div>
    </div>
  </div>
</template>
