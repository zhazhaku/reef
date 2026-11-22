# Reef 缓存优化 R2 —— A（前缀哈希日志）+ B（memory 移出 system prompt）

> 2026-11-05 23:26–23:44｜工作目录 `picoclaw/`
> 前置：R1 已上线（P0 度量 + P1 截断），R2 是**结构性优化**：让「写记忆」不再摧毁缓存前缀。
> 本轮**未替换生产二进制、未重启 server**；只做源码改动 + 本地构建验证。

---

## 1. baseline 复核（开工实测，与 spec 零、逐项对齐）

| 项 | spec 值 | 本轮实测 | 结论 |
|---|---|---|---|
| 生产二进制 md5 | `424bd53367069f863aed593451c6458b` | **同** | ✅ 一致 |
| 生产二进制大小 | 50,499,904 B | **50,499,904 B** | ✅ |
| server PID | — | 16674（未重启） | ✅ |
| `memory/MEMORY.md` | 248,737 B | **248,737 B** | ✅（>160 KiB 预算，被 R1 截断） |
| `system_prompt_len` | 237,427 字符 | 由 spec/Coordinator 提供 | — |

源文件 baseline（备份在 `tmp/cacheopt2_bak/`）：

```
424bd53367069f863aed593451c6458b  /data/data/com.termux/files/home/reef_server/reef
MEMORY_md 248737
80454407bdd7e26ad06151b17cefe123  pkg/agent/context.go
166eeb074f8c97593468a513dccf9b08  pkg/agent/pipeline_llm.go
307aea1e475934db720a0a5ff6fd06ad  pkg/agent/memory.go      ← 未改（R1 成果）
3dfcb401ebe204efda94ece5f2e09d98  pkg/agent/prompt.go      ← 未改（PromptPart 结构红线）
```

**R1 遗留的盲区（本轮要解决的）**：MEMORY.md 被截断到固定 160 KiB → `system_prompt_len` 恒为 237,427。
我写记忆时**内容变了、长度不变**，日志上完全看不出来；而且 memory 在 system prompt 内部，
写一次就把 system + 全部 history 的前缀一起作废。

---

## 2. A：前缀哈希日志

### 2.1 新文件 `pkg/agent/hashutil.go`

```go
func shortHash(s string) string            // sha256 前 8 hex；空串仍返回空串
func shortHashMessages(msgs []providers.Message) string
```

`shortHashMessages` 哈希的是**结构形状**：`role + content + tool_call ids + tool_call_id`，按序拼接。
刻意**不**哈希 `ReasoningContent` / `ThoughtSignature` / `Media` —— 它们逐轮波动或是 provider 内部字段，
哈希进去只会让值变噪，反而掩盖「缓存前缀到底有没有变」这个唯一目的。

8 hex = 32 bit：目的是**日志里的变更检测**，不是密码学身份。相邻两轮撞车概率可忽略，grep 也还看得清。

### 2.2 三处日志落点

| # | 位置 | 新增字段 | 回答什么问题 |
|---|---|---|---|
| 1 | `pipeline_llm.go` "LLM request" | `system_prompt_sha8` | 这一轮**实际发出去**的 system 内容变了吗 |
| 2 | `context.go` "System prompt built" | `static_sha8` + `memory_in_system_prompt` | 缓存的静态前缀**构建结果**变了吗 |
| 3 | `context.go` 新 "Prompt prefix hashes" | `static_sha8` / `history_len` / `history_sha8` / `history_chars` | history 前缀稳定吗（此前完全不可见） |

落点 3 是新加的一行日志，因为原来 `System prompt built` 打印时 history 还没算出来，
把 `history_sha8` 硬塞进去会得到空值 —— 那比没有更糟。

### 2.3 A 的单测

| 用例 | 断言 |
|---|---|
| `TestShortHash` | `shortHash("abc") == "ba7816bf"`（sha256("abc") = `ba7816bf8f01cfea…`）；空串→空串；同输入稳定；1 字符差异必不同 |
| `TestShortHashMessagesTracksContent` | 空 history→空串；同内容稳定；改 1 个字符必变；加 tool_call id 必变 |

---

## 3. B：memory 移出 system prompt

### 3.1 三处改动

**(1) 开关 + 常量（`context.go` 顶部）**

```go
var memoryInSystemPrompt = false   // 语义上是常量；用 var 只为让 B4 回滚单测能跑两个分支
const memoryMessageMarker = "[MEMORY_CONTEXT]"
```

