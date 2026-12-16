<template>
  <div class="task-queue-page">
    <div class="page-header">
      <h2>{{ projectId ? '项目任务总控' : '全局任务总控' }}</h2>
      <div class="header-actions">
        <el-tag class="stream-tag" :type="streamTagType" effect="plain">
          {{ streamLabel }}
        </el-tag>
        <el-switch v-model="autoRefresh" active-text="自动刷新 (5s)" @change="toggleAutoRefresh" />
        <el-button :icon="Refresh" :loading="loading" @click="reloadTaskView">刷新</el-button>
      </div>
    </div>

    <div v-if="projectId" class="project-controls">
      <el-button @click="changeProjectState('start')">启动项目</el-button>
      <el-button @click="changeProjectState('pause')">暂停项目</el-button>
      <el-button @click="changeProjectState('resume')">继续项目</el-button>
      <el-button type="danger" plain @click="changeProjectState('terminate')">终止项目</el-button>
      <el-button plain @click="changeProjectState('reset')">重置任务状态</el-button>
    </div>

    <div class="stats-grid">
      <div class="stat-card">
        <span title="当前筛选项目的全部历史任务记录">累计任务</span>
        <strong>{{ stats?.total ?? 0 }}</strong>
      </div>
      <div class="stat-card">
        <span>执行中</span>
        <strong>{{ stats?.running ?? 0 }}</strong>
      </div>
      <div class="stat-card">
        <span>待执行</span>
        <strong>{{ stats?.pending ?? 0 }}</strong>
      </div>
      <div class="stat-card">
        <span title="最近 24 小时内完成的任务">24h 完成</span>
        <strong>{{ stats?.done_24h ?? 0 }}</strong>
      </div>
      <div class="stat-card">
        <span title="仍保留为失败状态的历史任务，不代表当前项目仍在失败">累计失败</span>
        <strong>{{ stats?.failed ?? 0 }}</strong>
      </div>
      <div class="stat-card">
        <span title="从任务创建到结束的平均墙钟历时，包含排队和暂停">平均全程历时</span>
        <strong>{{ formatDuration(stats?.average_elapsed_ms) }}</strong>
      </div>
    </div>

    <div v-if="stats?.failure_reasons?.length" class="failure-strip">
      <span>失败聚类</span>
      <el-tag
        v-for="reason in stats.failure_reasons"
        :key="reason.message"
        type="danger"
        effect="plain"
      >
        {{ reason.message }} × {{ reason.count }}
      </el-tag>
    </div>

    <el-alert
      v-if="loadError"
      class="load-alert"
      type="error"
      show-icon
      :title="loadError"
      @close="loadError = ''"
    />

    <!-- Filter bar -->
    <div class="toolbar">
      <el-select v-model="filterStatus" placeholder="全部状态" clearable style="width: 160px" @change="handleFilterChange">
        <el-option label="全部" value="" />
        <el-option label="待执行" value="pending" />
        <el-option label="执行中" value="running" />
        <el-option label="已暂停" value="paused" />
        <el-option label="已完成" value="done" />
        <el-option label="失败" value="failed" />
        <el-option label="已取消" value="cancelled" />
      </el-select>
      <el-select v-model="filterType" placeholder="全部类型" clearable style="width: 200px" @change="handleFilterChange">
        <el-option label="全部" value="" />
        <el-option label="章节生成" value="chapter_generate" />
        <el-option label="顺序批量生成" value="chapter_batch_generate" />
        <el-option label="互动构思" value="blueprint_discuss" />
        <el-option label="蓝图生成" value="blueprint_generate" />
        <el-option label="章节重写" value="chapter_regenerate" />
        <el-option label="自动续写" value="generate_next_chapter" />
        <el-option label="章节导入处理" value="chapter_import_process" />
        <el-option label="参考书下载" value="reference_fetch_import" />
        <el-option label="参考书文风快速提取" value="reference_analyze" />
        <el-option label="参考书全书结构分析" value="reference_analysis" />
        <el-option label="章节大纲生成" value="generate_chapter_outlines" />
        <el-option label="长期叙事审查" value="narrative_long_review" />
        <el-option label="全书质量复审" value="quality_full_recheck" />
        <el-option label="卷末人味清理" value="volume_ai_cleanup" />
        <el-option label="外部索引清理" value="external_data_cleanup" />
        <el-option label="RAG 重建" value="rag_rebuild" />
        <el-option label="图谱同步" value="graph_sync" />
        <el-option label="向量重建" value="vector_rebuild" />
      </el-select>
    </div>

    <el-table :data="tasks" v-loading="loading" class="task-table" stripe>
      <el-table-column label="任务类型" prop="task_type" min-width="160">
        <template #default="{ row }">
          <code>{{ row.task_type }}</code>
        </template>
      </el-table-column>
      <el-table-column v-if="!projectId" label="项目" prop="project_id" min-width="150" show-overflow-tooltip>
        <template #default="{ row }">
          <span class="muted">{{ row.project_id || '系统任务' }}</span>
        </template>
      </el-table-column>
      <el-table-column label="任务内容" min-width="180" show-overflow-tooltip>
        <template #default="{ row }">
          {{ taskSummary(row) }}
        </template>
      </el-table-column>
      <el-table-column label="状态" prop="status" width="110">
        <template #default="{ row }">
          <el-tag :type="statusTagType(row.status)" size="small">
            {{ statusLabel(row.status) }}
          </el-tag>
        </template>
      </el-table-column>
      <el-table-column label="重试次数" prop="attempts" width="90" align="center">
        <template #default="{ row }">
          {{ row.attempts ?? 0 }} / {{ row.max_attempts ?? 3 }}
        </template>
      </el-table-column>
      <el-table-column label="耗时" width="170">
        <template #default="{ row }">
          <div class="duration-stack">
            <span>全程 {{ formatDuration(row.elapsed_ms) }}</span>
            <span>最近运行 {{ formatDuration(row.runtime_ms) }}</span>
            <span>最近排队 {{ formatDuration(row.queue_wait_ms) }}</span>
          </div>
        </template>
      </el-table-column>
      <el-table-column label="创建时间" prop="created_at" width="180">
        <template #default="{ row }">{{ formatTime(row.created_at) }}</template>
      </el-table-column>
      <el-table-column label="错误信息" prop="error" min-width="200" show-overflow-tooltip>
        <template #default="{ row }">
          <span v-if="row.error_message" class="error-text">{{ row.error_message }}</span>
          <span v-else class="muted">—</span>
        </template>
      </el-table-column>
      <el-table-column label="操作" width="176" align="center">
        <template #default="{ row }">
          <div class="task-row-actions">
            <el-tooltip content="查看任务详情" placement="top"><el-button class="table-icon-action" text type="primary" :icon="View" aria-label="查看任务详情" @click="openTaskDetail(row)" /></el-tooltip>
            <el-tooltip v-if="row.status === 'pending' || row.status === 'running'" content="暂停任务" placement="top"><el-button class="table-icon-action" text type="info" :icon="VideoPause" aria-label="暂停任务" @click="pauseTask(row.id)" /></el-tooltip>
            <el-tooltip v-if="row.status === 'paused'" content="继续任务" placement="top"><el-button class="table-icon-action" text type="success" :icon="VideoPlay" aria-label="继续任务" @click="resumeTask(row.id)" /></el-tooltip>
            <el-tooltip v-if="row.status === 'paused' && supportsResumeHint(row)" content="追加提示并继续" placement="top"><el-button class="table-icon-action" text type="primary" :icon="EditPen" aria-label="追加提示并继续" @click="resumeTaskWithHint(row)" /></el-tooltip>
            <el-tooltip v-if="row.status === 'pending' || row.status === 'running' || row.status === 'paused'" content="取消任务" placement="top"><el-button class="table-icon-action" text type="warning" :icon="CircleClose" aria-label="取消任务" @click="cancelTask(row.id)" /></el-tooltip>
            <el-tooltip v-if="row.status === 'failed' || row.status === 'cancelled'" content="重试任务" placement="top"><el-button class="table-icon-action" text type="primary" :icon="RefreshRight" aria-label="重试任务" @click="retryTask(row.id)" /></el-tooltip>
          </div>
        </template>
      </el-table-column>
    </el-table>

    <div v-if="!loading && tasks.length === 0 && !loadError" class="empty-state">
      <el-empty :description="emptyDescription" />
    </div>

    <!-- Pagination -->
    <div class="pagination-bar">
      <el-pagination
        v-model:current-page="page"
        v-model:page-size="pageSize"
        :page-sizes="[10, 20, 50, 100]"
        :total="total"
        layout="total, sizes, prev, pager, next, jumper"
        @size-change="handlePageSizeChange"
        @current-change="reloadTaskView"
      />
    </div>

    <el-dialog v-model="detailVisible" title="任务详情" width="760px" destroy-on-close>
      <div v-if="selectedTask" class="task-detail">
        <div class="detail-grid">
          <span>ID</span><code>{{ selectedTask.id }}</code>
          <span>类型</span><code>{{ selectedTask.task_type }}</code>
          <span>状态</span><el-tag :type="statusTagType(selectedTask.status)" size="small">{{ statusLabel(selectedTask.status) }}</el-tag>
          <span>项目</span><code>{{ selectedTask.project_id || '系统任务' }}</code>
          <span>创建</span><span>{{ formatTime(selectedTask.created_at) }}</span>
          <span>完成</span><span>{{ formatTime(selectedTask.completed_at) }}</span>
          <span>全程历时</span><span>{{ formatDuration(selectedTask.elapsed_ms) }}</span>
          <span>错误</span><span class="error-text">{{ selectedTask.error_message || '—' }}</span>
        </div>
		<el-alert
		  v-if="selectedTask.prompt_preview_error"
		  :title="selectedTask.prompt_preview_error"
		  type="warning"
		  :closable="false"
		  show-icon
		/>
        <el-collapse v-if="selectedTask.prompt_preview" class="prompt-preview">
          <el-collapse-item name="system" title="当前系统 prompt">
            <div class="prompt-meta">
              第 {{ selectedTask.prompt_preview.chapter_num }} 章 ·
              {{ selectedTask.prompt_preview.words_min }}～{{ selectedTask.prompt_preview.words_max }} 字 ·
              <template v-if="selectedTask.prompt_preview.generation_settings_revision">策略 v{{ selectedTask.prompt_preview.generation_settings_revision }} · </template>
              {{ formatTime(selectedTask.prompt_preview.generated_at) }}
            </div>
            <el-input
              :model-value="selectedTask.prompt_preview.system_prompt || ''"
              type="textarea"
              :rows="8"
              resize="vertical"
              readonly
              spellcheck="false"
            />
          </el-collapse-item>
          <el-collapse-item name="user" title="当前用户 prompt">
            <el-input
              :model-value="selectedTask.prompt_preview.user_prompt || ''"
              type="textarea"
              :rows="8"
              resize="vertical"
              readonly
              spellcheck="false"
            />
          </el-collapse-item>
        </el-collapse>
        <el-input
          v-model="payloadText"
          type="textarea"
          :rows="16"
          resize="vertical"
          spellcheck="false"
          :readonly="detailLoading || savingPayload || !editablePayload"
          class="payload-editor"
        />
      </div>
      <template #footer>
        <el-button @click="copyPayload">复制 payload</el-button>
        <el-button @click="detailVisible = false">关闭</el-button>
        <el-button
          type="primary"
          :disabled="!selectedTask || detailLoading || !editablePayload"
          :loading="savingPayload"
          @click="saveTaskPayload"
        >保存 payload</el-button>
      </template>
    </el-dialog>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, onUnmounted, watch } from 'vue'
