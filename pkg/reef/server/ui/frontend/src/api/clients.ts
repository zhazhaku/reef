/**
 * api/clients.ts — GET /api/v2/clients、GET /api/v2/client/{id}。
 *
 * 注意：路由为 /api/v2/clients（列表）与 /api/v2/client/{id}（详情，单数）。
 */

import { http } from './http'
import type { ClientInfo, ClientDetail } from '@/types/client'

/** 客户端列表。 */
export function listClients(signal?: AbortSignal): Promise<ClientInfo[]> {
  return http.get<ClientInfo[]>('/clients', { signal })
}

/** 客户端详情（/api/v2/client/{id}）。 */
export function getClient(clientId: string, signal?: AbortSignal): Promise<ClientDetail> {
  return http.get<ClientDetail>(`/client/${encodeURIComponent(clientId)}`, { signal })
}
