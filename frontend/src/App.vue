<template>
  <el-config-provider :locale="localeStore.elementLocale">
    <!-- Public bootstrap pages get a clean fullscreen layout (no sidebar) -->
    <router-view v-if="isFullscreenRoute" :key="routedViewKey" />

    <div
      v-else-if="canRenderWorkspace"
      class="app-wrapper"
      :class="{ dark: isDark, 'sidebar-collapsed': sidebarCollapsed, 'mobile-nav-open': mobileNavOpen }"
    >
      <button
        v-if="mobileNavOpen"
        class="sidebar-backdrop"
        type="button"
        aria-label="关闭导航"
        @click="mobileNavOpen = false"
      />
      <aside class="app-sidebar" aria-label="主导航">
        <div class="sidebar-logo">
		  <span class="logo-mark"><el-icon class="logo-icon"><Reading /></el-icon></span>
          <div class="logo-text">
            <h2>NovelBuilder</h2>
            <p>{{ localeStore.t('appSubtitle') }}</p>
          </div>
        </div>
        <nav class="sidebar-nav">
          <a v-if="showWritingNav" class="nav-item" :class="{ active: route.path === '/projects' }"
            :title="localeStore.t('projects')" @click.prevent="navigate('/projects')" href="#">
            <el-icon><Folder /></el-icon><span>{{ localeStore.t('projects') }}</span>
          </a>
          <template v-if="showWritingNav && currentProjectId">
            <div class="nav-group-title">{{ localeStore.t('writingFlow') }}</div>
            <a v-for="item in workshopItems" :key="item.path" class="nav-item"
              :class="{ active: isNavActive(item.path) }" :title="item.label"
              @click.prevent="navigate(item.path)" href="#">
              <el-icon><component :is="item.icon" /></el-icon><span>{{ item.label }}</span>
            </a>
            <div class="nav-group-title">{{ localeStore.t('assetsKnowledge') }}</div>
            <a v-for="item in pipelineItems" :key="item.path" class="nav-item"
              :class="{ active: isNavActive(item.path) }" :title="item.label"
              @click.prevent="navigate(item.path)" href="#">
              <el-icon><component :is="item.icon" /></el-icon><span>{{ item.label }}</span>
            </a>
            <div class="nav-group-title">{{ localeStore.t('qualityPublish') }}</div>
            <a v-for="item in toolItems" :key="item.path" class="nav-item"
              :class="{ active: isNavActive(item.path) }" :title="item.label"
              @click.prevent="navigate(item.path)" href="#">
              <el-icon><component :is="item.icon" /></el-icon><span>{{ item.label }}</span>
            </a>
          </template>
          <div v-if="systemItems.length" class="nav-group-title">{{ localeStore.t('system') }}</div>
          <a v-for="item in systemItems" :key="item.path" class="nav-item"
            :class="{ active: isNavActive(item.path) }" :title="item.label"
            @click.prevent="navigate(item.path)" href="#">
            <el-icon><component :is="item.icon" /></el-icon><span>{{ item.label }}</span>
          </a>
        </nav>
      </aside>
      <main class="app-main">
        <div class="app-topbar">
          <div class="topbar-context">
            <el-tooltip :content="sidebarCollapsed ? '展开导航' : '收起导航'" placement="bottom">
              <button
                class="toolbar-icon-btn desktop-sidebar-toggle"
                type="button"
                :aria-label="sidebarCollapsed ? '展开导航' : '收起导航'"
                @click="toggleSidebar"
              >
                <el-icon><Expand v-if="sidebarCollapsed" /><Fold v-else /></el-icon>
              </button>
            </el-tooltip>
            <button
              class="toolbar-icon-btn mobile-menu-btn"
              type="button"
              aria-label="打开导航"
              @click="mobileNavOpen = true"
            >
              <el-icon><Menu /></el-icon>
            </button>
            <span class="toolbar-divider" />
            <div class="context-title">
              <span v-if="currentProjectTitle !== currentViewTitle">{{ currentProjectTitle }}</span>
              <strong>{{ currentViewTitle }}</strong>
            </div>
          </div>
          <div class="topbar-actions">
            <DSHModelStatus />
            <el-segmented
              v-if="isAdminUser"
              v-model="adminViewMode"
              :options="adminViewOptions"
              class="view-switch"
              @change="handleAdminViewChange"
            />
            <div class="user-info" v-if="auth.username">
              <el-icon><UserFilled /></el-icon>
              <span class="username">{{ auth.username }}</span>
            </div>
            <el-tooltip :content="isDark ? localeStore.t('lightMode') : localeStore.t('darkMode')" placement="bottom">
              <button class="toolbar-icon-btn" type="button" :aria-label="isDark ? localeStore.t('lightMode') : localeStore.t('darkMode')" @click="themeStore.toggleTheme()">
                <el-icon><Sunny v-if="isDark" /><Moon v-else /></el-icon>
              </button>
            </el-tooltip>
            <el-tooltip :content="localeStore.t('languageToggle')" placement="bottom">
              <button class="toolbar-icon-btn" type="button" :aria-label="localeStore.t('languageToggle')" @click="localeStore.toggleLocale()">
                <el-icon><Switch /></el-icon>
              </button>
            </el-tooltip>
            <el-tooltip :content="localeStore.t('guide')" placement="bottom">
              <button class="toolbar-icon-btn" type="button" :aria-label="localeStore.t('guide')" @click="openGuide">
                <el-icon><QuestionFilled /></el-icon>
              </button>
            </el-tooltip>
            <el-tooltip :content="localeStore.t('logout')" placement="bottom">
              <button class="toolbar-icon-btn logout" type="button" :aria-label="localeStore.t('logout')" @click="handleLogout">
                <el-icon><SwitchButton /></el-icon>
              </button>
            </el-tooltip>
          </div>
        </div>
        <div class="app-view">
          <router-view :key="routedViewKey" />
        </div>
        <footer class="app-statusbar" role="status">
          <span class="status-project"><el-icon><Folder /></el-icon>{{ currentProjectTitle }}</span>
          <span v-if="currentProjectTitle !== currentViewTitle" class="status-view">{{ currentViewTitle }}</span>
          <span class="status-spacer" />
          <span v-if="isAdminUser">{{ adminViewMode === 'admin' ? localeStore.t('adminView') : localeStore.t('writingView') }}</span>
        </footer>
      </main>
      <DownloadWidget />
      <FirstRunGuide
        v-if="showGuideHost"
        v-model="guideVisible"
        :user-key="auth.userId || auth.username"
        :is-admin="auth.role === 'admin'"
      />
    </div>
    <div v-else class="access-pending" role="status">正在验证访问权限…</div>
  </el-config-provider>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { ElMessage } from 'element-plus'
