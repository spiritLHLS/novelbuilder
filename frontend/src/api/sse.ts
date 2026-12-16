import { TOKEN_KEY } from './client'

export interface SSEConnection {
  close: () => void
}

export interface SSEMessage {
  event: string
  data: string
  id: string
}

interface SSEOptions {
  signal?: AbortSignal
  reconnect?: boolean
  retryDelayMs?: number
  onOpen?: () => void
  onMessage: (message: SSEMessage) => void
  onError?: (error: unknown) => void
}

function abortableDelay(milliseconds: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    if (signal.aborted) {
      resolve()
      return
    }
    const timer = window.setTimeout(resolve, milliseconds)
    signal.addEventListener('abort', () => {
      window.clearTimeout(timer)
      resolve()
    }, { once: true })
  })
}

async function consumeSSE(
  response: Response,
  signal: AbortSignal,
  onMessage: (message: SSEMessage) => void,
): Promise<void> {
  if (!response.body) throw new Error('SSE response has no readable body')
  const reader = response.body.getReader()
  const decoder = new TextDecoder()
  let buffer = ''
  let eventName = 'message'
  let eventID = ''
  let dataLines: string[] = []

  const dispatch = () => {
    if (dataLines.length > 0) {
      onMessage({ event: eventName, data: dataLines.join('\n'), id: eventID })
    }
    eventName = 'message'
    dataLines = []
  }
  const processLine = (rawLine: string) => {
    const line = rawLine.endsWith('\r') ? rawLine.slice(0, -1) : rawLine
    if (line === '') {
      dispatch()
      return
    }
    if (line.startsWith(':')) return
    const colon = line.indexOf(':')
    const field = colon < 0 ? line : line.slice(0, colon)
    let value = colon < 0 ? '' : line.slice(colon + 1)
    if (value.startsWith(' ')) value = value.slice(1)
    if (field === 'event') eventName = value || 'message'
    else if (field === 'data') dataLines.push(value)
    else if (field === 'id' && !value.includes('\0')) eventID = value
  }

  try {
    while (!signal.aborted) {
      const { done, value } = await reader.read()
      if (done) break
      buffer += decoder.decode(value, { stream: true })
      let newline = buffer.indexOf('\n')
      while (newline >= 0) {
        processLine(buffer.slice(0, newline))
        buffer = buffer.slice(newline + 1)
        newline = buffer.indexOf('\n')
      }
    }
    buffer += decoder.decode()
    if (buffer !== '') processLine(buffer)
    dispatch()
  } finally {
    reader.releaseLock()
  }
}

export function openAuthenticatedSSE(url: string, options: SSEOptions): SSEConnection {
  const controller = new AbortController()
  let closed = false
  const close = () => {
    if (closed) return
    closed = true
    controller.abort()
  }
  if (options.signal) {
    if (options.signal.aborted) close()
    else options.signal.addEventListener('abort', close, { once: true })
  }

  void (async () => {
    do {
      try {
        const token = localStorage.getItem(TOKEN_KEY)
        const response = await fetch(url, {
          method: 'GET',
          cache: 'no-store',
          credentials: 'same-origin',
          headers: {
            Accept: 'text/event-stream',
            ...(token ? { Authorization: `Bearer ${token}` } : {}),
          },
          signal: controller.signal,
        })
        if (!response.ok) {
          if (response.status === 401) {
            localStorage.removeItem(TOKEN_KEY)
            localStorage.removeItem('nb_user_id')
            localStorage.removeItem('nb_username')
            localStorage.removeItem('nb_role')
            close()
            if (window.location.pathname !== '/login') window.location.assign(window.location.pathname === '/dsh/' ? '/dsh/' + window.location.search + '#/login' : '/login')
          }
          const detail = (await response.text()).slice(0, 500)
          throw new Error(detail || `SSE request failed with HTTP ${response.status}`)
        }
        options.onOpen?.()
        await consumeSSE(response, controller.signal, options.onMessage)
        if (!closed) throw new Error('SSE stream ended unexpectedly')
      } catch (error) {
        if (closed || controller.signal.aborted) return
        options.onError?.(error)
        if (!options.reconnect) return
        await abortableDelay(Math.max(250, options.retryDelayMs ?? 2000), controller.signal)
      }
    } while (!closed && options.reconnect)
  })()

  return { close }
}
