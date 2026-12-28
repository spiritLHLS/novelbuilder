import test from 'node:test'
import assert from 'node:assert/strict'
import { PlatformError, PlatformService } from './service.js'

test('platform plugin version check stays on the verified session and does not expose its token', async () => {
  const requests = []
  const platform = new PlatformService(async (url, options) => {
    requests.push({ url, token: options.headers.Authorization })
    if (url.endsWith('/api/auth/login')) return Response.json({ token: 'session-secret', username: 'writer', user_id: 'user-1' })
    if (url.endsWith('/harness/deepseek/native.version')) return Response.json({ version: '2.1.6' })
    throw new Error('Unexpected URL ' + url)
  })
  await platform.login({ baseUrl: 'https://writer.example', username: 'writer', password: 'password' })
  assert.deepEqual(await platform.pluginVersion(), { version: '2.1.6' })
  assert.equal(requests.at(-1).url, 'https://writer.example/harness/deepseek/native.version')
  assert.equal(requests.at(-1).token, 'Bearer session-secret')
  assert.equal(JSON.stringify(await platform.pluginVersion()).includes('session-secret'), false)
  await platform.logout()
  await assert.rejects(platform.pluginVersion(), error => error instanceof PlatformError && error.status === 401)
  await platform.dispose()
})

test('an expired session is invalidated when the authenticated version check returns 401', async () => {
  let authenticated = true
  const platform = new PlatformService(async (url) => {
    if (url.endsWith('/api/auth/login')) return Response.json({ token: 'session-secret', username: 'writer', user_id: 'user-1' })
    if (url.endsWith('/harness/deepseek/native.version')) return authenticated ? Response.json({ version: '2.1.6' }) : Response.json({ error: 'unauthorized' }, { status: 401 })
    throw new Error('Unexpected URL ' + url)
  })
  await platform.login({ baseUrl: 'https://writer.example', username: 'writer', password: 'password' })
  authenticated = false
  await assert.rejects(platform.pluginVersion(), error => error instanceof PlatformError && error.status === 401)
  assert.equal(platform.status().connected, false)
  await platform.dispose()
})
