/**
 * ThreadViewSteps.test.ts — ThreadView 步骤融入时间流 + 会话状态管理集成测试。
 *
 * 通过 mock eventsStore 捕获 SSE handler，手动触发 agent_thought /
 * agent_tool_call / agent_tool_result / chat_message，验证：
 * - 步骤融入时间流：SSE 步骤转为带 step 字段的消息，由 MessageTimeline 渲染
 *   message-step（不再是底部独立「执行过程」面板 agent-steps-panel，问题7）
 * - 按 stepId upsert 不重复、running → done 状态流转
 * - 会话切换（watch route taskId）重置 messages / agentSteps（问题3）
 * - 收到最终回复（chat_message）时 running tool_call 兜底置 done（问题5）
 * - sessionId / taskId 过滤（问题3 步骤按会话隔离）
 */
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { reactive } from 'vue'
import { createPinia, setActivePinia } from 'pinia'

/** mock eventsStore：on 捕获 handler 供测试触发。 */
const eventHandlers = new Map<string, (data: unknown) => void>()
let routeQuery: Record<string, string> = {}
/** 路由参数可变（响应式），用于触发 ThreadView 的 watch(taskId)。 */
const routeState = reactive({ params: { taskId: 't1' }, query: routeQuery })

vi.mock('vue-router', () => ({
  useRoute: () => routeState,
  useRouter: () => ({
    push: vi.fn(),
  }),
}))

vi.mock('@/stores/clusterStore', () => ({
  useClusterStore: () => ({
    tasks: [],
    loading: false,
    refreshAll: vi.fn().mockResolvedValue(undefined),
    refreshTasks: vi.fn(),
  }),
}))

vi.mock('@/stores/eventsStore', () => ({
  useEventsStore: () => ({
    connected: false,
    connect: vi.fn(),
    on: vi.fn((name: string, handler: (data: unknown) => void) => {
      eventHandlers.set(name, handler)
      return () => {
        eventHandlers.delete(name)
      }
    }),
  }),
}))

vi.mock('@/api/chat', () => ({
  fetchChatMessages: vi.fn().mockImplementation(() => Promise.resolve([])),
  sendChatMessage: vi.fn().mockResolvedValue({
    id: 'm1',
    task_id: 't1',
    sender: 'user',
    sender_type: 'user',
    content: 'hi',
    content_type: 'text',
    timestamp: new Date().toISOString(),
  }),
  DEFAULT_PAGE_LIMIT: 50,
}))

import ThreadView from '@/views/ThreadView.vue'
import { fetchChatMessages } from '@/api/chat'

function emitEvent(name: string, data: unknown): void {
  eventHandlers.get(name)?.(data)
}

function stepData(overrides: Record<string, unknown>): Record<string, unknown> {
  return {
    taskId: 't1',
    sessionId: 'ui_abc',
    kind: 'thought',
    status: 'done',
    content: '思考中',
    sequence: 1,
    ts: 1000,
    ...overrides,
  }
}

/** 在 jsdom 中模拟滚动尺寸（MessageTimeline 依赖 scrollHeight/scrollTop/scrollTo）。 */
function stubViewportGeometry(): void {
  Object.defineProperty(HTMLElement.prototype, 'clientHeight', {
    configurable: true,
    value: 600,
  })
  Object.defineProperty(HTMLElement.prototype, 'scrollHeight', {
    configurable: true,
    value: 800,
  })
  Object.defineProperty(HTMLElement.prototype, 'scrollTop', {
    configurable: true,
    value: 0,
    writable: true,
  })
  Object.defineProperty(HTMLElement.prototype, 'scrollTo', {
    configurable: true,
    value: () => undefined,
  })
}

async function mountThread(query: Record<string, string> = {}): Promise<ReturnType<typeof mount>> {
  setActivePinia(createPinia())
  eventHandlers.clear()
  routeQuery = query
  routeState.params = { taskId: 't1' }
  routeState.query = routeQuery
  const wrapper = mount(ThreadView, {
    attachTo: document.body,
  })
  await flushPromises()
  return wrapper
}

