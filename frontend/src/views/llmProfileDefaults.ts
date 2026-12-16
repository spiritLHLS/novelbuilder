export const DEFAULT_LLM_BASE_URL = ''
export const DEFAULT_LLM_MODEL = ''
export const DEFAULT_LLM_FALLBACK_MODELS: readonly string[] = []
export const DEFAULT_CONTEXT_WINDOW = 200_000
export const DEEPSEEK_V4_PRO_MODEL = 'deepseek-v4-pro'
export const DEEPSEEK_V4_PRO_CONTEXT_WINDOW = 1_048_576

const OPENAI_V1_HOSTS = new Set([
  'api.openai.com',
  'api.deepseek.com',
])

export function normalizeLLMEndpoint(
  provider: string,
  baseURL: string,
  apiStyle: string,
): { baseURL: string; apiStyle: string } {
  const aliases: Record<string, string> = {
    chat_completions: '/chat/completions',
    claude: '/messages',
    responses: '/responses',
  }
  let normalizedStyle = aliases[apiStyle.trim()] ?? apiStyle.trim()
  const rawBaseURL = baseURL.trim()
  if (!rawBaseURL) return { baseURL: '', apiStyle: normalizedStyle }

  try {
    const url = new URL(rawBaseURL)
    let path = url.pathname.replace(/\/+$/, '')
    const styleEndpoint = ['/chat/completions', '/responses', '/messages']
      .find(endpoint => normalizedStyle.toLowerCase().replace(/\/+$/, '').endsWith(endpoint))
    if (styleEndpoint && path.toLowerCase().endsWith(styleEndpoint)) {
      path = path.slice(0, -styleEndpoint.length).replace(/\/+$/, '')
    }
    const openAIStyle = provider === 'openai' || provider === 'openai_compatible'
    if (openAIStyle && normalizedStyle !== 'gemini' && !normalizedStyle.endsWith('/messages') && OPENAI_V1_HOSTS.has(url.hostname.toLowerCase())) {
      if (!path && !normalizedStyle.toLowerCase().startsWith('/v1/')) path = '/v1'
      if (path.toLowerCase() === '/v1' && normalizedStyle.toLowerCase().startsWith('/v1/')) {
        normalizedStyle = normalizedStyle.slice(3)
      }
    }
    url.pathname = path || ''
    url.search = ''
    url.hash = ''
    return { baseURL: url.toString().replace(/\/$/, ''), apiStyle: normalizedStyle }
  } catch {
    return { baseURL: rawBaseURL.replace(/\/$/, ''), apiStyle: normalizedStyle }
  }
}

export function sameLLMCredentialEndpoint(
	current: Pick<LLMProfileForm, 'provider' | 'base_url' | 'api_style'>,
	saved: Pick<LLMProfileForm, 'provider' | 'base_url' | 'api_style'>,
): boolean {
	const currentEndpoint = normalizeLLMEndpoint(current.provider, current.base_url, current.api_style)
	const savedEndpoint = normalizeLLMEndpoint(saved.provider, saved.base_url, saved.api_style)
	return current.provider.trim().toLowerCase() === saved.provider.trim().toLowerCase()
		&& currentEndpoint.baseURL === savedEndpoint.baseURL
		&& currentEndpoint.apiStyle === savedEndpoint.apiStyle
}

export type LLMProfileForm = {
  name: string
  provider: string
  base_url: string
  api_key: string
  model_name: string
  max_tokens: number
  context_window: number
  temperature: number
  top_p: number | null
  top_p_enabled: boolean
  frequency_penalty: number | null
  frequency_penalty_enabled: boolean
  presence_penalty: number | null
  presence_penalty_enabled: boolean
  seed: number | null
  seed_enabled: boolean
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
}

export function createDefaultLLMProfileForm(): LLMProfileForm {
  return {
    name: '',
    provider: 'openai_compatible',
    base_url: DEFAULT_LLM_BASE_URL,
    api_key: '',
    model_name: DEFAULT_LLM_MODEL,
    max_tokens: 0,
    context_window: DEFAULT_CONTEXT_WINDOW,
    temperature: 0.7,
    // Leave sampling controls to the provider unless the author explicitly
    // enables one. Sending no-op values causes avoidable compatibility retries
    // on otherwise usable OpenAI-compatible relays.
    top_p: null,
    top_p_enabled: false,
    frequency_penalty: null,
    frequency_penalty_enabled: false,
    presence_penalty: null,
    presence_penalty_enabled: false,
    seed: null,
    seed_enabled: false,
    rpm_limit: 0,
    tpm_limit: 0,
    thinking_mode: 'disabled',
    thinking_budget: 0,
    reasoning_effort: '',
    anthropic_beta: '',
    omit_max_tokens: true,
    // Keep the creative sampling default visible while preserving the explicit
    // opt-out for relays that reject temperature.
    omit_temperature: false,
    api_style: '/chat/completions',
    failover_enabled: true,
    failover_priority: 0,
    auto_discover_models: true,
    fallback_models: [...DEFAULT_LLM_FALLBACK_MODELS],
    is_default: false,
  }
}

export function inferLLMProvider(baseURL: string): string | null {
  const url = baseURL.trim().toLowerCase()
  if (url.includes('generativelanguage.googleapis.com') || url.includes('googleapis.com')) return 'gemini'
  if (url.includes('openai.com')) return 'openai'
  if (url.includes('anthropic.com')) return 'anthropic'
  if (
    url.includes('deepseek.com') ||
    url.includes('localhost') ||
    url.includes('127.0.0.1') ||
    url.includes('ollama')
  ) {
    return 'openai_compatible'
  }
  return null
}

export function isDeepSeekV4ProModel(modelName: string): boolean {
  return modelName.trim().toLowerCase().includes(DEEPSEEK_V4_PRO_MODEL)
}

export function defaultContextWindowForProfile(_baseURL: string, modelName: string): number {
  return isDeepSeekV4ProModel(modelName)
    ? DEEPSEEK_V4_PRO_CONTEXT_WINDOW
    : DEFAULT_CONTEXT_WINDOW
}

export function applyDeepSeekV4ProDefaults(form: LLMProfileForm): void {
  form.provider = 'openai_compatible'
  form.api_style = '/chat/completions'
  form.context_window = DEEPSEEK_V4_PRO_CONTEXT_WINDOW
  form.thinking_mode = 'disabled'
  form.thinking_budget = 0
  form.anthropic_beta = ''
  form.omit_temperature = false
  if (!form.reasoning_effort) form.reasoning_effort = 'high'
}
