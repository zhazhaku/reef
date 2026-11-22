// Task whiteboard API client.
//
// The board is the append-only ledger view of task execution: every claim,
// renewal, expiry and completion is an event, and task state is *derived* by
// replaying those events. Nothing here exposes a mutable "status" field — if
// the UI shows "running", it is because a claim event says so and no later
// event has superseded it.
import { launcherFetch } from "@/api/http"

const BASE = "/api/v2/board"

/** One derived task view, computed server-side from the event log. */
export interface BoardTask {
  task_id: string
  /** pending | dispatched | running | paused | done | failed | cancelled | needs_human */
  state: string
  owner?: string
  /** unix millis */
  lease_until?: number
  attempt: number
  created_at: number
  updated_at: number
  event_count: number
  last_event: string
  needs_human: boolean
  human_reason?: string
  detail?: Record<string, unknown>
}

export interface BoardTasksResponse {
  tasks: BoardTask[]
  count: number
}

/** A live lease: who holds a task right now and until when. */
export interface BoardClaim {
  task_id: string
  client_id: string
  claimed_at: number
  lease_until: number
  attempt: number
  last_renew: number
}

export interface BoardClaimsResponse {
  claims: BoardClaim[]
  count: number
  lease_ttl_ms: number
  renew_win_ms: number
}

/** One immutable ledger entry. */
export interface BoardEvent {
  seq: number
  ts: number
  type: string
  task_id?: string
  client_id?: string
  actor?: string
  payload?: Record<string, unknown>
  prev: string
  hash: string
}

export interface BoardEventsResponse {
  events: BoardEvent[]
  count: number
  tip_seq: number
  tip_hash: string
}

export interface BoardVerifyResponse {
  ok: boolean
  checked: number
  first_seq: number
  last_seq: number
  errors?: string[] | null
  tip_seq: number
  tip_hash: string
  dir: string
}

export interface BoardNeedsHumanResponse {
  pending: BoardTask[]
  count: number
}

export async function fetchBoardTasks(): Promise<BoardTasksResponse> {
  const res = await launcherFetch(BASE + "/tasks")
  return res.json()
}

export async function fetchBoardTask(id: string): Promise<{
  ok: boolean
  task: BoardTask
  events: BoardEvent[]
  event_count: number
  error?: string
}> {
  const res = await launcherFetch(BASE + "/tasks?id=" + encodeURIComponent(id))
  return res.json()
}

export async function fetchBoardClaims(): Promise<BoardClaimsResponse> {
  const res = await launcherFetch(BASE + "/claims")
  return res.json()
}

export async function fetchBoardEvents(opts: {
  since?: number
  limit?: number
  taskId?: string
  type?: string
} = {}): Promise<BoardEventsResponse> {
  const params = new URLSearchParams()
  if (opts.since) params.set("since", String(opts.since))
  if (opts.limit) params.set("limit", String(opts.limit))
  if (opts.taskId) params.set("task_id", opts.taskId)
  if (opts.type) params.set("type", opts.type)
  const qs = params.toString()
  const res = await launcherFetch(BASE + "/events" + (qs ? "?" + qs : ""))
  return res.json()
}

export async function fetchBoardVerify(): Promise<BoardVerifyResponse> {
  const res = await launcherFetch(BASE + "/verify")
  return res.json()
}

export async function fetchBoardNeedsHuman(): Promise<BoardNeedsHumanResponse> {
  const res = await launcherFetch(BASE + "/needs-human")
  return res.json()
}

/** Record a human decision for a task a gate could not adjudicate. */
export async function submitBoardDecision(input: {
  taskId: string
  decision: string
  note?: string
  by?: string
}): Promise<{ ok: boolean; error?: string }> {
  const res = await launcherFetch(BASE + "/decisions", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      task_id: input.taskId,
      decision: input.decision,
      note: input.note ?? "",
      by: input.by ?? "ui",
    }),
  })
  return res.json()
}

/**
 * Budget of a lease, in percent. Returns 0 when the lease is unknown or has
 * already lapsed, so callers can render a single progress bar without special
 * cases.
 *
 * This is deliberately computed from wall-clock time rather than from a
 * server-reported countdown: a stale countdown would keep rendering "12 min
 * left" long after the lease was reclaimed.
 */
export function leaseRemainingPercent(
  leaseUntil: number | undefined,
  ttlMs: number,
  now = Date.now(),
): number {
  if (!leaseUntil || !ttlMs || ttlMs <= 0) return 0
  const remaining = leaseUntil - now
  if (remaining <= 0) return 0
  if (remaining >= ttlMs) return 100
  return Math.round((remaining / ttlMs) * 100)
}

/** Human-readable remaining lease time, e.g. "3m12s". */
export function formatLeaseRemaining(leaseUntil: number | undefined, now = Date.now()): string {
  if (!leaseUntil) return "—"
  const ms = leaseUntil - now
  if (ms <= 0) return "0s"
  const totalSec = Math.floor(ms / 1000)
  const m = Math.floor(totalSec / 60)
  const s = totalSec % 60
  return m > 0 ? `${m}m${String(s).padStart(2, "0")}s` : `${s}s`
}
