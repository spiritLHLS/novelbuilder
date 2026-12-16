<template>
  <div class="studio" :aria-busy="loading">
    <div class="page-header">
      <h1>创作工作台</h1>
      <template v-if="ready">
        <span class="book-title">{{ project?.title }}</span>
        <el-tag :type="projectStatusType(project?.status)" effect="plain">{{ projectStatusText(project?.status) }}</el-tag>
      </template>
      <div v-if="ready" class="state-actions">
        <el-button size="small" :loading="busy === 'start'" :disabled="!canChangeState('start')" @click="changeProjectState('start')">启动</el-button>
        <el-button size="small" :loading="busy === 'pause'" :disabled="!canChangeState('pause')" @click="changeProjectState('pause')">暂停</el-button>
        <el-button size="small" :loading="busy === 'resume'" :disabled="!canChangeState('resume')" @click="changeProjectState('resume')">继续</el-button>
        <el-button size="small" type="danger" plain :loading="busy === 'terminate'" :disabled="!canChangeState('terminate')" @click="changeProjectState('terminate')">终止</el-button>
        <el-button size="small" plain :loading="busy === 'reset'" :disabled="!canChangeState('reset')" @click="changeProjectState('reset')">重置状态</el-button>
      </div>
    </div>

    <div v-if="loading || (!project && !loadError)" class="studio-loading" role="status">
      正在读取项目和章节…
      <el-skeleton :rows="6" animated />
    </div>
    <div v-else-if="loadError" class="studio-error" role="alert">
      <p>{{ loadError }}</p>
      <el-button @click="loadStudio">重新加载</el-button>
    </div>
    <template v-else-if="ready">
    <section class="flow-section">
      <div v-if="latest" class="resume-line">
        <div class="latest-info">
          <span>最近章节 · {{ statusTextForRow(latest) }}</span>
          <h2>第 {{ latest.chapter_num }} 章　{{ latest.title }}</h2>
        </div>
        <el-button type="primary" @click="viewChapter(latest.id)">打开章节</el-button>
      </div>
      <div v-if="!latest || showPrompt" id="studio-prompt">
        <div class="section-header flow-header">
          <h2>从一个想法开始</h2>
          <el-tag size="small">{{ languageLabel(project?.language) }}</el-tag>
        </div>
        <el-input
          v-model="bookPrompt"
          type="textarea"
          :rows="4"
          aria-label="创作构想"
          placeholder="写下题材、主角、核心冲突和文风偏好，也可以使用已导入的参考书。"
        />
      </div>
      <div class="flow-actions">
        <el-button type="primary" plain :disabled="locked" @click="openWorkshop">
          <el-icon><ChatLineRound /></el-icon>
          {{ latest ? '互动构思 · 规划下一卷' : '互动构思 · 先写一卷' }}
        </el-button>
        <el-button v-if="!latest || showPrompt" type="primary" :loading="busy === 'blueprint'" :disabled="locked" @click="startBlueprintFromPrompt">
          <el-icon><Document /></el-icon>
          生成整书蓝图
        </el-button>
        <el-button :loading="busy === 'continue'" :disabled="!canContinue" @click="continueWrite">
          <el-icon><Edit /></el-icon>
          继续下一章
        </el-button>
        <el-button @click="goTo('tasks')">
          <el-icon><Timer /></el-icon>
          查看任务
        </el-button>
        <el-button v-if="latest" text :aria-expanded="showPrompt" aria-controls="studio-prompt" @click="showPrompt = !showPrompt">
          {{ showPrompt ? '收起构想' : '创作构想' }}
        </el-button>
      </div>
    </section>

    <el-row :gutter="16" class="stats-row">
      <!-- 概览卡片 -->
      <el-col :xs="12" :sm="12" :md="6">
        <el-card class="stat-card" shadow="hover">
          <el-statistic title="总章节数" :value="stats.chapters" />
        </el-card>
      </el-col>
      <el-col :xs="12" :sm="12" :md="6">
        <el-card class="stat-card" shadow="hover">
          <el-statistic title="已定稿章节" :value="stats.approved" />
        </el-card>
      </el-col>
      <el-col :xs="12" :sm="12" :md="6">
        <el-card class="stat-card" shadow="hover">
          <el-statistic title="总字数" :value="stats.totalWords" />
        </el-card>
      </el-col>
      <el-col :xs="12" :sm="12" :md="6">
        <el-card class="stat-card" shadow="hover">
          <el-statistic title="角色数量" :value="stats.characters" />
        </el-card>
      </el-col>
    </el-row>

    <!-- 快捷操作 -->
    <section class="workspace-section">
      <div class="section-header"><h2>快捷操作</h2></div>
      <el-row :gutter="16">
        <el-col :xs="12" :sm="12" :md="6">
          <el-button type="primary" size="large" class="quick-btn" @click="goTo('blueprint')">
            <el-icon><Document /></el-icon>
            整书蓝图
          </el-button>
        </el-col>
        <el-col :xs="12" :sm="12" :md="6">
          <el-button size="large" class="quick-btn" @click="goTo('chapters')">
            <el-icon><Edit /></el-icon>
            章节管理
          </el-button>
        </el-col>
        <el-col :xs="12" :sm="12" :md="6">
          <el-button size="large" class="quick-btn" @click="goTo('workflow')">
            <el-icon><SetUp /></el-icon>
            工作流控制台
          </el-button>
        </el-col>
        <el-col :xs="12" :sm="12" :md="6">
          <el-button size="large" class="quick-btn" @click="goTo('quality')">
            <el-icon><DataAnalysis /></el-icon>
            质量检测
          </el-button>
        </el-col>
      </el-row>
      <el-row :gutter="16" class="secondary-actions">
        <el-col :xs="12" :sm="12" :md="6">
          <el-button size="large" class="quick-btn" @click="goTo('analytics')">
            <el-icon><TrendCharts /></el-icon>数据分析
          </el-button>
        </el-col>
        <el-col :xs="12" :sm="12" :md="6">
          <el-button size="large" class="quick-btn" @click="goTo('subplots')">
            <el-icon><Tickets /></el-icon>副线看板
          </el-button>
        </el-col>
        <el-col :xs="12" :sm="12" :md="6">
          <el-button size="large" class="quick-btn" @click="goTo('emotional-arcs')">
            <el-icon><TrendCharts /></el-icon>情感弧线
          </el-button>
        </el-col>
        <el-col :xs="12" :sm="12" :md="6">
          <el-button size="large" class="quick-btn" @click="goTo('character-matrix')">
            <el-icon><Connection /></el-icon>关系矩阵
          </el-button>
        </el-col>
      </el-row>
      <el-row :gutter="16" class="secondary-actions">
        <el-col :xs="12" :sm="12" :md="6">
          <el-button size="large" class="quick-btn" @click="goTo('radar')">
            <el-icon><Aim /></el-icon>市场雷达
          </el-button>
        </el-col>
        <el-col :xs="12" :sm="12" :md="6">
          <el-button size="large" class="quick-btn" @click="goTo('prompt-presets')">
            <el-icon><DocumentCopy /></el-icon>项目提示词
          </el-button>
        </el-col>
      </el-row>
    </section>

    <!-- 最近章节 -->
    <section class="workspace-section">
      <div class="section-header"><h2>最近章节</h2></div>
      <PagedTable :data="recentChapters" style="width: 100%" hide-on-single-page>
        <el-table-column prop="chapter_num" label="章节" width="80" />
        <el-table-column prop="title" label="标题" min-width="165" />
        <el-table-column prop="word_count" label="字数" width="100" />
        <el-table-column prop="status" label="状态" width="120">
          <template #default="{ row }">
            <el-tag v-if="row.status === 'approved' && row.quality_review_stale" type="warning" size="small">待复检</el-tag>
            <el-tag v-else :type="statusType(row.status)" size="small">{{ statusText(row.status) }}</el-tag>
          </template>
        </el-table-column>
        <el-table-column label="操作" width="232">
          <template #default="{ row }">
            <el-button size="small" @click="viewChapter(row.id)">查看</el-button>
            <el-button v-if="canReview(row)" size="small" type="success" :loading="busy === 'approve-' + row.id" :disabled="locked" @click="approveChapter(row)">确认为正文</el-button>
            <el-button v-if="canReview(row) || (row.status === 'approved' && row.quality_review_stale)" size="small" type="primary" :loading="busy === 'check-' + row.id" :disabled="locked" @click="runQC(row.id)">质检</el-button>
          </template>
        </el-table-column>
      </PagedTable>
    </section>

    <!-- 项目进度 -->
    <section class="workspace-section">
      <div class="section-header"><h2>项目进度</h2></div>
      <div class="progress-info">
        <span>目标 {{ formatNumber(project?.target_words || 0) }} 字</span>
        <span>已完成 {{ formatNumber(stats.totalWords) }} 字</span>
      </div>
      <el-progress
        :percentage="progressPercent"
        :stroke-width="20"
        :text-inside="true"
        striped
        striped-flow
      />
    </section>
    </template>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, onBeforeUnmount } from 'vue'
