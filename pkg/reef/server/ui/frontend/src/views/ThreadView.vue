<script setup lang="ts">
/**
 * ThreadView.vue — 会话详情页（核心）。
 *
 * 路由参数 :taskId → 定位 task → clusterStore.refreshAll() →
 * listChatMessages(taskId) → eventsStore 订阅 task_update 增量。
 * 布局：ThreadSidebar（左）+ MessageTimeline（中）+ Composer（底）。
 *
 * LHT 集成（P2-A）：若任务关联 LHT goal（通过 clusterStore.tasks 或目标探测），
 * 在消息区上方渲染 ApprovalPanel / PlanCard（P2-A 组件已合入，可直接 import）。
 */
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { useClusterStore } from '@/stores/clusterStore'
import { useEventsStore } from '@/stores/eventsStore'
import { fetchChatMessages, sendChatMessage, DEFAULT_PAGE_LIMIT } from '@/api/chat'
import type { ChatMessage } from '@/types/chat'
import type { TaskDetail } from '@/types/task'
import type { AgentStep, AgentStepEventData } from '@/types/event'
import { normalizeAgentStep } from '@/types/event'
import ThreadSidebar from '@/components/thread/ThreadSidebar.vue'
import MessageTimeline from '@/components/thread/MessageTimeline.vue'
import Composer from '@/components/thread/Composer.vue'
import EmptyState from '@/components/ui/EmptyState.vue'
import Spinner from '@/components/ui/Spinner.vue'
// P2-A 已合入：LHT 交互组件（条件渲染，非必须）。
import ApprovalPanel from '@/components/agent/ApprovalPanel.vue'
import PlanCard from '@/components/agent/PlanCard.vue'
import type { LHTGoalDetail } from '@/types/lht'

const route = useRoute()
const cluster = useClusterStore()
const events = useEventsStore()

const taskId = computed(() => (route.params.taskId as string) ?? '')
const messages = ref<ChatMessage[]>([])
const messagesLoading = ref(true)
/** R2-B：是否还有更早消息（初始 false 防止空消息区触发加载；loadMessages 满页时置 true，分页返回空或 <limit 时置 false）。 */
const hasEarlier = ref(false)
const loadingEarlier = ref(false)
const sending = ref(false)
const activeLHTGoal = ref<LHTGoalDetail | null>(null)
const lhtChecking = ref(false)

// ── 阶段 B（B3/B4）：思维链 / 工具执行步骤 ────────────────────────────────
/** 步骤表（stepId → AgentStep，SSE 增量 upsert）。 */
const agentSteps = ref(new Map<string, AgentStep>())

/** 问题1：顶部「N 步」toggle——true=全部展开（默认），false=全部收起。传给 MessageTimeline。 */
const allStepsExpanded = ref(true)

/** 问题1：切换全部步骤展开/收起（点顶部统计按钮）。 */
function toggleAllSteps(): void {
  allStepsExpanded.value = !allStepsExpanded.value
}

/** 当前会话 ID（可选）。桥接层事件带 sessionId；当 route 显式携带 session 时精确过滤。 */
const currentSessionId = computed(() => {
  const raw = route.query.session
  return typeof raw === 'string' && raw ? raw : ''
})

/** 事件会话匹配：主按 taskId，若当前已知 sessionId 且事件带 sessionId 则精确过滤。 */
function matchesCurrentStepEvent(evt: AgentStepEventData): boolean {
  if (evt.taskId && evt.taskId !== taskId.value) return false
  if (currentSessionId.value && evt.sessionId && evt.sessionId !== currentSessionId.value) return false
  return true
}

/** 原始 message_kind 别名（桥接层可能保留 tool_calls / tool_feedback）。 */
function toKindAlias(kind: AgentStep['kind']): string {
  switch (kind) {
    case 'tool_call':
      return 'tool_calls'
    case 'tool_result':
      return 'tool_feedback'
    default:
      return kind
  }
}

/** 按 stepId upsert：新增或更新 status（running → done/error 流转）。 */
function upsertStep(step: AgentStep): void {
  const map = agentSteps.value
  const existing = map.get(step.id)
  if (existing) {
    // 保留旧内容，仅推进状态/补充字段（同一 step 的增量更新）。
    map.set(step.id, { ...existing, ...step, status: step.status })
  } else {
    map.set(step.id, step)
  }
  // 触发响应式更新（Map 原地 set 需要替换引用才能触发 Vue 响应式）。
  agentSteps.value = new Map(map)
}

