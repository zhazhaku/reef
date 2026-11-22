/**
 * api/config.ts — GET/PUT /api/v2/config。
 *
 * 后端 handleV2Config 返回任意 JSON 配置对象（无固定 schema），
 * 故此处使用宽松 Record<string, unknown>，并保留获取原始对象的通道。
 */

import { http } from './http'

/** 集群配置（结构随后端演化，使用宽松记录）。 */
export type ClusterConfig = Record<string, unknown>

/** 获取配置。 */
export function fetchConfig(signal?: AbortSignal): Promise<ClusterConfig> {
  return http.get<ClusterConfig>('/config', { signal })
}

/** 更新配置（PUT）。 */
export function updateConfig(patch: ClusterConfig): Promise<ClusterConfig> {
  return http.put<ClusterConfig>('/config', patch)
}
