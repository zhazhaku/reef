/**
 * api/chat.ts — GET/POST /api/v2/chatroom/{taskID} 与 /send。
 *
 * 后端契约（pkg/reef/server/ui/ui.go）：
 * - GET  /api/v2/chatroom/{taskID}           返回 { task_id, messages, total, limit, offset }（正序 offset 分页）
 * - GET  /api/v2/chatroom/{taskID}?before={id} 返回早于游标 { id } 的 limit 条（升序游标分页，C1）
 * - POST /api/v2/chatroom/{taskID}/send  返回单条 ChatMessage，并 publish `chatroom_message` SSE 事件
 */

import { http } from './http'
import type { QueryParams } from '@/types/api'
import type {
  ChatMessage,
  ChatMessagesResponse,
  FetchChatMessagesParams,
  SendChatMessageBody,
} from '@/types/chat'

/** 默认每页条数（对齐后端 limit 默认值）。导出供 ThreadView 等消费方引用，避免魔法数漂移。 */
export const DEFAULT_PAGE_LIMIT = 50

function fetchPage(
  taskId: string,
  query: QueryParams,
  signal?: AbortSignal,
): Promise<ChatMessagesResponse> {
  return http.get<ChatMessagesResponse>(`/chatroom/${encodeURIComponent(taskId)}`, { query, signal })
}

/**
 * 拉取任务会话消息。
 *
 * - 无 params：返回最新一页（默认 50 条，升序），适合聊天初始渲染。
 * - params.before：游标分页，返回「早于该消息 id」的 limit 条（升序）。
 *   后端已原生支持 before 游标查询（C1），不再全量拉取后内存定位。
 * - params.limit：覆盖每页条数（默认 50）。
 */
export async function fetchChatMessages(
  taskId: string,
  params?: FetchChatMessagesParams,
  signal?: AbortSignal,
): Promise<ChatMessage[]> {
  const limit = params?.limit && params.limit > 0 ? params.limit : DEFAULT_PAGE_LIMIT

  // before 游标：直接走后端游标查询，返回游标之前的 limit 条。
  if (params?.before) {
    const page = await fetchPage(taskId, { before: params.before, limit }, signal)
    return page.messages
  }

  // 无游标：返回最新一页（先探测 total，再取尾部 offset）。
  const probe = await fetchPage(taskId, { limit: 1 }, signal)
  const offset = Math.max(0, probe.total - limit)
  const tail = await fetchPage(taskId, { limit, offset }, signal)
  return tail.messages
}

/** 发送会话消息（返回服务端落库后的 ChatMessage）。 */
export function sendChatMessage(
  taskId: string,
  body: SendChatMessageBody,
): Promise<ChatMessage> {
  return http.post<ChatMessage>(`/chatroom/${encodeURIComponent(taskId)}/send`, body)
}
