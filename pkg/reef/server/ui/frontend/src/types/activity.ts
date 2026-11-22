/**
 * types/activity.ts — 活动流类型。
 *
 * 对应后端 pkg/reef/server/ui/api_evolution.go 的 ActivityEvent
 * 与 GET /api/v2/activity 的 {events, total} 响应。
 */

/** 单个活动事件（ActivityEvent）。 */
export interface ActivityEvent {
  id: string
  /** agent / task / evolution / system。 */
  type: string
  icon: string
  actor: string
  description: string
  /** Unix 毫秒。 */
  timestamp: number
}

/** GET /api/v2/activity 响应。 */
export interface ActivityPage {
  events: ActivityEvent[]
  total: number
}

/** GET /api/v2/activity 查询参数（?type=task 过滤）。 */
export interface ActivityParams {
  type?: string
  limit?: number
}
