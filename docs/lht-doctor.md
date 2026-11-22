# LHT Doctor — Read-Only Health Check

## 简介

`lht doctor` 是 LHT Engine 的只读健康检查工具。它检查存储完整性、任务文件、状态合法性、API 端点连通性和 SSE 事件推送链路的健康状态。

**重要特性**：doctor 不修改任何文件或状态，不自动修复问题。

## 用法

### 消息通道（`/lht` 命令）

```
/lht doctor
/lht d            # 短别名
```

### CLI 命令

```
reef lht doctor --dir <path> --base-url <url>
```

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `--dir` | `workspace/longhorizon` | LHT 存储目录 |
| `--base-url` | `""` (跳过 HTTP 检查) | Admin API 地址，如 `http://127.0.0.1:8081` |

## 检查项清单

| 检查项 | 类型 | 说明 |
|--------|------|------|
| `storage-root` | 文件系统 | BasePath 存在、是目录、可读 |
| `task-scan` | 信息 | 扫描有效任务目录数量 |
| `files` | 逐任务 | 检查 goal.json / plan.json / state.json / budget.json 存在、可读、合法 JSON、可反序列化 |
| `state` | 逐任务 | state.json 的 State 字段是否合法枚举 |
| `id` | 逐任务 | goal.json 的 GoalID 与目录名是否一致 |
| `api-routes` | 信息 | 列出 10 个预期 REST 端点 |
| `api-smoke` | HTTP (可选) | GET /list → 200，详情/日志冒烟，POST 7 个 action 用不存在的 goal_id 期望 404 |
| `sse-subscribe` | SSE (可选) | 连接 `/api/v2/events`，读取首行 `event: stats_update` |
| `event-hook` | 引擎 (可选) | 检查 Engine.EventHook 是否已接线 |

## 输出示例

```
LHT Doctor Report — 2026-08-06T14:30:00Z
Base: workspace/longhorizon

✅ - [ok] storage-root: readable directory: workspace/longhorizon
ℹ️ - [info] task-scan: 3 valid task directory(ies) found
✅ - [ok] files: task g-001: all 4 files present and valid
✅ - [ok] state: task g-001: State=WAIT_APPROVAL valid
✅ - [ok] id: task g-001: GoalID matches directory name
✅ - [ok] files: task g-002: all 4 files present and valid
⚠️ - [warn] state: task g-002: state.json has invalid State="INVALID" (not in AllStates)
❌ - [fail] files: task g-003: missing plan.json (no such file)
ℹ️ - [info] api-routes: 10 expected endpoints (see api-smoke for liveness)
✅ - [ok] api-smoke: GET /list OK; GET /{id} OK; GET /{id}/logs OK; 7 POST smoke (expect 404) OK
✅ - [ok] sse-subscribe: SSE connected, stats_update event received
✅ - [ok] event-hook: lht_state push pipeline wired (EventHook set)

⚠️ 1 warning(s) — system degraded but operational.
```

## POST 冒烟说明

API 冒烟检查中，所有 POST action（pause/resume/stop/insert/approve/reject/reply）使用不存在的 goal_id（格式 `doctor-smoke-<timestamp>`）发送。期望返回 **404 Not Found**，证明路由分发链路正常且不会修改真实任务。

**绝不向真实任务发送 POST 请求。**
