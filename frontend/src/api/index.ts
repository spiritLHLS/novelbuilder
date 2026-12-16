import api, { TOKEN_KEY } from './client'
import { openAuthenticatedSSE } from './sse'
import type { SSEConnection } from './sse'
import type { ChapterBranch, ChapterBranchCommit } from './chapterBranchTypes'
import type { NarrativeReviewReport } from './qualityTypes'
import type { ProjectGenerationSettings, ProjectGenerationSettingsResponse } from './generationSettings'

export { default } from './client'
export { getApiErrorCode, getApiErrorMessage, getApiErrorStatus } from './client'
export type { NormalizedApiError } from './client'
export type { SSEConnection } from './sse'
export type { ChapterBranch, ChapterBranchCommit } from './chapterBranchTypes'
export type { GenerationTaskPolicy, ProjectGenerationSettings, ProjectGenerationSettingsResponse, ReasoningEffort } from './generationSettings'
export { cloneGenerationSettings } from './generationSettings'
export type { NarrativeReviewIssue, NarrativeReviewResolution, NarrativeReviewReport } from './qualityTypes'
export { analyticsApi } from './analytics'
export * from './extended'
export type {
  TimingAnalytics,
  TimingAnalyticsParams,
  TimingETA,
  TimingGroupBy,
  TimingOperation,
  TimingPoint,
  TimingRegression,
} from './analytics'

// Auth
export const authApi = {
  login: (username: string, password: string) => api.post('/auth/login', { username, password }),
  logout: (token?: string) => api.post('/auth/logout', undefined, {
    headers: token ? { Authorization: `Bearer ${token}` } : undefined,
    adapter: 'fetch',
    fetchOptions: { keepalive: true },
  }),
  check: () => api.get('/auth/check'),
}

export const setupApi = {
  status: () => api.get('/setup/status'),
}

export interface UserRecord {
  id: string
  username: string
  display_name: string
  role: 'admin' | 'user' | string
  status: 'active' | 'disabled' | string
  model_policy: string
  created_at: string
  updated_at: string
}

export const userApi = {
  list: () => api.get<{ data: UserRecord[] }>('/users'),
  get: (id: string) => api.get<{ data: UserRecord }>(`/users/${id}`),
  create: (data: {
    username: string
    password: string
    display_name?: string
    role?: string
    status?: string
    model_policy?: string
  }) => api.post<{ data: UserRecord }>('/users', data),
  update: (id: string, data: {
    password?: string
    display_name?: string
    role?: string
    status?: string
    model_policy?: string
  }) => api.put<{ data: UserRecord }>(`/users/${id}`, data),
  delete: (id: string) => api.delete(`/users/${id}`),
}

// Projects
export const projectApi = {
  list: () => api.get('/projects'),
  get: (id: string) => api.get(`/projects/${id}`),
  create: (data: any) => api.post('/projects', data),
  update: (id: string, data: any) => api.put(`/projects/${id}`, data),
  delete: (id: string) => api.delete(`/projects/${id}`),
  state: (id: string, action: 'start' | 'pause' | 'resume' | 'terminate' | 'reset') =>
    api.post(`/projects/${id}/state/${action}`),
  setContinuationMode: (id: string, refId: string, startChapter?: number) =>
    api.put(`/projects/${id}/continuation-mode`, { ref_id: refId, start_chapter: startChapter ?? 0 }),
  getGenerationSettings: (id: string) =>
    api.get<ProjectGenerationSettingsResponse>(`/projects/${id}/generation-settings`),
  updateGenerationSettings: (id: string, data: ProjectGenerationSettings) =>
    api.put<{ data: ProjectGenerationSettings }>(`/projects/${id}/generation-settings`, data),
}

