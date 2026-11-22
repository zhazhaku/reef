<script setup lang="ts">
/**
 * ThreadSidebar.vue — 会话侧栏（对话/任务列表）。
 *
 * 对标 t3code /chat 左侧栏：问题3 改造后拆「对话 | 任务」两个 tab：
 * - 对话 tab（默认）：渲染会话列表（过滤 chatroom: 伪条目兜底 C-3）+ 新建按钮
 * - 任务 tab：渲染 tasks props（全部任务，D-1）
 * 面板折叠：collapsed ref + localStorage key=reef-ui-thread-sidebar-collapsed
 * （独立于主导航 key），w-56/w-12 + transition，折叠后仅显示图标。
 * Props: tasks / activeTaskId / loading；emit: select(taskId)。
 */
import { onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import type { TaskDetail } from '@/types/task'
import type { SessionSummary } from '@/types/session'
import { fetchSessions, formatTokenCount, createSession } from '@/api/sessions'
import StatusPill from '@/components/ui/StatusPill.vue'
import Spinner from '@/components/ui/Spinner.vue'
import EmptyState from '@/components/ui/EmptyState.vue'

withDefaults(
  defineProps<{
    tasks?: TaskDetail[]
    activeTaskId?: string
    loading?: boolean
  }>(),
  {
    tasks: () => [],
    activeTaskId: '',
    loading: false,
  },
)

const emit = defineEmits<{
  (e: 'select', taskId: string): void
}>()

const router = useRouter()

// ── 问题3：面板折叠（独立 localStorage key，参照 App.vue 主导航折叠）───────
const SIDEBAR_KEY = 'reef-ui-thread-sidebar-collapsed'
const collapsed = ref(false)

// 初始化读 localStorage（隐私模式/异常时兜底为展开）。
try {
  if (typeof localStorage !== 'undefined') {
    collapsed.value = localStorage.getItem(SIDEBAR_KEY) === '1'
  }
} catch {
  // localStorage 不可用时忽略（默认展开）。
}

/** 切换折叠/展开并持久化。 */
function toggleSidebar(): void {
  collapsed.value = !collapsed.value
  try {
    localStorage.setItem(SIDEBAR_KEY, collapsed.value ? '1' : '0')
  } catch {
    // 忽略持久化失败。
  }
}

// ── 问题3：「对话 | 任务」tab ──────────────────────────────────────────────
type PanelKey = 'conversations' | 'tasks'
const activePanel = ref<PanelKey>('conversations')
const tabs: { key: PanelKey; label: string; icon: string }[] = [
  { key: 'conversations', label: '对话', icon: '💬' },
  { key: 'tasks', label: '任务', icon: '☰' },
]

// ── 阶段 C（C4）：会话 token/大小展示 ────────────────────────────────────
const sessions = ref<SessionSummary[]>([])
const sessionsLoading = ref(false)
/** 后端返回的会话总数（分页判断，P2-4）。 */
const sessionsTotal = ref(0)
/** 每页大小。 */
const SESSION_PAGE_LIMIT = 100

/** 汇总 token 数（所有已加载会话）。 */
const totalTokens = ref(0)
/** 汇总消息数（所有已加载会话）。 */
const totalMessages = ref(0)

function recomputeTotals(): void {
  totalTokens.value = sessions.value.reduce((acc, s) => acc + (s.token_count || 0), 0)
  totalMessages.value = sessions.value.reduce((acc, s) => acc + (s.message_count || 0), 0)
}

async function loadSessions(offset: number): Promise<void> {
  sessionsLoading.value = true
  try {
    const page = await fetchSessions({ limit: SESSION_PAGE_LIMIT, offset })
    // C-3：前端兜底过滤 chatroom: 伪条目（后端 C-1 已根治后仍防御），
    // 避免「同一会话多个列表项」的污染数据进入对话列表。
    const next = (page.sessions ?? []).filter((s) => !s.key.startsWith('chatroom:'))
    sessionsTotal.value = page.total ?? sessions.value.length
    // 按 key 去重（防止分页重叠/重复加载）。
    const seen = new Set(sessions.value.map((s) => s.key))
    for (const s of next) {
      if (!seen.has(s.key)) {
        seen.add(s.key)
        sessions.value.push(s)
      }
    }
    recomputeTotals()
  } catch {
    // 会话 API 不可用时静默降级（保持任务列表可用）。
    sessions.value = []
    sessionsTotal.value = 0
    totalTokens.value = 0
    totalMessages.value = 0
  } finally {
    sessionsLoading.value = false
  }
}

/** 是否还有更多会话可分页加载（P2-4）。 */
function hasMoreSessions(): boolean {
  return sessions.value.length < sessionsTotal.value
}

/** 是否正在创建新会话（防重复点击）。 */
const creatingSession = ref(false)

/**
 * 新建会话（POST /api/v2/sessions）。
 *
 * 后端生成 ui_ 前缀的 session_id 并注册 UI channel sk_v1_ key；
 * 前端把新会话插入列表头部、跳转到 /threads/{session_id}——
 * ThreadView 发消息时以 session_id 作为 chatID/taskID 触发 agent（架构 6.2）。
 */
async function handleCreateSession(): Promise<void> {
  if (creatingSession.value) return
  creatingSession.value = true
  try {
    const created = await createSession()
    const sid = created.session_id
    if (!sid) return
    // 新会话插入列表头部，保持列表可见。
    sessions.value.unshift({
      id: sid,
      key: created.session_key,
      title: created.title || '新会话',
      message_count: 0,
      token_count: 0,
    })
    sessionsTotal.value += 1
    recomputeTotals()
    emit('select', sid)
    router.push({ path: `/threads/${encodeURIComponent(sid)}` })
  } catch {
    // 创建失败保持现状（会话 API 不可用时静默降级）。
  } finally {
    creatingSession.value = false
  }
}

onMounted(() => {
  void loadSessions(0)
})

/** 任务状态 → StatusPill 合法状态映射。 */
function pillState(status: string): 'connected' | 'running' | 'completed' | 'failed' | 'queued' {
  switch (status) {
    case 'Running':
    case 'Assigned':
      return 'running'
    case 'Completed':
      return 'completed'
    case 'Failed':
    case 'Escalated':
    case 'Cancelled':
      return 'failed'
    case 'Created':
    case 'Queued':
    case 'Paused':
    case 'Blocked':
    case 'Recovering':
    case 'Aggregating':
    default:
      return 'queued'
  }
}

/** 截断标题（描述过长时保留前 48 字符）。 */
function truncate(text: string, max = 48): string {
  const t = text.trim()
  return t.length > max ? `${t.slice(0, max)}…` : t
}

function selectTask(taskId: string): void {
  emit('select', taskId)
  router.push({ path: `/threads/${encodeURIComponent(taskId)}` })
}

/**
 * 问题4：ui_ 会话等非任务会话可恢复。
 *
 * 新建会话（ui_ 前缀）不在 scheduler 任务里 → cluster.tasks 中找不到，
 * 若左侧栏只渲染任务列表，用户离开后无法点回该会话。这里对 sessions 列表项
 * 提供点击跳转（/threads/{session_id}），使非任务会话同样可恢复。
 */
function selectSession(sessionId: string): void {
  if (!sessionId) return
  emit('select', sessionId)
  router.push({ path: `/threads/${encodeURIComponent(sessionId)}` })
}
</script>

<template>
  <!-- 问题3：折叠 w-64/w-12 + transition；折叠后仅显示图标（tab 图标 + 新建按钮）。 -->
  <aside
    class="flex h-full shrink-0 flex-col border-r border-border bg-surface transition-all duration-200"
    :class="collapsed ? 'w-12' : 'w-64'"
    aria-label="会话侧栏"
    data-testid="thread-sidebar"
  >
    <!-- 顶部 header：折叠按钮 + 标题/新建按钮（折叠态仅图标）。 -->
    <div
      class="flex h-12 shrink-0 items-center border-b border-border px-2"
      data-testid="thread-sidebar-header"
    >
      <button
        type="button"
        class="cursor-pointer rounded-md p-1 text-text/60 transition-colors hover:bg-accent/10 hover:text-text"
        :title="collapsed ? '展开侧栏' : '收起侧栏'"
        data-testid="thread-sidebar-toggle"
        @click="toggleSidebar"
      >
        {{ collapsed ? '»' : '☰' }}
      </button>
      <template v-if="!collapsed">
        <span class="ml-1 text-sm font-semibold text-text">工作台</span>
        <div class="ml-auto flex items-center gap-2">
          <button
            type="button"
            class="rounded border border-border/60 px-1.5 py-0.5 text-[10px] text-text/60 transition-colors hover:bg-accent/10 hover:text-text disabled:opacity-50"
            :disabled="creatingSession"
            data-testid="session-create"
            :title="creatingSession ? '创建中…' : '新建会话'"
            @click="handleCreateSession"
          >
            {{ creatingSession ? '创建中…' : '＋ 新建' }}
          </button>
        </div>
      </template>
      <!-- 折叠态：新建按钮图标（保留在 header 右侧）。 -->
      <template v-else>
        <button
          type="button"
          class="ml-auto cursor-pointer rounded-md p-1 text-text/60 transition-colors hover:bg-accent/10 hover:text-text"
          :disabled="creatingSession"
          data-testid="session-create-icon"
          :title="creatingSession ? '创建中…' : '新建会话'"
          @click="handleCreateSession"
        >
          {{ creatingSession ? '…' : '＋' }}
        </button>
      </template>
    </div>

    <!-- tab 按钮组（对话 | 任务），折叠态仅图标。 -->
    <div
      class="flex shrink-0 items-center gap-1 border-b border-border px-2 py-1"
      :class="collapsed ? 'justify-center' : ''"
      data-testid="thread-sidebar-tabs"
    >
      <button
        v-for="tab in tabs"
        :key="tab.key"
        type="button"
        class="flex cursor-pointer items-center gap-1 rounded-md px-2 py-1 text-xs transition-colors"
        :class="activePanel === tab.key
          ? 'bg-accent/15 text-accent'
          : 'text-text/60 hover:bg-accent/10 hover:text-text'"
        :data-testid="`thread-tab-${tab.key}`"
        :title="tab.label"
        @click="activePanel = tab.key"
      >
        <span class="text-xs">{{ tab.icon }}</span>
        <span v-show="!collapsed">{{ tab.label }}</span>
      </button>
    </div>

    <div class="flex-1 overflow-y-auto p-2">
      <!-- ── 对话 tab：会话列表（C-3 过滤 chatroom: 伪条目） ───────────── -->
      <template v-if="activePanel === 'conversations'">
        <EmptyState
          v-if="!sessionsLoading && sessions.length === 0"
          title="暂无会话"
          description="点击「＋ 新建」开始对话。"
        />
        <template v-else>
          <!-- 阶段 C（C4）：会话 token/大小展示 -->
          <div
            v-if="sessions.length > 0 || sessionsLoading"
            class="mt-1"
            data-testid="session-stats"
          >
            <div class="flex items-center justify-between px-1">
              <span class="text-xs font-medium text-text/70">会话统计</span>
              <span v-if="sessionsLoading" class="text-text/40">
                <Spinner size="sm" />
              </span>
              <span v-else class="text-[10px] text-text/40">{{ sessions.length }}</span>
            </div>
            <div v-if="!sessionsLoading && sessions.length > 0" class="mt-1 space-y-1">
              <div class="flex items-center justify-between rounded-md bg-surface/60 px-2 py-1">
                <span class="text-[10px] text-text/40">token 总计</span>
                <span class="text-[10px] font-mono text-text/70">{{ formatTokenCount(totalTokens) }}</span>
              </div>
              <div class="flex items-center justify-between rounded-md bg-surface/60 px-2 py-1">
                <span class="text-[10px] text-text/40">消息总计</span>
                <span class="text-[10px] font-mono text-text/70">{{ totalMessages }}</span>
              </div>
              <ul class="space-y-1">
                <li
                  v-for="s in sessions"
                  :key="s.key"
                  class="cursor-pointer rounded-md px-2 py-1 transition-colors hover:bg-accent/10"
                  :class="s.id === activeTaskId ? 'bg-accent/15' : ''"
                  :title="`${s.title || s.id || s.key}\n点击恢复会话`"
                  role="button"
                  :data-testid="`sidebar-session-${s.id}`"
                  @click="selectSession(s.id || s.key)"
                >
                  <div class="flex items-center justify-between gap-1">
                    <span class="truncate text-[10px] text-text/70">{{ s.title || s.id || s.key }}</span>
                    <span class="shrink-0 text-[10px] font-mono text-text/40">{{ formatTokenCount(s.token_count) }}</span>
                  </div>
                  <div class="text-[10px] text-text/30">
                    {{ s.message_count }} 条 · {{ s.key.slice(0, 8) }}…
                  </div>
                </li>
              </ul>
              <button
                v-if="hasMoreSessions()"
                type="button"
                class="w-full rounded-md border border-border/60 px-2 py-1 text-[10px] text-text/60 transition-colors hover:bg-accent/10 hover:text-text"
                :disabled="sessionsLoading"
                data-testid="session-load-more"
                @click="loadSessions(sessions.length)"
              >
                {{ sessionsLoading ? '加载中…' : `加载更多（${sessions.length}/${sessionsTotal}）` }}
              </button>
            </div>
          </div>
        </template>
      </template>

      <!-- ── 任务 tab：全部任务（D-1） ─────────────────────────────────── -->
      <template v-else>
        <div class="mb-1 flex items-center justify-between px-1">
          <span class="text-xs font-medium text-text/70">任务</span>
          <span v-if="loading" class="text-text/40">
            <Spinner size="sm" />
          </span>
          <span v-else class="text-[10px] text-text/40">{{ (tasks ?? []).length }}</span>
        </div>
        <EmptyState
          v-if="!loading && (tasks ?? []).length === 0"
          title="暂无任务"
          description="集群中还没有任务。"
        />
        <ul v-else class="space-y-1">
          <li
            v-for="task in tasks ?? []"
            :key="task.id"
            class="cursor-pointer rounded-md px-3 py-2 transition-colors hover:bg-accent/10"
            :class="task.id === activeTaskId ? 'bg-accent/15' : ''"
            role="button"
            :data-testid="`sidebar-item-${task.id}`"
            @click="selectTask(task.id)"
          >
            <div class="flex items-center justify-between gap-2">
              <span class="truncate text-sm font-medium text-text">
                {{ truncate(task.instruction) }}
              </span>
              <StatusPill :state="pillState(task.status)" class="shrink-0" />
            </div>
            <div class="mt-0.5 truncate text-xs text-text/40">#{{ task.id }}</div>
          </li>
        </ul>
      </template>
    </div>
  </aside>
</template>
