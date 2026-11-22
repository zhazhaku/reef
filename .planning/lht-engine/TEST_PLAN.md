# LHT 长程任务引擎 — 整体测试验证方案（v1.0）

> 生成时间：2026-08-05 02:15
> 依据：openspec `changes/lht-engine`（终验 8.0/10）+ GSD `.planning/lht-engine/ROADMAP.md` + 实际代码核实
> 目标：在**真实集群环境**下，覆盖 LHT 长程任务全部能力（自动分析/拆分/计划执行/三方评审/修复/防死循环/暂停恢复/崩溃恢复/插入重规划/预算硬上限/能力审批/通知），并通过 **client 调用 + UI 查看** 双通道验证整体闭环。

---

## 0. 当前基线评估（2026-08-05 02:08 已核实）

| 项 | 状态 | 证据 |
|----|------|------|
| Server 运行 | ✅ | PID 13026，admin :8081，ws :9999，token `5d331bfb...` |
| 在线 client | ✅ | 6 个：5×coder(exec,go,bash,github) + 1×reviewer(summarize,exec,github) |
| LHT 源码 | ✅ | `pkg/reef/lht/` 30 文件，单测 301 函数全绿，v3.0.0 tag |
| LHT 编译进二进制 | ✅ | `strings reef | grep -c api/v2/lht` = 11 |
| UI 静态文件 | ✅ | `/ui/lht.html` 200、`/ui/lht.js` 200；app.js 路由含 `'/lht': 'lht'` |
| **LHT REST API 挂载** | ❌ **404** | `GET /api/v2/lht/` → 404；`server.go:279-280` 只注册 admin+ui，**未调用 `lht.APIHandler.RegisterRoutes`** |
| **引擎 SSE EventHook 接入** | ❌ **未接入** | `engine.EventHook` 定义了但 server 未设置 → `lht_state` 事件不会发布到 `/api/v2/events` |
| **三角色 client 在线** | ❌ **无** | 无 lht-gen / lht-eval / lht-rev，无法真正执行子任务/评估/评审 |
| **/lht 命令路由** | ⚠️ 待验证 | 命令族在 `cmd_lht.go`，需确认已注册到命令路由 |

> ⚠️ **结论**：内存级单测/E2E（`lht_e2e_test.go` 11 项）全部通过，但**线上集成缺口 3 项**（API 挂载、EventHook 接入、三角色拉起）导致 UI 不可用、无法创建真实任务。测试方案 **Phase 0 必须先闭合这些缺口**，否则后续 Phase 全部无法执行。

---

## 1. 测试目标与能力覆盖矩阵

LHT 长程任务能力 → 对应测试用例（详见 §3）：

| 能力域 | 能力点 | 用例 | 验证通道 |
|--------|--------|------|----------|
| **分析** | GROUNDING 对齐问答（生成问题/回答问题/轮次上限） | TC-01, TC-08 | API / UI |
| **拆分** | PLANNING DAG 生成（阶段拆分/依赖/版本）+ 预算建议书 | TC-02, TC-03 | API / UI |
| **计划执行** | 子任务经 scheduler 调度到 client（lht-gen）执行 | TC-04, TC-15 | client 日志 / UI 流 |
| **评审** | EVALUATING 评估 + REVIEWING 三方评审 + FINAL_APPROVAL 终审 | TC-05, TC-06 | UI 评审面板 |
| **修复** | FAIL → 修复 → 重评估循环，N=3 上限 | TC-07 | UI / 日志 |
| **防死循环** | 停滞检测 K=3 / 策略切换 M=2 / 修复限次 N=3 | TC-08, TC-09 | 引擎日志 |
| **暂停恢复** | PAUSED（PreviousState 锚点）→ 恢复 | TC-10 | API / UI |
| **升级求助** | ESCALATED（EscalatedFrom 锚点）→ 人工处理恢复/终止 | TC-11 | API / UI |
| **崩溃恢复** | checkpoint 落盘 + 重启引擎续跑 | TC-12 | 文件 / 重启 |
| **插入重规划** | Insert → plan_version++ → 回 PLANNING 重规划 | TC-13 | API / UI |
| **预算硬上限** | Budget.IsExhausted → 暂停/升级 | TC-14 | API |
| **并发** | 多 Goal 同时运行互不干扰 | TC-16 | API list |
| **命令族** | /lht 17 子命令 + 短别名（仅 /lht 前缀）+ reef lht CLI | TC-17, TC-18 | feishu / CLI |
| **REST API** | list/detail/logs/pause/resume/stop/escalate/approve/reject/insert/reply | TC-19 | curl |
| **UI** | 列表页/详情页三栏/SSE 实时流/控制按钮/能力审批 | TC-20, TC-21 | 浏览器 |
| **能力审批** | L1 白名单 13 技能 + 三角色豁免；L2 需确认 | TC-22 | UI / 日志 |
| **通知** | Notifier 回调（创建/计划/批准/升级/完成/终止） | TC-23 | 日志/通道 |

