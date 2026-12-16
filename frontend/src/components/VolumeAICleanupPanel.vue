<template>
  <el-card shadow="hover" class="cleanup-panel">
    <template #header>
      <div class="panel-header">
        <span>卷末人味终稿</span>
        <div class="header-status">
          <el-tag type="success">完成 {{ completedCount }}/{{ volumes.length }}</el-tag>
          <el-tag v-if="activeTask" :type="activeTask.status === 'paused' ? 'warning' : 'info'">
            {{ taskStatusLabel(activeTask.status) }}
          </el-tag>
        </div>
      </div>
    </template>

    <div v-if="activeTask" class="cleanup-progress">
      <el-progress :percentage="cleanupPercentage" :stroke-width="8" :format="formatProgress" />
      <el-button
        v-if="activeTask.status === 'paused'"
        type="warning"
        :loading="resuming"
        @click="resumeCleanup"
      >
        <el-icon><VideoPlay /></el-icon>恢复
      </el-button>
    </div>

    <PagedTable :data="volumes" empty-text="暂无分卷" size="small" pagination-small pagination-compact>
      <el-table-column label="分卷" min-width="180">
        <template #default="{ row }">
          <strong>第{{ row.volume_num }}卷</strong>
          <span class="volume-title">{{ row.title || '未命名' }}</span>
        </template>
      </el-table-column>
      <el-table-column label="章节" width="120">
        <template #default="{ row }">{{ row.chapter_start }}-{{ row.chapter_end }}</template>
      </el-table-column>
      <el-table-column label="阶段" width="120">
        <template #default="{ row }">
          <el-tag :type="cleanupStatusType(row.ai_cleanup_status)" size="small">
            {{ cleanupStatusLabel(row.ai_cleanup_status) }}
          </el-tag>
        </template>
      </el-table-column>
      <el-table-column label="句级处理" min-width="260">
        <template #default="{ row }">
          <span class="stat-line">
            候选 {{ cleanupStats(row).candidate_sentences || 0 }} ·
            改写 {{ cleanupStats(row).rewritten_sentences || 0 }} ·
            删除 {{ cleanupStats(row).deleted_sentences || 0 }} ·
            保留/回退 {{ cleanupStats(row).skipped_sentences || 0 }}
          </span>
        </template>
      </el-table-column>
      <el-table-column label="章节" width="150">
        <template #default="{ row }">
          <span class="stat-line">
            扫描 {{ cleanupStats(row).scanned_chapters || 0 }}/{{ cleanupStats(row).total_chapters || volumeChapterCount(row) }} ·
            修改 {{ cleanupStats(row).changed_chapters || 0 }}
          </span>
        </template>
      </el-table-column>
      <el-table-column label="卷审" width="100">
        <template #default="{ row }">
          <el-tag v-if="cleanupStats(row).long_review_passed === true" type="success" size="small">通过</el-tag>
          <el-tag v-else-if="cleanupStats(row).long_review_passed === false" type="danger" size="small">未通过</el-tag>
          <span v-else>-</span>
        </template>
      </el-table-column>
      <el-table-column label="操作" width="126" fixed="right">
        <template #default="{ row }">
          <el-button
            v-if="canQueue(row)"
            :type="row.ai_cleanup_status === 'done' ? 'default' : 'primary'"
            size="small"
            :loading="queueingVolumeID === row.id"
            :disabled="Boolean(activeTask)"
            @click="queueCleanup(row)"
          >
            <el-icon><Brush /></el-icon>{{ row.ai_cleanup_status === 'done' ? '重新清理' : '开始清理' }}
          </el-button>
          <span v-else>-</span>
        </template>
      </el-table-column>
    </PagedTable>
  </el-card>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue'
import { ElMessage } from 'element-plus'
import {
  getApiErrorMessage,
  qualityApi,
  taskApi,
  volumeApi,
  type VolumeRecord,
} from '@/api'

interface CleanupPayload {
  volume_id?: string
  phase?: string
  chapter_start?: number
  chapter_end?: number
  next_chapter?: number
  rebuild_end_chapter?: number
  next_rebuild_chapter?: number
  total_chapters?: number
  scanned_chapters?: number
  candidate_sentences?: number
  changed_chapters?: number
  rewritten_sentences?: number
  deleted_sentences?: number
  skipped_sentences?: number
  long_review_passed?: boolean
  pause_reason?: string
}

interface CleanupTask {
  id: string
  task_type?: string
  status: string
  error_message?: string
  payload?: CleanupPayload
}