// Blueprints
export const blueprintApi = {
  generate: (projectId: string, data: any) => api.post(`/projects/${projectId}/blueprint/generate`, data),
  get: (projectId: string) => api.get(`/projects/${projectId}/blueprint`),
  update: (_projectId: string, id: string, data: any) => api.put(`/blueprints/${id}`, data),
  submitReview: (_projectId: string, id: string) => api.post(`/blueprints/${id}/submit-review`),
  approve: (_projectId: string, id: string, comment?: string) => api.post(`/blueprints/${id}/approve`, { review_comment: comment }),
  reject: (_projectId: string, id: string, comment?: string) => api.post(`/blueprints/${id}/reject`, { review_comment: comment }),
  export: (projectId: string) => api.get(`/projects/${projectId}/blueprint/export`),
  template: (projectId: string) => api.get(`/projects/${projectId}/blueprint/template`),
  import: (projectId: string, data: any) => api.post(`/projects/${projectId}/blueprint/import`, data),
  generateChapterOutlines: (
    projectId: string,
    volumeNum: number,
    batchSize: number = 10,
    startChapter: number = 0,
    chainVolumes = false,
    preserveSuffix = false,
    repairExistingChapters = false,
  ) =>
    api.post(`/projects/${projectId}/blueprint/generate-chapter-outlines`, {
      volume_num: volumeNum,
      batch_size: batchSize,
      start_chapter: startChapter,
      chain_volumes: chainVolumes,
      preserve_suffix: preserveSuffix,
      repair_existing_chapters: repairExistingChapters,
    }),
  updateChapterOutlineTitles: (
    projectId: string,
    titles: Array<{ order_num: number; title: string; tension_target?: number }>,
  ) =>
    api.put(`/projects/${projectId}/blueprint/chapter-outline-titles`, { titles }),
}

// World Bible
export const worldBibleApi = {
  get: (projectId: string) => api.get(`/projects/${projectId}/world-bible`),
  update: (projectId: string, data: any) => api.put(`/projects/${projectId}/world-bible`, data),
  getConstitution: (projectId: string) => api.get(`/projects/${projectId}/constitution`),
  updateConstitution: (projectId: string, data: any) => api.put(`/projects/${projectId}/constitution`, data),
  export: (projectId: string) =>
    api.get(`/projects/${projectId}/world-bible/export`),
  import: (projectId: string, bundle: any) =>
    api.post(`/projects/${projectId}/world-bible/import`, bundle),
}

// Characters
export const characterApi = {
  list: (projectId: string) => api.get(`/projects/${projectId}/characters`),
  get: (_projectId: string, id: string) => api.get(`/characters/${id}`),
  create: (projectId: string, data: any) => api.post(`/projects/${projectId}/characters`, data),
  update: (_projectId: string, id: string, data: any) => api.put(`/characters/${id}`, data),
  delete: (_projectId: string, id: string) => api.delete(`/characters/${id}`),
}

// Outlines
export const outlineApi = {
	list: (projectId: string, scope?: 'manual' | 'project') => api.get(`/projects/${projectId}/outlines`, { params: scope ? { scope } : undefined }),
	create: (projectId: string, data: any) => api.post(`/projects/${projectId}/outlines`, data),
	reorder: (projectId: string, data: { level: string; parent_id: string | null; ordered_ids: string[] }) =>
		api.put(`/projects/${projectId}/outlines/reorder`, data),
  update: (_projectId: string, id: string, data: any) => api.put(`/outlines/${id}`, data),
  delete: (_projectId: string, id: string) => api.delete(`/outlines/${id}`),
}

// Foreshadowings
export const foreshadowingApi = {
  list: (projectId: string) => api.get(`/projects/${projectId}/foreshadowings`),
  create: (projectId: string, data: any) => api.post(`/projects/${projectId}/foreshadowings`, data),
  update: (_projectId: string, id: string, data: any) => api.put(`/foreshadowings/${id}`, data),
  updateStatus: (_projectId: string, id: string, status: string) => api.put(`/foreshadowings/${id}/status`, { status }),
  delete: (_projectId: string, id: string) => api.delete(`/foreshadowings/${id}`),
}

// Volumes
export interface VolumeRecord {
  id: string
  project_id: string
  volume_num: number
  title: string
  status: string
  chapter_start: number
  chapter_end: number
  ai_cleanup_status: string
  ai_cleanup_ready: boolean
  ai_cleanup_task_id?: string | null
  ai_cleanup_stats?: Record<string, any>
  ai_cleanup_completed_at?: string | null
  created_at: string
  updated_at: string
}

