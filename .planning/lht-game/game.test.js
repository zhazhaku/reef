/* 星海远征 - game.test.js
 * Phase 2 核心玩法闭环单元测试（Node 内置 test runner：node --test）
 *
 * 运行方式：node --test game.test.js  或  cd .planning/lht-game && node --test
 *
 * 测试依赖固定的确定性 seed："phase2-test-seed"（星图覆盖 resource/ruin/danger/empty 全类型）
 * 所有断言不使用 Math.random / Date.now，保证可复现。
 */
'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');

const Game = require('./game.js');
const DATA = require('./data.js');

/* ==================================================================
 * 测试辅助
 * ================================================================== */

const TEST_SEED = 'phase2-test-seed';
const HOME = { x: 50, y: 50 }; // 母港坐标（与实现约定一致）

function newGame(seed) {
  const g = Game.newGame(seed || TEST_SEED);
  g.start = Game.startExpedition(g.state);
  return g;
}

/** 构造未出发的全新游戏（用于测试非远征前提）。 */
function freshGame(seed) {
  return Game.newGame(seed || TEST_SEED);
}

/** 在星图中按类型找第一个星点。 */
function findPoint(type) {
  const u = Game.createUniverse(TEST_SEED);
  for (const s of u.sectors) {
    for (const p of s.points) {
      if (p.type === type) return p;
    }
  }
  return null;
}

/** 从母港出发并旅行到指定星点。 */
function travelTo(state, pointId) {
  const r = Game.startExpedition(state);
  const t = Game.travel(state, pointId);
  return { start: r, travel: t };
}

/** 给测试状态灌入大量资源（用于升级测试）。 */
function giveResources(state) {
  state.inventory.iron = 999;
  state.inventory.titanium = 999;
  state.inventory.helium3 = 999;
  state.inventory.tech = 999;
  state.inventory.reputation = 999;
}

/** 计算两个坐标点间的欧氏距离（四舍五入）。 */
function dist(a, b) {
  return Math.round(Math.sqrt((a.x - b.x) ** 2 + (a.y - b.y) ** 2));
}

/* ==================================================================
 * a) startExpedition
 * ================================================================== */

test('startExpedition 开启远征并消耗出发燃料', () => {
  const g = freshGame();
  const before = g.state.ship.fuel;
  const r = Game.startExpedition(g.state);

  assert.equal(r.state, g.state, '返回的 state 应为同一对象（原地修改）');
  assert.equal(g.state.expedition.active, true, 'expedition.active === true');
  assert.equal(g.state.expedition.sectorId, g.state.currentSector);
  assert.equal(g.state.expedition.startedAt, 0, '确定性：不引入时间戳');
  assert.equal(before - g.state.ship.fuel, 5, '出发消耗 5 燃料');
  assert.ok(g.state.log.length > 0, '写入了日志');
  assert.equal(g.state.currentPoint, null, '出发后仍在母港（currentPoint=null）');
});

test('startExpedition 燃料不足时拒绝出发', () => {
  const g = freshGame();
  g.state.ship.fuel = 2; // 小于出发成本 5
  const before = JSON.stringify(g.state);
  const r = Game.startExpedition(g.state);

  assert.equal(g.state.expedition, null, '不应开启远征');
  assert.ok(Array.isArray(r.events) && r.events.length > 0, '应返回拒绝事件');
  assert.equal(g.state.ship.fuel, 2, '不消耗燃料');
  assert.equal(JSON.stringify(g.state), before, '状态不变');
});

/* ==================================================================
 * b) travel 燃料不足
 * ================================================================== */

test('travel 燃料不足时拒绝航行且状态不变', () => {
  const g = newGame();
  Game.startExpedition(g.state);
  const point = findPoint('ruin'); // RUN-MID-01 (11,28)
  g.state.ship.fuel = 1;

  const before = JSON.stringify(g.state);
  const r = Game.travel(g.state, point.id);

  assert.equal(JSON.stringify(g.state), before, '拒绝时状态完全不变');
  assert.equal(g.state.currentPoint, null, '未移动');
  assert.ok(!g.state.visitedPoints.includes(point.id), '未标记访问');
  assert.ok(r.events.some(e => e.blocked), '返回明确拒绝事件（blocked=true）');
});

/* ==================================================================
 * c) travel 燃料消耗 + 到达标记
 * ================================================================== */

