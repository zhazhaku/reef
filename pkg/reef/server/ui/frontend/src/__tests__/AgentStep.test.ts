/**
 * AgentStep.test.ts — AgentStep 单步组件测试（阶段 B，B3）。
 *
 * 覆盖：kind 渲染（thought/tool_call/tool_result）、状态徽章（running/done/error）、
 * 折叠/展开交互、tool_call 参数 JSON 展示。
 */
import { describe, it, expect } from 'vitest'
import { mount } from '@vue/test-utils'
import AgentStep from '@/components/thread/AgentStep.vue'
import type { AgentStep as AgentStepType } from '@/types/event'

function makeStep(overrides: Partial<AgentStepType> = {}): AgentStepType {
  return {
    id: 'step_1_1',
    taskId: 't1',
    sessionId: 'ui_abc',
    kind: 'thought',
    status: 'done',
    content: '先分析问题',
    sequence: 1,
    ts: 1000,
    ...overrides,
  }
}

describe('AgentStep 渲染', () => {
  it('thought 步骤显示 💭 图标、思考标签与内容', () => {
    const wrapper = mount(AgentStep, {
      props: { step: makeStep() },
    })
    expect(wrapper.text()).toContain('💭')
    expect(wrapper.text()).toContain('思考')
    expect(wrapper.text()).toContain('先分析问题')
    expect(wrapper.text()).toContain('完成')
  })

  it('tool_call 步骤显示工具名、🔧 图标（参数默认折叠）', () => {
    const wrapper = mount(AgentStep, {
      props: {
        step: makeStep({
          kind: 'tool_call',
          name: 'exec',
          arguments: '{"cmd":"ls"}',
          content: '',
        }),
      },
    })
    expect(wrapper.text()).toContain('🔧')
    expect(wrapper.text()).toContain('exec')
    expect(wrapper.text()).toContain('工具调用')
    // tool_call 参数 JSON 默认折叠：pre 不可见，展开后可见。
    expect(wrapper.find('pre').exists()).toBe(false)
  })

  it('running 状态显示执行中徽章', () => {
    const wrapper = mount(AgentStep, {
      props: { step: makeStep({ kind: 'tool_call', status: 'running', content: '' }) },
    })
    expect(wrapper.text()).toContain('执行中')
  })

  it('error 状态显示失败徽章', () => {
    const wrapper = mount(AgentStep, {
      props: { step: makeStep({ status: 'error' }) },
    })
    expect(wrapper.text()).toContain('失败')
  })
})

describe('AgentStep 折叠/展开交互', () => {
  it('thought 正文默认展开，点击标题后折叠隐藏', async () => {
    const wrapper = mount(AgentStep, {
      props: { step: makeStep() },
    })
    expect(wrapper.find('pre').exists()).toBe(true)
    await wrapper.find('button').trigger('click')
    expect(wrapper.find('pre').exists()).toBe(false)
  })

  it('tool_call 参数默认折叠，点击标题展开后展示 JSON', async () => {
    const wrapper = mount(AgentStep, {
      props: {
        step: makeStep({
          kind: 'tool_call',
          name: 'exec',
          arguments: '{"cmd":"ls"}',
          content: '',
        }),
      },
    })
    // 默认折叠：参数不可见，标题显示摘要。
    expect(wrapper.find('pre').exists()).toBe(false)
    await wrapper.find('button').trigger('click')
    expect(wrapper.find('pre').exists()).toBe(true)
    expect(wrapper.find('pre').text()).toContain('"cmd"')
  })

  it('折叠时显示摘要行', async () => {
    const wrapper = mount(AgentStep, {
      props: { step: makeStep() },
    })
    await wrapper.find('button').trigger('click')
    expect(wrapper.text()).toContain('先分析问题')
  })
})
