export interface LLMProfile {
  id: string
  name: string
  provider: string
  base_url: string
  model_name: string
  max_tokens: number
  context_window: number
  temperature: number
  top_p: number | null
  frequency_penalty: number | null
  presence_penalty: number | null
  seed: number | null
  rpm_limit: number
  tpm_limit: number
  thinking_mode: string
  thinking_budget: number
  reasoning_effort: string
  anthropic_beta: string
  omit_max_tokens: boolean
  omit_temperature: boolean
  api_style: string
  failover_enabled: boolean
  failover_priority: number
  auto_discover_models: boolean
  fallback_models: string[]
  is_default: boolean
  has_api_key: boolean
  masked_api_key: string
}

export interface ProfileUsage {
  profile_id: string
  chapter_count: number
  input_tokens: number
  output_tokens: number
  total_tokens: number
  estimated_source: string
}
