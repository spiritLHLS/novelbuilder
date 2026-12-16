import { defineStore } from 'pinia'
import { ref, computed } from 'vue'
import { projectApi } from '@/api'

export const DEFAULT_PROJECT_TARGET_WORDS = 5_000_000
export const DEFAULT_PROJECT_CHAPTER_WORDS = 3500

export function chapterWordRangeForTarget(value: unknown) {
  const parsed = Number(value)
  const target = Number.isFinite(parsed) && parsed > 0
    ? Math.min(20000, Math.max(500, Math.round(parsed)))
    : DEFAULT_PROJECT_CHAPTER_WORDS
  let min = Math.floor(target * 2 / 3)
  let max = target * 2 - min
  if (min < 500) {
    min = 500
    max = target * 2 - min
  }
  if (max > 20000) {
    max = 20000
    min = target * 2 - max
  }
  return { min, max }
}

export interface Project {
  id: string
  title: string
  genre: string
  description: string
  language: 'zh-CN' | 'en-US' | 'ja-JP'
  target_words: number
  chapter_words: number
  style_description: string
  status: string
  creation_mode: 'scratch' | 'own_outline' | 'prompt_only' | 'reference_style' | 'rewrite_original' | 'continuation' | 'same_world_new_story' | 'same_style_new_world'
  project_type: 'original' | 'continuation'
  continuation_ref_id?: string | null
  continuation_start_chapter: number
  created_at: string
  updated_at: string
}

export const useProjectStore = defineStore('project', () => {
  const projects = ref<Project[]>([])
  const currentProjectId = ref<string | null>(null)
  const loading = ref(false)
  let sessionRevision = 0
  let pendingList: Promise<void> | null = null

  // Only mutations that finish while a list is in flight need merging. The
  // next request still gets an authoritative snapshot from the server.
  let listChanges: Map<string, Project | null> | null = null

  function recordProject(project: Project) {
    listChanges?.set(project.id, project)
    const index = projects.value.findIndex(item => item.id === project.id)
    if (index === -1) projects.value.unshift(project)
    else projects.value[index] = project
  }

  const currentProject = computed(() =>
    projects.value.find((p) => p.id === currentProjectId.value)
  )

  function setCurrentProject(id: string) {
    currentProjectId.value = id
  }

  function setCachedStatus(id: string, status: string) {
    const current = projects.value.find(item => item.id === id)
    if (current && current.status !== status) recordProject({ ...current, status })
  }

  function clearSession() {
    sessionRevision++
    pendingList = null
    listChanges = null
    projects.value = []
    currentProjectId.value = null
    loading.value = false
  }

  function fetchProjects(): Promise<void> {
    if (pendingList) return pendingList
    const revision = sessionRevision
    const changes = new Map<string, Project | null>()
    listChanges = changes
    loading.value = true
    pendingList = (async () => {
      try {
        const res = await projectApi.list()
        if (revision !== sessionRevision) return
        const received: Project[] = res.data.data || []
        const merged = new Map(received.map(item => [item.id, item]))
        for (const [id, project] of changes) {
          if (project) merged.set(id, project)
          else merged.delete(id)
        }
        projects.value = [...merged.values()]
        if (currentProjectId.value && !projects.value.find((p) => p.id === currentProjectId.value)) {
          currentProjectId.value = null
        }
      } catch (error) {
        if (revision === sessionRevision) throw error
      } finally {
        if (revision === sessionRevision) {
          loading.value = false
          pendingList = null
          listChanges = null
        }
      }
    })()
    return pendingList
  }

  async function createProject(data: Partial<Project>) {
    const revision = sessionRevision
    const res = await projectApi.create(data)
    if (revision !== sessionRevision) throw new Error('会话已变化，请重新登录')
    recordProject(res.data.data)
    return res.data.data
  }

  async function updateProject(id: string, data: Partial<Project>) {
    const revision = sessionRevision
    const res = await projectApi.update(id, data)
    if (revision !== sessionRevision) throw new Error('会话已变化，请重新登录')
    if (projects.value.some(item => item.id === id)) recordProject(res.data.data)
    return res.data.data
  }

  async function deleteProject(id: string) {
    const revision = sessionRevision
    await projectApi.delete(id)
    if (revision !== sessionRevision) return
    listChanges?.set(id, null)
    projects.value = projects.value.filter((p) => p.id !== id)
    if (currentProjectId.value === id) {
      currentProjectId.value = null
    }
  }

  return {
    projects,
    currentProjectId,
    currentProject,
    loading,
    clearSession,
    setCurrentProject,
    setCachedStatus,
    fetchProjects,
    createProject,
    updateProject,
    deleteProject,
  }
})
