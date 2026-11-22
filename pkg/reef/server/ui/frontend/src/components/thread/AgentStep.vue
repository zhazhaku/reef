<script setup lang="ts">
/**
 * AgentStep.vue — 思维链 / 工具调用 / 工具结果 单步展示（阶段 B，B3）。
 *
 * - kind 图标 + 状态着色（thought=💭 思考块 / tool_call=🔧 工具卡 / tool_result=📦 结果）
 * - 每步可折叠/展开：
 *   - thought 文本默认展开，可点击标题折叠
 *   - tool_call 参数 JSON 默认折叠，展开看详情
 *   - tool_result 结果默认展开，可折叠
 * - 状态徽章：running（脉冲动画）/ done（✅）/ error（❌）
 */
import { computed, ref, watch } from 'vue'
import type { AgentStep } from '@/types/event'

const props = defineProps<{
  step: AgentStep
}>()

/** 每步独立折叠状态（保持组件内记忆，不因 upsert 重建而重置）。 */
const bodyExpanded = ref(true)

/** 新步骤初始按 kind 决定展开性：thought/tool_result 默认展开，tool_call 默认折叠参数。 */
watch(
  () => props.step.id,
  () => {
    bodyExpanded.value = props.step.kind !== 'tool_call'
  },
  { immediate: true },
)

const isRunning = computed(() => props.step.status === 'running')
const isError = computed(() => props.step.status === 'error')

const kindIcon = computed(() => {
  switch (props.step.kind) {
    case 'thought':
      return '💭'
    case 'tool_call':
      return '🔧'
    case 'tool_result':
      return '📦'
    default:
      return '🤖'
  }
})

const kindLabel = computed(() => {
  switch (props.step.kind) {
    case 'thought':
      return '思考'
    case 'tool_call':
      return '工具调用'
    case 'tool_result':
      return '工具结果'
    default:
      return '回复'
  }
})

const statusLabel = computed(() => {
  switch (props.step.status) {
    case 'running':
      return '执行中'
    case 'error':
      return '失败'
    default:
      return '完成'
  }
})

const statusTone = computed(() => {
  if (isError.value) return 'bg-red-500/10 text-red-400'
  if (isRunning.value) return 'bg-amber-500/10 text-amber-400'
  return 'bg-emerald-500/10 text-emerald-400'
})

/** tool_call 参数 JSON 的美化展示（折叠时只显示摘要行）。 */
const formattedArguments = computed(() => {
  if (!props.step.arguments) return ''
  try {
    const parsed = JSON.parse(props.step.arguments)
    return JSON.stringify(parsed, null, 2)
  } catch {
    return props.step.arguments
  }
})

/** 单行摘要（折叠状态 / 组头用）。 */
const summary = computed(() => {
  if (props.step.kind === 'tool_call') return props.step.name || '工具调用'
  if (props.step.kind === 'thought') return props.step.content.slice(0, 80)
  return props.step.content.slice(0, 120)
})
</script>

<template>
  <div
    class="agent-step rounded-lg border border-border bg-surface/60"
    :class="isRunning ? 'animate-pulse-soft' : ''"
    data-testid="agent-step"
  >
    <!-- 标题行（点击折叠/展开） -->
    <button
      type="button"
      class="flex w-full items-start gap-2 px-3 py-2 text-left"
      @click="bodyExpanded = !bodyExpanded"
    >
      <span class="mt-0.5 shrink-0 text-sm leading-5">{{ kindIcon }}</span>
      <span class="min-w-0 flex-1">
        <span class="flex flex-wrap items-center gap-x-2 gap-y-0.5">
          <span class="text-xs font-medium text-text">{{ kindLabel }}</span>
          <span v-if="step.name" class="truncate text-xs font-mono text-text/70">{{ step.name }}</span>
          <span
            class="inline-flex items-center gap-1 rounded-full px-1.5 py-0.5 text-[10px] leading-3"
            :class="statusTone"
          >
            <span v-if="isRunning" class="inline-block h-1.5 w-1.5 animate-ping rounded-full bg-amber-400" />
            <span v-else-if="isError">❌</span>
            <span v-else>✅</span>
            {{ statusLabel }}
          </span>
        </span>
        <!-- 折叠时显示摘要 -->
        <span v-if="!bodyExpanded" class="mt-0.5 block truncate text-xs text-text/50">{{ summary }}</span>
      </span>
      <span class="shrink-0 text-xs text-text/30 transition-transform" :class="bodyExpanded ? 'rotate-180' : ''">
        ▾
      </span>
    </button>

    <!-- 正文区（折叠时隐藏） -->
    <div v-if="bodyExpanded" class="border-t border-border/60 px-3 py-2">
      <!-- thought / tool_result：正文文本 -->
      <template v-if="step.kind === 'thought' || step.kind === 'tool_result'">
        <pre
          v-if="step.content"
          class="whitespace-pre-wrap break-words font-sans text-xs leading-relaxed text-text/90"
        >{{ step.content }}</pre>
        <span v-else class="text-xs text-text/40">（空）</span>
      </template>

      <!-- tool_call：参数 JSON（可再折叠，默认展示） -->
      <template v-if="step.kind === 'tool_call' && step.arguments">
        <pre
          class="mt-1 overflow-x-auto rounded bg-black/20 p-2 font-mono text-[11px] leading-4 text-text/80"
        >{{ formattedArguments }}</pre>
      </template>

      <!-- 子任务（parentId）标记 -->
      <span
        v-if="step.parentId"
        class="mt-1 inline-block rounded bg-border/40 px-1.5 py-0.5 text-[10px] text-text/50"
      >子任务 step_{{ step.parentId }}</span>
    </div>
  </div>
</template>