import { useRouter, useRoute } from 'vue-router'
import { carryIdea } from '@/api/workshop'
import { ElMessage, ElMessageBox } from 'element-plus'
import { useProjectStore, type Project } from '@/stores/project'
import { analyticsApi, blueprintApi, chapterApi, characterApi, getApiErrorCode, getApiErrorMessage, getApiErrorStatus, projectApi, type ChapterRecord } from '@/api'

const router = useRouter()
const route = useRoute()
const projectStore = useProjectStore()
const projectId = route.params.projectId as string

const loading = ref(false)
const loadError = ref('')
const busy = ref('')
const project = ref<Project | null>(null)
const ready = computed(() => !loading.value && !loadError.value && project.value?.id === projectId)
const locked = computed(() => !ready.value || !!busy.value)
const canContinue = computed(() => !locked.value && ['active', 'draft'].includes(project.value?.status || ''))
const bookPrompt = ref('')
const showPrompt = ref(false)
const recentChapters = ref<ChapterRecord[]>([])
const latest = computed(() => recentChapters.value[0])
const allChapters = ref<ChapterRecord[]>([])
const stats = ref({ chapters: 0, approved: 0, totalWords: 0, characters: 0 })
let disposed = false
let promptInitialized = false
onBeforeUnmount(() => { disposed = true })

