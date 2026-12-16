import api from './client'

export const analyticsApi = {
  get: (projectId: string) => api.get(`/projects/${projectId}/analytics`),
  timings: (projectId: string, params: TimingAnalyticsParams) =>
    api.get<{ data: TimingAnalytics }>(`/projects/${projectId}/analytics/timings`, { params }),
}

export type TimingGroupBy = 'chapter' | 'ten_chapters' | 'volume'
export type TimingOperation = 'chapter_pipeline' | 'short_review' | 'long_review' | 'volume_cleanup' | 'all'

export interface TimingAnalyticsParams {
  group_by: TimingGroupBy
  operation: TimingOperation
  status: string
  source: string
  from_chapter?: number
  to_chapter?: number
  target_words?: number
}

export interface TimingPoint {
  id: string
  label: string
  operation: string
  status: string
  source: string
  attempt: number
  chapter_start: number
  chapter_end: number
  chapter_count: number
  volume_id?: string
  volume_num?: number
  volume_title?: string
  duration_seconds: number
  seconds_per_chapter: number
  word_count: number
  started_at: string
  completed_at?: string
}

export interface TimingRegression {
  sample_count: number
  slope_seconds_per_chapter: number
  intercept_seconds: number
  r_squared: number
  mean_seconds: number
  residual_stddev_seconds: number
  confidence: string
  line: [number, number][]
}

export interface TimingETA {
  key: string
  label: string
  target_chapter: number
  target_words?: number
  plan_adjusted?: boolean
  remaining_chapters: number
  predicted_seconds: number
  lower_seconds: number
  upper_seconds: number
  estimated_completion_at?: string
}

export interface TimingAnalytics {
  generated_at: string
  group_by: TimingGroupBy
  operation: TimingOperation
  status: string
  source: string
  current_chapter: number
  current_words: number
  active_chapter?: number
  active_operation?: string
  active_elapsed_seconds?: number
  queue_delay_seconds?: number
  project_serial_delay_seconds?: number
  project_target_words: number
  planned_last_chapter: number
  generation_complete: boolean
  points: TimingPoint[]
  regression: TimingRegression
  prediction_model: TimingRegression
  etas: TimingETA[]
}
