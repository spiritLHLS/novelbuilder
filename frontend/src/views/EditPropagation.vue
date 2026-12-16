<template>
  <div class="propagation-page">
    <div class="page-header">
      <h2>变更传播</h2>
      <p class="subtitle">修改角色、世界观、大纲等元素后，AI 自动分析影响范围并提供精准的章节修订计划</p>
    </div>

    <el-row :gutter="20" class="main-layout" style="row-gap: 20px;">
      <!-- LEFT: create change event + event history -->
      <el-col :xs="24" :md="8">
        <el-card class="panel">
          <template #header>
            <span>发起变更</span>
          </template>

          <el-form :model="changeForm" label-position="top" size="small">
            <el-form-item label="实体类型">
              <el-select v-model="changeForm.entity_type" placeholder="选择修改的元素类型" style="width:100%">
                <el-option label="角色" value="character" />
                <el-option label="世界观/世界圣经" value="world_bible" />
                <el-option label="大纲节点" value="outline" />
                <el-option label="伏笔" value="foreshadowing" />
                <el-option label="整书蓝图" value="blueprint" />
              </el-select>
            </el-form-item>

            <el-form-item label="实体 ID">
              <el-input
                v-model="changeForm.entity_id"
                placeholder="粘贴对应实体的 UUID"
              />
              <div class="hint">提示：在对应管理页面点击实体可复制其 ID</div>
            </el-form-item>

            <el-form-item label="变更摘要（必填）">
              <el-input
                v-model="changeForm.change_summary"
                type="textarea"
                :rows="3"
                placeholder="用一两句话描述改了什么，例如：将主角林晨的性格改为更内向、稳重，减少冲动行事的场景"
              />
            </el-form-item>

            <el-form-item label="旧内容（可选，变更前的简要描述）">
              <el-input
                v-model="changeForm.old_snapshot_str"
                type="textarea"
                :rows="2"
                placeholder="例如：林晨的性格是冲动热血，经常鲁莽行事"
              />
            </el-form-item>

            <el-form-item label="新内容（可选，变更后的简要描述）">
              <el-input
                v-model="changeForm.new_snapshot_str"
                type="textarea"
                :rows="2"
                placeholder="例如：林晨的性格变为内向稳重，遇事更加深思熟虑"
              />
            </el-form-item>

            <el-button
              type="primary"
              :loading="analyzing"
              :disabled="!changeForm.entity_type || !changeForm.entity_id || !changeForm.change_summary"
              style="width:100%"
              @click="submitChange"
            >
              {{ analyzing ? 'AI 正在分析影响…' : '提交变更 & 分析影响' }}
            </el-button>
            <el-button v-if="analyzing" style="margin:8px 0 0;width:100%" @click="analysisController?.abort()">取消分析</el-button>
          </el-form>
        </el-card>

        <!-- Change event history -->
        <el-card class="panel" style="margin-top:16px">
          <template #header>
            <span>变更历史</span>
            <el-button size="small" text @click="loadEvents" style="float:right">刷新</el-button>
          </template>

          <div v-if="events.length === 0" class="empty-state">暂无变更记录</div>
          <div v-else class="event-list">
            <div
              v-for="ev in events"
              :key="ev.id"
              class="event-item"
              :class="{ active: selectedEventId === ev.id }"
              @click="selectEvent(ev)"
            >
              <div class="event-type">
                <el-tag size="small" :type="entityTagType(ev.entity_type)">{{ entityLabel(ev.entity_type) }}</el-tag>
                <el-tag size="small" :type="statusTagType(ev.status)" style="margin-left:4px">{{ statusLabel(ev.status) }}</el-tag>
              </div>
              <div class="event-summary">{{ ev.change_summary }}</div>
              <div class="event-time">{{ formatTime(ev.created_at) }}</div>
            </div>
          </div>
        </el-card>
      </el-col>

      <!-- RIGHT: patch plan detail -->
      <el-col :xs="24" :md="16">
        <el-card v-if="!currentPlan" class="panel placeholder-panel">
          <div class="placeholder-text">
            <el-icon size="48"><Connection /></el-icon>
            <p>提交变更后，AI 将分析受影响的章节并生成修订计划</p>
            <p class="hint">或从左侧选择历史变更事件查看其计划</p>
          </div>
        </el-card>

        <el-card v-else class="panel">
          <template #header>
            <div class="plan-header">
              <span>修订计划</span>
              <div>
                <el-tag :type="planStatusType(currentPlan.status)">{{ planStatusLabel(currentPlan.status) }}</el-tag>
                <span class="plan-progress">{{ currentPlan.done_items }}/{{ currentPlan.total_items }}</span>
              </div>
            </div>
          </template>

          <div class="impact-summary">
            <el-icon><InfoFilled /></el-icon>
            <span>{{ currentPlan.impact_summary }}</span>
          </div>

          <div v-if="currentPlan.items && currentPlan.items.length === 0" class="empty-state">
            本次变更不影响任何已生成章节
          </div>

          <div v-else class="items-list">
            <div
              v-for="item in currentPlan.items"
              :key="item.id"
              class="patch-item"
              :class="item.status"
            >
              <div class="item-header">
                <div class="item-meta">
                  <el-tag size="small">{{ itemTypeLabel(item.item_type) }}</el-tag>
                  <span class="item-order">#{{ item.item_order }}</span>
                  <el-tag size="small" :type="itemStatusType(item.status)">{{ itemStatusLabel(item.status) }}</el-tag>
                </div>
                <div class="item-actions">
                  <template v-if="item.status === 'pending'">
                    <el-button size="small" type="success" :disabled="mutating" @click="approveItem(item)">批准</el-button>
                    <el-button size="small" :disabled="mutating" @click="skipItem(item)">跳过</el-button>
                  </template>
                  <template v-else-if="item.status === 'approved'">
                    <el-button
                      size="small"
                      type="primary"
                      :loading="executingItemId === item.id"
                      :disabled="mutating"
                      @click="executeItem(item)"
                    >
                      {{ executingItemId === item.id ? '修改中…' : '执行修改' }}
                    </el-button>
                    <el-button size="small" :disabled="mutating" @click="skipItem(item)">跳过</el-button>
                  </template>
                  <template v-else-if="item.status === 'skipped' || item.status === 'failed'">
                    <el-button size="small" text :disabled="mutating" @click="resetItem(item)">重置</el-button>
                  </template>
                </div>
              </div>

              <div class="item-body">
                <div class="impact-desc">
                  <strong>影响原因：</strong>{{ item.impact_description }}
                </div>
                <div class="patch-instruction">
                  <strong>修改指令：</strong>{{ item.patch_instruction }}
                </div>
              </div>

              <div v-if="item.status === 'done' && item.result_snapshot" class="item-result">
                <el-icon><Check /></el-icon> 修改完成（预览：{{ resultPreview(item.result_snapshot) }}）
              </div>
            </div>
          </div>

          <div class="plan-actions" v-if="currentPlan.items && currentPlan.items.length > 0">
            <el-button
              type="primary"
              :disabled="!hasPendingItems || mutating"
              :loading="approving"
              @click="approveAll"
            >全部批准</el-button>
            <el-button
              type="success"
              :loading="executing"
              :disabled="!hasApprovedItems || mutating"
              @click="executeAll"
            >执行所有已批准项</el-button>
            <el-button v-if="executing || executingItemId" :disabled="stopRequested" @click="stopExecution">停止修改</el-button>
            <el-button @click="loadPlan(currentPlan.id)">刷新状态</el-button>
          </div>
        </el-card>
      </el-col>
    </el-row>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, onBeforeUnmount } from 'vue'