import { useProjectStore } from '@/stores/project'
import { useThemeStore } from '@/stores/theme'
import { useLocaleStore } from '@/stores/locale'
import { useDownloadStore } from '@/stores/download'
import { useAuthStore } from '@/stores/auth'
import DownloadWidget from '@/components/DownloadWidget.vue'
import FirstRunGuide from '@/components/FirstRunGuide.vue'
import DSHModelStatus from '@/components/DSHModelStatus.vue'
import { publishDSHLocation, publishDSHSession, workspaceURL } from '@/utils/dshEmbed'
import { shouldOpenGuideAutomatically } from '@/components/firstRunGuideState'

const route = useRoute()
const router = useRouter()
const projectStore = useProjectStore()
const themeStore = useThemeStore()
const localeStore = useLocaleStore()
const downloadStore = useDownloadStore()
const auth = useAuthStore()
watch(() => [auth.token, auth.checked] as const, ([token, checked]) => {
  if (!token || checked) {
    publishDSHSession(checked ? token : '')
    if (token && checked && !route.meta.public) publishDSHLocation(route.fullPath)
  }
}, { immediate: true })
const routedViewKey = computed(() => [
  String(route.name || route.path),
  String(route.params.projectId || ''),
  String(route.params.chapterId || ''),
].join(':'))
const ADMIN_VIEW_KEY = 'nb_admin_view_mode'
const SIDEBAR_KEY = 'nb_sidebar_collapsed'
const guideVisible = ref(false)
const sidebarCollapsed = ref(localStorage.getItem(SIDEBAR_KEY) === 'true')
const mobileNavOpen = ref(false)
type AdminViewMode = 'admin' | 'write'
const storedAdminView = localStorage.getItem(ADMIN_VIEW_KEY)
const adminViewMode = ref<AdminViewMode>(storedAdminView === 'write' ? 'write' : 'admin')
const adminViewOptions = computed(() => [
  { label: localeStore.t('admin'), value: 'admin' },
  { label: localeStore.t('writing'), value: 'write' },
])

