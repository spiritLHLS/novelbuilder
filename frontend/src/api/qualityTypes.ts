export interface NarrativeReviewIssue {
  tracking_id: string
  lifecycle: 'new' | 'ongoing'
  first_seen_chapter: number
  last_seen_chapter: number
  occurrence_count: number
  type: string
  severity: 'critical' | 'warning' | 'info'
  chapter_start: number
  chapter_end: number
  evidence: string
  message: string
  suggestion: string
  can_fix_forward: boolean
}

export interface NarrativeReviewResolution {
  tracking_id: string
  resolved_at_chapter: number
  evidence: string
}

export interface NarrativeReviewReport {
  id: string
  scope: 'global' | 'volume'
  scope_key: string
  chapter_start: number
  chapter_end: number
  overall_score: number
  passed: boolean
  dimensions: Record<string, number>
  issues: NarrativeReviewIssue[]
  resolved_issues: NarrativeReviewResolution[]
  resolved_tracking_ids: string[]
  carry_forward: string[]
  summary: string
  updated_at: string
}