test('travel 按距离消耗燃料并标记访问', () => {
  const g = newGame();
  Game.startExpedition(g.state);
  const point = findPoint('ruin'); // RUN-MID-01 (11,28)，距母港 45
  const d = dist(HOME, { x: point.x, y: point.y });
  const expected = Math.max(1, Math.round(d / 10)); // 油耗规则：round(d/10)

  const fuelBefore = g.state.ship.fuel;
  Game.travel(g.state, point.id);

  assert.equal(g.state.ship.fuel, fuelBefore - expected, `油耗 ${fuelBefore} -> ${g.state.ship.fuel}，期望 ${expected}`);
  assert.equal(g.state.currentPoint, point.id, 'currentPoint 更新');
  assert.ok(g.state.visitedPoints.includes(point.id), 'visitedPoints 包含目标');
});

test('travel 在非远征状态时拒绝', () => {
  const g = freshGame();
  const r = Game.travel(g.state, findPoint('ruin').id);
  assert.equal(g.state.currentPoint, null, '不移动');
  assert.ok(r.events.some(e => e.blocked), '返回拒绝事件');
});

/* ==================================================================
 * d) travel 随机事件（确定性 + effects 应用）
 * ================================================================== */

test('travel 触发随机事件时 effects 正确应用', () => {
  const g = newGame();
  Game.startExpedition(g.state);

  // 找一个 rngState 初始值，使 nextRand() < 0.5（必然触发事件判定）
  let trigger = 1;
  while (Game.mulberry32(trigger)() >= 0.5) trigger++;
  g.state.rngState = trigger;

  const point = findPoint('ruin');
  const before = { fuel: g.state.ship.fuel, hull: g.state.ship.hull };
  const r = Game.travel(g.state, point.id);

  assert.ok(r.events.length >= 1, '应触发随机事件');
  const ev = r.events[0];
  assert.ok(ev.id && ev.name && ev.type, '事件含 id/name/type');
  assert.ok(DATA.events.some(e => e.id === ev.id), '事件来自 data.js 事件库');

  // effects 应用：若事件影响 fuel，则 fuel 变化 = -油耗 + effects.fuel
  if (typeof ev.effects.fuel === 'number') {
    const d = dist(HOME, { x: point.x, y: point.y });
    const cost = Math.max(1, Math.round(d / 10));
    assert.equal(g.state.ship.fuel, Math.max(0, Math.min(g.state.ship.fuelCap, before.fuel - cost + ev.effects.fuel)));
  }
  if (typeof ev.effects.hull === 'number') {
    assert.equal(g.state.ship.hull, Math.max(0, Math.min(g.state.ship.hullMax, before.hull + ev.effects.hull)));
  }
  // 事件写入日志
  assert.ok(g.state.log.some(l => l.type === 'event'), '事件已写入日志');
});

test('travel 事件确定性：同 seed 同 rngState 两次结果一致', () => {
  const make = () => {
    const g = newGame();
    Game.startExpedition(g.state);
    g.state.rngState = 12345;
    Game.travel(g.state, findPoint('ruin').id);
    return g.state;
  };
  const s1 = make();
  const s2 = make();
  assert.equal(JSON.stringify(s1), JSON.stringify(s2), '两次 travel 结果完全一致');
});

/* ==================================================================
 * e) explore 按星点类型产出
 * ================================================================== */

test('explore resource 星点产生资源（发现记录）', () => {
  const g = newGame();
  Game.startExpedition(g.state);
  const point = findPoint('resource'); // RES-MID-02
  Game.travel(g.state, point.id);

  const r = Game.explore(g.state, point.id);

  assert.ok(r.events.some(e => e.id === 'DISCOVERY'), '返回发现事件，实际 ' + r.events.map(e => e.id).join(','));
  const disc = g.state.discovered[point.id];
  assert.ok(disc && Array.isArray(disc.discoveries) && disc.discoveries.length > 0, 'discovered 记录发现');
  const totalDisc = disc.discoveries.reduce((s, d) => s + (d.quantity || 0), 0);
  assert.ok(totalDisc > 0, '发现资源总量 > 0');
  assert.equal(disc.collected, false, '发现后未采集状态');
});

test('explore empty 星点默认无发现', () => {
  // empty 星点不在首星区，手动放置 currentPoint 到 empty 星点（模拟已到达）
  const g = newGame();
  Game.startExpedition(g.state);
  const empty = findPoint('empty'); // EMT-STA-02
  // 移动到 empty 所在星区（unlock 第二个星区）
  const u = Game.createUniverse(TEST_SEED);
  g.state.unlockedSectors.push(u.sectors[1].id);
  g.state.currentSector = u.sectors[1].id;
  g.state.currentPoint = empty.id;

  const invBefore = JSON.stringify(g.state.inventory);
  const r = Game.explore(g.state, empty.id);
  assert.ok(JSON.stringify(g.state.inventory) === invBefore, 'empty 星点不产出资源');
});

