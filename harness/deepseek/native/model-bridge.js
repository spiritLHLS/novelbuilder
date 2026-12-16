import { randomUUID } from 'node:crypto'
import { PlatformError } from './service.js'

const MAX_OUTPUT = 2 * 1024 * 1024
const delay = (ms, signal) => new Promise(resolve => {
  if (signal.aborted) return resolve()
  const done = () => { clearTimeout(timer); signal.removeEventListener('abort', done); resolve() }
  const timer = setTimeout(done, ms)
  signal.addEventListener('abort', done, { once: true })
})

export async function modelCatalog(llm) {
  const providers = llm.listProviders().slice(0, 64).map(provider => provider.id)
  const results = await Promise.allSettled(providers.map(provider => llm.listModels(provider)))
  return results.flatMap(result => result.status === 'fulfilled' ? result.value : []).slice(0, 512)
}

export async function modelSelection(llm, input, signal) {
  const catalog = await llm.listModels(input.provider)
  if (!catalog.some(model => model.id === input.model)) throw new PlatformError('Choose an available local DSH model')
  const info = await llm.resolveModelInfo(input.provider, input.model, signal)
  const reasoning = info.reasoning?.efforts || []
  const effort = input.reasoningEffort || info.reasoning?.defaultEffort || ''
  if (effort && !reasoning.some(item => item.id === effort)) throw new PlatformError('Choose a supported reasoning effort')
  return {
    provider: info.provider, id: info.id, name: info.name,
    reasoning_effort: effort,
    context_window: info.context?.contextWindow || 32768,
    max_tokens: Math.min(info.defaultMaxTokens || 8192, 262144),
    efforts: reasoning,
  }
}

