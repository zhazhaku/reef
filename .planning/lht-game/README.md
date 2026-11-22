# 星海远征（Star Sea Expedition）· 单机星际探索小游戏

独立单机 Web 游戏：纯前端 HTML+CSS+JS，**零构建、零依赖、无网络请求**，浏览器 `file://` 直接打开即玩。

**Phase 3 已交付**：完整 UI 交互层（可交互星图 + 状态面板 + 升级面板 + 日志区）、localStorage 自动存档、存档导出/导入，**打开 `index.html` 即可玩完整循环**。

## 文件结构

| 文件 | 职责 |
|------|------|
| `index.html` | 单页应用主界面（按序引入 game.css → data.js → game.js → ui.js） |
| `game.css` | 深色星空主题 + 星图/面板/按钮/日志样式 |
| `data.js` | 静态数据：资源/星区模板/随机事件/升级项/飞船初始状态 |
| `game.js` | 核心逻辑：seed 星图生成 + 玩法闭环 + 存档序列化（**逻辑层，Phase 3 未改动**） |
| `ui.js` | **UI 交互层（Phase 3 新增）**：DOM 渲染、事件绑定、localStorage 存档、导出/导入、纯函数 |
| `game.test.js` | 单元测试（Node 内置 test runner：`node --test`，**40 个测试**） |

## 运行测试

```bash
cd .planning/lht-game
node --check data.js && node --check game.js && node --check ui.js   # 语法检查
node --test game.test.js                        # 40 个单元测试（26 玩法 + 14 UI 层）
```

## 如何游玩

打开 `index.html`（浏览器双击或 `file://` 直接访问），按以下路径完成一轮完整远征：

1. **输入种子**（可选）：顶部「种子」输入框填写任意字符串（留空使用固定默认种子 `star-sea-expedition`）。同一种子 + 同一操作序列 → 完全相同的星图与事件，保证可复现。
2. **点击「🚀 开始远征」**：生成确定性星图，进入初始星区。左侧状态面板显示燃料/船体/货舱/声望/已探索/探测器等级。
3. **点击「🚀 出发远征」**：消耗 5 燃料从母港出发，进入当前解锁星区，星图上的母港（🏠）变为可航行的起点。
4. **点击星图上的星点**：航行到目标星点（按距离消耗燃料，50% 概率触发随机事件）。星点颜色区分类型：
   - ◆ 绿 = 资源星（可探索/采集）
   - ▲ 黄 = 遗迹星（科技点 + 钛）
   - ! 红 = 危险星（船体损失但可缴获战利品）
   - · 灰 = 虚空（无发现）
   - 白圈 = 当前位置；绿色描边 = 已发现矿脉
5. **点击「🔭 探索」**：扫描当前星点，产生发现记录（`state.discovered`），富集矿脉会标记。
6. **点击「🧺 采集」**：采集资源入货舱（`iron/titanium/helium3` 计入货舱容量；超出部分丢弃并提示）。
7. **点击「🏠 返航结算」**：消耗 5 燃料返回母港，按「2 + 已探索星点数」结算声望，生成结算报告（发现数/访问数/携带资源）。
8. **「🔧 升级」面板**：利用采集到的资源升级 5 项飞船部件（船体/引擎/货舱/探测器/燃料舱），逐级提升能力后再次出发挑战更高难度星区。

> 界面操作路径：输入种子 → 开始远征 → 出发 → 点星点航行 → 探索 → 采集 → 返航结算 → 升级 → 再次远征。

### 存档功能

| 功能 | 操作 | 说明 |
|------|------|------|
| 自动存档 | 每次关键操作后 | 自动写入 `localStorage`（key = `starSeaExpeditionSave`） |
| 手动存档 | 底栏「💾 存档」 | 立即保存当前进度 |
| 读档 | 底栏「📂 读档」 | 从 localStorage 恢复上次存档（页面加载时也会自动恢复） |
| 导出 | 底栏「⬇ 导出」 | 下载 `.json` 存档文件并复制 JSON 到剪贴板 |
| 导入 | 底栏「⬆ 导入」 | 粘贴 JSON 恢复存档（与 `Game.serialize/deserialize` 兼容） |
| 新游戏 | 顶部「🔄 新游戏」 | 清除存档并用默认种子重新开始 |

## 环境兼容

`game.js` / `data.js` / `ui.js` 均使用 IIFE + `typeof module` 判断，同时支持：

- **浏览器**：挂载全局变量 `window.GAME_DATA` / `window.Game` / `window.GameUI`
- **Node.js**：`module.exports`（供 `node --test` 与验证脚本加载）

## 核心 API（game.js）