const isDark = computed(() => themeStore.theme === 'dark')
const currentProjectId = computed(() => projectStore.currentProjectId)
const isFullscreenRoute = computed(() => route.meta.public === true)
// Fail closed during router startup, re-verification and logout. A default
// `v-else` here previously mounted branded navigation before the first guard.
const canRenderWorkspace = computed(() => auth.isAuthenticated && route.matched.length > 0 && !isFullscreenRoute.value)
const showGuideHost = computed(() => canRenderWorkspace.value)
const isAdminUser = computed(() => auth.role === 'admin')
const showWritingNav = computed(() => auth.role !== 'admin' || adminViewMode.value === 'write')
const showSystemNav = computed(() => auth.role === 'admin' ? adminViewMode.value === 'admin' : true)

let workspaceUserId = ''
watch(() => [canRenderWorkspace.value, auth.userId] as const, ([allowed]) => {
  if (!allowed) {
    guideVisible.value = false
    mobileNavOpen.value = false
    if (!auth.token) {
      projectStore.clearSession()
      downloadStore.clearSession()
      workspaceUserId = ''
    }
    return
  }
  if (workspaceUserId && workspaceUserId !== auth.userId) projectStore.clearSession()
  workspaceUserId = auth.userId
  downloadStore.bindSession(auth.userId)
  downloadStore.restoreAndPoll()
  ensureProjectsLoaded()
  if (shouldOpenGuideAutomatically(auth.token, auth.userId || auth.username)) {
    guideVisible.value = true
  }
  syncAdminViewFromRoute()
}, { immediate: true })

function invalidateSession() {
  auth.setToken('')
  auth.setSession({})
}
function handleSessionStorage(event: StorageEvent) {
  if (event.storageArea !== localStorage || (event.key !== 'nb_token' && event.key !== null)) return
  // Storage events can queue behind a newer login. Read the current value so
  // an older event cannot overwrite that session; clear() also invalidates it.
  const latestToken = localStorage.getItem('nb_token') || ''
  if (latestToken === auth.token) return
  auth.setToken(latestToken)
  auth.setSession({})
  // A fresh navigation discards all view-local state from the previous user.
  window.location.replace(workspaceURL(latestToken ? '/projects' : '/login'))
}
onMounted(() => {
  window.addEventListener('session-invalidated', invalidateSession)
  window.addEventListener('storage', handleSessionStorage)
})
onBeforeUnmount(() => {
  window.removeEventListener('session-invalidated', invalidateSession)
  window.removeEventListener('storage', handleSessionStorage)
})

watch(() => auth.role, () => {
  syncAdminViewFromRoute()
})

watch(() => route.path, () => {
  mobileNavOpen.value = false
  syncAdminViewFromRoute()
})

async function handleLogout() {
  await auth.logout()
  ElMessage.info(localeStore.t('logoutSuccess'))
  router.push('/login')
}

function openGuide() {
  guideVisible.value = true
}

function ensureProjectsLoaded() {
  if (!canRenderWorkspace.value || projectStore.projects.length || projectStore.loading) return
  void projectStore.fetchProjects().catch(() => undefined)
}

function navigate(path: string) {
  mobileNavOpen.value = false
  router.push(path)
}

function toggleSidebar() {
  sidebarCollapsed.value = !sidebarCollapsed.value
  localStorage.setItem(SIDEBAR_KEY, String(sidebarCollapsed.value))
}

function isNavActive(path: string) {
  return route.path === path || route.path.startsWith(`${path}/`)
}

function isSystemRoute(path: string) {
  return path === '/tasks' || path.startsWith('/settings')
}

function handleAdminViewChange(value: string | number | boolean) {
  adminViewMode.value = value === 'write' ? 'write' : 'admin'
  localStorage.setItem(ADMIN_VIEW_KEY, adminViewMode.value)
  if (adminViewMode.value === 'admin' && !isSystemRoute(route.path)) {
    void router.replace('/settings/users')
  } else if (adminViewMode.value === 'write' && isSystemRoute(route.path)) {
    void router.replace('/projects')
  }
}