import { useRoute } from 'vue-router'
import { ElMessage, ElMessageBox } from 'element-plus'
import { CircleClose, EditPen, Refresh, RefreshRight, VideoPause, VideoPlay, View } from '@element-plus/icons-vue'
import { getApiErrorMessage, projectApi, taskApi, type SSEConnection, type TaskStreamSnapshot } from '@/api'
import { taskSummary } from './taskQueueSummary'

interface Task {
  id: string
  project_id: string | null
  task_type: string
  payload: any
  payload_revision?: string
  updated_at: string
  status: string
  attempts: number
  max_attempts: number
  error_message: string | null
  created_at: string
  scheduled_at: string
  started_at: string | null
  completed_at: string | null
  queue_wait_ms?: number
  runtime_ms?: number
  elapsed_ms?: number
  prompt_preview?: {
    chapter_num: number
    words_min: number
    words_max: number
    generation_settings_revision?: number
    outline_events?: string
    system_prompt?: string
    user_prompt?: string
    generated_at?: string
  }
  prompt_preview_error?: string
}

interface TaskStats {
  total: number
  pending: number
  running: number
  paused: number
  done: number
  failed: number
  cancelled: number
  retried: number
  done_24h: number
  average_queue_ms: number
  average_runtime_ms: number
  average_elapsed_ms: number
  failure_reasons: Array<{ message: string; count: number }>
}