export async function runModel(ctx, model, request, signal) {
  const requested = request.reasoning_effort || model.reasoning_effort
  let effort = requested
  if (requested && requested !== model.reasoning_effort) {
    const supported = new Set((model.efforts || []).map(item => item.id))
    if (requested === 'none' && !supported.has('none') && supported.has('off')) effort = 'off'
    if (requested === 'none' && !model.reasoning_effort && !supported.size) effort = ''
    if (effort && !supported.has(effort)) {
      throw Object.assign(new PlatformError('Task reasoning effort unavailable in DSH'), { code: 'UNSUPPORTED_REASONING_EFFORT' })
    }
  }
  const prepared = await ctx.llm.prepareCall({
    provider: model.provider, model: model.id,
    ...(effort ? { reasoningEffort: effort } : {}),
    maxTokens: Math.min(request.max_tokens || model.max_tokens, model.max_tokens),
    ...(request.temperature === undefined ? {} : { temperature: request.temperature }),
    ...(request.stop?.length ? { stop: request.stop } : {}),
  }, signal)
  signal.throwIfAborted()
  // Store the exact canonical input locally before provider I/O. An isolated
  // Session is flushed and detached per call, so manuscript history is durable
  // without accumulating live sessions or mixing platform prompts into chat.
  const id = 'novelbuilder-' + randomUUID()
  // New hosts create the persistence handle through sessionData. Older
  // SessionStores prepare by id and need an explicit handle before enter().
  const sessionData = ctx.get?.('sessionData')
  let handle, detach
  try {
    let session
    if (typeof sessionData?.create === 'function') {
      handle = await sessionData.create(id, undefined, { signal })
      session = ctx.sessions.prepare(handle, { mode: 'create' })
    } else {
      session = ctx.sessions.prepare(id)
      handle = await ctx.sessionPersistence.create(session.header)
    }
    signal.throwIfAborted()
    detach = ctx.sessions.enter(session)
    ctx.sessions.announce(session)
    const record = data => session.append('user/message', {
      id: randomUUID(), role: 'user', source: { kind: 'user' },
      content: [{ type: 'text', text: JSON.stringify(data) }],
    }, { surfaceOp: 'append' })
    record({ type: 'novelbuilder.model.request', requestId: request.id, config: prepared.config, messages: request.messages })
    if (!await ctx.sessions.flush(session)) throw new PlatformError('DSH session persistence is unavailable')
    signal.throwIfAborted()
    const messages = request.messages.map(message => ({
      id: randomUUID(), role: message.role,
      source: message.role === 'system' ? { kind: 'system-prompt' } : message.role === 'assistant' ? { kind: 'model', provider: model.provider, model: model.id } : { kind: 'user' },
      content: [{ type: 'text', text: message.content }],
    }))
    const blocks = new Map()
    let bytes = 0, finish, usage = {}
    try {
      for await (const chunk of prepared.stream({ ...prepared.config, messages, signal, sessionId: session.id })) {
        signal.throwIfAborted()
        if (chunk.type === 'text-delta') {
          bytes += Buffer.byteLength(chunk.text)
          if (bytes > MAX_OUTPUT) throw new PlatformError('Model output exceeds the bridge limit')
          blocks.set(chunk.index, (blocks.get(chunk.index) || '') + chunk.text)
        } else if (chunk.type === 'block-end' && chunk.block?.type === 'text' && !blocks.has(chunk.index)) {
          bytes += Buffer.byteLength(chunk.block.text)
          if (bytes > MAX_OUTPUT) throw new PlatformError('Model output exceeds the bridge limit')
          blocks.set(chunk.index, chunk.block.text)
        } else if (chunk.type === 'tool-call-delta') {
          throw new PlatformError('Platform text generation does not permit local tool calls')
        } else if (chunk.type === 'usage') usage = chunk.usage
        else if (chunk.type === 'finish') finish = chunk.reason
      }
      signal.throwIfAborted()
      if (!finish || !['stop', 'max-tokens'].includes(finish.kind)) {
        const error = new Error('Local model did not complete')
        error.code = finish?.failure?.code || 'INCOMPLETE'
        throw error
      }
      const content = [...blocks].sort(([a], [b]) => a - b).map(([, value]) => value).join('')
      if (!content.trim()) {
        throw Object.assign(new PlatformError('Local model returned no text'), {
          code: finish.kind === 'max-tokens' ? 'REASONING_BUDGET_EXHAUSTED' : 'EMPTY_OUTPUT',
        })
      }
      const result = { id: request.id, content, input_tokens: usage.inputTokens || 0, output_tokens: usage.outputTokens || 0, finish_reason: finish.kind }
      record({ type: 'novelbuilder.model.result', ...result })
      await ctx.sessions.flush(session)
      signal.throwIfAborted()
      return result
    } catch (error) {
      record({ type: 'novelbuilder.model.failure', requestId: request.id, code: signal.aborted ? 'ABORTED' : safeCode(error) })
      await ctx.sessions.flush(session)
      throw error
    }
  } finally {
    try { detach?.() } finally { await handle?.close() }
  }
}

function safeCode(error) { return /^[A-Z_0-9]{1,80}$/.test(error?.code || '') ? error.code : 'MODEL_ERROR' }

