<template>
  <div class="generation-settings" v-loading="loading">
    <header class="settings-toolbar">
      <div class="title-block">
        <h1>项目高级配置</h1>
        <span class="revision">R{{ form?.revision ?? 0 }}</span>
        <span v-if="dirty" class="dirty-mark">未保存</span>
      </div>
      <div class="toolbar-actions">
        <el-tooltip content="恢复最佳默认值" placement="bottom">
          <el-button :icon="RefreshLeft" :disabled="!form || saving" @click="resetDefaults">恢复默认</el-button>
        </el-tooltip>
        <el-button type="primary" :icon="Check" :loading="saving" :disabled="!dirty" @click="save">
          保存配置
        </el-button>
      </div>
    </header>

    <el-tabs v-if="form" v-model="activeTab" class="settings-tabs">
      <el-tab-pane label="终稿质量" name="quality">
        <section class="parameter-sheet" aria-label="终稿质量参数">
          <div class="sheet-head">
            <span>参数</span><span>当前值</span><span>最佳默认</span>
          </div>
          <div v-for="item in qualityFields" :key="item.key" class="parameter-row">
            <div class="parameter-name">
              <strong>{{ item.label }}</strong>
              <small>{{ item.scope }}</small>
            </div>
            <el-input-number
              :model-value="form.quality[item.key]"
              :min="1"
              :max="10"
              controls-position="right"
              @update:model-value="updateQualityValue(item.key, $event)"
            />
            <span class="default-value">{{ defaults?.quality[item.key] }}</span>
          </div>
        </section>
      </el-tab-pane>

      <el-tab-pane label="恢复与边界" name="recovery">
        <section class="parameter-sheet" aria-label="恢复与边界参数">
          <div class="sheet-head">
            <span>参数</span><span>当前值</span><span>最佳默认</span>
          </div>
          <div v-for="item in recoveryFields" :key="item.key" class="parameter-row">
            <div class="parameter-name">
              <strong>{{ item.label }}</strong>
              <small>{{ item.scope }}</small>
            </div>
            <div class="number-with-unit">
              <el-input-number
                :model-value="form.recovery[item.key]"
                :min="item.min"
                :max="item.max"
                :step="item.step"
                controls-position="right"
                @update:model-value="updateRecoveryValue(item.key, $event)"
              />
              <span>{{ item.unit }}</span>
            </div>
            <span class="default-value">{{ defaults?.recovery[item.key] }}{{ item.unit }}</span>
          </div>
        </section>
      </el-tab-pane>

      <el-tab-pane label="Token 与推理" name="tasks">
        <div class="task-filterbar">
          <el-select v-model="taskGroup" aria-label="任务分组" class="group-select">
            <el-option label="全部任务" value="all" />
            <el-option v-for="group in taskGroups" :key="group.value" :label="group.label" :value="group.value" />
          </el-select>
          <el-input v-model="taskSearch" :prefix-icon="Search" clearable placeholder="筛选任务" />
          <span class="task-count">{{ filteredTasks.length }} / {{ tasks.length }}</span>
        </div>
        <PagedTable :data="filteredTasks" :reset-key="`${taskGroup}:${taskSearch}`" row-key="key" class="task-policy-table" height="calc(100vh - 286px)">
          <el-table-column prop="label" label="任务" min-width="210">
            <template #default="{ row }">
              <div class="task-name">
                <strong>{{ row.label }}</strong>
                <code>{{ row.key }}</code>
              </div>
            </template>
          </el-table-column>
          <el-table-column label="Token 预算" min-width="285">
            <template #default="{ row }">
              <div class="budget-control">
                <el-switch
                  v-model="tokenOverrideEnabled[row.key]"
                  inline-prompt
                  active-text="自定"
                  inactive-text="自动"
                  @change="toggleTokenOverride(row, Boolean($event))"
                />
                <el-input-number
                  v-if="tokenOverrideEnabled[row.key]"
                  :model-value="form.task_policies[row.key].max_tokens"
                  :min="256"
                  :max="1000000"
                  :step="256"
                  controls-position="right"
                  @update:model-value="updateTaskTokenValue(row.key, $event)"
                />
                <span v-else class="automatic-budget">自动预算</span>
              </div>
            </template>
          </el-table-column>
          <el-table-column label="推理深度" width="165">
            <template #default="{ row }">
              <el-select v-model="form.task_policies[row.key].reasoning_effort">
                <el-option v-for="option in reasoningOptions" :key="option.value" :label="option.label" :value="option.value" />
              </el-select>
            </template>
          </el-table-column>
        </PagedTable>
      </el-tab-pane>
    </el-tabs>
  </div>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { onBeforeRouteLeave, onBeforeRouteUpdate, useRoute } from 'vue-router'