const route = useRoute()
const projectId = computed(() => (route.params.projectId as string | undefined) || '')

const tasks = ref<Task[]>([])
const stats = ref<TaskStats | null>(null)
const loading = ref(false)
const loadError = ref('')
const filterStatus = ref('')
const filterType = ref('')
const autoRefresh = ref(false)
const page = ref(1)
const pageSize = ref(10)
const total = ref(0)
const streamConnected = ref(false)
const streamError = ref('')
const lastStreamAt = ref('')
const detailVisible = ref(false)
const selectedTask = ref<Task | null>(null)
const payloadText = ref('')
const editRevision = ref<string>()
const savingPayload = ref(false)
const detailLoading = ref(false)
let detailRequestId = 0
let refreshTimer: ReturnType<typeof setInterval> | null = null
let taskStream: SSEConnection | null = null
let disposed = false
let loadRequestId = 0
let streamGeneration = 0
let latestStreamTimestamp = 0

const emptyDescription = computed(() => {
  if (filterStatus.value || filterType.value) return '没有符合筛选条件的任务'
  return projectId.value ? '该项目暂无任务记录' : '暂无任务记录'
})

const streamLabel = computed(() => {
  if (streamConnected.value) return lastStreamAt.value ? `实时同步 ${lastStreamAt.value}` : '实时同步'
  if (streamError.value) return '实时重连中'
  return '实时连接中'
})

