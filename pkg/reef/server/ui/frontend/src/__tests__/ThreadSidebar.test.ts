/**
 * ThreadSidebar.test.ts — ThreadSidebar select emit + tab/折叠 单测。
 *
 * 覆盖：点击任务项触发 select emit、空列表渲染 EmptyState、loading 状态显示、
 * 「对话 | 任务」tab 切换、面板折叠（localStorage）、chatroom: 伪条目过滤。
 *
 * P2-5 修复：所有 mount 统一注入 vue-router（消除 Vue warn
 * `injection "Symbol(router)" not found`）；mock @/api/sessions 使
 * onMounted 的 fetchSessions 调用保持确定性（不发真实请求）。
 */
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createRouter, createWebHashHistory } from 'vue-router'
import type { TaskDetail } from '@/types/task'
import type { SessionListResponse } from '@/types/session'
import ThreadSidebar from '@/components/thread/ThreadSidebar.vue'

const { fetchSessionsMock, createSessionMock } = vi.hoisted(() => ({
  fetchSessionsMock: vi.fn(),
  createSessionMock: vi.fn(),
}))

vi.mock('@/api/sessions', () => ({
  fetchSessions: fetchSessionsMock,
  createSession: createSessionMock,
  formatTokenCount: (tokens: number) => (tokens >= 1000 ? `${(tokens / 1000).toFixed(1)}k` : String(tokens)),
}))

function makeRouter() {
  return createRouter({
    history: createWebHashHistory(),
    routes: [
      { path: '/', component: { template: '<div />' } },
      { path: '/threads/:taskId', component: { template: '<div />' } },
    ],
  })
}

/** 空会话列表响应（默认：无会话，不分页）。 */
function emptyPage(): SessionListResponse {
  return { sessions: [], total: 0, limit: 100, offset: 0 }
}

/** 统一挂载：注入 router + mock fetchSessions 返回空列表。 */
async function makeMount(
  props: { tasks?: TaskDetail[]; activeTaskId?: string; loading?: boolean } = {},
): Promise<VueWrapper> {
  fetchSessionsMock.mockResolvedValue(emptyPage())
  createSessionMock.mockReset()
  const router = makeRouter()
  await router.push('/')
  await router.isReady()
  const wrapper = mount(ThreadSidebar, {
    props: { tasks: [], ...props },
    global: { plugins: [router] },
  })
  await flushPromises()
  return wrapper
}

const sampleTask: TaskDetail = {
  id: 't-001',
  status: 'Running',
  instruction: '实现 LHT 引擎的审批门禁交互',
  required_role: 'agent',
  created_at: 0,
  escalation_count: 0,
}

