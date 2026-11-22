/**
 * http.test.ts — api/http.ts 核心行为单测。
 *
 * 覆盖：查询参数编码、非 2xx 抛 ApiError（message+status）、网络错误 ApiError(status=0)、成功 JSON 解析。
 */
import { describe, it, expect, vi, afterEach } from 'vitest'
import { http, ApiError, buildQueryString } from '@/api/http'

function mockFetchResponse(status: number, body: unknown): Response {
  const ok = status >= 200 && status < 300
  const text = typeof body === 'string' ? body : JSON.stringify(body)
  return { ok, status, text: () => Promise.resolve(text) } as unknown as Response
}

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('buildQueryString', () => {
  it('忽略 undefined / null 值，仅编码有效键', () => {
    expect(buildQueryString({ a: 1, b: undefined, c: null, d: 'x' })).toBe('?a=1&d=x')
  })

  it('对特殊字符做 URL 编码', () => {
    expect(buildQueryString({ q: 'a b&c=d', n: '中文' })).toBe('?q=a%20b%26c%3Dd&n=%E4%B8%AD%E6%96%87')
  })

  it('空对象 / 空参数返回空字符串', () => {
    expect(buildQueryString({})).toBe('')
    expect(buildQueryString()).toBe('')
  })
})

describe('http.get 错误处理', () => {
  it('非 2xx 抛出 ApiError（message + status + body）', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(mockFetchResponse(404, { error: 'task not found' })),
    )
    const err = await http.get<unknown>('/tasks/abc').catch((e: unknown) => e)
    expect(err).toBeInstanceOf(ApiError)
    expect(err).toMatchObject({ name: 'ApiError', status: 404, message: 'task not found' })
    expect((err as ApiError).body).toEqual({ error: 'task not found' })
  })

  it('网络错误抛出 ApiError(status=0) 且保留原因', async () => {
    vi.stubGlobal('fetch', vi.fn().mockRejectedValue(new TypeError('Failed to fetch')))
    const err = await http.get<unknown>('/status').catch((e: unknown) => e)
    expect(err).toBeInstanceOf(ApiError)
    expect(err).toMatchObject({ name: 'ApiError', status: 0 })
    expect((err as Error).message).toContain('网络错误')
  })

  it('成功响应解析 JSON 并返回泛型', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(mockFetchResponse(200, { ok: true, n: 1 })))
    const data = await http.get<{ ok: boolean; n: number }>('/status')
    expect(data).toEqual({ ok: true, n: 1 })
  })

  it('POST 正确设置 Content-Type 与 JSON body', async () => {
    const fetchMock = vi.fn().mockResolvedValue(mockFetchResponse(200, { id: 't1' }))
    vi.stubGlobal('fetch', fetchMock)
    await http.post<{ id: string }>('/chatroom/t1/send', { sender: 'user', content: 'hi' })
    const [, init] = fetchMock.mock.calls[0] as unknown as [string, RequestInit]
    expect(init.method).toBe('POST')
    expect(init.headers).toMatchObject({ 'Content-Type': 'application/json' })
    expect(init.body).toBe(JSON.stringify({ sender: 'user', content: 'hi' }))
  })
})