import { useRoute } from 'vue-router'
import { ElMessage } from 'element-plus'
import { Connection, InfoFilled, Check } from '@element-plus/icons-vue'
import { getApiErrorMessage, propagationApi } from '@/api/index'

const route = useRoute()
const projectId = computed(() => route.params.projectId as string)

// ── form state ────────────────────────────────────────────────────────────────
const changeForm = ref({
  entity_type: '',
  entity_id: '',
  change_summary: '',
  old_snapshot_str: '',
  new_snapshot_str: '',
})

const analyzing = ref(false)
const approving = ref(false)
const executing = ref(false)
const executingItemId = ref<string | null>(null)
const reviewing = ref(false)
const stopRequested = ref(false)
const mutating = computed(() => reviewing.value || approving.value || executing.value || executingItemId.value !== null)
let analysisController: AbortController | null = null
let executionController: AbortController | null = null
let disposed = false
let planLoadVersion = 0
let eventLoadVersion = 0

onBeforeUnmount(() => {
  disposed = true
  planLoadVersion++
  analysisController?.abort()
  stopRequested.value = true
  executionController?.abort()
})

// ── events + plan ─────────────────────────────────────────────────────────────
interface ChangeEvent {
  id: string
  plan_id?: string
  entity_type: string
  entity_id: string
  change_summary: string
  status: string
  created_at: string
}

