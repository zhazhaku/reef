/**
 * types/chat.ts — 任务聊天室类型。
 *
 * 对应后端 pkg/reef/server/ui/ui.go 的 ChatMessage。
 */
import type { AgentStep } from '@/types/event'

/** 聊天消息（ChatMessage）。 */
export interface ChatMessage {
  id: string
  task_id: string
  sender: string
  /** "user" | "agent" | "system"。 */
  sender_type: string
  content: string
  /** "text" | "code" | "image" | "file"。 */
  content_type: string
  timestamp: string
  /** 本地乐观消息：已插入 UI，等待服务端确认。 */
  pending?: boolean
  /** 本地乐观消息：服务端确认失败。 */
  failed?: boolean
  /**
   * 步骤融入时间流（预留）：数据侧由另一任务从 SSE AgentStep 事件关联到消息。
   * 存在时 MessageTimeline 用步骤气泡样式渲染（kind=thought/tool_call/tool_result），
   * 而非普通角色消息气泡。
   */
  step?: AgentStep | null
}

/** 发送消息请求体。 */
export interface SendChatMessageBody {
  sender: string
  content: string
  content_type?: string
  /** UI 会话 id（可选）。后端用它路由 agent 执行回合（架构 6.2）。 */
  session_id?: string
}

/**
 * 后端 GET /api/v2/chatroom/{taskID} 分页响应。
 *
 * 后端为「正序 offset/limit」分页（offset=0 是最早消息），
 * messages 始终按时间升序排列。
 */
export interface ChatMessagesResponse {
  task_id: string
  messages: ChatMessage[]
  total: number
  limit: number
  offset: number
}

/** fetchChatMessages 分页参数（可选，缺省时返回最新一页）。 */
export interface FetchChatMessagesParams {
  /** 游标：返回早于此消息 id 的 limit 条（升序）。 */
  before?: string
  /** 每页条数（默认 50）。 */
  limit?: number
}
