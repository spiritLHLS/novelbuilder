export const isDSHEmbed = () => window.location.pathname === '/dsh/'
const embedded = () => isDSHEmbed() && window.parent !== window

export function workspaceURL(path: string): string {
  return isDSHEmbed() ? '/dsh/' + window.location.search + '#' + path : path
}

export function allowedDSHParent(origin: string): boolean {
  return origin === 'dsh-app://app' || origin === window.location.origin
}

let parentOrigin = '', protocol = 0, installed = false
let durableDrafts = false
let sessionToken: string | null = null
let ready: (() => void) | undefined
const parentReady = new Promise<void>(resolve => { ready = resolve })
const pending = new Map<string, { type: string; resolve: (data: any) => void; reject: (error: Error) => void }>()
const logoutKey = 'nb_dsh_pending_signout'

function channel(): string {
  const value = new URLSearchParams(window.location.search).get('channel') || ''
  return /^[a-f0-9-]{36}$/.test(value) ? value : ''
}
function post(data: Record<string, unknown>): void {
  if (embedded() && parentOrigin && channel()) window.parent.postMessage({ ...data, channel: channel() }, parentOrigin)
}
function unavailable(): Error { return new Error('暂时无法恢复访问权限，请检查连接后重试') }

export function installDSHEmbed(): void {
  if (!embedded() || installed) return
  installed = true
  window.addEventListener('message', event => {
    if (event.source !== window.parent || !allowedDSHParent(event.origin) || event.data?.channel !== channel()) return
    if (event.data?.type === 'novelbuilder.hello') {
      parentOrigin = event.origin
      protocol = event.data.protocol === 2 ? 2 : 0
      durableDrafts = protocol === 2 && event.data.drafts === 1
      ready?.(); ready = undefined
      if (sessionToken !== null) publishDSHSession(sessionToken)
    } else if (event.origin === parentOrigin && event.data?.type === 'novelbuilder.modelChanged') {
      window.dispatchEvent(new Event('dsh-model-source-changed'))
    } else if (event.origin === parentOrigin) {
      const task = pending.get(event.data?.requestId)
      if (!task || event.data.type !== task.type + 'Result') return
      pending.delete(event.data.requestId)
      if (event.data.error) task.reject(task.type === 'novelbuilder.draft' ? new Error('本机草稿同步失败，请及时保存或复制正文') : unavailable())
      else task.resolve(event.data)
    }
  })
}

async function rpc(type: string, input: Record<string, unknown> = {}): Promise<any> {
  let timer: ReturnType<typeof setTimeout> | undefined
  let cancelled = false
  const requestId = crypto.randomUUID()
  try {
    return await Promise.race([
      (async () => {
        await parentReady
        if (cancelled) throw unavailable()
        // Older plugin releases do not own durable browser sessions.
        if (protocol < 2) return { token: '', forgotten: true }
        if (type === 'novelbuilder.draft' && !durableDrafts) return { value: null, persistent: false }
        return new Promise((resolve, reject) => {
          pending.set(requestId, { type, resolve, reject })
          post({ type, requestId, ...input })
        })
      })(),
      new Promise((_, reject) => { timer = setTimeout(() => reject(unavailable()), 15000) }),
    ])
  } finally { cancelled = true; clearTimeout(timer); pending.delete(requestId) }
}

export async function forgetDSHSession(token: string): Promise<void> {
  if (!embedded() || !token) return
  // If the process exits before the Host acknowledges sign-out, the next
  // document retries forgetting this exact token before attempting restoration.
  localStorage.setItem(logoutKey, token)
  await rpc('novelbuilder.forget', { token })
  if (localStorage.getItem(logoutKey) === token) localStorage.removeItem(logoutKey)
}

export async function restoreDSHSession(): Promise<string> {
  if (!embedded()) return ''
  const signingOut = localStorage.getItem(logoutKey)
  if (signingOut) await forgetDSHSession(signingOut)
  const result = await rpc('novelbuilder.restore')
  if (typeof result.token !== 'string' || result.token.length > 4096) throw unavailable()
  return result.token
}

// Only verified tokens are published. Initial empty snapshots cannot sign out
// a durable session; explicit sign-out uses its own acknowledged operation.
export function publishDSHSession(token: string): void {
  sessionToken = token
  post({ type: 'novelbuilder.session', token })
}

export function publishDSHLocation(path: string): void {
  if (sessionToken) post({ type: 'novelbuilder.location', path })
}

export async function syncDSHChapterDraft(input: { op: 'get' | 'put' | 'remove'; userId: string; chapterId: string; value?: unknown; expectedId?: string }): Promise<{ value?: unknown; persistent: boolean }> {
  if (!embedded()) return { value: null, persistent: false }
  return rpc('novelbuilder.draft', input)
}
