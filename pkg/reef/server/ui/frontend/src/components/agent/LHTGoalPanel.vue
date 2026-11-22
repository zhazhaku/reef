<script setup lang="ts">
/**
 * LHTGoalPanel.vue — LHT 详情集成面板（R2-A）。
 *
 * 组合 P2-A 已交付的 ApprovalPanel / QuestionPanel / PlanCard / ContextMeter：
 *   - 顶部：Goal 元信息（标题 + StatusPill + Gate 名称 + 预算 ContextMeter 小尺寸）
 *   - 按 gate/状态条件渲染：
 *       WAIT_APPROVAL  → ApprovalPanel（审批门）
 *       需回复状态      → QuestionPanel（补充/回答输入）
 *       有计划          → PlanCard（执行计划）
 *   - 容错：goal 为 null → EmptyState；加载中 → Spinner；后端不可用不抛错。
 *
 * Props: goalId —— 父组件通过 lhtStore.select() 后传入。
 * Emits: updated —— 详情拉取/刷新成功后携带 LHTGoalDetail。
 */
import { computed, ref, watch } from 'vue'
import { useLHTStore } from '@/stores/lhtStore'
import type { LHTGoalDetail, LHTState } from '@/types/lht'
import ApprovalPanel from '@/components/agent/ApprovalPanel.vue'
import QuestionPanel from '@/components/agent/QuestionPanel.vue'
import PlanCard from '@/components/agent/PlanCard.vue'
import ContextMeter from '@/components/agent/ContextMeter.vue'
import StatusPill from '@/components/ui/StatusPill.vue'
import BaseBadge from '@/components/ui/BaseBadge.vue'
import Spinner from '@/components/ui/Spinner.vue'
import EmptyState from '@/components/ui/EmptyState.vue'

const props = defineProps<{
  goalId: string
}>()

const emit = defineEmits<{
  (e: 'updated', detail: LHTGoalDetail | null): void
}>()

const store = useLHTStore()

const localDetail = ref<LHTGoalDetail | null>(null)
const loading = ref(false)

/** 状态 → StatusPill 合法状态映射。 */
function pillStateOf(state: LHTState | undefined): 'connected' | 'running' | 'completed' | 'failed' | 'queued' {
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

/** Gate / 阶段显示名。 */
function gateLabelOf(state: LHTState | undefined): string {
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

/** 详情加载（后端不可用时返回 null，面板退化为 EmptyState，不抛错）。 */
async function load(): Promise<void> {
  if (!props.goalId) return
  loading.value = true
  try {
    localDetail.value = await store.get(props.goalId)
    emit('updated', localDetail.value)
  } finally {
    loading.value = false
  }
}

watch(
  () => props.goalId,
  (val, prev) => {
    if (val === prev) return
    localDetail.value = null
    void load()
  },
  { immediate: true },
)

// 子组件操作（approve/reject/reply）后 store.refreshGoal 会更新 current，
// 此处同步到面板本地，避免父组件手动刷新。
watch(
  () => store.current,
  (val) => {
    if (val && val.goal_id === props.goalId) localDetail.value = val
  },
)

/** 是否处于审批门（WAIT_APPROVAL）。 */
const isApprovalGate = computed(() => localDetail.value?.state === 'WAIT_APPROVAL')

/** 是否需要回复补充（砍门后仅 plan gate；WAIT_APPROVAL 由 ApprovalPanel 覆盖，终态/执行中不显示）。 */
const needsReply = computed(() => {
  const g = localDetail.value
  if (!g) return false
  const s = g.state
  if (s === 'COMPLETED' || s === 'ABORTED' || s === 'WAIT_APPROVAL' || s === 'EXECUTING') return false
  return true
})

/** 预算 tokens（ContextMeter 小尺寸；无预算时 limit=0 自动显示「—」）。 */
const budgetTokens = computed(() => ({
  used: localDetail.value?.budget?.used_tokens ?? 0,
  limit: localDetail.value?.budget?.max_tokens ?? 0,
}))

const gateTone = computed<'neutral' | 'success' | 'warning' | 'danger' | 'accent'>(() => {
  const s = localDetail.value?.state
  if (s === 'COMPLETED') return 'success'
  if (s === 'ESCALATED' || s === 'ABORTED') return 'danger'
  if (s === 'WAIT_APPROVAL') return 'warning'
  if (s === 'EXECUTING') return 'accent'
  return 'neutral'
})
</script>

<template>
  <div class="space-y-4" data-testid="lht-goal-panel">
    <!-- 加载中 -->
    <div
      v-if="loading && !localDetail"
      class="flex h-40 items-center justify-center text-text/50"
      data-testid="lht-panel-loading"
    >
      <Spinner size="md" />
    </div>

    <!-- 空状态 / 后端不可用 -->
    <EmptyState
      v-else-if="!localDetail"
      title="无 LHT 目标详情"
      description="该目标不存在或后端接口暂不可用。"
      data-testid="lht-panel-empty"
    />

    <template v-else>
      <!-- Goal 元信息 -->
      <div class="flex items-start justify-between gap-4 rounded-md border border-border bg-surface p-4">
        <div class="min-w-0 flex-1">
          <p class="truncate text-sm font-medium text-text">{{ localDetail.description || '未命名目标' }}</p>
          <p class="mt-1 truncate text-xs text-text/40">#{{ localDetail.goal_id }}</p>
        </div>
        <div class="flex shrink-0 items-center gap-2">
          <BaseBadge :tone="gateTone">{{ gateLabelOf(localDetail.state) }}</BaseBadge>
          <StatusPill :state="pillStateOf(localDetail.state)" />
        </div>
        <ContextMeter
          size="sm"
          :used="budgetTokens.used"
          :limit="budgetTokens.limit"
          label="预算 Tokens"
          class="shrink-0"
        />
      </div>

      <!-- 审批门（WAIT_APPROVAL） -->
      <ApprovalPanel
        v-if="isApprovalGate"
        :goal="localDetail"
        @approved="emit('updated', localDetail)"
        @rejected="emit('updated', localDetail)"
      />

      <!-- 需回复状态（PLANNING / PAUSED / ESCALATED） -->
      <QuestionPanel
        v-if="needsReply"
        :goal="localDetail"
        @replied="emit('updated', localDetail)"
      />

      <!-- 有计划 → 计划卡片 -->
      <PlanCard v-if="localDetail.plan" :plan="localDetail.plan" :budget="localDetail.budget ?? null" />
    </template>
  </div>
</template>
