/**
 * api/activity.ts — GET /api/v2/activity。
 */

import { http } from './http'
import type { ActivityPage, ActivityParams } from '@/types/activity'

/** 活动流（支持 ?type=task 过滤与 limit）。 */
export function fetchActivity(params: ActivityParams = {}, signal?: AbortSignal): Promise<ActivityPage> {
  return http.get<ActivityPage>('/activity', { query: { ...params }, signal })
}