function applyChapterMetadata(chapters: ChapterRecord[], analytics?: any) {
  allChapters.value = chapters
  recentChapters.value = chapters.slice(-10).reverse()
  stats.value.chapters = chapters.length
  stats.value.totalWords = chapters.reduce((sum, chapter) => sum + Number(chapter.word_count || 0), 0)
  const settled = chapters.filter(chapter => chapter.status === 'approved' &&
    chapter.post_process_status === 'completed' && !chapter.quality_review_stale).length
  // A background task can commit between the two reads. Never replace a
  // newer list with counts from an incompatible analytics snapshot.
  const sameTotals = analytics?.total_chapters === chapters.length &&
    analytics.total_words === stats.value.totalWords &&
    analytics.approved_chapters === chapters.filter(chapter => chapter.status === 'approved').length
  stats.value.approved = sameTotals && Number.isInteger(analytics.finalized_chapters)
    ? Math.max(0, Math.min(settled, analytics.finalized_chapters)) : settled
}

const progressPercent = computed(() => {
  const target = project.value?.target_words || 0
  return target > 0 ? Math.min(100, Math.round((stats.value.totalWords / target) * 100)) : 0
})

onMounted(loadStudio)

async function loadStudio() {
  if (disposed || loading.value) return
  loading.value = true
  loadError.value = ''
  try {
    const [projectRes, chaptersRes, charsRes, analyticsRes] = await Promise.all([
      projectApi.get(projectId),
      chapterApi.listMetadata(projectId),
      characterApi.list(projectId),
      analyticsApi.get(projectId).catch(() => null),
    ])
    if (disposed) return
    const current: Project = projectRes.data?.data
    if (current?.id !== projectId || !current.status) throw new Error('未能读取当前项目状态')
    project.value = current
    projectStore.setCachedStatus(projectId, current.status)
    if (!promptInitialized) {
      bookPrompt.value = current.description || ''
      promptInitialized = true
    }
    applyChapterMetadata(chaptersRes.data.data || [], analyticsRes?.data?.data)
    stats.value.characters = (charsRes.data.data || []).length
  } catch (error: any) {
    loadError.value = getApiErrorMessage(error, '加载创作工作台失败')
  } finally {
    loading.value = false
  }
}

function openWorkshop() {
  if (locked.value) return
  carryIdea(projectId, !latest.value || showPrompt.value ? bookPrompt.value : '')
  goTo('workshop')
}

function goTo(page: string) {
  if (!disposed) router.push(`/projects/${projectId}/${page}`)
}

function languageLabel(language?: string) {
  if (language === 'en-US') return 'English'
  if (language === 'ja-JP') return '日本語'
  return '中文'
}

async function continueWrite() {
  if (!canContinue.value) return
  busy.value = 'continue'
  try {
    await chapterApi.continueGenerate(projectId)
    if (disposed) return
    applyStatus('active')
    ElMessage.success('章节生成任务已创建，请在任务队列查看进度')
  } catch (e: any) {
    if (disposed) return
    const code = getApiErrorCode(e)
    ElMessage.warning(getApiErrorMessage(e, '生成失败'))
    if (code === 'WF_010') {
      goTo('workshop')
    } else if (code === 'WF_001') {
      goTo('blueprint')
    }
  } finally {
    busy.value = ''
  }
}

