/**
 * types/client.ts — 客户端领域类型。
 *
 * 对应后端 pkg/reef/server/ui/ui.go 的 V2ClientResponse / V2ClientDetailResponse。
 */

/** 客户端列表项（V2ClientResponse；load 字段在列表接口中命名为 load）。 */
export interface ClientInfo {
  id: string
  role: string
  skills: string[]
  state: string
  load: number
  last_heartbeat: number
}

/** 客户端详情（V2ClientDetailResponse；load 字段命名为 current_load）。 */
export interface ClientDetail {
  id: string
  role: string
  skills: string[]
  providers?: string[]
  capacity: number
  current_load: number
  state: string
  last_heartbeat: number
  current_task_id?: string
}

/** 客户端在线状态判定辅助。 */
export function isClientOnline(client: Pick<ClientInfo, 'state'>): boolean {
  return client.state === 'connected' || client.state === 'online'
}
