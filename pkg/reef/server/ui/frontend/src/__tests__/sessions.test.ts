/**
 * sessions.test.ts — 会话 API 封装 + C4 展示辅助测试。
 *
 * 覆盖：fetchSessions/fetchSessionDetail 请求路径、formatTokenCount 格式化、
 * largestSession 挑选、permissionModeOf scope 提取（C2 默认 auto）。
 */
import { describe, it, expect, vi, beforeEach } from 'vitest'

const { httpMock } = vi.hoisted(() => ({
  httpMock: {
    get: vi.fn(),
    post: vi.fn(),
  },
}))

vi.mock('@/api/http', () => ({ http: httpMock }))

import { fetchSessions, fetchSessionDetail, createSession, formatTokenCount, largestSession } from '@/api/sessions'
import { permissionModeOf, type SessionSummary } from '@/types/session'

beforeEach(() => {
  httpMock.get.mockReset()
  httpMock.post.mockReset()
})

describe('formatTokenCount', () => {
  it('千以下原样显示', () => {
    expect(formatTokenCount(0)).toBe('0')
    expect(formatTokenCount(999)).toBe('999')
  })

  it('千以上以 k 显示', () => {
    expect(formatTokenCount(1000)).toBe('1.0k')
    expect(formatTokenCount(12500)).toBe('12.5k')
  })
})

describe('largestSession', () => {
  it('空列表返回 null', () => {
    expect(largestSession([])).toBeNull()
  })

  it('返回 token 最多的会话', () => {
    const list: SessionSummary[] = [
      { id: 'a', key: 'k1', message_count: 1, token_count: 100 },
      { id: 'b', key: 'k2', message_count: 2, token_count: 5000 },
      { id: 'c', key: 'k3', message_count: 3, token_count: 200 },
    ]
    expect(largestSession(list)?.id).toBe('b')
  })
})

describe('permissionModeOf', () => {
  it('从 scope.values 提取 permission_mode', () => {
    expect(permissionModeOf({ values: { permission_mode: 'supervised' } })).toBe('supervised')
  })

  it('scope 缺失/无 permission_mode 时默认 auto（C2/U6）', () => {
    expect(permissionModeOf(undefined)).toBe('auto')
    expect(permissionModeOf({})).toBe('auto')
    expect(permissionModeOf({ values: { chat: 'direct:ui_1' } })).toBe('auto')
  })
})

describe('会话 API 请求路径', () => {
  it('fetchSessions 请求 GET /sessions 并带 limit', async () => {
    httpMock.get.mockResolvedValue({ sessions: [], total: 0, limit: 50, offset: 0 })
    const page = await fetchSessions({ limit: 10 })
    expect(page.sessions).toEqual([])
    expect(httpMock.get).toHaveBeenCalledWith('/sessions', { query: { limit: 10 } })
  })

  it('fetchSessionDetail 请求 GET /sessions/{key}', async () => {
    httpMock.get.mockResolvedValue({
      session_id: 'ui_x',
      session_key: 'sk_v1_abc',
      message_count: 1,
      token_count: 2,
    })
    const detail = await fetchSessionDetail('sk_v1_abc')
    expect(detail.session_key).toBe('sk_v1_abc')
    expect(detail.token_count).toBe(2)
    expect(httpMock.get).toHaveBeenCalledWith('/sessions/sk_v1_abc', {})
  })

  it('createSession 请求 POST /sessions（新建会话）', async () => {
    httpMock.post.mockResolvedValue({
      session_id: 'ui_1a2b3c',
      session_key: 'sk_v1_new',
      title: '',
    })
    const created = await createSession({ title: '我的新会话' })
    expect(created.session_id).toBe('ui_1a2b3c')
    expect(created.session_key).toBe('sk_v1_new')
    expect(httpMock.post).toHaveBeenCalledWith('/sessions', { title: '我的新会话' }, {})
  })

  it('createSession 无参调用时 POST 空对象', async () => {
    httpMock.post.mockResolvedValue({
      session_id: 'ui_xyz',
      session_key: 'sk_v1_xyz',
    })
    const created = await createSession()
    expect(created.session_id).toBe('ui_xyz')
    expect(httpMock.post).toHaveBeenCalledWith('/sessions', {}, {})
  })
})
