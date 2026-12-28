window.__ModuleLoader__.load({
  id: 'dsh-plugin-novelbuilder',
  factory(require) {
    const React = require('react'), h = React.createElement
    const pluginVersion = /* PLUGIN_VERSION */ '2.1.6'
    const compareVersions = (left, right) => {
      const parse = value => {
        const match = /^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-([0-9A-Za-z.-]+))?$/.exec(value)
        return match && { core: match.slice(1, 4).map(Number), pre: match[4]?.split('.') }
      }
      const a = parse(left), b = parse(right)
      if (!a || !b) return null
      for (let index = 0; index < 3; index++) if (a.core[index] !== b.core[index]) return a.core[index] > b.core[index] ? 1 : -1
      if (!a.pre && !b.pre) return 0
      if (!a.pre) return 1
      if (!b.pre) return -1
      for (let index = 0; index < Math.max(a.pre.length, b.pre.length); index++) {
        if (a.pre[index] === undefined) return -1
        if (b.pre[index] === undefined) return 1
        if (a.pre[index] === b.pre[index]) continue
        const an = /^(0|[1-9]\d*)$/.test(a.pre[index]), bn = /^(0|[1-9]\d*)$/.test(b.pre[index])
        if (an && bn) return Number(a.pre[index]) > Number(b.pre[index]) ? 1 : -1
        if (an !== bn) return an ? -1 : 1
        return a.pre[index] > b.pre[index] ? 1 : -1
      }
      return 0
    }
    const dictionaries = /* LOCALES */ {"en":{"meta":{"title":"Writing workspace","description":"Use the full platform inside Harness and serve remote model calls with your local models."},"panel":"Writing workspace","address":"Platform","load":"Open","localModel":"Local model","noModels":"No available models","reasoning":"Reasoning","default":"Default","connect":"Enable local model","disconnect":"Disconnect local model","serverModel":"Use server models","busy":"Working…","loginHint":"Sign in to the platform below","connected":"Local model connected","generating":"Generating","offline":"Local model disconnected","fullPlatform":"Complete writing platform","invalidAddress":"Enter an HTTPS origin without paths or credentials","reloadWarning":"Reopening the platform will discard unsaved page changes. Continue?","enterAddress":"Enter your platform address and click Open","pluginUpdateAvailable":"A newer NovelBuilder DSH plugin is available","pluginUpdateVersions":"This DSH plugin is v{current}. The signed-in platform provides v{latest}.","pluginUpdateInstructions":"Open the NovelBuilder platform, choose System → DeepSeek Harness, copy the updated install command, then install the new package in DSH Plugin Manager.","pluginUpdateCheckFailed":"The NovelBuilder DSH plugin version could not be checked.","checkPluginUpdateAgain":"Check again"},"zh":{"meta":{"title":"创作工作区","description":"在 Harness 内使用完整平台，并让服务器调用本机已配置的模型。"},"panel":"创作工作区","address":"平台","load":"打开","localModel":"本机模型","noModels":"没有可用模型","reasoning":"思考强度","default":"默认","connect":"启用本机模型","disconnect":"断开本机模型","serverModel":"恢复服务器模型","busy":"处理中…","loginHint":"请在下方平台登录","connected":"本机模型已连接","generating":"正在生成","offline":"本机模型未连接","fullPlatform":"完整创作平台","invalidAddress":"请输入不含路径或凭据的 HTTPS 平台地址","reloadWarning":"重新打开平台会丢弃当前页面未保存的修改，是否继续？","enterAddress":"填写自己的平台地址，然后点击“打开”","pluginUpdateAvailable":"NovelBuilder DSH 插件有新版本","pluginUpdateVersions":"本机 DSH 插件为 v{current}，当前登录的平台提供 v{latest}。","pluginUpdateInstructions":"请打开 NovelBuilder 平台，进入“系统 → DeepSeek Harness”复制新版安装命令，再到 DSH 插件管理器安装新包。","pluginUpdateCheckFailed":"暂时无法检查 NovelBuilder DSH 插件版本。","checkPluginUpdateAgain":"重新检查"}}
    const preferenceKey = 'novelbuilder.workspace.v1'
    const saved = { baseUrl: '', provider: '', model: '', reasoningEffort: '', locations: {} }
    function normalizeOrigin(value) {
      const url = new URL(value)
      if (url.username || url.password || url.search || url.hash || !['', '/'].includes(url.pathname) || (url.protocol !== 'https:' && !(url.protocol === 'http:' && ['127.0.0.1', 'localhost', '[::1]'].includes(url.hostname)))) throw new Error('Invalid origin')
      return url.origin
    }
    function persist() { try { localStorage.setItem(preferenceKey, JSON.stringify(saved)) } catch { /* Optional UI preferences; authentication uses Host storage. */ } }
    // This store describes only our own allocated main seat. The root overlay
    // keeps the iframe mounted while DSH unmounts the selected main slot.
    let seat = null
    const observers = new Set()
    const notifySeat = value => { seat = value; for (const notify of observers) notify() }
    const subscribeSeat = notify => { observers.add(notify); return () => observers.delete(notify) }
    function Seat() {
      const node = React.useRef(null)
      React.useLayoutEffect(() => {
        const measure = () => {
          const rect = node.current?.getBoundingClientRect()
          if (rect) notifySeat({ top: rect.top, left: rect.left, width: rect.width, height: rect.height })
        }
        const resize = new ResizeObserver(measure)
        resize.observe(node.current); window.addEventListener('resize', measure); measure()
        return () => { resize.disconnect(); window.removeEventListener('resize', measure); notifySeat(null) }
      }, [])
      return h('div', { style: { display: 'flex', flexDirection: 'column', height: '100%', minHeight: 0, paddingTop: 'var(--dsh-frame-top-clearance,0px)', boxSizing: 'border-box' } },
        h('div', { ref: node, style: { flex: 1, minHeight: 0 } }))
    }
    function Keeper({ t }) {
      const rect = React.useSyncExternalStore(subscribeSeat, () => seat)
      const [started, setStarted] = React.useState(Boolean(rect))
      React.useEffect(() => { if (rect) setStarted(true) }, [Boolean(rect)])
      if (!started && !rect) return null
      return h('div', { 'data-novelbuilder-keeper': true, hidden: !rect, style: { position: 'fixed', ...(rect || {}), display: rect ? 'block' : 'none', zIndex: 0, pointerEvents: rect ? 'auto' : 'none' } }, h(Panel, { t, visible: Boolean(rect) }))
    }
    const css = `.nb-dsh{height:100%;min-height:0;display:flex;flex-direction:column;color:var(--dsw-alias-label-primary);background:var(--dsw-alias-bg-base);box-sizing:border-box}.nb-dsh *{box-sizing:border-box}.nb-dsh-bar{padding:10px 16px 10px max(16px,var(--dsh-frame-leading-clearance,16px));border-bottom:1px solid var(--dsw-alias-border-l2);display:flex;gap:8px;align-items:center;flex-wrap:wrap;font-size:12px}.nb-dsh-bar label{display:flex;gap:6px;align-items:center}.nb-dsh-bar input,.nb-dsh-bar select,.nb-dsh-bar button{font:inherit;color:inherit;background:var(--dsw-alias-bg-layer-1);border:1px solid var(--dsw-alias-border-l2);border-radius:6px;padding:6px 8px;max-width:260px}.nb-dsh-bar button{cursor:pointer}.nb-dsh-bar button:hover{background:var(--dsw-alias-interactive-bg-hover)}.nb-dsh-bar :disabled{color:var(--dsw-alias-label-tertiary);cursor:default}.nb-dsh :focus-visible{outline:2px solid var(--dsw-alias-state-business-primary);outline-offset:2px}.nb-dsh-state{color:var(--dsw-alias-label-secondary)}.nb-dsh-error{color:var(--dsw-alias-state-error-primary);padding:6px 16px;font-size:12px;margin:0}.nb-dsh-update{margin:10px 16px;padding:12px 14px;border:1px solid var(--dsw-alias-border-l2);border-radius:8px;background:var(--dsw-alias-bg-layer-1);font-size:12px}.nb-dsh-update p{margin:5px 0 0;color:var(--dsw-alias-label-secondary)}.nb-dsh-update button{margin-top:8px;font:inherit;color:inherit;background:var(--dsw-alias-bg-base);border:1px solid var(--dsw-alias-border-l2);border-radius:6px;padding:5px 8px;cursor:pointer}.nb-dsh-frame{flex:1;min-height:0;border:0;width:100%;background:var(--dsw-alias-bg-base)}`
    async function bridge(input, signal) {
      const response = await fetch('/api/novelbuilder.bridge', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(input), signal })
      const result = await response.json()
      if (!response.ok) throw new Error(result.error || 'Bridge request failed')
      return result.data
    }
    function Icon() { return h('svg', { viewBox: '0 0 24 24', width: 20, height: 20, fill: 'none', stroke: 'currentColor', strokeWidth: 1.6, 'aria-hidden': true }, h('path', { d: 'M3 4h7l3 3h8v14h-8l-3-3H3zM12 8v9' })) }
    function Panel({ t, visible }) {
      const [address, setAddress] = React.useState(saved.baseUrl)
      const [origin, setOrigin] = React.useState(saved.baseUrl)
      const [channel, setChannel] = React.useState(() => crypto.randomUUID())
      const [framePath, setFramePath] = React.useState(saved.locations[saved.baseUrl] || '/projects')
      const [catalog, setCatalog] = React.useState([])
      const [selection, setSelection] = React.useState({ provider: saved.provider, model: saved.model })
      const [info, setInfo] = React.useState(null), [effort, setEffort] = React.useState('')
      const [status, setStatus] = React.useState(null), [busy, setBusy] = React.useState(false), [error, setError] = React.useState(''), [networkError, setNetworkError] = React.useState('')
      const [pluginUpdate, setPluginUpdate] = React.useState(null), [pluginUpdateRetry, setPluginUpdateRetry] = React.useState(0)
      const frame = React.useRef(null), loadedChannel = React.useRef(null), lifetime = React.useRef(null), operation = React.useRef(false), acknowledged = React.useRef(false)
      const online = Boolean(status?.bridge?.online), signedIn = Boolean(status?.connected && status.baseUrl === origin)
      const hello = () => frame.current?.contentWindow?.postMessage({ type: 'novelbuilder.hello', channel, protocol: 2, drafts: 1 }, origin)
      React.useEffect(() => {
        const controller = new AbortController(); lifetime.current = controller
        acknowledged.current = false
        let syncing = false, adoptingToken = '', adoptionRevision = 0, adoptedToken = '', verifiedUserId = ''
        let sessionReady = Promise.resolve(), draftQueue = Promise.resolve()
        const refresh = async () => {
          // A CDN may defer module execution until after iframe load. Retry the
          // public hello until this exact document acknowledges the handshake.
          if (loadedChannel.current === channel && !acknowledged.current) hello()
          if (syncing) return
          syncing = true
          const authVersion = adoptionRevision
          try {
            const value = await bridge({ action: 'status' }, controller.signal)
            if (!controller.signal.aborted && authVersion === adoptionRevision) {
              setStatus(value); setNetworkError('')
              if (!adoptingToken) verifiedUserId = value.baseUrl === origin ? value.userId || '' : ''
              if (value.bridge?.online && value.bridge.model) {
                const active = value.bridge.model
                saved.provider = active.provider; saved.model = active.id; saved.reasoningEffort = active.reasoning_effort || ''
                setSelection(current => current.provider === active.provider && current.model === active.id ? current : { provider: active.provider, model: active.id })
                setEffort(active.reasoning_effort || ''); persist()
              }
            }
          }
          catch (err) { if (!controller.signal.aborted) setNetworkError(err.message) }
          finally { syncing = false }
        }
        const onMessage = async event => {
          if (!origin || !frame.current?.contentWindow || event.source !== frame.current.contentWindow || event.origin !== origin || event.data?.channel !== channel) return
          const { type, requestId, token } = event.data
          const reply = data => {
            if (!controller.signal.aborted) frame.current?.contentWindow?.postMessage({ ...data, channel, requestId }, origin)
          }
          if (type === 'novelbuilder.draft') {
            if (typeof requestId !== 'string' || requestId.length > 80) return
            const work = async () => {
              await sessionReady
              if (controller.signal.aborted) return
              const { userId, chapterId, op, value, expectedId } = event.data
              if (!verifiedUserId || userId !== verifiedUserId || typeof chapterId !== 'string' || !/^[a-zA-Z0-9_-]{1,128}$/.test(chapterId)) throw new Error('Sign in before accessing local drafts')
              const key = 'novelbuilder.chapter-draft.v1:' + JSON.stringify([origin, userId, chapterId])
              if (op === 'get') return { value: JSON.parse(localStorage.getItem(key) || 'null'), persistent: true }
              if (op === 'put') {
                if (!value || typeof value.id !== 'string' || !/^[a-f0-9-]{36}$/.test(value.id) || typeof value.title !== 'string' || typeof value.content !== 'string' || !Number.isInteger(value.version) || value.version < 1) throw new Error('Invalid draft')
                if (value.summaryOverride !== undefined && typeof value.summaryOverride !== 'string') throw new Error('Invalid draft summary')
                const data = JSON.stringify({ id: value.id, title: value.title, content: value.content, version: value.version, summaryOverride: value.summaryOverride })
                if (data.length > 2 * 1024 * 1024) throw new Error('Draft is too large for local recovery; save or copy it')
                localStorage.setItem(key, data)
                return { persistent: true }
              }
              if (op === 'remove' && typeof expectedId === 'string') {
                const current = JSON.parse(localStorage.getItem(key) || 'null')
                if (current?.id === expectedId) localStorage.removeItem(key)
                return { persistent: true }
              }
              throw new Error('Invalid draft operation')
            }
            // Preserve ordering across debounced writes and explicit discard.
            // A previous document's queued writes cannot outlive its channel.
            const task = draftQueue.then(work)
            draftQueue = task.catch(() => {})
            try { reply({ type: type + 'Result', ...await task }) }
            catch (err) { reply({ type: type + 'Result', error: err.message }) }
            return
          }
          if (type === 'novelbuilder.location') {
            const path = event.data.path
            if (typeof path === 'string' && path.length < 2048 && /^\/(?:projects|settings|tasks)(?:[/?]|$)/.test(path)) {
              saved.locations[origin] = path; persist()
            }
            return
          }
          if (type === 'novelbuilder.restore' || type === 'novelbuilder.forget') {
            if (typeof requestId !== 'string' || requestId.length > 80) return
            try {
              const result = await bridge({ action: type === 'novelbuilder.restore' ? 'restore' : 'forget', baseUrl: origin, ...(type === 'novelbuilder.forget' ? { token } : {}) }, controller.signal)
              if (type === 'novelbuilder.restore') verifiedUserId = result.userId || ''
              else if (token === adoptedToken) verifiedUserId = ''
              reply({ type: type + 'Result', ...result }); setError(''); await refresh()
            } catch (err) { reply({ type: type + 'Result', error: err.message }); if (!controller.signal.aborted) setError(err.message) }
            return
          }
          if (type !== 'novelbuilder.session') return
          // Empty initial snapshots never mean sign-out. Explicit forget has
          // its own acknowledged compare-and-clear operation.
          if (!token) { acknowledged.current = true; return }
          if (token === adoptingToken || (acknowledged.current && token === adoptedToken)) return
          const adoption = ++adoptionRevision
          adoptingToken = token
          try {
            verifiedUserId = ''
            sessionReady = bridge({ action: 'adopt', baseUrl: origin, token }, controller.signal)
            const result = await sessionReady
            if (!controller.signal.aborted && adoption === adoptionRevision) { verifiedUserId = result.userId || ''; acknowledged.current = true; adoptedToken = token; setError(''); await refresh() }
          } catch (err) { if (!controller.signal.aborted && adoption === adoptionRevision) { acknowledged.current = false; setError(err.message) } }
          finally { if (adoption === adoptionRevision) adoptingToken = '' }
        }
        window.addEventListener('message', onMessage)
        refresh()
        const timer = setInterval(refresh, 2000)
        return () => { controller.abort(); clearInterval(timer); window.removeEventListener('message', onMessage) }
      }, [origin, channel])
      React.useEffect(() => {
        if (!visible) return
        const controller = new AbortController()
        bridge({ action: 'models' }, controller.signal).then(models => {
          if (controller.signal.aborted) return
          setCatalog(models)
          if (!selection.model && models.length) setSelection({ provider: models[0].provider, model: models[0].id })
        }).catch(err => { if (!controller.signal.aborted) setNetworkError(err.message) })
        return () => controller.abort()
      }, [visible])
      React.useEffect(() => {
        if (!visible || !signedIn) { setPluginUpdate(null); return }
        const controller = new AbortController()
        setPluginUpdate(null)
        bridge({ action: 'pluginVersion' }, controller.signal).then(value => {
          if (controller.signal.aborted) return
          const comparison = typeof value?.version === 'string' ? compareVersions(value.version, pluginVersion) : null
          if (comparison === null) throw new Error('Invalid platform plugin version')
          setPluginUpdate(comparison > 0 ? { latest: value.version } : { latest: '' })
        }).catch(() => { if (!controller.signal.aborted) setPluginUpdate({ error: true }) })
        return () => controller.abort()
      }, [visible, signedIn, origin, pluginUpdateRetry])
      React.useEffect(() => {
        if (!selection.model) return
        const controller = new AbortController(); setInfo(null)
        bridge({ action: 'modelInfo', ...selection, reasoningEffort: saved.reasoningEffort }, controller.signal).then(value => {
          if (!controller.signal.aborted) { setInfo(value); setEffort(value.reasoning_effort || '') }
        }).catch(err => { if (!controller.signal.aborted) setError(err.message) })
        return () => controller.abort()
      }, [selection.provider, selection.model])
      async function run(input) {
        const signal = lifetime.current?.signal
        if (operation.current) return false
        operation.current = true
        setBusy(true); setError('')
        try {
          await bridge(input, signal)
          const value = await bridge({ action: 'status' }, signal)
          if (!signal?.aborted) {
            setStatus(value)
            frame.current?.contentWindow?.postMessage({ type: 'novelbuilder.modelChanged', channel }, origin)
          }
          return !signal?.aborted
        } catch (err) { if (!signal?.aborted) setError(err.message); return false }
        finally { operation.current = false; if (!signal?.aborted) setBusy(false) }
      }
      async function load() {
        if (operation.current) return
        let next
        try { next = normalizeOrigin(address) } catch { setError(t('invalidAddress')); return }
        if (origin && !window.confirm(t('reloadWarning'))) return
        if (!await run({ action: 'selectWorkspace', baseUrl: next })) return
        saved.baseUrl = next; persist(); setFramePath(saved.locations[next] || '/projects')
        setAddress(next); setOrigin(next); setChannel(crypto.randomUUID()); setStatus(null)
      }
      return h('section', { className: 'nb-dsh', 'aria-label': t('panel') }, h('style', null, css),
        h('div', { className: 'nb-dsh-bar' },
          h('label', null, t('address'), h('input', { type: 'url', value: address, placeholder: 'https://write.example.com', autoComplete: 'off', onKeyDown: event => { if (event.key === 'Enter' && !busy && !online && address.trim()) load() }, onChange: event => setAddress(event.target.value), disabled: busy || online })),
          h('button', { type: 'button', disabled: busy || online || !address.trim(), onClick: load }, t('load')),
          h('label', null, t('localModel'), h('select', { 'aria-label': t('localModel'), value: selection.provider + '\n' + selection.model, disabled: busy || online, onChange: event => {
            const [provider, model] = event.target.value.split('\n'); saved.provider = provider; saved.model = model; saved.reasoningEffort = ''; persist(); setSelection({ provider, model })
          } }, !catalog.length && h('option', { value: '' }, t('noModels')), ...catalog.map(model => h('option', { key: model.provider + '\n' + model.id, value: model.provider + '\n' + model.id }, model.name + ' · ' + model.provider)))),
          info?.efforts?.length > 0 && h('label', null, t('reasoning'), h('select', { value: effort, disabled: busy || online, onChange: event => { saved.reasoningEffort = event.target.value; persist(); setEffort(event.target.value) } }, h('option', { value: '' }, t('default')), ...info.efforts.map(item => h('option', { key: item.id, value: item.id }, item.name || item.id)))),
          h('button', { type: 'button', disabled: busy || !signedIn || !info, onClick: () => run(online ? { action: 'disconnectModel' } : { action: 'connectModel', ...selection, reasoningEffort: effort }) }, t(online ? 'disconnect' : 'connect')),
          h('button', { type: 'button', disabled: busy || !signedIn, onClick: () => run({ action: 'disconnectModel', disable: true }) }, t('serverModel')),
          h('span', { className: 'nb-dsh-state', role: 'status' }, busy ? t('busy') : !origin ? t('enterAddress') : !signedIn ? t('loginHint') : online ? t('connected') + (status.bridge.active ? ' · ' + t('generating') : '') : t('offline'))),
        (error || networkError || status?.bridge?.error) && h('p', { className: 'nb-dsh-error', role: 'alert' }, error || networkError || status.bridge.error),
        pluginUpdate?.latest && h('section', { className: 'nb-dsh-update', role: 'status', 'data-plugin-update': true }, h('strong', null, t('pluginUpdateAvailable')), h('p', null, t('pluginUpdateVersions').replace('{current}', pluginVersion).replace('{latest}', pluginUpdate.latest)), h('p', null, t('pluginUpdateInstructions'))),
        pluginUpdate?.error && h('section', { className: 'nb-dsh-update', role: 'status', 'data-plugin-update-error': true }, h('p', null, t('pluginUpdateCheckFailed')), h('button', { type: 'button', onClick: () => setPluginUpdateRetry(value => value + 1) }, t('checkPluginUpdateAgain'))),
        origin && h('iframe', { key: channel, ref: frame, className: 'nb-dsh-frame', title: t('fullPlatform'), onLoad: () => { loadedChannel.current = channel; acknowledged.current = false; hello() }, src: origin + '/dsh/?channel=' + encodeURIComponent(channel) + '#' + framePath, sandbox: 'allow-scripts allow-same-origin allow-forms allow-downloads allow-modals allow-popups', referrerPolicy: 'no-referrer' }))
    }
    return { inject: ['slots', 'locale', 'layout'], apply(ctx) {
      ctx.effect(() => {
        try {
          const value = JSON.parse(localStorage.getItem(preferenceKey) || '{}')
          if (value.baseUrl) saved.baseUrl = normalizeOrigin(value.baseUrl)
          for (const key of ['provider', 'model', 'reasoningEffort']) if (typeof value[key] === 'string' && value[key].length < 512) saved[key] = value[key]
          if (value.locations && typeof value.locations === 'object') for (const [origin, path] of Object.entries(value.locations)) {
            if (typeof path === 'string' && path.length < 2048 && /^\/(?:projects|settings|tasks)(?:[/?]|$)/.test(path)) saved.locations[normalizeOrigin(origin)] = path
          }
        } catch { /* Invalid or unavailable optional preferences use defaults. */ }
        return ctx.locale.register('novelbuilder', dictionaries)
      })
      const t = ctx.locale.bind('novelbuilder')
      ctx.slots.inject('main', () => ctx.slots.register({ name: 'main', key: 'novelbuilder', locale: 'novelbuilder' }, Seat))
      ctx.slots.inject('shell.overlay', () => ctx.slots.register({ name: 'shell.overlay', id: 'novelbuilder-keeper', locale: 'novelbuilder' }, Keeper))
      ctx.slots.inject('sidebar.panellist', () => ctx.slots.register({ name: 'sidebar.panellist', id: 'novelbuilder', order: 20, label: () => t('panel'), locale: 'novelbuilder' }, Icon))
    } }
  },
})