describe('ThreadView 步骤融入时间流 + 会话状态管理', () => {
  beforeEach(() => {
    eventHandlers.clear()
    routeQuery = {}
    stubViewportGeometry()
  })

  afterEach(() => {
    // 清理 attachTo: document.body 残留的组件 DOM，避免跨测试泄漏。
    document.body.innerHTML = ''
  })

  it('SSE agent_thought → 步骤融入时间流渲染 message-step（不再有底部独立面板）', async () => {
    const wrapper = await mountThread()
    // 问题7：底部独立「执行过程」面板已移除。
    expect(wrapper.find('[data-testid="agent-steps-panel"]').exists()).toBe(false)

    emitEvent('agent_thought', stepData({ stepId: 'step_1_1' }))
    await flushPromises()

    // 步骤以 step 消息融入 MessageTimeline 时间流。
    const stepBubble = wrapper.find('[data-testid="message-step"]')
    expect(stepBubble.exists()).toBe(true)
    expect(wrapper.text()).toContain('思考中')
    // 顶部保留轻量统计。
    expect(wrapper.find('[data-testid="agent-steps-count"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('thought→tool_call→tool_result 三条 step 消息融入时间流，running→done 状态流转', async () => {
    const wrapper = await mountThread()
    emitEvent('agent_thought', stepData({ stepId: 'step_1_1' }))
    emitEvent(
      'agent_tool_call',
      stepData({
        stepId: 'step_1_2',
        kind: 'tool_call',
        name: 'exec',
        arguments: '{"cmd":"ls"}',
        status: 'running',
        content: '',
        sequence: 2,
      }),
    )
    emitEvent(
      'agent_tool_result',
      stepData({
        stepId: 'step_1_3',
        kind: 'tool_result',
        status: 'done',
        content: '目录列表',
        sequence: 3,
      }),
    )
    await flushPromises()

    // 三条步骤全部作为 step 消息出现在时间流。
    expect(wrapper.findAll('[data-testid="message-step"]')).toHaveLength(3)
    expect(wrapper.text()).toContain('exec')

    // 同 stepId 状态流转：tool_call running → done。
    emitEvent(
      'agent_tool_call',
      stepData({
        stepId: 'step_1_2',
        kind: 'tool_call',
        name: 'exec',
        arguments: '{"cmd":"ls"}',
        status: 'done',
        content: '',
        sequence: 2,
      }),
    )
    await flushPromises()
    expect(wrapper.findAll('[data-testid="message-step"]')).toHaveLength(3) // upsert 不新增
    expect(wrapper.text()).toContain('完成')
    wrapper.unmount()
  })

  it('会话切换（watch taskId）重置 agentSteps / messages（问题3）', async () => {
    const wrapper = await mountThread()
    emitEvent('agent_thought', stepData({ stepId: 'step_1_1' }))
    emitEvent(
      'agent_tool_call',
      stepData({
        stepId: 'step_1_2',
        kind: 'tool_call',
        name: 'exec',
        status: 'running',
        sequence: 2,
      }),
    )
    await flushPromises()
    expect(wrapper.findAll('[data-testid="message-step"]')).toHaveLength(2)

    // 路由切换到新会话 t2（组件复用，watch 应重置所有会话态）。
    routeState.params = { taskId: 't2' }
    await flushPromises()
    // 旧会话步骤被清空，顶部统计消失。
    expect(wrapper.find('[data-testid="agent-steps-count"]').exists()).toBe(false)
    expect(wrapper.findAll('[data-testid="message-step"]')).toHaveLength(0)

    // 新会话的步骤可以正常渲染。
    emitEvent('agent_thought', stepData({ stepId: 'step_5_1', taskId: 't2' }))
    await flushPromises()
    expect(wrapper.findAll('[data-testid="message-step"]')).toHaveLength(1)
    wrapper.unmount()
  })

  it('收到最终回复（chat_message）时 running tool_call 兜底置 done（问题5）', async () => {
    const wrapper = await mountThread()
    emitEvent(
      'agent_tool_call',
      stepData({
        stepId: 'step_1_1',
        kind: 'tool_call',
        name: 'exec',
        status: 'running',
        content: '',
        sequence: 1,
      }),
    )
    await flushPromises()
    // 没有 tool_feedback 推送 → 步骤仍 running。
    expect(wrapper.text()).toContain('执行中')

    // agent 最终回复到达（chat_message 事件）。
    emitEvent('chat_message', {
      id: 'm-final-1',
      task_id: 't1',
      sender: 'Agent',
      sender_type: 'agent',
      content: '完成',
      content_type: 'text',
      timestamp: new Date().toISOString(),
    })
    await flushPromises()
    // 兜底：running tool_call → done。
    expect(wrapper.text()).toContain('完成')
    expect(wrapper.text()).not.toContain('执行中')
    wrapper.unmount()
  })

  it('sessionId 过滤：事件 sessionId 与当前会话不符时不渲染', async () => {
    const wrapper = await mountThread({ session: 'ui_abc' })

    emitEvent('agent_thought', stepData({ stepId: 'step_2_1', sessionId: 'other' }))
    await flushPromises()
    expect(wrapper.find('[data-testid="message-step"]').exists()).toBe(false)

    // 匹配会话的步骤正常渲染。
    emitEvent('agent_thought', stepData({ stepId: 'step_2_2', sessionId: 'ui_abc' }))
    await flushPromises()
    expect(wrapper.findAll('[data-testid="message-step"]')).toHaveLength(1)
    wrapper.unmount()
  })

  it('taskId 过滤：事件 taskId 与当前任务不符时不渲染', async () => {
    const wrapper = await mountThread()
    emitEvent('agent_thought', stepData({ stepId: 'step_3_1', taskId: 'other-task' }))
    await flushPromises()
    expect(wrapper.find('[data-testid="message-step"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('问题3：chat_message（AgentStepEvent 载荷）最终回复转换显示在会话窗口', async () => {
    const wrapper = await mountThread()
    // 桥接层 chat_message 载荷为 AgentStepEvent 格式（带 messageId、无 id/task_id）。
    emitEvent('chat_message', {
      taskId: 't1',
      sessionId: '',
      messageId: 'msg_abc123',
      stepId: 'step_1_9',
      kind: '',
      content: '✅ 任务完成，这是 agent 的最终回复',
      status: 'done',
      ts: Date.now(),
    })
    await flushPromises()
    // 回复出现在时间流：因带 step 字段 → 渲染为 assistant 类型 step 气泡。
    expect(wrapper.find('[data-testid="message-step"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('✅ 任务完成，这是 agent 的最终回复')
    wrapper.unmount()
  })

  it('问题3：chat_message 按 messageId 去重，重复事件不重复渲染', async () => {
    const wrapper = await mountThread()
    const payload = {
      taskId: 't1',
      sessionId: '',
      messageId: 'msg_dup_1',
      stepId: 'step_1_9',
      kind: '',
      content: '去重回复内容',
      status: 'done',
      ts: Date.now(),
    }
    emitEvent('chat_message', payload)
    emitEvent('chat_message', payload)
    await flushPromises()
    // 同一 messageId 只渲染一次（去重）。
    const steps = wrapper.findAll('[data-testid="message-step"]')
    expect(steps.length).toBe(1)
    expect(steps[0].text()).toContain('去重回复内容')
    wrapper.unmount()
  })

  it('问题3：chat_message taskId 与当前会话不匹配时丢弃', async () => {
    const wrapper = await mountThread()
    emitEvent('chat_message', {
      taskId: 'other-task',
      sessionId: '',
      messageId: 'msg_other',
      stepId: 'step_1_9',
      kind: '',
      content: '不属于本会话的回复',
      status: 'done',
      ts: Date.now(),
    })
    await flushPromises()
    expect(wrapper.text()).not.toContain('不属于本会话的回复')
    wrapper.unmount()
  })

  it('A-3：chat_message 载荷无 messageId 但 kind=assistant 时仍显示最终回复', async () => {
    const wrapper = await mountThread()
    // SSE 实测载荷：taskId:""、kind:"assistant"、stepId，无 messageId/id/task_id。
    emitEvent('chat_message', {
      taskId: '',
      sessionId: 'ui_abc',
      kind: 'assistant',
      stepId: 'step_2_1',
      content: '这是没有 messageId 的最终回复',
      status: 'done',
      ts: Date.now(),
    })
    await flushPromises()
    // 分支1 放宽后：kind=assistant 载荷被识别，最终回复显示在会话窗口。
    expect(wrapper.find('[data-testid="message-step"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('这是没有 messageId 的最终回复')
    wrapper.unmount()
  })

  it('A-3：chat_message 无 messageId 且 kind=assistant 时按 stepId 去重', async () => {
    const wrapper = await mountThread()
    const payload = {
      taskId: '',
      sessionId: 'ui_abc',
      kind: 'assistant',
      stepId: 'step_2_5',
      content: '无 messageId 去重回复',
      status: 'done',
      ts: Date.now(),
    }
    emitEvent('chat_message', payload)
    emitEvent('chat_message', payload)
    await flushPromises()
    // 同一 stepId 只渲染一次（按 step-<stepId> 去重）。
    const steps = wrapper.findAll('[data-testid="message-step"]')
    expect(steps.length).toBe(1)
    expect(steps[0].text()).toContain('无 messageId 去重回复')
    wrapper.unmount()
  })

  it('A-3：sessionId 匹配的 AgentStepEvent 载荷（无 messageId）也显示', async () => {
    const wrapper = await mountThread({ session: 'ui_abc' })
    // 有 stepId + sessionId 匹配，但无 messageId、无 kind（旧桥接层形态）。
    emitEvent('chat_message', {
      taskId: 't1',
      sessionId: 'ui_abc',
      stepId: 'step_3_1',
      content: 'sessionId 匹配回复',
      status: 'done',
      ts: Date.now(),
    })
    await flushPromises()
    expect(wrapper.find('[data-testid="message-step"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('sessionId 匹配回复')
    wrapper.unmount()
  })

  it('B-1：loadMessages 回放带 step 的消息重建 agentSteps（切回步骤重现）', async () => {
    // mock fetchChatMessages 返回带 step 字段的 chatroom 消息（后端 B-1 持久化步骤）。
    vi.mocked(fetchChatMessages).mockResolvedValueOnce([
      {
        id: 'm-step-thought',
        task_id: 't1',
        sender: 'Agent',
        sender_type: 'agent',
        content: '步骤思考内容',
        content_type: 'text',
        timestamp: new Date().toISOString(),
        step: {
          id: 'step_9_1',
          taskId: 't1',
          sessionId: 'ui_abc',
          kind: 'thought' as const,
          status: 'done' as const,
          content: '步骤思考内容',
          sequence: 1,
          ts: Date.now() - 2000,
        },
      },
      {
        id: 'm-step-tool',
        task_id: 't1',
        sender: 'Agent',
        sender_type: 'agent',
        content: '',
        content_type: 'text',
        timestamp: new Date().toISOString(),
        step: {
          id: 'step_9_2',
          taskId: 't1',
          sessionId: 'ui_abc',
          kind: 'tool_call' as const,
          status: 'done' as const,
          name: 'exec',
          arguments: '{"cmd":"ls"}',
          content: '',
          sequence: 2,
          ts: Date.now() - 1000,
        },
      },
      {
        id: 'm-user',
        task_id: 't1',
        sender: '我',
        sender_type: 'user',
        content: '你好',
        content_type: 'text',
        timestamp: new Date().toISOString(),
      },
    ])
    const wrapper = await mountThread()
    // 步骤被回放进 agentSteps → 以 step 气泡渲染；普通用户消息保留。
    expect(wrapper.findAll('[data-testid="message-step"]')).toHaveLength(2)
    expect(wrapper.text()).toContain('步骤思考内容')
    expect(wrapper.text()).toContain('你好')
    expect(wrapper.find('[data-testid="agent-steps-count"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('B-1：回放步骤不重复渲染（agentSteps 不产生消息列表重复项）', async () => {
    // 同一 step 在消息列表出现（持久化），回放进 agentSteps 后不应再以普通消息重复。
    const stepObj = {
      id: 'step_10_1',
      taskId: 't1',
      sessionId: 'ui_abc',
      kind: 'tool_result' as const,
      status: 'done' as const,
      content: '工具结果内容',
      sequence: 1,
      ts: Date.now(),
    }
    vi.mocked(fetchChatMessages).mockResolvedValueOnce([
      {
        id: 'm-step-result',
        task_id: 't1',
        sender: 'Agent',
        sender_type: 'agent',
        content: '工具结果内容',
        content_type: 'text',
        timestamp: new Date().toISOString(),
        step: stepObj,
      },
    ])
    const wrapper = await mountThread()
    // 只渲染一次（agentSteps → stepMsgs），没有普通消息重复。
    const steps = wrapper.findAll('[data-testid="message-step"]')
    expect(steps.length).toBe(1)
    expect(wrapper.text()).toContain('工具结果内容')
    wrapper.unmount()
  })
})
