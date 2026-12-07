<script setup lang="ts">
/**
 * views/FlowView.vue — 画布（只读）。
 *
 * 这里画的不是"一张存起来的图"，而是 GET /api/v2/board/flows 折叠出来的结果。
 * 后端把 flow_* 事件流折成 nodes+edges，前端只负责摆位置、画线、上色。
 *
 * 三条刻意的取舍：
 *  1. 不引入 dagre / vue-flow。当前规模 5-30 节点、3-6 层，手写分层布局
 *     不到 40 行，而这两个库加起来 100KB+ 且各自管一份状态，跟"图是推导出来的"
 *     这个前提冲突。
 *  2. 层级按 depends_on 的拓扑深度算，不按 parent。因为 m1（汇总）的 parent 是
 *     b1，但它的真实位置在 a1..a5 全部完成之后 —— 按 parent 摆会把它和 a1 放同一排，
 *     看不出"汇"这件事。
 *  3. parent 边画实线、跨支依赖画虚线。a4 依赖 a2 这种"兄弟依赖"如果不区分，
 *     整张图看起就是一团同质的线，"这个节点为什么要等那个"就消失了。
 */
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'

interface FlowNode {
  node_id: string
  title: string
  kind: string
  parent?: string
  order: number
  depends_on?: string[]
  note?: string
  seq: number
  /** 绑定的真实任务（flow_node_bound 事件）；空 = 未派发 */
  task_id?: string
}

interface FlowEdge {
  from: string
  to: string
}

interface Flow {
  flow_id: string
  name: string
  goal?: string
  nodes: FlowNode[]
  edges: FlowEdge[]
  node_count: number
  actual_count: number
  published: boolean
  graph_hash?: string
  status: string
  created_seq: number
  updated_seq: number
}

interface FlowsResponse {
  ok: boolean
  flows?: Flow[]
  count?: number
  tip_seq?: number
  tip_hash?: string
  error?: string
}

const flows = ref<Flow[]>([])
/** task_id → 派生状态（pending/running/done/failed/cancelled/budget_hold…） */
const taskStates = ref<Record<string, string>>({})
const current = ref<Flow | null>(null)
const selected = ref<FlowNode | null>(null)
const loading = ref(true)
const error = ref<string | null>(null)
const scale = ref(1)
let timer: number | null = null

const NODE_W = 170
const NODE_H = 62
const GAP_X = 22
const GAP_Y = 56

const KIND_STYLE: Record<string, { fill: string; stroke: string; text: string }> = {
  root: { fill: '#3a2a12', stroke: '#f59e0b', text: '#fbbf24' },
  branch: { fill: '#0d2b3a', stroke: '#38bdf8', text: '#7dd3fc' },
  research: { fill: '#1e2637', stroke: '#64748b', text: '#cbd5e1' },
  summary: { fill: '#241a3a', stroke: '#a78bfa', text: '#c4b5fd' },
  decision: { fill: '#3a1524', stroke: '#fb7185', text: '#fda4af' },
}

function styleOf(kind: string) {
  return KIND_STYLE[kind] ?? KIND_STYLE.research
}

/** 按 depends_on 算拓扑深度。环/缺失依赖都兜住，最坏情况退化成同层排开。 */
function computeDepths(f: Flow): Map<string, number> {
  const depth = new Map<string, number>()
  // 账本折叠出的 nodes 可能是 null（一条 flow 只有 flow_created、还没写节点时）。
  // 这里兜住，否则后端少给一个字段就让整个画布白屏 —— 前端不该被数据形状杀死。
  const nodes = f.nodes ?? []
  for (const n of nodes) depth.set(n.node_id, 0)

  // 迭代到稳定。节点数上限就是收敛轮数，不写死 10 —— 20 层的图也得摆对。
  for (let round = 0; round < nodes.length; round++) {
    let changed = false
    for (const n of nodes) {
      let d = depth.get(n.node_id) ?? 0
      for (const dep of n.depends_on ?? []) {
        const dd = depth.get(dep)
        if (dd === undefined) continue // 悬空依赖：后端已经不会给边，这里也不参与层级
        if (dd + 1 > d) d = dd + 1
      }
      // 没有依赖的节点靠 parent 兜一层，否则 n0 之外的无依赖节点会挤在最顶上
      if (d === 0 && n.parent) {
        const pd = depth.get(n.parent)
        if (pd !== undefined && pd + 1 > d) d = pd + 1
      }
      if (d !== depth.get(n.node_id)) {
        depth.set(n.node_id, d)
        changed = true
      }
    }
    if (!changed) break
  }
  return depth
}