export class ModelBridge {
  constructor(ctx, platform) {
    this.ctx = ctx; this.platform = platform; this.connection = null
    this.revision = 0
    this.state = { online: false, error: '', model: null, active: 0 }
  }
  status() { return { ...this.state } }
  async remote(connection, path, body, signal, busy = false) {
    const result = await this.platform.exchange(connection.session.baseUrl, '/api/dsh/' + path, 'POST', body, connection.session.token, signal, 30000,
      { 'X-DSH-Connection': connection.lease || '', 'X-DSH-Busy': String(busy) })
    if (result.status !== 200) throw new PlatformError(result.status === 401 ? 'Platform sign-in expired' : result.status === 409 ? 'Connection was replaced or disabled; reconnect explicitly' : 'Model bridge request failed', result.status)
    return result.data
  }
  async start(input, signal) {
    const revision = this.revision + 1
    await this.stop()
    if (revision !== this.revision) throw new PlatformError('Connection cancelled or superseded', 409)
    const session = this.platform.session
    if (!session) throw new PlatformError('Sign in inside the platform first', 401)
    const model = await modelSelection(this.ctx.llm, input, signal)
    if (revision !== this.revision) throw new PlatformError('Connection cancelled or superseded', 409)
    signal?.throwIfAborted()
    const connection = { session, model, controller: new AbortController(), inflight: null, completed: null, lease: '' }
    this.connection = connection
    try {
      const result = await this.remote(connection, 'connect', model, AbortSignal.any([connection.controller.signal, ...(signal ? [signal] : [])]))
      connection.lease = result.lease
      if (this.connection !== connection || signal?.aborted) { await this.remote(connection, 'disconnect').catch(() => {}); throw new PlatformError('Connection cancelled', 409) }
      this.state = { online: true, error: '', model, active: 0 }
      connection.loop = this.loop(connection)
      return this.status()
    } catch (error) {
      if (this.connection === connection) { this.connection = null; this.state = { online: false, error: error.message, model, active: 0 } }
      connection.controller.abort(); throw error
    }
  }
  async stop(disable = false) {
    this.revision++
    const connection = this.connection
    this.connection = null
    this.state = { ...this.state, online: false, active: 0, error: '' }
    if (!connection) {
      if (disable && this.platform.session) await this.remote({ session: this.platform.session }, 'disable')
      return this.status()
    }
    connection.controller.abort(); connection.inflight?.controller.abort()
    // Retire the exact old lease; never disable a replacement from another DSH.
    try {
      if (disable) await this.remote(connection, 'disable')
      else if (connection.lease) await this.remote(connection, 'disconnect').catch(() => {})
    } finally { await connection.loop }
    return this.status()
  }
  async loop(connection) {
    const signal = connection.controller.signal
    let failedSince = 0
    try {
      while (!signal.aborted) {
        try {
          if (connection.completed) {
            try { await this.remote(connection, 'result', connection.completed, signal) }
            catch (error) { if (error.status !== 409) throw error }
            connection.completed = null
          }
          const poll = await this.remote(connection, 'poll', undefined, signal, Boolean(connection.inflight))
          failedSince = 0
          if (connection.inflight && !poll.active.includes(connection.inflight.id)) connection.inflight.controller.abort()
          if (poll.request && !connection.inflight && !connection.completed) {
            const current = { id: poll.request.id, controller: new AbortController() }
            connection.inflight = current
            if (this.connection === connection) this.state = { ...this.state, active: 1 }
            current.work = runModel(this.ctx, connection.model, poll.request, AbortSignal.any([signal, current.controller.signal, AbortSignal.timeout(15 * 60 * 1000)]))
              .then(result => { if (!signal.aborted && !current.controller.signal.aborted) connection.completed = result })
              .catch(error => { if (!signal.aborted && !current.controller.signal.aborted) connection.completed = { id: current.id, content: '', error: safeCode(error) } })
              .finally(() => { if (connection.inflight === current) connection.inflight = null; if (this.connection === connection) this.state = { ...this.state, active: 0 } })
          }
          // An active request is deliberately redelivered until settlement;
          // deduplication above prevents a lost response from invoking twice.
          if (connection.inflight || connection.completed) await delay(750, signal)
        } catch (error) {
          if (signal.aborted) break
          if ([401, 409].includes(error.status)) throw error
          failedSince ||= Date.now()
          if (Date.now() - failedSince >= 25000) throw new PlatformError('Model bridge disconnected; reconnect explicitly')
          await delay(1500, signal)
        }
      }
    } catch (error) {
      if (this.connection === connection) this.state = { ...this.state, online: false, error: error.message, active: 0 }
    } finally {
      connection.controller.abort(); connection.inflight?.controller.abort()
      await connection.inflight?.work
      if (this.connection === connection) this.connection = null
    }
  }
}
