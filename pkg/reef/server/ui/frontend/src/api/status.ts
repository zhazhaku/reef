/**
 * api/status.ts — GET /api/v2/status。
 */

import { http } from './http'
import type { ClusterStats } from '@/types/status'

/** 拉取集群统计。 */
export function fetchStatus(signal?: AbortSignal): Promise<ClusterStats> {
  return http.get<ClusterStats>('/status', { signal })
}