const props = defineProps<{ projectId: string }>()
const emit = defineEmits<{ completed: [] }>()
const volumes = ref<VolumeRecord[]>([])
const activeTask = ref<CleanupTask | null>(null)
const queueingVolumeID = ref('')
const resuming = ref(false)
let pollTimer: number | undefined
let volumeRefreshTimer: number | undefined
let pollFailures = 0
let disposed = false
let volumesLoaded = false

const completedCount = computed(() => volumes.value.filter(volume => volume.ai_cleanup_status === 'done').length)
const cleanupPercentage = computed(() => {
  const payload = activeTask.value?.payload || {}
  if (activeTask.value?.status === 'done' || payload.phase === 'done') return 100
  const total = Math.max(1, Number(payload.total_chapters) || 1)
  if (!payload.phase || payload.phase === 'rewrite') {
    return Math.min(55, Math.round((Number(payload.scanned_chapters || 0) / total) * 55))
  }
  if (payload.phase === 'rebuild') {
    const start = Number(payload.chapter_start || 1)
    const end = Math.max(start, Number(payload.rebuild_end_chapter || start))
    const next = Math.min(end + 1, Math.max(start, Number(payload.next_rebuild_chapter || start)))
    return Math.min(88, 55 + Math.round(((next - start) / (end - start + 1)) * 33))
  }
  if (payload.phase === 'long_review') return 92
  return 0
})

function cleanupStats(volume: VolumeRecord): CleanupPayload {
  return (volume.ai_cleanup_stats || {}) as CleanupPayload
}

function volumeChapterCount(volume: VolumeRecord) {
  return Math.max(0, volume.chapter_end - volume.chapter_start + 1)
}

function canQueue(volume: VolumeRecord) {
  return volume.ai_cleanup_ready && ['pending', 'done', 'failed', ''].includes(volume.ai_cleanup_status || '')
}

function cleanupStatusLabel(status: string) {
  const labels: Record<string, string> = {
    pending: '待清理', rewrite: '句级清理', rebuild: '状态重建', long_review: '卷级长审', paused: '已暂停', done: '已完成',
  }
  return labels[status] || status || '待清理'
}

function cleanupStatusType(status: string): 'success' | 'warning' | 'danger' | 'info' {
  if (status === 'done') return 'success'
  if (status === 'paused') return 'warning'
  if (status === 'failed') return 'danger'
  return 'info'
}

function taskStatusLabel(status: string) {
  if (status === 'pending') return '等待执行'
  if (status === 'paused') return '已暂停'
  return '正在处理'
}

function formatProgress() {
  const payload = activeTask.value?.payload || {}
  if (activeTask.value?.status === 'paused') return '已暂停'
  if (payload.phase === 'rebuild') return `重建 ${payload.next_rebuild_chapter || 0}/${payload.rebuild_end_chapter || 0}`
  if (payload.phase === 'long_review') return '卷级长审'
  return `扫描 ${payload.scanned_chapters || 0}/${payload.total_chapters || 0}`
}

async function loadVolumes() {
  const response = await volumeApi.list(props.projectId)
  const next = response.data.data || []
  if (volumesLoaded) {
    const previous = new Map(volumes.value.map(volume => [volume.id, volume.ai_cleanup_status]))
    if (next.some(volume => volume.ai_cleanup_status === 'done' && previous.get(volume.id) !== 'done')) {
      emit('completed')
    }
  }
  volumes.value = next
  volumesLoaded = true
}

function scheduleVolumeRefresh(delay = 10000) {
  if (disposed) return
  if (volumeRefreshTimer !== undefined) window.clearTimeout(volumeRefreshTimer)
  volumeRefreshTimer = window.setTimeout(async () => {
    try {
      await loadVolumes()
      if (!activeTask.value) await restoreEmbeddedCleanupTask()
    } finally {
      if (disposed) return
      const running = volumes.value.some(volume => ['rewrite', 'rebuild', 'long_review'].includes(volume.ai_cleanup_status))
      scheduleVolumeRefresh(running ? 2500 : 10000)
    }
  }, delay)
}

async function restoreActiveTask() {
  const response = await taskApi.list(props.projectId, { task_type: 'volume_ai_cleanup', page: 1, page_size: 10 })
  const tasks = (response.data.data || []) as CleanupTask[]
  activeTask.value = tasks.find(task => ['pending', 'running', 'paused'].includes(task.status)) || null
  if (!activeTask.value) await restoreEmbeddedCleanupTask()
  if (activeTask.value) schedulePoll(0)
}

