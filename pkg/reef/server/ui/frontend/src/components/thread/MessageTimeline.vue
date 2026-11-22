<script setup lang="ts">
/**
 * MessageTimeline.vue — 消息时间流（重构：问题 1/2/6 + step 预留）。
 *
 * 重构要点：
 * 1. 修复消息重叠：放弃固定行高（ROW_HEIGHT=96px）自实现虚拟滚动 →
 *    改为整块流式布局（相对定位），每条消息高度由实际内容决定，长消息/多行消息绝不重叠。
 *    （保留：滚动到底部自动跟随、顶部触发 load-earlier、hasEarlier 分页守卫。）
 * 2. markdown 渲染：marked 解析 + DOMPurify 消毒（XSS 防护），样式见 styles/tailwind.css 的 .markdown-body。
 * 3. 步骤融入时间流：若 msg.step 存在（AgentStep），用步骤气泡样式渲染
 *    （kind=thought 💭 / tool_call 🔧 / tool_result 📦，参考 AgentStep.vue 样式）。
 */
import { nextTick, onMounted, ref, watch } from 'vue'
import DOMPurify from 'dompurify'
import { marked } from 'marked'
import type { ChatMessage } from '@/types/chat'
import type { AgentStep } from '@/types/event'
import BaseBadge from '@/components/ui/BaseBadge.vue'
import EmptyState from '@/components/ui/EmptyState.vue'
import Spinner from '@/components/ui/Spinner.vue'

const props = withDefaults(
  defineProps<{
    messages: ChatMessage[]
    loading?: boolean
    /** 是否还有更早消息（false 时停止触发 load-earlier）。 */
    hasEarlier?: boolean
    /** 问题1：顶部「N 步」toggle——true=全部展开，false=全部收起（来自 ThreadView）。 */
    allStepsExpanded?: boolean
  }>(),
  {
    loading: false,
    hasEarlier: true,
    allStepsExpanded: true,
  },
)

const emit = defineEmits<{
  (e: 'load-earlier'): void
}>()

/** 触发「加载更早」的顶部距离阈值（px）。 */
const LOAD_EARLIER_THRESHOLD = 160

const containerRef = ref<HTMLElement | null>(null)
const viewportRef = ref<HTMLElement | null>(null)
const userScrolledUp = ref(false)

// marked 配置：GFM + 换行转 <br>（对长文本友好）。
marked.setOptions({ gfm: true, breaks: true })

/** 渲染 markdown → DOMPurify 消毒后的安全 HTML。 */
function renderMarkdown(content: string): string {
  if (!content) return ''
  const raw = marked.parse(content, { async: false }) as string
  return DOMPurify.sanitize(raw)
}

function handleScroll(): void {
  const el = viewportRef.value
  if (!el) return

  // 用户是否向上滚动（距底部 > 120px 视为用户浏览历史）。
  userScrolledUp.value = el.scrollHeight - el.scrollTop - el.clientHeight > 120

  // 滚动到顶部附近 → 加载更早（无更早消息时停止触发）。
  if (
    el.scrollTop < LOAD_EARLIER_THRESHOLD &&
    props.messages.length > 0 &&
    props.hasEarlier
  ) {
    emit('load-earlier')
  }
}

async function scrollToBottom(smooth = false): Promise<void> {
  await nextTick()
  const el = viewportRef.value
  if (!el) return
  el.scrollTo({ top: el.scrollHeight, behavior: smooth ? 'smooth' : 'auto' })
  userScrolledUp.value = false
}

/** 新消息到达且用户未向上滚动时自动滚到底部。 */
watch(
  () => props.messages.length,
  async (n, prev) => {
    if (n > (prev ?? 0) && !userScrolledUp.value) {
      await scrollToBottom(true)
    }
  },
)

onMounted(async () => {
  await scrollToBottom(false)
})

/** 角色显示名。 */
function roleLabel(senderType: string): string {
  switch (senderType) {
    case 'user':
      return '用户'
    case 'agent':
      return 'Agent'
    case 'system':
      return '系统'
    default:
      return senderType
  }
}

