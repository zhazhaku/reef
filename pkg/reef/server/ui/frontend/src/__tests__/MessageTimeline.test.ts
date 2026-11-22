/**
 * MessageTimeline.test.ts — 消息时间流组件单测（重构后）。
 *
 * 重构覆盖（问题 1/2/6 + step 预留）：
 * - 流式布局：所有消息整块渲染（不再固定 ROW_HEIGHT=96px 虚拟窗口），长消息不重叠
 * - markdown 渲染：**加粗** / `code` / 代码块 / 链接 / XSS 消毒
 * - step 类型消息：thought / tool_call / tool_result 步骤气泡
 * - 保留原行为：空态 EmptyState、load-earlier（滚动到顶 + hasEarlier 守卫）、pending/failed 状态标记
 */
import { describe, it, expect, vi, afterEach } from 'vitest'
import { mount } from '@vue/test-utils'
import MessageTimeline from '@/components/thread/MessageTimeline.vue'
import type { ChatMessage } from '@/types/chat'
import type { AgentStep } from '@/types/event'

function makeMessages(n: number): ChatMessage[] {
  return Array.from({ length: n }, (_, i) => ({
    id: `msg-${i}`,
    task_id: 't1',
    sender: `u${i}`,
    sender_type: i % 3 === 0 ? 'user' : i % 3 === 1 ? 'agent' : 'system',
    content: `消息 ${i}：这是一条测试内容`,
    content_type: 'text',
    timestamp: new Date(Date.now() + i * 1000).toISOString(),
  }))
}

/** 构造一个 AgentStep（步骤气泡用例）。 */
function makeStep(overrides: Partial<AgentStep> = {}): AgentStep {
  return {
    id: 'step_1_1',
    taskId: 't1',
    sessionId: 's1',
    kind: 'thought',
    status: 'done',
    content: '思考内容',
    sequence: 1,
    ts: Date.now(),
    ...overrides,
  }
}

/** 在 jsdom 中模拟滚动尺寸：clientHeight=600、scrollTo 为空操作。 */
function stubViewportGeometry() {
  Object.defineProperty(HTMLElement.prototype, 'clientHeight', {
    configurable: true,
    value: 600,
  })
  Object.defineProperty(HTMLElement.prototype, 'scrollTo', {
    configurable: true,
    value: vi.fn(),
  })
}

/** 模拟滚动到顶部（scrollTop=0）。 */
async function scrollToTop(wrapper: ReturnType<typeof mount>) {
  const viewport = wrapper.get('[data-testid="message-viewport"]').element
  Object.defineProperty(viewport, 'scrollTop', { configurable: true, value: 0 })
  Object.defineProperty(viewport, 'scrollHeight', { configurable: true, value: 10000 })
  await wrapper.get('[data-testid="message-viewport"]').trigger('scroll')
}

afterEach(() => {
  vi.restoreAllMocks()
})

describe('MessageTimeline 消息列表（流式布局，长消息不重叠）', () => {
  it('空列表显示 EmptyState（暂无消息）', () => {
    const wrapper = mount(MessageTimeline, { props: { messages: [] } })
    expect(wrapper.text()).toContain('暂无消息')
  })

  it('所有消息整块渲染（不再固定行高虚拟窗口）：100 条全部出现', () => {
    stubViewportGeometry()
    const messages = makeMessages(100)
    const wrapper = mount(MessageTimeline, { props: { messages } })
    expect(wrapper.findAll('[data-testid="message-item"]')).toHaveLength(100)
    expect(wrapper.text()).toContain('消息 0')
    expect(wrapper.text()).toContain('消息 99')
  })

  it('长消息不重叠：无绝对定位、消息在正常文档流中', () => {
    stubViewportGeometry()
    const longContent = Array.from({ length: 60 }, (_, i) => `第 ${i} 行长文本内容`).join('\n')
    const messages = [
      { ...makeMessages(1)[0], content: longContent + '\n结尾标记' },
      makeMessages(1)[0],
    ]
    const wrapper = mount(MessageTimeline, { props: { messages } })
    const items = wrapper.findAll('[data-testid="message-item"]')
    expect(items).toHaveLength(2)
    // 旧虚拟滚动使用绝对定位重叠——新实现绝不使用 .absolute 定位
    expect(wrapper.findAll('[data-testid="message-viewport"] .absolute')).toHaveLength(0)
    expect((items[0].element as HTMLElement).style.position).not.toBe('absolute')    // 长消息内容完整渲染
    expect(wrapper.text()).toContain('结尾标记')
    expect(wrapper.text()).toContain('第 59 行长文本内容')
  })
})

