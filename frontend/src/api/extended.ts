import api from './client'
import { openAuthenticatedSSE } from './sse'
import type { SSEConnection } from './sse'

export type TaskListParams = {
  page?: number
  page_size?: number
  status?: string
  task_type?: string
  /** @deprecated Use task_type. Kept for callers compiled against older versions. */
  type?: string
}
export type TaskStreamSnapshot = {
  data?: any[]
  pagination?: { page?: number; page_size?: number; total?: number; total_pages?: number }
  stats?: any
  sent_at?: string
  error?: string
}

function normalizeTaskListParams(params?: TaskListParams): Record<string, string | number> {
  if (!params) return {}
  const { type, task_type, ...rest } = params
  const normalized: Record<string, string | number> = { ...rest }
  const canonicalType = task_type || type
  if (canonicalType) normalized.task_type = canonicalType
  return normalized
}

export const taskApi = {
  list: (projectId?: string, params?: TaskListParams) =>
    api.get(projectId ? `/projects/${projectId}/tasks` : '/tasks', { params: normalizeTaskListParams(params) }),
  stats: (projectId?: string) => api.get(projectId ? `/projects/${projectId}/tasks/stats` : '/tasks/stats'),
  stream: (
    projectId?: string,
    params?: TaskListParams,
    onSnapshot?: (snapshot: TaskStreamSnapshot) => void,
    onError?: (error: unknown) => void,
  ): SSEConnection => {
    const query = new URLSearchParams()
    for (const [key, value] of Object.entries(normalizeTaskListParams(params))) {
      if (value !== undefined && value !== null && value !== '') {
        query.set(key, String(value))
      }
    }
    const path = projectId ? `/api/projects/${projectId}/tasks/stream` : '/api/tasks/stream'
    const queryString = query.toString()
    return openAuthenticatedSSE(`${path}${queryString ? `?${queryString}` : ''}`, {
      reconnect: true,
      onMessage: (event) => {
        if (event.event !== 'snapshot' && event.event !== 'task_error') return
        try {
          onSnapshot?.(JSON.parse(event.data))
        } catch (error) {
          console.error('Task stream parse error:', error)
        }
      },
      onError,
    })
  },
  get: (id: string, includePromptPreview = false) => api.get(`/tasks/${id}`, {
    params: includePromptPreview ? { include_prompt_preview: true } : undefined,
  }),
  enqueue: (data: any) => api.post('/tasks', data),
  pause: (id: string) => api.post(`/tasks/${id}/pause`),
  resume: (id: string, contextHint?: string) => api.post(`/tasks/${id}/resume`, contextHint ? { context_hint: contextHint } : {}),
  cancel: (id: string) => api.post(`/tasks/${id}/cancel`),
  retry: (id: string) => api.post(`/tasks/${id}/retry`),
  updatePayload: (id: string, payload: unknown, expected_revision?: string) =>
    api.put(`/tasks/${id}/payload`, { payload, expected_revision }),
}

// Resource Ledger (InkOS particle_ledger)
export const resourceApi = {
  list: (projectId: string) => api.get(`/projects/${projectId}/resources`),
  get: (id: string) => api.get(`/resources/${id}`),
  create: (projectId: string, data: any) => api.post(`/projects/${projectId}/resources`, data),
  update: (id: string, data: any) => api.put(`/resources/${id}`, data),
  delete: (id: string) => api.delete(`/resources/${id}`),
  recordChange: (resourceId: string, data: any) => api.post(`/resources/${resourceId}/changes`, data),
  listChanges: (resourceId: string) => api.get(`/resources/${resourceId}/changes`),
}

// Vocab Fatigue Stats
export const vocabApi = {
  getStats: (projectId: string, topN = 50) =>
    api.get(`/projects/${projectId}/quality/vocab-stats?top=${topN}`),
}