export const volumeApi = {
  list: (projectId: string) => api.get<{ data: VolumeRecord[] }>(`/projects/${projectId}/volumes`),
  submitReview: (_projectId: string, id: string) => api.post(`/volumes/${id}/submit-review`),
  approve: (_projectId: string, id: string, comment?: string) => api.post(`/volumes/${id}/approve`, { review_comment: comment }),
  reject: (_projectId: string, id: string, comment?: string) => api.post(`/volumes/${id}/reject`, { review_comment: comment }),
}

// Chapters
export type ChapterPostProcessStatus = 'not_required' | 'pending' | 'processing' | 'completed' | 'failed' | string

export interface ChapterRecord {
  id: string
  project_id: string
  volume_id?: string | null
  chapter_num: number
  title: string
  content: string
  word_count: number
  summary?: string
  gen_params?: any
  quality_report?: any
  status: string
  version: number
  review_comment?: string
  quality_review_revision?: number
  quality_review_stale?: boolean
  post_process_status: ChapterPostProcessStatus
  post_process_started_at?: string | null
  post_processed_at?: string | null
  created_at: string
  updated_at: string
  reviews?: any[]
}

export const chapterApi = {
	list: (projectId: string) => api.get<{ data: ChapterRecord[] }>(`/projects/${projectId}/chapters`),
	listMetadata: (projectId: string, importFrom?: number) =>
    api.get<{ data: ChapterRecord[]; chapter_revision?: string }>(`/projects/${projectId}/chapters`, {
      params: importFrom === undefined ? { metadata_only: true } : { metadata_only: true, import_from: importFrom },
    }),
	listReviewMetadata: (projectId: string) => api.get<{ data: ChapterRecord[] }>(`/projects/${projectId}/chapters`, { params: { metadata_only: true, include_quality_report: true } }),
  exportJson: (projectId: string) => api.get(`/projects/${projectId}/chapters/export`),
  importJson: (projectId: string, data: any) => api.post(`/projects/${projectId}/chapters/import`, data),
	get: (_projectId: string, id: string) => api.get<{ data: ChapterRecord }>(`/chapters/${id}`),
	update: (_projectId: string, id: string, data: any) => api.put<{ data: ChapterRecord }>(`/chapters/${id}`, data),
  delete: (_projectId: string, id: string, version: number) =>
    api.delete(`/chapters/${id}`, { params: { version } }),
  listSnapshots: (_projectId: string, id: string) => api.get(`/chapters/${id}/snapshots`),
	restoreSnapshot: (_projectId: string, id: string, snapshotId: string, version: number) =>
		api.post<{ data: ChapterRecord }>(`/chapters/${id}/restore`, { snapshot_id: snapshotId, version }),
  generate: (projectId: string, data: any) =>
    api.post(`/projects/${projectId}/chapters/generate`, data),
  previewPrompt: (projectId: string, data: any) =>
    api.post(`/projects/${projectId}/chapters/prompt-preview`, data),
  previewRegeneratePrompt: (_projectId: string, id: string, data?: any) =>
    api.post(`/chapters/${id}/prompt-preview`, data),
  continueGenerate: (projectId: string) =>
    api.post(`/projects/${projectId}/chapters/continue`),
  submitReview: (_projectId: string, id: string) => api.post(`/chapters/${id}/submit-review`),
  approve: (_projectId: string, id: string, comment?: string, version?: number) =>
    api.post(`/chapters/${id}/approve`, { review_comment: comment, version }),
  reject: (_projectId: string, id: string, comment?: string, version?: number) =>
    api.post(`/chapters/${id}/reject`, { review_comment: comment, version }),
  regenerate: (_projectId: string, id: string, data?: any) =>
    api.post(`/chapters/${id}/regenerate`, data),
  qualityCheck: (chapterId: string) =>
    api.post(`/chapters/${chapterId}/quality-check`, undefined, {
      // Four serial reviewer calls can exceed a reverse proxy request
      // deadline. The API returns a durable task immediately and the chapter
      // view polls its status.
      params: { async: true },
      timeout: 30 * 1000,
    }),
  reconcileQuality: (chapterId: string) =>
    api.post(`/chapters/${chapterId}/quality-reconcile`),
}

