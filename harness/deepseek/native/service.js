// Both the native panel and the model tools use this transport. Credentials
// stay out of tool results. WorkspaceSession owns optional durable storage and
// only returns a verified session to its exact embedded platform frame.
export class PlatformError extends Error {
  constructor(message, status = 400) { super(message); this.status = status }
}

export function platformOrigin(value) {
  let url
  try { url = new URL(value) } catch { throw new PlatformError('Enter a valid HTTPS workspace address') }
  if (url.username || url.password || url.search || url.hash || !['', '/'].includes(url.pathname)) {
    throw new PlatformError('Use the workspace origin without credentials, path, query or fragment')
  }
  const local = ['localhost', '127.0.0.1', '[::1]'].includes(url.hostname)
  if (url.protocol !== 'https:' && !(url.protocol === 'http:' && local)) {
    throw new PlatformError('HTTPS is required except on loopback')
  }
  return url.origin
}

const roots = new Set(['projects', 'chapters', 'blueprints', 'characters', 'outlines', 'foreshadowings', 'volumes', 'tasks', 'references', 'resources', 'glossary', 'prompt-presets', 'patch-items', 'patch-plans', 'subplots', 'emotional-arcs', 'character-interactions', 'chapter-branches', 'imports', 'reference-chapters', 'workflow-steps', 'workflows', 'agent-reviews', 'genre-templates'])
export function apiPath(value) {
  if (typeof value !== 'string' || !value.startsWith('/') || /[%\\#\s\x00-\x1f]/u.test(value) || value.includes('..') || value.includes('//')) {
    throw new PlatformError('Use a relative API path, without encoded or traversal segments')
  }
  const path = value.startsWith('/api/') ? value.slice(4) : value
  const base = path.split('?')[0]
  if (base === '/docs/openapi.json') return '/api' + path
  if (!roots.has(base.split('/')[1]) || /\/(?:webhooks|agent-routes)(?:\/|$)/.test(base) || /\/stream(?:\/|$)/.test(base)) {
    throw new PlatformError('This endpoint is not available to the workspace plugin')
  }
  return '/api' + path
}

async function boundedJSON(response, limit = 4 * 1024 * 1024) {
  if (Number(response.headers.get('content-length')) > limit) {
    await response.body?.cancel()
    throw new PlatformError('Response is too large; request metadata or a smaller page', 413)
  }
  const reader = response.body?.getReader()
  if (!reader) return null
  const chunks = []
  let bytes = 0
  try {
    while (true) {
      const part = await reader.read()
      if (part.done) break
      bytes += part.value.byteLength
      if (bytes > limit) throw new PlatformError('Response is too large; request metadata or a smaller page', 413)
      chunks.push(part.value)
    }
  } finally { await reader.cancel().catch(() => {}); reader.releaseLock() }
  const buffer = new Uint8Array(bytes)
  let offset = 0
  for (const chunk of chunks) { buffer.set(chunk, offset); offset += chunk.length }
  try { return JSON.parse(new TextDecoder().decode(buffer)) } catch {
    throw new PlatformError('Workspace did not return JSON; check its address and availability', 502)
  }
}

export class PlatformService {
  constructor(send = globalThis.fetch) {
    this.send = send
    this.epoch = 0
    this.session = null
    this.pending = new Set()
    this.closed = false
    this.closing = false
  }
  status() {
    return { connected: Boolean(this.session), baseUrl: this.session?.baseUrl || '', username: this.session?.username || '', userId: this.session?.userId || '' }
  }
  invalidate() {
    this.epoch++
    this.session = null
    for (const controller of this.pending) controller.abort()
    this.pending.clear()
  }
  async exchange(baseUrl, path, method, body, token, signal, timeout = 120000, extraHeaders = {}) {
    if (this.closed) throw new PlatformError('Plugin is unloaded', 409)
    const controller = new AbortController()
    const combined = AbortSignal.any([controller.signal, AbortSignal.timeout(timeout), ...(signal ? [signal] : [])])
    this.pending.add(controller)
    try {
      const response = await this.send(baseUrl + path, {
        method, signal: combined, redirect: 'manual',
        headers: { Accept: 'application/json', ...(body === undefined ? {} : { 'Content-Type': 'application/json' }), ...(token ? { Authorization: 'Bearer ' + token } : {}), ...extraHeaders },
        ...(body === undefined ? {} : { body: JSON.stringify(body) }),
      })
      if (response.status >= 300 && response.status < 400) {
        await response.body?.cancel()
        throw new PlatformError('Workspace redirected the request; use its final HTTPS origin', 502)
      }
      const data = await boundedJSON(response)
      combined.throwIfAborted()
      return { status: response.status, data }
    } finally { this.pending.delete(controller) }
  }
  async login({ baseUrl, username, password }, signal) {
    if (this.closing) throw new PlatformError('Plugin is unloaded', 409)
    const origin = platformOrigin(baseUrl)
    if (typeof username !== 'string' || !username.trim() || typeof password !== 'string' || !password) throw new PlatformError('Username and password are required')
    const previous = this.session
    this.invalidate()
    const epoch = this.epoch
    // Retire the old login without delaying or letting its result affect a new one.
    if (previous) await this.revoke(previous)
    if (epoch !== this.epoch) throw new PlatformError('Login was superseded or cancelled', 409)
    const result = await this.exchange(origin, '/api/auth/login', 'POST', { username, password }, undefined, signal, 30000)
    const token = result.data?.token
    if (epoch !== this.epoch || signal?.aborted || this.closed) {
      if (token) await this.revoke({ baseUrl: origin, token })
      throw new PlatformError('Login was superseded or cancelled', 409)
    }
    if (result.status !== 200 || typeof token !== 'string' || !token) throw new PlatformError('Sign-in failed; check credentials and server availability', result.status || 502)
    this.session = { baseUrl: origin, token, username: result.data.username || username, userId: result.data.user_id || '' }
    return this.status()
  }
  async revoke(session) {
    if (session.borrowed) return true
    try {
      const result = await this.exchange(session.baseUrl, '/api/auth/logout', 'POST', undefined, session.token, undefined, 3000)
      return result.status === 200
    } catch { return false }
  }
  async adopt({ baseUrl, token, verify = false }, signal) {
    const origin = platformOrigin(baseUrl)
    if (!verify && this.session?.baseUrl === origin && this.session?.token === token) return this.status()
    if (this.session?.baseUrl !== origin || this.session?.token !== token) this.invalidate()
    if (!token) return this.status()
    if (typeof token !== 'string' || token.length > 4096) throw new PlatformError('Invalid platform session')
    const epoch = this.epoch
    const result = await this.exchange(origin, '/api/auth/check', 'GET', undefined, token, signal, 10000)
    if (epoch !== this.epoch || signal?.aborted || this.closing) throw new PlatformError('Session changed', 409)
    if (result.status === 401) {
      this.invalidate()
      throw new PlatformError('Platform sign-in expired', 401)
    }
    if (result.status !== 200) throw new PlatformError('Unable to verify platform sign-in; retry when the server is available', 502)
    this.session = { baseUrl: origin, token, username: result.data.username || '', userId: result.data.user_id || '', borrowed: true }
    return this.status()
  }
  async logout() {
    const session = this.session
    this.invalidate()
    return { ...this.status(), revoked: !session || await this.revoke(session) }
  }
  async request({ path, method = 'GET', body }, signal) {
    if (this.closing) throw new PlatformError('Plugin is unloaded', 409)
    const endpoint = apiPath(path)
    if (!['GET', 'POST', 'PUT', 'PATCH', 'DELETE'].includes(method)) throw new PlatformError('Unsupported HTTP method')
    if (method === 'GET' && body !== undefined) throw new PlatformError('GET cannot carry a body')
    if (endpoint.startsWith('/api/docs/') && method !== 'GET') throw new PlatformError('Documentation is read-only')
    if (body !== undefined && JSON.stringify(body).length > 1024 * 1024) throw new PlatformError('Request is too large', 413)
    const session = this.session
    if (!session) throw new PlatformError('Sign in from the writing workspace panel first', 401)
    const epoch = this.epoch
    const result = await this.exchange(session.baseUrl, endpoint, method, body, session.token, signal)
    if (epoch !== this.epoch) throw new PlatformError('Session changed; refresh before continuing', 409)
    if (result.status === 401) this.invalidate()
    return result
  }
  async pluginVersion(signal) {
    if (this.closing) throw new PlatformError('Plugin is unloaded', 409)
    const session = this.session
    if (!session) throw new PlatformError('Sign in from the writing workspace panel first', 401)
    const epoch = this.epoch
    const result = await this.exchange(session.baseUrl, '/harness/deepseek/native.version', 'GET', undefined, session.token, signal, 10000)
    if (epoch !== this.epoch) throw new PlatformError('Session changed; refresh before continuing', 409)
    if (result.status === 401) this.invalidate()
    if (result.status !== 200 || typeof result.data?.version !== 'string') throw new PlatformError('Unable to read the platform plugin version', result.status || 502)
    return { version: result.data.version }
  }
  async dispose() {
    this.closing = true
    await this.logout()
    this.closed = true
  }
}
