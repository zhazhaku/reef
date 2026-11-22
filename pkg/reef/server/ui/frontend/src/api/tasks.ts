/**
 * api/tasks.ts — GET /api/v2/tasks、GET /api/v2/tasks/{id}。
 */

import { http } from './http'
import type { TasksPage, TaskDetail, TaskListParams } from '@/types/task'

/** 任务列表（支持 status/role/limit/offset 过滤）。 */
export function listTasks(params: TaskListParams = {}, signal?: AbortSignal): Promise<TasksPage> {
  return http.get<TasksPage>('/tasks', { query: { ...params }, signal })
}

/** 单任务详情。 */
export function getTask(taskId: string, signal?: AbortSignal): Promise<TaskDetail> {
  return http.get<TaskDetail>(`/tasks/${encodeURIComponent(taskId)}`, { signal })
}
