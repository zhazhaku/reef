/**
 * lhtStore.test.ts — lhtStore 扩展测试（R2-C）。
 *
 * 覆盖：
 *   - select() 设置/清空 selectedGoalId（R2-A 新增）
 *   - list() 成功路径（mock api）与失败路径返回 []（不抛错）
 *   - get() 失败返回 null（不抛错）
 */
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { setActivePinia, createPinia } from 'pinia'

const api = vi.hoisted(() => ({
  listLHTGoals: vi.fn(),
  getLHTGoal: vi.fn(),
  replyLHT: vi.fn(),
  approveLHT: vi.fn(),
  rejectLHT: vi.fn(),
  dispatchLHT: vi.fn(),
}))

vi.mock('@/api/lht', () => api)

import { useLHTStore } from '@/stores/lhtStore'
import type { LHTGoal } from '@/types/lht'

const goalA: LHTGoal = {
  goal_id: 'g-1',
  description: '目标 A',
  state: 'WAIT_APPROVAL',
  created_at: '2026-08-11T00:00:00Z',
  updated_at: '2026-08-11T00:00:00Z',
  budget_ref: 'b-1',
  plan_ref: 'p-1',
}

beforeEach(() => {
  setActivePinia(createPinia())
  api.listLHTGoals.mockReset()
  api.getLHTGoal.mockReset()
  api.listLHTGoals.mockResolvedValue([goalA])
  api.getLHTGoal.mockResolvedValue({ ...goalA, plan: null, budget: null })
})

describe('lhtStore select（R2-A）', () => {
  it('select() 设置 selectedGoalId', () => {
    const store = useLHTStore()
    expect(store.selectedGoalId).toBeNull()
    store.select('g-1')
    expect(store.selectedGoalId).toBe('g-1')
  })

  it('select(null) 清空选中并清空 current', () => {
    const store = useLHTStore()
    store.select('g-1')
    store.current = { ...goalA, plan: null, budget: null }
    store.select(null)
    expect(store.selectedGoalId).toBeNull()
    expect(store.current).toBeNull()
  })
})

describe('lhtStore list', () => {
  it('list() 成功拉取列表并更新 goals', async () => {
    const store = useLHTStore()
    const goals = await store.list()
    expect(api.listLHTGoals).toHaveBeenCalledTimes(1)
    expect(goals).toHaveLength(1)
    expect(store.goals).toEqual([goalA])
    expect(store.error).toBeNull()
  })

  it('list() 失败返回 [] 并记录 error（不抛错）', async () => {
    api.listLHTGoals.mockRejectedValue(new Error('network down'))
    const store = useLHTStore()
    const goals = await store.list()
    expect(goals).toEqual([])
    expect(store.goals).toEqual([])
    expect(store.error).toContain('network down')
  })
})

describe('lhtStore get', () => {
  it('get() 成功拉取详情', async () => {
    const store = useLHTStore()
    const detail = await store.get('g-1')
    expect(api.getLHTGoal).toHaveBeenCalledWith('g-1')
    expect(detail?.goal_id).toBe('g-1')
    expect(store.current?.goal_id).toBe('g-1')
  })

  it('get() 失败返回 null 且不抛错', async () => {
    api.getLHTGoal.mockRejectedValue(new Error('404'))
    const store = useLHTStore()
    const detail = await store.get('g-404')
    expect(detail).toBeNull()
    expect(store.current).toBeNull()
    expect(store.error).toContain('404')
  })
})
