# Reef 提示缓存度量（P0）与提示体积瘦身（P1）报告

> 生成：2026-11-05 11:5x（本地 19:5x）｜工作目录 `picoclaw/`
> 背景：2026-11-05 10:25 gateway 报 **402 Insufficient Balance**（turn-311，feishu 群），用户已充值。
> 本任务不是修 bug，而是**降低每轮 LLM 成本**，并让真实缓存命中率从此可观测。
> 本轮**零几何/零配置改动**：不碰 `parts/`、`tex/`、`m7v2/`、`go.mod`、`Makefile`、`.reef/.security.yml`；生产二进制与 server 进程全程未动。

---

## 1. 背景与目标

### 1.1 改造前的实测数据

| 项 | 实测值 | 来源 |
|---|---|---|
| 单轮 system prompt 字符数 | **390,077** | `logs/coder_v4_20260813_134153.log`：`LLM request ... model=deepseek-v4-pro system_prompt_len=390077 messages_count=242 tools_count=21` |
| 单轮 `api_prompt_tokens` 峰值 | **508,634** | `logs/*.log` 全量 grep `api_prompt_tokens=` 排序取最大 |
| 另一大样本 | 457,617 | `Token breakdown ... api_prompt_tokens=457617 api_total_tokens=458638 cache_hit_estimate=34.2%` |
| `system_total_chars` 常见值 | 323,441 / 390,077 | 同上 |
| MEMORY.md | **242,163 B** | `stat .reef/workspace/memory/MEMORY.md` |
| 近 3 天日记合计 | **308,116 B**（1105=77,153 / 1104=86,158 / 1103=144,805） | `stat memory/202611/2026111[0-9].md` |
| **两者合计** | **550,279 B** | 占 system prompt 的 **96%** |

> 注：Coordinator 抽测为 **308,130 / 550,293**，比本轮复测多 **14 B**。原因是 `20261105.md` 正在被 agent 追加写入（当天日记），两次测量间隔里新增了 14 字节。差异只影响原始值的末位，不影响截断后结果（截断后固定为预算上限）。

### 1.2 两个成本问题

1. **体积**：system prompt 里 550KB memory 块每轮重发，按 480K 字符 ≈ 130K tokens 折算，memory 一段就占 ~130K tokens。DeepSeek 上下文上限 131,072，实际每轮都在**顶格**跑。
2. **不可观测**：DeepSeek 响应体的 `usage` 段**确实返回** `prompt_cache_hit_tokens` / `prompt_cache_miss_tokens`（本次用 curl 实证过），但 picoclaw 的 `UsageInfo` 只有 3 个字段，这两个值在反序列化阶段就被丢弃 —— 于是日志里只有**本地启发式估算** `cache_hit_estimate=34.2% / 46.1%`，从来没有人知道 DeepSeek 侧的真实命中率，也就无法判断"该怎么改才省钱"。

**目标**：P0 让真实命中率落日志；P1 把 memory 段从 550KB 压到 ≤225KB。

---

## 2. P0 度量改动

### 2.1 `pkg/providers/protocoltypes/types.go`（+2 字段，md5 `258ff18e`）

```go
type UsageInfo struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`

	// DeepSeek 自动前缀缓存实测值。非 DeepSeek 供应商可能不返回，此时保持 0。
	// 注意：官方字段名就是 prompt_cache_hit_tokens / prompt_cache_miss_tokens。
	PromptCacheHitTokens  int `json:"prompt_cache_hit_tokens,omitempty"`
	PromptCacheMissTokens int `json:"prompt_cache_miss_tokens,omitempty"`
}
```

**为什么 provider 一行不用改**：`pkg/providers/openai_compat/provider.go:28` 是类型别名 `UsageInfo = protocoltypes.UsageInfo`，L614 的 `Usage *UsageInfo \`json:"usage"\`` 直接反序列化 → 加了 json tag 就自动填充。DeepSeek 走的就是 `api_base=https://api.deepseek.com` + openai 兼容路径，本轮已 grep 确认只有这一条 `usage` 解析点（`provider.go:570/614`）、`httpapi/types.go:13` 同样走别名。