import { Check, RefreshLeft, Search } from '@element-plus/icons-vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import {
  cloneGenerationSettings,
  getApiErrorMessage,
  projectApi,
  type ProjectGenerationSettings,
  type ReasoningEffort,
} from '@/api'

type QualityKey = keyof ProjectGenerationSettings['quality']
type RecoveryKey = keyof ProjectGenerationSettings['recovery']
type TaskGroup = 'blueprint' | 'chapter' | 'review' | 'memory' | 'tools'
interface TaskDescriptor { key: string; label: string; group: TaskGroup; suggested: number }

const route = useRoute()
const projectId = computed(() => String(route.params.projectId || ''))
const loading = ref(false)
const saving = ref(false)
const activeTab = ref('quality')
const taskGroup = ref<'all' | TaskGroup>('all')
const taskSearch = ref('')
const form = ref<ProjectGenerationSettings | null>(null)
const defaults = ref<ProjectGenerationSettings | null>(null)
const tokenOverrideEnabled = ref<Record<string, boolean>>({})
const savedSnapshot = ref('')
let loadRequest = 0
let saveRequest = 0
let mounted = true

const qualityFields: Array<{ key: QualityKey; label: string; scope: string }> = [
  { key: 'chapter_final_attempts', label: '章节终稿总尝试次数', scope: '含初稿；实际取此值与模型双序列预算的较小值' },
  { key: 'reviewer_contract_attempts', label: '审查格式恢复轮次', scope: '单角色 JSON 合同' },
  { key: 'volume_cleanup_attempts', label: '卷末句级清理总轮次', scope: '每批候选句的验证重试与语义收敛共用预算；默认 3' },
]

const recoveryFields: Array<{ key: RecoveryKey; label: string; scope: string; min: number; max: number; step: number; unit: string }> = [
  { key: 'segment_continuity_attempts', label: '分段连续性轮次', scope: '事件承接与里程碑补全', min: 1, max: 10, step: 1, unit: '次' },
  { key: 'segment_adjustment_attempts', label: '长度修订轮次', scope: '章节与分段的压缩、补足与段末边界', min: 1, max: 10, step: 1, unit: '次' },
  { key: 'state_settlement_attempts', label: '状态结算轮次', scope: '角色、资源与伏笔状态', min: 1, max: 10, step: 1, unit: '次' },
  { key: 'foreshadowing_attempts', label: '伏笔抽取轮次', scope: '自动伏笔识别与结构恢复', min: 1, max: 10, step: 1, unit: '次' },
  { key: 'structured_timeout_seconds', label: '结构化单次超时', scope: '状态与伏笔单次远程调用', min: 30, max: 1800, step: 30, unit: '秒' },
]

const taskGroups: Array<{ value: TaskGroup; label: string }> = [
  { value: 'blueprint', label: '蓝图规划' },
  { value: 'chapter', label: '章节正文' },
  { value: 'review', label: '审查终稿' },
  { value: 'memory', label: '记忆状态' },
  { value: 'tools', label: '辅助智能体' },
]

