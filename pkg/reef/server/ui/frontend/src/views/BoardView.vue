<script setup lang="ts">
/**
 * views/BoardView.vue — 任务白板（只读视图 + 人工裁决）。
 *
 * 数据全部来自 /api/v2/board/*，这些端点把「任务状态」当作**从事件日志重放得出**
 * 的结果，而不是一个可被随手改写的字段。所以这里显示的 running/done 不是某处
 * 赋值的快照，而是「有 claim 事件且没有后续的完成/过期事件」的推论。
 *
 * 页面本身只做一件事会写数据：人工裁决（gate 判不了的重大事项）。
 */
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'

interface BoardTask {
  task_id: string
  state: string
  owner?: string
  lease_until?: number
  attempt: number
  created_at: number
  updated_at: number
  event_count: number
  last_event: string
  needs_human: boolean
  human_reason?: string
}

interface BoardClaim {
  task_id: string
  client_id: string
  lease_until: number
}

interface BoardEvent {
  seq: number
  ts: number
  type: string
  task_id?: string
  client_id?: string
  actor?: string
  payload?: Record<string, unknown>
}

interface VerifyResult {
  ok: boolean
  checked: number
  first_seq: number
  last_seq: number
  errors?: string[] | null
  tip_hash: string
}

const tasks = ref<BoardTask[]>([])
const claims = ref<BoardClaim[]>([])
const events = ref<BoardEvent[]>([])
const verify = ref<VerifyResult | null>(null)
const pending = ref<BoardTask[]>([])
const leaseTtl = ref(0)
const loading = ref(true)
const error = ref<string | null>(null)
const auto = ref(true)
const now = ref(Date.now())
const notes = ref<Record<string, string>>({})
const openTask = ref<string | null>(null)
const taskEvents = ref<BoardEvent[]>([])

let pollTimer: number | undefined
let tickTimer: number | undefined

async function jget<T>(path: string): Promise<T> {
  const res = await fetch(path, { credentials: 'same-origin' })
  if (!res.ok) throw new Error(`${path} → HTTP ${res.status}`)
  return (await res.json()) as T
}

async function load() {
  try {
    const [t, c, e, v, p] = await Promise.all([
      jget<{ tasks: BoardTask[] }>('/api/v2/board/tasks'),
      jget<{ claims: BoardClaim[]; lease_ttl_ms: number }>('/api/v2/board/claims'),
      jget<{ events: BoardEvent[] }>('/api/v2/board/events?limit=40'),
      jget<VerifyResult>('/api/v2/board/verify'),
      jget<{ pending: BoardTask[] }>('/api/v2/board/needs-human'),
    ])
    tasks.value = t.tasks ?? []
    claims.value = c.claims ?? []
    leaseTtl.value = c.lease_ttl_ms ?? 0
    events.value = e.events ?? []
    verify.value = v
    pending.value = p.pending ?? []
    error.value = null
  } catch (e) {
    error.value = e instanceof Error ? e.message : String(e)
  } finally {
    loading.value = false
  }
}

const stats = computed(() => {
  const by: Record<string, number> = {}
  for (const t of tasks.value) by[t.state] = (by[t.state] ?? 0) + 1
  return {
    total: tasks.value.length,
    running: by.running ?? 0,
    pending: (by.pending ?? 0) + (by.dispatched ?? 0),
    done: by.done ?? 0,
    failed: by.failed ?? 0,
    human: pending.value.length,
  }
})

const claimMap = computed(() => {
  const m = new Map<string, BoardClaim>()
  for (const c of claims.value) m.set(c.task_id, c)
  return m
})

function leasePct(until?: number): number {
  if (!until || !leaseTtl.value) return 0
  const left = until - now.value
  if (left <= 0) return 0
  if (left >= leaseTtl.value) return 100
  return Math.round((left / leaseTtl.value) * 100)
}