describe('MessageTimeline load-earlier（分页守卫）', () => {
  it('滚动到顶部附近触发 load-earlier', async () => {
    stubViewportGeometry()
    const wrapper = mount(MessageTimeline, { props: { messages: makeMessages(100) } })
    await scrollToTop(wrapper)
    expect(wrapper.emitted('load-earlier')).toBeTruthy()
  })

  it('hasEarlier=false 时滚动到顶部不触发 load-earlier', async () => {
    stubViewportGeometry()
    const wrapper = mount(MessageTimeline, {
      props: { messages: makeMessages(100), hasEarlier: false },
    })
    await scrollToTop(wrapper)
    expect(wrapper.emitted('load-earlier')).toBeUndefined()
  })

  it('hasEarlier=true（默认）滚动到顶部触发 load-earlier', async () => {
    stubViewportGeometry()
    const wrapper = mount(MessageTimeline, { props: { messages: makeMessages(100) } })
    await scrollToTop(wrapper)
    expect(wrapper.emitted('load-earlier')).toHaveLength(1)
  })

  it('空消息时不渲染 viewport 且无 load-earlier', () => {
    stubViewportGeometry()
    const wrapper = mount(MessageTimeline, {
      props: { messages: [], hasEarlier: true },
    })
    expect(wrapper.find('[data-testid="message-viewport"]').exists()).toBe(false)
    expect(wrapper.emitted('load-earlier')).toBeUndefined()
  })

  it('「加载更早」按钮点击直接触发 load-earlier', async () => {
    stubViewportGeometry()
    const wrapper = mount(MessageTimeline, { props: { messages: makeMessages(5) } })
    await wrapper.get('[data-testid="load-earlier-btn"]').trigger('click')
    expect(wrapper.emitted('load-earlier')).toHaveLength(1)
  })
})

describe('MessageTimeline 发送状态标记', () => {
  it('pending 乐观消息显示「发送中…」', () => {
    stubViewportGeometry()
    const messages = makeMessages(1)
    messages[0] = { ...messages[0], pending: true }
    const wrapper = mount(MessageTimeline, { props: { messages } })
    expect(wrapper.text()).toContain('发送中…')
    expect(wrapper.text()).not.toContain('发送失败')
  })

  it('failed 失败消息显示「发送失败」Badge', () => {
    stubViewportGeometry()
    const messages = makeMessages(1)
    messages[0] = { ...messages[0], failed: true }
    const wrapper = mount(MessageTimeline, { props: { messages } })
    expect(wrapper.text()).toContain('发送失败')
  })
})

describe('MessageTimeline markdown 渲染', () => {
  it('渲染加粗 / 行内代码 / 链接', () => {
    stubViewportGeometry()
    const messages = [
      {
        ...makeMessages(1)[0],
        content: '**加粗文本** 和 `inline code` 和 [链接](https://example.com)',
      },
    ]
    const wrapper = mount(MessageTimeline, { props: { messages } })
    const html = wrapper.find('[data-testid="message-content"]').html()
    expect(html).toContain('<strong>加粗文本</strong>')
    expect(html).toContain('<code>inline code</code>')
    expect(html).toContain('href="https://example.com"')
  })

  it('渲染代码块为 pre > code', () => {
    stubViewportGeometry()
    const messages = [
      { ...makeMessages(1)[0], content: '```js\nconst a = 1;\n```' },
    ]
    const wrapper = mount(MessageTimeline, { props: { messages } })
    const html = wrapper.find('[data-testid="message-content"]').html()
    expect(html).toContain('<pre')
    expect(html).toContain('<code')
    expect(wrapper.text()).toContain('const a = 1;')
  })

  it('XSS 消毒：script 标签被 DOMPurify 移除', () => {
    stubViewportGeometry()
    const messages = [
      { ...makeMessages(1)[0], content: '<script>alert(1)</script>**安全文本**' },
    ]
    const wrapper = mount(MessageTimeline, { props: { messages } })
    const html = wrapper.find('[data-testid="message-content"]').html()
    expect(html).not.toContain('<script')
    expect(wrapper.text()).toContain('安全文本')
  })
})