function syncAdminViewFromRoute() {
  if (!isAdminUser.value || isFullscreenRoute.value) return
  const routeMode: AdminViewMode = isSystemRoute(route.path) ? 'admin' : 'write'
  if (adminViewMode.value === routeMode) return
  adminViewMode.value = routeMode
  localStorage.setItem(ADMIN_VIEW_KEY, routeMode)
}

const workshopItems = computed(() => {
  const pid = currentProjectId.value
  return [
    { path: `/projects/${pid}/studio`, icon: 'Edit', label: localeStore.t('studio') },
    { path: `/projects/${pid}/creative-brief`, icon: 'MagicStick', label: localeStore.t('creativeBrief') },
    { path: `/projects/${pid}/advanced-settings`, icon: 'Operation', label: localeStore.t('advancedSettings') },
    { path: `/projects/${pid}/workshop`, icon: 'ChatLineRound', label: localeStore.t('workshop') },
    { path: `/projects/${pid}/blueprint`, icon: 'Document', label: localeStore.t('blueprint') },
    { path: `/projects/${pid}/chapters`, icon: 'Notebook', label: localeStore.t('chapters') },
    { path: `/projects/${pid}/import-chapters`, icon: 'Upload', label: localeStore.t('importChapters') },
    { path: `/projects/${pid}/workflow`, icon: 'SetUp', label: localeStore.t('workflow') },
    { path: `/projects/${pid}/tasks`, icon: 'Timer', label: localeStore.t('projectTasks') },
  ]
})

const pipelineItems = computed(() => {
  const pid = currentProjectId.value
  return [
    { path: `/projects/${pid}/references`, icon: 'Reading', label: localeStore.t('references') },
    { path: `/projects/${pid}/rag`, icon: 'Management', label: localeStore.t('rag') },
    { path: `/projects/${pid}/world`, icon: 'Place', label: localeStore.t('world') },
    { path: `/projects/${pid}/characters`, icon: 'Avatar', label: localeStore.t('characters') },
    { path: `/projects/${pid}/outline`, icon: 'List', label: localeStore.t('outline') },
    { path: `/projects/${pid}/foreshadowing`, icon: 'Bell', label: localeStore.t('foreshadowing') },
    { path: `/projects/${pid}/subplots`, icon: 'Tickets', label: localeStore.t('subplots') },
    { path: `/projects/${pid}/emotional-arcs`, icon: 'TrendCharts', label: localeStore.t('emotionalArcs') },
    { path: `/projects/${pid}/character-matrix`, icon: 'Connection', label: localeStore.t('characterMatrix') },
    { path: `/projects/${pid}/resources`, icon: 'Box', label: localeStore.t('resources') },
    { path: `/projects/${pid}/glossary`, icon: 'Collection', label: localeStore.t('glossary') },
    { path: `/projects/${pid}/prompt-presets`, icon: 'DocumentCopy', label: localeStore.t('promptPresets') },
  ]
})

const toolItems = computed(() => {
  const pid = currentProjectId.value
  return [
    { path: `/projects/${pid}/quality`, icon: 'DataAnalysis', label: localeStore.t('quality') },
    { path: `/projects/${pid}/agent-review`, icon: 'ChatDotRound', label: localeStore.t('agentReview') },
    { path: `/projects/${pid}/harness/deepseek`, icon: 'ChatLineRound', label: localeStore.t('deepseekHarness') },
    { path: `/projects/${pid}/analytics`, icon: 'TrendCharts', label: localeStore.t('analytics') },
    { path: `/projects/${pid}/radar`, icon: 'Aim', label: localeStore.t('radar') },
    { path: `/projects/${pid}/propagation`, icon: 'Refresh', label: localeStore.t('propagation') },
    { path: `/projects/${pid}/fanqie`, icon: 'Promotion', label: localeStore.t('fanqie') },
  ]
})

