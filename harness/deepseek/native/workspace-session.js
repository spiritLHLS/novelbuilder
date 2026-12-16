import { PlatformError, platformOrigin } from './service.js'

export const SESSION_RECORD = 'novelbuilder/platform-session'
const matches = (value, origin, token) => value?.baseUrl === origin && value?.token === token

// Use the official credentials provider, never plugin configuration or URLs.
// A tombstone permits an atomic compare-and-clear with modifyRecord; a separate
// read + deleteRecord could erase a newer login written by another process.
export class WorkspaceSession {
  constructor(platform, models, credentials) {
    this.platform = platform; this.models = models; this.credentials = credentials
    this.revision = 0; this.candidate = null; this.retired = new Set()
  }
  key(origin, token) { return origin + '\n' + token }
  async select({ baseUrl }) {
    const origin = platformOrigin(baseUrl)
    const revision = ++this.revision
    this.candidate = null
    this.platform.invalidate()
    await this.models.stop()
    if (revision !== this.revision) throw new PlatformError('Session changed', 409)
    // A workspace change suspends the old identity without signing it out.
    // Its durable credential can only be restored for that exact old origin.
    return { ...this.platform.status(), baseUrl: origin }
  }
  async adopt({ baseUrl, token, verify = false }, signal) {
    const origin = platformOrigin(baseUrl)
    if (typeof token !== 'string' || !token || token.length > 4096) throw new PlatformError('Invalid platform session')
    if (this.retired.has(this.key(origin, token))) throw new PlatformError('Platform session was signed out', 401)
    const revision = ++this.revision
    const candidate = { baseUrl: origin, token }
    this.candidate = candidate
    const current = () => revision === this.revision && !this.retired.has(this.key(origin, token)) && !signal?.aborted
    try {
      if (!matches(this.platform.session, origin, token)) {
        this.platform.invalidate()
        await this.models.stop()
      }
      if (!current()) throw new PlatformError('Session changed', 409)
      await this.platform.adopt({ baseUrl: origin, token, verify }, signal)
      if (!current()) throw new PlatformError('Session changed', 409)
      await this.credentials.modifyRecord(SESSION_RECORD, stored => {
        if (!current() || !matches(this.platform.session, origin, token)) return undefined
        if (stored?.kind === 'grant' && matches(stored.payload, origin, token)) return undefined
        return { kind: 'grant', payload: { baseUrl: origin, token } }
      })
      if (!current()) throw new PlatformError('Session changed', 409)
      return this.platform.status()
    } finally { if (this.candidate === candidate) this.candidate = null }
  }
  async restore({ baseUrl }, signal) {
    const origin = platformOrigin(baseUrl), revision = this.revision
    const stored = await this.credentials.readRecord(SESSION_RECORD)
    if (revision !== this.revision) throw new PlatformError('Session changed', 409)
    const value = stored?.kind === 'grant' ? stored.payload : null
    if (value?.baseUrl !== origin || typeof value.token !== 'string' || !value.token || this.retired.has(this.key(origin, value.token))) return { token: '' }
    try {
      await this.adopt({ baseUrl: origin, token: value.token, verify: true }, signal)
      return { token: value.token, userId: this.platform.session?.userId || '' }
    } catch (error) {
      if (error.status !== 401) throw error
      await this.forget({ baseUrl: origin, token: value.token })
      return { token: '' }
    }
  }
  async forget({ baseUrl, token }) {
    const origin = platformOrigin(baseUrl)
    if (typeof token !== 'string' || !token || token.length > 4096) throw new PlatformError('Invalid platform session')
    this.retired.add(this.key(origin, token))
    let stopped = Promise.resolve()
    if (matches(this.platform.session, origin, token) || matches(this.candidate, origin, token)) {
      this.revision++
      this.platform.invalidate()
      stopped = this.models.stop()
    }
    await Promise.all([stopped, this.credentials.modifyRecord(SESSION_RECORD, stored => {
      if (stored?.kind !== 'grant' || !matches(stored.payload, origin, token)) return undefined
      return { kind: 'grant', payload: { signedOut: true } }
    })])
    return { forgotten: true }
  }
  dispose() { this.revision++; this.candidate = null }
}