const streamTagType = computed<'' | 'success' | 'warning' | 'danger' | 'info'>(() => {
  if (streamConnected.value) return 'success'
  if (streamError.value) return 'warning'
  return 'info'
})

const editablePayload = computed(() =>
  Boolean(selectedTask.value && ['pending', 'paused', 'failed', 'cancelled'].includes(selectedTask.value.status)
    && (!selectedTask.value.started_at || selectedTask.value.status === 'failed'))
)

const statusLabel = (s: string) => {
  const map: Record<string, string> = {
    pending: '待执行',
    running: '执行中',
    paused: '已暂停',
    done: '已完成',
    failed: '失败',
    cancelled: '已取消',
  }
  return map[s] ?? s
}

const statusTagType = (s: string): '' | 'success' | 'warning' | 'danger' | 'info' => {
  const map: Record<string, '' | 'success' | 'warning' | 'danger' | 'info'> = {
    pending: 'info',
    running: 'warning',
    paused: 'info',
    done: 'success',
    failed: 'danger',
    cancelled: 'info',
  }
  return map[s] ?? 'info'
}

function formatTime(iso?: string | null) {
  if (!iso) return '—'
  return new Date(iso).toLocaleString('zh-CN', { hour12: false })
}

function formatDuration(ms?: number) {
  if (!ms || ms < 0) return '—'
  if (ms < 1000) return `${ms}ms`
  const seconds = Math.round(ms / 1000)
  if (seconds < 60) return `${seconds}s`
  const minutes = Math.floor(seconds / 60)
  const rest = seconds % 60
  if (minutes < 60) return rest ? `${minutes}m ${rest}s` : `${minutes}m`
  const hours = Math.floor(minutes / 60)
  const minuteRest = minutes % 60
  return minuteRest ? `${hours}h ${minuteRest}m` : `${hours}h`
}

function taskQueryParams() {
  return {
    page: page.value,
    page_size: pageSize.value,
    status: filterStatus.value || undefined,
    task_type: filterType.value || undefined,
  }
}

// Never replace a newer stream status with an older preview response.
// The draft and its original revision belong to the editor, not the stream.
function mergeTaskDetail(detail: Task, live?: Task | null) {
  if (!live || live.id !== detail.id || Date.parse(live.updated_at) < Date.parse(detail.updated_at)) return detail
  return { ...detail, ...live, prompt_preview: detail.prompt_preview, prompt_preview_error: detail.prompt_preview_error }
}

function applyTaskRows(rows: Task[]) {
  tasks.value = rows
  const selected = selectedTask.value
  if (!selected || !detailVisible.value) return
  selectedTask.value = mergeTaskDetail(selected, rows.find(task => task.id === selected.id))
}

