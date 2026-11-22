/**
 * eventsStore.test.ts — SSE 连接管理单测（mock EventSource）。
 *
 * 覆盖：connected 状态切换、on/off 事件注册与分发、onerror 触发 3s backoff 重连、
 * 手动 disconnect 停止重连。
 */
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { setActivePinia, createPinia } from 'pinia'
import { useEventsStore, RETRY_DELAY_MS } from '@/stores/eventsStore'
import type { SSEEventName } from '@/types/event'

/** 模拟 EventSource 实例集合（每个 new 记录一个）。 */
const instances: MockEventSourceInstance[] = []

/** Mock EventSource：记录实例、可手动触发 open/error/emit。 */
class MockEventSource {
  static CLOSED = 2
  static OPEN = 1
  static CONNECTING = 0

  readyState: number = MockEventSource.CONNECTING
  onopen: (() => void) | null = null
  onerror: (() => void) | null = null
  onmessage: ((e: MessageEvent) => void) | null = null
  listeners = new Map<string, (e: MessageEvent) => void>()

  close = vi.fn(() => {
    this.readyState = MockEventSource.CLOSED
  })

  addEventListener(type: string, handler: (e: MessageEvent) => void) {
    this.listeners.set(type, handler)
  }

  open = vi.fn(() => {
    this.readyState = MockEventSource.OPEN
    this.onopen?.()
  })

  error = vi.fn(() => {
    this.onerror?.()
  })

  emit(name: string, data: string) {
    const handler = name === 'message' ? this.onmessage : this.listeners.get(name)
    handler?.({ data } as MessageEvent)
  }

  constructor(_url: string) {
    instances.push(this)
  }
}

/** Mock EventSource 实例类型（class 的实例类型）。 */
type MockEventSourceInstance = InstanceType<typeof MockEventSource>

function installMockEventSource() {
  instances.length = 0
  vi.stubGlobal('EventSource', MockEventSource)
}

beforeEach(() => {
  setActivePinia(createPinia())
  installMockEventSource()
  vi.useFakeTimers()
})

afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
  const store = useEventsStore()
  store.disconnect()
})

describe('eventsStore 连接与状态', () => {
  it('connect() 建立 EventSource，onopen 后 connected=true', () => {
    const store = useEventsStore()
    expect(store.connected).toBe(false)
    store.connect()
    expect(instances).toHaveLength(1)
    expect(instances[0].readyState).toBe(MockEventSource.CONNECTING)
    instances[0].open()
    expect(store.connected).toBe(true)
    expect(store.retryCount).toBe(0)
  })

  it('on()/off() 事件注册与分发（stats_update）', () => {
    const store = useEventsStore()
    const handler = vi.fn()
    const unsubscribe = store.on('stats_update' as SSEEventName, handler)
    store.connect()
    instances[0].open()
    instances[0].emit('stats_update', JSON.stringify({ connected_clients: 3 }))
    expect(handler).toHaveBeenCalledTimes(1)
    expect(handler).toHaveBeenCalledWith({ connected_clients: 3 })
    unsubscribe()
    instances[0].emit('stats_update', JSON.stringify({ connected_clients: 4 }))
    expect(handler).toHaveBeenCalledTimes(1)
  })

  it('disconnect() 停止自动重连并置 connected=false', () => {
    const store = useEventsStore()
    store.connect()
    instances[0].open()
    expect(store.connected).toBe(true)
    store.disconnect()
    expect(store.connected).toBe(false)
    expect(instances[0].close).toHaveBeenCalled()
  })
})

describe('eventsStore 自动重连（3s backoff）', () => {
  it('onerror 触发 connected=false、retryCount 递增、3s 后重新建立连接', () => {
    const store = useEventsStore()
    store.connect()
    instances[0].open()
    expect(store.connected).toBe(true)

    // 触发断线
    instances[0].error()
    expect(store.connected).toBe(false)
    expect(store.retryCount).toBe(1)

    // 3s 后应重连（establish → new EventSource）
    expect(instances).toHaveLength(1)
    vi.advanceTimersByTime(RETRY_DELAY_MS)
    expect(instances).toHaveLength(2)
    expect(store.retryCount).toBe(1) // 重连成功前 retryCount 保留

    // 重连后 onopen 复位
    instances[1].open()
    expect(store.connected).toBe(true)
    expect(store.retryCount).toBe(0)
  })

  it('重连定时器唯一：连续 onerror 只注册一个 3s 定时器', () => {
    const store = useEventsStore()
    store.connect()
    instances[0].open()
    instances[0].error()
    instances[0].error()
    instances[0].error()
    vi.advanceTimersByTime(RETRY_DELAY_MS)
    // 3 次 error 只应触发 1 次重连
    expect(instances).toHaveLength(2)
    expect(store.retryCount).toBe(3)
  })
})
