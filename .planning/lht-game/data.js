/* 星海远征 - data.js
 * 游戏静态数据定义（资源 / 星区模板 / 随机事件 / 升级项 / 飞船初始状态）。
 *
 * 兼容两种加载环境：
 *   - 浏览器：window.GAME_DATA
 *   - Node.js：module.exports（node --test / 验证脚本可 require）
 */
(function (root, factory) {
  var data = factory();
  if (typeof module !== 'undefined' && module.exports) {
    module.exports = data;           // Node 环境
  } else {
    root.GAME_DATA = data;           // 浏览器环境
  }
})(typeof self !== 'undefined' ? self : this, function () {
  'use strict';

  return {
    /* ------------------------------------------------------------------
     * 1. 资源类型（5 种）
     *    id / name / desc
     * ------------------------------------------------------------------ */
    resources: [
      { id: 'iron',        name: '铁',   desc: '基础建造材料，修复船体与升级货舱的通用原料。' },
      { id: 'titanium',    name: '钛',   desc: '稀有合金，高级升级与深空探索的硬通货。' },
      { id: 'helium3',     name: '氦-3', desc: '聚变燃料，驱动引擎与补给燃料舱的核心能源。' },
      { id: 'tech',        name: '科技点', desc: '科技积分，通过探索遗迹获得，用于解锁科技升级。' },
      { id: 'reputation',  name: '声望', desc: '远征声望，提升后可在贸易站获得更优待遇。' }
    ],

    /* ------------------------------------------------------------------
     * 2. 星区模板（3 个）
     *    每个模板含：id / name / difficulty(1-5) / description /
     *    资源权重表 resourceWeights（key=资源id, value=相对权重）/
     *    星点类型概率 pointTypes（用于 seed 生成星点分布）。
     * ------------------------------------------------------------------ */
    sectors: [
      {
        id: 'starter-belt',
        name: '新手矿带',
        difficulty: 1,
        description: '联盟边缘的小行星带，铁矿资源丰富，适合第一次远航。',
        resourceWeights: { iron: 10, titanium: 2, helium3: 3, tech: 1, reputation: 1 },
        pointTypes: [
          { type: 'resource', weight: 60 },
          { type: 'empty',    weight: 30 },
          { type: 'danger',   weight: 8 },
          { type: 'ruin',     weight: 2 }
        ],
        pointCount: [5, 8]
      },
      {
        id: 'mid-ruins',
        name: '中级遗迹区',
        difficulty: 3,
        description: '失落文明留下的星骸与轨道遗迹，科技点富集，但残存自动炮台。',
        resourceWeights: { iron: 3, titanium: 6, helium3: 4, tech: 8, reputation: 3 },
        pointTypes: [
          { type: 'ruin',     weight: 40 },
          { type: 'resource', weight: 30 },
          { type: 'danger',   weight: 20 },
          { type: 'empty',    weight: 10 }
        ],
        pointCount: [6, 9]
      },
      {
        id: 'deep-void',
        name: '危险深空',
        difficulty: 5,
        description: '星系旋臂的荒芜地带，氦-3 与钛矿脉丰富，但陨石风暴频繁。',
        resourceWeights: { iron: 2, titanium: 8, helium3: 9, tech: 4, reputation: 5 },
        pointTypes: [
          { type: 'resource', weight: 35 },
          { type: 'danger',   weight: 35 },
          { type: 'ruin',     weight: 20 },
          { type: 'empty',    weight: 10 }
        ],
        pointCount: [7, 10]
      }
    ],

    /* ------------------------------------------------------------------
     * 3. 随机事件库（10 个）
     *    每个事件：id / name / description / type(good|bad|neutral) /
     *    effects（对 fuel/hull/iron/titanium/helium3/tech/reputation 的影响）
     * ------------------------------------------------------------------ */
    events: [
      {
        id: 'solar-wind',
        name: '太阳风',
        description: '一阵强烈的太阳风助推了飞船航向。',
        type: 'good',
        effects: { fuel: 8, hull: 0 }
      },
      {
        id: 'asteroid-shower',
        name: '陨石雨',
        description: '密集的陨石撞击船体，需要紧急维修。',
        type: 'bad',
        effects: { fuel: -4, hull: -6 }
      },
      {
        id: 'drift-rescue',
        name: '漂流信标',
        description: '回收一枚遇难船的漂流信标，获得少量补给。',
        type: 'good',
        effects: { fuel: 5, iron: 3 }
      },
      {
        id: 'ion-storm',
        name: '离子风暴',
        description: '离子风暴干扰导航系统，消耗了额外燃料。',
        type: 'bad',
        effects: { fuel: -7, tech: 1 }
      },
      {
        id: 'alien-wreck',
        name: '未知残骸',
        description: '在残骸中发现可拆解的科技组件。',
        type: 'good',
        effects: { tech: 4, titanium: 2 }
      },
      {
        id: 'pirates',
        name: '星际海盗',
        description: '海盗要求买路钱，否则开火。',
        type: 'bad',
        effects: { iron: -4, reputation: -2, hull: -2 }
      },
      {
        id: 'nebula-glow',
        name: '星云辉光',
        description: '星云折射的辉光下，导航误差被悄悄放大。',
        type: 'neutral',
        effects: { fuel: -2, tech: 2 }
      },
      {
        id: 'trading-ship',
        name: '商船停靠',
        description: '顺路的商船提供了一次划算的交易。',
        type: 'good',
        effects: { helium3: 5, reputation: 1 }
      },
      {
        id: 'thruster-fail',
        name: '推进器故障',
        description: '推进器偶发故障，空耗燃料后自动重启。',
        type: 'bad',
        effects: { fuel: -5 }
      },
      {
        id: 'distress-signal',
        name: '求救信号',
        description: '远方传来模糊的求救信号，你决定绕道探查。',
        type: 'neutral',
        effects: { fuel: -3, reputation: 3 }
      }
    ],

    /* ------------------------------------------------------------------
     * 4. 飞船升级项（5 个）
     *    每个升级项：id / name / description / maxLevel /
     *    costByLevel：每级成本（资源消耗随等级线性增长）
     * ------------------------------------------------------------------ */
    upgrades: [
      {
        id: 'hull',
        name: '船体加固',
        description: '提高船体最大耐久，深空生存的关键。',
        maxLevel: 5,
        costByLevel: [
          { iron: 15, titanium: 2 },
          { iron: 25, titanium: 5 },
          { iron: 40, titanium: 10 },
          { iron: 60, titanium: 18 },
          { iron: 90, titanium: 30 }
        ]
      },
      {
        id: 'engine',
        name: '曲速引擎',
        description: '缩短星际航行时间，降低旅行燃料消耗。',
        maxLevel: 5,
        costByLevel: [
          { helium3: 12 },
          { helium3: 22 },
          { helium3: 35 },
          { helium3: 55 },
          { helium3: 80 }
        ]
      },
      {
        id: 'cargo',
        name: '货舱扩容',
        description: '增加单次可携带的资源容量。',
        maxLevel: 5,
        costByLevel: [
          { iron: 10 },
          { iron: 18 },
          { iron: 30 },
          { iron: 45 },
          { iron: 65 }
        ]
      },
      {
        id: 'scanner',
        name: '深空探测器',
        description: '提高发现稀有星点与遗迹的概率。',
        maxLevel: 3,
        costByLevel: [
          { tech: 5, titanium: 3 },
          { tech: 10, titanium: 8 },
          { tech: 18, titanium: 15 }
        ]
      },
      {
        id: 'fuel_tank',
        name: '燃料舱扩容',
        description: '增加燃料上限，支持更长的连续远征。',
        maxLevel: 5,
        costByLevel: [
          { helium3: 8, iron: 5 },
          { helium3: 15, iron: 10 },
          { helium3: 25, iron: 18 },
          { helium3: 40, iron: 30 },
          { helium3: 60, iron: 45 }
        ]
      }
    ],

    /* ------------------------------------------------------------------
     * 5. 飞船初始状态
     *    hull=船体 / fuelCap=燃料上限 / cargoCap=货舱容量 /
     *    scannerLevel=探测等级 / homeSector=母港星区 id
     * ------------------------------------------------------------------ */
    ship: {
      hull: 100,
      fuelCap: 60,
      cargoCap: 30,
      scannerLevel: 1,
      homeSector: 'starter-belt'
    }
  };
});