function applyTaskSnapshot(snapshot: TaskStreamSnapshot) {
  if (snapshot.error) {
    streamConnected.value = false
    streamError.value = snapshot.error
    return
  }
  const snapshotTimestamp = snapshot.sent_at ? Date.parse(snapshot.sent_at) : Date.now()
  if (Number.isFinite(snapshotTimestamp) && snapshotTimestamp < latestStreamTimestamp) return
  latestStreamTimestamp = Number.isFinite(snapshotTimestamp) ? snapshotTimestamp : Date.now()
  // A valid stream snapshot supersedes a slower in-flight HTTP read.
  loadRequestId++
  const nextTasks = Array.isArray(snapshot.data) ? snapshot.data as Task[] : []
  applyTaskRows(nextTasks)
  stats.value = snapshot.stats ?? stats.value
  total.value = snapshot.pagination?.total ?? total.value
  loadError.value = ''
  loading.value = false
  streamConnected.value = true
  streamError.value = ''
  lastStreamAt.value = new Date().toLocaleTimeString('zh-CN', { hour12: false })
}

function closeTaskStream() {
  streamGeneration += 1
  if (taskStream) {
    taskStream.close()
    taskStream = null
  }
  streamConnected.value = false
}

function startTaskStream() {
  if (disposed) return
  closeTaskStream()
  const generation = streamGeneration
  streamError.value = ''
  taskStream = taskApi.stream(
    projectId.value || undefined,
    taskQueryParams(),
    (snapshot) => {
      if (!disposed && generation === streamGeneration) applyTaskSnapshot(snapshot)
    },
    () => {
      if (generation !== streamGeneration) return
      streamConnected.value = false
      streamError.value = '实时任务流暂时中断，浏览器会自动重连'
    },
  )
}

async function loadTasks() {
  const requestId = ++loadRequestId
  loading.value = true
  try {
    const [res, statsRes] = await Promise.all([
      taskApi.list(projectId.value || undefined, taskQueryParams()),
      taskApi.stats(projectId.value || undefined),
    ])
    if (requestId !== loadRequestId || disposed) return
    const list = Array.isArray(res.data?.data) ? res.data.data : []
    applyTaskRows(list)
    stats.value = statsRes.data?.data ?? null
    total.value = res.data?.pagination?.total ?? 0
    loadError.value = ''
  } catch (e: any) {
    if (requestId !== loadRequestId || disposed) return
    loadError.value = getApiErrorMessage(e, '加载任务列表失败')
    ElMessage.error(loadError.value)
  } finally {
    if (requestId === loadRequestId) loading.value = false
  }
}

async function reloadTaskView() {
  if (disposed) return
  closeTaskStream()
  const generation = streamGeneration
  latestStreamTimestamp = 0
  await loadTasks()
  if (disposed || generation !== streamGeneration) return
  startTaskStream()
}

function handleFilterChange() {
  page.value = 1
  void reloadTaskView()
}

function handlePageSizeChange() {
  page.value = 1
  void reloadTaskView()
}

async function cancelTask(id: string) {
  try {
    await ElMessageBox.confirm('确定取消该任务？', '取消确认', { type: 'warning' })
  } catch {
    return
  }
  try {
    await taskApi.cancel(id)
    ElMessage.success('任务已取消')
    await reloadTaskView()
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '取消失败'))
  }
}

async function pauseTask(id: string) {
  try {
    await taskApi.pause(id)
    ElMessage.success('任务已暂停')
    await reloadTaskView()
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '暂停失败'))
  }
}

async function resumeTask(id: string) {
  try {
    await taskApi.resume(id)
    ElMessage.success('任务已继续')
    await reloadTaskView()
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '继续失败'))
  }
}

const resumeHintTaskTypes = new Set([
  'chapter_generate',
  'chapter_regenerate',
  'generate_next_chapter',
  'chapter_batch_generate',
])

function supportsResumeHint(task: Task) {
  return resumeHintTaskTypes.has(task.task_type)
}

async function resumeTaskWithHint(task: Task) {
  let value = ''
  try {
    const result = await ElMessageBox.prompt(
      '提示会追加到现有章节约束，批量任务会应用于后续每章且保留各章大纲。',
      '追加创作提示并继续',
      {
        inputType: 'textarea',
        inputPlaceholder: '例如：下一章压低解释密度，强化人物犹豫与未说出口的冲突',
        inputValidator: (input) => {
          const trimmed = String(input || '').trim()
          if (!trimmed) return '请输入要追加的提示'
          return Array.from(trimmed).length <= 5000 || '提示不能超过 5000 字'
        },
        confirmButtonText: '追加并继续',
        cancelButtonText: '取消',
      },
    )
    value = String(result.value || '').trim()
  } catch {
    return
  }

  try {
    await taskApi.resume(task.id, value)
    ElMessage.success('提示已追加，任务已继续')
    if (selectedTask.value?.id === task.id) detailVisible.value = false
    await reloadTaskView()
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '追加提示并继续失败'))
  }
}