function toneOf(senderType: string): 'accent' | 'neutral' | 'warning' {
  if (senderType === 'user') return 'accent'
  if (senderType === 'system') return 'warning'
  return 'neutral'
}

/* ── 步骤气泡（step 类型消息，参考 AgentStep.vue 样式） ── */

function stepIcon(kind: AgentStep['kind']): string {
  switch (kind) {
    case 'thought':
      return '💭'
    case 'tool_call':
      return '🔧'
    case 'tool_result':
      return '📦'
    default:
      return '🤖'
  }
}

function stepLabel(kind: AgentStep['kind']): string {
  switch (kind) {
    case 'thought':
      return '思考'
    case 'tool_call':
      return '工具调用'
    case 'tool_result':
      return '工具结果'
    default:
      return '回复'
  }
}

function stepStatusLabel(status: AgentStep['status']): string {
  switch (status) {
    case 'running':
      return '执行中'
    case 'error':
      return '失败'
    default:
      return '完成'
  }
}

function stepStatusTone(status: AgentStep['status']): string {
  if (status === 'error') return 'bg-red-500/10 text-red-400'
  if (status === 'running') return 'bg-amber-500/10 text-amber-400'
  return 'bg-emerald-500/10 text-emerald-400'
}

/** tool_call 参数 JSON 的美化展示。 */
function prettyArguments(argumentsStr?: string): string {
  if (!argumentsStr) return ''
  try {
    return JSON.stringify(JSON.parse(argumentsStr), null, 2)
  } catch {
    return argumentsStr
  }
}

/* ── 问题1：step 折叠交互 ─────────────────────────────────────────────
 * 每个 step 独立折叠状态（Map<stepId, boolean>，不因 upsert/消息更新重置）。
 * 显示规则：
 *  - 全局 allStepsExpanded=false（顶部「N 步」收起）→ 所有 step 正文折叠，仅标题行。
 *  - 全局 allStepsExpanded=true → 按个人状态：手动折叠的保持折叠；
 *    未手动操作时 thought/tool_result 默认展开、tool_call 参数默认折叠。
 * 标题行始终保留（图标 + name + status），点击标题切换该 step 正文折叠/展开。
 */
const collapsedSteps = ref(new Map<string, boolean>())

/** 某 step 正文是否可见。 */
function isStepBodyVisible(step: AgentStep): boolean {
  if (!props.allStepsExpanded) return false
  const manual = collapsedSteps.value.get(step.id)
  if (manual !== undefined) return manual
  // 默认：thought / tool_result 展开；tool_call 参数默认折叠（点击标题展开看详情）。
  return step.kind !== 'tool_call'
}

/** 点击标题行切换该 step 折叠/展开。 */
function toggleStepBody(step: AgentStep): void {
  const next = !isStepBodyVisible(step)
  const map = new Map(collapsedSteps.value)
  map.set(step.id, next)
  collapsedSteps.value = map
}
</script>