---

## 2. Phase 0 — 环境与集成基线（阻塞项，必须先完成）

### 0.1 修复后端集成缺口（改代码 + 重编译部署）
| # | 缺口 | 修复动作 | 验收 |
|---|------|----------|------|
| I-1 | LHT API 未挂载 | 在 `server.go`（约 L280 后）创建 `lht.NewAPIHandler(engine, store, notifier, eventBus)` 并 `RegisterRoutes(adminMux)`（注意与 ui.go 共用 mux，`/api/v2/events` 已存在） | `GET /api/v2/lht/` 返回服务信息 JSON |
| I-2 | EventHook 未接入 | 引擎构造后设置 `engine.EventHook = func(evt, goalID, data){ eventBus.Publish(...) }`，将 `lht_state` 转发到 `/api/v2/events` SSE | SSE 收到 `lht_state` 事件 |
| I-3 | 引擎实例与 store 未初始化 | server 启动时创建 `lht.NewStore(workspace/longhorizon)` + `lht.NewEngine(cfg, store, notifier)` 并持有引用（供 API/命令使用） | `/lht new` 可创建任务 |
| I-4 | /lht 命令路由注册 | 确认 `cmd_lht.go` 命令族注册进内置命令表 | feishu 发 `/lht help` 有响应 |

> 修复规模估算：≤80 行改动，集中在 `pkg/reef/server/server.go` + `pkg/reef/lht/api.go`（暴露构造器）。重编译 `CGO_ENABLED=0 GOOS=android GOARCH=arm64 go build -ldflags="-s -w" -o /root/reef_server/reef ./cmd/reef/` → `restart_reef.sh` 重启。

### 0.2 启动三角色 client
复用 `/root/reef_c{N}` 配置模板（REEF_HOME=/root/reef_c{N}/.reef），启动 3 个新 client：

```bash
# lht-gen（生成者/执行子任务）
REEF_HOME=/root/reef_c6/.reef nohup /root/reef_server/reef client \
  --server ws://127.0.0.1:9999/ws --token 5d331bfbfba129a01b8e6c8944730e56 \
  --role lht-gen --skills go,bash,exec,github --capacity 2 --model deepseek-v4-pro \
  > /root/reef_c6/client.log 2>&1 &

# lht-eval（评估者）
REEF_HOME=/root/reef_c7/.reef nohup /root/reef_server/reef client \
  --server ws://127.0.0.1:9999/ws --token 5d331bfbfba129a01b8e6c8944730e56 \
  --role lht-eval --skills go,bash,exec --capacity 1 --model deepseek-v4-pro \
  > /root/reef_c7/client.log 2>&1 &

# lht-rev（评审者）
REEF_HOME=/root/reef_c8/.reef nohup /root/reef_server/reef client \
  --server ws://127.0.0.1:9999/ws --token 5d331bfbfba129a01b8e6c8944730e56 \
  --role lht-rev --skills summarize,exec --capacity 1 --model deepseek-v4-pro \
  > /root/reef_c8/client.log 2>&1 &
```
> 若 c6-c8 目录不存在：`mkdir -p /root/reef_c{6,7,8}/.reef && cp /root/reef_c1/.reef/config.json /root/reef_c1/.reef/.security.yml /root/reef_c{6,7,8}/.reef/`

