/**
 * Download store — tracks background reference-book download tasks across page navigation.
 *
 * Each entry maps ref_id to DownloadTask. Active entries are refreshed in one
 * reference-list request per project so the widget remains current across navigation.
 */
import { defineStore } from 'pinia'
import { ref, computed } from 'vue'
import { referenceApi } from '@/api'

export type DownloadStatus = 'downloading' | 'paused' | 'completed' | 'failed'

export interface DownloadTask {
  refId: string
  projectId: string
  title: string
  fetchStatus: DownloadStatus
  fetchDone: number
  fetchTotal: number
  fetchError?: string
  /** Timestamp when the task was added locally */
  startedAt: number
}

const POLL_INTERVAL_MS = 3000
const STORAGE_KEY = 'nb_download_tasks'
const OWNER_KEY = 'nb_download_tasks_owner'

function isDownloadStatus(value: unknown): value is DownloadStatus {
  return value === 'downloading' || value === 'paused' || value === 'completed' || value === 'failed'
}

function nonnegativeNumber(value: unknown, fallback: number): number {
  return typeof value === 'number' && Number.isFinite(value) && value >= 0 ? value : fallback
}

function loadPersisted(): Record<string, DownloadTask> {
  try {
    const raw = localStorage.getItem(STORAGE_KEY)
    if (!raw) return {}
    const parsed = JSON.parse(raw)
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return {}
    const result: Record<string, DownloadTask> = {}
    for (const [id, value] of Object.entries(parsed)) {
      const task = value as Partial<DownloadTask>
      if (!task || typeof task !== 'object' || typeof task.refId !== 'string' || task.refId !== id ||
          typeof task.projectId !== 'string' || !task.projectId || !isDownloadStatus(task.fetchStatus)) {
        continue
      }
      const fetchTotal = nonnegativeNumber(task.fetchTotal, 0)
      result[id] = {
        refId: id,
        projectId: task.projectId,
        title: typeof task.title === 'string' ? task.title : '',
        fetchStatus: task.fetchStatus,
        fetchDone: Math.min(nonnegativeNumber(task.fetchDone, 0), fetchTotal),
        fetchTotal,
        fetchError: typeof task.fetchError === 'string' ? task.fetchError : undefined,
        startedAt: nonnegativeNumber(task.startedAt, Date.now()),
      }
    }
    return result
  } catch { /* ignore */ }
  return {}
}

function savePersisted(tasks: Record<string, DownloadTask>) {
  try {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(tasks))
  } catch { /* ignore */ }
}

function persistedTimestamp(reference: any): number {
  const raw = reference?.updated_at || reference?.created_at
  if (typeof raw === 'string') {
    const parsed = Date.parse(raw)
    if (Number.isFinite(parsed)) return parsed
  }
  return Date.now()
}