test('explore ruin 星点产出科技点', () => {
  const g = newGame();
  Game.startExpedition(g.state);
  const point = findPoint('ruin');
  Game.travel(g.state, point.id);

  Game.explore(g.state, point.id);
  const disc = g.state.discovered[point.id];
  const techGained = disc.discoveries.reduce((sum, d) => sum + (d.tech || 0), 0);
  assert.ok(techGained > 0, 'ruin 星点产出科技点，实际 ' + techGained);
});

test('explore danger 星点造成船体损失并可能获得战利品', () => {
  const g = newGame();
  Game.startExpedition(g.state);
  const point = findPoint('danger'); // DNG-MID-05
  const hullBefore = g.state.ship.hull;
  Game.travel(g.state, point.id);
  Game.explore(g.state, point.id);

  assert.ok(g.state.ship.hull < hullBefore, 'danger 星点造成船体损失');
});

/* ==================================================================
 * f) collect 货舱容量限制
 * ================================================================== */

test('collect 超过货舱容量时部分拒绝并丢弃超出部分', () => {
  const g = newGame();
  Game.startExpedition(g.state);
  const point = findPoint('resource');
  Game.travel(g.state, point.id);
  const r = Game.explore(g.state, point.id);

  // 先探明发现数量，再把剩余容量设成小于发现量
  const disc = g.state.discovered[point.id];
  const discoveredTotal = disc.discoveries.reduce((s, d) => s + (d.quantity || 0), 0);
  assert.ok(discoveredTotal > 0, '前置条件：有发现');

  const cargoCap = g.state.ship.cargoCap;
  const room = Math.max(0, discoveredTotal - 1); // 故意少 1 格
  // 货舱已用空间由 inventory 动态计算，把货舱填到只剩 room 空间
  g.state.inventory.iron = Math.max(0, cargoCap - room);

  const beforeTotal = g.state.inventory.iron + g.state.inventory.titanium + g.state.inventory.helium3;
  const cr = Game.collect(g.state, point.id);
  const afterTotal = g.state.inventory.iron + g.state.inventory.titanium + g.state.inventory.helium3;

  assert.equal(afterTotal - beforeTotal, room, '只能收取容量允许的数量');
  assert.ok(g.state.ship.cargoUsed <= cargoCap, 'cargoUsed 不超过容量');
  assert.ok(cr.events.some(e => e.dropped && e.dropped > 0), '返回丢弃提示（dropped>0）');
});

test('collect 已采集过的星点拒绝重复采集', () => {
  const g = newGame();
  Game.startExpedition(g.state);
  const point = findPoint('resource');
  Game.travel(g.state, point.id);
  Game.explore(g.state, point.id);
  Game.collect(g.state, point.id);

  const before = JSON.stringify(g.state.inventory);
  const r = Game.collect(g.state, point.id);
  assert.equal(JSON.stringify(g.state.inventory), before, '重复采集不增加资源');
  assert.ok(r.events.some(e => e.blocked), '返回拒绝事件');
});

/* ==================================================================
 * g) returnHome 结算
 * ================================================================== */

test('returnHome 结束远征并结算声望', () => {
  const g = newGame();
  Game.startExpedition(g.state);
  const p1 = findPoint('resource');
  Game.travel(g.state, p1.id);
  Game.explore(g.state, p1.id);
  Game.collect(g.state, p1.id);
  const p2 = findPoint('ruin');
  Game.travel(g.state, p2.id);
  Game.explore(g.state, p2.id);
  Game.collect(g.state, p2.id);

  const repBefore = g.state.inventory.reputation;
  const r = Game.returnHome(g.state);

  assert.equal(g.state.expedition, null, 'expedition.active 结束（expedition 重置为 null）');
  assert.equal(g.state.currentPoint, null, '回到母港');
  assert.ok(g.state.inventory.reputation > repBefore, '声望增加，实际 ' + (g.state.inventory.reputation - repBefore));
  assert.ok(g.state.lastExpedition, '保存本次远征结算报告');
  assert.ok(g.state.lastExpedition.discoveries >= 2, '结算报告含发现次数');
});