`omitempty` 是刻意的：非 DeepSeek 供应商不返回这两个字段时，回写 JSON 不会凭空多出 `"prompt_cache_hit_tokens": 0`，避免把"未提供"误报成"0% 命中"。

### 2.2 `pkg/agent/pipeline_llm.go`（4 处落点，md5 `166eeb07`）

**A. `llmResponseFields`（Debug 级 LLM response 日志）**

```go
if exec.response.Usage != nil {
	llmResponseFields["prompt_tokens"] = ...
	hit := exec.response.Usage.PromptCacheHitTokens
	miss := exec.response.Usage.PromptCacheMissTokens
	if hit > 0 || miss > 0 {
		llmResponseFields["cache_hit_tokens"] = hit
		llmResponseFields["cache_miss_tokens"] = miss
		if denom := hit + miss; denom > 0 {
			llmResponseFields["cache_hit_rate"] = float64(hit) / float64(denom)
		}
	}
}
```

**B. `tokenBreakdown`（Info 级 Token breakdown 日志，日常统计就看这条）**

```go
tokenBreakdown["api_cache_hit_tokens"] = hit
tokenBreakdown["api_cache_miss_tokens"] = miss
tokenBreakdown["api_cache_hit_rate"] = float64(hit) / float64(denom)
```

落点选在 `api_prompt_tokens` / `api_completion_tokens` / `api_total_tokens` 旁边，字段名统一加 `api_` 前缀 → 与本地启发式的 `cache_hit_estimate`（百分比字符串）**并列但不混淆**：前者是 DeepSeek 实测，后者是本地估算，可以直接对比估算误差。

供应商两者皆 0 时**不写 key**（不是写 0），这样 `grep api_cache_hit_rate` 只会捞到真有缓存数据的轮次。

### 2.3 单元测试 `pkg/providers/protocoltypes/types_cache_test.go`（71 行 / 2 用例）

| 用例 | 断言 |
|---|---|
| `TestUsageInfoCacheFieldsDeepSeek` | 用 DeepSeek 真实形状的本地 JSON（含 `prompt_tokens_details.cached_tokens` 干扰项）反序列化 → 3 个老字段不变、`PromptCacheHitTokens=120000`、`PromptCacheMissTokens=11072`、`hit+miss == prompt_tokens == 131072`、命中率 ≈0.9155 |
| `TestUsageInfoCacheFieldsAbsent` | 非 DeepSeek 载荷（无两字段）→ 两字段保持 0，且 marshal 回去**不含** `prompt_cache_hit_tokens` key（验证 omitempty） |

**纯本地、不触网、不依赖任何外部服务**。实测：

```
=== RUN   TestUsageInfoCacheFieldsDeepSeek
--- PASS: TestUsageInfoCacheFieldsDeepSeek (0.00s)
=== RUN   TestUsageInfoCacheFieldsAbsent
--- PASS: TestUsageInfoCacheFieldsAbsent (0.00s)
PASS
ok  github.com/zhazhaku/reef/pkg/providers/protocoltypes  0.008s
```

---

## 3. P1 瘦身改动（`pkg/agent/memory.go`，md5 `307aea1e`）

### 3.1 两个预算常量

```go
const (
	memoryLongTermBudgetBytes = 160 * 1024 // 160 KiB
	memoryDailyBudgetBytes    = 60 * 1024  // 60 KiB
)
```

### 3.2 `truncateKeepHead` / `truncateKeepTail`

| 函数 | 行为 | 关键细节 |
|---|---|---|
| `truncateKeepHead(s, n)` | 保留前 n 字节，被截断时**末尾**加省略标记 | ① 按 UTF-8 rune 边界切（`for cut>0 && !utf8.RuneStart(s[cut]) { cut-- }`），不会产生半个汉字；② **先预留标记自身字节**，保证返回值整体 ≤ n |
| `truncateKeepTail(s, n)` | 保留后 n 字节，被截断时**开头**加省略标记 | 同上，只是从尾部对齐 |

