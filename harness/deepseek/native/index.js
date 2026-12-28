import { PlatformService, PlatformError } from './service.js'
import { ModelBridge, modelCatalog, modelSelection } from './model-bridge.js'
import { WorkspaceSession } from './workspace-session.js'

// Keep the entry loadable from both linked directories and packed installs.
// The optional chat tools use the injected registry's wire-level JSON Schema;
// importing its SDK here makes the entire workspace depend on SDK resolution.
export const inject = ['connection', 'llm', 'sessions', 'sessionPersistence', 'credentials']

export function apply(ctx) {
  const platform = new PlatformService()
  const models = new ModelBridge(ctx, platform)
  const workspace = new WorkspaceSession(platform, models, ctx.credentials)
  ctx.effect(() => async () => { workspace.dispose(); await models.stop(); await platform.dispose() })
  // Connection authenticates the Desktop/Web owner before exact routes run.
  ctx.connection.fetch.register({
    path: '/api/novelbuilder.bridge', methods: ['POST'], requestBody: 'buffered',
    async fetch(request) {
      try {
        const text = await request.text()
        if (text.length > 1024 * 1024) throw new PlatformError('Request is too large', 413)
        const input = JSON.parse(text)
        let result
        if (input.action === 'status') result = { ...platform.status(), bridge: models.status() }
        else if (input.action === 'pluginVersion') result = await platform.pluginVersion(request.signal)
        else if (input.action === 'models') result = await modelCatalog(ctx.llm)
        else if (input.action === 'modelInfo') result = await modelSelection(ctx.llm, input, request.signal)
        else if (input.action === 'connectModel') result = await models.start(input, request.signal)
        else if (input.action === 'disconnectModel') result = await models.stop(input.disable === true)
        else if (input.action === 'adopt') result = await workspace.adopt(input, request.signal)
        else if (input.action === 'restore') result = await workspace.restore(input, request.signal)
        else if (input.action === 'forget') result = await workspace.forget(input)
        else if (input.action === 'selectWorkspace') result = await workspace.select(input)
        else if (input.action === 'login') result = await platform.login(input, request.signal)
        else if (input.action === 'logout') {
          const session = platform.session
          if (session) await workspace.forget({ baseUrl: session.baseUrl, token: session.token })
          result = await platform.logout()
        }
        else if (input.action === 'request') result = await platform.request(input, request.signal)
        else throw new PlatformError('Unknown action')
        return Response.json({ data: result }, { headers: { 'Cache-Control': 'no-store' } })
      } catch (error) {
        return Response.json({ error: error instanceof PlatformError ? error.message : 'Operation failed or cancelled; refresh to check its final state' }, { status: error instanceof PlatformError ? error.status : 502, headers: { 'Cache-Control': 'no-store' } })
      }
    },
  })
  ctx.inject(['tools'], toolsContext => registerTools(toolsContext, platform))
}

function registerTools(ctx, platform) {
  ctx.tools.register({
    name: 'novelbuilder_request',
    description: 'Use the signed-in writing platform with the CURRENT DSH MODEL. Never ask for passwords in chat. First call novelbuilder_guide, then GET /docs/openapi.json for the runtime route index. Supports project, blueprint, outline, character, chapter creation/edit/regeneration/review/restore and settings via existing APIs. Read the current version before chapter edits/restores and pass it. Check returned HTTP status; 409 means conflict, never overwrite blindly. POST generation returns a durable task: read its state; cancelling the tool does not cancel an accepted task. Destructive actions require user intent and normal Harness tool approval. Do not retry uncertain mutations. Panel selection is not implicit tool context: always use explicit IDs.',
    parameters: {
      type: 'object',
      properties: {
        path: { type: 'string', description: 'Relative API path; never a full URL. GET /docs/openapi.json lists routes. novelbuilder_guide has common JSON examples.' },
        method: { type: 'string', description: 'GET (default), POST, PUT, PATCH, DELETE' },
        body: { description: 'JSON request body matching the API schema, including version for chapter mutations.' },
      },
      required: ['path'],
    },
    output: { schema: {}, render: (_args, result) => [{ type: 'text', text: JSON.stringify(result) }] },
    isConcurrencySafe: args => validRequest(args) && (!args.method || args.method === 'GET'),
    execute: (args, exec) => {
      if (!validRequest(args)) throw new PlatformError('Expected an API path string and an optional HTTP method string')
      return platform.request(args, exec.signal)
    },
  })
  ctx.tools.register({
    name: 'novelbuilder_guide',
    description: 'Read writing-platform API examples and workflow rules before creating or editing work. The authenticated OpenAPI document is a route index, not a complete request-body schema.',
    parameters: { type: 'object', properties: {} },
    output: { schema: {}, render: (_args, value) => [{ type: 'text', text: JSON.stringify(value) }] },
    isConcurrencySafe: () => true,
    execute: () => ({
      model: 'The sidebar opens the complete platform. When its local-model bridge is enabled, platform generation uses the selected local DSH model. Chat tools are optional; they are not required for the platform workflow.',
      examples: [
        { method: 'GET', path: '/projects' },
        { method: 'POST', path: '/projects', body: { title: 'A new story', genre: '科幻', language: 'zh', target_words: 10000, chapter_words: 2000, creation_mode: 'prompt_only' } },
        { method: 'GET', path: '/projects/{projectId}/chapters?metadata_only=true' },
        { method: 'GET', path: '/chapters/{chapterId}' },
        { method: 'POST', path: '/projects/{projectId}/chapters/import', body: { version: 1, chapters: [{ chapter_num: 1, title: 'Chapter one', content: 'Write actual manuscript here', status: 'draft' }] } },
        { method: 'PUT', path: '/chapters/{chapterId}', body: { title: 'Revised title', content: 'Revised manuscript', version: 1 } },
        { method: 'GET', path: '/chapters/{chapterId}/snapshots' },
        { method: 'POST', path: '/chapters/{chapterId}/restore', body: { snapshot_id: '{snapshotId}', version: 2 } },
        { method: 'GET', path: '/projects/{projectId}/blueprint' },
        { method: 'GET', path: '/projects/{projectId}/world-bible' },
        { method: 'GET', path: '/projects/{projectId}/characters' },
        { method: 'GET', path: '/projects/{projectId}/generation-settings' },
        { method: 'GET', path: '/projects/{projectId}/tasks' },
        { method: 'POST', path: '/tasks/{taskId}/cancel' },
      ],
      rules: ['Replace placeholders with IDs read from the API.', 'Import only into a new empty project; existing chapter numbers may be rejected. It is not an overwrite API.', 'Editing an approved chapter may reset derived review/context state; use the returned version and reread state.', 'A 409 is a conflict: preserve the human draft and compare, never retry with a guessed version.', 'Use chapter metadata for lists; fetch manuscript content only when needed.', 'Never put login credentials in a tool call. Sign in from the sidebar panel.', 'No automatic retries for mutations. Check task and chapter state after cancellation or network failure.'],
    }),
  })
}

function validRequest(args) {
  return args !== null && typeof args === 'object' && !Array.isArray(args) && typeof args.path === 'string' && (args.method === undefined || typeof args.method === 'string')
}