/** B-1：SSE 增量 upsert 入口——归一化 + 会话过滤后写入 agentSteps。 */
function upsertAgentStep(evt: AgentStepEventData): void {
  const step = normalizeAgentStep(evt, taskId.value, currentSessionId.value)
  if (!step || !matchesCurrentStepEvent(evt)) return
  upsertStep(step)
}

/**
 * B-1：步骤回放——把 chatroom 消息中带 step 字段的条目重建进 agentSteps。
 *
 * 后端（Task-1 B-1）把 agent 的 thought/tool_call/tool_result 步骤作为带 Step
 * 标记的 ChatMessage 持久化到 chatroom；切回会话时 loadMessages 拿到的列表里
 * 就包含这些条目。这里按 stepId upsert（与实时 SSE upsert 共用 upsertStep），
 * 使步骤在切回后完整重现（Q1-2 完整保留）。
 *
 * 返回过滤后的消息列表：所有带 step 的条目（含 assistant 最终回复）均已回放进
 * agentSteps，由 timelineMessages 的 stepMsgs 统一渲染为步骤气泡；若再留在
 * messages 会与 stepMsgs 重复渲染，故全部剔除。
 */
function replayStepsFromMessages(list: ChatMessage[]): ChatMessage[] {
  const kept: ChatMessage[] = []
  for (const m of list) {
    if (m.step?.id) {
      upsertStep(m.step)
    } else {
      kept.push(m)
    }
  }
  return kept
}

/**
 * 问题5：tool_call 状态兜底。
 *
 * 后端 agents.defaults.tool_feedback.enabled=false 时 agent 不发布 tool_feedback，
 * 桥接层就收不到 agent_tool_result → 前端 tool_call 步骤永远 running。
 * 这里在收到最终回复（chat_message / chatroom_message）时，把当前会话所有
 * status=running 的 tool_call 步骤标记为 done——即使 tool_feedback 未推送也能正确收尾。
 */
function markRunningToolsDone(): void {
  let changed = false
  const map = agentSteps.value
  for (const [id, step] of map) {
    if (step.kind === 'tool_call' && step.status === 'running') {
      map.set(id, { ...step, status: 'done' })
      changed = true
    }
  }
  if (changed) agentSteps.value = new Map(map)
}

const currentTask = computed<TaskDetail | undefined>(() =>
  (cluster.tasks ?? []).find((t) => t.id === taskId.value),
)

/**
 * 会话时间线消息 = 任务指令/结果（兜底展示）+ chatroom 消息。
 *
 * 后端 MemoryChatStore 仅存用户经 /send 主动发送的消息；任务本身
 * （instruction / result）从不写入 chatroom，导致会话打开总是"暂无消息"。
 * 这里把任务的指令（user 气泡）与结果文本（agent 气泡）合成展示，
 * 保证无论任务完成与否都能看到内容。
 */
const timelineMessages = computed<ChatMessage[]>(() => {
  const task = currentTask.value
  const taskIdNow = taskId.value
  const built: ChatMessage[] = []
  const chat = messages.value

  if (task) {
    if (task.instruction) {
      built.push({
        id: `task-${task.id}-instruction`,
        task_id: taskIdNow,
        sender: '我',
        sender_type: 'user',
        content: task.instruction,
        content_type: 'text',
        timestamp: new Date(task.created_at ?? Date.now()).toISOString(),
      })
    }
    if (task.result?.text && !chat.some((m) => m.content === task.result?.text)) {
      built.push({
        id: `task-${task.id}-result`,
        task_id: taskIdNow,
        sender: 'Agent',
        sender_type: 'agent',
        content: task.result.text,
        content_type: 'text',
        timestamp: new Date(task.completed_at ?? Date.now()).toISOString(),
      })
    }
  }

  // chatroom 消息按时间升序，插在指令之后；避免与兜底消息重复。
  const chatFiltered = chat.filter((m) => m.content !== task?.instruction)

  // 问题7：步骤融入时间流。把当前会话的 agentSteps 转成带 step 字段的消息，
  // 与指令/结果/chatroom 消息按时间混合排序（step 用 ts epoch，普通消息用 timestamp）。
  // MessageTimeline 已支持 msg.step 渲染为步骤气泡（kind=thought/tool_call/tool_result）。
  const stepMsgs: ChatMessage[] = [...agentSteps.value.values()].map((step) => ({
    id: `step-${step.id}`,
    task_id: step.taskId || taskIdNow,
    sender: 'Agent',
    sender_type: 'agent',
    content: step.content,
    content_type: 'text',
    timestamp: new Date(step.ts).toISOString(),
    step,
  }))

  const all = [...built, ...chatFiltered, ...stepMsgs]
  // 时间流混合排序：步骤按 ts，消息按 timestamp 解析；同时间戳时步骤按 sequence。
  all.sort((a, b) => {
    const ta = a.step ? a.step.ts : new Date(a.timestamp).getTime()
    const tb = b.step ? b.step.ts : new Date(b.timestamp).getTime()
    if (ta !== tb) return ta - tb
    if (a.step && b.step) return a.step.sequence - b.step.sequence
    return 0
  })
  return all
})