test('returnHome 在非远征状态返回拒绝', () => {
  const g = freshGame();
  const before = JSON.stringify(g.state);
  const r = Game.returnHome(g.state);
  assert.equal(JSON.stringify(g.state), before, '状态不变');
  assert.ok(r.events.some(e => e.blocked), '返回拒绝事件');
});

/* ==================================================================
 * h) upgrade 升级系统
 * ================================================================== */

test('upgrade 满级时拒绝', () => {
  const g = newGame();
  giveResources(g.state);
  const up = DATA.upgrades.find(u => u.id === 'hull');
  // 手动升到满级
  g.state.upgrades.hull = up.maxLevel;
  const r = Game.upgrade(g.state, 'hull');
  assert.ok(r.events.some(e => e.blocked && e.reason === 'max_level'), '满级返回 max_level 拒绝');
});

test('upgrade 资源不足时拒绝', () => {
  const g = newGame(); // 资源全 0
  const r = Game.upgrade(g.state, 'hull');
  assert.ok(r.events.some(e => e.blocked), '资源不足返回拒绝事件');
  assert.equal(g.state.upgrades.hull || 0, 0, '等级不变');
});

test('upgrade hull 增加 hullMax', () => {
  const g = newGame();
  giveResources(g.state);
  const before = g.state.ship.hullMax;
  Game.upgrade(g.state, 'hull');
  assert.equal(g.state.ship.hullMax, before + 20, 'hullMax += 20');
  assert.equal(g.state.upgrades.hull, 1);
});

test('upgrade engine 降低 travel 油耗', () => {
  const g = newGame();
  giveResources(g.state);
  const far = findPoint('ruin'); // 需取远处点验证等级差异
  // 使用最远点 RUN-MID-08 (10,90)：距母港 57，base=6
  const farPoint = { id: 'RUN-MID-08', x: 10, y: 90 };

  // level 0 油耗
  Game.startExpedition(g.state);
  const fuel0 = g.state.ship.fuel;
  Game.travel(g.state, farPoint.id);
  const cost0 = fuel0 - g.state.ship.fuel;

  // 重新开局升满 engine
  const g2 = newGame();
  giveResources(g2.state);
  for (let i = 0; i < DATA.upgrades.find(u => u.id === 'engine').maxLevel; i++) {
    Game.upgrade(g2.state, 'engine');
  }
  Game.startExpedition(g2.state);
  const fuel5 = g2.state.ship.fuel;
  Game.travel(g2.state, farPoint.id);
  const cost5 = fuel5 - g2.state.ship.fuel;

  assert.equal(g2.state.upgrades.engine, 5, 'engine 满级');
  assert.ok(cost5 < cost0, `满级油耗(${cost5}) 应低于 0 级油耗(${cost0})`);
  assert.equal(cost5, 3, '满级油耗应为 3（ceil(6*0.5)=3），实际 ' + cost5);
});

test('upgrade cargo 增加 cargoCap', () => {
  const g = newGame();
  giveResources(g.state);
  const before = g.state.ship.cargoCap;
  Game.upgrade(g.state, 'cargo');
  assert.equal(g.state.ship.cargoCap, before + 10, 'cargoCap += 10');
});

test('upgrade scanner 提升 scannerLevel', () => {
  const g = newGame();
  giveResources(g.state);
  const before = g.state.ship.scannerLevel;
  Game.upgrade(g.state, 'scanner');
  assert.equal(g.state.ship.scannerLevel, before + 1, 'scannerLevel +1');
});

test('upgrade fuel_tank 增加 fuelCap 并补燃料', () => {
  const g = newGame();
  giveResources(g.state);
  const capBefore = g.state.ship.fuelCap;
  const fuelBefore = g.state.ship.fuel;
  Game.upgrade(g.state, 'fuel_tank');
  assert.equal(g.state.ship.fuelCap, capBefore + 20, 'fuelCap += 20');
  assert.equal(g.state.ship.fuel, fuelBefore + 20, '燃料同步 +20');
});

/* ==================================================================
 * i) 序列化兼容
 * ================================================================== */

test('serialize → deserialize 往返一致', () => {
  const g = newGame();
  Game.startExpedition(g.state);
  Game.travel(g.state, findPoint('resource').id);
  Game.explore(g.state, findPoint('resource').id);

  const json = Game.serialize(g.state);
  const loaded = Game.deserialize(json);
  assert.equal(JSON.stringify(loaded), JSON.stringify(g.state), '往返一致');
});