function leaseText(until?: number): string {
  if (!until) return '—'
  const ms = until - now.value
  if (ms <= 0) return '0s'
  const s = Math.floor(ms / 1000)
  const m = Math.floor(s / 60)
  return m > 0 ? `${m}m${String(s % 60).padStart(2, '0')}s` : `${s}s`
}

function stateClass(state: string): string {
  switch (state) {
    case 'running': return 'bg-emerald-500/15 text-emerald-400'
    case 'pending':
    case 'dispatched': return 'bg-sky-500/15 text-sky-400'
    case 'done': return 'bg-emerald-600/20 text-emerald-300'
    case 'failed': return 'bg-rose-500/15 text-rose-400'
    case 'cancelled': return 'bg-zinc-500/15 text-zinc-400'
    case 'needs_human': return 'bg-violet-500/15 text-violet-300'
    default: return 'bg-white/10 text-white/60'
  }
}

async function toggleTask(id: string) {
  if (openTask.value === id) {
    openTask.value = null
    taskEvents.value = []
    return
  }
  openTask.value = id
  taskEvents.value = []
  try {
    const r = await jget<{ events: BoardEvent[] }>(`/api/v2/board/tasks?id=${encodeURIComponent(id)}`)
    taskEvents.value = r.events ?? []
  } catch {
    taskEvents.value = []
  }
}

async function decide(id: string, decision: string) {
  try {
    const res = await fetch('/api/v2/board/decisions', {
      method: 'POST',
      credentials: 'same-origin',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ task_id: id, decision, note: notes.value[id] ?? '', by: 'ui' }),
    })
    const body = (await res.json()) as { ok?: boolean; error?: string }
    if (!body.ok) {
      error.value = body.error ?? '裁决写入失败'
      return
    }
    delete notes.value[id]
    await load()
  } catch (e) {
    error.value = e instanceof Error ? e.message : String(e)
  }
}

onMounted(() => {
  void load()
  pollTimer = window.setInterval(() => {
    if (auto.value) void load()
  }, 5000)
  tickTimer = window.setInterval(() => {
    now.value = Date.now()
  }, 1000)
})

onBeforeUnmount(() => {
  if (pollTimer) window.clearInterval(pollTimer)
  if (tickTimer) window.clearInterval(tickTimer)
})
</script>

