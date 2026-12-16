export const GUIDE_KEY = 'nb_first_run_guide_done'
export const GUIDE_SESSION_KEY = 'nb_first_run_guide_deferred'

interface GuideStorage {
  getItem(key: string): string | null
  setItem(key: string, value: string): void
  removeItem(key: string): void
}

export function shouldOpenGuideAutomatically(
  token: string | null | undefined,
  userKey: string,
  persistent: GuideStorage = localStorage,
  session: GuideStorage = sessionStorage,
): boolean {
  return Boolean(token) && Boolean(String(userKey || '').trim())
    && !persistent.getItem(scopedGuideKey(GUIDE_KEY, userKey))
    && !session.getItem(scopedGuideKey(GUIDE_SESSION_KEY, userKey))
}

export function deferGuide(userKey: string, session: GuideStorage = sessionStorage): void {
  session.setItem(scopedGuideKey(GUIDE_SESSION_KEY, userKey), '1')
}

export function completeGuide(
  userKey: string,
  persistent: GuideStorage = localStorage,
  session: GuideStorage = sessionStorage,
): void {
  persistent.setItem(scopedGuideKey(GUIDE_KEY, userKey), '1')
  session.removeItem(scopedGuideKey(GUIDE_SESSION_KEY, userKey))
}

export function scopedGuideKey(key: string, userKey: string): string {
  const scope = String(userKey || '').trim() || 'unknown-user'
  return `${key}:${scope}`
}
