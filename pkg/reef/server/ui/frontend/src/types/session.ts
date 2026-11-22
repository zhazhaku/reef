/**
 * types/session.ts — UI Channel 会话管理类型（阶段 A/C）。
 *
 * 对应后端 pkg/reef/server/ui/sessions_api.go 的 V2SessionSummary /
 * V2SessionDetailResponse / V2SessionListResponse / V2SessionCreateResponse。
 */

/** 会话列表单条（GET /api/v2/sessions）。 */
export interface SessionSummary {
  id: string
  key: string
  title?: string
  tags?: string[]
  /** 会话 scope（JSON 原始对象；含 channel/values.permission_mode，C3）。 */
  scope?: unknown
  message_count: number
  token_count: number
  updated_at?: string
}

/** 会话列表响应。 */
export interface SessionListResponse {
  sessions: SessionSummary[]
  total: number
  limit: number
  offset: number
}

/** 会话详情（GET /api/v2/sessions/{key}）。 */
export interface SessionDetail {
  session_id: string
  session_key: string
  title?: string
  tags?: string[]
  scope?: unknown
  /** 会话权限模式（C2/U6：auto / supervised）。 */
  permission_mode?: string
  message_count: number
  token_count: number
  summary?: string
}

/** 新建会话响应（POST /api/v2/sessions）。 */
export interface SessionCreateResponse {
  session_id: string
  session_key: string
  title?: string
  scope?: unknown
}

/** 从 scope 提取 permission_mode（缺省 auto，与后端 policy.Default 一致）。 */
export function permissionModeOf(scope: unknown): string {
  if (scope && typeof scope === 'object') {
    const values = (scope as { values?: Record<string, unknown> }).values
    if (values && typeof values.permission_mode === 'string') {
      return values.permission_mode
    }
  }
  return 'auto'
}
