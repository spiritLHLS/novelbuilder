<template>
  <div class="workflow">
    <div class="page-header">
      <h1>工作流控制台</h1>
      <div>
        <el-button type="primary" @click="startWorkflow" :loading="starting" :disabled="!!currentRun">
          <el-icon><VideoPlay /></el-icon>启动工作流
        </el-button>
        <el-button v-if="currentRun?.status === 'running' && rollbackableSteps.length" type="warning" @click="showRollback">回滚</el-button>
        <el-button v-if="displayRun" @click="goDiff">快照对比</el-button>
      </div>
    </div>

    <!-- Current Run Status -->
    <el-card v-if="displayRun" shadow="hover" class="run-status">
      <el-row :gutter="20" align="middle">
        <el-col :span="4">
          <div class="stat-label">{{ currentRun ? '当前运行' : '最近运行' }}</div>
          <div class="stat-value">{{ displayRun.id?.substring(0, 8) }}</div>
        </el-col>
        <el-col :span="4">
          <div class="stat-label">阶段</div>
          <el-tag :type="phaseType(displayRun.current_step)" size="large">
            {{ phaseLabel(displayRun.current_step) }}
          </el-tag>
        </el-col>
        <el-col :span="4">
          <div class="stat-label">步骤数</div>
          <div class="stat-value">{{ displayRun.steps?.length || 0 }}</div>
        </el-col>
        <el-col :span="4">
          <div class="stat-label">审核模式</div>
          <el-tag :type="displayRun.strict_review ? 'danger' : 'success'" size="small">
            {{ displayRun.strict_review ? '严格审核' : '自动审核' }}
          </el-tag>
        </el-col>
        <el-col :span="8">
          <div class="stat-label">启动时间</div>
          <div class="stat-value">{{ formatDate(displayRun.created_at) }}</div>
        </el-col>
      </el-row>
    </el-card>

    <el-row :gutter="20" style="margin-top: 20px; row-gap: 20px;">
      <!-- Steps Timeline -->
      <el-col :xs="24" :md="14">
        <el-card shadow="hover">
          <template #header><span>工作流步骤</span></template>
          <div class="steps-container" v-if="steps.length">
            <el-timeline>
              <el-timeline-item
                v-for="step in pagedSteps" :key="step.id"
                :type="stepType(step.status)"
                :timestamp="formatDate(step.created_at)"
                placement="top"
                :hollow="step.status === 'pending'"
              >
                <el-card shadow="never" class="step-card" :class="step.status">
                  <div class="step-header">
                    <span class="step-name">{{ stepKeyLabel(step.step_key) }}</span>
                    <el-tag :type="stepType(step.status)" size="small">{{ stepLabel(step.status) }}</el-tag>
                  </div>
                  <p v-if="step.review_comment" class="step-desc">{{ step.review_comment }}</p>

                  <!-- Step Actions: navigate to the appropriate review page -->
                  <div class="step-actions" v-if="step.status === 'pending_review' || step.status === 'generated'">
                    <el-button size="small" type="primary" @click="goReview(step)">前往审核</el-button>
                  </div>
                </el-card>
              </el-timeline-item>
            </el-timeline>
            <TablePagination
              v-model:page="stepPage"
              v-model:page-size="stepPageSize"
              :total="steps.length"
              small
              compact
            />
          </div>
          <el-alert
            v-else-if="batchCompletion.completed"
            type="success"
            :closable="false"
            show-icon
            :title="`正文已通过任务队列完成：${batchCompletion.chapters} 章，${batchCompletion.words.toLocaleString()} 字`"
            description="该生成路径没有可展示的工作流步骤记录。"
          />
          <el-empty v-else description="暂无工作流步骤" />
        </el-card>
      </el-col>

      <!-- Snapshots & History -->
      <el-col :xs="24" :md="10">
        <!-- Workflow Rules -->
        <el-card shadow="hover">
          <template #header><span>工作流规则</span></template>
          <div class="rule-list">
            <div class="rule-item">
              <el-tag type="danger" size="small">WF_001</el-tag>
              <span>蓝图批准后才能生成章节</span>
            </div>
            <div class="rule-item">
              <el-tag type="danger" size="small">WF_002</el-tag>
              <span>前章需通过审核并完成结算</span>
            </div>
            <div class="rule-item">
              <el-tag type="danger" size="small">WF_003</el-tag>
              <span>卷级审核尚未通过</span>
            </div>
            <div class="rule-item">
              <el-tag type="warning" size="small">WF_004</el-tag>
              <span>当前状态不允许此操作</span>
            </div>
            <div class="rule-item">
              <el-tag type="warning" size="small">WF_005</el-tag>
              <span>未找到可回退快照</span>
            </div>
            <div class="rule-item">
              <el-tag type="info" size="small">WF_006</el-tag>
              <span>并发修改冲突，请刷新后核对</span>
            </div>
            <div class="rule-item">
              <el-tag type="info" size="small">WF_007</el-tag>
              <span>严格模式下需要人工逐章审核</span>
            </div>
            <div class="rule-item">
              <el-tag type="info" size="small">WF_010</el-tag>
              <span>逐卷规划范围已写完，可在互动构思中追加下一卷</span>
            </div>
          </div>
        </el-card>

        <!-- Run History -->
        <el-card shadow="hover" style="margin-top: 16px;">
          <template #header><span>历史运行</span></template>
          <PagedTable :data="history" size="small" empty-text="暂无工作流运行记录" pagination-small pagination-compact>
            <el-table-column label="ID" width="100">
              <template #default="{ row }">{{ row.id?.substring(0, 8) }}</template>
            </el-table-column>
            <el-table-column label="阶段">
              <template #default="{ row }">{{ phaseLabel(row.current_step) }}</template>
            </el-table-column>
            <el-table-column label="状态" width="90">
              <template #default="{ row }">{{ runStatusLabel(row.status) }}</template>
            </el-table-column>
            <el-table-column label="时间" width="160">
              <template #default="{ row }">{{ formatDate(row.created_at) }}</template>
            </el-table-column>
          </PagedTable>
        </el-card>
      </el-col>
    </el-row>

    <!-- Rollback Dialog -->
    <el-dialog v-model="showRollbackDialog" title="回滚操作" width="500px">
      <el-alert type="warning" :closable="false" show-icon style="margin-bottom: 16px;">
        回滚会将目标步骤恢复为待处理，并把后续步骤标记为需重检；不会删除章节正文或版本快照。
      </el-alert>
      <el-form label-position="top">
        <el-form-item label="回滚到步骤">
          <el-select v-model="rollbackTargetStep" style="width: 100%;">
            <el-option v-for="s in rollbackableSteps" :key="s.id" :label="stepKeyLabel(s.step_key)" :value="s.id" />
          </el-select>
        </el-form-item>
        <el-form-item label="回滚原因">
          <el-input v-model="rollbackReason" type="textarea" :rows="3" />
        </el-form-item>
      </el-form>
      <template #footer>
        <el-button @click="showRollbackDialog = false">取消</el-button>
        <el-button type="danger" @click="executeRollback" :loading="rollingBack">确认回滚</el-button>
      </template>
    </el-dialog>
  </div>
