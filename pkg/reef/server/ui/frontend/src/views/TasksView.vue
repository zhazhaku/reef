<script setup lang="ts">
/**
 * views/TasksView.vue — 运维视图（收敛 tasks/clients/activity/monitoring 为子标签页）。
 *
 * 数据源：clusterStore（refreshAll 快照）+ eventsStore（SSE 实时投影）。
 * Tabs 自实现（不引库）。
 */
import { computed, onMounted, onUnmounted, ref } from 'vue'
import BaseCard from '@/components/ui/BaseCard.vue'
import BaseBadge from '@/components/ui/BaseBadge.vue'
import StatusPill from '@/components/ui/StatusPill.vue'
import EmptyState from '@/components/ui/EmptyState.vue'
import Spinner from '@/components/ui/Spinner.vue'
import { useClusterStore } from '@/stores/clusterStore'
import { useEventsStore } from '@/stores/eventsStore'
import type { SSEEventName } from '@/types/event'

type TabKey = 'tasks' | 'clients' | 'activity' | 'monitoring'

const cluster = useClusterStore()
const events = useEventsStore()

const activeTab = ref<TabKey>('tasks')
const taskFilter = ref('')

const tabs: { key: TabKey; label: string; icon: string }[] = [
  { key: 'tasks', label: '任务', icon: '☰' },
  { key: 'clients', label: '客户端', icon: '◉' },
  { key: 'activity', label: '活动', icon: '≋' },
  { key: 'monitoring', label: '监控', icon: '◔' },
]

/* ── 任务过滤 ── */
const filteredTasks = computed(() => {
  if (!taskFilter.value) return cluster.tasks
  return cluster.tasks.filter((t) => t.status === taskFilter.value)
})

const taskStatusOptions = computed(() => {
  const set = new Set<string>()
  for (const t of cluster.tasks) set.add(t.status)
  return [...set]
})

type BadgeTone = 'neutral' | 'success' | 'warning' | 'danger' | 'accent'
function taskTone(status: string): BadgeTone {
  switch (status) {
    case 'Completed':
      return 'success'
    case 'Failed':
    case 'Cancelled':
    case 'Escalated':
      return 'danger'
    case 'Running':
    case 'Paused':
    case 'Blocked':
    case 'Recovering':
    case 'Aggregating':
      return 'accent'
    case 'Created':
    case 'Queued':
    case 'Assigned':
      return 'warning'
    default:
      return 'neutral'
  }
}

/* ── 客户端 / 活动 ── */
function formatTime(ts: number): string {
  if (!ts) return '—'
  const d = new Date(ts * 1000)
  return d.toLocaleString('zh-CN', { hour12: false })
}

function formatLoad(load: number): string {
  return `${(load * 100).toFixed(0)}%`
}

/* ── SSE 实时投影：事件 → clusterStore.applyEvent ── */
const eventNames: SSEEventName[] = ['stats_update', 'task_update', 'client_update', 'activity_event']
const offFns: (() => void)[] = []

function applySseEvent(name: SSEEventName, data: unknown) {
  cluster.applyEvent(name, data)
}

onMounted(() => {
  void cluster.refreshAll()
  events.connect()
  for (const name of eventNames) {
    offFns.push(events.on(name, (data) => applySseEvent(name, data)))
  }
})

onUnmounted(() => {
  for (const off of offFns) off()
  offFns.length = 0
})
</script>