export const chapterBranchApi = {
  list: (chapterId: string) => api.get<{ data: ChapterBranch[] }>(`/chapters/${chapterId}/branches`),
  create: (chapterId: string, data: { name: string; description?: string }) =>
    api.post<{ data: ChapterBranch }>(`/chapters/${chapterId}/branches`, data),
  get: (branchId: string) => api.get<{ data: ChapterBranch }>(`/chapter-branches/${branchId}`),
  update: (branchId: string, data: { title: string; content: string; message: string; version: number }) =>
    api.put<{ data: ChapterBranch }>(`/chapter-branches/${branchId}`, data),
  commits: (branchId: string) =>
    api.get<{ data: ChapterBranchCommit[] }>(`/chapter-branches/${branchId}/commits`),
  restore: (branchId: string, commitId: string, version: number) =>
    api.post<{ data: ChapterBranch }>(`/chapter-branches/${branchId}/restore`, { commit_id: commitId, version }),
  merge: (branchId: string, branchVersion: number, mainVersion: number, strategy: 'auto' | 'branch' = 'auto') =>
    api.post(`/chapter-branches/${branchId}/merge`, {
      branch_version: branchVersion,
      main_version: mainVersion,
      strategy,
    }),
  archive: (branchId: string) => api.delete(`/chapter-branches/${branchId}`),
}

// Quality
export const qualityApi = {
  cleanupExhaustedChapter: (chapterId: string) =>
    api.post(`/chapters/${chapterId}/quality-sentence-cleanup`, undefined, { timeout: 30 * 60 * 1000 }),
  runCheck: (_projectId: string, chapterId: string) =>
    api.post(`/chapters/${chapterId}/quality-check`, undefined, {
      params: { async: true },
      timeout: 30 * 1000,
    }),
  reconcile: (_projectId: string, chapterId: string) =>
    api.post(`/chapters/${chapterId}/quality-reconcile`),
  listLongReviews: (projectId: string, scope?: 'global' | 'volume', limit = 100) =>
    api.get<{ data: NarrativeReviewReport[] }>(`/projects/${projectId}/quality/long-reviews`, { params: { scope, limit } }),
  runLongReview: (projectId: string, data: { scope: 'global' | 'volume'; volume_id?: string; chapter_end?: number; force?: boolean }) =>
    api.post(`/projects/${projectId}/quality/long-reviews/run`, data, { timeout: 30 * 60 * 1000 }),
  queueLongReview: (projectId: string, data: { scope: 'global' | 'volume'; volume_id?: string; chapter_end?: number; force?: boolean }) =>
    api.post(`/projects/${projectId}/quality/long-reviews/queue`, data),
  recheckProject: (projectId: string) =>
    api.post(`/projects/${projectId}/quality/recheck`),
  queueVolumeCleanup: (projectId: string, data: { volume_id?: string; force?: boolean }) =>
    api.post(`/projects/${projectId}/quality/volume-ai-cleanup/queue`, data),
}

// Workflow
export const workflowApi = {
  start: (projectId: string) => api.post(`/projects/${projectId}/workflow/start`),
  getHistory: (projectId: string) => api.get(`/workflows/${projectId}/history`),
  rollback: (runId: string, data: any) => api.post(`/workflows/${runId}/rollback`, data),
  getDiff: (runId: string, fromStep: string, toStep: string) =>
    api.get(`/workflows/${runId}/diff`, { params: { fromStep, toStep } }),
  approveStep: (stepId: string, version: number, comment?: string) =>
	api.post(`/workflow-steps/${stepId}/approve`, { version, comment }),
  rejectStep: (stepId: string, version: number, comment?: string) =>
	api.post(`/workflow-steps/${stepId}/reject`, { version, comment }),
}

// Export
export type NovelExportScope = 'final' | 'working'

export const exportApi = {
  txt: (projectId: string, scope: NovelExportScope = 'final') =>
    api.get(`/projects/${projectId}/export/txt`, { params: { scope }, responseType: 'blob' }),
  markdown: (projectId: string, scope: NovelExportScope = 'final') =>
    api.get(`/projects/${projectId}/export/markdown`, { params: { scope }, responseType: 'blob' }),
}

