import type { LLMFailoverPolicy } from '@/api'

const MAX_QUALITY_SEQUENCE_ATTEMPTS = 10
const MAX_TRANSPORT_RETRIES = 2
const MIN_QUALITY_CYCLE_TIMEOUT_SECONDS = 300
const MAX_QUALITY_CYCLE_TIMEOUT_SECONDS = 5400

function uniqueProfileIds(values: string[]): string[] {
  const seen = new Set<string>()
  return values.filter((value) => {
    const id = value.trim()
    if (!id || seen.has(id)) return false
    seen.add(id)
    return true
  }).map(value => value.trim())
}

export function normalizeLLMFailoverPolicy(policy: LLMFailoverPolicy): LLMFailoverPolicy {
  const excludedProfileIds = uniqueProfileIds(policy.excluded_profile_ids)
  const excluded = new Set(excludedProfileIds)
  const creativeProfileOrder = uniqueProfileIds(policy.creative_profile_order)
    .filter(id => !excluded.has(id))
  const creative = new Set(creativeProfileOrder)
  const advancedProfileOrder = uniqueProfileIds(policy.advanced_profile_order)
    .filter(id => !excluded.has(id) && !creative.has(id))
  const escalationAfterFailures = Math.min(
    MAX_QUALITY_SEQUENCE_ATTEMPTS - 1,
    Math.max(1, Math.trunc(policy.quality_escalation_after_failures || 1)),
  )
  const advancedAttemptLimit = Math.min(
    MAX_QUALITY_SEQUENCE_ATTEMPTS - escalationAfterFailures,
    Math.max(1, Math.trunc(policy.advanced_quality_attempt_limit || 1)),
  )

  return {
    ...policy,
    retry_count: Math.min(
      MAX_TRANSPORT_RETRIES,
      Math.max(0, Math.trunc(policy.retry_count || 0)),
    ),
    max_delay_ms: Math.max(policy.base_delay_ms, policy.max_delay_ms),
    profile_order: uniqueProfileIds(policy.profile_order).filter(id => !excluded.has(id)),
    creative_profile_order: creativeProfileOrder,
    advanced_profile_order: advancedProfileOrder,
    quality_escalation_after_failures: escalationAfterFailures,
    advanced_quality_attempt_limit: advancedAttemptLimit,
    quality_cycle_timeout_seconds: Math.min(
      MAX_QUALITY_CYCLE_TIMEOUT_SECONDS,
      Math.max(
        MIN_QUALITY_CYCLE_TIMEOUT_SECONDS,
        Math.trunc(policy.quality_cycle_timeout_seconds || 3600),
      ),
    ),
    excluded_profile_ids: excludedProfileIds,
  }
}