<template>
  <div class="flex h-full flex-col gap-4 overflow-auto p-4">
    <!-- 顶部 -->
    <div class="flex flex-wrap items-center gap-3">
      <h1 class="text-lg font-semibold text-white">任务白板</h1>

      <span
        v-if="verify"
        class="inline-flex items-center gap-1 rounded px-2 py-0.5 text-xs font-medium"
        :class="verify.ok ? 'bg-emerald-500/15 text-emerald-400' : 'bg-rose-500/15 text-rose-400'"
        :title="verify.ok ? '账本 hash 链完整' : (verify.errors ?? []).join('\n')"
      >
        {{ verify.ok ? '🛡' : '⚠' }}
        {{ verify.ok ? `${verify.checked} 事件已校验` : '账本被篡改' }}
      </span>

      <span class="ml-auto flex items-center gap-3 text-xs text-white/60">
        <label class="flex cursor-pointer items-center gap-1.5">
          <input v-model="auto" type="checkbox" class="h-3.5 w-3.5" />
          自动刷新
        </label>
        <button
          class="rounded border border-white/15 px-2 py-1 hover:bg-white/10"
          @click="load()"
        >
          刷新
        </button>
      </span>
    </div>

    <div
      v-if="error"
      class="rounded border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-sm text-rose-300"
    >
      {{ error }}
    </div>

    <!-- 统计 -->
    <div class="grid grid-cols-2 gap-2 sm:grid-cols-3 lg:grid-cols-6">
      <div v-for="c in [
        { label: '任务总数', value: stats.total },
        { label: '运行中', value: stats.running },
        { label: '待认领', value: stats.pending },
        { label: '已完成', value: stats.done },
        { label: '失败', value: stats.failed },
        { label: '待人工裁决', value: stats.human },
      ]" :key="c.label" class="rounded-lg border border-white/10 bg-white/5 px-3 py-2">
        <div class="text-xs text-white/50">{{ c.label }}</div>
        <div class="mt-0.5 text-xl font-semibold tabular-nums text-white">{{ c.value }}</div>
      </div>
    </div>

    <!-- 待人工裁决 -->
    <div
      v-if="pending.length"
      class="rounded-lg border border-violet-500/40 bg-violet-500/5"
    >
      <div class="border-b border-violet-500/30 px-3 py-2 text-sm font-medium text-violet-300">
        ⚠ 待人工裁决（{{ pending.length }}）
      </div>
      <ul class="divide-y divide-violet-500/20">
        <li v-for="p in pending" :key="p.task_id" class="space-y-2 px-3 py-2.5">
          <div class="flex flex-wrap items-center gap-2 text-sm">
            <code class="text-xs text-white/80">{{ p.task_id }}</code>
            <span class="rounded px-1.5 py-0.5 text-xs" :class="stateClass(p.state)">
              {{ p.state }}
            </span>
            <span v-if="p.owner" class="text-xs text-white/50">owner: {{ p.owner }}</span>
          </div>
          <div class="text-sm text-white/60">{{ p.human_reason || '—' }}</div>
          <div class="flex flex-wrap items-center gap-2">
            <input
              v-model="notes[p.task_id]"
              class="h-7 w-64 rounded border border-white/15 bg-white/5 px-2 text-xs text-white placeholder:text-white/30"
              placeholder="备注（可选）"
            />
            <button
              class="rounded bg-violet-600 px-2.5 py-1 text-xs font-medium hover:bg-violet-500"
              @click="decide(p.task_id, 'accept')"
            >
              接受
            </button>
            <button
              class="rounded border border-white/15 px-2.5 py-1 text-xs hover:bg-white/10"
              @click="decide(p.task_id, 'reject')"
            >
              驳回
            </button>
          </div>
        </li>
      </ul>
    </div>

    <!-- 任务表 -->
    <div class="rounded-lg border border-white/10">
      <div class="border-b border-white/10 px-3 py-2 text-sm font-medium text-white/80">
        任务状态（从事件推导）
      </div>

      <div v-if="loading" class="px-3 py-8 text-center text-sm text-white/40">加载中…</div>
      <div v-else-if="!tasks.length" class="px-3 py-8 text-center text-sm text-white/40">
        账本中还没有任务事件
      </div>

      <div v-else class="overflow-x-auto">
        <table class="w-full text-sm">
          <thead class="bg-white/5 text-xs text-white/50">
            <tr>
              <th class="px-3 py-1.5 text-left font-medium">任务</th>
              <th class="px-3 py-1.5 text-left font-medium">状态</th>
              <th class="px-3 py-1.5 text-left font-medium">持有者</th>
              <th class="px-3 py-1.5 text-left font-medium">租约</th>
              <th class="px-3 py-1.5 text-right font-medium">尝试</th>
              <th class="px-3 py-1.5 text-right font-medium">事件</th>
              <th class="px-3 py-1.5 text-left font-medium">最后事件</th>
            </tr>
          </thead>
          <tbody class="divide-y divide-white/5">
            <template v-for="t in tasks" :key="t.task_id">
              <tr class="cursor-pointer hover:bg-white/5" @click="toggleTask(t.task_id)">
                <td class="px-3 py-1.5"><code class="text-xs text-white/80">{{ t.task_id }}</code></td>
                <td class="px-3 py-1.5">
                  <span class="rounded px-1.5 py-0.5 text-xs" :class="stateClass(t.state)">
                    {{ t.state }}
                  </span>
                </td>
                <td class="px-3 py-1.5 text-xs text-white/70">
                  {{ t.owner || claimMap.get(t.task_id)?.client_id || '—' }}
                </td>
                <td class="px-3 py-1.5">
                  <div v-if="t.lease_until" class="flex items-center gap-1.5">
                    <div class="h-1.5 w-16 overflow-hidden rounded-full bg-white/10">
                      <div
                        class="h-full transition-all"
                        :class="leasePct(t.lease_until) > 50
                          ? 'bg-emerald-500'
                          : leasePct(t.lease_until) > 20 ? 'bg-amber-500' : 'bg-rose-500'"
                        :style="{ width: leasePct(t.lease_until) + '%' }"
                      />
                    </div>
                    <span class="text-[11px] tabular-nums text-white/50">
                      {{ leaseText(t.lease_until) }}
                    </span>
                  </div>
                  <span v-else class="text-xs text-white/30">—</span>
                </td>
                <td class="px-3 py-1.5 text-right tabular-nums text-white/70">{{ t.attempt }}</td>
                <td class="px-3 py-1.5 text-right tabular-nums text-white/70">{{ t.event_count }}</td>
                <td class="px-3 py-1.5 text-xs text-white/50">{{ t.last_event }}</td>
              </tr>
              <tr v-if="openTask === t.task_id">
                <td colspan="7" class="bg-white/5 px-3 py-2">
                  <div v-if="!taskEvents.length" class="text-xs text-white/40">加载中…</div>
                  <ol v-else class="space-y-1">
                    <li
                      v-for="ev in taskEvents"
                      :key="ev.seq"
                      class="flex gap-2 text-xs text-white/60"
                    >
                      <span class="w-10 shrink-0 text-right tabular-nums text-white/35">#{{ ev.seq }}</span>
                      <span class="w-40 shrink-0 font-medium text-white/80">{{ ev.type }}</span>
                      <span class="w-28 shrink-0 text-white/45">{{ ev.client_id || ev.actor || '—' }}</span>
                      <span class="truncate">{{ ev.payload ? JSON.stringify(ev.payload) : '' }}</span>
                    </li>
                  </ol>
                </td>
              </tr>
            </template>
          </tbody>
        </table>
      </div>
    </div>

    <!-- 最近事件 -->
    <div class="rounded-lg border border-white/10">
      <div class="flex items-center justify-between border-b border-white/10 px-3 py-2">
        <span class="text-sm font-medium text-white/80">最近事件</span>
        <span v-if="verify" class="text-[11px] text-white/40">
          seq {{ verify.first_seq }}–{{ verify.last_seq }} · tip {{ verify.tip_hash.slice(0, 8) }}
        </span>
      </div>
      <div v-if="!events.length" class="px-3 py-6 text-center text-sm text-white/40">暂无事件</div>
      <ul v-else class="max-h-72 divide-y divide-white/5 overflow-auto font-mono text-[11px]">
        <li v-for="ev in [...events].reverse()" :key="ev.seq" class="flex gap-2 px-3 py-1">
          <span class="w-10 shrink-0 text-right text-white/35">#{{ ev.seq }}</span>
          <span class="w-44 shrink-0 text-white/80">{{ ev.type }}</span>
          <span class="w-32 shrink-0 truncate text-white/50">{{ ev.task_id || '—' }}</span>
          <span class="w-28 shrink-0 truncate text-white/45">{{ ev.client_id || ev.actor || '—' }}</span>
          <span class="truncate text-white/45">{{ ev.payload ? JSON.stringify(ev.payload) : '' }}</span>
        </li>
      </ul>
    </div>

    <div
      v-if="verify && !verify.ok"
      class="rounded border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-xs text-rose-300"
    >
      <div class="font-medium">账本完整性校验失败</div>
      <ul class="mt-1 list-disc pl-4">
        <li v-for="(e, i) in (verify.errors ?? []).slice(0, 5)" :key="i">{{ e }}</li>
      </ul>
    </div>
  </div>
</template>
