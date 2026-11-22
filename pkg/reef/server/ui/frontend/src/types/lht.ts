/**
 * types/lht.ts — LHT（Long-Horizon Task）领域类型。
 *
 * 对应后端 pkg/reef/lht/model.go 的 Goal / Plan / TaskNode / Budget / UserReply
 * 与 pkg/reef/lht/api.go 的 SSEEvent。
 *
 * 状态机：7 态（P0-2/P0-3/P0-4 砍门后）
 * PLANNING / WAIT_APPROVAL / EXECUTING / COMPLETED / PAUSED / ESCALATED / ABORTED
 */

/** LHT 目标状态（7 态）。 */
export type LHTState =
  | 'PLANNING'
  | 'WAIT_APPROVAL'
  | 'EXECUTING'
  | 'COMPLETED'
  | 'PAUSED'
  | 'ESCALATED'
  | 'ABORTED'

/** 交互门（P0-4 砍门后仅保留 plan）。 */
export type LHTGate = 'plan'

/** 用户回复动作（对应后端 ReplyType 常量）。 */
export type LHTReplyAction = 'answer' | 'approve' | 'reject' | 'abort'

/** LHT 目标（model.go Goal）。 */
export interface LHTGoal {
  goal_id: string
  description: string
  state: LHTState
  created_at: string
  updated_at: string
  budget_ref: string
  plan_ref: string
  previous_state?: LHTState
  escalated_from?: LHTState
  plan_version?: string
}

/** 计划任务节点（model.go TaskNode）。 */
export interface LHTTaskNode {
  task_id: string
  description: string
  state: LHTState
  dependencies?: string[]
  repair_count: number
  strategy_switch_count: number
  stall_count: number
  must_haves?: string[]
  rubric?: string
}

/** 计划（model.go Plan）。 */
export interface LHTPlan {
  goal_id: string
  plan_version: string
  tasks: LHTTaskNode[]
  capabilities: string[]
}

/** 预算（model.go Budget）。 */
export interface LHTBudget {
  goal_id: string
  max_rounds: number
  max_tokens: number
  max_duration_hours: number
  used_rounds: number
  used_tokens: number
  used_hours: number
}

/** 用户回复（model.go UserReply）。 */
export interface LHTUserReply {
  reply_type?: LHTReplyAction
  content: string
  timestamp?: string
}

/** GET /api/v2/lht/{id} 详情响应（含可选 plan/budget）。 */
export interface LHTGoalDetail extends LHTGoal {
  plan?: LHTPlan | null
  budget?: LHTBudget | null
}

/** LHT SSE 事件（api.go SSEEvent；data 为任意 JSON）。 */
export interface LHTSSEEvent {
  type: 'lht_state' | 'lht_log' | 'lht_milestone'
  goal_id: string
  data: Record<string, unknown>
}

/** 回复请求体（POST /api/v2/lht/{id}/reply）。 */
export interface LHTReplyBody {
  gate: LHTGate
  action: LHTReplyAction
  content: string
}

/** 审批/打回请求体（POST /api/v2/lht/{id}/approve | /reject）。 */
export interface LHTDispatchBody {
  content?: string
}

/** LHT 动作返回（handleDispatch / handleReply 的 {ok, action, ...}）。 */
export interface LHTOperationResult {
  ok: boolean
  action: string
  goal_id?: string
  message?: string
}