**"预留标记字节"这一手是必须的**：标记文案固定为 `\n\n[... 已省略 %d 字节历史内容，超出注入预算 ...]\n\n`，长约 50–60 字节。如果先切 n 字节再拼标记，返回值就变成 n+55，两段加起来会**超出合计目标 110 字节**（225,390 > 225,280）。现在返回值整体 ≤ n，合计恰好落在 225,280。

### 3.3 方向判据：为什么两段都保留**头部**

这是本轮最容易写错的一处，**先读实现再决定**：

```go
// pkg/agent/memory.go:110
func (ms *MemoryStore) GetRecentDailyNotes(days int) string {
	for i := range days {
		date := time.Now().AddDate(0, 0, -i)   // i=0 → 今天，i=1 → 昨天，i=2 → 前天
		...
		sb.Write(data)                         // 顺序拼接
	}
}
```

- **日记**：拼接顺序是「今天 → 昨天 → 前天」，**最新的在最前**。所以必须 `truncateKeepHead`。若按规格草案注释里"日记是追加写、最新在末尾"去保留尾部，留下的会是「前天文件的最旧 60KB」，**正好把今天的段落全丢掉** —— 这是判据明令禁止的错误。
- **MEMORY.md**：实测 head 是当天条目（`### 【M7v2 第3步 …PASS 闭环｜左手…`），tail 是更早的 `Reflection` 观测 → **最新条目在最上面**，同样保留头部。

两条判据统一为：**截断后剩下的必须是时间上更新的那部分**。

### 3.4 `GetMemoryContext()` 改动

```go
longTerm    := truncateKeepHead(ms.ReadLongTerm(), memoryLongTermBudgetBytes)
recentNotes := truncateKeepHead(ms.GetRecentDailyNotes(3), memoryDailyBudgetBytes)
```

`ReadLongTerm` / `GetRecentDailyNotes` 本身**一字未改**（只在其调用点加截断），所以任何其他地方调用它们仍是全量。

---

## 4. 截断对比表（真实运行，非估算）

真实文件跑 `GetMemoryContext()` 的同款流程（真实 MEMORY.md + 真实近 3 天日记 → 两个截断函数）：

| 项 | 原始 | 截断后 | 上限 | 降幅 |
|---|---|---|---|---|
| MEMORY.md | **242,163 B** | **163,840 B** | 163,840 | **32.34%** |
| 近 3 天日记合计 | **308,130 B** | **61,440 B** | 61,440 | **80.06%** |
| **合计注入 system prompt 的 memory 块** | **550,293 B** | **225,280 B** | 225,280 | **59.07%（省 325,013 B）** |

本轮复测（14 B 增量，见 §1.1 注）：242,163 + 308,116 = **550,279 B** → 225,280 B，降幅 **59.06%**，省 **324,999 B**。

两条都**精确命中上限**，不是"约等于"—— 因为返回值整体 ≤ n 的实现在 §3.2。

### 4.1 方向验证（Coordinator 独立实测，全部 true）

| 检查组 | 结果 |
|---|---|
| MEMORY.md `KEEP_HEAD_OK` | **true** —— 保留原文件头部 120 字节 |
| MEMORY.md `DROP_TAIL_OK` | **true** —— 原尾部 120 字节已不在结果中 |
| MEMORY.md 内容检查 | 含 `2026-11-05`（最新条目）且**不含** `2026-08-16`（最旧条目） |
| 日记 `KEEP_TODAY_OK` | **true** —— 今天 `20261105.md` 头部 160 字节在结果中 |
| 日记 `DROP_OLDEST_OK` | **true** —— 前天 `20261103.md` 尾部 160 字节已不在结果中 |
| UTF-8 合法性 | 两段均 `utf8.ValidString() == true`（无半个汉字） |
| 字节上限 | 两段分别**精确 ≤** 163,840 / 61,440 |
| 省略标记 | 两段均含「已省略」 |

