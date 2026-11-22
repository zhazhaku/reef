/* 星海远征 - ui.js
 * UI 交互层（Phase 3）：把 game.js 的玩法接口接到浏览器界面。
 *
 * 兼容两种加载环境：
 *   - 浏览器：window.GameUI（index.html 按序加载 data.js → game.js → ui.js）
 *   - Node.js：module.exports（供 node --test 验证 UI 纯函数）
 *
 * 设计要点：
 *   - 分层：UI 层只调用 game.js 已实现的玩法接口，不修改任何玩法逻辑。
 *   - 纯函数：类型标签 / 货舱计算 / 升级成本 / 星图 HTML 生成 / 日志格式化
 *     均不依赖 DOM，可在 Node 中直接测试。
 *   - 确定性：默认种子为固定常量，全程不使用 Math.random / Date.now。
 *   - 持久化：localStorage 自动存档（key = starSeaExpeditionSave），
 *     支持导出/导入 JSON 与清除存档。
 */
(function (root, factory) {
  var UI = factory(root);
  if (typeof module !== 'undefined' && module.exports) {
    module.exports = UI;             // Node 环境
  } else {
    root.GameUI = UI;                // 浏览器环境
  }
})(typeof self !== 'undefined' ? self : this, function (root) {
  'use strict';

  var DATA = (typeof module !== 'undefined' && module.exports)
    ? require('./data.js')
    : root.GAME_DATA;

  var Game = (typeof module !== 'undefined' && module.exports)
    ? require('./game.js')
    : root.Game;

  /* ==================================================================
   * 0. 常量
   * ================================================================== */

  var SAVE_KEY = 'starSeaExpeditionSave'; // localStorage 存档 key
  var DEFAULT_SEED = 'star-sea-expedition'; // 固定默认种子（确定性，无 Math.random）
  var HOME = { x: 50, y: 50 };             // 母港坐标（与 game.js 约定一致）

  var TYPE_LABELS = { resource: '资源', ruin: '遗迹', danger: '危险', empty: '虚空' };
  var TYPE_CLASSES = { resource: 'type-resource', ruin: 'type-ruin', danger: 'type-danger', empty: 'type-empty' };
  var TYPE_ICONS = { resource: '◆', ruin: '▲', danger: '!', empty: '·' };
  var CARGO_RESOURCES = ['iron', 'titanium', 'helium3'];

  var RESOURCE_NAMES = {};
  (DATA.resources || []).forEach(function (r) { RESOURCE_NAMES[r.id] = r.name; });

  /* ==================================================================
   * 1. 纯函数（不依赖 DOM，Node 可直接测试）
   * ================================================================== */

  /** 星点类型 -> 中文标签 */
  function pointTypeLabel(type) {
    return TYPE_LABELS[type] || '未知';
  }

  /** 星点类型 -> CSS class */
  function pointTypeClass(type) {
    return TYPE_CLASSES[type] || 'type-empty';
  }

  /** 星点类型 -> 图标字符 */
  function pointTypeIcon(type) {
    return TYPE_ICONS[type] || '·';
  }

  /** 资源 id -> 中文名（未知返回原 id） */
  function resourceName(id) {
    return RESOURCE_NAMES[id] || id;
  }

  /** 货舱已用量：实体资源 iron/titanium/helium3 之和 */
  function cargoUsedOf(state) {
    if (!state || !state.inventory) return 0;
    return CARGO_RESOURCES.reduce(function (sum, id) {
      return sum + (state.inventory[id] || 0);
    }, 0);
  }

  /** 查询指定升级项下一级成本；已满级返回 null */
  function upgradeCost(upgrade, currentLevel) {
    if (!upgrade || !upgrade.costByLevel) return null;
    if (currentLevel >= upgrade.maxLevel) return null;
    return upgrade.costByLevel[currentLevel] || null;
  }

  /** 在 state.universe.sectors 中按 id 查找星区 */
  function sectorById(state, sectorId) {
    if (!state || !state.universe || !state.universe.sectors) return null;
    for (var i = 0; i < state.universe.sectors.length; i++) {
      if (state.universe.sectors[i].id === sectorId) return state.universe.sectors[i];
    }
    return null;
  }

  /** 跨星区查找星点，返回 { sector, point } 或 null */
  function pointById(state, pointId) {
    if (!state || !state.universe || !state.universe.sectors) return null;
    for (var i = 0; i < state.universe.sectors.length; i++) {
      var sector = state.universe.sectors[i];
      if (!sector.points) continue;
      for (var j = 0; j < sector.points.length; j++) {
        if (sector.points[j].id === pointId) return { sector: sector, point: sector.points[j] };
      }
    }
    return null;
  }

  /** 当前所在位置（currentPoint 或母港）到目标点的航行油耗预览 */
  function fuelCostPreview(state, point) {
    if (!state || !point) return null;
    var from = pointById(state, state.currentPoint);
    var fromPt = from && from.point ? from.point : HOME;
    var dist = Game.distance(fromPt, point);
    return { distance: dist, fuel: Game.travelFuelCost(state, dist) };
  }

  /** 生成星图 HTML 字符串（纯函数：星区 + 状态 → HTML） */
  function renderStarMapHTML(sector, opts) {
    opts = opts || {};
    var currentPointId = opts.currentPointId || null;
    var visited = opts.visited || [];
    var discovered = opts.discovered || {};
    var expeditionActive = !!opts.expeditionActive;
    var html = '';
    // 母港（始终显示）
    html += '<div class="star-point star-home" style="left:' + HOME.x + '%;top:' + HOME.y + '%" title="母港：飞船出发与返航之地">&#127968;</div>';
    if (!sector || !sector.points) return html;
    for (var i = 0; i < sector.points.length; i++) {
      var p = sector.points[i];
      var cls = 'star-point ' + pointTypeClass(p.type);
      if (p.id === currentPointId) cls += ' current';
      if (visited.indexOf(p.id) >= 0) cls += ' visited';
      if (discovered[p.id]) cls += ' discovered';
      var title = p.name + '（' + pointTypeLabel(p.type) + '）';
      if (p.id === currentPointId) title += ' [当前位置]';
      else if (visited.indexOf(p.id) >= 0) title += ' [已访问]';
      html += '<button type="button" class="' + cls + '" data-point-id="' + p.id +
        '" style="left:' + p.x + '%;top:' + p.y + '%" title="' + title + '">' +
        pointTypeIcon(p.type) + '</button>';
    }
    return html;
  }

  /** 接口返回的 events 数组 → 可读行 [{cls, text}] */
  function eventsToLines(events) {
    var lines = [];
    (events || []).forEach(function (e) {
      if (!e || !e.name) return;
      var cls = 'log-' + (e.type || 'neutral');
      var text = '【' + e.name + '】' + (e.description || '');
      if (e.dropped > 0) {
        text += '（货舱不足，丢弃 ' + e.dropped + ' 单位）';
      }
      lines.push({ cls: cls, text: text });
    });
    return lines;
  }

  /** 接口返回的 log 数组 → 可读行 [{cls, text}] */
  function logToLines(log) {
    var lines = [];
    (log || []).forEach(function (l) {
      if (!l || !l.message) return;
      var cls = 'log-' + (l.type || 'info');
      var text = '【第 ' + l.tick + ' 回合】' + l.message;
      lines.push({ cls: cls, text: text });
    });
    return lines;
  }

  /** 将一条远征结算报告（state.lastExpedition）格式化为多行文本 */
  function settlementLines(report) {
    if (!report) return [];
    var lines = [];
    lines.push({ cls: 'log-return', text: '返航结算 · ' + (sectorById({ universe: { sectors: [] } }, '') ? '' : '') + (report.sectorId || '未知星区') });
    lines.push({ cls: 'log-info', text: '本次发现 ' + report.discoveries + ' 处 · 访问 ' + report.visited + ' 个星点 · 声望 +' + report.reputationGained });
    if (report.inventory) {
      var parts = [];
      for (var k in report.inventory) {
        if (report.inventory[k] > 0) parts.push(resourceName(k) + ' x' + report.inventory[k]);
      }
      if (parts.length) lines.push({ cls: 'log-info', text: '携带资源：' + parts.join('，') });
    }
    return lines;
  }

  /* ==================================================================
   * 2. 存档工具（localStorage 可 mock 供 Node 测试）
   * ================================================================== */

  function hasStorage() {
    return typeof localStorage !== 'undefined' && localStorage;
  }

  /** 自动存档：state → localStorage JSON */
  function saveToStorage(state) {
    var json = Game.serialize(state);
    if (hasStorage()) {
      try { localStorage.setItem(SAVE_KEY, json); return true; } catch (e) { return false; }
    }
    return false;
  }

  /** 读档：localStorage JSON → state（无存档返回 null） */
  function loadFromStorage() {
    if (!hasStorage()) return null;
    try {
      var raw = localStorage.getItem(SAVE_KEY);
      if (!raw) return null;
      return Game.deserialize(raw);
    } catch (e) { return null; }
  }

  /** 清除存档 */
  function clearStorage() {
    if (hasStorage()) {
      try { localStorage.removeItem(SAVE_KEY); } catch (e) { /* ignore */ }
    }
  }

  /** 导出存档 JSON 字符串 */
  function exportStateJson(state) {
    return Game.serialize(state);
  }

  /** 导入存档：JSON 字符串 → state（非法返回 null） */
  function importStateJson(text) {
    if (!text || typeof text !== 'string') return null;
    return Game.deserialize(text);
  }

  /** 默认种子（确定性固定值，无 Math.random） */
  function makeSeed() {
    return DEFAULT_SEED;
  }

  /* ==================================================================
   * 3. GameApp —— DOM 交互应用
   * ================================================================== */

  function GameApp() {
    this.state = null;
    this.root = null;
    this.toastTimer = null;
  }

  /** 绑定 DOM 并启动（index.html 末尾调用） */
  GameApp.prototype.init = function (rootEl) {
    this.root = rootEl || document.getElementById('app');
    if (!this.root) return;

    // 缓存常用元素
    this.el = {
      seedInput: this.root.querySelector('#seed-input'),
      status: this.root.querySelector('#status-panel'),
      map: this.root.querySelector('#star-map'),
      sectorTitle: this.root.querySelector('#sector-title'),
      pointPanel: this.root.querySelector('#point-panel'),
      log: this.root.querySelector('#log-list'),
      upgradeList: this.root.querySelector('#upgrade-list'),
      launchBtn: this.root.querySelector('#btn-launch'),
      returnBtn: this.root.querySelector('#btn-return'),
      exploreBtn: this.root.querySelector('#btn-explore'),
      collectBtn: this.root.querySelector('#btn-collect'),
      saveBtn: this.root.querySelector('#btn-save'),
      loadBtn: this.root.querySelector('#btn-load'),
      exportBtn: this.root.querySelector('#btn-export'),
      importBtn: this.root.querySelector('#btn-import'),
      newBtn: this.root.querySelector('#btn-new'),
      toast: this.root.querySelector('#toast'),
      footerStatus: this.root.querySelector('#game-status')
    };

    this.bindEvents();

    // 页面加载：优先恢复存档，否则进入待机状态
    var restored = loadFromStorage();
    if (restored) {
      this.state = restored;
      this.toast('已恢复上次存档');
    }
    this.render();
  };

  /** 绑定所有事件 */
  GameApp.prototype.bindEvents = function () {
    var self = this;
    var root = this.root;

    // 开始游戏
    var startBtn = root.querySelector('#btn-start');
    if (startBtn) startBtn.addEventListener('click', function () {
      var seed = (self.el.seedInput && self.el.seedInput.value.trim()) || makeSeed();
      self.startNewGame(seed);
    });

    // 新游戏（清档）
    if (this.el.newBtn) this.el.newBtn.addEventListener('click', function () {
      if (!window.confirm('确定开始新游戏？当前存档将被清除。')) return;
      clearStorage();
      self.startNewGame(makeSeed());
    });

    // 出发 / 返航
    if (this.el.launchBtn) this.el.launchBtn.addEventListener('click', function () {
      self.act(function (st) { return Game.startExpedition(st); });
    });
    if (this.el.returnBtn) this.el.returnBtn.addEventListener('click', function () {
      self.act(function (st) { return Game.returnHome(st); });
    });

    // 探索 / 采集（作用于当前星点）
    if (this.el.exploreBtn) this.el.exploreBtn.addEventListener('click', function () {
      if (!self.state || !self.state.currentPoint) return;
      self.act(function (st) { return Game.explore(st, st.currentPoint); });
    });
    if (this.el.collectBtn) this.el.collectBtn.addEventListener('click', function () {
      if (!self.state || !self.state.currentPoint) return;
      self.act(function (st) { return Game.collect(st, st.currentPoint); });
    });

    // 星图点击（事件委托）
    if (this.el.map) this.el.map.addEventListener('click', function (ev) {
      var btn = ev.target && ev.target.closest ? ev.target.closest('.star-point') : null;
      if (!btn || !btn.getAttribute('data-point-id')) return;
      self.handlePointClick(btn.getAttribute('data-point-id'));
    });

    // 升级面板点击（事件委托）
    if (this.el.upgradeList) this.el.upgradeList.addEventListener('click', function (ev) {
      var btn = ev.target && ev.target.closest ? ev.target.closest('[data-upgrade-id]') : null;
      if (!btn) return;
      self.act(function (st) { return Game.upgrade(st, btn.getAttribute('data-upgrade-id')); });
    });

    // 存档 / 读档
    if (this.el.saveBtn) this.el.saveBtn.addEventListener('click', function () {
      if (!self.state) { self.toast('尚无游戏可保存'); return; }
      self.save();
    });
    if (this.el.loadBtn) this.el.loadBtn.addEventListener('click', function () {
      var st = loadFromStorage();
      if (!st) { self.toast('没有可用存档'); return; }
      self.state = st;
      self.render();
      self.toast('已读取存档');
    });

    // 导出 / 导入
    if (this.el.exportBtn) this.el.exportBtn.addEventListener('click', function () {
      if (!self.state) { self.toast('尚无游戏可导出'); return; }
      self.exportSave();
    });
    if (this.el.importBtn) this.el.importBtn.addEventListener('click', function () {
      self.importSave();
    });
  };

  /** 开始新游戏（确定性 seed） */
  GameApp.prototype.startNewGame = function (seed) {
    try {
      // game.js 的 newGame 返回 { universe, state }，玩法接口接收内部 state
      var g = Game.newGame(seed);
      this.state = (g && g.state) ? g.state : g;
    } catch (e) {
      this.toast('创建游戏失败：' + e.message);
      return;
    }
    this.render();
    this.save();
    this.toast('新远征开启：种子「' + seed + '」');
  };

  /** 统一执行玩法接口：执行 → 渲染 → 存档 */
  GameApp.prototype.act = function (fn) {
    if (!this.state) { this.toast('请先创建游戏'); return; }
    var out;
    try {
      out = fn(this.state);
    } catch (e) {
      this.toast('操作失败：' + e.message);
      return;
    }
    if (out && out.state) this.state = out.state;
    this.render();
    this.save();
    var lines = eventsToLines(out && out.events);
    if (lines.length) {
      this.toast(lines[lines.length - 1].text);
    }
  };

  /** 保存到 localStorage */
  GameApp.prototype.save = function () {
    if (!this.state) return false;
    var ok = saveToStorage(this.state);
    if (this.el.footerStatus) {
      this.el.footerStatus.textContent = ok ? '已自动存档' : '自动存档失败';
    }
    return ok;
  };

  /** 导出存档：下载 .json 文件 + 复制到剪贴板 */
  GameApp.prototype.exportSave = function () {
    if (!this.state) return;
    var json = exportStateJson(this.state);
    var blob = new Blob([json], { type: 'application/json' });
    var a = document.createElement('a');
    a.href = URL.createObjectURL(blob);
    a.download = 'star-sea-expedition-save.json';
    document.body.appendChild(a);
    a.click();
    document.body.removeChild(a);
    URL.revokeObjectURL(a.href);
    // 剪贴板（失败不阻塞）
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(json).then(function () {
        self2Toast(this, '已复制存档 JSON 到剪贴板');
      }, function () { /* ignore */ });
    }
    function self2Toast(ctx, msg) { ctx.toast(msg); }
    this.toast('已导出存档文件');
  };

  /** 导入存档：textarea 粘贴 JSON 恢复 */
  GameApp.prototype.importSave = function () {
    var self = this;
    var text = window.prompt('粘贴存档 JSON：');
    if (text === null) return;
    var st = importStateJson(text);
    if (!st) { this.toast('导入失败：存档 JSON 无效'); return; }
    this.state = st;
    this.render();
    this.save();
    this.toast('导入成功');
  };

  /** 点击星点 */
  GameApp.prototype.handlePointClick = function (pointId) {
    var st = this.state;
    if (!st) { this.toast('请先创建游戏'); return; }
    var found = pointById(st, pointId);
    if (!found) return;
    if (!st.expedition || !st.expedition.active) {
      this.toast('请先点击「出发远征」进入星区');
      return;
    }
    if (st.currentPoint === pointId) {
      // 当前点：刷新下方操作面板
      this.renderPointPanel();
      this.toast('当前位于 ' + found.point.name);
      return;
    }
    var self = this;
    this.act(function (cur) { return Game.travel(cur, pointId); });
  };

  /* ==================================================================
   * 4. 渲染
   * ================================================================== */

  GameApp.prototype.render = function () {
    this.renderStatus();
    this.renderMap();
    this.renderPointPanel();
    this.renderUpgrades();
    this.renderLog();
    this.renderButtons();
  };

  /** 状态面板 */
  GameApp.prototype.renderStatus = function () {
    var el = this.el.status;
    if (!el) return;
    if (!this.state) {
      el.innerHTML = '<div class="status-empty">等待创建游戏…</div>';
      return;
    }
    var st = this.state;
    var ship = st.ship || {};
    var inv = st.inventory || {};
    var used = cargoUsedOf(st);
    var visitedCount = (st.visitedPoints || []).length;
    var discoveredCount = Object.keys(st.discovered || {}).length;
    var exp = st.expedition;
    var expText = (exp && exp.active) ? '远征中' : '母港';
    var sectorName = '';
    var sector = sectorById(st, st.currentSector);
    if (sector) sectorName = sector.name;

    el.innerHTML =
      '<div class="stat-grid">' +
      statItem('⛽ 燃料', ship.fuel + ' / ' + ship.fuelCap, fuelBar((ship.fuel || 0) / (ship.fuelCap || 1))) +
      statItem('🛡 船体', ship.hull + ' / ' + ship.hullMax, fuelBar((ship.hull || 0) / (ship.hullMax || 1))) +
      statItem('📦 货舱', used + ' / ' + ship.cargoCap) +
      statItem('⭐ 声望', inv.reputation || 0) +
      statItem('🔭 已探索', discoveredCount + ' 处 / ' + visitedCount + ' 访问') +
      statItem('🚀 状态', expText) +
      statItem('🗺 当前星区', sectorName || (st.currentSector || '—')) +
      statItem('🔎 探测器', 'Lv.' + (ship.scannerLevel || 1)) +
      '</div>';

    function statItem(label, value, extra) {
      return '<div class="stat-item"><span class="stat-label">' + label + '</span>' +
        '<span class="stat-value">' + value + '</span>' + (extra || '') + '</div>';
    }
    function fuelBar(ratio) {
      var pct = Math.max(0, Math.min(100, Math.round(ratio * 100)));
      return '<div class="mini-bar"><div class="mini-bar-fill" style="width:' + pct + '%"></div></div>';
    }
  };

  /** 星图 */
  GameApp.prototype.renderMap = function () {
    var map = this.el.map;
    var title = this.el.sectorTitle;
    if (!map) return;
    if (!this.state) {
      map.innerHTML = '<div class="map-empty">输入种子开始远征，生成星图</div>';
      if (title) title.textContent = '星图未生成';
      return;
    }
    var st = this.state;
    var sector = sectorById(st, st.currentSector);
    if (title) {
      title.textContent = sector ? sector.name + '（难度 ' + sector.difficulty + '）' : (st.currentSector || '未知星区');
    }
    map.innerHTML = renderStarMapHTML(sector, {
      currentPointId: st.currentPoint,
      visited: st.visitedPoints || [],
      discovered: st.discovered || {},
      expeditionActive: !!(st.expedition && st.expedition.active)
    });
  };

  /** 当前星点操作面板 */
  GameApp.prototype.renderPointPanel = function () {
    var panel = this.el.pointPanel;
    if (!panel) return;
    if (!this.state || !this.state.currentPoint) {
      panel.innerHTML = '<div class="point-empty">航行到一个星点后可在这里探索 / 采集</div>';
      return;
    }
    var st = this.state;
    var found = pointById(st, st.currentPoint);
    if (!found) return;
    var p = found.point;
    var disc = st.discovered[p.id];
    var collected = disc && disc.collected;
    var html = '<div class="point-title">📍 ' + p.name +
      ' <span class="tag ' + pointTypeClass(p.type) + '">' + pointTypeLabel(p.type) + '</span></div>';
    if (disc && disc.discoveries && disc.discoveries.length) {
      html += '<div class="point-discovery">发现：' + disc.discoveries.map(function (d) {
        return resourceName(d.resourceId) + ' x' + d.quantity;
      }).join('，') + (disc.rich ? '（富集矿脉）' : '') + '</div>';
    } else if (disc) {
      html += '<div class="point-discovery">已探索：' + (p.type === 'empty' ? '一无所获' : '无可采集发现') + '</div>';
    }
    html += '<div class="point-actions">' +
      '<button type="button" id="btn-explore" class="btn btn-primary">🔭 探索</button>' +
      '<button type="button" id="btn-collect" class="btn btn-secondary">🧺 采集</button>' +
      '</div>';
    panel.innerHTML = html;
    // 重新绑定探索/采集
    var eb = panel.querySelector('#btn-explore');
    var cb = panel.querySelector('#btn-collect');
    if (eb) eb.addEventListener('click', function () {
      selfAct(this, 'explore');
    }.bind(this));
    if (cb) cb.addEventListener('click', function () {
      selfAct(this, 'collect');
    }.bind(this));
    var self = this;
    function selfAct(app, kind) {
      app.act(function (st2) {
        if (kind === 'explore') return Game.explore(st2, st2.currentPoint);
        return Game.collect(st2, st2.currentPoint);
      });
    }
  };

  /** 升级面板 */
  GameApp.prototype.renderUpgrades = function () {
    var list = this.el.upgradeList;
    if (!list) return;
    if (!this.state) {
      list.innerHTML = '<div class="upgrade-empty">创建游戏后可升级飞船部件</div>';
      return;
    }
    var st = this.state;
    var inv = st.inventory || {};
    var upgrades = DATA.upgrades || [];
    var html = '';
    for (var i = 0; i < upgrades.length; i++) {
      var u = upgrades[i];
      var level = (st.upgrades && st.upgrades[u.id]) || 0;
      var cost = upgradeCost(u, level);
      var maxed = level >= u.maxLevel;
      var afford = cost ? canAfford(inv, cost) : false;
      var costText = cost ? costTextOf(cost) : '已满级';
      html += '<div class="upgrade-item ' + (maxed ? 'maxed' : '') + '">' +
        '<div class="upgrade-info">' +
        '<span class="upgrade-name">' + u.name + ' <em>Lv.' + level + '/' + u.maxLevel + '</em></span>' +
        '<span class="upgrade-desc">' + u.description + '</span>' +
        '</div>' +
        '<div class="upgrade-cost">' + costText + '</div>' +
        (maxed
          ? '<button type="button" class="btn" disabled>已满级</button>'
          : '<button type="button" class="btn ' + (afford ? 'btn-primary' : 'btn-disabled') + '" data-upgrade-id="' + u.id + '">升级</button>') +
        '</div>';
    }
    list.innerHTML = html;

    function canAfford(inv2, cost) {
      for (var k in cost) if ((inv2[k] || 0) < cost[k]) return false;
      return true;
    }
    function costTextOf(cost) {
      var parts = [];
      for (var k in cost) parts.push(resourceName(k) + ' x' + cost[k]);
      return parts.join(' + ');
    }
  };

  /** 日志区：显示 state.log 倒序（最新在上） */
  GameApp.prototype.renderLog = function () {
    var list = this.el.log;
    if (!list) return;
    if (!this.state || !this.state.log || !this.state.log.length) {
      list.innerHTML = '<div class="log-empty">航行日志将显示在这里</div>';
      return;
    }
    var lines = logToLines(this.state.log.slice().reverse());
    list.innerHTML = lines.map(function (line) {
      return '<div class="log-line ' + line.cls + '">' + escapeHtml(line.text) + '</div>';
    }).join('');
  };

  /** 出发/返航按钮状态 */
  GameApp.prototype.renderButtons = function () {
    if (!this.state) return;
    var exp = this.state.expedition && this.state.expedition.active;
    if (this.el.launchBtn) this.el.launchBtn.disabled = !!exp;
    if (this.el.returnBtn) this.el.returnBtn.disabled = !exp;
  };

  /** Toast 提示 */
  GameApp.prototype.toast = function (msg) {
    var el = this.el.toast;
    if (!el) return;
    el.textContent = msg;
    el.classList.add('show');
    if (this.toastTimer) clearTimeout(this.toastTimer);
    var self = this;
    this.toastTimer = setTimeout(function () { el.classList.remove('show'); }, 3000);
  };

  /* ---- 小工具 ---- */

  function escapeHtml(s) {
    return String(s)
      .replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;').replace(/'/g, '&#39;');
  }

  /* ==================================================================
   * 5. 导出
   * ================================================================== */

  return {
    SAVE_KEY: SAVE_KEY,
    DEFAULT_SEED: DEFAULT_SEED,
    HOME: HOME,
    pointTypeLabel: pointTypeLabel,
    pointTypeClass: pointTypeClass,
    pointTypeIcon: pointTypeIcon,
    resourceName: resourceName,
    cargoUsedOf: cargoUsedOf,
    upgradeCost: upgradeCost,
    sectorById: sectorById,
    pointById: pointById,
    fuelCostPreview: fuelCostPreview,
    renderStarMapHTML: renderStarMapHTML,
    eventsToLines: eventsToLines,
    logToLines: logToLines,
    settlementLines: settlementLines,
    makeSeed: makeSeed,
    saveToStorage: saveToStorage,
    loadFromStorage: loadFromStorage,
    clearStorage: clearStorage,
    exportStateJson: exportStateJson,
    importStateJson: importStateJson,
    GameApp: GameApp
  };
});
