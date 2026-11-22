/**
 * types/status.ts — 集群统计类型。
 *
 * 对应后端 pkg/reef/server/ui/ui.go 的 V2StatusResponse / V2TaskStats。
 */

/** 任务统计（V2TaskStats）。 */
export interface TaskStats {
  queued: number
  running: number
  completed: number
  failed: number
  cancelled: number
  escalated: number
}

/** 集群状态（V2StatusResponse；connected_clients 为已连接客户端数）。 */
export interface ClusterStats {
  server_version: string
  start_time: number
  uptime_ms: number
  connected_clients: number
  queue_depth: number
  task_stats: TaskStats
}

/** 空统计初始值（store 初始化用）。 */
export function emptyTaskStats(): TaskStats {
  return { queued: 0, running: 0, completed: 0, failed: 0, cancelled: 0, escalated: 0 }
}
