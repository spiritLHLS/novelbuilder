import api from './client'

export type WorkshopIntent = 'explore' | 'develop' | 'converge'

export interface VolumePlan {
  title: string
  protagonist: string
  opening: string
  mission: string
  turns: string
  payoff: string
  handoff: string
}

export interface WorkshopDraft {
  intent: WorkshopIntent
  prompt: string
  constraints: string
  chapter_count: number
  final: boolean
  selected: string[]
  plan: VolumePlan
}

export interface WorkshopOption {
  id: string
  pitch: string
  tradeoff: string
  plan: VolumePlan
}

export interface WorkshopRound {
  id: string
  kind: 'discussion' | 'checkpoint' | 'published'
  volume_num: number
  chapter_start: number
  created_at: string
  draft: WorkshopDraft
  reply: string
  question: string
  options: WorkshopOption[] | null
}

export interface Workshop {
  revision: number
  base_key: string
  task_id?: string
  draft: WorkshopDraft
  history: WorkshopRound[]
  scope: {
    key: string
    title: string
    project_status: string
    creation_mode: string
    blueprint_id: string
    blueprint_version: number
    blueprint_status: string
    plan_mode: string
    volume_num: number
    chapter_start: number
    latest_chapter: number
    latest_outline: number
    previous_title: string
    protagonist: string
    reference_count: number
    blocker: string
  }
}

export type WorkshopRequest = {
  revision: number
  scope_key: string
  draft: WorkshopDraft
  checkpoint?: boolean
  remove_round?: string
}

const path = (id: string) => `/projects/${id}/blueprint/workshop`
type Result = { data: Workshop }
export const workshopApi = {
  get: (id: string) => api.get<Result>(path(id)),
  save: (id: string, data: WorkshopRequest) => api.put<Result>(path(id), data),
  discuss: (id: string, data: WorkshopRequest) => api.post<Result>(path(id) + '/discuss', data),
  publish: (id: string, data: WorkshopRequest) =>
    api.post<{ data: { volume_num: number, chapter_start: number, chapter_end: number } }>(path(id) + '/publish', data),
}

// A one-use transfer avoids putting an author's text into browser history,
// URL logs or a shared localStorage key on another device/account.
let pending: { project: string; text: string } | undefined
export function carryIdea(project: string, text: string) {
  pending = { project, text: text.trim() }
}
export function takeIdea(project: string) {
  const text = pending?.project === project ? pending.text : ''
  pending = undefined
  return text
}
