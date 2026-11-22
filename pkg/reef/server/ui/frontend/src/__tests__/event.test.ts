/**
 * event.test.ts — SSE 事件类型 + AgentStep 归一化测试（阶段 B，B3）。
 *
 * 覆盖：SSE_EVENT_NAMES 既有 11 事件保持 + 阶段 B 新增 3 事件；
 * normalizeAgentStep 从桥接层载荷构造 AgentStep（缺省兜底 / kind/status 归一）。
 */
import { describe, it, expect } from 'vitest'
import { SSE_EVENT_NAMES, normalizeAgentStep } from '@/types/event'

describe('SSE_EVENT_NAMES', () => {
  it('保持既有 11 个事件不变', () => {
    for (const name of [
      'stats_update',
      'task_update',
      'client_update',
      'board_update',
      'chatroom_message',
      'chat_message',
      'evolution_update',
      'activity_event',
      'lht_state',
      'lht_log',
      'lht_milestone',
    ]) {
      expect(SSE_EVENT_NAMES).toContain(name)
    }
  })

  it('阶段 B 新增 3 个事件（agent_thought / agent_tool_call / agent_tool_result）', () => {
    expect(SSE_EVENT_NAMES).toContain('agent_thought')
    expect(SSE_EVENT_NAMES).toContain('agent_tool_call')
    expect(SSE_EVENT_NAMES).toContain('agent_tool_result')
    expect(SSE_EVENT_NAMES).toHaveLength(14)
  })
})

describe('normalizeAgentStep', () => {
  it('缺 stepId 返回 null', () => {
    expect(normalizeAgentStep({})).toBeNull()
  })

  it('从桥接层载荷构造 AgentStep（含 kind/status 默认）', () => {
    const step = normalizeAgentStep(
      {
        stepId: 'step_2_1',
        taskId: 't1',
        sessionId: 'ui_x',
        kind: 'tool_call',
        name: 'exec',
        arguments: '{}',
        content: '',
        status: 'running',
        sequence: 1,
      },
      'fallbackTask',
      'fallbackSession',
    )
    expect(step).not.toBeNull()
    expect(step?.id).toBe('step_2_1')
    expect(step?.taskId).toBe('t1')
    expect(step?.kind).toBe('tool_call')
    expect(step?.status).toBe('running')
    expect(step?.name).toBe('exec')
  })

  it('fallback 用于 taskId/sessionId 缺失时', () => {
    const step = normalizeAgentStep({ stepId: 'step_1_1' }, 'fbTask', 'fbSession')
    expect(step?.taskId).toBe('fbTask')
    expect(step?.sessionId).toBe('fbSession')
    // kind/status 缺省兜底。
    expect(step?.kind).toBe('assistant')
    expect(step?.status).toBe('done')
  })

  it('kind 归一：未知 kind → assistant；status 归一：未知 → done', () => {
    const step = normalizeAgentStep({
      stepId: 'step_1_1',
      kind: 'unknown_kind',
      status: 'unknown_status',
    })
    expect(step?.kind).toBe('assistant')
    expect(step?.status).toBe('done')
  })
})