async function retryTask(id: string) {
  try {
    await taskApi.retry(id)
    ElMessage.success('已重新加入队列')
    await reloadTaskView()
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '重试失败'))
  }
}

async function openTaskDetail(task: Task) {
  const requestId = ++detailRequestId
  editRevision.value = undefined
  detailLoading.value = true
  selectedTask.value = task
  payloadText.value = JSON.stringify(task.payload || {}, null, 2)
  detailVisible.value = true
  try {
    const res = await taskApi.get(task.id, true)
    if (disposed || requestId !== detailRequestId || !detailVisible.value) return
    const detail = res.data?.data as Task | undefined
    if (detail?.id !== task.id) throw new Error('任务详情不匹配，请重新打开')
    selectedTask.value = mergeTaskDetail(detail, selectedTask.value)
    payloadText.value = JSON.stringify(detail.payload || {}, null, 2)
    editRevision.value = detail.payload_revision
  } catch (e: any) {
    if (disposed || requestId !== detailRequestId || !detailVisible.value) return
    detailVisible.value = false
    ElMessage.error(getApiErrorMessage(e, '加载任务详情失败'))
  } finally {
    if (requestId === detailRequestId) detailLoading.value = false
  }
}

async function copyPayload() {
  try {
    await navigator.clipboard.writeText(payloadText.value)
    ElMessage.success('payload 已复制')
  } catch {
    ElMessage.error('复制失败')
  }
}

async function saveTaskPayload() {
  if (!selectedTask.value || detailLoading.value || savingPayload.value || !editablePayload.value) return
  const requestId = detailRequestId
  let payload: unknown
  try {
    payload = JSON.parse(payloadText.value || '{}')
  } catch {
    ElMessage.error('payload 必须是合法 JSON')
    return
  }
  savingPayload.value = true
  try {
    const res = await taskApi.updatePayload(selectedTask.value.id, payload, editRevision.value)
    if (disposed) return
    if (requestId === detailRequestId && detailVisible.value) {
      const saved = res.data.data as Task
      selectedTask.value = mergeTaskDetail(saved, selectedTask.value)
      editRevision.value = saved.payload_revision
    }
    ElMessage.success('payload 已保存')
    await reloadTaskView()
  } catch (e: any) {
    ElMessage.error(getApiErrorMessage(e, '保存 payload 失败'))
  } finally {
    savingPayload.value = false
  }
}

async function changeProjectState(action: 'start' | 'pause' | 'resume' | 'terminate' | 'reset') {
  const target = projectId.value
  if (!target) return
  if (action === 'terminate' || action === 'reset') {
    const message = action === 'terminate'
      ? '终止项目会取消所有未完成任务，确定继续？'
      : '重置会取消未完成任务并重置失败制品状态，确定继续？'
    try {
      await ElMessageBox.confirm(message, action === 'terminate' ? '终止项目' : '重置项目', { type: 'warning' })
    } catch {
      return
    }
  }
  try {
    if (disposed || target !== projectId.value) return
    await projectApi.state(target, action)
    if (disposed || target !== projectId.value) return
    ElMessage.success('项目任务状态已更新')
    await reloadTaskView()
  } catch (e: any) {
    ElMessage.error(getApiErrorMessage(e, '项目状态更新失败'))
  }
}

function toggleAutoRefresh(val: boolean) {
  if (refreshTimer) {
    clearInterval(refreshTimer)
    refreshTimer = null
  }
  if (val) {
    refreshTimer = setInterval(() => {
      if (!disposed && !loading.value && !streamConnected.value) void loadTasks()
    }, 5000)
  }
}

watch(projectId, () => {
  detailRequestId++
  detailVisible.value = false
  selectedTask.value = null
  payloadText.value = ''
  tasks.value = []
  stats.value = null
  total.value = 0
  page.value = 1
  void reloadTaskView()
})

onMounted(() => {
  disposed = false
  void reloadTaskView()
})
onUnmounted(() => {
  disposed = true
  loadRequestId += 1
  if (refreshTimer) clearInterval(refreshTimer)
  closeTaskStream()
})
</script>