// Webhook Notifications
export const webhookApi = {
  list: (projectId: string) => api.get(`/projects/${projectId}/webhooks`),
  create: (projectId: string, data: any) => api.post(`/projects/${projectId}/webhooks`, data),
  update: (id: string, data: any) => api.put(`/webhooks/${id}`, data),
  delete: (id: string) => api.delete(`/webhooks/${id}`),
}

// ── LangGraph Agent ─────────────────────────────────────────────────────────
export type AgentErrorStatus = {
  error?: string
  error_code?: string
  provider_status?: number
  retry_after_seconds?: number
  preserve_task_attempt?: boolean
}

export function getAgentErrorMessage(
  status: AgentErrorStatus | null | undefined,
  fallback = '智能体执行失败',
): string {
  const raw = String(status?.error || '').trim()
  const http = Number(status?.provider_status || 0)
  const suffix = http >= 400 ? `（HTTP ${http}）` : ''
  const retrySeconds = Number(status?.retry_after_seconds || 0)
  const retryHint = Number.isFinite(retrySeconds) && retrySeconds > 0
    ? `，建议约${retrySeconds >= 60 ? `${Math.ceil(retrySeconds / 60)}分钟` : `${Math.ceil(retrySeconds)}秒`}后重试`
    : ''
  switch (status?.error_code) {
    case 'llm_provider_configuration':
      return `模型配置或权限不可用${suffix}，请检查高级配置后重试`
    case 'llm_provider_temporary':
      return `模型服务暂时不可用${suffix}，自动切换和重试已用尽${retryHint}`
    case 'llm_provider_request':
      return `当前候选模型不可用${suffix}，自动切换已用尽${retryHint}`
    case 'llm_semantic_output':
      return '模型未返回可用的结构化结果，内容修复次数已用尽'
    default:
      return raw || fallback
  }
}

export const agentApi = {
  /** Start an agent session (returns { session_id }). */
  run: (projectId: string, data: {
    task_type: string
    project_id: string
    chapter_num?: number
    outline_hint?: string
    style_profile?: Record<string, any>
    llm_profile_id?: string
    [key: string]: any
  }) => api.post(`/projects/${projectId}/agent/run`, data),

  /** Poll session status. */
  status: (sessionId: string) => api.get(`/agent/sessions/${sessionId}/status`),

  /**
   * Open an SSE stream for the agent session.
   * Calls onChunk for each token/event, onDone when finished.
   * Returns a closeable authenticated stream connection.
   */
  stream: (
    sessionId: string,
    onChunk: (data: any) => void,
    onDone: () => void,
    signal?: AbortSignal,
  ): SSEConnection => {
    const url = `/api/agent/sessions/${sessionId}/stream`
    let finished = false
    let connection: SSEConnection
    const finish = () => {
      if (finished) return
      finished = true
      connection?.close()
      onDone()
    }
    connection = openAuthenticatedSSE(url, {
      signal,
      onMessage: (event) => {
        if (event.event !== 'message') return
        try {
          const payload = JSON.parse(event.data)
          if (payload.done || payload.status === 'done' || payload.status === 'error' || payload.error) {
            finish()
          } else {
            onChunk(payload)
          }
        } catch { /* ignore non-JSON frames */ }
      },
      onError: finish,
    })
    if (signal) signal.addEventListener('abort', finish, { once: true })
    return connection
  },

  runBatch: (projectId: string, data: {
    chapter_nums: number[]
    outline_hints?: Record<string, string>
    llm_profile_id?: string
    max_retries?: number
    min_quality_score?: number
  }) => api.post(`/projects/${projectId}/agent/batch-run`, data),

  batchStatus: (batchId: string) => api.get(`/agent/batch/${batchId}/status`),
}