function normalizeCleanupTask(task: any): CleanupTask {
  return {
    ...task,
    payload: task?.task_type === 'chapter_batch_generate' ? task?.payload?.volume_cleanup : task?.payload,
  }
}

async function restoreEmbeddedCleanupTask() {
  const volume = volumes.value.find(item =>
    ['rewrite', 'rebuild', 'long_review', 'paused'].includes(item.ai_cleanup_status) && item.ai_cleanup_task_id,
  )
  if (!volume?.ai_cleanup_task_id) return
  const response = await taskApi.get(volume.ai_cleanup_task_id)
  const task = normalizeCleanupTask(response.data.data)
  if (!['pending', 'running', 'paused'].includes(task.status) || task.payload?.volume_id !== volume.id ||
    task.payload?.phase === 'done') return
  activeTask.value = task
  schedulePoll(0)
}

async function queueCleanup(volume: VolumeRecord) {
  queueingVolumeID.value = volume.id
  try {
    const response = await qualityApi.queueVolumeCleanup(props.projectId, {
      volume_id: volume.id,
      force: volume.ai_cleanup_status === 'done',
    })
    if (response.status === 202) {
      activeTask.value = response.data.data
      pollFailures = 0
      ElMessage.success(`第${volume.volume_num}卷清理已进入任务队列`)
      schedulePoll(0)
    } else {
      await loadVolumes()
    }
  } catch (error: any) {
    if (error?.response?.status === 409) await restoreActiveTask()
    ElMessage.error(getApiErrorMessage(error, '卷末清理启动失败'))
  } finally {
    queueingVolumeID.value = ''
  }
}

async function resumeCleanup() {
  if (!activeTask.value) return
  resuming.value = true
  try {
    await taskApi.resume(activeTask.value.id)
    activeTask.value.status = 'pending'
    pollFailures = 0
    schedulePoll(0)
  } catch (error) {
    ElMessage.error(getApiErrorMessage(error, '卷末清理恢复失败'))
  } finally {
    resuming.value = false
  }
}

function schedulePoll(delay = 2500) {
  if (disposed) return
  if (pollTimer !== undefined) window.clearTimeout(pollTimer)
  pollTimer = window.setTimeout(pollTask, delay)
}

async function pollTask() {
  const taskID = activeTask.value?.id
  if (!taskID) return
  try {
    const response = await taskApi.get(taskID)
    const task = normalizeCleanupTask(response.data.data)
    activeTask.value = task
    pollFailures = 0
    await loadVolumes()
    if (task.payload?.phase !== 'done' && ['pending', 'running', 'paused'].includes(task.status)) {
      schedulePoll(task.status === 'paused' ? 5000 : 2500)
      return
    }
    activeTask.value = null
    emit('completed')
    if (task.status === 'done' || task.payload?.phase === 'done') ElMessage.success('卷末句级清理与卷级长审完成')
    else if (task.status === 'cancelled') ElMessage.warning('卷末清理任务已取消')
    else ElMessage.error(task.error_message || '卷末清理任务失败')
  } catch (error) {
    pollFailures++
    if (pollFailures === 5) ElMessage.warning(getApiErrorMessage(error, '卷末清理状态暂时不可用'))
    schedulePoll(pollFailures < 5 ? 5000 : 15000)
  }
}

onMounted(async () => {
  disposed = false
  try {
    await loadVolumes()
    await restoreActiveTask()
    scheduleVolumeRefresh()
  } catch (error) {
    ElMessage.error(getApiErrorMessage(error, '卷末清理状态加载失败'))
  }
})

onUnmounted(() => {
  disposed = true
  if (pollTimer !== undefined) window.clearTimeout(pollTimer)
  if (volumeRefreshTimer !== undefined) window.clearTimeout(volumeRefreshTimer)
})
</script>

<style scoped>
.cleanup-panel { margin-bottom: 20px; }
.panel-header, .header-status, .cleanup-progress { display: flex; align-items: center; gap: 10px; }
.panel-header { justify-content: space-between; }
.header-status { flex-wrap: wrap; }
.cleanup-progress { margin-bottom: 14px; }
.cleanup-progress :deep(.el-progress) { flex: 1; min-width: 0; }
.volume-title { margin-left: 8px; color: var(--nb-text-secondary); }
.stat-line {
  color: var(--nb-text-secondary);
  font-size: 12px;
  line-height: 1.45;
  overflow-wrap: anywhere;
  white-space: normal;
}
@media (max-width: 720px) {
  .panel-header { align-items: flex-start; flex-direction: column; }
  .cleanup-progress { align-items: stretch; flex-direction: column; }
}
</style>