describe('ThreadSidebar', () => {
  beforeEach(() => {
    // 清理 localStorage，避免折叠状态跨测试泄漏。
    if (typeof localStorage !== 'undefined') {
      localStorage.removeItem('reef-ui-thread-sidebar-collapsed')
    }
  })

  it('默认渲染「对话」tab（会话列表），不渲染任务列表', async () => {
    const wrapper = await makeMount({ tasks: [sampleTask] })
    // 对话 tab 默认激活。
    expect(wrapper.find('[data-testid="thread-tab-conversations"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('暂无会话')
    // 任务列表默认不显示（任务在「任务」tab 下）。
    expect(wrapper.find('[data-testid="sidebar-item-t-001"]').exists()).toBe(false)
  })

  it('切换到「任务」tab 后渲染任务列表，点击触发 select emit 并携带 taskId', async () => {
    const wrapper = await makeMount({ tasks: [sampleTask] })
    await wrapper.find('[data-testid="thread-tab-tasks"]').trigger('click')
    await flushPromises()
    const item = wrapper.find('[data-testid="sidebar-item-t-001"]')
    expect(item.exists()).toBe(true)

    await item.trigger('click')
    expect(wrapper.emitted('select')).toHaveLength(1)
    expect(wrapper.emitted('select')?.[0]).toEqual(['t-001'])
  })

  it('任务 tab 空列表渲染 EmptyState 文案', async () => {
    const wrapper = await makeMount({ tasks: [], loading: false })
    await wrapper.find('[data-testid="thread-tab-tasks"]').trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('暂无任务')
    expect(wrapper.find('li').exists()).toBe(false)
  })

  it('loading=true 时不渲染空状态而是展示加载指示', async () => {
    const wrapper = await makeMount({ tasks: [], loading: true })
    await wrapper.find('[data-testid="thread-tab-tasks"]').trigger('click')
    await flushPromises()
    expect(wrapper.text()).not.toContain('暂无任务')
  })

  it('activeTaskId 匹配时添加高亮类', async () => {
    const wrapper = await makeMount({ tasks: [sampleTask], activeTaskId: 't-001' })
    await wrapper.find('[data-testid="thread-tab-tasks"]').trigger('click')
    await flushPromises()
    const item = wrapper.find('[data-testid="sidebar-item-t-001"]')
    expect(item.classes()).toContain('bg-accent/15')
  })

  it('长 instruction 被截断（>48 字符）', async () => {
    const long: TaskDetail = {
      ...sampleTask,
      id: 't-long',
      instruction:
        '这是一个非常长的任务描述，用于验证 ThreadSidebar 的截断逻辑是否正常工作在边界情况以及更长的场景中不会溢出布局',
    }
    const wrapper = await makeMount({ tasks: [long] })
    await wrapper.find('[data-testid="thread-tab-tasks"]').trigger('click')
    await flushPromises()
    const text = wrapper.find('[data-testid="sidebar-item-t-long"]').text()
    expect(text).toContain('…')
    expect(text).not.toContain('不会溢出布局')
  })

  it('折叠按钮切换折叠态并持久化 localStorage（独立 key）', async () => {
    const wrapper = await makeMount({ tasks: [] })
    // 初始展开。
    expect(wrapper.find('[data-testid="thread-sidebar"]').classes()).toContain('w-64')

    await wrapper.find('[data-testid="thread-sidebar-toggle"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="thread-sidebar"]').classes()).toContain('w-12')
    expect(localStorage.getItem('reef-ui-thread-sidebar-collapsed')).toBe('1')

    // 再点一次展开。
    await wrapper.find('[data-testid="thread-sidebar-toggle"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="thread-sidebar"]').classes()).toContain('w-64')
    expect(localStorage.getItem('reef-ui-thread-sidebar-collapsed')).toBe('0')
  })

  it('折叠态读 localStorage：已折叠时挂载即为 w-12', async () => {
    localStorage.setItem('reef-ui-thread-sidebar-collapsed', '1')
    const wrapper = await makeMount({ tasks: [] })
    expect(wrapper.find('[data-testid="thread-sidebar"]').classes()).toContain('w-12')
    // 折叠态仍有 tab 图标与新建按钮图标。
    expect(wrapper.find('[data-testid="thread-tab-conversations"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="session-create-icon"]').exists()).toBe(true)
  })

  it('C-3 过滤：loadSessions 过滤 chatroom: 伪条目', async () => {
    fetchSessionsMock.mockResolvedValue({
      sessions: [
        { id: 'ui_a', key: 'sk_v1_a', title: '会话A', message_count: 3, token_count: 1200 },
        { id: 'chatroom-fake', key: 'chatroom:ui_a', title: '伪条目', message_count: 1, token_count: 10 },
      ],
      total: 2,
      limit: 100,
      offset: 0,
    })
    const router = makeRouter()
    await router.push('/')
    await router.isReady()
    const wrapper = mount(ThreadSidebar, {
      props: { tasks: [] },
      global: { plugins: [router] },
    })
    await flushPromises()
    // 伪条目被过滤：只显示真实会话。
    expect(wrapper.text()).toContain('会话A')
    expect(wrapper.find('[data-testid="sidebar-session-chatroom-fake"]').exists()).toBe(false)
  })

  it('会话统计区块随 fetchSessions 渲染', async () => {
    fetchSessionsMock.mockResolvedValue({
      sessions: [
        { id: 'ui_a', key: 'sk_v1_a', title: '会话A', message_count: 3, token_count: 1200 },
      ],
      total: 1,
      limit: 100,
      offset: 0,
    })
    const router = makeRouter()
    await router.push('/')
    await router.isReady()
    const wrapper = mount(ThreadSidebar, {
      props: { tasks: [] },
      global: { plugins: [router] },
    })
    await flushPromises()
    expect(wrapper.find('[data-testid="session-stats"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('会话A')
    expect(wrapper.text()).toContain('1.2k')
  })

  it('会话数超过一页时显示加载更多按钮，点击后加载下一页', async () => {
    const page1: SessionListResponse = {
      sessions: [
        { id: 'ui_1', key: 'sk_v1_1', title: 'S1', message_count: 1, token_count: 100 },
      ],
      total: 2,
      limit: 100,
      offset: 0,
    }
    const page2: SessionListResponse = {
      sessions: [
        { id: 'ui_2', key: 'sk_v1_2', title: 'S2', message_count: 2, token_count: 200 },
      ],
      total: 2,
      limit: 100,
      offset: 1,
    }
    fetchSessionsMock.mockResolvedValueOnce(page1).mockResolvedValueOnce(page2)
    const router = makeRouter()
    await router.push('/')
    await router.isReady()
    const wrapper = mount(ThreadSidebar, {
      props: { tasks: [] },
      global: { plugins: [router] },
    })
    await flushPromises()
    expect(wrapper.find('[data-testid="session-load-more"]').exists()).toBe(true)

    await wrapper.find('[data-testid="session-load-more"]').trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('S2')
    // 加载后 total=2 已加载 2，按钮消失。
    expect(wrapper.find('[data-testid="session-load-more"]').exists()).toBe(false)
  })

  it('点击「＋ 新建」调用 createSession 并跳转到新会话', async () => {
    const wrapper = await makeMount({ tasks: [] })
    createSessionMock.mockResolvedValue({
      session_id: 'ui_1a2b3c',
      session_key: 'sk_v1_new',
      title: '',
    })

    const createBtn = wrapper.find('[data-testid="session-create"]')
    expect(createBtn.exists()).toBe(true)
    await createBtn.trigger('click')
    await flushPromises()

    expect(createSessionMock).toHaveBeenCalledTimes(1)
    // 触发 select emit（携带新 session_id）。
    expect(wrapper.emitted('select')?.[0]).toEqual(['ui_1a2b3c'])
    // 新会话已插入会话统计列表（标题显示「新会话」，key 截断前 8 字符）。
    expect(wrapper.text()).toContain('新会话')
    expect(wrapper.text()).toContain('sk_v1_ne')
  })

  it('createSession 失败时保持现状不跳转', async () => {
    createSessionMock.mockRejectedValue(new Error('api down'))
    const wrapper = await makeMount({ tasks: [] })
    await wrapper.find('[data-testid="session-create"]').trigger('click')
    await flushPromises()

    expect(createSessionMock).toHaveBeenCalledTimes(1)
    expect(wrapper.emitted('select')).toBeUndefined()
  })
})