// ── Knowledge Graph (Neo4j via Python sidecar) ───────────────────────────────
export const graphApi = {
  /** Get all entities + relationships for a project as a graph. */
  entities: (projectId: string) =>
    api.get(`/projects/${projectId}/graph/entities`),

  /** Execute a read-only Cypher query. */
  query: (projectId: string, data: { cypher: string; params?: Record<string, any> }) =>
    api.post(`/projects/${projectId}/graph/query`, data),

  /** Validate a canonical entity and queue a project graph snapshot sync. */
  upsert: (projectId: string, data: {
    entity_type: 'Character' | 'Rule' | 'Foreshadowing'
    entity_id: string
  }) => api.post(`/projects/${projectId}/graph/upsert`, data),

  /**
   * Batch-sync all PG entities for this project into Neo4j.
   * Safe: uses single SELECT per table + batch upsert (no N+1).
   */
  sync: (projectId: string) =>
    api.post(`/projects/${projectId}/graph/sync`),
}

// ── Vector Store (Qdrant via Python sidecar) ─────────────────────────────────
export const vectorApi = {
  /** Get per-collection statistics for a project. */
  status: (projectId: string) =>
    api.get(`/projects/${projectId}/vector/status`),

  /** Rebuild / re-index all vectors for a project. */
  rebuild: (projectId: string, data?: { force?: boolean }) =>
    api.post(`/projects/${projectId}/vector/rebuild`, data ?? {}),

  /** Semantic search across one or more collections. */
  search: (projectId: string, data: {
    query: string
    collections?: string[]
    top_k?: number
    score_threshold?: number
  }) => api.post(`/projects/${projectId}/vector/search`, data),
}

// ── System Settings ──────────────────────────────────────────────────────────
// Manages app-level key-value settings stored in the system_settings table.
// encryption_key is write-protected (auto-generated on first boot).
export const systemSettingsApi = {
  /** Get all non-sensitive settings as { key: value } map. */
  getAll: () => api.get('/settings'),
  /** Upsert a single setting. */
  set: (key: string, value: string) => api.put(`/settings/${key}`, { value }),
  /** Delete a setting (resets it to its application default). */
  delete: (key: string) => api.delete(`/settings/${key}`),
}

// ── 33-Dimension Audit ────────────────────────────────────────────────────────
export const auditApi = {
  /** Run a full 33-dimension audit on a chapter. */
  run: (chapterId: string) => api.post(`/chapters/${chapterId}/audit`, {}, { timeout: 300000 }),
  /** Audit and revise, then audit the resulting chapter version again. */
  revise: (chapterId: string, maxRounds = 2, intensity: 'low' | 'medium' | 'high' = 'medium') =>
    api.post(`/chapters/${chapterId}/audit-revise`, {
      max_rounds: maxRounds,
      intensity,
    }, { timeout: 900000 }),
  /** Fetch the latest audit report for a chapter. */
  getReport: (chapterId: string) => api.get(`/chapters/${chapterId}/audit-report`),
}

// ── Anti-AI Rewrite (去AI味) ──────────────────────────────────────────────────
export const antiDetectApi = {
  /** Rewrite chapter content to remove AI-flavor patterns. */
  rewrite: (
    chapterId: string,
    intensity: 'light' | 'medium' | 'heavy' = 'medium',
    text?: string,
    calibrationFeedback?: string,
    calibrationSegments?: Array<{
      start_char_inclusive: number
      end_char_exclusive: number
      classification: 'suspected_ai' | 'ai'
      minimum_compact_chars?: number
      target_compact_chars?: number
      maximum_compact_chars?: number
      scene_beats?: Array<{
        instruction: string
        minimum_compact_chars: number
        target_compact_chars: number
        maximum_compact_chars: number
      }>
    }>,
    contractVerificationMode: 'required' | 'deferred' = 'required',
    returnBestEffort = false,
    calibrationForbiddenPhrases?: string[],
  ) => api.post(`/chapters/${chapterId}/anti-detect`, {
    intensity,
    text,
    calibration_feedback: calibrationFeedback,
    calibration_segments: calibrationSegments,
    contract_verification_mode: contractVerificationMode,
    return_best_effort: returnBestEffort,
    calibration_forbidden_phrases: calibrationForbiddenPhrases,
  }, { timeout: 600000 }),
}