test('旧存档（缺 Phase 2 字段）能加载并补默认值', () => {
  // 模拟 Phase 1 存档：无 expedition/currentPoint/discovered/rngState/tick
  const oldSave = {
    seed: TEST_SEED,
    createdAt: 0,
    ship: { hull: 100, fuelCap: 60, cargoCap: 30, scannerLevel: 1, fuel: 60, hullMax: 100, cargoUsed: 0 },
    inventory: { iron: 0, titanium: 0, helium3: 0, tech: 0, reputation: 0 },
    currentSector: 'mid-ruins',
    unlockedSectors: ['mid-ruins'],
    visitedPoints: [],
    upgrades: {},
    log: []
  };
  const loaded = Game.deserialize(JSON.stringify(oldSave));
  assert.equal(loaded.expedition, null, 'expedition 补默认 null');
  assert.equal(loaded.currentPoint, null, 'currentPoint 补默认 null');
  assert.deepEqual(loaded.discovered, {}, 'discovered 补默认 {}');
  assert.equal(typeof loaded.rngState, 'number', 'rngState 补默认数字种子');
  assert.equal(loaded.tick, 0, 'tick 补默认 0');
  assert.ok(loaded.lastExpedition === undefined || loaded.lastExpedition === null, 'lastExpedition 可缺省');
  // 补齐后仍可正常开始新玩法
  const r = Game.startExpedition(loaded);
  assert.equal(r.state.expedition.active, true, '旧存档补齐后玩法可用');
});

/* ==================================================================
 * j) 确定性完整流程
 * ================================================================== */

test('同 seed 两次完整玩法流程结果完全一致', () => {
  const play = () => {
    const g = newGame();
    const points = [findPoint('resource').id, findPoint('ruin').id, findPoint('danger').id];
    Game.startExpedition(g.state);
    for (const pid of points) {
      const t = Game.travel(g.state, pid);
      Game.explore(g.state, pid);
      Game.collect(g.state, pid);
    }
    Game.returnHome(g.state);
    return JSON.stringify(g.state);
  };
  const a = play();
  const b = play();
  assert.equal(a, b, '两次完整流程结果完全一致');
});

test('完整闭环可玩性：newGame 到 returnHome 全流程不抛异常', () => {
  const g = freshGame();
  // 充足燃料跑全图（冒烟测试）；fuelCap 需同步提升，避免正燃料事件被 clamp 到上限造成异常
  g.state.ship.fuelCap = 1000;
  g.state.ship.fuel = 1000;
  Game.startExpedition(g.state);
  for (const s of g.state.universe.sectors) {
    for (const p of s.points) {
      Game.travel(g.state, p.id);
      Game.explore(g.state, p.id);
      Game.collect(g.state, p.id);
    }
  }
  const r = Game.returnHome(g.state);
  assert.equal(g.state.expedition, null, '远征已结束（或已被强制返航）');
  assert.ok(g.state.lastExpedition || r.events.some(e => e.blocked), '有结算报告或合理拒绝');
});

/* ==================================================================
 * Phase 3 —— UI 交互层纯函数测试（ui.js）
 * 运行：node --test game.test.js
 * ================================================================== */

const UI = require('./ui.js');

test('UI 模块导出完整（Phase 3 交互层 API）', () => {
  const required = [
    'pointTypeLabel', 'pointTypeClass', 'pointTypeIcon', 'resourceName',
    'cargoUsedOf', 'upgradeCost', 'sectorById', 'pointById',
    'fuelCostPreview', 'renderStarMapHTML', 'eventsToLines', 'logToLines',
    'settlementLines', 'makeSeed', 'exportStateJson', 'importStateJson',
    'saveToStorage', 'loadFromStorage', 'clearStorage', 'GameApp'
  ];
  for (const key of required) {
    assert.ok(UI[key] !== undefined, `UI 应导出 ${key}`);
  }
  assert.equal(typeof UI.GameApp, 'function', 'GameApp 为构造函数');
});

test('UI 星点类型标签/图标/class 映射', () => {
  assert.equal(UI.pointTypeLabel('resource'), '资源');
  assert.equal(UI.pointTypeLabel('ruin'), '遗迹');
  assert.equal(UI.pointTypeLabel('danger'), '危险');
  assert.equal(UI.pointTypeLabel('empty'), '虚空');
  assert.equal(UI.pointTypeLabel('weird'), '未知');
  assert.equal(UI.pointTypeClass('resource'), 'type-resource');
  assert.equal(UI.pointTypeClass('ruin'), 'type-ruin');
  assert.equal(UI.pointTypeClass('danger'), 'type-danger');
  assert.equal(UI.pointTypeClass('empty'), 'type-empty');
  assert.ok(UI.pointTypeIcon('resource'), '图标非空');
});

