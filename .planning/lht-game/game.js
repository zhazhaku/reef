/* 星海远征 - game.js
 * 核心逻辑（Phase 1）：seed 化星图生成 + 游戏状态管理 + 存档序列化骨架。
 * 核心逻辑（Phase 2）：核心玩法闭环 —— 远征/航行/探索/采集/返航/升级。
 *
 * 兼容两种加载环境：
 *   - 浏览器：window.Game
 *   - Node.js：module.exports（node --test / 验证脚本可 require）
 *
 * 设计要点：
 *   - createUniverse(seed) 完全确定性：只依赖 mulberry32 + 字符串 hash，
 *     不调用 Math.random / Date.now，同一 seed 生成完全一致的星图。
 *   - 玩法逻辑同样确定性：state.rngState 保存可序列化的 PRNG 状态
 *     （mulberry32 的 a 值），所有随机经 nextRand(state) 推进，与
 *     createUniverse 的星图生成序列相互独立，同 seed 两次完整流程结果一致。
 */
(function (root, factory) {
  var Game = factory(root);
  if (typeof module !== 'undefined' && module.exports) {
    module.exports = Game;           // Node 环境
  } else {
    root.Game = Game;                // 浏览器环境
  }
})(typeof self !== 'undefined' ? self : this, function (root) {
  'use strict';

  var DATA = (typeof module !== 'undefined' && module.exports)
    ? require('./data.js')
    : root.GAME_DATA;

  /* ==================================================================
   * 0. 数值规则常量（见 README 数值规则章节）
   * ================================================================== */

  var BASE_LAUNCH_COST = 5;   // 出发（startExpedition）油耗
  var BASE_RETURN_COST = 5;   // 返航（returnHome）油耗
  var EVENT_CHANCE = 0.5;     // 每次航行触发随机事件概率
  var CARGO_RESOURCES = ['iron', 'titanium', 'helium3']; // 占用货舱的资源
  var HULL_MAX_BONUS = 20;    // hull 升级：hullMax +20
  var CARGO_CAP_BONUS = 10;   // cargo 升级：cargoCap +10
  var FUEL_CAP_BONUS = 20;    // fuel_tank 升级：fuelCap +20
  var ENGINE_FACTOR_STEP = 0.1;  // engine 升级：油耗 -10%/级
  var ENGINE_FACTOR_MIN = 0.5;   // engine 最低油耗比例 50%

  /* ==================================================================
   * 1. 确定性伪随机数工具（纯函数，与运行环境无关）
   * ================================================================== */

  /** 字符串 -> 32 位无符号整数种子（xmur3 风格哈希，确定性强）。 */
  function hashString(str) {
    var h = 1779033703 ^ str.length;
    for (var i = 0; i < str.length; i++) {
      h = Math.imul(h ^ str.charCodeAt(i), 3432918353);
      h = (h << 13) | (h >>> 19);
    }
    h = Math.imul(h ^ (h >>> 16), 2246822507);
    h = Math.imul(h ^ (h >>> 13), 3266489909);
    return (h ^= h >>> 16) >>> 0;
  }

  /** mulberry32 伪随机数生成器，返回 [0,1) 的确定性序列。 */
  function mulberry32(a) {
    return function () {
      a |= 0;
      a = (a + 0x6D2B79F5) | 0;
      var t = Math.imul(a ^ (a >>> 15), 1 | a);
      t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
      return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
    };
  }

  /** 从 state.rngState 推进确定性 PRNG 并返回 [0,1)。 */
  function nextRand(state) {
    var a = (state.rngState + 0x6D2B79F5) | 0;
    state.rngState = a;
    var t = Math.imul(a ^ (a >>> 15), 1 | a);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  }

  /** 按权重表随机选取一个 key（rng 为确定性 PRNG）。 */
  function pickWeighted(rng, weightMap) {
    var total = 0;
    var keys = Object.keys(weightMap);
    for (var i = 0; i < keys.length; i++) total += weightMap[keys[i]];
    var roll = rng() * total;
    var acc = 0;
    for (var j = 0; j < keys.length; j++) {
      acc += weightMap[keys[j]];
      if (roll < acc) return keys[j];
    }
    return keys[keys.length - 1];
  }

  /** 在 [min,max] 闭区间内取确定性整数（均匀分布）。 */
  function randInt(rng, min, max) {
    return min + Math.floor(rng() * (max - min + 1));
  }

  /** 从数组中按 rng 确定性取一个元素。 */
  function pick(rng, arr) {
    return arr[Math.floor(rng() * arr.length)];
  }

  /* ==================================================================
   * 2. seed 化星图生成
   * ================================================================== */

  /** 星点名池（用于确定性命名）。 */
  var POINT_NAME_POOL = [
    '曙光', '晨曦', '磐石', '星环', '幽蓝', '琥珀', '孤峰', '漩涡',
    '航标', '前哨', '灰烬', '新芽', '回声', '赤练', '银针', '曙光Ⅱ'
  ];

  /** 星点 id 前缀映射。 */
  var POINT_TYPE_PREFIX = {
    resource: 'RES',
    ruin:     'RUN',
    danger:   'DNG',
    empty:    'EMT'
  };

  /** 母港虚拟坐标（位于当前解锁星区中心）。 */
  var HOME_POS = { x: 50, y: 50 };

  /**
   * 生成确定性星图。
   * @param {string} seed - 任意字符串种子。
   * @returns {{seed:string, sectors:Array}} 星图对象。
   */
  function createUniverse(seed) {
    seed = String(seed);
    var rng = mulberry32(hashString(seed));

    // 从模板中选 3-4 个星区（数量也由 PRNG 决定，保证确定性）。
    var sectorCount = randInt(rng, 3, DATA.sectors.length);
    var templates = DATA.sectors.slice(); // 模板副本
    var sectors = [];

    for (var s = 0; s < sectorCount; s++) {
      // 未选模板中随机取一个（Fisher-Yates 风格，从尾部 swap 缩小候选池）
      var pool = templates.length;
      var idx = Math.floor(rng() * pool);
      var tpl = templates.splice(idx, 1)[0];

      var pointCount = randInt(rng, tpl.pointCount[0], tpl.pointCount[1]);
      var points = [];
      var used = {};

      for (var p = 0; p < pointCount; p++) {
        // 用 rng 生成整数坐标，避免浮点表示的跨环境差异。
        var x = randInt(rng, 5, 95);
        var y = randInt(rng, 5, 95);
        var key = x + ':' + y;
        // 同坐标重试（最多 20 次，仍冲突则强制偏移，保持确定性）。
        var guard = 0;
        while (used[key] && guard < 20) {
          x = randInt(rng, 5, 95);
          y = randInt(rng, 5, 95);
          key = x + ':' + y;
          guard++;
        }
        used[key] = true;

        // 探测等级会提升发现稀有星点的概率（scannerLevel 由调用方注入）。
        var type = pickWeighted(rng, buildPointTypeWeights(tpl, 1));
        points.push({
          id: POINT_TYPE_PREFIX[type] + '-' + tpl.id.slice(0, 3).toUpperCase() + '-' + String(p + 1).padStart(2, '0'),
          name: pick(rng, POINT_NAME_POOL) + ' ' + (p + 1),
          x: x,
          y: y,
          type: type
        });
      }

      sectors.push({
        id: tpl.id,
        name: tpl.name,
        difficulty: tpl.difficulty,
        description: tpl.description,
        resourceWeights: tpl.resourceWeights,
        points: points
      });
    }

    return {
      seed: seed,
      sectors: sectors
    };
  }

  /** 把模板的 pointTypes 权重表转为 {type:weight} 映射（scannerLevel 加成）。 */
  function buildPointTypeWeights(tpl, scannerLevel) {
    var w = {};
    for (var i = 0; i < tpl.pointTypes.length; i++) {
      var pt = tpl.pointTypes[i];
      // 探测等级提升稀有星点（ruin/危险)权重, 空点降低。
      var bonus = 0;
      if (scannerLevel > 1) {
        if (pt.type === 'ruin' || pt.type === 'danger') bonus = (scannerLevel - 1) * 2;
        if (pt.type === 'empty') bonus = -(scannerLevel - 1) * 2;
      }
      w[pt.type] = Math.max(0, pt.weight + bonus);
    }
    return w;
  }

  /* ==================================================================
   * 3. 游戏状态（GameState）
   * ================================================================== */

  /** 构造一个新的游戏状态（不修改外部数据，深拷贝初始值）。 */
  function createGameState(seed, universe) {
    var ship = {
      hull: DATA.ship.hull,
      fuelCap: DATA.ship.fuelCap,
      cargoCap: DATA.ship.cargoCap,
      scannerLevel: DATA.ship.scannerLevel,
      fuel: DATA.ship.fuelCap,       // 开局燃料 = 燃料上限
      hullMax: DATA.ship.hull,
      cargoUsed: 0
    };
    var inventory = {
      iron: 0,
      titanium: 0,
      helium3: 0,
      tech: 0,
      reputation: 0
    };

    return {
      seed: String(seed),
      createdAt: 0, // 确定性：存档时间由客户端注入，玩法内恒为 0
      ship: ship,
      inventory: inventory,
      currentSector: universe.sectors[0].id,
      currentPoint: null,            // Phase 2：当前所在星点 id（null=母港）
      unlockedSectors: [universe.sectors[0].id],
      visitedPoints: [],             // 已访问星点 id 列表
      discovered: {},                // Phase 2：{pointId: {discoveries, collected}}
      upgrades: {},                  // key=升级项 id, value=当前等级
      expedition: null,              // Phase 2：null 或 {active, startedAt, sectorId, log}
      rngState: hashString(seed),    // Phase 2：确定性玩法随机种子
      tick: 0,                       // Phase 2：确定性操作计数（日志排序用）
      lastExpedition: null,          // Phase 2：最近一次远征结算报告
      universe: universe,            // Phase 2：自包含星图引用（存档含星图，加载不依赖外部）
      log: []                        // 航行日志
    };
  }

  /** 补齐反序列化状态缺失的 Phase 2 字段（向后兼容 Phase 1 存档）。 */
  function normalizeState(state) {
    if (!state) return null;
    if (!state.ship || !state.inventory) return null;
    state.currentPoint = state.currentPoint === undefined ? null : state.currentPoint;
    state.discovered = state.discovered === undefined ? {} : state.discovered;
    state.expedition = state.expedition === undefined ? null : state.expedition;
    state.tick = state.tick === undefined ? 0 : state.tick;
    if (typeof state.rngState !== 'number') {
      state.rngState = hashString(state.seed || '');
    }
    if (!state.universe) {
      // 旧存档无星图引用：用 seed 重建（确定性）
      state.universe = createUniverse(state.seed || '');
    }
    if (!state.currentSector && state.universe && state.universe.sectors.length) {
      state.currentSector = state.universe.sectors[0].id;
    }
    if (!Array.isArray(state.unlockedSectors)) {
      state.unlockedSectors = state.currentSector ? [state.currentSector] : [];
    }
    if (!Array.isArray(state.visitedPoints)) state.visitedPoints = [];
    if (!state.upgrades) state.upgrades = {};
    if (!Array.isArray(state.log)) state.log = [];
    return state;
  }

  /* ==================================================================
   * 4. 内部工具（玩法）
   * ================================================================== */

  /** 写航行日志条目（同时追加到 state.log 与当前远征日志）。 */
  function logEntry(state, type, message, deltas) {
    var entry = { at: 'expedition', tick: state.tick, type: type, message: message };
    if (deltas) entry.deltas = deltas;
    state.log.push(entry);
    if (state.expedition) state.expedition.log.push(entry);
    return entry;
  }

  /** 在星图内按 id 查找星点；返回 {point, sector} 或 null。 */
  function findPointInfo(universe, pointId) {
    if (!universe || !universe.sectors) return null;
    for (var i = 0; i < universe.sectors.length; i++) {
      var sec = universe.sectors[i];
      for (var j = 0; j < sec.points.length; j++) {
        if (sec.points[j].id === pointId) {
          return { point: sec.points[j], sector: sec };
        }
      }
    }
    return null;
  }

  /** 当前星区模板（用于资源权重/星点概率）。 */
  function sectorTemplate(state, sectorId) {
    for (var i = 0; i < DATA.sectors.length; i++) {
      if (DATA.sectors[i].id === sectorId) return DATA.sectors[i];
    }
    return DATA.sectors[0];
  }

  /** travel 油耗规则：base = max(1, round(d/10))，engine 每级 -10%，最低 50%。 */
  function travelFuelCost(state, distance) {
    var base = Math.max(1, Math.round(distance / 10));
    var engineLevel = state.upgrades.engine || 0;
    var factor = Math.max(ENGINE_FACTOR_MIN, 1 - ENGINE_FACTOR_STEP * engineLevel);
    return Math.max(1, Math.ceil(base * factor));
  }

  /** 两坐标欧氏距离（四舍五入为整数）。 */
  function distance(a, b) {
    return Math.round(Math.sqrt((a.x - b.x) * (a.x - b.x) + (a.y - b.y) * (a.y - b.y)));
  }

  /** 用 state 的确定性 rng 从事件库抽取事件。 */
  function rollEvent(state) {
    if (nextRand(state) >= EVENT_CHANCE) return null;
    var idx = Math.floor(nextRand(state) * DATA.events.length);
    return DATA.events[idx];
  }

  /** 应用事件 effects 到 state（fuel/hull/资源，均夹在合法区间）。 */
  function applyEffects(state, effects) {
    var ship = state.ship;
    var inv = state.inventory;
    if (effects.fuel) ship.fuel = Math.max(0, Math.min(ship.fuelCap, ship.fuel + effects.fuel));
    if (effects.hull) ship.hull = Math.max(0, Math.min(ship.hullMax, ship.hull + effects.hull));
    if (effects.iron) inv.iron = Math.max(0, inv.iron + effects.iron);
    if (effects.titanium) inv.titanium = Math.max(0, inv.titanium + effects.titanium);
    if (effects.helium3) inv.helium3 = Math.max(0, inv.helium3 + effects.helium3);
    if (effects.tech) inv.tech = Math.max(0, inv.tech + effects.tech);
    if (effects.reputation) inv.reputation = Math.max(0, inv.reputation + effects.reputation);
  }

  /** 货舱当前已用实体资源总量（iron/titanium/helium3）。 */
  function cargoUsedOf(state) {
    var inv = state.inventory;
    return inv.iron + inv.titanium + inv.helium3;
  }

  /** 升级项 id -> 属性加成名称（README 数值规则引用）。 */
  var UPGRADE_BONUSES = {
    hull:      { type: 'hullMax', value: HULL_MAX_BONUS },
    engine:    { type: 'fuelFactor', value: ENGINE_FACTOR_STEP },
    cargo:     { type: 'cargoCap', value: CARGO_CAP_BONUS },
    scanner:   { type: 'scannerLevel', value: 1 },
    fuel_tank: { type: 'fuelCap', value: FUEL_CAP_BONUS }
  };

  /** 记录拒绝事件（统一返回格式）。 */
  function blockedEvent(reason, message) {
    return { id: 'BLOCKED', type: 'bad', name: '操作被拒绝', description: message, blocked: true, reason: reason };
  }

  /** 统一的玩法返回结构。 */
  function result(state, events, newLog) {
    return { state: state, events: events || [], log: newLog || [] };
  }

  /* ==================================================================
   * 5. 对外 API
   * ================================================================== */

  return {
    // 工具函数（导出便于测试）
    hashString: hashString,
    mulberry32: mulberry32,
    pickWeighted: pickWeighted,
    randInt: randInt,
    nextRand: nextRand,
    travelFuelCost: travelFuelCost,
    distance: distance,

    // 星图 / 状态
    createUniverse: createUniverse,
    createGameState: createGameState,

    /**
     * 初始化新游戏：以 seed 生成星图 + 构建初始状态。
     */
    newGame: function (seed) {
      var universe = createUniverse(seed);
      return {
        universe: universe,
        state: createGameState(String(seed), universe)
      };
    },

    /**
     * 序列化存档（JSON 深拷贝，含星图引用，自包含）。
     */
    serialize: function (state) {
      return JSON.stringify(state);
    },

    /**
     * 反序列化存档；自动补齐缺失字段（向后兼容 Phase 1 存档）。
     * @returns {GameState|null} 非法 JSON 时返回 null。
     */
    deserialize: function (json) {
      try {
        var obj = JSON.parse(json);
        if (!obj || typeof obj !== 'object' || !obj.ship || !obj.inventory) {
          return null;
        }
        return normalizeState(obj);
      } catch (e) {
        return null;
      }
    },

    /* ------------------------------------------------------------------
     * 核心玩法接口（Phase 2）
     * 返回契约：{ state, events, log }
     *   - state  : 原地修改后的同一对象
     *   - events : 本次操作的事件列表（discovery / event / blocked / upgrade 等）
     *   - log    : 本次操作新增的日志条目（同步写入 state.log）
     * ------------------------------------------------------------------ */

    /**
     * 从母港出发，进入当前解锁星区开始远征。
     * 消耗出发燃料 BASE_LAUNCH_COST=5；燃料不足时拒绝出发。
     */
    startExpedition: function (state) {
      if (state.expedition && state.expedition.active) {
        return result(state, [blockedEvent('already_active', '已经在远征中')], []);
      }
      if (state.ship.fuel < BASE_LAUNCH_COST) {
        return result(state, [blockedEvent('no_fuel', '燃料不足以出发（需要 ' + BASE_LAUNCH_COST + '）')], []);
      }
      state.ship.fuel -= BASE_LAUNCH_COST;
      state.tick += 1;
      state.expedition = {
        active: true,
        startedAt: 0,
        sectorId: state.currentSector,
        log: [],
        // 本次远征出发前的已发现/已访问计数（审查 P1-3：返航结算按本次新增）
        snapshot: {
          discovered: Object.keys(state.discovered).length,
          visited: state.visitedPoints.length
        }
      };
      logEntry(state, 'start', '从母港出发，远征开始', { fuel: -BASE_LAUNCH_COST });
      return result(state, [], [state.log[state.log.length - 1]]);
    },

    /**
     * 在当前星区向指定星点航行。
     * 油耗规则：base = max(1, round(距离/10))；engine 每级 -10%，最低 50%。
     * 每次航行 50% 概率触发随机事件；船体 ≤0 时强制返航。
     */
    travel: function (state, pointId) {
      var info = findPointInfo(state.universe, pointId);
      if (!state.expedition || !state.expedition.active) {
        return result(state, [blockedEvent('not_expedition', '请先 startExpedition 出发远征')], []);
      }
      if (!info) {
        return result(state, [blockedEvent('no_point', '星点不存在: ' + pointId)], []);
      }
      if (state.currentPoint === pointId) {
        return result(state, [blockedEvent('already_here', '已在该星点')], []);
      }

      // 目标星区必须已解锁（审查 P1-2）
      var targetSectorId = info.sector.id;
      var sectorAllowed = (targetSectorId === state.currentSector) ||
        (Array.isArray(state.unlockedSectors) && state.unlockedSectors.indexOf(targetSectorId) !== -1);
      if (!sectorAllowed) {
        return result(state, [blockedEvent('locked_sector', '目标星区未解锁：' + targetSectorId)], []);
      }

      var from = state.currentPoint
        ? findPointInfo(state.universe, state.currentPoint).point
        : HOME_POS;
      var dist = distance(from, info.point);
      var cost = travelFuelCost(state, dist);
      if (state.ship.fuel < cost) {
        return result(state, [blockedEvent('no_fuel', '燃料不足：需要 ' + cost + '，当前 ' + state.ship.fuel)], []);
      }

      state.ship.fuel -= cost;
      state.tick += 1;
      state.currentPoint = pointId;
      if (!state.visitedPoints.includes(pointId)) state.visitedPoints.push(pointId);
      var events = [];
      var newLog = [logEntry(state, 'travel', '航行至 ' + info.point.name + '（' + pointId + '）', { fuel: -cost, distance: dist })];

      // 航行中随机事件（确定性）
      var ev = rollEvent(state);
      if (ev) {
        var before = { fuel: state.ship.fuel, hull: state.ship.hull };
        applyEffects(state, ev.effects);
        events.push(ev);
        newLog.push(logEntry(state, 'event', '遭遇「' + ev.name + '」' + ev.description, {
          fuel: state.ship.fuel - before.fuel,
          hull: state.ship.hull - before.hull
        }));
      }

      // 船体损坏强制返航
      if (state.ship.hull <= 0) {
        events.push({ id: 'CRITICAL_HULL', type: 'bad', name: '船体损毁', description: '船体归零，紧急返航。' });
        newLog.push(logEntry(state, 'damage', '船体损毁，紧急返航'));
        return this.returnHome(state, true);
      }

      return result(state, events, newLog);
    },

    /**
     * 探索当前星点。按星点类型产出发现（写入 state.discovered，不直接入账）：
     *   resource → 按星区资源权重表产出实体资源（scannerLevel 加成产量）
     *   ruin     → 产出科技点 + 少量钛
     *   danger   → 遭遇风险：船体损失，获得战利品
     *   empty    → 无发现
     * 返回 discovery 事件。
     */
    explore: function (state, pointId) {
      var info = findPointInfo(state.universe, pointId);
      if (!state.expedition || !state.expedition.active) {
        return result(state, [blockedEvent('not_expedition', '请先出发远征')], []);
      }
      if (!info) {
        return result(state, [blockedEvent('no_point', '星点不存在: ' + pointId)], []);
      }
      if (state.currentPoint !== pointId) {
        return result(state, [blockedEvent('not_here', '尚未到达该星点，请先 travel')], []);
      }
      if (state.discovered[pointId] && state.discovered[pointId].discoveries.length) {
        return result(state, [blockedEvent('already_explored', '该星点已探索过')], []);
      }

      var tpl = sectorTemplate(state, info.sector.id);
      var scannerLevel = state.ship.scannerLevel;
      // 回填 scannerLevel：利用 buildPointTypeWeights 的稀有星点权重，判定是否发现「富集」矿脉
      var pointWeights = buildPointTypeWeights(tpl, scannerLevel);
      var richRoll = nextRand(state);
      var isRich = richRoll < pointWeights.ruin / (pointWeights.ruin + pointWeights.resource + 0.0001);

      var discoveries = [];
      var events = [];
      var newLog = [];
      state.tick += 1;

      if (info.point.type === 'resource') {
        var resourceId = pickWeighted(nextRand.bind(null, state), info.sector.resourceWeights);
        var qty = randInt(nextRand.bind(null, state), 2, 5);
        // scannerLevel 加成产量：每级 +15%（向下取整，至少 +1）
        var bonus = Math.floor(qty * (scannerLevel - 1) * 0.15);
        qty += bonus;
        discoveries.push({ type: 'resource', resourceId: resourceId, quantity: qty, rich: isRich && resourceId !== 'iron' });
        events.push({
          id: 'DISCOVERY', type: 'good', name: '资源发现',
          description: '在「' + info.point.name + '」发现 ' + qty + ' 单位' + (isRich ? '稀有' : '') + '资源',
          resourceId: resourceId, quantity: qty, rich: discoveries[0].rich
        });
      } else if (info.point.type === 'ruin') {
        var tech = randInt(nextRand.bind(null, state), 3, 6);
        var ti = randInt(nextRand.bind(null, state), 1, 3);
        discoveries.push({ type: 'tech', tech: tech });
        discoveries.push({ type: 'resource', resourceId: 'titanium', quantity: ti });
        events.push({ id: 'DISCOVERY', type: 'good', name: '遗迹发掘', description: '发掘出 ' + tech + ' 科技点与 ' + ti + ' 钛', tech: tech, titanium: ti });
      } else if (info.point.type === 'danger') {
        var dmg = randInt(nextRand.bind(null, state), 5, 12);
        var loot = randInt(nextRand.bind(null, state), 2, 5);
        var lootId = pickWeighted(nextRand.bind(null, state), info.sector.resourceWeights);
        state.ship.hull = Math.max(0, state.ship.hull - dmg);
        discoveries.push({ type: 'wreck', quantity: loot, resourceId: lootId });
        events.push({ id: 'ENCOUNTER', type: 'bad', name: '危险遭遇', description: '损失 ' + dmg + ' 船体，缴获 ' + loot + ' ' + lootId, hull: -dmg, loot: loot, resourceId: lootId });
        newLog.push(logEntry(state, 'explore', '危险遭遇：船体 -' + dmg, { hull: -dmg }));
        // 船体损坏强制返航（与 travel 一致；审查 P1-1）
        if (state.ship.hull <= 0) {
          events.push({ id: 'CRITICAL_HULL', type: 'bad', name: '船体损毁', description: '船体归零，紧急返航。' });
          newLog.push(logEntry(state, 'damage', '船体损毁，紧急返航'));
          return this.returnHome(state, true);
        }
      } else {
        // empty
        events.push({ id: 'NOTHING', type: 'neutral', name: '一无所获', description: '这片虚空没有值得探索的东西。' });
        newLog.push(logEntry(state, 'explore', '「' + info.point.name + '」：一无所获'));
      }

      if (discoveries.length) {
        state.discovered[pointId] = {
          pointId: pointId,
          discoveries: discoveries,
          collected: false,
          exploredAt: state.tick
        };
        newLog.push(logEntry(state, 'explore', '探索「' + info.point.name + '」获得 ' + discoveries.length + ' 项发现'));
      }

      return result(state, events, newLog);
    },

    /**
     * 采集已探索星点的资源（写入 inventory，校验货舱容量）。
     * 货舱只统计 iron/titanium/helium3；超出容量部分丢弃并提示。
     */
    collect: function (state, pointId) {
      var disc = state.discovered[pointId];
      if (!disc || !disc.discoveries || !disc.discoveries.length) {
        return result(state, [blockedEvent('nothing_to_collect', '该星点没有可采集的资源')], []);
      }
      if (disc.collected) {
        return result(state, [blockedEvent('already_collected', '该星点已采集过')], []);
      }

      var ship = state.ship;
      var inv = state.inventory;
      var gained = {};
      var total = 0;
      for (var i = 0; i < disc.discoveries.length; i++) {
        var d = disc.discoveries[i];
        if (d.type === 'tech') {
          inv.tech += d.tech;           // 科技点不占货舱
          gained.tech = (gained.tech || 0) + d.tech;
          continue;
        }
        if (d.type === 'wreck' || d.type === 'resource') {
          var resId = d.resourceId;
          var qty = d.quantity || 0;
          // 货舱容量校验（仅实体资源）
          var room = ship.cargoCap - (cargoUsedOf(state) + total);
          var take = Math.max(0, Math.min(qty, room));
          if (take > 0) {
            inv[resId] += take;
            gained[resId] = (gained[resId] || 0) + take;
            total += take;
          }
        }
      }

      ship.cargoUsed = cargoUsedOf(state);
      disc.collected = true;
      state.tick += 1;

      var dropped = 0;
      for (var k in gained) {
        if (Object.prototype.hasOwnProperty.call(gained, k)) {
          var discTotal = disc.discoveries.reduce(function (s, d) {
            return s + (d.type !== 'tech' && d.resourceId === k ? (d.quantity || 0) : 0);
          }, 0);
          dropped += Math.max(0, discTotal - gained[k]);
        }
      }

      var events = [];
      if (dropped > 0) {
        events.push({ id: 'CARGO_FULL', type: 'bad', name: '货舱不足', description: '货舱容量不足，丢弃 ' + dropped + ' 单位资源', dropped: dropped });
      }
      events.push({ id: 'COLLECTED', type: 'good', name: '采集完成', description: '采集获得资源', gained: gained });
      var newLog = [logEntry(state, 'collect', '采集「' + pointId + '」：' + JSON.stringify(gained), { gained: gained, dropped: dropped })];
      return result(state, events, newLog);
    },

    /**
     * 返航：回到母港，结算本次远征收益。
     * 声望结算：2 + 发现星点数（探索过的星点）；消耗返航燃料。
     * @param {boolean} [forced=false] 内部使用：船体损毁强制返航（不扣返航油）。
     */
    returnHome: function (state, forced) {
      if (!state.expedition || !state.expedition.active) {
        return result(state, [blockedEvent('not_expedition', '当前不在远征中')], []);
      }
      if (!forced) {
        if (state.ship.fuel < BASE_RETURN_COST) {
          return result(state, [blockedEvent('no_fuel', '燃料不足以返航（需要 ' + BASE_RETURN_COST + '）')], []);
        }
        state.ship.fuel -= BASE_RETURN_COST;
      }

      // 本次远征新增发现/访问数（审查 P1-3）。
      // 旧存档活动远征无 snapshot 时按累计统计（base=0），保持历史兼容。
      var snap = state.expedition.snapshot;
      var baseDiscovered = snap && typeof snap.discovered === 'number' ? snap.discovered : 0;
      var baseVisited = snap && typeof snap.visited === 'number' ? snap.visited : 0;
      var discoveryCount = Math.max(0, Object.keys(state.discovered).length - baseDiscovered);
      var visitedCount = Math.max(0, state.visitedPoints.length - baseVisited);
      var reputation = 2 + discoveryCount;
      state.inventory.reputation += reputation;
      state.tick += 1;

      var report = {
        sectorId: state.expedition.sectorId,
        discoveries: discoveryCount,
        visited: visitedCount,
        reputationGained: reputation,
        inventory: JSON.parse(JSON.stringify(state.inventory))
      };
      state.lastExpedition = report;

      var events = [{
        id: 'RETURN', type: 'good', name: '远征结束',
        description: '安全返航，声望 +' + reputation,
        reputation: reputation, forced: !!forced
      }];
      var newLog = [logEntry(state, 'return', '返航结算：发现 ' + discoveryCount + ' 处，声望 +' + reputation, { reputation: reputation, forced: !!forced })];

      state.currentPoint = null;
      state.expedition = null;
      return result(state, events, newLog);
    },

    /**
     * 升级飞船部件（消费资源、提升属性）。
     * 加成规则（见 UPGRADE_BONUSES 与 README）：
     *   hull      → hullMax +20（并保持当前 hull）
     *   engine    → 油耗 -10%/级（最低 50%）
     *   cargo     → cargoCap +10
     *   scanner   → scannerLevel +1
     *   fuel_tank → fuelCap +20（燃料同步 +20）
     */
    upgrade: function (state, upgradeId) {
      var up = null;
      for (var i = 0; i < DATA.upgrades.length; i++) {
        if (DATA.upgrades[i].id === upgradeId) { up = DATA.upgrades[i]; break; }
      }
      if (!up) {
        return result(state, [blockedEvent('no_upgrade', '未知升级项: ' + upgradeId)], []);
      }
      var cur = state.upgrades[upgradeId] || 0;
      if (cur >= up.maxLevel) {
        return result(state, [blockedEvent('max_level', '已达到最高等级')], []);
      }
      var cost = up.costByLevel[cur];
      for (var r in cost) {
        if (Object.prototype.hasOwnProperty.call(cost, r) && (state.inventory[r] || 0) < cost[r]) {
          return result(state, [blockedEvent('no_resources', '资源不足：需要 ' + r + ' x' + cost[r])], []);
        }
      }
      // 扣除资源
      var spent = {};
      for (var r2 in cost) {
        if (Object.prototype.hasOwnProperty.call(cost, r2)) {
          state.inventory[r2] -= cost[r2];
          spent[r2] = -cost[r2];
        }
      }
      state.upgrades[upgradeId] = cur + 1;
      state.tick += 1;

      var bonus = UPGRADE_BONUSES[upgradeId];
      if (bonus) {
        if (bonus.type === 'hullMax') {
          state.ship.hullMax += bonus.value;
        } else if (bonus.type === 'cargoCap') {
          state.ship.cargoCap += bonus.value;
        } else if (bonus.type === 'scannerLevel') {
          state.ship.scannerLevel += bonus.value;
        } else if (bonus.type === 'fuelCap') {
          state.ship.fuelCap += bonus.value;
          state.ship.fuel += bonus.value;
        }
      }

      var events = [{
        id: 'UPGRADED', type: 'good', name: '升级成功',
        description: up.name + ' 升至 ' + (cur + 1) + ' 级',
        upgradeId: upgradeId, level: cur + 1
      }];
      var newLog = [logEntry(state, 'upgrade', up.name + ' 升级至 ' + (cur + 1) + ' 级', spent)];
      return result(state, events, newLog);
    }
  };
});
