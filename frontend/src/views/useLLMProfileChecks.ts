import { computed, onScopeDispose, ref, watch, type Ref } from 'vue'
import type { LLMModelOption, LLMProfileTestResult } from '@/api'
import type { LLMProfileForm } from './llmProfileDefaults'

// A profile may change, close, and reopen with exactly the same values while
// the previous request is still in flight. Compare request generations, never
// credentials or copies of a form containing a key.
export function useLLMProfileChecks(
  form: LLMProfileForm, open: Ref<boolean>, profileId: () => string | undefined,
) {
  const discovered = ref<LLMModelOption[] | null>(null)
  const dialogTestResult = ref<LLMProfileTestResult | null>(null)
  const loadingModels = ref(false)
  const dialogTesting = ref(false)
  let probe = 0
  let lookup = 0
  let revision = 0
  const invalidateProbe = () => {
    revision++
    probe++
    dialogTesting.value = false
    dialogTestResult.value = null
  }
  const invalidateEndpoint = () => {
    lookup++
    loadingModels.value = false
    discovered.value = null
    invalidateProbe()
  }
  watch(form, invalidateProbe, { flush: 'sync' })
  watch([open, profileId, () => form.provider, () => form.base_url, () => form.api_style, () => form.api_key],
    invalidateEndpoint, { flush: 'sync' })
  onScopeDispose(invalidateEndpoint)

  const modelNotListed = computed(() => Boolean(form.model_name && discovered.value &&
    !discovered.value.some(m => m.id === form.model_name)))
  const availableModels = computed(() => {
    const models = discovered.value || []
    const id = form.model_name
    if (!id || models.some(m => m.id === id)) return models
    return [{ id, name: id, provider: form.provider }, ...models]
  })

  function beginDiscovery() {
    const id = ++lookup
    loadingModels.value = true
    return () => open.value && lookup === id
  }

  async function runProbe(request: () => Promise<LLMProfileTestResult>) {
    const id = ++probe
    dialogTesting.value = true
    dialogTestResult.value = null
    try {
      const result = await request()
      if (open.value && probe === id) dialogTestResult.value = result
    } finally {
      if (probe === id) dialogTesting.value = false
    }
  }

  return {
    availableModels, discovered, modelNotListed, loadingModels, beginDiscovery,
    dialogTesting, dialogTestResult, runProbe, formRevision: () => revision,
  }
}