async function startBlueprintFromPrompt() {
  if (locked.value) return
  if (!bookPrompt.value.trim()) {
    ElMessage.warning('请先写一段开书 prompt')
    return
  }
  busy.value = 'blueprint'
  try {
    const existing = latest.value || await blueprintApi.get(projectId).catch(error => {
      if (getApiErrorStatus(error) === 404) return null
      throw error
    })
    if (disposed) return
    if (existing) {
      try {
        await ElMessageBox.confirm('重新生成会替换现有蓝图、分卷和章节大纲，保留正文。只想追加一卷请使用互动构思。', '重新生成整书蓝图', { type: 'warning' })
      } catch {
        return
      }
    }
    if (disposed) return
    await blueprintApi.generate(projectId, {
      idea: bookPrompt.value.trim(),
      genre: project.value?.genre,
    })
    if (disposed) return
    ElMessage.success('整书蓝图任务已创建')
    goTo('blueprint')
  } catch (error: any) {
    if (!disposed) ElMessage.error(getApiErrorMessage(error, '蓝图任务创建失败'))
  } finally {
    busy.value = ''
  }
}

type StateAction = Parameters<typeof projectApi.state>[1]
const transitions: Record<StateAction, string[]> = {
  start: ['draft'], resume: ['paused', 'terminated'], pause: ['draft', 'active'],
  terminate: ['draft', 'active', 'paused'], reset: ['draft', 'active', 'paused', 'terminated', 'completed'],
}

function canChangeState(action: StateAction) {
  return !locked.value && transitions[action].includes(project.value?.status || '')
}

function applyStatus(status: string) {
  if (disposed || !project.value) return
  project.value.status = status
  projectStore.setCachedStatus(projectId, status)
}

async function changeProjectState(action: StateAction) {
  if (!canChangeState(action)) return
  busy.value = action
  try {
    if (action === 'terminate' || action === 'reset') {
      try {
        const message = action === 'terminate'
          ? '终止会取消当前项目的待执行和运行中任务。'
          : '重置会取消当前任务并把项目恢复为草稿状态。'
        await ElMessageBox.confirm(message, action === 'terminate' ? '终止项目' : '重置项目', { type: 'warning' })
      } catch {
        return
      }
    }
    if (disposed) return
    const res = await projectApi.state(projectId, action)
    if (disposed) return
    if (!res.data?.project_status) throw new Error('未能确认项目状态')
    applyStatus(res.data.project_status)
    ElMessage.success('项目状态已更新')
  } catch (e: any) {
    if (disposed) return
    ElMessage.error(getApiErrorMessage(e, '状态更新失败'))
    // The server may have paused the project before a later step failed.
    await loadStudio()
  } finally {
    busy.value = ''
  }
}

function viewChapter(id: string) {
  router.push(`/projects/${projectId}/chapters/${id}`)
}

async function runQC(id: string) {
  if (locked.value) return
  busy.value = 'check-' + id
  try {
    const res = await chapterApi.qualityCheck(id)
    if (disposed) return
    if (res.status === 202 || res.data?.status === 'queued') {
      ElMessage.info(res.data?.reused ? '该章已有质检任务，请在任务队列查看进度' : '质检已入队，请在任务队列查看进度')
      return
    }
    ElMessage.success(res.data?.reused ? '已复用当前版本的质量报告' : '质检完成')
    await refreshChapters()
  } catch (error: any) {
    if (!disposed) ElMessage.error(getApiErrorMessage(error, '质检失败'))
  } finally {
    busy.value = ''
  }
}

function canReview(row: ChapterRecord) {
  return ['draft', 'needs_recheck', 'generated', 'pending_review'].includes(row.status)
}

async function refreshChapters() {
  try {
    const [chapters, analytics] = await Promise.all([
      chapterApi.listMetadata(projectId), analyticsApi.get(projectId).catch(() => null),
    ])
    if (!disposed) applyChapterMetadata(chapters.data.data || [], analytics?.data?.data)
  } catch {
    if (!disposed) ElMessage.warning('未能刷新章节列表，请重新加载工作台')
  }
}