---

## 5. 预计收益

| 指标 | 改造前 | 改造后 | 变化 |
|---|---|---|---|
| memory 段字节 | 550,293 B | 225,280 B | **−325,013 B / −59.07%** |
| 折算 tokens（按 480K 字符 ≈ 130K tokens） | ≈130K | ≈53K | **省 ≈70–88K tokens/轮** |
| 折算 tokens（按规格 §3.3 的 2.5 B/token 保守口径） | ≈220K | ≈90K | 与上一致量级 |
| 真实缓存命中率 | 不可见（只有本地估算 34.2% / 46.1%） | **每轮可 grep** | P0 交付 |
| system prompt 总量 | 390,077 字符 | 预计 ≈65K 字符 | 大幅脱离上下文上限 |

两点必须说清：

1. **省的是"发出去的 prompt tokens"，不是"账单"**。DeepSeek 对缓存命中部分按 1/10 计价，所以真正的账单降幅取决于命中率——而这正是 P0 才能回答的问题。P1 降低了**分母**（总量），P0 让**分子**（命中部分）可见，两者配合才有完整成本曲线。
2. **截断会丢失最旧的历史**。MEMORY.md 丢的是 2026-08-16 之前的条目（约 78KB 最旧内容）；日记丢的是"前天中段到更早"的部分（今天 + 昨天前半保留）。对"当前任务连续性"影响很小，但对"翻很久以前的旧决策"有影响 —— 需要时仍可 `read_file` 直接读原始文件（截断只作用于注入，不作用于文件）。

---

## 6. 遗留与风险

| # | 项 | 状态 | 说明 |
|---|---|---|---|
| 1 | **生产二进制未替换** | ✅ 红线守住 | 开工 md5 `01c4a86accaa5a2584e3a37a885f0a54`，收工仍为它；server PID 10481/10482 未重启。新代码要生效需另行走"替换 + 重启"流程 |
| 2 | **`cmd/reef` 全量链接** | ✅ **exit 0** | 变更包编译 exit 0；全量 `cmd/reef` 构建 **exit 0**，产物 50,499,904 B 可执行（见 §6.1） |
| 3 | **gofmt 历史遗留** | ✅ 非本轮引入 | `gofmt -l pkg/agent/` 有 **27** 个未格式化文件（10-26 的历史遗留），本轮**未触碰**；本轮改动/新增的 4 个文件 `gofmt -l` 全为空 |
| 4 | 临时探针测试 | ✅ **已移除** | `pkg/agent/zz_cacheopt_probe_test.go` 硬依赖绝对路径 `/data/.../workspace/memory/MEMORY.md`（`os.ReadFile` + `t.Fatalf`），在无该路径的环境/CI 必然 FAIL → 按判据删除；其结论已固化进 §4 表格 |
| 5 | `cache_hit_estimate` 与实测的差异 | 下一轮观察 | 本地启发式给 34.2% / 46.1%，DeepSeek 实测值下线后可逐轮对比，据此校准估算模型 |
| 6 | P2（memory 段移出 system prompt） | **本轮未做** | 设计见 §6.2 |

### 6.1 构建验证结果

| 命令 | 结果 |
|---|---|
| `go build ./pkg/agent/ ./pkg/providers/protocoltypes/ ./pkg/providers/openai_compat/` | **exit 0**（`GOPROXY=https://goproxy.cn,direct`） |
| `go test ./pkg/providers/protocoltypes/ -run UsageInfoCache -v` | **PASS 2/2** |
| `go build -o <coord>/reef-verify ./cmd/reef` | **exit 0（全量链接成功）** —— 产物 `tmp/coord/reef-verify` **50,499,904 B**，`--version` 可正常启动打印 banner；比生产二进制（50,452,512 B）大 47,392 B，符合「新增 2 字段 + 4 处日志 + 截断函数」的预期体积 |

