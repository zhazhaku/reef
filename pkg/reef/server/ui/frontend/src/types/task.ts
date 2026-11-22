/**
 * types/task.ts — 任务领域类型。
 *
 * 对应后端 pkg/reef/task.go 的 TaskStatus / TaskResult / TaskError / AttemptRecord
 * 与 pkg/reef/server/ui/ui.go 的 V2TaskResponse / V2TasksResponse。
 */

/** 任务生命周期状态（对应后端 reef.TaskStatus 枚举）。 */
export type TaskState =
  | 'Created'
  | 'Queued'
  | 'Assigned'
  | 'Running'
  | 'Paused'
  | 'Blocked'
  | 'Recovering'
  | 'Aggregating'
  | 'Completed'
  | 'Failed'
  | 'Cancelled'
  | 'Escalated'

/** 终态集合（用于前端过滤/样式判定）。 */
export const TERMINAL_TASK_STATES: readonly TaskState[] = ['Completed', 'Failed', 'Cancelled']

export function isTerminalTaskState(state: string): boolean {
  return (TERMINAL_TASK_STATES as readonly string[]).includes(state)
}

/** 任务执行结果（reef.TaskResult）。 */
export interface TaskResult {
  text?: string
  files?: string[]
  metadata?: Record<string, unknown>
}

/** 任务执行错误（reef.TaskError）。 */
export interface TaskError {
  type: string
  message: string
  detail?: string
}

/** 单次尝试记录（reef.AttemptRecord）。 */
export interface AttemptRecord {
  attempt_number: number
  started_at: string
  ended_at: string
  status: string // "success" | "failed"
  error_message?: string
  client_id?: string
}

/** 单个任务（V2TaskResponse）。时间字段为 Unix 毫秒（int64）。 */
export interface TaskDetail {
  id: string
  status: string
  instruction: string
  required_role: string
  required_skills?: string[]
  assigned_client?: string
  created_at: number
  started_at?: number
  completed_at?: number
  result?: TaskResult
  error?: TaskError
  attempt_history?: AttemptRecord[]
  escalation_count: number
}

/** 任务列表响应（V2TasksResponse）。 */
export interface TasksPage {
  tasks: TaskDetail[]
  total: number
  limit: number
  offset: number
}

/** GET /api/v2/tasks 查询参数。 */
export interface TaskListParams {
  status?: string
  role?: string
  limit?: number
  offset?: number
}
