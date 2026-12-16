export interface RagRuntimeCapabilities {
  graphAvailable: boolean
  vectorAvailable: boolean
}

export type RagRebuildStatus =
  | 'queued'
  | 'running'
  | 'paused'
  | 'completed'
  | 'failed'
  | 'cancelled'
  | 'idle'

export function normalizeRagRebuildStatus(value: unknown): RagRebuildStatus {
  const status = typeof value === 'string' ? value.trim().toLowerCase() : ''
  if (status === 'pending') return 'queued'
  if (status === 'done') return 'completed'
  if (
    status === 'queued' || status === 'running' || status === 'paused' ||
    status === 'completed' || status === 'failed' || status === 'cancelled'
  ) {
    return status
  }
  return 'idle'
}

export function isRagRebuildActive(status: RagRebuildStatus): boolean {
  return status === 'queued' || status === 'running' || status === 'paused'
}

export function parseRagRuntimeCapabilities(payload: unknown): RagRuntimeCapabilities {
  const root = isRecord(payload) ? payload : {}
  const sidecar = isRecord(root.sidecar) ? root.sidecar : {}
  const capabilities = isRecord(sidecar.capabilities) ? sidecar.capabilities : {}
  const services = isRecord(capabilities.services) ? capabilities.services : {}
  const neo4j = isRecord(services.neo4j) ? services.neo4j : {}
  const qdrant = isRecord(services.qdrant) ? services.qdrant : {}

  return {
    graphAvailable: neo4j.enabled === true,
    vectorAvailable: qdrant.enabled === true,
  }
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return Boolean(value) && typeof value === 'object' && !Array.isArray(value)
}