test('UI 资源中文名映射', () => {
  assert.equal(UI.resourceName('iron'), '铁');
  assert.equal(UI.resourceName('titanium'), '钛');
  assert.equal(UI.resourceName('helium3'), '氦-3');
  assert.equal(UI.resourceName('tech'), '科技点');
  assert.equal(UI.resourceName('reputation'), '声望');
  assert.equal(UI.resourceName('unknown-res'), 'unknown-res');
});

test('UI 货舱已用量只统计实体资源', () => {
  const st = Game.newGame('ui-cargo-test').state;
  st.inventory.iron = 10;
  st.inventory.titanium = 3;
  st.inventory.helium3 = 0;
  st.inventory.tech = 999; // 科技点不占货舱
  assert.equal(UI.cargoUsedOf(st), 13);
  assert.equal(UI.cargoUsedOf(null), 0);
});

test('UI 升级成本查询与满级判定', () => {
  const hull = DATA.upgrades.find(u => u.id === 'hull');
  assert.deepEqual(UI.upgradeCost(hull, 0), { iron: 15, titanium: 2 });
  assert.deepEqual(UI.upgradeCost(hull, 2), { iron: 40, titanium: 10 });
  assert.equal(UI.upgradeCost(hull, hull.maxLevel), null, '满级返回 null');
  assert.equal(UI.upgradeCost(null, 0), null);
});

test('UI 星区/星点查找', () => {
  const st = Game.newGame('ui-find-test').state;
  const sector = UI.sectorById(st, st.currentSector);
  assert.ok(sector, '应能找到当前星区');
  assert.ok(sector.points && sector.points.length > 0, '星区含星点');
  const first = sector.points[0];
  const found = UI.pointById(st, first.id);
  assert.equal(found.point.id, first.id);
  assert.equal(found.sector.id, st.currentSector);
  assert.equal(UI.sectorById(st, 'nope'), null);
  assert.equal(UI.pointById(st, 'nope'), null);
});

test('UI 航行油耗预览与 engine 升级联动', () => {
  const st = Game.newGame('ui-fuel-preview').state;
  const sector = UI.sectorById(st, st.currentSector);
  const target = sector.points[0];
  const p0 = UI.fuelCostPreview(st, target);
  assert.ok(p0 && p0.distance > 0, '距离为正');
  assert.ok(p0.fuel >= 1, '油耗至少 1');
  // 升级 engine 后油耗应下降
  st.upgrades.engine = 2;
  const p2 = UI.fuelCostPreview(st, target);
  assert.ok(p2.fuel <= p0.fuel, 'engine 升级后油耗不增加');
});

test('UI 星图 HTML 生成包含母港与全部星点', () => {
  const st = Game.newGame('ui-map-html').state;
  const sector = UI.sectorById(st, st.currentSector);
  const html = UI.renderStarMapHTML(sector, { currentPointId: null, visited: [], discovered: {} });
  assert.ok(html.includes('star-home'), '包含母港');
  for (const p of sector.points) {
    assert.ok(html.includes('data-point-id="' + p.id + '"'), '包含星点 ' + p.id);
    assert.ok(html.includes(UI.pointTypeClass(p.type)), '包含类型 class ' + p.type);
  }
  // 当前位置标记
  const currentId = sector.points[0].id;
  const html2 = UI.renderStarMapHTML(sector, { currentPointId: currentId, visited: [currentId], discovered: {} });
  assert.ok(html2.includes('current'), '当前点带 current class');
  assert.ok(html2.includes('visited'), '访问过带 visited class');
});

test('UI 事件/日志转中文可读行', () => {
  const lines = UI.eventsToLines([
    { id: 'BLOCKED', type: 'bad', name: '操作被拒绝', description: '燃料不足' },
    { id: 'COLLECTED', type: 'good', name: '采集完成', description: '采集获得资源', dropped: 2 }
  ]);
  assert.equal(lines.length, 2);
  assert.equal(lines[0].cls, 'log-bad');
  assert.ok(lines[0].text.includes('操作被拒绝') && lines[0].text.includes('燃料不足'));
  assert.ok(lines[1].text.includes('丢弃 2 单位'), '货舱不足提示含丢弃数量');
  const logLines = UI.logToLines([
    { at: 'expedition', tick: 3, type: 'event', message: '遭遇「星际海盗」' }
  ]);
  assert.equal(logLines[0].cls, 'log-event');
  assert.ok(logLines[0].text.includes('第 3 回合') && logLines[0].text.includes('星际海盗'));
  assert.equal(UI.eventsToLines([]).length, 0);
  assert.equal(UI.logToLines(null).length, 0);
});