async function loadMessages(): Promise<void> {
  if (!taskId.value) return
  messagesLoading.value = true
  try {
    const list = await fetchChatMessages(taskId.value)
    // B-1：步骤回放——把带 step 字段的 chatroom 消息重建进 agentSteps（切回会话步骤重现）。
    messages.value = replayStepsFromMessages(list)
    // 满页才可能还有更早；不足一页说明已是全部历史。
    hasEarlier.value = list.length >= DEFAULT_PAGE_LIMIT
  } catch (err) {
    messages.value = []
    hasEarlier.value = false
    // 静默失败：EmptyState 会兜底显示。
  } finally {
    messagesLoading.value = false
  }
}

/** 探测该任务是否关联 LHT goal（当前以任务 instruction 前缀启发式；R2 可换成 /api/v2/lht/{id}）。 */
async function checkLHTGoal(): Promise<void> {
  const task = currentTask.value
  if (!task || !/lht|目标|计划/i.test(task.instruction)) return
  lhtChecking.value = true
  try {
    // 先用空占位；R2 通过 getLHTGoal(task.id) 获取真实 goal。
    activeLHTGoal.value = null
  } finally {
    lhtChecking.value = false
  }
}

/** 乐观追加 + 真实发送（R2-B）。发送失败保留本地消息并标记 failed。 */
async function handleSend(content: string): Promise<void> {
  const tid = taskId.value
  if (!tid || !content.trim() || sending.value) return

  // 乐观消息（pending 标记）。sender 与 sendChatMessage body 保持一致。
  const optimistic: ChatMessage = {
    id: `local-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`,
    task_id: tid,
    sender: 'user',
    sender_type: 'user',
    content,
    content_type: 'text',
    timestamp: new Date().toISOString(),
    pending: true,
  }
  messages.value.push(optimistic)
  sending.value = true

  try {
    // 携带当前 UI 会话 id（如存在），让后端把 agent 回合路由到正确会话。
    const sessionId = currentSessionId.value || undefined
    const saved = await sendChatMessage(tid, { sender: 'user', content, session_id: sessionId })
    // 用服务端回执替换乐观消息（按 id 去重，避免重复）。
    const idx = messages.value.findIndex((m) => m.id === optimistic.id)
    if (idx >= 0) messages.value.splice(idx, 1)
    if (!messages.value.some((m) => m.id === saved.id)) {
      messages.value.push({ ...saved, pending: false, failed: false })
    }
  } catch (err) {
    // 优雅降级：保留乐观消息并标记失败。
    const idx = messages.value.findIndex((m) => m.id === optimistic.id)
    if (idx >= 0) {
      messages.value[idx] = { ...messages.value[idx], pending: false, failed: true }
    }
  } finally {
    sending.value = false
  }
}

