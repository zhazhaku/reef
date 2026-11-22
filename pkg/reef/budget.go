package reef

// 任务级 token 预算计数器（预算熔断 P2）。
//
// 为什么放在 pkg/reef 而不是 pkg/agent：硬闸必须落在 CallLLM（全系统唯一的
// LLM 发起入口），而装配点在 pkg/reef/client —— client 不能 import agent
// （agent 已 import client，会成环）。把 Budget 下沉到双方都能依赖的
// pkg/reef，agent 侧留一层别名薄壳，所有既有调用点零改动。
//
// 本文件只依赖 stdlib：context / errors / math / sync/atomic。

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
)

// ErrBudgetExceeded 表示本次执行已超 token 预算，必须终止（不是可重试错误）。
//
// agent 主循环收到它时不该重试：重试只会再花钱，而预算是硬上限。
var ErrBudgetExceeded = errors.New("budget exceeded")

// budgetKey 是 context 里存 *Budget 的私有 key（外部无法伪造/覆盖）。
type budgetKey struct{}

// Budget 是一次执行链上的预算计数器。nil 表示不限额。
//
// 用 atomic：sub-turn 可能并发调用 CallLLM，计数必须无锁正确。
// 注意这里刻意不放进 Task —— Task 会被序列化进账本/消息，而「已用多少」
// 是运行期状态，不该跟着任务定义走。
type Budget struct {
	// Limit 是 token 硬上限。0 = 不限额（探索期）。
	Limit int64
	// used 是已消耗 token 的累计值。
	used atomic.Int64
	// warned 保证 95% 预警只报一次（每 Run 一次）。
	warned atomic.Bool
}

// WithBudget 把预算挂到 context 上。b 为 nil 时原样返回。
func WithBudget(ctx context.Context, b *Budget) context.Context {
	if b == nil {
		return ctx
	}
	return context.WithValue(ctx, budgetKey{}, b)
}

// BudgetFrom 取 context 上的预算；没有则返回 nil（= 不限额）。
func BudgetFrom(ctx context.Context) *Budget {
	if ctx == nil {
		return nil
	}
	if b, ok := ctx.Value(budgetKey{}).(*Budget); ok {
		return b
	}
	return nil
}

// Used 返回已消耗的 token 累计值（不限额时返回 0）。
func (b *Budget) Used() int64 {
	if b == nil || b.Limit <= 0 {
		return 0
	}
	return b.used.Load()
}

// Exhausted 判断是否已经到/超上限。Limit<=0 时永远 false。
func (b *Budget) Exhausted() bool {
	if b == nil || b.Limit <= 0 {
		return false
	}
	return b.used.Load() >= b.Limit
}

// Charge 记一次调用的 token 消耗，并回答「还能不能继续」。
//
// 顺序是硬要求：**先记账，再判断**。
//
//	prev := b.used.Add(tokens)   // 先记账
//	if prev > b.Limit { ... }     // 再判断
//
// 反过来的话，超限那一次调用的 usage 会永远漏账 —— 那次钱是真花掉的，
// 必须计入。T5（TestBudgetChargesFailingCall）就是锁这条的。
//
// 边界用 `>` 而不是 `>=`：恰好等于上限时还允许（那是最后一次合法的完整调用），
// 只有真正「超了」才熔断。T2 锁这条。
//
// 返回值：
//
//	allowed  是否允许继续
//	usedAfter 记账后的累计值（不限额时为 0）
//	warn     是否刚刚跨过 95%（每个 Budget 只返回一次 true）
func (b *Budget) Charge(tokens int64) (bool, int64, bool) {
	if b == nil || b.Limit <= 0 {
		return true, 0, false // 不限额：不做任何除法/比较
	}

	prev := b.used.Add(tokens) // ← 先记账（即使下面要熔断）
	if prev > b.Limit {
		return false, prev, false
	}
	if !b.warned.Load() && b.warnThresholdHit(prev) {
		b.warned.Store(true)
		return true, prev, true
	}
	return true, prev, false
}

// warnThresholdHit 判断 used 是否达到 limit 的 95%。
//
// 用乘法而不是除法：除法要额外防 Limit=0（虽然调用方已挡），乘法更直观。
// 但极端 Limit（> MaxInt64/100）乘法会溢出，此时退化成「预留 5%」的减法比较。
func (b *Budget) warnThresholdHit(used int64) bool {
	if b.Limit <= 0 {
		return false
	}
	if b.Limit > math.MaxInt64/100 {
		return used >= b.Limit-b.Limit/20
	}
	return used*100 >= b.Limit*95
}