**(2) system prompt 里的 memory part 加开关**（原 `context.memory` 的 `PromptPart` 一字未改，只是包进 `if memoryInSystemPrompt { … }`）

**(3) 注入 + 剔除**

- 注入：`history := sanitizeHistoryForProvider(...)` 之后、current user message 之前，
  追加 `{Role: "user", Content: "[MEMORY_CONTEXT]\n# Memory\n\n" + mem}`
- 剔除：`sanitizeHistoryForProvider` **开头**（`TrimLeadingOrphans` 之前）调用 `stripMemoryMessages`

### 3.2 为什么 memory 用 user role 而不是「再追加一条 system」

1. 多数 provider（Anthropic、Codex）**只接受一条 system**，`sanitizeHistoryForProvider` 里已有注释说明这一点；
2. DeepSeek/OpenAI 的前缀缓存按 **messages 顺序**匹配，追加第二条 system 会把 system 段拆成两段，
   缓存收益取决于供应商实现，不可控；
3. 作为 messages 末尾的一条 user 消息，它天然处于「system + history 之后」，
   **每轮替换只作废它自己**，正好是我们要的粒度。

### 3.3 为什么剔除必须排在 `TrimLeadingOrphans` 之前（最容易写错的一处）

`sanitizeHistoryForProvider` 原来第一件事就是 `messageutil.TrimLeadingOrphans(history)`。
如果把 memory 过滤写成循环里的一个 `case`，它就在 Trim **之后**执行。考虑这条历史：

```
user(q1) → assistant(tool_calls:[call_1]) → user([MEMORY_CONTEXT]…) → tool(call_1)
```

若先 Trim：`assistant(tool_calls)` 的下一条是 user 而不是 tool，会被判成 orphan 工具对，
**tool 侧被丢掉** → 工具链断裂，strict provider（DeepSeek）直接报错。
先剔除 memory 消息，`assistant → tool` 就恢复相邻，Trim 看不到任何 orphan。

所以实现是**前置独立 pass**（`stripMemoryMessages`），而不是 spec §B.3(3) 字面写的「循环里加 case」——
这是 spec 自己在 ⚠️ 注释里要求的顺序，只是字面写法做不到，故按注释的意图实现并在 B3 单测里覆盖该场景。

---

## 4. 验收表 B1–B6

| # | 判据 | 结果 | 证据 |
|---|---|---|---|
| **B1** | `go build` + `go vet` 通过 | ✅ | `go build ./pkg/agent/ ./pkg/providers/...` **exit 0**；`go vet ./pkg/agent/ ./pkg/providers/...` **exit 0**；全量 `go build -o <out> ./cmd/reef` **exit 0** |
| **B2** | 注入后末尾出现带 marker 的 user 消息 | ✅ | `TestMemoryInjectedAsTrailingUserMessage` PASS |
| **B3** | history 里含 marker 的消息被剔除 | ✅ | `TestSanitizeHistoryDropsMemoryMessagesAndKeepsToolChain` PASS（且断言 `assistant(tool_calls)` 后紧跟 `tool`） |
| **B4** | `memoryInSystemPrompt=true` 行为与改造前一致 | ✅ | `TestMemoryInSystemPromptRollback` PASS（system 含 `# Memory`，且不再注入 user memory 消息） |
| **B5** | `BuildSystemPrompt()` 不再含 `# Memory` | ✅ | `TestSystemPromptDropsMemoryAndShrinks` PASS |
| **B6** | system prompt 字符数下降 ≥60K | ✅ | **delta = 163,878** 字符（166,131 → 2,253，测试工作区无 skills/AGENT.md 所以基线很小） |

```
=== RUN   TestShortHash                              --- PASS
=== RUN   TestShortHashMessagesTracksContent          --- PASS
=== RUN   TestMemoryInjectedAsTrailingUserMessage     --- PASS
=== RUN   TestSanitizeHistoryDropsMemoryMessagesAndKeepsToolChain --- PASS
=== RUN   TestMemoryInSystemPromptRollback            --- PASS
=== RUN   TestSystemPromptDropsMemoryAndShrinks       --- PASS
    context_memory_inject_test.go:202: B6: BuildSystemPrompt() 166131 chars -> 2253 chars, delta=163878 (need >= 60000)
PASS
ok  	github.com/zhazhaku/reef/pkg/agent	0.039s
```

