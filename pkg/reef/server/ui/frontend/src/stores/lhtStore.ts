/**
 * stores/lhtStore.ts — LHT 目标列表/详情/回复/审批动作。
 *
 * R2 的 ApprovalPanel / LHT 面板对接使用。
 */

import { defineStore } from 'pinia'
import type {
  LHTGoal,
  LHTGoalDetail,
  LHTGate,
  LHTReplyAction,
  LHTOperationResult,
  LHTState as LHTGoalState,
} from '@/types/lht'
import { listLHTGoals, getLHTGoal, replyLHT, approveLHT, rejectLHT, dispatchLHT } from '@/api/lht'

export interface LHTState {
  goals: LHTGoal[]
  current: LHTGoalDetail | null
  /** R2-A：列表当前选中目标 ID（供 /lht 总览页联动）。 */
  selectedGoalId: string | null
  loading: boolean
  /** 最近一次操作/加载错误。 */
  error: string | null
  lastUpdated: number
}

export const useLHTStore = defineStore('lht', {
  state: (): LHTState => ({
    goals: [],
    current: null,
    selectedGoalId: null,
    loading: false,
    error: null,
    lastUpdated: 0,
  }),

  getters: {
    /** 按目标 ID 快速查找。 */
    goalById: (state) => {
      return (goalId: string): LHTGoal | undefined =>
        state.goals.find((g) => g.goal_id === goalId)
    },
    awaitingApproval: (state): LHTGoal[] =>
      state.goals.filter((g) => g.state === 'WAIT_APPROVAL'),
  },

  actions: {
    /** 拉取 LHT 目标列表（对响应做轻量归一化，后端不可用时返回 []）。 */
    async list(): Promise<LHTGoal[]> {
      this.loading = true
      this.error = null
      try {
        const raw = await listLHTGoals()
        this.goals = normalizeLHTGoals(raw)
        this.lastUpdated = Date.now()
        return this.goals
      } catch (err) {
        this.error = err instanceof Error ? err.message : String(err)
        return []
      } finally {
        this.loading = false
      }
    },

    /** 拉取单个目标详情（含 plan/budget）。 */
    async get(goalId: string): Promise<LHTGoalDetail | null> {
      this.loading = true
      this.error = null
      try {
        this.current = await getLHTGoal(goalId)
        return this.current
      } catch (err) {
        this.error = err instanceof Error ? err.message : String(err)
        return null
      } finally {
        this.loading = false
      }
    },

    /** 选中/取消选中列表目标（R2-A；供 /lht 总览页联动）。 */
    select(goalId: string | null): void {
      this.selectedGoalId = goalId
      if (goalId === null) this.current = null
    },

    /** 拉取列表并选中第一个可操作目标（若无显式选中）。 */
    async ensureFirstSelected(): Promise<LHTGoal | null> {
      const goals = this.goals.length > 0 ? this.goals : await this.list()
      if (goals.length === 0) return null
      if (!this.selectedGoalId || !goals.some((g) => g.goal_id === this.selectedGoalId)) {
        this.selectedGoalId = goals[0].goal_id
        void this.get(goals[0].goal_id)
      }
      return goals[0]
    },

    /** 回复交互门（POST reply）。 */
    async reply(
      goalId: string,
      gate: LHTGate,
      action: LHTReplyAction,
      content: string,
    ): Promise<LHTOperationResult> {
      try {
        const result = await replyLHT(goalId, { gate, action, content })
        await this.refreshGoal(goalId)
        return result
      } catch (err) {
        this.error = err instanceof Error ? err.message : String(err)
        throw err
      }
    },

    /** 审批计划（approve gate）。 */
    async approve(goalId: string, content = ''): Promise<LHTOperationResult> {
      try {
        const result = await approveLHT(goalId, content)
        await this.refreshGoal(goalId)
        return result
      } catch (err) {
        this.error = err instanceof Error ? err.message : String(err)
        throw err
      }
    },

    /** 打回计划（reject gate）。 */
    async reject(goalId: string, content = ''): Promise<LHTOperationResult> {
      try {
        const result = await rejectLHT(goalId, content)
        await this.refreshGoal(goalId)
        return result
      } catch (err) {
        this.error = err instanceof Error ? err.message : String(err)
        throw err
      }
    },

    /** 状态控制动作（pause/resume/stop/escalate/insert）。 */
    async control(
      goalId: string,
      action: 'pause' | 'resume' | 'stop' | 'escalate' | 'insert',
      content = '',
    ): Promise<LHTOperationResult> {
      try {
        const result = await dispatchLHT(
          goalId,
          action,
          action === 'insert' ? { content } : undefined,
        )
        await this.refreshGoal(goalId)
        return result
      } catch (err) {
        this.error = err instanceof Error ? err.message : String(err)
        throw err
      }
    },

    /** 操作后刷新单目标（保持列表/详情一致）。 */
    async refreshGoal(goalId: string): Promise<void> {
      const detail = await getLHTGoal(goalId).catch(() => null)
      if (!detail) return
      const idx = this.goals.findIndex((g) => g.goal_id === goalId)
      if (idx >= 0) {
        this.goals[idx] = detail
      } else {
        this.goals.unshift(detail)
      }
      if (this.current?.goal_id === goalId) this.current = detail
    },
  },
})

/**
 * 列表字段归一化（R2-A）：
 * 后端字段与 types/lht.ts 已对齐（goal_id/description/state），此处仅做防御性对齐——
 * 容忍 `id`/`title` 等变体字段，丢弃明显无效项，避免列表渲染时字段错位。
 */
function normalizeLHTGoals(raw: unknown): LHTGoal[] {
  if (!Array.isArray(raw)) return []
  const out: LHTGoal[] = []
  for (const item of raw) {
    if (!item || typeof item !== 'object') continue
    const rec = item as Record<string, unknown>
    const goalId = rec.goal_id ?? rec.id
    if (typeof goalId !== 'string' || goalId === '') continue
    const desc = rec.description ?? rec.title ?? goalId
    const state = typeof rec.state === 'string' ? (rec.state as unknown as LHTGoalState) : 'PLANNING'
    out.push({
      goal_id: goalId,
      description: String(desc),
      state,
      created_at: String(rec.created_at ?? ''),
      updated_at: String(rec.updated_at ?? ''),
      budget_ref: String(rec.budget_ref ?? ''),
      plan_ref: String(rec.plan_ref ?? ''),
    })
  }
  return out
}