// ── Book Rules (style guide + anti-AI wordlists) ──────────────────────────────
export const bookRulesApi = {
  get: (projectId: string) => api.get(`/projects/${projectId}/book-rules`),
  update: (projectId: string, data: {
    rules_content?: string
    style_guide?: string
    anti_ai_wordlist?: string[]
    banned_patterns?: string[]
  }) => api.put(`/projects/${projectId}/book-rules`, data),
}

// ── Creative Brief (创作简报) ──────────────────────────────────────────────────
export const creativeBriefApi = {
  /** Generate world_bible + book_rules from a free-form creative brief. */
  generate: (projectId: string, data: { brief_text: string; genre?: string }) =>
    api.post(`/projects/${projectId}/creative-brief`, data),
}

// ── Chapter Import (续写已有作品) ─────────────────────────────────────────────
export const importApi = {
  create: (projectId: string, data: {
    source_text: string
    split_pattern?: string
    fanfic_mode?: string | null
  }) => api.post(`/projects/${projectId}/import-chapters`, data),
  list: (projectId: string) => api.get(`/projects/${projectId}/import-chapters`),
  get: (importId: string) => api.get(`/imports/${importId}`),
  process: (importId: string) => api.post(`/imports/${importId}/process`),
}

// ── Fan Fiction ───────────────────────────────────────────────────────────────
export const fanficApi = {
  update: (projectId: string, data: { fanfic_mode?: string | null; fanfic_source_text?: string }) =>
    api.put(`/projects/${projectId}/fanfic`, data),
}

// ── Per-Agent Model Routing ───────────────────────────────────────────────────
export const agentRoutingApi = {
  /** List global agent routes (no project scope). */
  listGlobal: () => api.get('/agent-routes'),
  /** Set a global agent route. */
  setGlobal: (agentType: string, data: { llm_profile_id: string | null }) =>
    api.put(`/agent-routes/${agentType}`, data),
  /** Delete a global agent route. */
  deleteGlobal: (agentType: string) => api.delete(`/agent-routes/${agentType}`),
  /** List project-scoped agent routes (merged with globals). */
  listProject: (projectId: string) => api.get(`/projects/${projectId}/agent-routes`),
  /** Set a project-scoped agent route. */
  setProject: (projectId: string, agentType: string, data: { llm_profile_id: string | null }) =>
    api.put(`/projects/${projectId}/agent-routes/${agentType}`, data),
  /** Delete a project-scoped agent route. */
  deleteProject: (projectId: string, agentType: string) =>
    api.delete(`/projects/${projectId}/agent-routes/${agentType}`),
}

// ── Auto-Write Daemon ─────────────────────────────────────────────────────────
export const autoWriteApi = {
  /** Enable auto-write with given interval, or disable (interval = 0). */
  set: (projectId: string, intervalMinutes: number) =>
    api.put(`/projects/${projectId}/auto-write`, { interval_minutes: intervalMinutes }),
}

// ── Export (extended with EPUB) ───────────────────────────────────────────────
export const exportExtApi = {
  epub: (projectId: string, scope: 'final' | 'working' = 'final') =>
    api.get(`/projects/${projectId}/export/epub`, { params: { scope }, responseType: 'blob' }),
}

// ── Batch Chapter Write ───────────────────────────────────────────────────────
export const batchWriteApi = {
  /** Count-based: enqueue one resumable task that writes chapters strictly in order. */
  generate: (projectId: string, count: number, outlineHints?: string[]) =>
    api.post(`/projects/${projectId}/chapters/batch-generate`, {
      count,
      outline_hints: outlineHints,
    }),

  /** Target-based: fill the project to a total word count with a resumable quality-gated task. */
  generateToTarget: (projectId: string, targetWords: number) =>
    api.post(`/projects/${projectId}/chapters/batch-generate`, {
      target_words: targetWords,
    }),

  /** Volume-based: generate the full, potentially uneven volume range in strict order. */
  generateByVolume: (projectId: string, volumeId: string, outlineHints?: string[]) =>
    api.post(`/projects/${projectId}/chapters/batch-generate`, {
      volume_id: volumeId,
      outline_hints: outlineHints,
    }),
}