<template>
  <div ref="containerRef" class="relative flex-1 overflow-hidden">
    <EmptyState
      v-if="!loading && messages.length === 0"
      title="暂无消息"
      description="这个会话还没有消息。"
    />
    <div
      v-else
      ref="viewportRef"
      class="h-full overflow-y-auto overflow-x-hidden"
      data-testid="message-viewport"
      @scroll.passive="handleScroll"
    >
      <!-- 顶部「加载更早」提示（可点击主动加载；滚动到顶时也会自动触发） -->
      <div
        v-if="hasEarlier && messages.length > 0"
        class="sticky top-0 z-10 flex justify-center pt-1"
      >
        <button
          class="rounded-full border border-border bg-surface/80 px-3 py-1 text-xs text-text/70 transition-colors hover:bg-accent/10 hover:text-text"
          data-testid="load-earlier-btn"
          @click="emit('load-earlier')"
        >
          加载更早
        </button>
      </div>

      <!-- 消息列表：整块流式布局（相对定位），高度由内容决定，长消息不重叠。 -->
      <div class="flex min-w-0 flex-col gap-2 px-4 py-2" data-testid="message-list">
        <div
          v-for="(msg, i) in messages"
          :key="msg.id || `${msg.timestamp}-${i}`"
          class="message-item"
          data-testid="message-item"
        >
          <!-- 步骤类型消息：step 气泡（kind=thought/tool_call/tool_result） -->
          <div
            v-if="msg.step"
            class="agent-step rounded-lg border border-border bg-surface/60"
            data-testid="message-step"
          >
            <!-- 标题行：图标 + name + status；点击折叠/展开正文（问题1）。 -->
            <button
              type="button"
              class="flex w-full cursor-pointer items-start gap-2 px-3 py-2 text-left transition-colors hover:bg-surface"
              data-testid="message-step-toggle"
              @click="toggleStepBody(msg.step)"
            >
              <span class="mt-0.5 shrink-0 text-sm leading-5">{{ stepIcon(msg.step.kind) }}</span>
              <div class="min-w-0 flex-1">
                <div class="flex flex-wrap items-center gap-x-2 gap-y-0.5">
                  <span class="text-xs font-medium text-text">{{ stepLabel(msg.step.kind) }}</span>
                  <span v-if="msg.step.name" class="truncate font-mono text-xs text-text/70">{{
                    msg.step.name
                  }}</span>
                  <span
                    class="inline-flex items-center gap-1 rounded-full px-1.5 py-0.5 text-[10px] leading-3"
                    :class="stepStatusTone(msg.step.status)"
                  >
                    <span
                      v-if="msg.step.status === 'running'"
                      class="inline-block h-1.5 w-1.5 animate-ping rounded-full bg-amber-400"
                    />
                    <span v-else-if="msg.step.status === 'error'">❌</span>
                    <span v-else>✅</span>
                    {{ stepStatusLabel(msg.step.status) }}
                  </span>
                  <span class="ml-auto text-[10px] text-text/40">{{
                    isStepBodyVisible(msg.step) ? '▼' : '▶'
                  }}</span>
                </div>
              </div>
            </button>

            <!-- 正文（thought / tool_result / tool_call 参数）：可折叠，v-show 保留状态。 -->
            <div v-show="isStepBodyVisible(msg.step)" data-testid="message-step-body">
              <p
                v-if="msg.step.kind !== 'tool_call'"
                class="break-words whitespace-pre-wrap px-3 pb-2 text-xs leading-5 text-text/80"
                data-testid="message-step-content"
              >{{ msg.step.content }}</p>

              <!-- tool_call：参数 JSON（默认折叠，点击标题展开看详情）。 -->
              <pre
                v-if="msg.step.kind === 'tool_call' && msg.step.arguments"
                class="mx-3 mb-2 min-w-0 overflow-x-auto rounded bg-black/20 p-2 font-mono text-[11px] leading-4 text-text/80"
                data-testid="message-step-arguments"
              >{{ prettyArguments(msg.step.arguments) }}</pre>
            </div>
          </div>

          <!-- 普通消息：角色气泡 + markdown 内容 -->
          <div
            v-else
            class="flex min-w-0 flex-col gap-1 rounded-lg border border-border bg-surface p-3"
            :class="msg.sender_type === 'user' ? 'ml-12' : 'mr-12'"
            data-testid="message-bubble"
          >
            <div class="flex flex-wrap items-center gap-2">
              <BaseBadge :tone="toneOf(msg.sender_type)">{{ roleLabel(msg.sender_type) }}</BaseBadge>
              <span class="text-xs text-text/40">{{ msg.sender }}</span>
              <span class="text-xs text-text/30">{{ new Date(msg.timestamp).toLocaleTimeString() }}</span>
              <span v-if="msg.pending" class="text-xs text-text/40">发送中…</span>
              <BaseBadge v-else-if="msg.failed" tone="danger">发送失败</BaseBadge>
            </div>
            <!-- markdown 渲染（已消毒） -->
            <div
              class="markdown-body"
              data-testid="message-content"
              v-html="renderMarkdown(msg.content)"
            ></div>
          </div>
        </div>
      </div>

      <div v-if="loading" class="flex justify-center py-4">
        <Spinner size="sm" />
      </div>
    </div>
  </div>
</template>