const systemItems = computed(() => {
  if (!showSystemNav.value) {
    return []
  }
  if (auth.role !== 'admin') {
    return [
      { path: '/settings/prompt-presets', icon: 'DocumentCopy', label: localeStore.t('promptPresets') },
    ]
  }
  return [
    { path: '/tasks', icon: 'Timer', label: localeStore.t('globalTasks') },
    { path: '/settings/users', icon: 'User', label: localeStore.t('users') },
    { path: '/settings/llm', icon: 'Setting', label: localeStore.t('llmSettings') },
    { path: '/settings/harness/deepseek', icon: 'ChatLineRound', label: localeStore.t('deepseekHarness') },
    { path: '/settings/agent-routing', icon: 'Share', label: localeStore.t('agentRouting') },
    { path: '/settings/prompt-presets', icon: 'DocumentCopy', label: localeStore.t('promptPresets') },
    { path: '/settings/system', icon: 'Tools', label: localeStore.t('systemSettings') },
    { path: '/settings/genre-templates', icon: 'Files', label: localeStore.t('genreTemplates') },
    { path: '/settings/logs', icon: 'Monitor', label: localeStore.t('systemLogs') },
  ]
})

const currentProjectTitle = computed(() => {
  const routeProjectId = String(route.params.projectId || '')
  if (!routeProjectId) return localeStore.t('projects')
  return projectStore.projects.find((project) => project.id === routeProjectId)?.title || localeStore.t('projects')
})

const currentViewTitle = computed(() => {
  if (route.path === '/projects') return localeStore.t('projects')
  const items = [
    ...workshopItems.value,
    ...pipelineItems.value,
    ...toolItems.value,
    ...systemItems.value,
  ]
  const active = items.find((item) => isNavActive(item.path))
  if (active) return active.label
  return String(route.meta.title || route.name || 'NovelBuilder')
})
</script>

