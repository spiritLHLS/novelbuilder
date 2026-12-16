const state = {
  serverUrl: '',
  token: '',
  projects: [],
  profiles: [],
  messages: [],
  controller: null,
}

const $ = (id) => document.getElementById(id)
const serverInput = $('serverUrl')
const normalizeUrl = (value) => String(value || '').trim().replace(/\/+$/, '')

function setError(id, message) {
  const element = $(id)
  element.textContent = message || ''
  element.hidden = !message
}

async function storageGet() {
  return chrome.storage.local.get(['serverUrl', 'token'])
}

async function storageSet(values) {
  await chrome.storage.local.set(values)
}

async function api(path, options = {}) {
  const url = `${normalizeUrl(state.serverUrl)}${path}`
  const headers = { ...(options.body ? { 'Content-Type': 'application/json' } : {}), ...(options.headers || {}) }
  if (state.token) headers.Authorization = `Bearer ${state.token}`
  const response = await fetch(url, { ...options, headers })
  const text = await response.text()
  let payload = {}
  try { payload = text ? JSON.parse(text) : {} } catch { payload = { error: text } }
  if (!response.ok) {
    if (response.status === 401) await logout()
    throw new Error(payload.error || payload.message || `工作区请求失败（HTTP ${response.status}）`)
  }
  return payload
}

function selectedProject() { return state.projects.find((project) => project.id === $('project').value) }

function renderMessages() {
  const container = $('messages')
  container.replaceChildren()
  $('empty').hidden = state.messages.length > 0
  for (const message of state.messages) {
    const wrapper = document.createElement('div')
    wrapper.className = `message message-${message.role}`
    const role = document.createElement('div')
    role.className = 'role'
    role.textContent = message.role === 'user' ? '你' : 'DeepSeek'
    const content = document.createElement('div')
    content.textContent = message.content
    wrapper.append(role, content)
    container.append(wrapper)
  }
  container.scrollTop = container.scrollHeight
}

function renderProjects() {
  const select = $('project')
  select.replaceChildren()
  for (const project of state.projects) {
    const option = document.createElement('option')
    option.value = project.id
    option.textContent = project.title || project.id
    select.append(option)
  }
}

function renderProfiles() {
  const select = $('profile')
  select.replaceChildren(new Option('默认路由', ''))
  for (const profile of state.profiles) {
    select.append(new Option(`${profile.name} · ${profile.model_name}`, profile.id))
  }
}

async function loadWorkspace() {
  const [projects, profiles] = await Promise.all([api('/api/projects'), api('/api/llm-profiles')])
  state.projects = projects.data || []
  state.profiles = profiles.data || []
  renderProjects()
  renderProfiles()
  const defaultProfile = state.profiles.find((profile) => profile.is_default)
  if (defaultProfile) $('profile').value = defaultProfile.id
  $('loginPanel').hidden = true
  $('workspace').hidden = false
  $('connectionLabel').textContent = `已连接 · ${new URL(state.serverUrl).host}`
}

async function login() {
  setError('loginError', '')
  const serverUrl = normalizeUrl(serverInput.value)
  if (!/^https?:\/\//i.test(serverUrl)) return setError('loginError', '工作区地址必须以 http:// 或 https:// 开头')
  const username = $('username').value.trim()
  const password = $('password').value
  if (!username || !password) return setError('loginError', '请输入用户名和密码')
  try {
    state.serverUrl = serverUrl
    const result = await api('/api/auth/login', { method: 'POST', body: JSON.stringify({ username, password }) })
    state.token = result.token || ''
    if (!state.token) throw new Error('工作区未返回会话令牌')
    await storageSet({ serverUrl: state.serverUrl, token: state.token })
    $('password').value = ''
    await loadWorkspace()
  } catch (error) {
    state.token = ''
    setError('loginError', error.message || '连接失败')
  }
}

async function logout() {
  state.token = ''
  state.projects = []
  state.profiles = []
  state.messages = []
  await chrome.storage.local.remove('token')
  $('workspace').hidden = true
  $('loginPanel').hidden = false
  renderMessages()
}

async function send() {
  const draft = $('draft').value.trim()
  const project = selectedProject()
  if (!draft || !project || state.controller) return
  setError('chatError', '')
  state.messages.push({ role: 'user', content: draft })
  $('draft').value = ''
  renderMessages()
  state.controller = new AbortController()
  $('send').disabled = true
  $('cancel').hidden = false
  try {
    const payload = {
      llm_profile_id: $('profile').value || undefined,
      messages: state.messages.slice(-8),
      max_tokens: 2048,
    }
    const result = await api(`/api/projects/${encodeURIComponent(project.id)}/evaluation/stateless-chat`, { method: 'POST', body: JSON.stringify(payload), signal: state.controller.signal })
    state.messages.push({ role: 'assistant', content: result.data?.content || '工作区返回了空内容。' })
  } catch (error) {
    if (error.name !== 'AbortError') setError('chatError', error.message || 'Harness 请求失败')
    else state.messages.pop()
  } finally {
    state.controller = null
    $('send').disabled = false
    $('cancel').hidden = true
    renderMessages()
  }
}

function cancel() { state.controller?.abort() }

function openPlatform(path = '') {
  const project = selectedProject()
  const suffix = path && project ? `/projects/${encodeURIComponent(project.id)}/${path}` : ''
  chrome.tabs.create({ url: `${normalizeUrl(state.serverUrl)}${suffix}` })
}

async function init() {
  const stored = await storageGet()
  state.serverUrl = normalizeUrl(stored.serverUrl || '')
  state.token = stored.token || ''
  serverInput.value = state.serverUrl
  $('login').addEventListener('click', () => void login())
  $('logout').addEventListener('click', () => void logout())
  $('send').addEventListener('click', () => void send())
  $('cancel').addEventListener('click', cancel)
  $('openPlatform').addEventListener('click', () => openPlatform())
  $('draft').addEventListener('keydown', (event) => { if (event.ctrlKey && event.key === 'Enter') void send() })
  document.querySelectorAll('[data-route]').forEach((button) => button.addEventListener('click', () => openPlatform(button.dataset.route)))
  if (state.token && state.serverUrl) {
    try { await loadWorkspace() } catch { await logout() }
  }
}

void init()