</template>

<script setup lang="ts">
import { computed, ref, onMounted, onUnmounted, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { ElMessage } from 'element-plus'
import { analyticsApi, getApiErrorMessage, taskApi, workflowApi } from '@/api'

const route = useRoute()
const router = useRouter()
const projectId = route.params.projectId as string

const currentRun = ref<any>(null)
const steps = ref<any[]>([])
const history = ref<any[]>([])
const stepPage = ref(1)
const stepPageSize = ref(10)
const batchCompletion = ref({ completed: false, chapters: 0, words: 0 })
const starting = ref(false)
const rollbackableSteps = computed(() => steps.value.filter((step) => Boolean(step.snapshot_ref)))
const displayRun = computed(() => currentRun.value || history.value[0] || null)
const pagedSteps = computed(() => {
  const start = (stepPage.value - 1) * stepPageSize.value
  return steps.value.slice(start, start + stepPageSize.value)
})

watch([steps, stepPageSize], () => {
  const maxPage = Math.max(1, Math.ceil(steps.value.length / stepPageSize.value))
  if (stepPage.value > maxPage) stepPage.value = maxPage
  if (stepPage.value < 1) stepPage.value = 1
})

const showRollbackDialog = ref(false)
const rollbackTargetStep = ref('')
const rollbackReason = ref('')
const rollingBack = ref(false)

let pollTimer: NodeJS.Timeout | null = null
let pollInFlight = false
let disposed = false

function phaseType(step: string) {
  const m: Record<string, string> = {
    blueprint: 'primary', chapter_generate: '', review: 'warning', completed: 'success',
  }
  return (m[step] || 'info') as any
}

function phaseLabel(step: string) {
  const m: Record<string, string> = {
    blueprint: '蓝图阶段', chapter_generate: '生成阶段', review: '审核阶段', completed: '已完成',
  }
  return m[step] || step || '-'
}

function runStatusLabel(status: string) {
  return ({ running: '运行中', completed: '已完成', failed: '失败', cancelled: '已取消' } as Record<string, string>)[status] || status || '-'
}

function stepKeyLabel(key: string) {
  const m: Record<string, string> = {
    blueprint: '整书蓝图',
    chapter_generate: '章节生成',
    review: '审核阶段',
  }
  if (m[key]) return m[key]
  // Handle chapter_N patterns
  const match = key?.match(/^chapter[_-]?(\d+)$/)
  if (match) return `第 ${match[1]} 章`
  return key || '-'
}

function stepType(status: string) {
  const m: Record<string, string> = {
    pending: 'info', generated: '', pending_review: 'warning', approved: 'success', rejected: 'danger',
    needs_recheck: 'warning', rolled_back: 'info',
  }
  return (m[status] || 'info') as any
}

function stepLabel(status: string) {
  const m: Record<string, string> = {
    pending: '等待中', generated: '已生成', pending_review: '待审核',
    approved: '已通过', rejected: '已驳回', needs_recheck: '需重检', rolled_back: '已回滚',
  }
  return m[status] || status
}

function formatDate(d: string) {
  return d ? new Date(d).toLocaleString('zh-CN') : '-'
}

// Navigate to the appropriate page to perform the review action for this step.
function goReview(step: any) {
  if (step.step_key === 'blueprint') {
    router.push({ name: 'blueprint', params: { projectId } })
  } else if (step.output_ref) {
    // For chapter steps, output_ref holds the chapter ID.
    router.push({ name: 'chapter-detail', params: { projectId, chapterId: step.output_ref } })
  } else {
    router.push({ name: 'chapters', params: { projectId } })
  }
}

onMounted(() => {
  disposed = false
  void Promise.all([fetchWorkflow(), fetchCompletionContext()])
  // Auto-refresh every 5 seconds to show real-time workflow progress
  pollTimer = setInterval(() => { void fetchWorkflow() }, 5000)
})

onUnmounted(() => {
  disposed = true
  if (pollTimer) {
    clearInterval(pollTimer)
    pollTimer = null
  }
})

async function fetchWorkflow() {
  if (disposed || pollInFlight) return
  pollInFlight = true
  try {
    const res = await workflowApi.getHistory(projectId)
    if (disposed) return
    const runs: any[] = res.data.data || []
	  history.value = runs
	  currentRun.value = runs.find((run) => run.status === 'running') || null
	  steps.value = (currentRun.value || runs[0])?.steps || []
  } catch (error) {
    if (!disposed) ElMessage.error(getApiErrorMessage(error, '加载工作流失败'))
  } finally {
    pollInFlight = false
  }
}

async function fetchCompletionContext() {
  try {
    const [analyticsRes, tasksRes] = await Promise.all([
      analyticsApi.get(projectId),
      taskApi.list(projectId, {
        task_type: 'chapter_batch_generate',
        status: 'done',
        page: 1,
        page_size: 10,
      }),
    ])
    if (disposed) return
    const analytics = analyticsRes.data?.data || {}
    const tasks = Array.isArray(tasksRes.data?.data) ? tasksRes.data.data : []
    const chapters = Number(analytics.total_chapters || 0)
    const approved = Number(analytics.approved_chapters || 0)
    batchCompletion.value = {
      completed: tasks.length > 0 && chapters > 0 && approved >= chapters,
      chapters,
      words: Number(analytics.total_words || 0),
    }
  } catch {
    if (!disposed) batchCompletion.value = { completed: false, chapters: 0, words: 0 }
  }
}

async function startWorkflow() {
  starting.value = true
  try {
    await workflowApi.start(projectId)
    ElMessage.success('工作流已启动')
    await Promise.all([fetchWorkflow(), fetchCompletionContext()])
  } catch (error) {
    ElMessage.error(getApiErrorMessage(error, '启动失败'))
  } finally {
    starting.value = false
  }
}

function showRollback() {
  rollbackTargetStep.value = ''
  rollbackReason.value = ''
  showRollbackDialog.value = true
}

function goDiff() {
  if (!displayRun.value?.id) return
  router.push({ name: 'workflow-diff', params: { runId: displayRun.value.id } })
}

async function executeRollback() {
  if (!rollbackTargetStep.value) { ElMessage.warning('请选择回滚目标'); return }
  if (!rollbackReason.value.trim()) { ElMessage.warning('请填写回滚原因'); return }
  rollingBack.value = true
  try {
    await workflowApi.rollback(currentRun.value.id, {
      target_step_id: rollbackTargetStep.value,
      reason: rollbackReason.value,
    })
    ElMessage.success('回滚完成')
    showRollbackDialog.value = false
    await fetchWorkflow()
  } catch (error) {
    ElMessage.error(getApiErrorMessage(error, '回滚失败'))
  } finally {
    rollingBack.value = false
  }
}
</script>

<style scoped>
.workflow { max-width: 1400px; margin: 0 auto; }
.page-header { display: flex; justify-content: space-between; align-items: center; margin-bottom: 24px; }
.page-header h1 { font-size: 24px; color: var(--nb-text-primary); }
.run-status { }
.stat-label { color: var(--nb-text-secondary); font-size: 13px; margin-bottom: 4px; }
.stat-value { color: var(--nb-text-primary); font-size: 16px; font-weight: 500; }
.steps-container { max-height: 70vh; overflow-y: auto; }
.step-card { background: transparent; }
.step-card.approved { border-left: 3px solid #67c23a; }
.step-card.rejected { border-left: 3px solid #f56c6c; }
.step-card.pending_review { border-left: 3px solid #e6a23c; }
.step-card.generated { border-left: 3px solid #409eff; }
.step-header { display: flex; justify-content: space-between; align-items: center; }
.step-name { color: var(--nb-text-primary); font-weight: 500; }
.step-desc { color: var(--nb-text-secondary); font-size: 13px; margin-top: 8px; }
.step-actions { margin-top: 12px; }
.rule-list { }
.rule-item { display: flex; align-items: center; gap: 8px; padding: 8px 0; border-bottom: 1px solid var(--nb-divider); color: var(--nb-text-secondary); font-size: 13px; }
</style>