<style>
*, *::before, *::after { box-sizing: border-box; }
.access-pending { min-height: 100vh; display: grid; place-items: center; color: var(--nb-text-muted); background: var(--nb-workspace-bg); font-size: 14px; }
.app-wrapper { display: flex; height: 100vh; height: 100dvh; overflow: hidden; background: var(--nb-workspace-bg); }
.app-sidebar {
  position: relative;
  z-index: 40;
  width: var(--nb-sidebar-width);
  min-width: var(--nb-sidebar-width);
  background: var(--nb-pane-bg);
  border-right: 1px solid var(--nb-border-strong);
  display: flex; flex-direction: column; overflow: hidden;
  transition: width 0.16s ease, min-width 0.16s ease, transform 0.16s ease;
}
.sidebar-logo {
  height: 48px; display: flex; align-items: center; gap: 9px; padding: 0 14px;
  border-bottom: 1px solid var(--nb-border-strong); flex-shrink: 0;
}
.logo-mark {
  width: 26px; height: 26px; display: inline-flex; align-items: center; justify-content: center;
  flex: 0 0 26px; background: var(--nb-accent); color: #fff; border-radius: 7px;
}
.logo-icon { font-size: 16px; }
.logo-text { min-width: 0; }
.logo-text h2 { font-size: 13px; font-weight: 650; color: var(--nb-text-primary); line-height: 1.2; }
.logo-text p { overflow: hidden; margin-top: 1px; color: var(--nb-text-muted); font-size: 9px; text-overflow: ellipsis; white-space: nowrap; }
.sidebar-nav { flex: 1; overflow-y: auto; padding: 6px 0 12px; }
.nav-group-title {
  margin-top: 5px; padding: 9px 14px 4px;
  color: var(--nb-text-muted); font-size: 11px; font-weight: 650; text-transform: uppercase;
}
.nav-item {
  position: relative; display: flex; align-items: center; gap: 8px; min-height: 33px; padding: 5px 9px; margin: 2px 6px; border-radius: 7px;
  color: var(--nb-text-secondary); font-size: 13px; text-decoration: none; cursor: pointer;
  transition: background-color 0.1s, color 0.1s;
}
.nav-item:hover { background: var(--nb-hover-bg); color: var(--nb-text-primary); }
.nav-item.active { background: var(--nb-selected-bg); color: var(--nb-accent-strong); font-weight: 600; }
.nav-item.active::before { position: absolute; inset: 8px auto 8px 0; width: 3px; border-radius: 4px; background: var(--nb-accent); content: ''; }
.nav-item .el-icon { flex-shrink: 0; font-size: 14px; }
.sidebar-collapsed .app-sidebar { width: 48px; min-width: 48px; }
.sidebar-collapsed .sidebar-logo { justify-content: center; padding: 0; }
.sidebar-collapsed .logo-text,
.sidebar-collapsed .nav-group-title,
.sidebar-collapsed .nav-item span { display: none; }
.sidebar-collapsed .nav-item { justify-content: center; padding: 6px 0; }
.app-main {
  min-width: 0; flex: 1; display: flex; flex-direction: column; overflow: hidden;
  background: var(--nb-canvas-bg);
}
.app-topbar {
  min-height: 48px; padding: 6px 12px;
  border-bottom: 1px solid var(--nb-border-strong);
  display: flex; align-items: center; justify-content: space-between; gap: 10px;
  background: var(--nb-toolbar-bg); z-index: 20;
}
.topbar-context { min-width: 0; display: flex; align-items: center; gap: 8px; }
.context-title { min-width: 0; display: flex; align-items: baseline; gap: 7px; }
.context-title span { overflow: hidden; max-width: 220px; color: var(--nb-text-muted); font-size: 11px; text-overflow: ellipsis; white-space: nowrap; }
.context-title strong { overflow: hidden; color: var(--nb-text-primary); font-size: 13px; font-weight: 650; text-overflow: ellipsis; white-space: nowrap; }
.toolbar-divider { width: 1px; height: 22px; background: var(--nb-border); }
.topbar-actions {
  min-width: 0; display: flex; align-items: center; justify-content: flex-end; gap: 3px;
}
.view-switch { margin-right: 4px; flex-shrink: 0; }
.user-info {
  display: flex; align-items: center; gap: 5px; max-width: 160px; padding: 4px 8px;
  border-left: 1px solid var(--nb-border); color: var(--nb-text-secondary); font-size: 11px;
  white-space: nowrap; overflow: hidden;
}
.user-info .username { overflow: hidden; text-overflow: ellipsis; }
.toolbar-icon-btn {
  width: 30px; height: 30px; display: inline-flex; align-items: center; justify-content: center;
  border: 1px solid transparent; border-radius: 2px; background: transparent;
  color: var(--nb-text-secondary); cursor: pointer;
}
.toolbar-icon-btn:hover { border-color: var(--nb-border-strong); background: var(--nb-hover-bg); color: var(--nb-accent-strong); }
.toolbar-icon-btn.logout:hover { color: var(--nb-danger); }
.mobile-menu-btn { display: none; }
.app-view { min-height: 0; flex: 1; overflow: auto; padding: var(--nb-page-padding); }
.app-statusbar {
  height: 25px; display: flex; align-items: center; gap: 10px; padding: 0 10px;
  border-top: 1px solid var(--nb-border-strong); background: var(--nb-pane-bg);
  color: var(--nb-text-muted); font-size: 10px;
}
.status-project { display: inline-flex; align-items: center; gap: 4px; max-width: 260px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.status-view { border-left: 1px solid var(--nb-border); padding-left: 10px; color: var(--nb-text-secondary); }
.status-spacer { flex: 1; }
.sidebar-backdrop { display: none; }

@media (max-width: 760px) {
  .app-sidebar {
    position: fixed; inset: 0 auto 0 0; width: min(82vw, 270px); min-width: min(82vw, 270px);
    transform: translateX(-100%); box-shadow: 5px 0 18px rgba(0, 0, 0, 0.16);
  }
  .sidebar-collapsed .app-sidebar { width: min(82vw, 270px); min-width: min(82vw, 270px); }
  .sidebar-collapsed .sidebar-logo { justify-content: flex-start; padding: 0 10px; }
  .sidebar-collapsed .logo-text,
  .sidebar-collapsed .nav-group-title,
  .sidebar-collapsed .nav-item span { display: initial; }
  .sidebar-collapsed .nav-item { justify-content: flex-start; padding: 4px 10px; }
  .mobile-nav-open .app-sidebar { transform: translateX(0); }
  .sidebar-backdrop { position: fixed; inset: 0; z-index: 35; border: 0; background: rgba(0, 0, 0, 0.32); }
  .mobile-nav-open .sidebar-backdrop { display: block; }
  .desktop-sidebar-toggle { display: none; }
  .mobile-menu-btn { display: inline-flex; }
  .app-topbar { min-height: 42px; padding: 4px 6px; }
  .toolbar-divider, .context-title span, .user-info, .app-statusbar { display: none; }
  .context-title strong { max-width: 120px; }
  .view-switch { margin-right: 1px; }
  .topbar-actions { gap: 1px; }
  .toolbar-icon-btn { width: 28px; height: 28px; }
  .app-view { padding: var(--nb-page-padding-mobile); }
}
</style>