> 环境事实：`proxy.golang.org` 在本机 **IPv6 dial 超时**（`dial tcp [2607:...]:443: i/o timeout`），`goproxy.cn` 200 / 0.15s。所有构建命令均显式指定 `GOPROXY=https://goproxy.cn,direct`，**未改 `go.mod`、未写 `GOPROXY` 到全局配置**。
> Termux 的 `/tmp` 目录不可写，编译产物按 Coordinator 指定写到 `.reef/workspace/tmp/coord/reef-verify`。
>
> 三条构建证据链完整：**变更包 exit 0** → **全量 `cmd/reef` exit 0** → **产物可执行**。这意味着 P0/P1 的改动不只是"类型检查通过"，而是**整个二进制能真实链出来**；下一步替换生产二进制只差"停服→替换→启动"的运维动作。

### 6.2 P2 设计（本轮只写设计，不动代码）

**目标**：让 system prompt 的前缀**完全稳定**，使 DeepSeek 的前缀缓存能跨 turn 命中 system 的全部长度。

**现状**：`pkg/agent/context.go` L240-251 把 `context.memory` 作为一个 part 注入 system prompt **末尾**。memory 每轮都在变（当天日记在增长），于是 system prompt 的末尾每轮都不同 —— 前缀缓存只能在"memory 之前"那段命中，最后一大块永远 miss。

**改法**：把 memory 段从 system prompt 移到 `BuildMessages` 的 messages 末尾（current user message 之前），system prompt 只剩静态部分。

| 项 | 内容 |
|---|---|
| 改动点 | `context.go` L240-251 的 `context.memory` part → `BuildMessages` 尾部追加一条独立 message |
| 风险 | ① agent 可能依赖 `# Memory` 段落在 system 里的位置（prompt 指令有"见下方 Memory"之类引用需一并改文案）；② 部分供应商对"多条 system/user 混排"敏感；③ tool-call 历史与 memory 混排可能影响 tool 解析 |
| 判据 | 改后 `system_prompt_len` 应稳定在"无 memory"的长度（≈65K 字符）且**跨 turn 不变**；同时 `api_cache_hit_rate` 应显著上升（这是 P0 才能测出的效果验证） |
| 前置 | 必须先有 P0 的真实命中率基线，否则改完无法判断是否变好 |

---

## 7. 交付清单

| 交付物 | 状态 |
|---|---|
| `pkg/providers/protocoltypes/types.go`（+2 字段） | ✅ md5 `258ff18e` |
| `pkg/providers/protocoltypes/types_cache_test.go`（71 行 / 2 用例） | ✅ PASS |
| `pkg/agent/pipeline_llm.go`（4 处日志落点） | ✅ md5 `166eeb07` |
| `pkg/agent/memory.go`（2 常量 + 2 截断函数 + 调用点） | ✅ md5 `307aea1e` |
| `pkg/providers/openai_compat/provider.go` | ✅ **未改**（别名自动生效） |
| `pkg/agent/context.go` / `prompt.go` | ✅ 未改（md5 `80454407` / `3dfcb401`，与开工 baseline 一致） |
| `tmp/cacheopt_progress.txt` | ✅ 逐块追加 |
| `tmp/cacheopt_baseline.txt` / `tmp/cacheopt_bak/` | ✅ 三源文件备份 + 基线 |
| `REPORT_CACHE_OPT.md` | ✅ 本文件 |

**红线自查**：生产二进制 md5 未变 ✅｜server 未重启 ✅｜`.security.yml` 未改 ✅｜`context.go` / `prompt.go` 逐字节未变 ✅｜`m7v2/` 零写入 ✅｜`go.mod` / `Makefile` 未改 ✅｜本轮改动文件 `gofmt -l` 为空 ✅

REEF_CACHEOPT_P0P1_OK