/** 游标分页加载更早消息并前插（R2-B）。 */
async function handleLoadEarlier(): Promise<void> {
  const tid = taskId.value
  if (!tid || loadingEarlier.value || !hasEarlier.value) return
  // P2-4：游标必须取第一条真实服务端消息——本地乐观消息（local- 前缀）尚未落库，
  // 用它作 before 游标会被后端视为不存在而返回 []，导致分页提前停止。
  const cursor = messages.value.find((m) => !m.id.startsWith('local-'))
  if (!cursor) return
  loadingEarlier.value = true
  try {
    const earlier = await fetchChatMessages(tid, { before: cursor.id, limit: DEFAULT_PAGE_LIMIT })
    // B-1：历史分页同样回放步骤（earlier 可能含带 step 的持久化条目）。
    // hasEarlier 基于原始返回长度判断分页是否到底（步骤条目被剔除不影响分页语义）。
    if (earlier.length === 0 || earlier.length < DEFAULT_PAGE_LIMIT) hasEarlier.value = false
    const replayed = replayStepsFromMessages(earlier)
    // 前插（保持时间升序），按 id 去重。
    const known = new Set(messages.value.map((m) => m.id))
    const fresh = replayed.filter((m) => !known.has(m.id))
    if (fresh.length > 0) messages.value = [...fresh, ...messages.value]
  } catch (err) {
    // 分页失败静默降级：保留现有消息，下一次滚动重试。
  } finally {
    loadingEarlier.value = false
  }
}

const offTaskUpdate: (() => void)[] = []

/**
 * 问题3：切换会话时重置会话态。
 *
 * 路由 taskId 变化时组件会被复用（onMounted 只跑一次），若不做 watch 重置，
 * agentSteps / messages / hasEarlier 会一直累积旧会话数据——新会话窗口仍展示
 * 上一个执行过程。这里在 taskId 变化时清空并按新会话重载（agentSteps 按 taskId 隔离）。
 */
watch(taskId, async (newId, oldId) => {
  if (!newId || newId === oldId) return
  messages.value = []
  hasEarlier.value = false
  loadingEarlier.value = false
  agentSteps.value = new Map()
  activeLHTGoal.value = null
  lhtChecking.value = false
  messagesLoading.value = true
  await cluster.refreshAll()
  await loadMessages()
  void checkLHTGoal()
})

onMounted(async () => {
  await cluster.refreshAll()
  await loadMessages()
  await checkLHTGoal()
  events.connect()
  // 订阅任务状态增量，刷新当前任务与列表。
  offTaskUpdate.push(
    events.on('task_update', (data) => {
      const update = data as Partial<TaskDetail>
      if (update && update.id === taskId.value) {
        void cluster.refreshTasks()
      }
    }),
  )
  // R2-B：SSE 新消息增量（chat_message / chatroom_message），按 id 去重追加。
  const appendIncoming = (data: unknown): void => {
    // 分支1：AgentStepEvent 格式（chat_message = agent 最终回复，桥接层载荷带
    // messageId、无 id/task_id 字段）。问题3：此前只认 ChatMessage（id/task_id），
    // AgentStepEvent 永远被丢弃 → agent 最终回复在会话窗口不显示。这里兼容转换。
    // A-3：判定放宽——不依赖 messageId，识别 kind === 'assistant' 或带
    // stepId/sessionId 的 AgentStepEvent 格式载荷（SSE 实测 chat_message 载荷
    // {taskId:"", kind:"assistant", stepId, ...} 无 messageId，也应被识别）。
    const evt = data as AgentStepEventData
    const isAgentStepPayload =
      data &&
      typeof data === 'object' &&
      typeof (data as { id?: unknown }).id !== 'string' &&
      (typeof evt.messageId === 'string' ||
        evt.kind === 'assistant' ||
        typeof evt.stepId === 'string' ||
        typeof evt.sessionId === 'string')
    if (isAgentStepPayload) {
      if (!matchesCurrentStepEvent(evt)) return
      // id 优先级：messageId → stepId（稳定去重）→ 时间戳兜底。
      const id =
        evt.messageId || (evt.stepId ? `step-${evt.stepId}` : `msg_${Date.now()}`)
      if (messages.value.some((m) => m.id === id)) return
      const step = normalizeAgentStep(evt, taskId.value, currentSessionId.value)
      messages.value.push({
        id,
        task_id: evt.taskId || taskId.value,
        sender: 'Agent',
        sender_type: 'agent',
        content: evt.content || '',
        content_type: 'text',
        timestamp: new Date(evt.ts || Date.now()).toISOString(),
        step: step ?? undefined,
      })
      // 问题5兜底：最终回复到达 → running tool_call 置 done（tool_feedback 可能未推送）。
      markRunningToolsDone()
      return
    }
    // 分支2：ChatMessage 格式（chatroom_message 落库消息，含 id/task_id）→ 原逻辑。
    const msg = data as Partial<ChatMessage>
    if (!msg || typeof msg.id !== 'string' || msg.task_id !== taskId.value) return
    if (messages.value.some((m) => m.id === msg.id)) return
    messages.value.push(msg as ChatMessage)
    // 问题5兜底：收到最终回复（chat_message=agent 最终响应 / chatroom_message 落库消息）
    // 时，把仍在 running 的 tool_call 步骤标记为 done（tool_feedback 可能未推送）。
    markRunningToolsDone()
  }
  offTaskUpdate.push(events.on('chat_message', appendIncoming))
  offTaskUpdate.push(events.on('chatroom_message', appendIncoming))

  // 阶段 B（B3）：订阅思维链 / 工具调用 / 工具结果 SSE 增量 → 按 stepId upsert。
  const onAgentStep = (kind: AgentStep['kind']) => (data: unknown): void => {
    const evt = data as AgentStepEventData
    // 显式过滤：事件载荷可能带 kind；桥接层保证事件名=kind，但防御性校验。
    if (!evt || typeof evt !== 'object') return
    if (evt.kind && evt.kind !== kind && evt.kind !== toKindAlias(kind)) return
    upsertAgentStep({ ...evt, kind: evt.kind ?? kind })
  }
  offTaskUpdate.push(events.on('agent_thought', onAgentStep('thought')))
  offTaskUpdate.push(events.on('agent_tool_call', onAgentStep('tool_call')))
  offTaskUpdate.push(events.on('agent_tool_result', onAgentStep('tool_result')))
})