<template>
  <div class="p-6">
    <!-- 顶部：集群总览 -->
    <BaseCard class="mb-4">
      <template #header>
        <span class="flex items-center gap-2">
          集群总览
          <StatusPill
            :state="cluster.connectedClients > 0 ? 'connected' : 'queued'"
            :label="`客户端 ${cluster.connectedClients}`"
          />
          <span v-if="cluster.isLoaded" class="text-xs text-text/50">
            {{ cluster.stats?.server_version }} · 队列深度 {{ cluster.stats?.queue_depth ?? 0 }}
          </span>
        </span>
      </template>
      <button
        class="rounded-md border border-border bg-surface px-3 py-1.5 text-xs text-text transition-colors hover:bg-border/40"
        :disabled="cluster.loading"
        @click="cluster.refreshAll()"
      >
        {{ cluster.loading ? '刷新中…' : '刷新' }}
      </button>
      <p v-if="cluster.error" class="mt-2 text-xs text-danger">{{ cluster.error }}</p>
    </BaseCard>

    <!-- 子标签页（自实现） -->
    <div class="mb-4 flex gap-1 border-b border-border">
      <button
        v-for="tab in tabs"
        :key="tab.key"
        class="flex items-center gap-1.5 border-b-2 px-3 py-2 text-sm transition-colors"
        :class="activeTab === tab.key
          ? 'border-accent text-accent'
          : 'border-transparent text-text/60 hover:text-text'"
        @click="activeTab = tab.key"
      >
        <span class="text-xs">{{ tab.icon }}</span>
        {{ tab.label }}
      </button>
    </div>

    <!-- 任务 -->
    <section v-if="activeTab === 'tasks'" aria-label="任务列表">
      <div class="mb-3 flex items-center justify-between">
        <label class="text-sm text-text/70">
          状态过滤
          <select
            v-model="taskFilter"
            class="ml-2 rounded-md border border-border bg-surface px-2 py-1 text-xs text-text"
          >
            <option value="">全部</option>
            <option v-for="s in taskStatusOptions" :key="s" :value="s">{{ s }}</option>
          </select>
        </label>
        <span class="text-xs text-text/50">{{ filteredTasks.length }} 项</span>
      </div>

      <div v-if="cluster.loading && cluster.tasks.length === 0" class="flex justify-center py-8">
        <Spinner />
      </div>
      <EmptyState
        v-else-if="filteredTasks.length === 0"
        title="暂无任务"
        description="当前没有匹配的任务。"
      />
      <ul v-else class="space-y-2">
        <li v-for="task in filteredTasks" :key="task.id">
          <BaseCard :padded="true" class="!p-4">
            <div class="flex items-start justify-between gap-3">
              <div class="min-w-0">
                <div class="flex items-center gap-2">
                  <span class="font-mono text-xs text-text/60">{{ task.id }}</span>
                  <BaseBadge :tone="taskTone(task.status)">{{ task.status }}</BaseBadge>
                  <BaseBadge v-if="task.escalation_count > 0" tone="danger">
                    ↑{{ task.escalation_count }}
                  </BaseBadge>
                </div>
                <p class="mt-1 truncate text-sm text-text">{{ task.instruction }}</p>
                <p class="mt-0.5 text-xs text-text/50">
                  角色 {{ task.required_role }}<span v-if="task.assigned_client">
                     · 客户端 {{ task.assigned_client }}
                  </span>
                  <span v-if="task.completed_at"> · {{ formatTime(task.completed_at) }}</span>
                </p>
              </div>
            </div>
          </BaseCard>
        </li>
      </ul>
    </section>

    <!-- 客户端 -->
    <section v-if="activeTab === 'clients'" aria-label="客户端列表">
      <EmptyState
        v-if="!cluster.loading && cluster.clients.length === 0"
        title="暂无客户端"
        description="尚未发现已连接的客户端。"
      />
      <div v-else class="grid gap-3 sm:grid-cols-2 xl:grid-cols-3">
        <BaseCard v-for="c in cluster.clients" :key="c.id">
          <template #header>
            <span class="flex items-center gap-2">
              <StatusPill
                :state="c.state === 'connected' || c.state === 'online' ? 'connected' : 'queued'"
              />
              <span class="font-mono text-xs">{{ c.id }}</span>
            </span>
          </template>
          <p class="text-sm text-text">{{ c.role }}</p>
          <p class="mt-1 text-xs text-text/50">
            负载 {{ formatLoad(c.load) }} · 心跳 {{ formatTime(c.last_heartbeat) }}
          </p>
          <div class="mt-2 flex flex-wrap gap-1">
            <BaseBadge v-for="s in c.skills.slice(0, 6)" :key="s" tone="neutral">{{ s }}</BaseBadge>
          </div>
        </BaseCard>
      </div>
    </section>

    <!-- 活动 -->
    <section v-if="activeTab === 'activity'" aria-label="活动流">
      <EmptyState
        v-if="!cluster.loading && cluster.activity.length === 0"
        title="暂无活动"
        description="活动流将随 SSE 事件实时更新。"
      />
      <ol v-else class="space-y-2 border-l border-border pl-4">
        <li v-for="ev in cluster.activity" :key="ev.id" class="relative">
          <span class="absolute -left-[21px] top-1 h-2.5 w-2.5 rounded-full bg-accent/60" />
          <p class="text-sm text-text">
            <BaseBadge :tone="ev.type === 'system' ? 'neutral' : 'accent'">{{ ev.type }}</BaseBadge>
            <span class="ml-1">{{ ev.icon }} {{ ev.actor }}</span>
            <span class="ml-2 text-xs text-text/50">{{ formatTime(ev.timestamp) }}</span>
          </p>
          <p class="mt-0.5 text-xs text-text/70">{{ ev.description }}</p>
        </li>
      </ol>
    </section>

    <!-- 监控 -->
    <section v-if="activeTab === 'monitoring'" aria-label="监控统计">
      <div v-if="cluster.stats" class="grid gap-3 sm:grid-cols-2 xl:grid-cols-4">
        <BaseCard>
          <template #header>排队中</template>
          <p class="text-2xl font-semibold text-warning">{{ cluster.stats.task_stats.queued }}</p>
        </BaseCard>
        <BaseCard>
          <template #header>运行中</template>
          <p class="text-2xl font-semibold text-accent">{{ cluster.stats.task_stats.running }}</p>
        </BaseCard>
        <BaseCard>
          <template #header>已完成</template>
          <p class="text-2xl font-semibold text-success">{{ cluster.stats.task_stats.completed }}</p>
        </BaseCard>
        <BaseCard>
          <template #header>失败</template>
          <p class="text-2xl font-semibold text-danger">{{ cluster.stats.task_stats.failed }}</p>
        </BaseCard>
      </div>
      <EmptyState
        v-else-if="!cluster.loading"
        title="暂无统计"
        description="监控数据将在连接后显示。"
      />
      <div v-else class="flex justify-center py-8"><Spinner /></div>
      <p v-if="cluster.stats" class="mt-3 text-xs text-text/50">
        server {{ cluster.stats.server_version }} · start
        {{ formatTime(cluster.stats.start_time) }} · uptime
        {{ (cluster.stats.uptime_ms / 1000).toFixed(0) }}s · cancelled
        {{ cluster.stats.task_stats.cancelled }} · escalated
        {{ cluster.stats.task_stats.escalated }}
      </p>
    </section>
  </div>
</template>