// References
export const referenceApi = {
  list: (projectId: string) => api.get(`/projects/${projectId}/references`),
  get: (id: string) => api.get(`/references/${id}`),
  upload: (projectId: string, formData: FormData) =>
    api.post(`/projects/${projectId}/references/upload`, formData, {
      headers: { 'Content-Type': 'multipart/form-data' },
    }),
  importFromURL: (projectId: string, data: { url: string; title: string; author: string; genre: string }) =>
    api.post(`/projects/${projectId}/references/import-url`, data),
  listNovelSites: (projectId: string) => api.get(`/projects/${projectId}/references/sites`),
  searchNovels: (projectId: string, keyword: string, sites?: string[] | null, perSiteLimit = 10) =>
    api.post(`/projects/${projectId}/references/search`, { keyword, sites: sites ?? null, limit: 0, per_site_limit: perSiteLimit }),
  resolveNovelURL: (projectId: string, url: string) =>
    api.post(`/projects/${projectId}/references/resolve-url`, { url }),
  getBookInfo: (projectId: string, site: string, bookId: string) =>
    api.post(`/projects/${projectId}/references/book-info`, { site, book_id: bookId }),
  /** Start a background download; returns {ref_id, status, fetch_total} immediately. */
  startFetchImport: (projectId: string, data: {
    site: string; book_id: string; title: string; author: string; genre: string; chapter_ids: string[]
  }) => api.post(`/projects/${projectId}/references/fetch-import`, data),
  analyze: (id: string) => api.post(`/references/${id}/analyze`),
  delete: (id: string) => api.delete(`/references/${id}`),
  // Chapter management
  listChapters: (refId: string) => api.get(`/references/${refId}/chapters`),
  deleteChapter: (chapterId: string) => api.delete(`/reference-chapters/${chapterId}`),
  batchDeleteChapters: (refId: string, ids: string[]) =>
    api.post(`/references/${refId}/chapters/batch-delete`, { ids }),
  // Export / import
  exportSingle: (refId: string) =>
    api.get(`/references/${refId}/export`, { responseType: 'blob' }),
  exportBatch: (projectId: string, refIds: string[]) =>
    api.post(`/projects/${projectId}/references/export-batch`, { ids: refIds }, { responseType: 'blob' }),
  importLocal: (projectId: string, bundle: any, mode: 'create' | 'replace' = 'create') =>
    api.post(`/projects/${projectId}/references/import-local`, bundle, { params: { mode } }),
  // Resume a failed/interrupted download
  resumeDownload: (refId: string) => api.post(`/references/${refId}/resume-download`),
  // Deep analysis (chunked, background)
  startDeepAnalysis: (id: string) => api.post(`/references/${id}/deep-analyze`),
  getDeepAnalysisJob: (id: string) => api.get(`/references/${id}/deep-analyze/job`),
  cancelDeepAnalysis: (id: string) => api.post(`/references/${id}/deep-analyze/cancel`),
  resetDeepAnalysis: (id: string) => api.post(`/references/${id}/deep-analyze/reset`),
  importDeepAnalysisResult: (id: string) => api.post(`/references/${id}/deep-analyze/import`),
}

export interface ReferenceChapter {
  id: string
  ref_id: string
  chapter_no: number
  chapter_id: string
  title: string
  word_count: number
  is_deleted: boolean
  created_at: string
}

export interface NovelSearchResult {
  site: string
  book_id: string
  book_url: string
  cover_url: string
  title: string
  author: string
  latest_chapter: string
  update_date: string
  word_count: string
}

export interface NovelSiteCatalog {
  sites: string[]
  count: number
  search_site_count?: number
  legado_source_count?: number
  supports_url_resolution?: boolean
}

export interface ResolvedNovelURL {
  url: string
  site: string
  book_id: string
  chapter_id: string
  source_kind: string
  source_name: string
  source_url: string
}

export interface FetchChapterInfo {
  chapter_id: string
  title: string
  accessible: boolean
}