const tasks: TaskDescriptor[] = [
  { key: 'blueprint_generation', label: '整书蓝图生成', group: 'blueprint', suggested: 16384 },
  { key: 'blueprint_generation_repair', label: '蓝图合同修复', group: 'blueprint', suggested: 16384 },
  { key: 'blueprint_context_map', label: '参考上下文映射', group: 'blueprint', suggested: 8192 },
  { key: 'blueprint_context_reduce', label: '参考上下文归并', group: 'blueprint', suggested: 8192 },
  { key: 'blueprint_architecture_core', label: '故事核心', group: 'blueprint', suggested: 8192 },
  { key: 'blueprint_architecture_world', label: '世界架构', group: 'blueprint', suggested: 8192 },
  { key: 'blueprint_architecture_characters', label: '角色架构', group: 'blueprint', suggested: 8192 },
  { key: 'blueprint_architecture_timeline', label: '时间线架构', group: 'blueprint', suggested: 12288 },
  { key: 'blueprint_architecture_foreshadowing', label: '伏笔架构', group: 'blueprint', suggested: 8192 },
  { key: 'blueprint_volume_batch_generation', label: '卷规划批次', group: 'blueprint', suggested: 12288 },
  { key: 'blueprint_volume_reduce', label: '卷规划归并', group: 'blueprint', suggested: 12288 },
  { key: 'blueprint_hierarchy_synthesis', label: '层级蓝图合成', group: 'blueprint', suggested: 12288 },
  { key: 'blueprint_hierarchy_validation', label: '层级蓝图校验', group: 'blueprint', suggested: 8192 },
  { key: 'chapter_outline_generation', label: '章节细纲生成', group: 'chapter', suggested: 12288 },
  { key: 'chapter_generation', label: '章节正文生成', group: 'chapter', suggested: 65536 },
  { key: 'chapter_regeneration', label: '章节完整重生成', group: 'chapter', suggested: 65536 },
  { key: 'chapter_segment_generation', label: '正文中间分段', group: 'chapter', suggested: 8192 },
  { key: 'chapter_segment_final', label: '正文末段', group: 'chapter', suggested: 4096 },
  { key: 'chapter_segment_revision', label: '分段定向修订', group: 'chapter', suggested: 8192 },
  { key: 'chapter_style_revision', label: '章节文风修订', group: 'chapter', suggested: 32768 },
  { key: 'chapter_length_adjustment', label: '章节长度修订', group: 'chapter', suggested: 32768 },
  { key: 'review_chain', label: '章节短期审查', group: 'review', suggested: 4096 },
  { key: 'independent_evaluation', label: '独立验收评估', group: 'review', suggested: 6144 },
  { key: 'long_term_review', label: '卷级与全局审查', group: 'review', suggested: 16384 },
  { key: 'volume_ai_cleanup', label: '卷末 AI 痕迹清理', group: 'review', suggested: 4096 },
  { key: 'chapter_fingerprint_revision', label: '句级指纹修订', group: 'review', suggested: 4096 },
  { key: 'state_settlement', label: '章节状态结算', group: 'memory', suggested: 8192 },
  { key: 'foreshadowing_extraction', label: '自动伏笔抽取', group: 'memory', suggested: 4096 },
  { key: 'foreshadowing_assignment', label: '伏笔章节分配', group: 'memory', suggested: 4096 },
  { key: 'summarization', label: '章节与会话摘要', group: 'memory', suggested: 2048 },
  { key: 'agent_review', label: '智能体评审', group: 'tools', suggested: 4096 },
  { key: 'impact_analysis', label: '变更影响分析', group: 'tools', suggested: 4096 },
  { key: 'propagation_patch', label: '变更传播补丁', group: 'tools', suggested: 4096 },
  { key: 'prompt_rule_optimize', label: '提示规则优化', group: 'tools', suggested: 4096 },
  { key: 'radar_scan', label: '市场雷达分析', group: 'tools', suggested: 4096 },
  { key: 'reference_deep_analysis', label: '参考书深度分析', group: 'tools', suggested: 16384 },
  { key: 'chapter_import_reverse_engineer', label: '章节导入逆向分析', group: 'tools', suggested: 8192 },
]

const reasoningOptions: Array<{ value: ReasoningEffort; label: string }> = [
  { value: 'inherit', label: '继承模型档案' },
  { value: 'auto', label: '最佳自动' },
  { value: 'none', label: '关闭' },
  { value: 'low', label: '低' },
  { value: 'medium', label: '中' },
  { value: 'high', label: '高' },
  { value: 'xhigh', label: '超高' },
  { value: 'max', label: '最高' },
]