export const useDownloadStore = defineStore('download', () => {
  const tasks = ref<Record<string, DownloadTask>>(loadPersisted())
  let _pollTimer: ReturnType<typeof setTimeout> | null = null
  let _polling = false
  let sessionRevision = 0

  function clearSession() {
    sessionRevision++
    if (_pollTimer !== null) clearTimeout(_pollTimer)
    _pollTimer = null
    _polling = false
    tasks.value = {}
    localStorage.removeItem(STORAGE_KEY)
    localStorage.removeItem(OWNER_KEY)
  }

  function bindSession(userId: string) {
    // Legacy unscoped caches cannot safely be attributed to a new login.
    if (!userId || localStorage.getItem(OWNER_KEY) !== userId) clearSession()
    if (userId) localStorage.setItem(OWNER_KEY, userId)
  }

  const activeTasks = computed(() =>
    Object.values(tasks.value).filter(t => t.fetchStatus === 'downloading')
  )
  const hasActive = computed(() => activeTasks.value.length > 0)
  const allTasks = computed(() => Object.values(tasks.value)
    .sort((a, b) => b.startedAt - a.startedAt)
  )

  /** Call when a new download is initiated. */
  function addTask(refId: string, projectId: string, title: string, total: number) {
    const fetchTotal = nonnegativeNumber(total, 0)
    tasks.value[refId] = {
      refId,
      projectId,
      title,
      fetchStatus: 'downloading',
      fetchDone: 0,
      fetchTotal,
      startedAt: Date.now(),
    }
    savePersisted(tasks.value)
    schedulePoll()
  }

  /**
   * Rebuild locally tracked work from the authoritative project reference list.
   * This keeps resumable server tasks available after localStorage is cleared or
   * the user opens the project in another browser.
   */
  function syncProjectReferences(projectId: string, references: any[]) {
    if (!projectId || !Array.isArray(references)) return
    let changed = false
    for (const reference of references) {
      const refId = typeof reference?.id === 'string' ? reference.id.trim() : ''
      const fetchStatus = reference?.fetch_status
      if (!refId || !isDownloadStatus(fetchStatus)) continue

      const existing = tasks.value[refId]
      // A completed historical download should not create a new widget entry,
      // but it must settle an entry that was already being tracked.
      if (!existing && fetchStatus === 'completed') continue

      const fetchTotal = nonnegativeNumber(reference.fetch_total, existing?.fetchTotal ?? 0)
      tasks.value[refId] = {
        refId,
        projectId,
        title: typeof reference.title === 'string' && reference.title
          ? reference.title
          : existing?.title ?? '',
        fetchStatus,
        fetchDone: Math.min(nonnegativeNumber(reference.fetch_done, existing?.fetchDone ?? 0), fetchTotal),
        fetchTotal,
        fetchError: typeof reference.fetch_error === 'string' && reference.fetch_error
          ? reference.fetch_error
          : undefined,
        startedAt: existing?.startedAt ?? persistedTimestamp(reference),
      }
      changed = true
    }
    if (!changed) return
    savePersisted(tasks.value)
    if (hasActive.value) schedulePoll()
  }

  /** Update task from a reference_materials API response. */
  function updateFromRef(ref: any) {
    const id: string = ref.id
    if (!tasks.value[id]) return
    const current = tasks.value[id]
    const fetchTotal = nonnegativeNumber(ref.fetch_total, current.fetchTotal)
    const fetchDone = Math.min(nonnegativeNumber(ref.fetch_done, current.fetchDone), fetchTotal)
    tasks.value[id] = {
      ...current,
      title: typeof ref.title === 'string' && ref.title ? ref.title : current.title,
      fetchStatus: isDownloadStatus(ref.fetch_status) ? ref.fetch_status : current.fetchStatus,
      fetchDone,
      fetchTotal,
      fetchError: typeof ref.fetch_error === 'string' ? ref.fetch_error : undefined,
    }
    savePersisted(tasks.value)
  }

  function removeTask(refId: string) {
    delete tasks.value[refId]
    savePersisted(tasks.value)
  }

  function clearCompleted() {
    for (const id of Object.keys(tasks.value)) {
      if (tasks.value[id].fetchStatus === 'completed') {
        delete tasks.value[id]
      }
    }
    savePersisted(tasks.value)
  }

  async function pollAll() {
    const revision = sessionRevision
    const active = Object.values(tasks.value).filter(t => t.fetchStatus === 'downloading')
    const byProject = new Map<string, DownloadTask[]>()
    for (const task of active) {
      const group = byProject.get(task.projectId) ?? []
      group.push(task)
      byProject.set(task.projectId, group)
    }
    await Promise.all([...byProject.entries()].map(async ([projectId, projectTasks]) => {
      try {
        const res = await referenceApi.list(projectId)
        if (revision !== sessionRevision) return
        const references = Array.isArray(res.data?.data) ? res.data.data : []
        const tracked = new Map(projectTasks.map(task => [task.refId, task]))
        for (const ref of references) {
          if (ref && typeof ref.id === 'string' && tracked.has(ref.id)) {
            updateFromRef(ref)
            tracked.delete(ref.id)
          }
        }
        for (const missing of tracked.values()) {
          tasks.value[missing.refId] = {
            ...missing,
            fetchStatus: 'failed',
            fetchError: '资源不存在，可能已被删除',
          }
        }
      } catch {
        // Transient project-list failures are retried on the next bounded poll.
      }
    }))
    if (revision === sessionRevision) savePersisted(tasks.value)
  }

  async function runPollLoop(revision: number) {
    if (revision !== sessionRevision) return
    _pollTimer = null
    if (_polling) return
    _polling = true
    try {
      await pollAll()
    } finally {
      if (revision !== sessionRevision) return
      _polling = false
      if (hasActive.value && _pollTimer === null) {
        _pollTimer = setTimeout(() => { void runPollLoop(revision) }, POLL_INTERVAL_MS)
      }
    }
  }

  function schedulePoll() {
    if (_pollTimer !== null || _polling) return
    const revision = sessionRevision
    _pollTimer = setTimeout(() => { void runPollLoop(revision) }, 0)
  }

  /** Restore active downloads from localStorage on app start. */
  function restoreAndPoll() {
    const stored = loadPersisted()
    // Merge stored tasks — overwrite only if not already tracked
    for (const [id, task] of Object.entries(stored)) {
      if (!tasks.value[id]) {
        tasks.value[id] = task
      }
    }
    if (hasActive.value) {
      schedulePoll()
    }
  }

  return {
    tasks,
    activeTasks,
    allTasks,
    hasActive,
    clearSession,
    bindSession,
    addTask,
    syncProjectReferences,
    updateFromRef,
    removeTask,
    clearCompleted,
    pollAll,
    restoreAndPoll,
    schedulePoll,
  }
})