### 0.3 基线 smoke（Gate — 全部通过才进入 Phase 1）
- [ ] `curl http://127.0.0.1:8081/admin/status` → connected_clients ≥ 9（5 coder + reviewer + gen + eval + rev）
- [ ] `curl http://127.0.0.1:8081/api/v2/lht/` → 200 JSON（含路由表）
- [ ] `curl http://127.0.0.1:8081/ui/lht.html` → 200
- [ ] 浏览器打开 `http://localhost:8081/ui/#/lht` → 渲染"长程任务"列表页（空列表即可，不再跳首页）
- [ ] feishu 发 `/lht help` → 返回命令帮助

---

## 3. 能力测试用例明细（Phase 1-4）

### 3.1 Phase 1 — 核心生命周期（一条完整链路，主验证）

**TC-01 创建任务 + GROUNDING 自动分析**
- 前置：Phase 0 全通过
- 操作：`POST /api/v2/lht/new` `{"title":"用 Go 写一个最小 HTTP 服务","scope":"单文件 main.go，支持 /health 返回 ok","channel":"feishu","chat_id":"oc_64e1c09c..."}`（或 feishu `/lht new ...`）
- 验证点：Goal 进入 GROUNDING；引擎生成对齐问题（≤3 个）；UI 详情页状态徽标=GROUNDING；SSE 收到 `lht_state`
- 通过标准：状态机 GROUNDING，问题列表非空，SSE 事件到达

**TC-02 回答对齐 → PLANNING 拆分**
- 操作：`POST /api/v2/lht/{id}/reply` 逐条回答问题
- 验证点：回答完进入 PLANNING；plan.json 生成，含 DAG 阶段拆分（如 research→code→test→doc）、plan_version、预算建议书（max_rounds/max_tokens/max_duration）
- 通过标准：plan.json 存在、DAG 依赖正确、`go test ./pkg/reef/lht -run TestBuildPlan` 语义对齐

**TC-03 WAIT_APPROVAL 审批门**
- 操作：UI 详情页查看预算建议书 → 点「批准」
- 验证点：批准→ EXECUTING；若「驳回」→ 回 PLANNING 重规划（plan_version++）
- 通过标准：状态迁移正确，通知到达（"计划已批准，开始执行"）

**TC-04 EXECUTING 计划执行（调 client）**
- 操作：观察执行（子任务被调度到 lht-gen client）
- 验证点：engine 通过 executor 提交子任务 → scheduler 匹配到 client-xxx(lht-gen) → 子任务结果回传；UI 中间实时执行流出现工具调用卡片；`/root/reef_c6/client.log` 有任务执行记录
- 通过标准：子任务全部执行完毕，工件落盘 `workspace/longhorizon/{goal_id}/artifacts/`

**TC-05 EVALUATING 评估**
- 操作：自动进入评估
- 验证点：子任务交给 lht-eval，依据 must_haves/rubric 输出 `{verdict, issues, score}`；PASS 进入 REVIEWING，FAIL 进入修复循环（见 TC-07）
- 通过标准：评估记录写入 `review/`，verdict 合法

**TC-06 REVIEWING + FINAL_APPROVAL**
- 操作：lht-rev 三方评审 → 终审
- 验证点：评审记录含 review_round/reviewer/verdict/issues/score；终审批准 → COMPLETED；UI 右侧评审面板可见
- 通过标准：Goal 状态 COMPLETED，`state.json` 落盘，UI 状态徽标=完成✅

### 3.2 Phase 2 — 异常与恢复路径（每条独立跑）

**TC-07 修复循环（N=3 上限）**
- 操作：构造子任务使 lht-eval 首次 FAIL（如给出含 bug 的代码任务）
- 验证点：FAIL → 回 EXECUTING 修复 → 重评估；`repair_count` 递增且 REVIEWING 打回不重置；达到 N=3 后**不再同策略修复**，转策略切换
- 通过标准：修复轮次计数正确，超限行为符合 spec（不无限循环）

