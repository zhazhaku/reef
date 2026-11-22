<script setup lang="ts">
/**
 * LHTListView.vue — LHT 目标总览页（R2-A，路由 /lht）。
 *
 * 布局：左侧目标列表 + 右侧选中目标详情集成面板（LHTGoalPanel）。
 * 交互：点击列表项 → lhtStore.select(goalId) → LHTGoalPanel 自动拉取详情。
 * 容错：loading → Spinner；空列表 → EmptyState；后端不可用 → 空态不抛错。
 */
import { computed, onMounted } from 'vue'
import { useLHTStore } from '@/stores/lhtStore'
import type { LHTState } from '@/types/lht'
import LHTGoalPanel from '@/components/agent/LHTGoalPanel.vue'
import StatusPill from '@/components/ui/StatusPill.vue'
import BaseBadge from '@/components/ui/BaseBadge.vue'
import Spinner from '@/components/ui/Spinner.vue'
import EmptyState from '@/components/ui/EmptyState.vue'

const store = useLHTStore()

const selectedGoalId = computed(() => store.selectedGoalId)

/** 列表状态 → StatusPill 状态。 */
function pillStateOf(state: LHTState): 'connected' | 'running' | 'completed' | 'failed' | 'queued' {
  switch (state) {
    case 'EXECUTING':
      return 'running'
    case 'COMPLETED':
      return 'completed'
    case 'ESCALATED':
    case 'ABORTED':
      return 'failed'
    case 'PLANNING':
    case 'WAIT_APPROVAL':
    case 'PAUSED':
    default:
      return 'queued'
  }
}

/** Gate 显示名。 */
function gateLabelOf(state: LHTState): string {
  switch (state) {
    case 'PLANNING':
      return '计划生成中'
    case 'WAIT_APPROVAL':
      return '计划审批'
    case 'EXECUTING':
      return '执行中'
    case 'COMPLETED':
      return '已完成'
    case 'PAUSED':
      return '已暂停'
    case 'ESCALATED':
      return '已升级'
    case 'ABORTED':
      return '已中止'
    default:
      return '—'
  }
}

/** 列表项附加信息（计划数 / 预算使用率）。 */
function itemMeta(goalId: string): { planCount: string; budgetPct: string } {
  if (store.current?.goal_id !== goalId) return { planCount: '—', budgetPct: '—' }
  const plan = store.current.plan
  const budget = store.current.budget
  const planCount = plan ? String(plan.tasks.length) : '—'
  let budgetPct = '—'
  if (budget && budget.max_rounds > 0) {
    budgetPct = `${Math.round((budget.used_rounds / budget.max_rounds) * 100)}%`
  }
  return { planCount, budgetPct }
}

async function refresh(): Promise<void> {
  await store.list()
  // 刷新后若选中项已不存在，自动回落到第一个。
  const sel = store.selectedGoalId
  if (store.goals.length > 0 && (!sel || !store.goals.some((g) => g.goal_id === sel))) {
    store.select(store.goals[0].goal_id)
  }
}

function handleSelect(goalId: string): void {
  store.select(goalId)
}

function handlePanelUpdated(): void {
  // 详情刷新后 store.current 已同步，无需额外处理。
}

onMounted(() => {
  void refresh()
})
</script>

<template>
  <div class="flex h-full">
    <!-- 左侧：目标列表 -->
    <aside class="flex w-80 shrink-0 flex-col border-r border-border bg-surface">
      <div class="flex h-14 items-center justify-between border-b border-border px-4">
        <h1 class="text-sm font-semibold text-text">LHT 目标</h1>
        <button
          class="rounded-md border border-border bg-surface px-3 py-1.5 text-xs text-text transition-colors hover:bg-border/40"
          :disabled="store.loading"
          data-testid="lht-refresh"
          @click="refresh"
        >
          {{ store.loading ? '刷新中…' : '刷新' }}
        </button>
      </div>

      <div class="flex-1 overflow-y-auto p-2">
        <div
          v-if="store.loading && store.goals.length === 0"
          class="flex h-40 items-center justify-center text-text/50"
          data-testid="lht-list-loading"
        >
          <Spinner size="md" />
        </div>

        <EmptyState
          v-else-if="store.goals.length === 0"
          title="暂无 LHT 目标"
          description="集群中还没有 LHT 目标，或后端接口暂不可用。"
          data-testid="lht-list-empty"
        />

        <ul v-else class="space-y-1">
          <li
            v-for="goal in store.goals"
            :key="goal.goal_id"
            class="cursor-pointer rounded-md border px-3 py-2.5 transition-colors"
            :class="
              goal.goal_id === selectedGoalId
                ? 'border-accent/40 bg-accent/10'
                : 'border-transparent hover:bg-border/40'
            "
            role="button"
            :data-testid="`lht-item-${goal.goal_id}`"
            @click="handleSelect(goal.goal_id)"
          >
            <div class="flex items-center justify-between gap-2">
              <span class="truncate text-sm font-medium text-text">
                {{ goal.description || '未命名目标' }}
              </span>
              <StatusPill :state="pillStateOf(goal.state)" class="shrink-0" />
            </div>
            <div class="mt-1 flex items-center justify-between gap-2 text-xs text-text/40">
              <span class="truncate">
                <BaseBadge tone="neutral">{{ gateLabelOf(goal.state) }}</BaseBadge>
              </span>
              <span class="shrink-0 tabular-nums">
                计划 {{ itemMeta(goal.goal_id).planCount }} · 预算 {{ itemMeta(goal.goal_id).budgetPct }}
              </span>
            </div>
          </li>
        </ul>
      </div>
    </aside>

    <!-- 右侧：详情 + 交互 -->
    <section class="flex-1 overflow-y-auto p-4">
      <div
        v-if="!selectedGoalId"
        class="flex h-full items-center justify-center text-text/40"
        data-testid="lht-panel-unselected"
      >
        <EmptyState title="选择一个 LHT 目标" description="从左侧列表选择目标查看详情与交互面板。" />
      </div>

      <LHTGoalPanel
        v-else
        :key="selectedGoalId"
        :goal-id="selectedGoalId"
        @updated="handlePanelUpdated"
      />
    </section>
  </div>
</template>