- `Game.createUniverse(seed)`：确定性 seed 星图（同 seed 结果 JSON 完全一致）
- `Game.newGame(seed)`：返回 `{ universe, state }`，state 为玩法接口输入
- `Game.serialize(state)` / `Game.deserialize(json)`：存档序列化（向后兼容，缺省字段自动补齐）
- 玩法接口（返回 `{ state, events, log }`，state 原地修改）：
  - `startExpedition(state)`：从母港出发
  - `travel(state, pointId)`：向指定星点航行
  - `explore(state, pointId)`：探索当前星点（产出发现记录）
  - `collect(state, pointId)`：采集资源（受货舱容量限制）
  - `returnHome(state)`：返航结算
  - `upgrade(state, upgradeId)`：升级飞船部件

## UI 交互层（ui.js，Phase 3）

- `GameUI.GameApp`：DOM 应用类，`new GameApp().init(document.getElementById('app'))` 启动。
- **纯函数**（Node 可测，无 DOM 依赖）：
  - `pointTypeLabel/pointTypeClass/pointTypeIcon`：星点类型 → 中文/class/图标
  - `cargoUsedOf(state)`：货舱已用量（仅实体资源）
  - `upgradeCost(upgrade, level)`：升级成本查询（满级返回 null）
  - `sectorById(state, id)` / `pointById(state, id)`：星区/星点查找
  - `fuelCostPreview(state, point)`：航行油耗预览（含 engine 折扣）
  - `renderStarMapHTML(sector, opts)`：星图 HTML 生成（纯字符串）
  - `eventsToLines/logToLines/settlementLines`：接口返回 → 中文可读行
  - `saveToStorage/loadFromStorage/clearStorage`：localStorage 存档工具
  - `exportStateJson/importStateJson`：存档导出/导入
  - `makeSeed()`：固定默认种子（确定性）

### 确定性设计

- 星图生成、玩法逻辑与 UI 层**均不使用 `Math.random()` / `Date.now()`**。
- 玩法随机由 `state.rngState`（可序列化 uint32）驱动，经 `Game.nextRand(state)` 推进。
- 默认种子为固定常量 `star-sea-expedition`，不引入环境随机。
- 同一 seed + 同一操作序列 → 两次完整流程结果 JSON 完全一致。

## 数值规则

### 航行油耗

| 项目 | 规则 |
|------|------|
| 出发（startExpedition） | 固定 5 燃料 |
| 返航（returnHome） | 固定 5 燃料 |
| 航行（travel） | `base = max(1, round(距离/10))`，距离 = 母港/当前星点到目标的欧氏距离 |
| engine 升级 | 每级油耗 **-10%**（`factor = max(0.5, 1 - 0.1×level)`，最终 `ceil(base × factor)`），**最低 50%** |
| 事件 | 每次航行 **50%** 概率触发随机事件（来自 data.js events 库） |

### 升级加成（cost 见 data.js `upgrades[].costByLevel`）

| 升级项 | 每级加成 |
|--------|----------|
| `hull` 船体加固 | `hullMax +20`（当前 hull 保持不变） |
| `engine` 曲速引擎 | 油耗 -10%（最低 50%） |
| `cargo` 货舱扩容 | `cargoCap +10` |
| `scanner` 深空探测器 | `scannerLevel +1`（资源产量 +15%/级，富集矿脉概率提升） |
| `fuel_tank` 燃料舱扩容 | `fuelCap +20`，燃料同步 `+20` |

### 探索产出（explore 写入 `state.discovered`，collect 入账）

| 星点类型 | 产出 |
|----------|------|
| `resource` | 按星区 `resourceWeights` 加权产出实体资源 2-5（scanner 加成）；`buildPointTypeWeights(tpl, scannerLevel)` 回填实际探测等级判定「富集」矿脉 |
| `ruin` | 科技点 3-6 + 钛 1-3 |
| `danger` | 船体损失 5-12，缴获战利品 2-5 |
| `empty` | 无发现 |

### 货舱与结算

- 货舱只统计实体资源 `iron / titanium / helium3`；`tech`（科技点）不占货舱。
- `collect` 超出货舱容量部分丢弃并返回 `CARGO_FULL` 提示（`dropped > 0`）。
- `returnHome` 声望结算：`2 + 已探索星点数`，并写入 `state.lastExpedition` 结算报告。

## 状态字段（GameState）

Phase 2 新增：`currentPoint`、`discovered`、`expedition`、`rngState`、`tick`、`lastExpedition`、`universe`（自包含星图引用）。
旧存档（Phase 1 无这些字段）通过 `deserialize` 自动补齐默认值（`null` / `{}` / `[]` / `0`）。