**TC-08 防死循环 — 停滞检测 K=3**
- 操作：配置 `lht.stall_k=3`，制造连续 3 轮无实质进展
- 验证点：第 K 轮触发停滞信号 → ESCALATED + 求助报告（GenerateHelpReport）
- 通过标准：ESCALATED 状态 + 通知含 GoalID/状态/停滞摘要

**TC-09 防死循环 — 策略切换 M=2**
- 操作：让修复轮次耗尽且需切换策略（strategy_switch_count 递增）
- 验证点：M=2 超限后升级求助而非无限切换
- 通过标准：进入 ESCALATED 或 ABORTED，日志有策略切换计数

**TC-10 暂停/恢复/终止**
- 操作：EXECUTING 中 `POST /api/v2/lht/{id}/pause` → 观察 → `resume`
- 验证点：PAUSED 时 PreviousState 锚点正确（state.json 有 previous_state）；resume 回到暂停前状态；`stop` → ABORTED
- 通过标准：三种状态迁移 + 锚点落盘均正确

**TC-11 ESCALATED 升级求助 + 人工恢复**
- 操作：触发 ESCALATED（如注入停滞）→ 查看求助报告 → `POST /api/v2/lht/{id}/resume`（带 EscalatedFrom）
- 验证点：恢复回 EscalatedFrom 状态（默认 GROUNDING，可指定 EXECUTING/EVALUATING/REVIEWING）；也可 stop → ABORTED
- 通过标准：锚点恢复正确

**TC-12 崩溃恢复**
- 操作：EXECUTING 中途 `kill -9` server → 重启（restart_reef.sh）→ 恢复引擎
- 验证点：从 `state.json`/`checkpoints/` 恢复，继续未完成任务（非从头）；日志/工件不丢
- 通过标准：重启后任务从断点续跑（或按设计回 GROUNDING/PLANNING 且不重复已完成子任务）

**TC-13 插入新需求 → 重规划**
- 操作：EXECUTING 中 `POST /api/v2/lht/{id}/insert` `{"requirement":"增加 /metrics 端点"}`
- 验证点：plan=nil + plan_version++ → 回 PLANNING → 重规划 → WAIT_APPROVAL 待确认；通知"已插入新需求「…」，开始重新规划（plan v{n}）"
- 通过标准：plan_version 递增、状态回 PLANNING、UI 提示重规划

**TC-14 预算硬上限**
- 操作：配置小预算（如 max_rounds=2）或注入 used_* 逼近上限
- 验证点：Budget.IsExhausted → 暂停/升级/终止（按配置）
- 通过标准：预算耗尽行为符合 spec

**TC-16 多任务并发**
- 操作：并行创建 3 个 Goal（不同 scope）
- 验证点：3 个任务独立推进，互不串状态/串文件；`GET /api/v2/lht/list` 返回 3 条；UI 列表 3 张卡片
- 通过标准：并发隔离正确，无数据竞争（日志无 panic）

### 3.3 Phase 3 — 接口层验证（真实调用）

**TC-17 /lht 命令族（feishu 通道）**
- 覆盖 17 子命令：new/list/status/logs/pause/resume/stop/escalate/approve/reject/insert/reply/help + 短别名（ok/暂停/恢复/终止/插入 等，**仅 /lht 前缀生效**）
- 验证点：每个命令的响应格式正确、状态机影响正确、`/lht ok` 不误触发（P2-01 回归）
- 通过标准：命令表逐条通过

**TC-18 reef lht CLI**
- 操作：`reef lht list / status / resume / wake / gc`
- 验证点：CLI 与 server 数据一致
- 通过标准：list 输出与 `GET /api/v2/lht/list` 一致

**TC-19 REST API 全端点**
- 覆盖：`GET /api/v2/lht/`、`/list`、`/{id}`、`/{id}/logs?page=&size=`（分页钳制 max 200）、`POST /{id}/{pause|resume|stop|escalate|approve|reject|insert|reply}`
- 验证点：每个端点 2xx、错误参数 4xx、日志分页正确
- 通过标准：curl 逐条通过（可在 lht 包内 `go test -run TestAPI` 已覆盖 + 线上 curl 抽查）