const dirty = computed(() => Boolean(form.value) && JSON.stringify(form.value) !== savedSnapshot.value)
const filteredTasks = computed(() => {
  const needle = taskSearch.value.trim().toLowerCase()
  return tasks.filter((task) => {
    if (taskGroup.value !== 'all' && task.group !== taskGroup.value) return false
    return !needle || task.label.toLowerCase().includes(needle) || task.key.includes(needle)
  })
})

onMounted(load)

async function load() {
  const requestedProjectId = projectId.value
  if (!requestedProjectId) return
  const request = ++loadRequest
  loading.value = true
  try {
    const response = await projectApi.getGenerationSettings(requestedProjectId)
    if (!mounted || request !== loadRequest || requestedProjectId !== projectId.value) return
    defaults.value = normalizeSettings(response.data.defaults)
    form.value = normalizeSettings(response.data.data, defaults.value)
    syncTokenOverrides(form.value)
    savedSnapshot.value = JSON.stringify(form.value)
  } catch (error) {
    if (mounted && request === loadRequest && requestedProjectId === projectId.value) {
      ElMessage.error(getApiErrorMessage(error, '加载高级配置失败'))
    }
  } finally {
    if (request === loadRequest) loading.value = false
  }
}

function resetDefaults() {
  if (!form.value || !defaults.value) return
  const revision = form.value.revision
  form.value = cloneGenerationSettings(defaults.value)
  form.value.revision = revision
  syncTokenOverrides(form.value)
}

function toggleTokenOverride(task: TaskDescriptor, enabled: boolean) {
  if (!form.value) return
  form.value.task_policies[task.key].max_tokens = enabled ? task.suggested : 0
}

function updateQualityValue(key: QualityKey, value: number | null) {
  if (!form.value || value == null || !Number.isFinite(value)) return
  form.value.quality[key] = value
}

function updateRecoveryValue(key: RecoveryKey, value: number | null) {
  if (!form.value || value == null || !Number.isFinite(value)) return
  form.value.recovery[key] = value
}

function updateTaskTokenValue(key: string, value: number | null) {
  if (!form.value || value == null || !Number.isFinite(value)) return
  const policy = form.value.task_policies[key]
  if (policy) policy.max_tokens = value
}

function normalizeSettings(
  settings: ProjectGenerationSettings,
  fallback?: ProjectGenerationSettings,
): ProjectGenerationSettings {
  const normalized = cloneGenerationSettings(settings)
  normalized.task_policies ||= {}
  for (const task of tasks) {
    const policy = normalized.task_policies[task.key]
    const fallbackPolicy = fallback?.task_policies[task.key]
    normalized.task_policies[task.key] = {
      max_tokens: Number.isFinite(policy?.max_tokens)
        ? policy.max_tokens
        : fallbackPolicy?.max_tokens ?? 0,
      reasoning_effort: reasoningOptions.some((option) => option.value === policy?.reasoning_effort)
        ? policy.reasoning_effort
        : fallbackPolicy?.reasoning_effort ?? 'inherit',
    }
  }
  return normalized
}

function syncTokenOverrides(settings: ProjectGenerationSettings) {
  tokenOverrideEnabled.value = Object.fromEntries(
    tasks.map((task) => [task.key, settings.task_policies[task.key].max_tokens > 0]),
  )
}

async function save() {
  if (!form.value || !projectId.value || !dirty.value) return
  const requestedProjectId = projectId.value
  const request = ++saveRequest
  saving.value = true
  try {
    const response = await projectApi.updateGenerationSettings(requestedProjectId, form.value)
    if (!mounted || request !== saveRequest || requestedProjectId !== projectId.value) return
    form.value = normalizeSettings(response.data.data, defaults.value ?? undefined)
    syncTokenOverrides(form.value)
    if (defaults.value) defaults.value.revision = form.value.revision
    savedSnapshot.value = JSON.stringify(form.value)
    ElMessage.success('项目高级配置已保存')
  } catch (error) {
    if (!mounted || request !== saveRequest || requestedProjectId !== projectId.value) return
    ElMessage.error(getApiErrorMessage(error, '保存高级配置失败'))
    const status = (error as { response?: { status?: number } })?.response?.status
    if (status === 409) await load()
  } finally {
    if (request === saveRequest) saving.value = false
  }
}

