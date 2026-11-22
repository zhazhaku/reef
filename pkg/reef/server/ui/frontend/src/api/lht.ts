/**
 * api/lht.ts — LHT REST 接口封装。
 *
 * 对应 pkg/reef/lht/api.go 注册路由：
 *   GET  /api/v2/lht/list
 *   GET  /api/v2/lht/{id}
 *   GET  /api/v2/lht/{id}/logs?page&size
 *   POST /api/v2/lht/{id}/pause|resume|stop|escalate
 *   POST /api/v2/lht/{id}/approve|reject      (body: {content?})
 *   POST /api/v2/lht/{id}/insert              (body: {content})
 *   POST /api/v2/lht/{id}/reply               (body: {gate, action, content})
 */

import { http } from './http'
import type {
  LHTGoal,
  LHTGoalDetail,
  LHTReplyBody,
  LHTDispatchBody,
  LHTOperationResult,
} from '@/types/lht'

/** 目标列表。 */
export function listLHTGoals(signal?: AbortSignal): Promise<LHTGoal[]> {
  return http.get<LHTGoal[]>('/lht/list', { signal })
}

/** 目标详情（含 plan/budget）。 */
export function getLHTGoal(goalId: string, signal?: AbortSignal): Promise<LHTGoalDetail> {
  return http.get<LHTGoalDetail>(`/lht/${encodeURIComponent(goalId)}`, { signal })
}

/** 目标日志（GET /api/v2/lht/{id}/logs）。 */
export function getLHTLogs(goalId: string, page = 1, size = 50): Promise<unknown> {
  return http.get<unknown>(`/lht/${encodeURIComponent(goalId)}/logs`, {
    query: { page, size },
  })
}

/** 回复交互门（POST /api/v2/lht/{id}/reply）。 */
export function replyLHT(goalId: string, body: LHTReplyBody): Promise<LHTOperationResult> {
  return http.post<LHTOperationResult>(`/lht/${encodeURIComponent(goalId)}/reply`, body)
}

/** 审批计划（POST /api/v2/lht/{id}/approve）。 */
export function approveLHT(goalId: string, content = ''): Promise<LHTOperationResult> {
  return dispatchLHT(goalId, 'approve', { content })
}

/** 打回计划（POST /api/v2/lht/{id}/reject）。 */
export function rejectLHT(goalId: string, content = ''): Promise<LHTOperationResult> {
  return dispatchLHT(goalId, 'reject', { content })
}

/** 状态控制（pause/resume/stop/escalate）。 */
export function dispatchLHT(
  goalId: string,
  action: 'pause' | 'resume' | 'stop' | 'escalate' | 'approve' | 'reject' | 'insert',
  body?: LHTDispatchBody,
): Promise<LHTOperationResult> {
  return http.post<LHTOperationResult>(`/lht/${encodeURIComponent(goalId)}/${action}`, body)
}