async function approveChapter(ch: ChapterRecord) {
  if (locked.value || !canReview(ch)) return
  busy.value = 'approve-' + ch.id
  try {
    const response = await chapterApi.approve(projectId, ch.id, 'confirmed as final text', ch.version)
    if (disposed) return
    ch.status = 'approved'
    ch.quality_review_stale = false
    ch.post_process_status = response.data?.post_process_status || ch.post_process_status
    ch.version = Number(response.data?.version) || (ch.version || 0) + 1
    applyChapterMetadata(allChapters.value)
    ElMessage.success('已确认为正文')
    await refreshChapters()
  } catch (error: any) {
    if (disposed) return
    ElMessage.error(getApiErrorMessage(error, '确认失败'))
    if (error?.response?.status === 409) await refreshChapters()
  } finally {
    busy.value = ''
  }
}

function formatNumber(n: number) {
  return n.toLocaleString()
}

function statusType(status: string) {
  const map: Record<string, string> = {
    pending: 'info', draft: 'info', generated: 'info', pending_review: 'warning', approved: 'success', rejected: 'danger', needs_recheck: 'warning',
  }
  return (map[status] || 'info') as any
}

function statusText(status: string) {
  const map: Record<string, string> = {
    pending: '待生成', draft: '草稿', generated: '草稿', pending_review: '待审核', approved: '正文', rejected: '已驳回', needs_recheck: '待复核',
  }
  return map[status] || status
}

function statusTextForRow(row: ChapterRecord) {
  return row.status === 'approved' && row.quality_review_stale ? '待复检' : statusText(row.status)
}

function projectStatusText(status?: string) {
  const map: Record<string, string> = {
    draft: '草稿',
    active: '进行中',
    blueprint_generated: '蓝图已生成',
    paused: '已暂停',
    terminated: '已终止',
    completed: '已完成',
  }
  return map[status || ''] || status || '未知状态'
}

function projectStatusType(status?: string) {
  const map: Record<string, string> = {
    active: 'success',
    blueprint_generated: 'success',
    paused: 'warning',
    terminated: 'danger',
    completed: 'success',
  }
  return (map[status || ''] || 'info') as any
}
</script>

<style scoped>
.studio { max-width: 1480px; margin: 0 auto; }
.page-header { display: flex; align-items: center; justify-content: flex-start; gap: 8px; margin-bottom: 12px; flex-wrap: wrap; }
.page-header h1 { font-size: 18px; color: var(--nb-text-primary); }
.book-title { overflow-wrap: anywhere; font-size: 14px; color: var(--nb-text-secondary); }
.studio-loading, .studio-error { display: grid; gap: 16px; padding: 18px 0; color: var(--nb-text-secondary); font-size: 14px; overflow-wrap: anywhere; }
.studio-error .el-button { justify-self: start; }
.flow-section { margin-bottom: 16px; padding: 16px; border: 1px solid var(--nb-border); border-radius: 10px; background: var(--nb-pane-bg); }
.resume-line { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 12px; }
.resume-line + #studio-prompt { margin-top: 16px; }
.latest-info { min-width: 0; flex: 1 1 15rem; }
.latest-info span { font-size: 12px; color: var(--nb-text-secondary); }
.latest-info h2 { margin-top: 4px; font-size: 17px; font-weight: 600; color: var(--nb-text-primary); overflow-wrap: anywhere; }
.stat-card { background: var(--nb-card-bg); border: 1px solid var(--nb-card-border); margin-bottom: 10px; }
.workspace-section { padding: 14px 0; border-top: 1px solid var(--nb-border-strong); }
.section-header { display: flex; justify-content: space-between; align-items: center; margin-bottom: 8px; }
.section-header h2 { margin: 0; font-size: 14px; color: var(--nb-text-primary); }
.quick-btn { width: 100%; min-height: 36px; font-size: 12px; margin-bottom: 8px; justify-content: flex-start; }
.progress-info { display: flex; justify-content: space-between; margin-bottom: 12px; color: var(--nb-text-secondary); }
.state-actions { margin-left: auto; display: flex; gap: 6px; flex-wrap: wrap; }
.flow-header { display: flex; align-items: center; justify-content: space-between; }
.flow-actions { display: flex; gap: 7px; margin-top: 10px; flex-wrap: wrap; }
.flow-actions .el-button, .state-actions .el-button { margin-left: 0; }
.studio .el-button :deep(.el-icon) { margin-right: 5px; }
.stats-row { margin-bottom: 4px; }
.secondary-actions { margin-top: 4px; }
@media (max-width: 720px) {
  .state-actions { width: 100%; margin-left: 0; }
  .progress-info { align-items: flex-start; flex-direction: column; gap: 4px; }
  .flow-section { padding: 12px; }
  .latest-info { flex-basis: 100%; }
  .flow-actions { gap: 5px; }
  .flow-actions .el-button { padding-inline: 8px; }
}
</style>