interface PatchItem {
  id: string
  plan_id: string
  item_type: string
  item_id: string
  item_order: number
  impact_description: string
  patch_instruction: string
  status: string
  result_snapshot: Record<string, string> | null
}

interface PatchPlan {
  id: string
  change_event_id: string
  impact_summary: string
  total_items: number
  done_items: number
  status: string
  items: PatchItem[]
}

const events = ref<ChangeEvent[]>([])
const selectedEventId = ref<string | null>(null)
const currentPlan = ref<PatchPlan | null>(null)

onMounted(() => loadEvents())

async function loadEvents() {
  const requestVersion = ++eventLoadVersion
  try {
    const resp = await propagationApi.listChangeEvents(projectId.value)
    if (!disposed && requestVersion === eventLoadVersion) events.value = resp.data.data ?? []
  } catch (error) {
    if (!disposed) ElMessage.error(getApiErrorMessage(error, '加载变更历史失败'))
  }
}

async function selectEvent(ev: ChangeEvent) {
  selectedEventId.value = ev.id
  currentPlan.value = null
  planLoadVersion++
  if (ev.plan_id) {
    await loadPlan(ev.plan_id)
  } else {
    ElMessage.info('该变更尚未生成修订计划')
  }
}

async function submitChange() {
  if (analyzing.value) return
  analyzing.value = true
  const controller = new AbortController()
  analysisController = controller
  const submitted = { ...changeForm.value }
  const selectionVersion = planLoadVersion
  try {
    const resp = await propagationApi.createChangeEvent(projectId.value, {
      entity_type: submitted.entity_type,
      entity_id: submitted.entity_id,
      change_summary: submitted.change_summary,
      old_snapshot: submitted.old_snapshot_str.trim() || undefined,
      new_snapshot: submitted.new_snapshot_str.trim() || undefined,
    }, controller.signal)
    if (disposed) return
    const plan: PatchPlan = resp.data.data
    if (selectionVersion === planLoadVersion) {
      selectedEventId.value = plan.change_event_id
      currentPlan.value = plan
      planLoadVersion++
    }
    ElMessage.success(`分析完成：${plan.impact_summary}`)
    if (JSON.stringify(changeForm.value) === JSON.stringify(submitted)) {
      changeForm.value = { entity_type: '', entity_id: '', change_summary: '', old_snapshot_str: '', new_snapshot_str: '' }
    }
  } catch (error: unknown) {
    if (!disposed) {
      if (controller.signal.aborted) ElMessage.info('已请求取消分析')
      else ElMessage.error(getApiErrorMessage(error, '分析失败'))
    }
  } finally {
    analysisController = null
    analyzing.value = false
    if (!disposed) await loadEvents()
  }
}

async function loadPlan(planId: string) {
  const requestVersion = ++planLoadVersion
  try {
    const resp = await propagationApi.getPatchPlan(planId)
    if (!disposed && requestVersion === planLoadVersion) currentPlan.value = resp.data.data
  } catch (error) {
    if (!disposed && requestVersion === planLoadVersion) ElMessage.error(getApiErrorMessage(error, '加载计划失败'))
  }
}

async function refreshAfterMutation(planId: string) {
  if (disposed) return
  if (currentPlan.value?.id === planId) await loadPlan(planId)
  await loadEvents()
}