export interface FetchVolumeInfo {
  volume_name: string
  chapters: FetchChapterInfo[]
}

export interface FetchBookInfo {
  site: string
  book_id: string
  title: string
  author: string
  summary: string
  cover_url: string
  volumes: FetchVolumeInfo[]
  total_chapters: number
}

export type FetchImportEvent =
  | { type: 'progress'; done: number; total: number; chapter_title: string }
  | { type: 'done'; file_path: string; total_chapters: number; skipped_chapters: number; ref_id?: string }
  | { type: 'error'; message: string }

export type NovelSearchStreamEvent =
  | { type: 'batch'; site: string; results: NovelSearchResult[] }
  | { type: 'done'; total: number }
  | { type: 'error'; message: string }

export async function* streamSearchNovels(
  projectId: string,
  keyword: string,
  options?: { sites?: string[] | null; perSiteLimit?: number; signal?: AbortSignal },
): AsyncGenerator<NovelSearchStreamEvent> {
  const token = localStorage.getItem(TOKEN_KEY)
  const resp = await fetch(`/api/projects/${projectId}/references/search-stream`, {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      ...(token ? { 'Authorization': `Bearer ${token}` } : {}),
    },
    body: JSON.stringify({
      keyword,
      sites: options?.sites ?? null,
      per_site_limit: options?.perSiteLimit ?? 10,
    }),
    signal: options?.signal,
  })
  if (!resp.ok) {
    const text = await resp.text()
    throw new Error(text || `HTTP ${resp.status}`)
  }
  const reader = resp.body!.getReader()
  const decoder = new TextDecoder()
  let buffer = ''
  try {
    while (true) {
      const { done, value } = await reader.read()
      if (done) break
      buffer += decoder.decode(value, { stream: true })
      const lines = buffer.split('\n')
      buffer = lines.pop() ?? ''
      for (const line of lines) {
        const trimmed = line.trim()
        if (trimmed) {
          try {
            yield JSON.parse(trimmed) as NovelSearchStreamEvent
          } catch {
            // ignore malformed lines
          }
        }
      }
    }
  } finally {
    reader.cancel()
  }
}

export async function* streamFetchImport(
  projectId: string,
  data: {
    site: string
    book_id: string
    title: string
    author: string
    genre: string
    chapter_ids: string[]
  },
): AsyncGenerator<FetchImportEvent> {
  const token = localStorage.getItem(TOKEN_KEY)
  const resp = await fetch(`/api/projects/${projectId}/references/fetch-import`, {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      ...(token ? { 'Authorization': `Bearer ${token}` } : {}),
    },
    body: JSON.stringify(data),
  })
  if (!resp.ok) {
    const text = await resp.text()
    throw new Error(text || `HTTP ${resp.status}`)
  }
  const reader = resp.body!.getReader()
  const decoder = new TextDecoder()
  let buffer = ''
  while (true) {
    const { done, value } = await reader.read()
    if (done) break
    buffer += decoder.decode(value, { stream: true })
    const lines = buffer.split('\n')
    buffer = lines.pop() ?? ''
    for (const line of lines) {
      const trimmed = line.trim()
      if (trimmed) {
        try {
          yield JSON.parse(trimmed) as FetchImportEvent
        } catch {
          // ignore malformed lines
        }
      }
    }
  }
}

// Service Logs
export const logsApi = {
  /** Return available service names. */
  listServices: () => api.get<{ services: string[] }>('/logs'),
  /** Return the last `lines` log lines for `service`. */
  getLines: (service: string, lines = 200) =>
    api.get<{ service: string; lines: string[]; total: number }>(
      '/logs', { params: { service, lines } }
    ),
}