test('UI 结算报告格式化', () => {
  const lines = UI.settlementLines({
    sectorId: 'mid-ruins',
    discoveries: 2,
    visited: 3,
    reputationGained: 4,
    inventory: { iron: 0, titanium: 5, reputation: 4 }
  });
  assert.ok(lines.length >= 2, '至少两行');
  assert.ok(lines.some(l => l.text.includes('发现 2 处')));
  assert.ok(lines.some(l => l.text.includes('钛 x5')), '包含携带资源');
  assert.equal(UI.settlementLines(null).length, 0);
});

test('UI 默认种子固定且确定（不使用 Math.random）', () => {
  const a = UI.makeSeed();
  const b = UI.makeSeed();
  assert.equal(a, b, '默认种子固定');
  assert.equal(UI.DEFAULT_SEED, 'star-sea-expedition');
  assert.equal(a, UI.DEFAULT_SEED);
});

test('UI 存档导出/导入与 Game 序列化兼容', () => {
  const st = Game.newGame('ui-export-import').state;
  Game.startExpedition(st);
  const json = UI.exportStateJson(st);
  assert.equal(typeof json, 'string');
  const restored = UI.importStateJson(json);
  assert.ok(restored, '导入成功');
  assert.equal(restored.ship.fuel, st.ship.fuel);
  assert.equal(restored.expedition.active, true);
  assert.equal(restored.universe.sectors.length, st.universe.sectors.length);
  assert.equal(UI.importStateJson('not json'), null, '非法 JSON 返回 null');
  assert.equal(UI.importStateJson(null), null);
});

test('UI localStorage 自动存档/读档/清档（mock 存储）', () => {
  const store = new Map();
  globalThis.localStorage = {
    getItem: k => (store.has(k) ? store.get(k) : null),
    setItem: (k, v) => store.set(k, String(v)),
    removeItem: k => store.delete(k)
  };
  try {
    const st = Game.newGame('ui-storage').state;
    assert.equal(UI.saveToStorage(st), true, '保存成功');
    assert.ok(store.has(UI.SAVE_KEY), '写入 localStorage key');
    const loaded = UI.loadFromStorage();
    assert.ok(loaded, '读档成功');
    assert.equal(loaded.ship.fuel, st.ship.fuel);
    // 无存档时返回 null
    globalThis.localStorage.removeItem(UI.SAVE_KEY);
    assert.equal(UI.loadFromStorage(), null);
    // 清档
    UI.saveToStorage(st);
    UI.clearStorage();
    assert.equal(store.has(UI.SAVE_KEY), false, '清档后 key 不存在');
  } finally {
    delete globalThis.localStorage;
  }
});

test('UI 完整交互闭环：newGame → 出发 → 航行 → 探索 → 采集 → 返航（via GameApp.act 逻辑）', () => {
  // 模拟 GameApp 的 act 统一执行路径（不使用 DOM，验证接口串联）
  const st = Game.newGame('ui-full-loop').state;
  const run = fn => { const out = fn(st); return out; };

  const l0 = run(s => Game.startExpedition(s));
  assert.ok(l0.events.every(e => !e.blocked), '出发成功');
  const sector = UI.sectorById(st, st.currentSector);
  const target = sector.points[0];
  const t1 = run(s => Game.travel(s, target.id));
  assert.ok(t1.events.every(e => !e.blocked), '航行成功');
  assert.equal(st.currentPoint, target.id);
  const e1 = run(s => Game.explore(s, st.currentPoint));
  const c1 = run(s => Game.collect(s, st.currentPoint));
  assert.ok(!c1.events.some(e => e.blocked && e.reason === 'nothing_to_collect'), '采集不被无理由拒绝');
  const r1 = run(s => Game.returnHome(s));
  assert.ok(r1.events.some(e => e.id === 'RETURN'), '返航结算事件存在');
  assert.ok(st.lastExpedition, '写入结算报告');
  assert.equal(st.expedition, null, '远征结束');
});

/* ==================================================================
 * k) Phase 2 审查 P1 修复回归测试
 * ================================================================== */

