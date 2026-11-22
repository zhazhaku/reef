/**
 * types/api.ts — 通用 API 契约类型（非领域模型）。
 *
 * 对应后端 pkg/reef/server/ui/ui.go 与 api_evolution.go 中
 * writeJSON 输出的通用形态：后端不统一包裹 envelope，
 * 各接口直接返回 JSON 对象（如 V2StatusResponse / {tasks,total} 等）。
 */

/** HTTP 方法集合。 */
export type HttpMethod = 'GET' | 'POST' | 'PUT' | 'DELETE' | 'PATCH'

/** 查询字符串参数（undefined/null 会被忽略）。 */
export type QueryParams = Record<string, string | number | boolean | undefined | null>

/** 统一的分页元数据（/api/v2/tasks、/api/v2/activity 等）。 */
export interface PagedMeta {
  total: number
  limit: number
  offset: number
}

/** 后端错误响应体（http.Error 的 JSON 或 {"error":"..."}）。 */
export interface ApiErrorBody {
  error?: string
  message?: string
}

/** 空响应（无 body 的 POST 成功等）。 */
export type Empty = Record<string, never>