// Agent Review
export const agentReviewApi = {
  start: (projectId: string, data: any) => api.post(`/projects/${projectId}/agent-reviews`, data),
  list: (projectId: string) => api.get(`/projects/${projectId}/agent-reviews`),
  get: (id: string) => api.get(`/agent-reviews/${id}`),
  stream: (
    projectId: string,
    params: { scope: string; target_id?: string; rounds?: number },
    onMessage: (msg: any) => void,
    onDone: () => void,
    onFailure: (error: unknown) => void,
    signal?: AbortSignal,
  ): SSEConnection => {
    const query = new URLSearchParams({
      scope: params.scope,
      ...(params.target_id ? { target_id: params.target_id } : {}),
      rounds: String(params.rounds ?? 3),
    })
    const url = `/api/projects/${projectId}/agent-reviews/stream?${query}`
    let finished = false
    let connection: SSEConnection
    const finish = () => {
      if (finished) return
      finished = true
      connection?.close()
      onDone()
    }
    const fail = (error: unknown) => {
      if (finished) return
      finished = true
      connection?.close()
      onFailure(error)
    }
    connection = openAuthenticatedSSE(url, {
      signal,
      onMessage: (event) => {
        if (event.event !== 'message') return
        try {
          const data = JSON.parse(event.data)
          if (data.error) {
            fail(new Error(String(data.error)))
          } else if (data.done) {
            finish()
          } else {
            onMessage(data)
          }
        } catch (error) {
          fail(error)
        }
      },
      onError: fail,
    })
    if (signal) signal.addEventListener('abort', () => connection.close(), { once: true })
    return connection
  },
}

// LLM Profiles
export type LLMProfileModelRequest = {
  profile_id?: string
  base_url?: string
  api_key?: string
  provider?: string
  api_style?: string
}

export type LLMProfileTestRequest = {
  profile_id?: string
  base_url?: string
  api_key?: string
  model_name?: string
  api_style?: string
  provider?: string
  max_tokens?: number
  temperature?: number
  top_p?: number | null
  frequency_penalty?: number | null
  presence_penalty?: number | null
  seed?: number | null
  thinking_mode?: string
  thinking_budget?: number
  reasoning_effort?: string
  anthropic_beta?: string
  omit_max_tokens?: boolean
  omit_temperature?: boolean
}

export type LLMProfileTestResult = {
  ok: boolean
  model?: string
  duration_ms?: number
  error?: string
  raw_body?: string
  code?: string
  requested_model?: string
  reported_model?: string
  reported_models?: string[]
  model_observation_count?: number
  identity_policy?: 'strict' | 'warn'
  model_match?: boolean
}

export type LLMModelOption = {
  id: string
  name: string
  provider: string
  creative_writing_score?: number
  novel_story_score?: number
  creative_writing_snapshot?: string
  creative_writing_source_url?: string
}

export type LLMFailoverPolicy = {
  enabled: boolean
  retry_count: number
  base_delay_ms: number
  max_delay_ms: number
  auto_discover_models: boolean
  max_models_per_profile: number
  candidate_cooldown_seconds: number
  profile_cooldown_seconds: number
  ranking_metric: 'novel_story' | 'overall'
  profile_order: string[]
  creative_profile_order: string[]
  advanced_profile_order: string[]
  quality_escalation_after_failures: number
  advanced_quality_attempt_limit: number
  quality_cycle_timeout_seconds: number
  excluded_profile_ids: string[]
  creative_ranking_source_url: string
  creative_ranking_snapshot: string
}

export type CreativeWritingRanking = {
  model: string
  organization: string
  overall_score: number
  novel_story_score: number
}

export type LLMFailoverPolicyResponse = {
  data: LLMFailoverPolicy
  rankings: CreativeWritingRanking[]
}

export const llmProfileApi = {
  list: () => api.get('/llm-profiles'),
  usage: () => api.get('/llm-profiles/usage'),
  get: (id: string) => api.get(`/llm-profiles/${id}`),
  create: (data: any) => api.post('/llm-profiles', data),
  update: (id: string, data: any) => api.put(`/llm-profiles/${id}`, data),
  delete: (id: string) => api.delete(`/llm-profiles/${id}`),
  setDefault: (id: string) => api.post(`/llm-profiles/${id}/set-default`),
  models: (data: LLMProfileModelRequest) =>
    api.post<{ ok: boolean; models?: LLMModelOption[]; source?: string; duration_ms?: number; error?: string }>('/llm-profiles/models', data),
  getFailoverPolicy: () => api.get<LLMFailoverPolicyResponse>('/llm-profiles/failover-policy'),
  updateFailoverPolicy: (data: LLMFailoverPolicy) =>
    api.put<LLMFailoverPolicyResponse>('/llm-profiles/failover-policy', data),
  /** Test connectivity with the given credentials (or a saved profile_id). */
  test: (data: LLMProfileTestRequest) =>
    api.post<LLMProfileTestResult>('/llm-profiles/test', data),
}

