package agent

// Budget 的实现在 pkg/reef/budget.go。
//
// 为什么只剩别名：装配点在 pkg/reef/client，而 client 不能 import agent
// （agent 已经 import client，成环）。把类型下沉到 pkg/reef 后，agent 侧用
// 别名薄壳保持所有既有调用点（pipeline_llm.go 的 budgetFromAny / Charge /
// Exhausted、budget_test.go 的 &Budget{...}）零改动。
//
// 本文件不含任何实现：Charge / Used / Exhausted / warnThresholdHit 全在
// pkg/reef/budget.go，且逻辑一字未改（T1-T10 与反向验证锁死过）。

import (
	"context"

	"github.com/zhazhaku/reef/pkg/reef"
)

// Budget 是 reef.Budget 的别名（同一类型，可跨包互认）。
type Budget = reef.Budget

// ErrBudgetExceeded 是 reef.ErrBudgetExceeded 的别名。
var ErrBudgetExceeded = reef.ErrBudgetExceeded

// WithBudget 见 reef.WithBudget。
func WithBudget(ctx context.Context, b *Budget) context.Context { return reef.WithBudget(ctx, b) }

// BudgetFrom 见 reef.BudgetFrom。
func BudgetFrom(ctx context.Context) *Budget { return reef.BudgetFrom(ctx) }

// budgetFromAny 依次尝试多个 context 上的预算（agent 专用）。
//
// CallLLM 同时收到请求 ctx 与 turnCtx，调用方可能把预算挂在任意一个上；
// 挨个看比「猜哪一个」可靠。
func budgetFromAny(ctxs ...context.Context) *Budget {
	for _, c := range ctxs {
		if b := BudgetFrom(c); b != nil {
			return b
		}
	}
	return nil
}
