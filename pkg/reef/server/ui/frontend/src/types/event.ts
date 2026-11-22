/**
 * types/event.ts — SSE 事件类型。
 *
 * 后端 GET /api/v2/events 输出格式：
 *   event: <name>
 *   data: <json>
 *
 * 已实证事件名（旧 UI static/js/app.js 与 pkg/reef/lht/api.go）：
 *   stats_update / task_update / client_update / board_update /
 *   chatroom_message / chat_message / evolution_update / activity_event /
 *   lht_state / lht_log / lht_milestone
 */

/** 已知 SSE 事件名。 */
export const SSE_EVENT_NAMES = [
  'stats_update',
  'task_update',
  'client_update',
  'board_update',
  'chatroom_message',
  'chat_message',
  'evolution_update',
  'activity_event',
  'lht_state',
  'lht_log',
  'lht_milestone',
  // 阶段 B（实时推送）：思维链 / 工具调用 / 工具结果（P1-3 定稿，新增 3 + 复用 chat_message）。
  'agent_thought',
  'agent_tool_call',
  'agent_tool_result',
] as const

export type SSEEventName = (typeof SSE_EVENT_NAMES)[number]

/**
 * AgentStep — 思维链/执行过程单步（架构 §4.5 AgentStep 接口，P1-3 定稿状态模型）。
 *
 * 桥接层以 SSE 事件推送（agent_thought / agent_tool_call / agent_tool_result），
 * 载荷字段见 AgentStepEventData；前端按 stepId upsert，status 从 running 流转到 done/error。
 */
export interface AgentStep {
  id: string // step_<turnSeq>_<n>
  taskId: string
  sessionId: string
  messageId?: string
  kind: 'thought' | 'tool_call' | 'tool_result' | 'assistant'
  status: 'running' | 'done' | 'error'
  name?: string // tool_call 工具名
  content: string
  arguments?: string // tool_call 参数 JSON
  parentId?: string // 子任务嵌套
  sequence: number
  ts: number
}

/** 桥接层推送的 agent 步骤事件载荷（统一基座，需求 §4.2）。 */
export interface AgentStepEventData {
  taskId?: string
  sessionId?: string
  messageId?: string
  kind?: string // thought / tool_call / tool_result / assistant
  stepId?: string
  sequence?: number
  content?: string
  name?: string
  arguments?: string
  status?: string // running / done / error
  ts?: number
  [key: string]: unknown
}

/** 从桥接层载荷构造 AgentStep 的归一化工具（缺省值兜底）。 */
export function normalizeAgentStep(
  raw: AgentStepEventData,
  fallbackTaskId = '',
  fallbackSessionId = '',
): AgentStep | null {
  const id = raw.stepId
  if (!id) return null
  const kindRaw = raw.kind ?? 'assistant'
  const kind = kindRaw === 'thought' || kindRaw === 'tool_call' || kindRaw === 'tool_result'
    ? kindRaw
    : 'assistant'
  const statusRaw = raw.status ?? 'done'
  const status = statusRaw === 'running' || statusRaw === 'error' ? statusRaw : 'done'
  return {
    id,
    taskId: raw.taskId ?? fallbackTaskId,
    sessionId: raw.sessionId ?? fallbackSessionId,
    messageId: raw.messageId,
    kind,
    status,
    name: raw.name,
    content: raw.content ?? '',
    arguments: raw.arguments,
    parentId: raw.parentId as string | undefined,
    sequence: raw.sequence ?? 0,
    ts: raw.ts ?? Date.now(),
  }
}

/** 通用 SSE 事件载荷（data 为任意 JSON；具体字段由各事件名决定）。 */
export interface ReefSSEEvent<T = unknown> {
  type: SSEEventName
  data: T
}

/** stats_update 的 data（等价 ClusterStats）。 */
export interface StatsUpdateData {
  server_version: string
  start_time: number
  uptime_ms: number
  connected_clients: number
  queue_depth: number
  task_stats: {
    queued: number
    running: number
    completed: number
    failed: number
    cancelled: number
    escalated: number
  }
}

/** task_update 的 data（TaskDetail 子集）。 */
export interface TaskUpdateData {
  id: string
  status: string
  instruction?: string
  [key: string]: unknown
}

/** client_update 的 data。 */
export interface ClientUpdateData {
  id: string
  state?: string
  role?: string
  [key: string]: unknown
}
