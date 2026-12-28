import test from 'node:test'
import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import { createRequire } from 'node:module'
import { fileURLToPath } from 'node:url'

const require = createRequire(new URL('../../../frontend/package.json', import.meta.url))
const React = require('react')
const { act } = React
const { JSDOM } = require('jsdom')
const { createRoot } = require('react-dom/client')
const pause = ms => new Promise(resolve => setTimeout(resolve, ms))

test('signed-in workspace checks its authenticated platform plugin and guides installation', { timeout: 10000 }, async t => {
  const dom = new JSDOM('<div id="root"></div>', { url: 'http://dsh.local/', runScripts: 'outside-only', pretendToBeVisual: true })
  const { window } = dom
  const previous = { window: globalThis.window, document: globalThis.document, act: globalThis.IS_REACT_ACT_ENVIRONMENT }
  globalThis.window = window
  globalThis.document = window.document
  globalThis.IS_REACT_ACT_ENVIRONMENT = true
  window.ResizeObserver = class {
    constructor(callback) { this.callback = callback }
    observe() { this.callback() }
    disconnect() {}
  }
  window.HTMLElement.prototype.getBoundingClientRect = () => ({ top: 0, left: 0, width: 1200, height: 850 })
  window.crypto.randomUUID = () => '00000000-0000-4000-8000-000000000001'
  window.localStorage.setItem('novelbuilder.workspace.v1', JSON.stringify({ baseUrl: 'https://writer.example' }))
  const requests = []
  window.fetch = async (_url, options) => {
    const input = JSON.parse(options.body)
    requests.push(input.action)
    const data = input.action === 'status'
      ? { connected: true, baseUrl: 'https://writer.example', username: 'writer', userId: 'user-1', bridge: { online: false } }
      : input.action === 'models' ? []
        : input.action === 'pluginVersion' ? { version: '2.1.6' }
          : input.action === 'modelInfo' ? { efforts: [] }
            : (() => { throw new Error('Unexpected bridge action ' + input.action) })()
    return Response.json({ data })
  }
  let plugin, dictionary
  const slots = new Map(), cleanups = []
  window.__ModuleLoader__ = { load: module => { plugin = module.factory(() => React) } }
  const source = (await readFile(new URL('./client.js', import.meta.url), 'utf8')).replace("const pluginVersion = /* PLUGIN_VERSION */ '2.1.6'", "const pluginVersion = /* PLUGIN_VERSION */ '2.1.5'")
  window.eval(source)
  plugin.apply({
    locale: {
      register: (_name, values) => { dictionary = values.en; return () => {} },
      bind: () => key => dictionary[key] || key,
    },
    effect: callback => { const cleanup = callback(); if (typeof cleanup === 'function') cleanups.push(cleanup) },
    slots: {
      inject: (_slot, register) => register(),
      register: (config, component) => { slots.set(config.name, component); return () => {} },
    },
    layout: { selectPanel() {} },
  })
  const root = createRoot(window.document.getElementById('root'))
  const render = () => root.render(React.createElement(React.Fragment, null,
    React.createElement(slots.get('main')),
    React.createElement(slots.get('shell.overlay'), { t: key => dictionary[key] || key }),
  ))
  t.after(async () => {
    await act(() => root.unmount())
    for (const cleanup of cleanups.reverse()) await cleanup?.()
    window.close()
    Object.assign(globalThis, { window: previous.window, document: previous.document, IS_REACT_ACT_ENVIRONMENT: previous.act })
  })
  await act(async () => render())
  for (let index = 0; index < 100 && !window.document.querySelector('[data-plugin-update]'); index++) {
    await act(async () => pause(20))
  }
  const notice = window.document.querySelector('[data-plugin-update]')
  assert.ok(notice, 'newer bundled version should be presented; actions=' + JSON.stringify(requests) + '; page=' + window.document.body.textContent)
  assert.match(notice.textContent, /v2\.1\.5.*v2\.1\.6/)
  assert.match(notice.textContent, /System → DeepSeek Harness/)
  assert.equal(requests.filter(action => action === 'pluginVersion').length, 1)
  assert.equal(requests.includes('request'), false)
})