<style scoped>
.task-queue-page {
  padding: 0;
  max-width: 1480px;
}

.page-header {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  margin-bottom: 20px;
  flex-wrap: wrap;
  gap: 12px;
}

.page-header h2 {
  font-size: 18px;
  font-weight: 600;
  color: var(--nb-text-primary);
  margin: 0;
}

.subtitle {
  font-size: 13px;
  color: var(--nb-text-muted);
  margin-top: 4px;
}

.header-actions {
  display: flex;
  gap: 12px;
  align-items: center;
}

.stream-tag {
  min-width: 92px;
  text-align: center;
}

.toolbar {
  display: flex;
  gap: 12px;
  align-items: center;
  margin-bottom: 16px;
}

.task-detail {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.detail-grid {
  display: grid;
  grid-template-columns: 72px minmax(0, 1fr);
  gap: 8px 12px;
  align-items: center;
  font-size: 13px;
}

.detail-grid > span:nth-child(odd) {
  color: var(--nb-text-secondary);
}

.detail-grid code {
  overflow-wrap: anywhere;
  color: var(--nb-text-primary);
}

.payload-alert {
  margin-top: 4px;
}

.prompt-preview {
  border: 1px solid var(--nb-card-border);
  border-radius: 2px;
  padding: 0 12px;
  background: var(--nb-surface-bg);
}

.prompt-meta {
  margin-bottom: 8px;
  color: var(--nb-text-secondary);
  font-size: 12px;
}

.prompt-preview :deep(textarea) {
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, "Liberation Mono", monospace;
  font-size: 12px;
  line-height: 1.5;
}

.payload-editor :deep(textarea) {
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, "Liberation Mono", monospace;
  font-size: 12px;
  line-height: 1.5;
}

.stats-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(130px, 1fr));
  gap: 10px;
  margin-bottom: 14px;
}

.stat-card {
  border: 1px solid var(--nb-card-border);
  background: var(--nb-card-bg);
  border-radius: 2px;
  padding: 12px;
  min-height: 72px;
  display: flex;
  flex-direction: column;
  justify-content: space-between;
}

.stat-card span {
  color: var(--nb-text-secondary);
  font-size: 12px;
}

.stat-card strong {
  color: var(--nb-text-primary);
  font-size: 22px;
  line-height: 1.2;
  word-break: break-word;
}

.failure-strip {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  align-items: center;
  margin-bottom: 14px;
  color: var(--nb-text-secondary);
  font-size: 12px;
}

.failure-strip :deep(.el-tag) {
  min-width: 0;
  max-width: 100%;
  height: auto;
  padding-block: 4px;
  line-height: 1.5;
  white-space: normal;
}

.failure-strip :deep(.el-tag__content),
.detail-grid .error-text {
  min-width: 0;
  white-space: normal;
  overflow-wrap: anywhere;
}

.load-alert {
  margin-bottom: 14px;
}

.project-controls {
  display: flex;
  gap: 8px;
  flex-wrap: wrap;
  margin-bottom: 14px;
}

.error-text {
  color: var(--nb-danger);
  font-size: 12px;
}

.duration-stack {
  display: flex;
  flex-direction: column;
  gap: 2px;
  color: var(--nb-text-secondary);
  font-size: 12px;
  line-height: 1.35;
}

.task-row-actions {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 2px;
  min-height: 28px;
}

.table-icon-action {
  width: 28px;
  height: 28px;
  padding: 0;
}

.muted {
  color: var(--nb-text-muted);
}

.empty-state {
  margin-top: 40px;
  text-align: center;
}

.pagination-bar {
  margin-top: 20px;
  display: flex;
  justify-content: center;
}

code {
  font-family: 'JetBrains Mono', 'Fira Code', monospace;
  font-size: 12px;
  background: var(--nb-table-header-bg);
  border: 1px solid var(--nb-card-border);
  color: var(--nb-text-secondary);
  padding: 2px 6px;
  border-radius: 4px;
}

@media (max-width: 760px) {
  .header-actions,
  .toolbar { flex-wrap: wrap; }
  .header-actions { gap: 8px; }
  .toolbar :deep(.el-select) { min-width: min(100%, 220px); }
  .pagination-bar { justify-content: flex-start; overflow-x: auto; padding-bottom: 4px; }
}
</style>