// ── Subplot Board ─────────────────────────────────────────────────────────────
export const subplotApi = {
  list: (projectId: string) => api.get(`/projects/${projectId}/subplots`),
  create: (projectId: string, data: any) => api.post(`/projects/${projectId}/subplots`, data),
  update: (id: string, data: any) => api.put(`/subplots/${id}`, data),
  delete: (id: string) => api.delete(`/subplots/${id}`),
  listCheckpoints: (subplotId: string) => api.get(`/subplots/${subplotId}/checkpoints`),
  addCheckpoint: (subplotId: string, data: any) => api.post(`/subplots/${subplotId}/checkpoints`, data),
}

// ── Emotional Arcs ────────────────────────────────────────────────────────────
export const emotionalArcApi = {
  list: (projectId: string) => api.get(`/projects/${projectId}/emotional-arcs`),
  upsert: (projectId: string, data: any) => api.post(`/projects/${projectId}/emotional-arcs`, data),
  delete: (id: string) => api.delete(`/emotional-arcs/${id}`),
}

// ── Character Interaction Matrix ──────────────────────────────────────────────
export const charInteractionApi = {
  list: (projectId: string, params?: { from_chapter?: number; to_chapter?: number }) =>
    api.get(`/projects/${projectId}/character-interactions`, { params }),
  upsert: (projectId: string, data: any) => api.post(`/projects/${projectId}/character-interactions`, data),
  delete: (id: string) => api.delete(`/character-interactions/${id}`),
}

// ── Radar Market Scan ─────────────────────────────────────────────────────────
export const radarApi = {
  scan: (projectId: string, data: { genre?: string; platform?: string; focus?: string; source_context?: string }) =>
    api.post(`/projects/${projectId}/radar/scan`, data),
  history: (projectId: string) => api.get(`/projects/${projectId}/radar/history`),
}

// ── Genre Templates (题材专属规则) ─────────────────────────────────────────────
export const genreTemplateApi = {
  list: () => api.get('/genre-templates'),
  get: (genre: string) => api.get(`/genre-templates/${encodeURIComponent(genre)}`),
  upsert: (genre: string, data: {
    rules_content?: string
    language_constraints?: string
    rhythm_rules?: string
    audit_dimensions_extra?: Record<string, any>
  }) => api.put(`/genre-templates/${encodeURIComponent(genre)}`, data),
  delete: (genre: string) => api.delete(`/genre-templates/${encodeURIComponent(genre)}`),
}

// ── 番茄小说网自动上传 ────────────────────────────────────────────────────────
export const fanqieApi = {
  getAccount: (projectId: string) =>
    api.get(`/projects/${projectId}/fanqie/account`),
  configure: (projectId: string, data: { cookies: string; book_id?: string; book_title?: string }) =>
    api.post(`/projects/${projectId}/fanqie/configure`, data),
  validate: (projectId: string) =>
    api.post(`/projects/${projectId}/fanqie/validate`, {}),
  listBooks: (projectId: string) =>
    api.post(`/projects/${projectId}/fanqie/books`, {}),
  uploadChapter: (projectId: string, chapterId: string) =>
    api.post(`/projects/${projectId}/fanqie/upload/${chapterId}`, {}),
  batchUpload: (projectId: string, chapterIds: string[]) =>
    api.post(`/projects/${projectId}/fanqie/batch-upload`, { chapter_ids: chapterIds }),
  listUploads: (projectId: string) =>
    api.get(`/projects/${projectId}/fanqie/uploads`),
  loginScreenshot: (projectId: string) =>
    api.post(`/projects/${projectId}/fanqie/login-screenshot`, {}),
}
