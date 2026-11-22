/**
 * stores/eventsStore.ts — SSE 连接管理（Pinia store）。
 *
 * - 单例 EventSource（连接 /api/v2/events）
 * - 自动重连：断线后 3s backoff（模块级常量 RETRY_DELAY_MS）
 * - 暴露 connected 状态与 retryCount
 * - on()/off() 事件监听：按事件名分发（stats_update / task_update / ...）
 *
 * 用法：
 *   const events = useEventsStore()
 *   events.on('stats_update', (data) => { ... })
 *   events.connect()
 *   // 组件卸载时 events.off('stats_update', handler)
 */

import { defineStore } from 'pinia'
import { SSE_EVENT_NAMES, type SSEEventName } from '@/types/event'

/** 重连退避间隔（毫秒）。 */
export const RETRY_DELAY_MS = 3000

type EventData = unknown
type EventHandler = (data: EventData) => void

interface RegisteredHandler {
  handler: EventHandler
}

/** EventSource 实例（模块级单例，不入响应式状态）。 */
let es: EventSource | null = null
let reconnectTimer: number | null = null
let manuallyClosed = false

/** 事件名 → 处理器表。 */
const listeners = new Map<SSEEventName, Set<RegisteredHandler>>()
const allListeners = new Set<RegisteredHandler>()

function parseData(raw: string): EventData {
  try {
    return JSON.parse(raw) as unknown
  } catch {
    return raw
  }
}

function dispatchEvent(eventName: SSEEventName, raw: string): void {
  const data = parseData(raw)
  const set = listeners.get(eventName)
  if (set) {
    for (const entry of set) entry.handler(data)
  }
  for (const entry of allListeners) entry.handler(data)
}

export const useEventsStore = defineStore('events', {
  state: () => ({
    connected: false,
    retryCount: 0,
  }),

  actions: {
    /** 建立（或复用）SSE 连接。 */
    connect(): void {
      manuallyClosed = false
      if (es && es.readyState !== EventSource.CLOSED) {
        // 已有活动连接。
        return
      }
      this.establish()
    },

    /** 建立底层连接并注册各事件监听。 */
    establish(): void {
      if (es) {
        es.close()
        es = null
      }
      es = new EventSource('/api/v2/events')

      es.onopen = () => {
        this.connected = true
        this.retryCount = 0
      }

      es.onerror = () => {
        this.connected = false
        this.retryCount += 1
        this.scheduleReconnect()
      }

      // 已知命名事件（由 types/event.ts 的 SSE_EVENT_NAMES 派生，覆盖既有 11 个
      // + 阶段 B 新增 agent_thought/agent_tool_call/agent_tool_result）+ 默认 message 兜底。
      const names: readonly SSEEventName[] = SSE_EVENT_NAMES
      for (const name of names) {
        es.addEventListener(name, (e) => {
          dispatchEvent(name, (e as MessageEvent<string>).data)
        })
      }
      es.onmessage = (e) => {
        dispatchEvent('activity_event' as SSEEventName, (e as MessageEvent<string>).data)
      }
    },

    /** 断线后 3s backoff 重连（避免重复定时器）。 */
    scheduleReconnect(): void {
      if (manuallyClosed) return
      if (reconnectTimer !== null) return
      reconnectTimer = window.setTimeout(() => {
        reconnectTimer = null
        if (!manuallyClosed) this.establish()
      }, RETRY_DELAY_MS)
    },

    /** 手动断开（停止自动重连）。 */
    disconnect(): void {
      manuallyClosed = true
      if (reconnectTimer !== null) {
        window.clearTimeout(reconnectTimer)
        reconnectTimer = null
      }
      if (es) {
        es.close()
        es = null
      }
      this.connected = false
    },

    /** 注册命名事件监听；返回取消函数。 */
    on(eventName: SSEEventName, handler: EventHandler): () => void {
      let set = listeners.get(eventName)
      if (!set) {
        set = new Set<RegisteredHandler>()
        listeners.set(eventName, set)
      }
      const entry: RegisteredHandler = { handler }
      set.add(entry)
      return () => this.off(eventName, handler)
    },

    /** 移除指定事件监听。 */
    off(eventName: SSEEventName, handler: EventHandler): void {
      const set = listeners.get(eventName)
      if (!set) return
      for (const entry of set) {
        if (entry.handler === handler) {
          set.delete(entry)
          break
        }
      }
      if (set.size === 0) listeners.delete(eventName)
    },

    /** 监听所有事件（调试/统计用）。 */
    onAll(handler: EventHandler): () => void {
      const entry: RegisteredHandler = { handler }
      allListeners.add(entry)
      return () => {
        allListeners.delete(entry)
      }
    },
  },
})