// Item, plan counters and event status always come from the same committed
// backend state. Failed requests must not invent a local terminal status.
async function reviewItem(item: PatchItem, status: 'approved' | 'skipped' | 'pending') {
  if (mutating.value) return
  reviewing.value = true
  try {
    await propagationApi.updateItemStatus(item.id, status)
  } catch (error) {
    if (!disposed) ElMessage.error(getApiErrorMessage(error, '更新修订项失败'))
  } finally {
    await refreshAfterMutation(item.plan_id)
    reviewing.value = false
  }
}

const approveItem = (item: PatchItem) => reviewItem(item, 'approved')
const skipItem = (item: PatchItem) => reviewItem(item, 'skipped')
const resetItem = (item: PatchItem) => reviewItem(item, 'pending')

function stopExecution() {
  stopRequested.value = true
  executionController?.abort()
}

async function executeItem(item: PatchItem) {
  if (mutating.value) return
  stopRequested.value = false
  const controller = new AbortController()
  executionController = controller
  executingItemId.value = item.id
  item.status = 'executing'
  try {
    await propagationApi.executeItem(item.id, controller.signal)
    if (!disposed) ElMessage.success('章节修改完成')
  } catch (error: unknown) {
    if (!disposed && !controller.signal.aborted) ElMessage.error(getApiErrorMessage(error, '执行失败'))
  } finally {
    await refreshAfterMutation(item.plan_id)
    executingItemId.value = null
    executionController = null
  }
}

const hasPendingItems = computed(() =>
  currentPlan.value?.items?.some(i => i.status === 'pending') ?? false)

const hasApprovedItems = computed(() =>
  currentPlan.value?.items?.some(i => i.status === 'approved') ?? false)

async function approveAll() {
  if (!currentPlan.value || mutating.value) return
  const planId = currentPlan.value.id
  approving.value = true
  try {
    const response = await propagationApi.updatePlanItemsStatus(planId, 'pending', 'approved')
    if (!disposed) ElMessage.success(`已批准 ${Number(response.data.updated) || 0} 项`)
  } catch (error) {
    if (!disposed) ElMessage.error(getApiErrorMessage(error, '批量批准失败'))
  } finally {
    await refreshAfterMutation(planId)
    approving.value = false
  }
}

async function executeAll() {
  if (!currentPlan.value || mutating.value) return
  const planId = currentPlan.value.id
  const approved = currentPlan.value.items.filter(i => i.status === 'approved')
  const controller = new AbortController()
  executionController = controller
  stopRequested.value = false
  executing.value = true
  let failed = 0
  try {
    for (const item of approved) {
      if (disposed || stopRequested.value) break
      executingItemId.value = item.id
      item.status = 'executing'
      try {
        await propagationApi.executeItem(item.id, controller.signal)
      } catch (error) {
        if (controller.signal.aborted) break
        failed++
        if (!disposed) ElMessage.error(`第 ${item.item_order} 项：${getApiErrorMessage(error, '执行失败，已跳过')}`)
      }
    }
    if (!disposed) {
      if (stopRequested.value) ElMessage.info('已停止后续修改，正在刷新实际状态')
      else if (failed > 0) ElMessage.warning(`批量执行完成，${failed} 项失败`)
      else ElMessage.success('批量执行完成')
    }
  } finally {
    await refreshAfterMutation(planId)
    executingItemId.value = null
    executing.value = false
    executionController = null
  }
}