async function confirmDiscardChanges() {
  if (!dirty.value || saving.value) return true
  try {
    await ElMessageBox.confirm('当前高级配置尚未保存。', '离开配置页', {
      confirmButtonText: '离开', cancelButtonText: '继续编辑', type: 'warning',
    })
    return true
  } catch {
    return false
  }
}

onBeforeRouteLeave(confirmDiscardChanges)
onBeforeRouteUpdate(async (to) => {
  if (String(to.params.projectId || '') === projectId.value) return true
  return confirmDiscardChanges()
})

onBeforeUnmount(() => {
  mounted = false
  loadRequest++
  saveRequest++
})
</script>

<style scoped>
.generation-settings { min-width: 0; min-height: calc(100vh - 116px); }
.settings-toolbar {
  min-height: 44px; display: flex; align-items: center; justify-content: space-between; gap: 12px;
  margin: -14px -16px 0; padding: 6px 12px 6px 16px;
  border-bottom: 1px solid var(--nb-border-strong); background: var(--nb-toolbar-bg);
}
.title-block, .toolbar-actions, .budget-control, .number-with-unit { display: flex; align-items: center; gap: 8px; }
.title-block h1 { margin: 0; font-size: 15px; font-weight: 650; }
.revision, .dirty-mark, .task-count { color: var(--nb-text-muted); font-size: 11px; }
.dirty-mark { padding-left: 8px; border-left: 1px solid var(--nb-border); color: var(--nb-warning); }
.settings-tabs { margin-top: 8px; }
.parameter-sheet { max-width: 920px; border-top: 1px solid var(--nb-border-strong); }
.sheet-head, .parameter-row { display: grid; grid-template-columns: minmax(260px, 1fr) 240px 120px; align-items: center; }
.sheet-head { min-height: 31px; padding: 0 12px; background: var(--nb-table-header-bg); color: var(--nb-text-muted); font-size: 11px; font-weight: 600; }
.parameter-row { min-height: 64px; padding: 8px 12px; border-bottom: 1px solid var(--nb-border); }
.parameter-name { display: flex; min-width: 0; flex-direction: column; gap: 2px; }
.parameter-name strong { font-size: 13px; font-weight: 600; }
.parameter-name small { color: var(--nb-text-muted); font-size: 11px; }
.default-value { color: var(--nb-text-muted); font-variant-numeric: tabular-nums; }
.number-with-unit > span { min-width: 24px; color: var(--nb-text-muted); font-size: 11px; }
.task-filterbar { display: grid; grid-template-columns: 170px minmax(220px, 360px) 1fr; align-items: center; gap: 8px; margin-bottom: 8px; }
.task-count { justify-self: end; }
.task-policy-table { width: 100%; border-top: 1px solid var(--nb-border-strong); }
.task-name { display: flex; min-width: 0; flex-direction: column; gap: 2px; }
.task-name strong { font-size: 12px; font-weight: 600; }
.task-name code { overflow: hidden; color: var(--nb-text-muted); font-size: 10px; text-overflow: ellipsis; white-space: nowrap; }
.budget-control .el-input-number { width: 150px; }
.automatic-budget { width: 150px; color: var(--nb-text-muted); font-size: 11px; }
.parameter-row .el-input-number { width: 180px; }
@media (max-width: 760px) {
  .settings-toolbar { margin: -10px -10px 0; padding: 6px 8px; }
  .toolbar-actions .el-button { padding-inline: 7px; }
  .sheet-head { display: none; }
  .parameter-row { grid-template-columns: minmax(0, 1fr) auto; gap: 8px; }
  .default-value { display: none; }
  .parameter-row .el-input-number { width: 132px; }
  .task-filterbar { grid-template-columns: 1fr 1fr; }
  .task-count { display: none; }
  .budget-control { align-items: flex-start; flex-direction: column; }
}
</style>
