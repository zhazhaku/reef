/**
 * stores/clusterStore.ts — 集群状态（server-authoritative 快照 + SSE 投影）。
 *
 * state: stats / tasks / clients / activity
 * action: refreshAll() — 并行拉取四个域的当前快照
 * 事件投影：由 eventsStore 回调调用 applyEvent()（R2 组件接线）。
 */

import { defineStore } from 'pinia'
import type { ClusterStats } from '@/types/status'
import type { TaskDetail } from '@/types/task'
import type { ClientInfo } from '@/types/client'
import type { ActivityEvent } from '@/types/activity'
import type { SSEEventName } from '@/types/event'
import { fetchStatus } from '@/api/status'
import { listTasks } from '@/api/tasks'
import { listClients } from '@/api/clients'
import { fetchActivity } from '@/api/activity'

export interface ClusterState {
  stats: ClusterStats | null
  tasks: TaskDetail[]
  clients: ClientInfo[]
  activity: ActivityEvent[]
  loading: boolean
  /** 最近一次 refreshAll 的错误（null 表示成功）。 */
  error: string | null
  /** 最后刷新时间戳（Unix 毫秒）。 */
  lastUpdated: number
}

export const useClusterStore = defineStore('cluster', {
  state: (): ClusterState => ({
    stats: null,
    tasks: [],
    clients: [],
    activity: [],
    loading: false,
    error: null,
    lastUpdated: 0,
  }),

  getters: {
    isLoaded: (state): boolean => state.stats !== null,
    runningTasks: (state): number => state.stats?.task_stats.running ?? 0,
    connectedClients: (state): number => state.stats?.connected_clients ?? 0,
  },

  actions: {
    /** 并行拉取 status/tasks/clients/activity 快照。 */
    async refreshAll(): Promise<void> {
      this.loading = true
      this.error = null
      try {
        const [stats, tasks, clients, activity] = await Promise.all([
          fetchStatus(),
          listTasks({ limit: 100 }),
          listClients(),
          fetchActivity({ limit: 50 }),
        ])
        this.stats = stats
        this.tasks = tasks.tasks ?? []
        this.clients = clients
        this.activity = activity.events
        this.lastUpdated = Date.now()
      } catch (err) {
        this.error = err instanceof Error ? err.message : String(err)
        // 保留旧快照，避免 UI 闪烁。
      } finally {
        this.loading = false
      }
    },

    /** 单个域刷新（错误隔离）。 */
    async refreshTasks(): Promise<void> {
      try {
        const page = await listTasks({ limit: 100 })
        this.tasks = page.tasks ?? []
        this.lastUpdated = Date.now()
      } catch (err) {
        this.error = err instanceof Error ? err.message : String(err)
      }
    },

    async refreshClients(): Promise<void> {
      try {
        this.clients = await listClients()
        this.lastUpdated = Date.now()
      } catch (err) {
        this.error = err instanceof Error ? err.message : String(err)
      }
    },

    /**
     * SSE 事件投影：由 eventsStore 的 handler 调用。
     * 支持 stats_update / task_update / client_update / activity_event。
     */
    applyEvent(eventName: SSEEventName, data: unknown): void {
      switch (eventName) {
        case 'stats_update': {
          this.stats = data as ClusterStats
          break
        }
        case 'task_update': {
          const update = data as TaskDetail
          const idx = this.tasks.findIndex((t) => t.id === update.id)
          if (idx >= 0) {
            this.tasks[idx] = { ...this.tasks[idx], ...update }
          } else {
            this.tasks.unshift(update)
          }
          break
        }
        case 'client_update': {
          const update = data as ClientInfo
          const idx = this.clients.findIndex((c) => c.id === update.id)
          if (idx >= 0) {
            this.clients[idx] = { ...this.clients[idx], ...update }
          } else {
            this.clients.push(update)
          }
          break
        }
        case 'activity_event': {
          const ev = data as ActivityEvent
          if (ev && typeof ev.id === 'string') {
            this.activity = [ev, ...this.activity].slice(0, 50)
          }
          break
        }
        default:
          break
      }
    },
  },
})
