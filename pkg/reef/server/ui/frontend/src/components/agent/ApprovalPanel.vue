<script setup lang="ts">
import { computed, ref } from 'vue'
import BaseButton from '@/components/ui/BaseButton.vue'
import BaseCard from '@/components/ui/BaseCard.vue'
import BaseBadge from '@/components/ui/BaseBadge.vue'
import Spinner from '@/components/ui/Spinner.vue'
import EmptyState from '@/components/ui/EmptyState.vue'
import { useLHTStore } from '@/stores/lhtStore'
import type { LHTGoalDetail, LHTOperationResult } from '@/types/lht'

const props = withDefaults(
  defineProps<{
    goal: LHTGoalDetail | null
    /** 面板是否渲染（父组件可控制显隐）。 */
    visible?: boolean
  }>(),
  {
    visible: true,
  },
)

const emit = defineEmits<{
  (e: 'approved', result: LHTOperationResult): void
  (e: 'rejected', result: LHTOperationResult): void
}>()

const store = useLHTStore()

const approving = ref(false)
const rejecting = ref(false)
const resultState = ref<'success' | 'error' | null>(null)
const resultMessage = ref('')

/** 当前 Gate 显示名（基于 Goal 状态）。 */
const gateLabel = computed(() => {
  switch (props.goal?.state) {
    case 'WAIT_APPROVAL':
      return '计划审批'
    case 'PLANNING':
      return '计划生成中'
    case 'EXECUTING':
      return '执行中'
    case 'PAUSED':
      return '已暂停'
    case 'ESCALATED':
      return '已升级'
    case 'ABORTED':
      return '已中止'
    case 'COMPLETED':
      return '已完成'
    default:
      return '—'
  }
})

/** 计划摘要（版本 + 子任务数）。 */
const planSummary = computed(() => {
  const plan = props.goal?.plan
  if (!plan) return ''
  return `计划 v${plan.plan_version} · ${plan.tasks.length} 个子任务`
})

/** 审批门是否打开（仅 WAIT_APPROVAL 可操作）。 */
const gateOpen = computed(() => props.goal?.state === 'WAIT_APPROVAL')

async function handleApprove(): Promise<void> {
  if (!props.goal || approving.value || rejecting.value) return
  approving.value = true
  resultState.value = null
  resultMessage.value = ''
  try {
    const result = await store.approve(props.goal.goal_id)
    resultState.value = result.ok ? 'success' : 'error'
    resultMessage.value = result.message ?? (result.ok ? '已批准' : '审批失败')
    emit('approved', result)
  } catch (err) {
    resultState.value = 'error'
    resultMessage.value = err instanceof Error ? err.message : String(err)
  } finally {
    approving.value = false
  }
}

async function handleReject(): Promise<void> {
  if (!props.goal || approving.value || rejecting.value) return
  rejecting.value = true
  resultState.value = null
  resultMessage.value = ''
  try {
    const result = await store.reject(props.goal.goal_id)
    resultState.value = result.ok ? 'success' : 'error'
    resultMessage.value = result.message ?? (result.ok ? '已打回' : '打回失败')
    emit('rejected', result)
  } catch (err) {
    resultState.value = 'error'
    resultMessage.value = err instanceof Error ? err.message : String(err)
  } finally {
    rejecting.value = false
  }
}
</script>

<template>
  <BaseCard v-if="visible && goal">
    <template #header>
      <div class="flex items-center justify-between gap-2">
        <span>审批门禁</span>
        <BaseBadge :tone="gateOpen ? 'warning' : 'neutral'">{{ gateLabel }}</BaseBadge>
      </div>
    </template>

    <div class="space-y-3">
      <p class="text-sm font-medium text-text">{{ goal.description }}</p>
      <p v-if="planSummary" class="text-xs text-text/60">{{ planSummary }}</p>

      <p v-if="resultState" class="text-xs">
        <BaseBadge :tone="resultState === 'success' ? 'success' : 'danger'">
          {{ resultMessage }}
        </BaseBadge>
      </p>

      <div class="flex items-center gap-2">
        <BaseButton
          variant="primary"
          :disabled="approving || rejecting || !gateOpen"
          @click="handleApprove"
        >
          <span class="inline-flex items-center gap-1.5">
            <Spinner v-if="approving" size="sm" />
            <span>{{ approving ? '批准中…' : '批准' }}</span>
          </span>
        </BaseButton>
        <BaseButton
          variant="danger"
          :disabled="approving || rejecting || !gateOpen"
          @click="handleReject"
        >
          <span class="inline-flex items-center gap-1.5">
            <Spinner v-if="rejecting" size="sm" />
            <span>{{ rejecting ? '拒绝中…' : '拒绝' }}</span>
          </span>
        </BaseButton>
      </div>

      <p v-if="!gateOpen" class="text-xs text-text/50">
        仅 WAIT_APPROVAL 状态可执行批准/拒绝
      </p>
    </div>
  </BaseCard>
  <EmptyState v-else-if="visible" title="无待审批目标" description="当前没有需要审批的 LHT 目标。" />
</template>