describe('MessageTimeline step 步骤气泡', () => {
  it('thought 类型：💭 思考气泡 + 内容 + 完成状态', () => {
    stubViewportGeometry()
    const messages = [
      {
        ...makeMessages(1)[0],
        step: makeStep({ kind: 'thought', content: '我思考一下这个问题…', status: 'done' }),
      },
    ]
    const wrapper = mount(MessageTimeline, { props: { messages } })
    expect(wrapper.find('[data-testid="message-step"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('💭')
    expect(wrapper.text()).toContain('思考')
    expect(wrapper.text()).toContain('我思考一下这个问题')
    expect(wrapper.text()).toContain('完成')
    // 步骤气泡不应渲染普通消息气泡
    expect(wrapper.find('[data-testid="message-bubble"]').exists()).toBe(false)
  })

  it('tool_call 类型：🔧 工具卡含 name/arguments 格式化 + 执行中状态', () => {
    stubViewportGeometry()
    const messages = [
      {
        ...makeMessages(1)[0],
        step: makeStep({
          kind: 'tool_call',
          name: 'exec',
          arguments: '{"cmd":"ls -la"}',
          status: 'running',
        }),
      },
    ]
    const wrapper = mount(MessageTimeline, { props: { messages } })
    expect(wrapper.text()).toContain('🔧')
    expect(wrapper.text()).toContain('工具调用')
    expect(wrapper.text()).toContain('exec')
    expect(wrapper.text()).toContain('执行中')
    const args = wrapper.find('[data-testid="message-step-arguments"]').text()
    expect(args).toContain('cmd')
    expect(args).toContain('ls -la')
  })

  it('tool_result 类型：📦 结果气泡 + 内容', () => {
    stubViewportGeometry()
    const messages = [
      {
        ...makeMessages(1)[0],
        step: makeStep({ kind: 'tool_result', content: '命令执行成功，输出 42 行', status: 'done' }),
      },
    ]
    const wrapper = mount(MessageTimeline, { props: { messages } })
    expect(wrapper.text()).toContain('📦')
    expect(wrapper.text()).toContain('工具结果')
    expect(wrapper.text()).toContain('命令执行成功')
  })

  it('step 与普通消息混合渲染：各自使用正确容器', () => {
    stubViewportGeometry()
    const messages = [
      makeMessages(1)[0],
      {
        ...makeMessages(1)[0],
        step: makeStep({ kind: 'tool_call', name: 'read_file', arguments: '{"path":"a.txt"}', status: 'done' }),
      },
      makeMessages(1)[0],
    ]
    const wrapper = mount(MessageTimeline, { props: { messages } })
    expect(wrapper.findAll('[data-testid="message-item"]')).toHaveLength(3)
    expect(wrapper.findAll('[data-testid="message-bubble"]')).toHaveLength(2)
    expect(wrapper.findAll('[data-testid="message-step"]')).toHaveLength(1)
  })

  it('问题1：thought 默认展开，点击标题折叠/再点展开', async () => {
    stubViewportGeometry()
    const messages = [
      {
        ...makeMessages(1)[0],
        step: makeStep({ kind: 'thought', content: '可折叠思考内容', status: 'done' }),
      },
    ]
    const wrapper = mount(MessageTimeline, { props: { messages } })
    const hidden = (el: Element): boolean => (el.getAttribute('style') ?? '').includes('display: none')
    const body = () => wrapper.find('[data-testid="message-step-body"]')
    // 默认展开：正文可见（v-show 未置 display:none）。
    expect(hidden(body().element)).toBe(false)
    // 点击标题 → 折叠。
    await wrapper.get('[data-testid="message-step-toggle"]').trigger('click')
    expect(hidden(body().element)).toBe(true)
    // 再点 → 展开。
    await wrapper.get('[data-testid="message-step-toggle"]').trigger('click')
    expect(hidden(body().element)).toBe(false)
  })

  it('问题1：tool_call 参数默认折叠，点击标题展开看详情', async () => {
    stubViewportGeometry()
    const messages = [
      {
        ...makeMessages(1)[0],
        step: makeStep({ kind: 'tool_call', name: 'exec', arguments: '{"cmd":"ls"}', status: 'done' }),
      },
    ]
    const wrapper = mount(MessageTimeline, { props: { messages } })
    const hidden = (el: Element): boolean => (el.getAttribute('style') ?? '').includes('display: none')
    const body = () => wrapper.find('[data-testid="message-step-body"]')
    // 默认折叠：正文容器隐藏（v-show display:none）。
    expect(hidden(body().element)).toBe(true)
    await wrapper.get('[data-testid="message-step-toggle"]').trigger('click')
    expect(hidden(body().element)).toBe(false)
  })

  it('问题1：allStepsExpanded=false 全局收起，true 恢复展开', () => {
    stubViewportGeometry()
    const messages = [
      {
        ...makeMessages(1)[0],
        step: makeStep({ kind: 'thought', content: '思考内容', status: 'done' }),
      },
    ]
    const hidden = (el: Element): boolean => (el.getAttribute('style') ?? '').includes('display: none')
    const collapsed = mount(MessageTimeline, { props: { messages, allStepsExpanded: false } })
    expect(hidden(collapsed.find('[data-testid="message-step-body"]').element)).toBe(true)
    const expanded = mount(MessageTimeline, { props: { messages, allStepsExpanded: true } })
    expect(hidden(expanded.find('[data-testid="message-step-body"]').element)).toBe(false)
  })
})