onUnmounted(() => {
  for (const off of offTaskUpdate) off()
  offTaskUpdate.length = 0
})
</script>

<template>
  <div class="flex h-full">
    <ThreadSidebar
      :tasks="cluster.tasks ?? []"
      :active-task-id="taskId"
      :loading="cluster.loading"
    />

    <div class="flex min-w-0 flex-1 flex-col overflow-hidden">
      <!-- 顶部：当前任务 -->
      <div class="flex h-14 shrink-0 items-center gap-3 border-b border-border px-4">
        <h1 class="truncate text-sm font-semibold text-text">
          {{ currentTask?.instruction || '会话' }}
        </h1>
        <span class="text-xs text-text/40">#{{ taskId }}</span>
        <!-- 问题1：顶部「N 步」toggle——点击切换全部展开/全部收起。 -->
        <button
          v-if="agentSteps.size > 0"
          class="inline-flex cursor-pointer items-center gap-1 rounded-full bg-accent/10 px-1.5 py-0.5 text-[10px] text-text/60 transition-colors hover:bg-accent/20 hover:text-text"
          data-testid="agent-steps-count"
          :title="allStepsExpanded ? '收起全部思考' : '展开全部思考'"
          @click="toggleAllSteps"
        >
          {{ allStepsExpanded ? '▼' : '▲' }}
          {{ agentSteps.size }} 步
        </button>
      </div>

      <!-- LHT 交互区（P2-A 条件渲染） -->
      <div v-if="lhtChecking" class="px-4 py-2">
        <Spinner size="sm" />
      </div>
      <ApprovalPanel
        v-if="activeLHTGoal"
        :goal="activeLHTGoal"
        class="px-4 py-2"
        @approved="() => checkLHTGoal()"
        @rejected="() => checkLHTGoal()"
      />
      <PlanCard
        v-if="activeLHTGoal?.plan"
        :plan="activeLHTGoal.plan"
        :budget="activeLHTGoal.budget ?? null"
        class="px-4 py-2"
      />

      <!-- 消息区 -->
      <MessageTimeline
        v-if="!messagesLoading"
        :messages="timelineMessages"
        :loading="messagesLoading"
        :has-earlier="hasEarlier"
        :all-steps-expanded="allStepsExpanded"
        class="flex-1"
        @load-earlier="handleLoadEarlier"
      />
      <div v-else class="flex flex-1 items-center justify-center">
        <Spinner />
      </div>
      <EmptyState
        v-if="!messagesLoading && timelineMessages.length === 0"
        title="暂无消息"
        description="发送第一条消息开始会话。"
        class="mx-auto max-w-sm py-8"
      />

      <!-- 输入区 -->
      <Composer
        :disabled="!taskId"
        @send="handleSend"
      />
    </div>
  </div>
</template>