**预期生产效果**：`system_prompt_len` 237,427 → **≈73,549**（237,427 − 163,878），远优于 spec 的 ≤180,000 判据。

### 4.1 既有测试的更新（红线 7：不删、不绕过，必须更新并说明）

R2 改变了两个 cache 测试的语义，已更新并通过：

| 测试 | 原来断言 | 现在断言 | 为什么 |
|---|---|---|---|
| `TestMtimeAutoInvalidation/memory_file_change` | 改 MEMORY.md → system prompt 变且含新内容 | 改 MEMORY.md → **system prompt 字节不变**，且**注入的 memory 消息**含新内容 | memory 已不是静态前缀的一部分，「改了就得变」这个断言与 R2 目标直接冲突 |
| `TestNewFileCreationInvalidatesCache/new_memory_file` | 新建 MEMORY.md → prompt 含新内容 | 同上 | 同上 |

两处都保留了原测试的**另一半价值**（mtime 机制仍被 `sourceFilesChangedLocked()` 断言检测到；AGENT.md/SOUL.md 两个 case 原样保留），
只是把 memory 的断言从「system prompt 里出现」改成「memory 消息里出现 + system prompt 必须不变」——
后者恰恰是 R2 的核心不变量，比原断言更强。

新增 helper `assertMemoryMessageContains(t, cb, want)`。

### 4.2 全量 `go test ./pkg/agent/` 结果

```
--- FAIL: TestBuiltinSkillFileContentChange
--- FAIL: TestGlobalSkillFileContentChange
--- FAIL: TestProcessMessage_BtwCommandRunsWithoutPersistingHistory
--- FAIL: TestProcessMessage_DoesNotLeakReasoningContentInToolFeedback
--- FAIL: TestProcessMessage_FallbackUsesActiveProviderWhenCandidateNotRegistered
--- FAIL: TestProcessMessage_FallbackUsesPerCandidateProvider
--- FAIL: TestProcessMessage_ModelRoutingUsesLightProvider
--- FAIL: TestProcessMessage_PublishesReasoningContentToReasoningChannel
--- FAIL: TestProcessMessage_SwitchModelRoutesSubsequentRequestsToSelectedProvider
```

**这 9 个失败全部是预存在（pre-existing），不是本轮引入**。取证方式：
把 `context.go` / `pipeline_llm.go` 还原成开工 baseline（md5 `80454407` / `166eeb07`）、移走本轮新增文件，
单独跑这 9 个测试 → **9 个全部同样 FAIL**（`tmp/cacheopt2_test_baseline.log`），随后再把本轮文件还原回来。
失败内容也与本轮无关（`TestProcessMessage_*` 是 "The model returned an empty response"，即 fake provider 行为；
两个 Skill 测试依赖 skills 目录/全局配置的 cwd 假设）。

---

## 5. 部署建议（给 Coordinator）与回滚

### 5.1 构建

```bash
cd /data/data/com.termux/files/home/reef_server/.reef/workspace/picoclaw
GOPROXY=https://goproxy.cn,direct GOFLAGS=-mod=mod \
  go build -o "$PREFIX/tmp/reef-cacheopt2" ./cmd/reef      # exit 0
```

> ⚠️ **与 spec 的唯一偏离**：spec 写的是 `-o /tmp/reef-cacheopt2`，但本机 `/tmp` 是 `drwxrwx--x shell shell`，
> 当前用户写不进去（上一轮 R1 也是同样的结论）。产物改落 `$PREFIX/tmp/reef-cacheopt2`
> （**50,509,296 B**，可执行）。本轮未替换生产二进制。

### 5.2 部署后如何用日志判定 B 生效（三条 grep）

```bash
# ① system prompt 长度应显著下降（237,427 → ≈73,549）
grep -o "system_prompt_len=[0-9]*" logs/reef_*.log | tail -5

# ② 静态前缀哈希 & history 哈希
grep "System prompt built" logs/reef_*.log | grep -o "static_sha8=[0-9a-f]*" | tail -5
grep "Prompt prefix hashes" logs/reef_*.log | tail -3

# ③ 实际发出的 system 内容哈希（Debug 级 "LLM request"）
grep "LLM request" logs/reef_*.log | grep -o "system_prompt_sha8=[0-9a-f]*" | tail -5
```

**核心判据（务必按这个顺序验）**：

