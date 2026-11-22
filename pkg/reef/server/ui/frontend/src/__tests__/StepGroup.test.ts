/**
 * StepGroup.test.ts — step group 串联组件测试（阶段 B，B4）。
 *
 * 覆盖：thought→tool_call→tool_result 组内按 sequence 排序渲染、组头状态汇总
 * （running/error/done）、整组折叠/展开、子任务（parentId）嵌套缩进。
 */
import { describe, it, expect } from 'vitest'
import { mount } from '@vue/test-utils'
import StepGroup from '@/components/thread/StepGroup.vue'
import type { AgentStep } from '@/types/event'

function makeSteps(): AgentStep[] {
  return [
    {
      id: 'step_1_1',
      taskId: 't1',
      sessionId: 'ui_abc',
      kind: 'thought',
      status: 'done',
      content: '分析中',
      sequence: 1,
      ts: 1000,
    },
    {
      id: 'step_1_2',
      taskId: 't1',
      sessionId: 'ui_abc',
      kind: 'tool_call',
      status: 'running',
      name: 'exec',
      content: '',
      arguments: '{"cmd":"ls"}',
      sequence: 2,
      ts: 1100,
    },
    {
      id: 'step_1_3',
      taskId: 't1',
      sessionId: 'ui_abc',
      kind: 'tool_result',
      status: 'done',
      content: '目录列表',
      sequence: 3,
      ts: 1200,
    },
  ]
}

describe('StepGroup 渲染', () => {
  it('组内按 sequence 渲染全部步骤（含子步骤），组头显示工具名', () => {
    const wrapper = mount(StepGroup, { props: { steps: makeSteps() } })
    const steps = wrapper.findAll('[data-testid="agent-step"]')
    expect(steps).toHaveLength(3)
    expect(wrapper.text()).toContain('exec')
    expect(wrapper.text()).toContain('执行步骤')
  })

  it('组头状态汇总：任一 running → 执行中', () => {
    const wrapper = mount(StepGroup, { props: { steps: makeSteps() } })
    expect(wrapper.text()).toContain('执行中')
  })

  it('组头状态汇总：全部 done → 完成', () => {
    const done = makeSteps().map((s) => ({ ...s, status: 'done' as const }))
    const wrapper = mount(StepGroup, { props: { steps: done } })
    expect(wrapper.text()).toContain('完成')
  })

  it('组头状态汇总：任一 error → 失败', () => {
    const err = makeSteps().map((s, i) =>
      i === 2 ? { ...s, status: 'error' as const } : s,
    )
    const wrapper = mount(StepGroup, { props: { steps: err } })
    expect(wrapper.text()).toContain('失败')
  })
})

describe('StepGroup 折叠/子任务嵌套', () => {
  it('整组折叠后隐藏组内步骤', async () => {
    const wrapper = mount(StepGroup, { props: { steps: makeSteps() } })
    expect(wrapper.findAll('[data-testid="agent-step"]')).toHaveLength(3)
    await wrapper.find('button').trigger('click')
    expect(wrapper.findAll('[data-testid="agent-step"]')).toHaveLength(0)
  })

  it('parentId 非空子任务仍渲染（嵌套缩进容器存在）', () => {
    const withChild: AgentStep[] = [
      ...makeSteps(),
      {
        id: 'step_1_4',
        taskId: 't1',
        sessionId: 'ui_abc',
        kind: 'tool_result',
        status: 'done',
        content: '子任务结果',
        parentId: 'step_1_2',
        sequence: 4,
        ts: 1300,
      },
    ]
    const wrapper = mount(StepGroup, { props: { steps: withChild } })
    expect(wrapper.findAll('[data-testid="agent-step"]')).toHaveLength(4)
    expect(wrapper.text()).toContain('子任务')
  })

  it('乱序输入按 sequence 升序渲染', () => {
    const shuffled = [makeSteps()[2], makeSteps()[0], makeSteps()[1]]
    const wrapper = mount(StepGroup, { props: { steps: shuffled } })
    const texts = wrapper
      .findAll('[data-testid="agent-step"]')
      .map((w) => w.text())
    const idxThought = texts.findIndex((t) => t.includes('思考'))
    const idxTool = texts.findIndex((t) => t.includes('工具调用'))
    const idxResult = texts.findIndex((t) => t.includes('工具结果'))
    expect(idxThought).toBe(0)
    expect(idxTool).toBe(1)
    expect(idxResult).toBe(2)
  })
})
