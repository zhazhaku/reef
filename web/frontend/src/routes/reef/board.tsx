// Task whiteboard view.
//
// Three panels, each answering one question an operator actually asks:
//
//   1. What is happening          -> derived task table (state, owner, lease)
//   2. Can I trust this view      -> ledger integrity + event cursor
//   3. Is anything waiting on me  -> needs-human queue
//
// Everything is read from /api/v2/board/*, which replays an append-only event
// log. There is no "refresh state" button that mutates anything: the only write
// this page performs is recording a human decision.
import { Fragment, useCallback, useEffect, useMemo, useState } from "react"
import { useTranslation } from "react-i18next"
import { IconAlertTriangle, IconRefresh, IconShieldCheck, IconShieldX } from "@tabler/icons-react"
import {
  type BoardClaim,
  type BoardEvent,
  type BoardTask,
  type BoardVerifyResponse,
  fetchBoardClaims,
  fetchBoardEvents,
  fetchBoardNeedsHuman,
  fetchBoardTasks,
  fetchBoardVerify,
  formatLeaseRemaining,
  leaseRemainingPercent,
  submitBoardDecision,
} from "@/api/board"
import { launcherFetch } from "@/api/http"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Skeleton } from "@/components/ui/skeleton"
import { createFileRoute } from "@tanstack/react-router"

export const Route = createFileRoute("/reef/board")({
  component: ReefBoardPage,
})

/** Colour per derived state. Kept as a lookup so the table stays declarative. */
const STATE_STYLE: Record<string, string> = {
  pending: "bg-slate-500/15 text-slate-600 dark:text-slate-300",
  dispatched: "bg-blue-500/15 text-blue-600 dark:text-blue-300",
  running: "bg-emerald-500/15 text-emerald-600 dark:text-emerald-300",
  paused: "bg-amber-500/15 text-amber-600 dark:text-amber-300",
  done: "bg-emerald-600/15 text-emerald-700 dark:text-emerald-400",
  failed: "bg-rose-500/15 text-rose-600 dark:text-rose-300",
  cancelled: "bg-zinc-500/15 text-zinc-600 dark:text-zinc-300",
  needs_human: "bg-violet-500/15 text-violet-600 dark:text-violet-300",
}

function StateBadge({ state }: { state: string }) {
  const cls = STATE_STYLE[state] ?? "bg-muted text-muted-foreground"
  return (
    <span className={`inline-flex items-center rounded px-1.5 py-0.5 text-xs font-medium ${cls}`}>
      {state}
    </span>
  )
}

function StatCard({ label, value, hint }: { label: string; value: number; hint?: string }) {
  return (
    <div className="rounded-lg border bg-card px-3 py-2">
      <div className="text-xs text-muted-foreground">{label}</div>
      <div className="mt-0.5 text-xl font-semibold tabular-nums">{value}</div>
      {hint ? <div className="mt-0.5 text-[11px] text-muted-foreground">{hint}</div> : null}
    </div>
  )
}

