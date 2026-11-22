<script setup lang="ts">
/**
 * StepGroup.vue — 一次 turn 的 step group（B4：thought→tool_call→tool_result 串联）。
 *
 * - 组头显示工具名/状态汇总，可折叠/展开整组（默认展开）
 * - 组内按 sequence 平铺渲染 AgentStep；parentId 非空的子任务缩进嵌套展示
 * - 状态汇总：任一 error → ❌ 失败；任一 running → ⏳ 执行中；否则 ✅ 完成
 */
import { computed, ref, watch } from 'vue'
import type { AgentStep as AgentStepType } from '@/types/event'
import AgentStep from '@/components/thread/AgentStep.vue'

const props = defineProps<{
  steps: AgentStepType[]
}>()

const groupExpanded = ref(true)

/** 新组到达默认展开；切换组时保持用户选择。 */
watch(
  () => props.steps[0]?.id,
  () => {
    groupExpanded.value = true
  },
)

const sortedSteps = computed(() =>
  [...props.steps].sort((a, b) => a.sequence - b.sequence),
)

/** 组内子任务（parentId 非空）——嵌套缩进渲染。 */
const rootSteps = computed(() => sortedSteps.value.filter((s) => !s.parentId))
const childSteps = computed(() => sortedSteps.value.filter((s) => s.parentId))

const groupStatus = computed<'done' | 'running' | 'error'>(() => {
  const statuses = props.steps.map((s) => s.status)
  if (statuses.includes('error')) return 'error'
  if (statuses.includes('running')) return 'running'
  return 'done'
})

const groupStatusLabel = computed(() => {
  switch (groupStatus.value) {
    case 'error':
      return '失败'
    case 'running':
      return '执行中'
    default:
      return '完成'
  }
})

const groupStatusTone = computed(() => {
  switch (groupStatus.value) {
    case 'error':
      return 'bg-red-500/10 text-red-400'
    case 'running':
      return 'bg-amber-500/10 text-amber-400'
    default:
      return 'bg-emerald-500/10 text-emerald-400'
  }
})

/** 组头摘要：优先第一个工具名，否则首个非空内容。 */
const groupSummary = computed(() => {
  const tool = props.steps.find((s) => s.kind === 'tool_call' && s.name)
  if (tool?.name) return tool.name
  const thought = props.steps.find((s) => s.kind === 'thought' && s.content)
  if (thought) return thought.content.slice(0, 60)
  return `#${props.steps[0]?.id ?? ''}`
})
</script>

<template>
  <div
    class="step-group rounded-lg border border-border bg-surface/40"
    data-testid="step-group"
  >
    <!-- 组头：点击折叠/展开整组 -->
    <button
      type="button"
      class="flex w-full items-center gap-2 px-3 py-2 text-left"
      @click="groupExpanded = !groupExpanded"
    >
      <span class="text-xs font-semibold text-text">🔄 执行步骤</span>
      <span class="truncate text-xs text-text/60">{{ groupSummary }}</span>
      <span
        class="ml-auto inline-flex shrink-0 items-center gap-1 rounded-full px-1.5 py-0.5 text-[10px] leading-3"
        :class="groupStatusTone"
      >
        <span v-if="groupStatus === 'running'" class="inline-block h-1.5 w-1.5 animate-ping rounded-full bg-amber-400" />
        <span v-else-if="groupStatus === 'error'">❌</span>
        <span v-else>✅</span>
        {{ groupStatusLabel }}
      </span>
      <span class="shrink-0 text-xs text-text/30 transition-transform" :class="groupExpanded ? 'rotate-180' : ''">
        ▾
      </span>
    </button>

    <!-- 组内步骤（折叠时隐藏） -->
    <div v-if="groupExpanded" class="space-y-1 border-t border-border/60 px-2 py-2">
      <AgentStep v-for="step in rootSteps" :key="step.id" :step="step" />
      <!-- 子任务（parentId）嵌套：缩进 + 左侧连接线 -->
      <div v-if="childSteps.length > 0" class="ml-3 space-y-1 border-l border-border/50 pl-2">
        <AgentStep v-for="step in childSteps" :key="step.id" :step="step" />
      </div>
    </div>
  </div>
</template>
