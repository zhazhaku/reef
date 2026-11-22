<script setup lang="ts">
import { computed } from 'vue'
import BaseCard from '@/components/ui/BaseCard.vue'
import StatusPill from '@/components/ui/StatusPill.vue'
import EmptyState from '@/components/ui/EmptyState.vue'
import type { LHTPlan, LHTTaskNode, LHTBudget, LHTState } from '@/types/lht'

const props = withDefaults(
  defineProps<{
    plan: LHTPlan | null
    /** 预算（来自 goal.budget；LHTPlan 本身不含 budget，故单独传入）。 */
    budget?: LHTBudget | null
  }>(),
  {
    budget: null,
  },
)

/** LHT 任务节点状态 → StatusPill 状态映射。 */
function pillState(state: LHTState): 'connected' | 'running' | 'completed' | 'failed' | 'queued' {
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

/** 预算使用率（0-100+，超支可能 >100）。 */
const budgetPercent = computed<number>(() => {
  const b = props.budget
  if (!b || b.max_rounds <= 0) return 0
  return Math.round((b.used_rounds / b.max_rounds) * 100)
})

/** 进度条颜色：正常=accent、>80%=warning、超支(>=100%)=danger。 */
const budgetTone = computed<'accent' | 'warning' | 'danger'>(() => {
  if (budgetPercent.value >= 100) return 'danger'
  if (budgetPercent.value > 80) return 'warning'
  return 'accent'
})

const budgetText = computed<string>(() => {
  const b = props.budget
  if (!b) return '暂无预算'
  return `${b.used_rounds} / ${b.max_rounds} 轮 · ${b.used_tokens} / ${b.max_tokens} tokens`
})

function depLabel(node: LHTTaskNode): string {
  if (!node.dependencies || node.dependencies.length === 0) return ''
  return `依赖: ${node.dependencies.join(', ')}`
}
</script>

<template>
  <BaseCard v-if="plan">
    <template #header>
      <div class="flex items-center justify-between gap-2">
        <span>计划 v{{ plan.plan_version }}</span>
        <StatusPill state="queued" :label="`${plan.tasks.length} 个子任务`" />
      </div>
    </template>

    <div class="space-y-4">
      <!-- 子任务列表 -->
      <ul class="divide-y divide-border rounded-md border border-border">
        <li
          v-for="node in plan.tasks"
          :key="node.task_id"
          class="flex items-start justify-between gap-3 px-3 py-2"
        >
          <div class="min-w-0">
            <p class="truncate text-sm text-text">{{ node.description || node.task_id }}</p>
            <p class="mt-0.5 text-xs text-text/50">
              {{ node.task_id }}
              <span v-if="depLabel(node)"> · {{ depLabel(node) }}</span>
            </p>
          </div>
          <StatusPill :state="pillState(node.state)" class="shrink-0" />
        </li>
      </ul>

      <!-- 预算进度条 -->
      <div v-if="budget">
        <div class="mb-1 flex items-center justify-between text-xs text-text/60">
          <span>预算消耗</span>
          <span>{{ budgetText }}</span>
        </div>
        <div class="h-2 overflow-hidden rounded-full bg-border/60">
          <div
            class="h-full rounded-full transition-all"
            :class="{
              'bg-accent': budgetTone === 'accent',
              'bg-warning': budgetTone === 'warning',
              'bg-danger': budgetTone === 'danger',
            }"
            :style="{ width: `${Math.min(budgetPercent, 100)}%` }"
          />
        </div>
        <p
          v-if="budgetPercent >= 100"
          class="mt-1 text-xs text-danger"
        >
          预算已超支
        </p>
        <p v-else-if="budgetPercent > 80" class="mt-1 text-xs text-warning">
          预算接近上限
        </p>
      </div>
      <p v-else class="text-xs text-text/50">{{ budgetText }}</p>
    </div>
  </BaseCard>
  <EmptyState v-else title="暂无计划" description="该目标尚未生成执行计划。" />
</template>