// DeepSeek Harness transport. The harness only receives an authenticated
// session token and a profile id; provider credentials remain encrypted in the
// platform database and are never sent to the browser or Windows extension.
export type HarnessChatMessage = {
  role: 'system' | 'user' | 'assistant'
  content: string
}

export type HarnessChatRequest = {
  llm_profile_id?: string
  messages: HarnessChatMessage[]
  max_tokens: number
}

export type HarnessChatResponse = {
  content: string
  model?: string
  requested_model?: string
  reported_models?: string[]
  model_match?: boolean
  identity_policy?: string
  total_tokens?: number
  resolved_profile_id?: string
  failover_attempts?: number
}

export const harnessApi = {
  chat: (projectId: string, data: HarnessChatRequest, signal?: AbortSignal) =>
    api.post<{ data: HarnessChatResponse }>(
      `/projects/${projectId}/evaluation/stateless-chat`,
      data,
      { signal },
    ),
}

// RAG knowledge-base
export const ragApi = {
  getStatus: (projectId: string) => api.get(`/projects/${projectId}/rag/status`),
  rebuild: (projectId: string) => api.post(`/projects/${projectId}/rag/rebuild`),
  rebuildStatus: (projectId: string) => api.get(`/projects/${projectId}/rag/rebuild-status`),
}

export const propagationApi = {
  /** Create a change event and run AI impact analysis; returns a PatchPlan. */
  createChangeEvent: (projectId: string, data: {
    entity_type: string
    entity_id: string
    change_summary: string
    old_snapshot?: unknown
    new_snapshot?: unknown
  }, signal?: AbortSignal) => api.post(`/projects/${projectId}/change-events`, data, { signal }),

  listChangeEvents: (projectId: string) =>
    api.get(`/projects/${projectId}/change-events`),

  getPatchPlan: (planId: string) => api.get(`/patch-plans/${planId}`),

  updateItemStatus: (itemId: string, status: 'approved' | 'skipped' | 'pending') =>
    api.put(`/patch-items/${itemId}/status`, { status }),

  updatePlanItemsStatus: (
    planId: string,
    fromStatus: 'pending' | 'approved' | 'skipped' | 'failed',
    status: 'approved' | 'skipped' | 'pending',
  ) => api.put(`/patch-plans/${planId}/items/status`, {
    from_status: fromStatus,
    status,
  }),

  executeItem: (itemId: string, signal?: AbortSignal) => api.post(`/patch-items/${itemId}/execute`, undefined, { signal }),
}

// Prompt Presets
export const promptPresetApi = {
  listGlobal: () => api.get('/prompt-presets'),
  listForProject: (projectId: string) => api.get(`/projects/${projectId}/prompt-presets`),
  exportProject: (projectId: string) => api.get(`/projects/${projectId}/prompt-presets/export`),
  importProject: (projectId: string, bundle: any) => api.post(`/projects/${projectId}/prompt-presets/import`, bundle),
  get: (id: string) => api.get(`/prompt-presets/${id}`),
  create: (data: any, projectId?: string) =>
    api.post(`/prompt-presets${projectId ? `?project_id=${projectId}` : ''}`, data),
  optimize: (data: { content: string; target_chars?: number; language?: string; project_id?: string }) =>
    api.post('/prompt-presets/optimize', data),
  update: (id: string, data: any) => api.put(`/prompt-presets/${id}`, data),
  delete: (id: string) => api.delete(`/prompt-presets/${id}`),
}

// Glossary 术语表
export const glossaryApi = {
  list: (projectId: string) => api.get(`/projects/${projectId}/glossary`),
  create: (projectId: string, data: any) => api.post(`/projects/${projectId}/glossary`, data),
  delete: (id: string) => api.delete(`/glossary/${id}`),
}

// Task Queue
