const REVIEW_ROLES = ['editor', 'reader', 'logic_reviewer', 'anti_ai'] as const

export function isQualityReviewDeferred(report: any): boolean {
  if (!report || typeof report !== 'object') return false
  const action = String(report.generation_control?.recommended_action || '').trim().toLowerCase()
  if (action === 'defer_quality_review') return true
  return Array.isArray(report.issues) && report.issues.some((issue: any) =>
    String(issue?.type || '').trim().toLowerCase() === 'completion_priority')
}

export function hasQualityReviewMetrics(report: any): boolean {
  if (!report || isQualityReviewDeferred(report)) return false
  if (report.overall_score == null || !Number.isFinite(Number(report.overall_score))) return false
  return REVIEW_ROLES.every((role) => {
    const rawScore = report.scores?.[role]
    if (rawScore == null) return false
    const score = Number(rawScore)
    return Number.isFinite(score) && score >= 0 && score <= 10
  })
}

export function isQualityReportCurrent(report: any, chapter?: { version?: number; quality_review_revision?: number }): boolean {
  if (!report || typeof report !== 'object') return false
  if (!chapter) return true
  return Number(report.chapter_version) === Number(chapter.version) &&
    Number(report.quality_review_revision || 0) >= Number(chapter.quality_review_revision || 0)
}

export function qualityReportPassesApproval(report: any, chapter?: { version?: number; quality_review_revision?: number }): boolean {
  if (!isQualityReportCurrent(report, chapter)) return false
  if (!hasQualityReviewMetrics(report)) return false
  const publicationBlockers = new Set([
    'manuscript_empty',
    'manuscript_markup',
    'manuscript_truncated_paragraph',
    'manuscript_unbalanced_delimiter',
    'generation_contract_leakage',
    'outline_contract_leakage',
    'language_script',
    'paragraph_syntax_fragment',
    'ending_time_regression',
  ])
  const criticalStoryBlockers = new Set([
    'world', 'character', 'timeline', 'logic', 'continuity', 'outline_deviation',
    'foreshadowing', 'resource', 'originality_threshold', 'review_integrity',
  ])
  if (Array.isArray(report.issues) && report.issues.some((issue: any) =>
    publicationBlockers.has(String(issue?.type || '').trim().toLowerCase()) ||
    (String(issue?.severity || '').trim().toLowerCase() === 'critical' &&
      criticalStoryBlockers.has(String(issue?.type || '').trim().toLowerCase())) ||
    (String(issue?.type || '').trim().toLowerCase() === 'review_integrity' &&
      String(issue?.severity || '').trim().toLowerCase() !== 'info'))) {
    return false
  }
  const control = report.generation_control
  const passesReadingGate = Number(report.scores.editor) >= 8 && Number(report.scores.reader) >= 8
  if (!control) return report.pass === true && passesReadingGate
  if (control.paused) return false
  if (!report.pass && control.state === 'accepted_after_volume_cleanup') {
    return control.attempt_count === 1 && control.max_attempts === 1
  }
  const maxAttempts = Number(control.max_attempts)
  const attemptCount = Number(control.attempt_count)
  if (!Number.isInteger(maxAttempts) || maxAttempts < 1 || maxAttempts > 10) return false
  if (!Number.isInteger(attemptCount) || attemptCount < 1 || attemptCount > maxAttempts) return false
  if (report.pass) return report.pass === true && control.state === 'passed' && passesReadingGate
  return attemptCount === maxAttempts && control.state === 'accepted_after_limit'
}
