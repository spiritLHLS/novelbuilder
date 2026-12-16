export type ReasoningEffort = 'inherit' | 'auto' | 'none' | 'low' | 'medium' | 'high' | 'xhigh' | 'max'

export interface GenerationTaskPolicy {
  max_tokens: number
  reasoning_effort: ReasoningEffort
}

export interface ProjectGenerationSettings {
  schema_version: number
  revision: number
  quality: {
    chapter_final_attempts: number
    reviewer_contract_attempts: number
    volume_cleanup_attempts: number
  }
  recovery: {
    segment_continuity_attempts: number
    segment_adjustment_attempts: number
    state_settlement_attempts: number
    foreshadowing_attempts: number
    structured_timeout_seconds: number
  }
  task_policies: Record<string, GenerationTaskPolicy>
}

export interface ProjectGenerationSettingsResponse {
  data: ProjectGenerationSettings
  defaults: ProjectGenerationSettings
}

export function cloneGenerationSettings(settings: ProjectGenerationSettings): ProjectGenerationSettings {
  return JSON.parse(JSON.stringify(settings)) as ProjectGenerationSettings
}