test('P1-1 explore danger 船体归零时强制返航（forced）', () => {
  const g = freshGame();
  Game.startExpedition(g.state);
  const dng = findPoint('danger'); // DNG-MID-05 (12,8) 在当前星区
  Game.travel(g.state, dng.id);
  g.state.ship.hull = 3; // 低船体，danger 扣血后必然归零
  const fuelBefore = g.state.ship.fuel;
  const r = Game.explore(g.state, dng.id);

  assert.equal(g.state.ship.hull, 0, '船体归零');
  assert.equal(g.state.expedition, null, '强制返航结束远征');
  assert.equal(g.state.currentPoint, null, '回到母港');
  assert.ok(g.state.lastExpedition, '写入结算报告');
  assert.equal(g.state.ship.fuel, fuelBefore, 'forced 返航不消耗返航燃料');
  assert.ok(r.events.some(e => e.id === 'RETURN' && e.forced === true), 'RETURN 事件标记 forced 紧急返航');
  const logMsgs = g.state.log.map(l => l.message);
  assert.ok(logMsgs.some(m => m.includes('船体损毁')), '日志包含紧急返航记录');
});

test('P1-2 travel 拒绝前往未解锁星区（不耗油、不移动）', () => {
  const g = freshGame();
  const u = g.state.universe;
  const curSector = u.sectors[0];
  const otherSector = u.sectors.find(s => s.id !== curSector.id); // 未解锁
  const lockedPoint = otherSector.points[0];
  Game.startExpedition(g.state);
  const fuelBefore = g.state.ship.fuel;
  const before = JSON.stringify(g.state);
  const r = Game.travel(g.state, lockedPoint.id);

  assert.ok(r.events.some(e => e.blocked && e.reason === 'locked_sector'), '返回 locked_sector 拒绝事件');
  assert.equal(JSON.stringify(g.state), before, '状态完全不变');
  assert.equal(g.state.currentPoint, null, '未移动');
  assert.equal(g.state.ship.fuel, fuelBefore, '不消耗燃料');
});

test('P1-2 travel 允许在已解锁星区内航行及跨已解锁星区', () => {
  const g = freshGame();
  const u = g.state.universe;
  const curSector = u.sectors[0];
  const otherSector = u.sectors[1];
  // 合法解锁第二个星区
  g.state.unlockedSectors.push(otherSector.id);
  Game.startExpedition(g.state);

  // 同星区内正常
  const local = curSector.points[0];
  const r1 = Game.travel(g.state, local.id);
  assert.ok(!r1.events.some(e => e.blocked), '同星区 travel 正常');
  assert.equal(g.state.currentPoint, local.id);

  // 跨已解锁星区正常
  const cross = otherSector.points[0];
  const r2 = Game.travel(g.state, cross.id);
  assert.ok(!r2.events.some(e => e.blocked), '跨已解锁星区 travel 正常');
  assert.equal(g.state.currentPoint, cross.id);
});

test('P1-3 returnHome 结算按本次新增发现数（两次远征不重复计分）', () => {
  const g = freshGame();
  const u = g.state.universe;
  const mid = u.sectors.find(s => s.id === 'mid-ruins');
  const p1 = mid.points.find(p => p.id === 'RES-MID-02');
  const p2 = mid.points.find(p => p.id === 'RES-MID-03');

  // 第一次远征：发现 1 个点（RES-MID-02）
  Game.startExpedition(g.state);
  Game.travel(g.state, p1.id);
  Game.explore(g.state, p1.id);
  Game.collect(g.state, p1.id);
  Game.returnHome(g.state);
  const repAfter1 = g.state.inventory.reputation;
  assert.equal(repAfter1, 2 + 1, '第一次声望 = 2 + 本次新增1');

  // 第二次远征：新增 1 个发现（RES-MID-03）
  Game.startExpedition(g.state);
  Game.travel(g.state, p2.id);
  Game.explore(g.state, p2.id);
  Game.collect(g.state, p2.id);
  Game.returnHome(g.state);
  const repAfter2 = g.state.inventory.reputation;
  assert.equal(repAfter2 - repAfter1, 2 + 1, '第二次声望增量 = 2 + 本次新增1（而非 2 + 累计2）');
  assert.equal(g.state.lastExpedition.discoveries, 1, '报告本次 discoveries=1（而非累计 2）');
  assert.equal(g.state.lastExpedition.visited, 1, '报告本次 visited=1（而非累计 2）');
});