// ── helpers ───────────────────────────────────────────────────────────────────
function entityLabel(t: string) {
  return { character: '角色', world_bible: '世界观', outline: '大纲', foreshadowing: '伏笔', blueprint: '蓝图' }[t] ?? t
}
function entityTagType(t: string) {
  return { character: 'success', world_bible: 'info', outline: 'warning', foreshadowing: 'danger', blueprint: '' }[t] ?? ''
}
function statusLabel(s: string) {
  return { pending: '待分析', analyzed: '已分析', patching: '修改中', done: '完成', failed: '分析失败', cancelled: '已取消' }[s] ?? s
}
function statusTagType(s: string) {
  return { pending: 'info', analyzed: 'warning', patching: 'warning', done: 'success', failed: 'danger', cancelled: 'danger' }[s] ?? ''
}
function planStatusLabel(s: string) {
  return { ready: '待执行', executing: '执行中', done: '已完成', cancelled: '已取消' }[s] ?? s
}
function planStatusType(s: string) {
  return { ready: 'warning', executing: 'info', done: 'success', failed: 'danger', cancelled: 'danger' }[s] ?? ''
}
function itemTypeLabel(t: string) {
  return { chapter: '章节', outline: '大纲', foreshadowing: '伏笔' }[t] ?? t
}
function itemStatusLabel(s: string) {
  return { pending: '待审', approved: '已批准', executing: '执行中', done: '完成', skipped: '已跳过', failed: '失败' }[s] ?? s
}
function itemStatusType(s: string) {
  return { pending: 'info', approved: 'warning', executing: '', done: 'success', skipped: 'info', failed: 'danger' }[s] ?? ''
}
function formatTime(t: string) {
  return new Date(t).toLocaleString('zh-CN', { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' })
}
function resultPreview(snap: Record<string, string> | null) {
  if (!snap) return ''
  return snap.preview ?? ''
}
</script>

<style scoped>
.propagation-page {
  padding: 0;
  color: var(--nb-text-primary);
}

.page-header {
  margin-bottom: 20px;
}

.page-header h2 {
  font-size: 1.4rem;
  margin-bottom: 4px;
}

.subtitle {
  color: var(--nb-text-secondary);
  font-size: 0.85rem;
}

.hint {
  color: var(--nb-text-muted);
  font-size: 0.78rem;
  margin-top: 2px;
}

.panel {
  background: var(--nb-card-bg);
  border: 1px solid var(--nb-card-border);
}

.main-layout {
  align-items: flex-start;
}

.empty-state {
  color: var(--nb-text-muted);
  text-align: center;
  padding: 20px;
}

.event-list {
  max-height: 400px;
  overflow-y: auto;
}

.event-item {
  padding: 10px;
  border-radius: 2px;
  cursor: pointer;
  border: 1px solid transparent;
  margin-bottom: 8px;
  transition: background 0.2s;
}

.event-item:hover {
  background: var(--nb-table-header-bg);
}

.event-item.active {
  border-color: var(--nb-accent);
  background: var(--nb-tag-bg);
}

.event-type {
  margin-bottom: 4px;
}

.event-summary {
  font-size: 0.85rem;
  color: var(--nb-text-primary);
  margin-bottom: 4px;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.event-time {
  font-size: 0.75rem;
  color: var(--nb-text-muted);
}

.placeholder-panel {
  min-height: 400px;
  display: flex;
  align-items: center;
  justify-content: center;
}

.placeholder-text {
  text-align: center;
  color: var(--nb-text-muted);
  padding: 40px;
}

.placeholder-text p {
  margin: 8px 0;
}

.plan-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
}

.plan-progress {
  margin-left: 8px;
  font-size: 0.85rem;
  color: var(--nb-text-secondary);
}

.impact-summary {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 10px 12px;
  background: var(--nb-accent-soft);
  border-radius: 2px;
  margin-bottom: 16px;
  font-size: 0.88rem;
  color: var(--nb-text-primary);
}

.items-list {
  display: flex;
  flex-direction: column;
  gap: 12px;
  max-height: 520px;
  overflow-y: auto;
}

.patch-item {
  border: 1px solid var(--nb-divider);
  border-radius: 2px;
  padding: 12px;
  transition: border-color 0.2s;
}

.patch-item.approved { border-color: #e6a23c44; }
.patch-item.executing { border-color: #409eff66; }
.patch-item.done { border-color: #67c23a44; }
.patch-item.skipped { opacity: 0.5; }
.patch-item.failed { border-color: #f56c6c44; }

.item-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: 8px;
}

.item-meta {
  display: flex;
  align-items: center;
  gap: 6px;
}

.item-order {
  font-size: 0.8rem;
  color: var(--nb-text-muted);
}

.item-body {
  font-size: 0.83rem;
  color: var(--nb-text-secondary);
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.impact-desc, .patch-instruction {
  line-height: 1.5;
}

.item-result {
  margin-top: 8px;
  font-size: 0.8rem;
  color: var(--nb-success);
  display: flex;
  align-items: center;
  gap: 4px;
}

.plan-actions {
  margin-top: 16px;
  padding-top: 12px;
  border-top: 1px solid var(--nb-divider);
  display: flex;
  gap: 8px;
}
</style>