function ReefBoardPage() {
  const { t } = useTranslation()
  const [tasks, setTasks] = useState<BoardTask[]>([])
  const [claims, setClaims] = useState<BoardClaim[]>([])
  const [events, setEvents] = useState<BoardEvent[]>([])
  const [verify, setVerify] = useState<BoardVerifyResponse | null>(null)
  const [pending, setPending] = useState<BoardTask[]>([])
  const [leaseTtl, setLeaseTtl] = useState(0)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)
  const [auto, setAuto] = useState(true)
  const [decisionNote, setDecisionNote] = useState<Record<string, string>>({})
  const [now, setNow] = useState(() => Date.now())
  const [selected, setSelected] = useState<string | null>(null)
  const [taskEvents, setTaskEvents] = useState<BoardEvent[]>([])

  // Keep "now" ticking so lease bars decay without refetching.
  const load = useCallback(async () => {
    try {
      const [tasksRes, claimsRes, eventsRes, verifyRes, pendingRes] = await Promise.all([
        fetchBoardTasks(),
        fetchBoardClaims(),
        fetchBoardEvents({ limit: 40 }),
        fetchBoardVerify(),
        fetchBoardNeedsHuman(),
      ])
      setTasks(tasksRes.tasks ?? [])
      setClaims(claimsRes.claims ?? [])
      setLeaseTtl(claimsRes.lease_ttl_ms ?? 0)
      setEvents(eventsRes.events ?? [])
      setVerify(verifyRes)
      setPending(pendingRes.pending ?? [])
      setError(null)
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e))
    } finally {
      setLoading(false)
    }
  }, [])

  useEffect(() => {
    void load()
  }, [load])

  // Poll while the tab is open. 5s is fast enough to watch a lease expire and
  // slow enough not to spam a phone-sized server.
  useEffect(() => {
    if (!auto) return
    const id = window.setInterval(() => void load(), 5000)
    return () => window.clearInterval(id)
  }, [auto, load])

  useEffect(() => {
    const id = window.setInterval(() => setNow(Date.now()), 1000)
    return () => window.clearInterval(id)
  }, [])

  // Drill-down: fetch a single task's full event history on demand, so the
  // table stays cheap even with thousands of events.
  const openTask = useCallback(async (taskId: string) => {
    if (selected === taskId) {
      setSelected(null)
      setTaskEvents([])
      return
    }
    setSelected(taskId)
    setTaskEvents([])
    try {
      const res = await launcherFetch("/api/v2/board/tasks?id=" + encodeURIComponent(taskId))
      const body = await res.json()
      setTaskEvents(body.events ?? [])
    } catch {
      setTaskEvents([])
    }
  }, [selected])

  const stats = useMemo(() => {
    const by: Record<string, number> = {}
    for (const tk of tasks) by[tk.state] = (by[tk.state] ?? 0) + 1
    return {
      total: tasks.length,
      running: by.running ?? 0,
      pending: (by.pending ?? 0) + (by.dispatched ?? 0),
      done: by.done ?? 0,
      failed: by.failed ?? 0,
      needsHuman: pending.length,
    }
  }, [tasks, pending])

  const claimByTask = useMemo(() => {
    const m = new Map<string, BoardClaim>()
    for (const c of claims) m.set(c.task_id, c)
    return m
  }, [claims])

  const decide = useCallback(
    async (taskId: string, decision: string) => {
      const note = decisionNote[taskId] ?? ""
      const res = await submitBoardDecision({ taskId, decision, note, by: "ui" })
      if (!res.ok) {
        setError(res.error ?? "decision failed")
        return
      }
      setDecisionNote((prev) => {
        const next = { ...prev }
        delete next[taskId]
        return next
      })
      void load()
    },
    [decisionNote, load],
  )

  if (loading) {
    return (
      <div className="space-y-3">
        <Skeleton className="h-9 w-64" />
        <div className="grid grid-cols-2 gap-2 sm:grid-cols-3 lg:grid-cols-6">
          {Array.from({ length: 6 }).map((_, i) => (
            <Skeleton key={i} className="h-16" />
          ))}
        </div>
        <Skeleton className="h-64" />
      </div>
    )
  }

  return (
    <div className="space-y-4">
      {/* ── toolbar ───────────────────────────────────────────── */}
      <div className="flex flex-wrap items-center gap-2">
        <h2 className="text-lg font-semibold">{t("reef.board", "任务白板")}</h2>
        {verify ? (
          <span
            className={`inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-xs font-medium ${
              verify.ok
                ? "bg-emerald-500/15 text-emerald-600 dark:text-emerald-300"
                : "bg-rose-500/15 text-rose-600 dark:text-rose-300"
            }`}
            title={verify.ok ? "账本 hash 链完整" : (verify.errors ?? []).join("\n")}
          >
            {verify.ok ? (
              <IconShieldCheck className="size-3.5" />
            ) : (
              <IconShieldX className="size-3.5" />
            )}
            {verify.ok ? `${verify.checked} 事件已校验` : "账本被篡改"}
          </span>
        ) : null}
        <span className="ml-auto flex items-center gap-2">
          <label className="flex cursor-pointer items-center gap-1.5 text-xs text-muted-foreground">
            <input
              type="checkbox"
              className="size-3.5"
              checked={auto}
              onChange={(e) => setAuto(e.target.checked)}
            />
            自动刷新
          </label>
          <Button size="sm" variant="outline" onClick={() => void load()}>
            <IconRefresh className="size-4" />
          </Button>
        </span>
      </div>

      {error ? (
        <div className="rounded-md border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-sm text-rose-600 dark:text-rose-300">
          {error}
        </div>
      ) : null}

      {/* ── stats ─────────────────────────────────────────────── */}
      <div className="grid grid-cols-2 gap-2 sm:grid-cols-3 lg:grid-cols-6">
        <StatCard label="任务总数" value={stats.total} />
        <StatCard label="运行中" value={stats.running} />
        <StatCard label="待认领" value={stats.pending} />
        <StatCard label="已完成" value={stats.done} />
        <StatCard label="失败" value={stats.failed} />
        <StatCard label="待人工裁决" value={stats.needsHuman} hint="gate 无法判定" />
      </div>

      {/* ── needs-human queue (only when non-empty) ───────────── */}
      {pending.length > 0 ? (
        <div className="rounded-lg border border-violet-500/40 bg-violet-500/5">
          <div className="flex items-center gap-1.5 border-b border-violet-500/30 px-3 py-2 text-sm font-medium text-violet-700 dark:text-violet-300">
            <IconAlertTriangle className="size-4" />
            待人工裁决（{pending.length}）
          </div>
          <ul className="divide-y divide-violet-500/20">
            {pending.map((p) => (
              <li key={p.task_id} className="space-y-2 px-3 py-2.5">
                <div className="flex flex-wrap items-center gap-2 text-sm">
                  <code className="text-xs">{p.task_id}</code>
                  <StateBadge state={p.state} />
                  {p.owner ? (
                    <span className="text-xs text-muted-foreground">owner: {p.owner}</span>
                  ) : null}
                </div>
                <div className="text-sm text-muted-foreground">{p.human_reason || "—"}</div>
                <div className="flex flex-wrap items-center gap-2">
                  <Input
                    className="h-7 max-w-xs text-xs"
                    placeholder="备注（可选）"
                    value={decisionNote[p.task_id] ?? ""}
                    onChange={(e) =>
                      setDecisionNote((prev) => ({ ...prev, [p.task_id]: e.target.value }))
                    }
                  />
                  <Button size="sm" onClick={() => void decide(p.task_id, "accept")}>
                    接受
                  </Button>
                  <Button
                    size="sm"
                    variant="outline"
                    onClick={() => void decide(p.task_id, "reject")}
                  >
                    驳回
                  </Button>
                </div>
              </li>
            ))}
          </ul>
        </div>
      ) : null}

      {/* ── task table ────────────────────────────────────────── */}
      <div className="rounded-lg border">
        <div className="border-b px-3 py-2 text-sm font-medium">任务状态（从事件推导）</div>
        {tasks.length === 0 ? (
          <div className="px-3 py-8 text-center text-sm text-muted-foreground">
            账本中还没有任务事件
          </div>
        ) : (
          <div className="overflow-x-auto">
            <table className="w-full text-sm">
              <thead className="bg-muted/40 text-xs text-muted-foreground">
                <tr>
                  <th className="px-3 py-1.5 text-left font-medium">任务</th>
                  <th className="px-3 py-1.5 text-left font-medium">状态</th>
                  <th className="px-3 py-1.5 text-left font-medium">持有者</th>
                  <th className="px-3 py-1.5 text-left font-medium">租约</th>
                  <th className="px-3 py-1.5 text-right font-medium">尝试</th>
                  <th className="px-3 py-1.5 text-right font-medium">事件</th>
                  <th className="px-3 py-1.5 text-left font-medium">最后事件</th>
                </tr>
              </thead>
              <tbody className="divide-y">
                {tasks.map((tk) => {
                  const claim = claimByTask.get(tk.task_id)
                  const pct = leaseRemainingPercent(tk.lease_until, leaseTtl, now)
                  const isOpen = selected === tk.task_id
                  return (
                    <Fragment key={tk.task_id}>
                      <tr
                        className="cursor-pointer hover:bg-muted/30"
                        onClick={() => void openTask(tk.task_id)}
                      >
                        <td className="px-3 py-1.5">
                          <code className="text-xs">{tk.task_id}</code>
                        </td>
                        <td className="px-3 py-1.5">
                          <StateBadge state={tk.state} />
                        </td>
                        <td className="px-3 py-1.5 text-xs">
                          {tk.owner || claim?.client_id || "—"}
                        </td>
                        <td className="px-3 py-1.5">
                          {tk.lease_until ? (
                            <div className="flex items-center gap-1.5">
                              <div className="h-1.5 w-16 overflow-hidden rounded-full bg-muted">
                                <div
                                  className={`h-full ${
                                    pct > 50
                                      ? "bg-emerald-500"
                                      : pct > 20
                                        ? "bg-amber-500"
                                        : "bg-rose-500"
                                  }`}
                                  style={{ width: `${pct}%` }}
                                />
                              </div>
                              <span className="text-[11px] tabular-nums text-muted-foreground">
                                {formatLeaseRemaining(tk.lease_until, now)}
                              </span>
                            </div>
                          ) : (
                            <span className="text-xs text-muted-foreground">—</span>
                          )}
                        </td>
                        <td className="px-3 py-1.5 text-right tabular-nums">{tk.attempt}</td>
                        <td className="px-3 py-1.5 text-right tabular-nums">{tk.event_count}</td>
                        <td className="px-3 py-1.5 text-xs text-muted-foreground">
                          {tk.last_event}
                        </td>
                      </tr>
                      {isOpen ? (
                        <tr>
                          <td colSpan={7} className="bg-muted/20 px-3 py-2">
                            {taskEvents.length === 0 ? (
                              <div className="text-xs text-muted-foreground">加载中…</div>
                            ) : (
                              <ol className="space-y-1">
                                {taskEvents.map((ev) => (
                                  <li key={ev.seq} className="flex gap-2 text-xs">
                                    <span className="w-10 shrink-0 text-right tabular-nums text-muted-foreground">
                                      #{ev.seq}
                                    </span>
                                    <span className="w-40 shrink-0 font-medium">{ev.type}</span>
                                    <span className="w-28 shrink-0 text-muted-foreground">
                                      {ev.client_id || ev.actor || "—"}
                                    </span>
                                    <span className="truncate text-muted-foreground">
                                      {ev.payload ? JSON.stringify(ev.payload) : ""}
                                    </span>
                                  </li>
                                ))}
                              </ol>
                            )}
                          </td>
                        </tr>
                      ) : null}
                    </Fragment>
                  )
                })}
              </tbody>
            </table>
          </div>
        )}
      </div>

      {/* ── recent events ─────────────────────────────────────── */}
      <div className="rounded-lg border">
        <div className="flex items-center justify-between border-b px-3 py-2">
          <span className="text-sm font-medium">最近事件</span>
          {verify ? (
            <span className="text-[11px] text-muted-foreground">
              seq {verify.first_seq}–{verify.last_seq} · tip {verify.tip_hash.slice(0, 8)}
            </span>
          ) : null}
        </div>
        {events.length === 0 ? (
          <div className="px-3 py-6 text-center text-sm text-muted-foreground">暂无事件</div>
        ) : (
          <ul className="max-h-72 divide-y overflow-auto font-mono text-[11px]">
            {events
              .slice()
              .reverse()
              .map((ev) => (
                <li key={ev.seq} className="flex gap-2 px-3 py-1">
                  <span className="w-10 shrink-0 text-right text-muted-foreground">#{ev.seq}</span>
                  <span className="w-44 shrink-0">{ev.type}</span>
                  <span className="w-32 shrink-0 truncate text-muted-foreground">
                    {ev.task_id || "—"}
                  </span>
                  <span className="w-28 shrink-0 truncate text-muted-foreground">
                    {ev.client_id || ev.actor || "—"}
                  </span>
                  <span className="truncate text-muted-foreground">
                    {ev.payload ? JSON.stringify(ev.payload) : ""}
                  </span>
                </li>
              ))}
          </ul>
        )}
      </div>

      {verify && !verify.ok ? (
        <div className="rounded-md border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-xs text-rose-600 dark:text-rose-300">
          <div className="font-medium">账本完整性校验失败</div>
          <ul className="mt-1 list-disc pl-4">
            {(verify.errors ?? []).slice(0, 5).map((e, i) => (
              <li key={i}>{e}</li>
            ))}
          </ul>
        </div>
      ) : null}
    </div>
  )
}
