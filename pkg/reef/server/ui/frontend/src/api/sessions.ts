/**
 * api/sessions.ts — UI Channel 会话管理 API（阶段 A/C）。
 *
 * 覆盖 GET /api/v2/sessions（列表）、GET /api/v2/sessions/{key}（详情）。
 */

import { http } from './http'
import type {
  SessionListResponse,
  SessionDetail,
  SessionSummary,
  SessionCreateResponse,
} from '@/types/session'

/** 会话列表分页参数。 */
export interface SessionListParams {
  limit?: number
  offset?: number
  tag?: string
  channel?: string
}

/** 会话列表。 */
export function fetchSessions(
  params: SessionListParams = {},
  signal?: AbortSignal,
): Promise<SessionListResponse> {
  return http.get<SessionListResponse>('/sessions', { query: { ...params }, signal })
}

/** 会话详情（含 token_count / message_count / scope / permission_mode）。 */
export function fetchSessionDetail(
  key: string,
  signal?: AbortSignal,
): Promise<SessionDetail> {
  return http.get<SessionDetail>(`/sessions/${encodeURIComponent(key)}`, { signal })
}

/** 新建会话（POST /api/v2/sessions）。后端生成 session_id + 注册 UI channel sk_v1_ key。 */
export function createSession(
  body: { title?: string; tags?: string[] } = {},
  signal?: AbortSignal,
): Promise<SessionCreateResponse> {
  return http.post<SessionCreateResponse>('/sessions', { ...body }, { signal })
}

/** 展示友好的 token 数（>=1000 时以 k 显示）。 */
export function formatTokenCount(tokens: number): string {
  if (tokens >= 1000) return `${(tokens / 1000).toFixed(1)}k`
  return String(tokens)
}

/** 便捷：从列表里挑出 token 数最大的会话（C4 摘要展示用）。 */
export function largestSession(list: SessionSummary[]): SessionSummary | null {
  if (list.length === 0) return null
  return list.reduce((a, b) => (b.token_count > a.token_count ? b : a))
}