interface PlacedNode extends FlowNode {
  x: number
  y: number
}

const layout = computed(() => {
  const f = current.value
  const srcNodes = f?.nodes ?? []
  if (srcNodes.length === 0) {
    return { nodes: [] as PlacedNode[], width: 0, height: 0 }
  }
  const depth = computeDepths(f!)

  const rows = new Map<number, FlowNode[]>()
  for (const n of srcNodes) {
    const d = depth.get(n.node_id) ?? 0
    if (!rows.has(d)) rows.set(d, [])
    rows.get(d)!.push(n)
  }

  const placed: PlacedNode[] = []
  let maxRow = 0
  const levels = [...rows.keys()].sort((a, b) => a - b)
  for (const lv of levels) maxRow = Math.max(maxRow, rows.get(lv)!.length)

  const width = maxRow * (NODE_W + GAP_X) - GAP_X
  for (const lv of levels) {
    // 同层排序：先按 parent 分组（同一支的节点保持连续），再按 order。
    // 不这么做的话文/理两支的 research 会交错，读起来要来回横跳。
    const row = rows.get(lv)!.slice().sort((a, b) => {
      const pa = a.parent ?? ''
      const pb = b.parent ?? ''
      if (pa !== pb) return pa < pb ? -1 : 1
      if (a.order !== b.order) return a.order - b.order
      return a.node_id < b.node_id ? -1 : 1
    })
    const rowW = row.length * (NODE_W + GAP_X) - GAP_X
    const startX = (width - rowW) / 2 // 每层居中
    row.forEach((n, i) => {
      placed.push({
        ...n,
        x: startX + i * (NODE_W + GAP_X),
        y: lv * (NODE_H + GAP_Y),
      })
    })
  }

  const height = (levels.length - 1) * (NODE_H + GAP_Y) + NODE_H
  return { nodes: placed, width: Math.max(width, 320), height: Math.max(height, NODE_H) }
})

const pos = computed(() => {
  const m = new Map<string, PlacedNode>()
  for (const n of layout.value.nodes) m.set(n.node_id, n)
  return m
})

interface DrawnEdge {
  key: string
  d: string
  dashed: boolean
}

const drawnEdges = computed<DrawnEdge[]>(() => {
  const f = current.value
  if (!f) return []
  const p = pos.value
  const out: DrawnEdge[] = []
  for (const e of f.edges ?? []) {
    const a = p.get(e.from)
    const b = p.get(e.to)
    if (!a || !b) continue
    const x1 = a.x + NODE_W / 2
    const y1 = a.y + NODE_H
    const x2 = b.x + NODE_W / 2
    const y2 = b.y
    const dy = Math.max(18, (y2 - y1) / 2)
    // 三次贝塞尔：竖直下落，横向偏移在两端各占一半，多入边不会叠成一束
    const d = `M ${x1} ${y1} C ${x1} ${y1 + dy}, ${x2} ${y2 - dy}, ${x2} ${y2}`
    out.push({ key: `${e.from}->${e.to}`, d, dashed: b.parent !== e.from })
  }
  return out
})

function pick(id: string) {
  const f = flows.value.find((x) => x.flow_id === id)
  current.value = f ?? null
  selected.value = null
}

function kindLabel(k: string): string {
  return (
    { root: '根', branch: '分支', research: '研究项', summary: '汇总', decision: '决策' }[k] ?? k
  )
}