**TC-20 UI 列表页 + 详情页**
- 操作：浏览器打开 `/#/lht` → 点任务卡片进 `/#/lht/:goalID`
- 验证点：列表卡片（标题/状态徽标/进度/最后更新）；详情三栏（左步骤列表✅▶❌⏳、中实时执行流 SSE、右评审+工件）+ 顶部状态条（阶段/进度/预算）+ 底部控制区
- 通过标准：全部元素渲染、SSE 实时更新无刷新

**TC-21 UI 控制操作 + 能力审批**
- 操作：详情页点暂停/恢复/终止/插入/批准/驳回；回答引擎提问
- 验证点：控制操作与 REST API 行为一致；SSE 状态即时变化
- 通过标准：UI 操作全部生效

**TC-22 能力审批门**
- 操作：L1 白名单技能（13 技能 + 三角色）直接执行；非白名单技能/插件 → L2 待确认
- 验证点：审批记录 + UI 可审批
- 通过标准：L1 免审、L2 留痕待确认

**TC-23 通知链路**
- 操作：跑一次完整生命周期，检查 notifier 回调
- 验证点：OnTaskCreated/PlanReady/Approved/Escalated/Completed/Aborted 各事件触发，nil 安全 + panic 容错
- 通过标准：事件序列完整

### 3.4 回归与稳定性

**TC-24 全量回归**
- `go test ./pkg/reef/lht/ -count=1`（301 函数全绿）
- `go vet ./pkg/reef/lht/` + `go build ./...` 零警告
- 关键 E2E `-count=3` 稳定性抽查（TestE2EFullLifecycleHappyPath / TestE2EPauseResumeCycle）

---

## 4. 执行流程与分工

```
Phase 0（集成修复+环境，1-2h）→ Gate 通过
   ↓
Phase 1（TC-01..06 主链路，30-60min）
   ↓
Phase 2（TC-07..16 异常恢复，并行 2-3 client 执行）
   ↓
Phase 3（TC-17..23 接口层，UI 手动 + API 脚本）
   ↓
Phase 4（TC-24 回归 + 汇总报告）
```

| 阶段 | 执行方 | 产出 |
|------|--------|------|
| Phase 0 修复 | Hermes 派发 coder client（或直接改） | 代码 diff + 新二进制 + 部署 |
| Phase 0.2 拉起三角色 | Hermes（shell） | 3 个新 client 在线 |
| Phase 1-2 | 派发 lht-gen 执行真实任务 + Hermes 监控 | 任务日志 + state.json 快照 |
| Phase 3 | Hermes curl + 用户浏览器 | API 测试记录 + UI 截图 |
| Phase 4 | Hermes | `TEST_REPORT.md`（覆盖矩阵/通过率/遗留） |

## 5. 验收标准（整体）

1. **能力覆盖**：§1 矩阵 17 个能力点 100% 有对应用例且执行通过
2. **闭环验证**：至少 1 条完整链路（创建→分析→拆分→执行→评估→评审→完成）全程经 **client 调度** 完成 + **UI 全程可见**
3. **异常路径**：暂停/恢复、升级求助、崩溃恢复、修复超限、插入重规划 5 类异常全部验证
4. **稳定性**：核心 E2E 3 次连续通过；全量 301 单测无回归
5. **产出物**：`TEST_REPORT.md` 含每用例的实测结果、证据（日志/截图/JSON）、遗留问题清单

## 6. 风险与回滚

| 风险 | 影响 | 缓解 |
|------|------|------|
| Phase 0 集成修复引入回归 | 高 | 修复后先跑全量单测 + 基线 smoke 再进 Phase 1；保留旧二进制 `reef.bak.3.0.0` |
| 三角色 client 不稳定（历史上偶发断连） | 中 | executor evalWithRetry(maxEvalRetries=2) 兜底；监控 heartbeat |
| 真实 LLM 执行耗时不可控 | 中 | 每用例设超时；用最小 scope（单文件任务）控制时长 |
| UI 手动操作不可自动化 | 低 | 用浏览器截图留档；核心操作优先走 REST 自动化 |
