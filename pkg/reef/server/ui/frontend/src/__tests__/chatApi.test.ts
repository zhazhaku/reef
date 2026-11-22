/**
 * chatApi.test.ts — chat API 分页/发送契约测试（R2-C + C1）。
 *
 * mock http 层，断言 fetchChatMessages / sendChatMessage 生成的请求路径与参数。
 *
 * 适配真实后端契约（src/api/chat.ts）：
 *   - GET /chatroom/{taskID} 返回 { task_id, messages, total, limit, offset }（正序 offset 分页）
 *   - 无 params → 先探测 total（limit=1）再取尾部页（2 次 GET）
 *   - params.before → 直接请求后端 before 游标查询（1 次 GET，带 before+limit 参数，C1）
 *   - sendChatMessage → POST /chatroom/{taskID}/send，body 正确序列化
 */
import { describe, it, expect, vi, beforeEach } from 'vitest'

const { httpMock } = vi.hoisted(() => ({
  httpMock: {
    get: vi.fn(),
    post: vi.fn(),
  },
}))

vi.mock('@/api/http', () => ({ http: httpMock }))

import { fetchChatMessages, sendChatMessage } from '@/api/chat'
import type { ChatMessage, ChatMessagesResponse } from '@/types/chat'

function makeMessages(n: number, base = 0): ChatMessage[] {
  return Array.from({ length: n }, (_, i) => ({
    id: `msg-${base + i}`,
    task_id: 't-001',
    sender: `u${i}`,
    sender_type: 'user',
    content: `消息 ${i}`,
    content_type: 'text',
    timestamp: new Date(Date.now() + i * 1000).toISOString(),
  }))
}

function page(messages: ChatMessage[], total: number, limit: number, offset: number): ChatMessagesResponse {
  return { task_id: 't-001', messages, total, limit, offset }
}

beforeEach(() => {
  httpMock.get.mockReset()
  httpMock.post.mockReset()
})

describe('fetchChatMessages 无 params（最新一页）', () => {
  it('先探测 total（limit=1）再取尾部 offset 页', async () => {
    httpMock.get.mockImplementation((_path: string, opts?: { query?: Record<string, unknown> }) => {
      if (opts?.query?.limit === 1) {
        return Promise.resolve(page([], 60, 1, 0))
      }
      return Promise.resolve(page(makeMessages(50), 60, 50, 10))
    })

    const result = await fetchChatMessages('t-001')
    expect(result).toHaveLength(50)
    // 探测 + 尾部页 = 2 次 GET
    expect(httpMock.get).toHaveBeenCalledTimes(2)
    expect(httpMock.get.mock.calls[0][1].query).toEqual({ limit: 1 })
    expect(httpMock.get.mock.calls[1][1].query).toEqual({ limit: 50, offset: 10 })
  })
})

describe('fetchChatMessages 带 before 游标（C1）', () => {
  it('直接请求后端 before 游标查询（before + limit 参数，单次 GET）', async () => {
    // 后端返回游标之前的 limit 条（升序）。
    httpMock.get.mockResolvedValue(page(makeMessages(5, 10), 20, 5, 0))
    const result = await fetchChatMessages('t-001', { before: 'msg-15', limit: 5 })
    expect(result.map((m) => m.id)).toEqual(['msg-10', 'msg-11', 'msg-12', 'msg-13', 'msg-14'])
    expect(httpMock.get).toHaveBeenCalledTimes(1)
    expect(httpMock.get.mock.calls[0][1].query).toEqual({ before: 'msg-15', limit: 5 })
  })

  it('游标不存在时后端返回空数组', async () => {
    httpMock.get.mockResolvedValue(page([], 5, 10, 0))
    const result = await fetchChatMessages('t-001', { before: 'not-exist', limit: 10 })
    expect(result).toEqual([])
    expect(httpMock.get.mock.calls[0][1].query).toEqual({ before: 'not-exist', limit: 10 })
  })
})

describe('sendChatMessage', () => {
  it('POST /chatroom/{taskId}/send 且 body 正确序列化', async () => {
    httpMock.post.mockResolvedValue({ id: 'm-1', task_id: 't-001' })
    await sendChatMessage('t-001', { sender: 'user', content: '你好' })
    expect(httpMock.post).toHaveBeenCalledTimes(1)
    const [path, body] = httpMock.post.mock.calls[0]
    expect(path).toBe('/chatroom/t-001/send')
    expect(body).toEqual({ sender: 'user', content: '你好' })
  })
})