/** 任务状态 → 展示用的短标签与颜色。没绑任务返回空。 */
function taskBadge(taskID?: string): { label: string; color: string } | null {
  if (!taskID) return null
  const st = taskStates.value[taskID]
  if (!st) return { label: '未入账', color: '#64748b' }
  const m: Record<string, { label: string; color: string }> = {
    done: { label: '✓ 已完成', color: '#22c55e' },
    running: { label: '● 执行中', color: '#38bdf8' },
    dispatched: { label: '● 已派发', color: '#38bdf8' },
    pending: { label: '○ 待执行', color: '#94a3b8' },
    failed: { label: '✗ 失败', color: '#f87171' },
    cancelled: { label: '✗ 已取消', color: '#64748b' },
    budget_hold: { label: '! 预算熔断', color: '#fbbf24' },
    needs_human: { label: '! 待人决', color: '#fbbf24' },
    paused: { label: '⏸ 已暂停', color: '#fbbf24' },
  }
  return m[st] ?? { label: st, color: '#94a3b8' }
}

async function load() {
  try {
    // 两路并行：flows 给形状与绑定，tasks 给状态。tasks 失败不该让画布打不开，
    // 所以单独 catch —— 最多是节点不上色，图还在。
    const [res, tasksRes] = await Promise.all([
      fetch('/api/v2/board/flows'),
      fetch('/api/v2/board/tasks').catch(() => null),
    ])
    const data = (await res.json()) as FlowsResponse
    if (tasksRes) {
      try {
        const td = (await tasksRes.json()) as {
          tasks?: Array<{ task_id: string; state: string }>
        }
        const map: Record<string, string> = {}
        for (const t of td.tasks ?? []) map[t.task_id] = t.state
        taskStates.value = map
      } catch {
        taskStates.value = {}
      }
    }
    if (!data.ok) {
      error.value = data.error ?? '读取画布失败'
      return
    }
    error.value = null
    flows.value = data.flows ?? []
    const keep = current.value?.flow_id
    // 默认优先选有节点的图：否则打开画布第一眼是空白的自检 flow，
    // 会让人误以为功能没做出来。
    const next =
      flows.value.find((f) => f.flow_id === keep) ??
      flows.value.find((f) => (f.actual_count ?? 0) > 0) ??
      flows.value[0] ??
      null
    if (next && next.flow_id !== current.value?.flow_id) {
      current.value = next
      selected.value = null
    } else if (next) {
      // 同一张图刷新：节点可能变了，把选中项按 node_id 重新绑到新对象
      const sid = selected.value?.node_id
      current.value = next
      selected.value = sid ? ((next.nodes ?? []).find((n) => n.node_id === sid) ?? null) : null
    } else {
      current.value = null
    }
  } catch (e) {
    error.value = e instanceof Error ? e.message : String(e)
  } finally {
    loading.value = false
  }
}

onMounted(() => {
  load()
  timer = window.setInterval(load, 15000)
})
onBeforeUnmount(() => {
  if (timer !== null) window.clearInterval(timer)
})
</script>

