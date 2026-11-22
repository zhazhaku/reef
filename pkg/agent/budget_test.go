package agent

// 预算熔断（P2）的 agent 侧测试：T1-T6。
// T5（不漏账）与 T6（真能停）是这一轮的核心。

import (
	"context"
	"errors"
	"testing"
)

// T1：未超限 → allowed，used 正确累加
func TestBudgetChargeUnderLimit(t *testing.T) {
	b := &Budget{Limit: 1000}

	allowed, used, warn := b.Charge(400)
	if !allowed || used != 400 || warn {
		t.Fatalf("charge 400 = (%v,%d,%v), want (true,400,false)", allowed, used, warn)
	}
	allowed, used, warn = b.Charge(400)
	if !allowed || used != 800 || warn {
		t.Fatalf("charge 400 again = (%v,%d,%v), want (true,800,false)", allowed, used, warn)
	}
	if got := b.Used(); got != 800 {
		t.Fatalf("Used() = %d, want 800", got)
	}
	if b.Exhausted() {
		t.Fatal("Exhausted() = true at 800/1000")
	}
}

// T2：恰好超 1 token → 拒绝（同时验证「恰好等于上限仍允许」这个边界）
func TestBudgetChargeExceeds(t *testing.T) {
	b := &Budget{Limit: 1000}

	// 恰好等于上限：最后一次合法的完整调用，必须允许。
	allowed, used, _ := b.Charge(1000)
	if !allowed || used != 1000 {
		t.Fatalf("charge exactly limit = (%v,%d), want (true,1000)", allowed, used)
	}
	if b.Exhausted() != true {
		t.Fatal("Exhausted() should be true at used==limit")
	}

	// 再花 1 token → prev=1001 > 1000 → 必须拒绝。
	allowed, used, _ = b.Charge(1)
	if allowed {
		t.Fatalf("charge 1 over limit was ALLOWED (used=%d) —— 边界用错（>= 而不是 >）", used)
	}
	if used != 1001 {
		t.Fatalf("used after exceed = %d, want 1001", used)
	}
}

// T3：Limit=0（以及 nil Budget）永远 allowed，不做除法
func TestBudgetZeroIsUnlimited(t *testing.T) {
	b := &Budget{Limit: 0}
	for i := 0; i < 5; i++ {
		allowed, used, warn := b.Charge(1_000_000)
		if !allowed || used != 0 || warn {
			t.Fatalf("unlimited charge = (%v,%d,%v), want (true,0,false)", allowed, used, warn)
		}
	}
	if b.Used() != 0 {
		t.Fatalf("Used() on unlimited = %d, want 0", b.Used())
	}
	if b.Exhausted() {
		t.Fatal("unlimited budget reported exhausted")
	}

	// nil 指针也必须当作不限额（调用方不保证非 nil）
	var nilB *Budget
	if allowed, _, _ := nilB.Charge(999); !allowed {
		t.Fatal("nil Budget rejected a charge")
	}
	if nilB.Exhausted() {
		t.Fatal("nil Budget reported exhausted")
	}
}

// T4：95% 只 warn 一次
func TestBudgetWarnOnce(t *testing.T) {
	b := &Budget{Limit: 1000}

	// 94%：不预警
	if _, _, warn := b.Charge(940); warn {
		t.Fatal("warn fired at 94%")
	}
	// 96%：预警一次
	allowed, used, warn := b.Charge(20)
	if !allowed || used != 960 || !warn {
		t.Fatalf("charge to 960 = (%v,%d,%v), want (true,960,true)", allowed, used, warn)
	}
	// 再往上：不应重复 warn
	if allowed, used, warn = b.Charge(30); !allowed || used != 990 || warn {
		t.Fatalf("charge to 990 = (%v,%d,%v), want (true,990,false)", allowed, used, warn)
	}
}

// T5（核心）：超限那一次调用仍然记账 —— 钱已经花了，不能漏
func TestBudgetChargesFailingCall(t *testing.T) {
	b := &Budget{Limit: 100}

	allowed, used, _ := b.Charge(150)
	if allowed {
		t.Fatal("charge 150 over limit 100 was allowed")
	}
	// 关键断言：拒绝的同时，这 150 必须已经记进 used。
	if used != 150 {
		t.Fatalf("failing call not charged: used=%d, want 150（漏账）", used)
	}
	if got := b.Used(); got != 150 {
		t.Fatalf("Used() after failing call = %d, want 150", got)
	}

	// 后续调用继续累加，不得回退/清零
	allowed, used, _ = b.Charge(10)
	if allowed || used != 160 {
		t.Fatalf("second over-limit charge = (%v,%d), want (false,160)", allowed, used)
	}
}

// T6（核心）：已超限 → 不发请求直接返回 ErrBudgetExceeded
//
// 传入 nil 的 ts/exec：入口闸在函数最顶上，早于任何解引用。
// 能拿到 ErrBudgetExceeded 且不 panic，就证明它真的没往下走（没构造请求）。
func TestCallLLMRejectsWhenExhausted(t *testing.T) {
	b := &Budget{Limit: 100}
	if allowed, _, _ := b.Charge(150); allowed {
		t.Fatal("setup: charge should have been rejected")
	}
	if !b.Exhausted() {
		t.Fatal("setup: budget not exhausted")
	}

	ctx := WithBudget(context.Background(), b)
	p := &Pipeline{}

	ctl, err := p.CallLLM(ctx, ctx, nil, nil, 1)
	if err == nil {
		t.Fatal("CallLLM returned nil error with exhausted budget —— 闸没生效")
	}
	if !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("error = %v, want ErrBudgetExceeded", err)
	}
	if ctl != ControlBreak {
		t.Fatalf("control = %v, want ControlBreak", ctl)
	}
}

// 附加：WithBudget/BudgetFrom 的往返（装配正确性的最小保证）
func TestBudgetContextRoundTrip(t *testing.T) {
	if BudgetFrom(context.Background()) != nil {
		t.Fatal("empty ctx returned a budget")
	}
	b := &Budget{Limit: 10}
	ctx := WithBudget(context.Background(), b)
	if got := BudgetFrom(ctx); got != b {
		t.Fatalf("BudgetFrom = %p, want %p", got, b)
	}
	if BudgetFrom(WithBudget(context.Background(), nil)) != nil {
		t.Fatal("WithBudget(nil) stored a nil budget")
	}
}
