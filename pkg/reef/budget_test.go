package reef

import (
	"encoding/json"
	"testing"
)

// 记忆融合 P3 的数据源语义：不限额任务也必须累计并上报 token 消耗。
//
// 背景：账本里 149 条 task_created 的 budget_tokens 全是 0（不限额），
// 而 tokens_used 全库只有 1 条测试数据。原因是旧实现：
//
//	func (b *Budget) Used() int64 {
//	    if b == nil || b.Limit <= 0 { return 0 }   // ← 不限额一律报 0
//	}
//	func (b *Budget) Charge(tokens int64) (bool, int64, bool) {
//	    if b == nil || b.Limit <= 0 { return true, 0, false }  // ← 连记账都跳过
//	}
//
// 后果是「预算建议表」只能看到已经设了预算的那极少数任务，
// 是典型的幸存者偏差。下面这些测试锁住新语义。

// TestBudgetUnlimitedStillCounts 是不限额计数的正向断言。
// 若有人把 Used()/Charge() 改回「Limit<=0 直接返回 0」，本条立刻 FAIL。
func TestBudgetUnlimitedStillCounts(t *testing.T) {
	b := &Budget{Limit: 0} // 不限额

	allowed, after, warn := b.Charge(1200)
	if !allowed {
		t.Fatalf("不限额任务不应被拦截，got allowed=false")
	}
	if warn {
		t.Fatalf("不限额任务不应预警，got warn=true")
	}
	if after != 1200 {
		t.Fatalf("Charge 返回值应含记账后的累计值 1200，got %d", after)
	}
	if got := b.Used(); got != 1200 {
		t.Fatalf("不限额任务必须累计消耗：Used()=1200，got %d", got)
	}

	// 再记一笔，累计应叠加
	b.Charge(800)
	if got := b.Used(); got != 2000 {
		t.Fatalf("累计应叠加到 2000，got %d", got)
	}

	// 不限额永远不熔断、不预警
	if b.Exhausted() {
		t.Fatalf("不限额任务不应 Exhausted")
	}
}

// TestBudgetUnlimitedNeverWarns 锁住「不限额跨界不报警」——
// 即使累计超过任何想象的上限，也不该走 95% 预警路径（那需要 Limit）。
func TestBudgetUnlimitedNeverWarns(t *testing.T) {
	b := &Budget{Limit: 0}
	for i := 0; i < 100; i++ {
		_, _, warn := b.Charge(1_000_000)
		if warn {
			t.Fatalf("第 %d 次记账不应预警（Limit=0 无阈值）", i)
		}
	}
	if got := b.Used(); got != 100_000_000 {
		t.Fatalf("累计应为 100000000，got %d", got)
	}
}

// TestBudgetLimitedSemanticsUnchanged 是回归保护：
// 限额任务的行为（熔断 + 95% 预警 + 只报一次）必须与改动前完全一致。
func TestBudgetLimitedSemanticsUnchanged(t *testing.T) {
	b := &Budget{Limit: 1000}

	// 未到 95%
	allowed, used, warn := b.Charge(500)
	if !allowed || warn || used != 500 {
		t.Fatalf("500/1000 应放行且无预警，got allowed=%v warn=%v used=%d", allowed, warn, used)
	}

	// 跨过 95%（950）
	allowed, used, warn = b.Charge(460)
	if !allowed {
		t.Fatalf("95%% 处应放行（预警不停任务），got allowed=false")
	}
	if !warn {
		t.Fatalf("跨 95%% 应预警一次，got warn=false")
	}
	if used != 960 {
		t.Fatalf("累计应为 960，got %d", used)
	}

	// 预警只报一次
	_, _, warn = b.Charge(10)
	if warn {
		t.Fatalf("预警只应报一次，第二次 got warn=true")
	}

	// 超过上限 → 熔断
	allowed, used, _ = b.Charge(100)
	if allowed {
		t.Fatalf("超限应熔断，got allowed=true")
	}
	if used != 1070 {
		t.Fatalf("熔断前仍要记账：累计应为 1070，got %d", used)
	}
	if !b.Exhausted() {
		t.Fatalf("超限后 Exhausted 应为 true")
	}
}

// TestBudgetNilSafety 保证 nil 指针不 panic（agent 在无任务上下文时会传 nil）。
func TestBudgetNilSafety(t *testing.T) {
	var b *Budget
	if got := b.Used(); got != 0 {
		t.Fatalf("nil Budget.Used() 应为 0，got %d", got)
	}
	if allowed, used, warn := b.Charge(100); !allowed || used != 0 || warn {
		t.Fatalf("nil Budget.Charge 应放行且不记账，got %v/%d/%v", allowed, used, warn)
	}
	if b.Exhausted() {
		t.Fatalf("nil Budget 不应 Exhausted")
	}
}

// TestTaskCompletedPayloadCarriesTokens 锁住协议字段：
// client 上报完成时必须能带上累计 token，且为 0 时不出现在 JSON 里
// （避免给纯脚本任务写入无意义的 tokens_used=0 污染统计）。
func TestTaskCompletedPayloadCarriesTokens(t *testing.T) {
	mk := func(tokens int64) string {
		raw, err := json.Marshal(TaskCompletedPayload{
			TaskID:          "t1",
			Result:          map[string]any{"text": "ok"},
			ExecutionTimeMs: 49_000,
			TokensUsed:      tokens,
		})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return string(raw)
	}

	withTokens := mk(42_000)
	if !contains(withTokens, `"tokens_used":42000`) {
		t.Fatalf("tokens_used 应出现在 JSON 中，got %s", withTokens)
	}

	withoutTokens := mk(0)
	if contains(withoutTokens, "tokens_used") {
		t.Fatalf("tokens=0 时不应输出该字段（omitempty），got %s", withoutTokens)
	}

	// 反序列化回去也要能读出来
	var back TaskCompletedPayload
	if err := json.Unmarshal([]byte(withTokens), &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.TokensUsed != 42_000 {
		t.Fatalf("round-trip TokensUsed 应为 42000，got %d", back.TokensUsed)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