<template>
  <div class="flex h-full flex-col gap-3 overflow-hidden p-4">
    <!-- 顶部工具栏 -->
    <div class="flex flex-wrap items-center gap-3">
      <h1 class="text-lg font-semibold text-white">画布</h1>

      <select
        v-if="flows.length"
        class="rounded border border-white/15 bg-black/30 px-2 py-1 text-sm text-white"
        :value="current?.flow_id"
        @change="pick(($event.target as HTMLSelectElement).value)"
      >
        <option v-for="f in flows" :key="f.flow_id" :value="f.flow_id">
          {{ f.name || f.flow_id }}（{{ f.actual_count }} 节点）
        </option>
      </select>

      <span
        v-if="current"
        class="inline-flex items-center gap-1 rounded px-2 py-0.5 text-xs font-medium"
        :class="
          current.published
            ? 'bg-emerald-500/15 text-emerald-400'
            : 'bg-amber-500/15 text-amber-400'
        "
      >
        {{ current.published ? '已冻结' : '草稿' }}
      </span>

      <span
        v-if="current && current.actual_count !== current.node_count"
        class="inline-flex items-center gap-1 rounded bg-amber-500/15 px-2 py-0.5 text-xs text-amber-400"
        title="flow_created 里声明的数量与实际节点数不一致"
      >
        声明 {{ current.node_count }} / 实际 {{ current.actual_count }}
      </span>

      <span v-if="current?.graph_hash" class="font-mono text-xs text-white/40">
        hash {{ current.graph_hash.slice(0, 12) }}
      </span>

      <span class="ml-auto flex items-center gap-3 text-xs text-white/60">
        <span v-if="current">
          {{ (current.nodes ?? []).length }} 节点 · {{ (current.edges ?? []).length }} 边
        </span>
        <label class="flex items-center gap-1">
          缩放
          <input v-model.number="scale" type="range" min="0.5" max="1.4" step="0.1" class="w-20" />
          <span class="w-8 text-right">{{ scale.toFixed(1) }}×</span>
        </label>
        <button class="rounded border border-white/15 px-2 py-1 hover:bg-white/10" @click="load()">
          刷新
        </button>
      </span>
    </div>

    <p v-if="error" class="rounded bg-rose-500/10 px-3 py-2 text-sm text-rose-300">{{ error }}</p>

    <p v-if="loading" class="text-sm text-white/50">读取中…</p>

    <p v-else-if="!flows.length" class="text-sm text-white/50">
      账本里还没有 flow 事件。等某个 agent 通过
      <code class="rounded bg-white/10 px-1">POST /api/v2/board/record</code>
      写入 <code class="rounded bg-white/10 px-1">flow_created</code> 之后，这里会显示图。
    </p>

    <!-- 画布 + 详情 -->
    <div v-else class="flex min-h-0 flex-1 gap-3">
      <div class="min-w-0 flex-1 overflow-auto rounded border border-white/10 bg-black/20 p-3">
        <svg
          v-if="layout.nodes.length"
          :viewBox="`0 0 ${layout.width} ${layout.height}`"
          :style="{ width: `${layout.width * scale}px`, height: `${layout.height * scale}px` }"
          class="block"
        >
          <defs>
            <marker
              id="arrow"
              viewBox="0 0 10 10"
              refX="9"
              refY="5"
              markerWidth="6"
              markerHeight="6"
              orient="auto-start-reverse"
            >
              <path d="M 0 0 L 10 5 L 0 10 z" fill="#64748b" />
            </marker>
          </defs>

          <!-- 边先画，节点盖在上面 -->
          <g>
            <path
              v-for="e in drawnEdges"
              :key="e.key"
              :d="e.d"
              fill="none"
              :stroke="e.dashed ? '#22d3ee' : '#475569'"
              :stroke-width="e.dashed ? 1.6 : 1.2"
              :stroke-dasharray="e.dashed ? '5 4' : undefined"
              marker-end="url(#arrow)"
              :opacity="e.dashed ? 0.75 : 0.9"
            />
          </g>

          <!-- 节点 -->
          <g
            v-for="n in layout.nodes"
            :key="n.node_id"
            class="cursor-pointer"
            @click="selected = n"
          >
            <rect
              :x="n.x"
              :y="n.y"
              :width="NODE_W"
              :height="NODE_H"
              rx="7"
              :fill="styleOf(n.kind).fill"
              :stroke="selected?.node_id === n.node_id ? '#fbbf24' : styleOf(n.kind).stroke"
              :stroke-width="selected?.node_id === n.node_id ? 2.5 : 1.3"
            />
            <!-- 左侧 kind 色条 -->
            <rect
              :x="n.x"
              :y="n.y"
              width="4"
              :height="NODE_H"
              rx="2"
              :fill="styleOf(n.kind).stroke"
            />
            <text
              :x="n.x + 12"
              :y="n.y + 18"
              font-size="9"
              :fill="styleOf(n.kind).text"
              opacity="0.85"
            >
              {{ kindLabel(n.kind) }} · {{ n.node_id }}
            </text>

            <!-- 任务状态徽标：绑了任务才画 -->
            <g v-if="taskBadge(n.task_id)">
              <circle
                :cx="n.x + NODE_W - 9"
                :cy="n.y + 13"
                r="3.4"
                :fill="taskBadge(n.task_id)!.color"
              />
              <text
                :x="n.x + NODE_W - 9"
                :y="n.y + 30"
                font-size="8.5"
                text-anchor="middle"
                :fill="taskBadge(n.task_id)!.color"
                opacity="0.9"
              >
                {{ taskBadge(n.task_id)!.label }}
              </text>
            </g>
            <text :x="n.x + 12" :y="n.y + 34" font-size="11.5" fill="#e2e8f0">
              {{ n.title.length > 15 ? n.title.slice(0, 15) + '…' : n.title }}
            </text>
            <text
              v-if="n.title.length > 15"
              :x="n.x + 12"
              :y="n.y + 49"
              font-size="11.5"
              fill="#e2e8f0"
            >
              {{ n.title.slice(15, 30) }}{{ n.title.length > 30 ? '…' : '' }}
            </text>
          </g>
        </svg>
      </div>

      <!-- 详情面板 -->
      <aside
        class="w-72 shrink-0 overflow-auto rounded border border-white/10 bg-black/20 p-3 text-sm"
      >
        <template v-if="selected">
          <div class="mb-2 flex items-center gap-2">
            <span
              class="rounded px-1.5 py-0.5 text-xs"
              :style="{
                background: styleOf(selected.kind).fill,
                color: styleOf(selected.kind).text,
              }"
            >
              {{ kindLabel(selected.kind) }}
            </span>
            <code class="text-xs text-white/50">{{ selected.node_id }}</code>
          </div>
          <h3 class="mb-2 font-medium leading-snug text-white">{{ selected.title }}</h3>

          <dl class="space-y-2 text-xs">
            <div v-if="selected.task_id">
              <dt class="text-white/40">执行任务</dt>
              <dd class="font-mono text-white/80">
                {{ selected.task_id }}
                <span
                  v-if="taskBadge(selected.task_id)"
                  class="ml-1 font-sans"
                  :style="{ color: taskBadge(selected.task_id)!.color }"
                >
                  {{ taskBadge(selected.task_id)!.label }}
                </span>
              </dd>
            </div>
            <div v-else>
              <dt class="text-white/40">执行任务</dt>
              <dd class="text-white/40">未派发（结构节点或待人工）</dd>
            </div>
            <div v-if="selected.note">
              <dt class="text-white/40">要产出什么</dt>
              <dd class="text-white/80">{{ selected.note }}</dd>
            </div>
            <div v-if="selected.parent">
              <dt class="text-white/40">父节点</dt>
              <dd class="font-mono text-white/80">{{ selected.parent }}</dd>
            </div>
            <div v-if="(selected.depends_on ?? []).length">
              <dt class="text-white/40">依赖（必须先完成）</dt>
              <dd class="font-mono text-cyan-300">{{ (selected.depends_on ?? []).join(', ') }}</dd>
            </div>
            <div>
              <dt class="text-white/40">同级顺序</dt>
              <dd class="text-white/80">{{ selected.order }}</dd>
            </div>
            <div>
              <dt class="text-white/40">账本序号</dt>
              <dd class="font-mono text-white/80">
                seq {{ selected.seq }}
                <span class="text-white/30">（可据此回溯原始事件）</span>
              </dd>
            </div>
          </dl>
        </template>
        <p v-else class="text-xs text-white/40">点一个节点看详情。</p>

        <hr class="my-3 border-white/10" />
        <div class="space-y-1 text-xs text-white/50">
          <p v-if="current?.goal"><span class="text-white/40">目标：</span>{{ current.goal }}</p>
          <p><span class="text-white/40">flow_id：</span><code>{{ current?.flow_id }}</code></p>
          <p>
            <span class="text-white/40">事件区间：</span>seq {{ current?.created_seq }} –
            {{ current?.updated_seq }}
          </p>
          <p class="pt-2 text-white/30">
            图是从账本事件折叠出来的，没有"改图"这个动作 —— 每次调整都是追加一条新事件。
          </p>
        </div>
      </aside>
    </div>
  </div>
</template>