1. 部署后第 1 轮：`static_sha8=X`（新值，与历史任何值都不同 —— B 改了 system 内容，**必然一次性全 miss，这是预期**）
2. **往 MEMORY.md 追加一段内容**，等下一轮：
   - `static_sha8` **仍然是 X** ← **这条不变就是 B 成功的唯一硬证据**
   - `system_prompt_len` 也不变
   - 而 `Prompt prefix hashes` 里注入的 memory 消息内容变了（`history_sha8` 会变，因为它算的是 history，不含末尾 memory）
3. 同一轮 `tokenBreakdown` 里 `api_cache_hit_rate` 应仍 ≥95%（改造前写记忆后下一轮会掉到 ~20%）

> 判别 a 与 b：`static_sha8` 变 = 静态前缀被改（坏）；只有 memory 消息变 = 正常。

### 5.3 回滚

把 `pkg/agent/context.go` 顶部的 `var memoryInSystemPrompt = false` 改成 `true`，重新编译即可回到 R1 行为
（原 `context.memory` PromptPart 代码块完整保留在开关内，未删一行）。回滚后 `[MEMORY_CONTEXT]` 消息不再注入，
`stripMemoryMessages` 变成无害的空操作。

---

## 6. 未做 / 风险

| # | 项 | 说明 |
|---|---|---|
| 1 | **未替换生产二进制、未重启** | 红线守住：md5 `424bd533…` 前后一致，PID 16674 未变。新代码需另行走部署流程 |
| 2 | **部署后第一轮必然全 miss** | system prompt 内容变了，缓存前缀失效。这是一次性成本，第二轮起恢复 |
| 3 | **memory 语义位置变化** | 从「system 提供的记忆」变成「user 说的记忆」，模型权重可能不同。建议部署后观察 2–3 轮是否出现记忆使用异常（spec §六.2） |
| 4 | **连续两条 user 消息** | memory 消息 + current user 消息相邻。DeepSeek/OpenAI 均支持；但若接 Anthropic 且该轮无 history，需确认其对连续 user 的处理（Anthropic 会把同角色消息合并，语义等价） |
| 5 | `memoryInSystemPrompt` 是 `var` 不是 `const` | 纯为让 B4 回滚单测能在进程内跑两个分支；生产代码从不写它。若评审要求必须是 `const`，改回 `const` 后 B4 只能靠 `go build -tags` 变体覆盖 |
| 6 | 9 个预存在测试失败 | 见 §4.2，已用 baseline 复跑取证，未修（不属本轮范围，且修它们会扩大改动面） |
| 7 | `history_sha8` 的粒度 | 它算的是 sanitize 之后的 history，**不含**末尾注入的 memory。所以「写记忆」只会让 memory 消息自己变，`history_sha8` 不变 —— 这正是期望行为，但也意味着**不要**用 `history_sha8` 判断记忆是否更新，要看 memory 消息内容 |

---

## 7. 交付清单

| 交付物 | 状态 |
|---|---|
| `pkg/agent/hashutil.go`（新） | ✅ `shortHash` + `shortHashMessages` |
| `pkg/agent/pipeline_llm.go` | ✅ `system_prompt_sha8` 落 "LLM request" |
| `pkg/agent/context.go` | ✅ 开关 + `static_sha8` + `history_sha8` + memory 注入 + `stripMemoryMessages` |
| `pkg/agent/context_memory_inject_test.go`（新） | ✅ 6 用例全 PASS（覆盖 A + B2–B6） |
| `pkg/agent/context_cache_test.go` | ✅ 2 处语义更新 + helper（§4.1） |
| 构建产物 | ✅ `$PREFIX/tmp/reef-cacheopt2`（50,509,296 B，`./cmd/reef` exit 0） |
| `tmp/cacheopt2_progress.txt` | ✅ 块0/块A/块B/块C |
| `gofmt -l`（本轮 5 个文件） | ✅ 全空 |

**红线自查**：生产二进制 md5 未变 ✅｜server 未重启 ✅｜`.security.yml` 未改 ✅｜`memory.go` 截断逻辑未动（md5 `307aea1e` 不变）✅｜`prompt.go` 未动（md5 `3dfcb401` 不变）✅｜`m7v2/`、Makefile、go.mod 零写入 ✅｜未删除任何既有测试 ✅

REEF_CACHEOPT2_AB_OK
