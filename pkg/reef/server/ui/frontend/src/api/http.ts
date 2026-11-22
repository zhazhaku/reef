/**
 * api/http.ts — fetch 封装。
 *
 * - baseURL 固定 /api/v2（前后端同源部署）
 * - 统一 JSON 解析；非 2xx 抛出 ApiError（message + status）
 * - GET 查询参数编码（undefined/null 忽略）
 * - AbortController 支持
 */

import type { HttpMethod, QueryParams } from '@/types/api'

export const API_BASE = '/api/v2'

/** 统一 API 错误（message + HTTP status）。 */
export class ApiError extends Error {
  readonly status: number
  readonly body: unknown

  constructor(message: string, status: number, body?: unknown) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.body = body
  }
}

export interface RequestOptions {
  method?: HttpMethod
  query?: QueryParams
  body?: unknown
  signal?: AbortSignal
  headers?: Record<string, string>
}

export function buildQueryString(query?: QueryParams): string {
  if (!query) return ''
  const parts: string[] = []
  for (const [key, raw] of Object.entries(query)) {
    if (raw === undefined || raw === null) continue
    parts.push(`${encodeURIComponent(key)}=${encodeURIComponent(String(raw))}`)
  }
  return parts.length > 0 ? `?${parts.join('&')}` : ''
}

export async function request<T>(path: string, options: RequestOptions = {}): Promise<T> {
  const { method = 'GET', query, body, signal, headers } = options
  const url = `${API_BASE}${path}${buildQueryString(query)}`

  const init: RequestInit = {
    method,
    headers: {
      Accept: 'application/json',
      ...(body !== undefined ? { 'Content-Type': 'application/json' } : {}),
      ...headers,
    },
    signal,
  }
  if (body !== undefined) init.body = JSON.stringify(body)

  let res: Response
  try {
    res = await fetch(url, init)
  } catch (err) {
    if (err instanceof DOMException && err.name === 'AbortError') {
      throw err
    }
    throw new ApiError(`网络错误：${(err as Error).message}`, 0, err)
  }

  const text = await res.text()
  let parsed: unknown = undefined
  if (text.length > 0) {
    try {
      parsed = JSON.parse(text) as unknown
    } catch {
      parsed = text
    }
  }

  if (!res.ok) {
    const message = extractErrorMessage(parsed) ?? `请求失败（HTTP ${res.status}）`
    throw new ApiError(message, res.status, parsed)
  }
  return parsed as T
}

function extractErrorMessage(body: unknown): string | null {
  if (body && typeof body === 'object') {
    const record = body as Record<string, unknown>
    if (typeof record.error === 'string') return record.error
    if (typeof record.message === 'string') return record.message
  }
  if (typeof body === 'string' && body.length > 0) return body
  return null
}

export const http = {
  get<T>(path: string, options: Omit<RequestOptions, 'method' | 'body'> = {}): Promise<T> {
    return request<T>(path, { ...options, method: 'GET' })
  },
  post<T>(path: string, body?: unknown, options: Omit<RequestOptions, 'method' | 'body'> = {}): Promise<T> {
    return request<T>(path, { ...options, method: 'POST', body })
  },
  put<T>(path: string, body?: unknown, options: Omit<RequestOptions, 'method' | 'body'> = {}): Promise<T> {
    return request<T>(path, { ...options, method: 'PUT', body })
  },
  del<T>(path: string, options: Omit<RequestOptions, 'method' | 'body'> = {}): Promise<T> {
    return request<T>(path, { ...options, method: 'DELETE' })
  },
}
