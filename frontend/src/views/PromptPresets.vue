<template>
  <div class="prompt-presets-page">
    <div class="page-header">
      <h2>提示词预设</h2>
      <p class="subtitle">管理可复用的提示词模板，支持变量插值</p>
      <div class="header-actions">
        <template v-if="projectId && activeTab === 'project'">
          <el-button :icon="Download" @click="exportProjectPresets">导出</el-button>
          <el-button :icon="Upload" @click="importInput?.click()">导入</el-button>
          <input ref="importInput" class="file-input" type="file" accept="application/json,.json" @change="importProjectPresets" />
        </template>
        <el-button v-if="canCreate" type="primary" :icon="Plus" @click="openCreateDialog">新建预设</el-button>
      </div>
    </div>

    <!-- Tabs: Global / Project-specific -->
    <el-tabs v-model="activeTab" @tab-change="handleTabChange">
      <el-tab-pane label="全局预设" name="global" />
      <el-tab-pane v-if="projectId" :label="`项目预设`" name="project" />
    </el-tabs>

    <!-- Search & category filter -->
    <div class="toolbar">
      <el-input v-model="search" placeholder="搜索预设..." :prefix-icon="Search" clearable style="width: 240px" />
      <el-select v-model="filterCategory" placeholder="全部分类" clearable style="width: 160px">
        <el-option label="全部" value="" />
        <el-option label="系统提示" value="system" />
        <el-option label="世界观" value="worldbuilding" />
        <el-option label="角色" value="character" />
        <el-option label="章节生成" value="chapter" />
        <el-option label="其他" value="other" />
      </el-select>
    </div>

    <!-- Card grid -->
    <div v-loading="loading" class="preset-grid">
      <el-card
        v-for="preset in filteredPresets"
        :key="preset.id"
        class="preset-card"
        shadow="hover"
      >
        <div class="card-header">
          <div class="card-title">
            <span class="name">{{ preset.name }}</span>
            <el-tag v-if="preset.is_global" type="success" size="small">全局</el-tag>
            <el-tag v-else type="info" size="small">项目</el-tag>
          </div>
          <el-tag size="small">{{ categoryLabel(preset.category) }}</el-tag>
        </div>
        <div class="card-content">{{ truncate(preset.content, 120) }}</div>
        <div v-if="preset.variables && Object.keys(preset.variables).length > 0" class="card-vars">
          <span class="vars-label">变量：</span>
          <el-tag
            v-for="(_, k) in preset.variables"
            :key="k"
            size="small"
            type="warning"
            style="margin-right: 4px; font-family: monospace"
          >{{ k }}</el-tag>
        </div>
        <div class="card-footer">
          <div class="sort-order">排序：{{ preset.sort_order ?? 0 }}</div>
          <div class="card-actions">
            <el-button v-if="canManagePreset(preset)" text type="primary" size="small" @click="openEditDialog(preset)">编辑</el-button>
            <el-button v-if="canManagePreset(preset)" text type="danger" size="small" @click="deletePreset(preset.id)">删除</el-button>
            <span v-else class="readonly-label">只读</span>
          </div>
        </div>
      </el-card>
    </div>

    <div v-if="!loading && filteredPresets.length === 0" class="empty-state">
      <el-empty description="暂无提示词预设" />
    </div>

    <!-- Create / Edit Dialog -->
    <el-dialog
      v-model="dialogVisible"
      :title="editingPreset ? '编辑预设' : '新建预设'"
      width="640px"
      :close-on-click-modal="false"
    >
      <el-form :model="form" :rules="rules" ref="formRef" label-width="90px">
        <el-form-item label="名称" prop="name">
          <el-input v-model="form.name" placeholder="预设名称" />
        </el-form-item>
        <el-form-item label="分类" prop="category">
          <el-select v-model="form.category" style="width: 100%">
            <el-option label="系统提示" value="system" />
            <el-option label="世界观" value="worldbuilding" />
            <el-option label="角色" value="character" />
            <el-option label="章节生成" value="chapter" />
            <el-option label="其他" value="other" />
          </el-select>
        </el-form-item>
        <el-form-item label="内容" prop="content">
          <div class="prompt-editor">
            <el-input
              v-model="form.content"
              type="textarea"
              :rows="8"
              placeholder="提示词内容，可使用 {{变量名}} 语法插入变量"
            />
            <div class="prompt-editor-actions">
              <el-button
                size="small"
                :icon="MagicStick"
                :loading="optimizing"
                :disabled="!form.content.trim()"
                @click="optimizePromptContent"
              >
                AI 精简
              </el-button>
              <span v-if="optimizeHint" class="optimize-hint">{{ optimizeHint }}</span>
            </div>
          </div>
        </el-form-item>
        <el-form-item label="变量（可选）">
          <div style="width:100%">
            <div v-for="(kv, i) in variablesKV" :key="i" class="preset-variable-row">
              <el-input v-model="kv.key" placeholder="变量名" class="variable-key"
                @input="kv.key = kv.key.replace(/\s/g, '')" />
              <span class="variable-arrow">→</span>
              <el-input v-model="kv.value" placeholder="默认值" />
              <el-button type="danger" :icon="Delete" size="small" circle @click="variablesKV.splice(i, 1)" />
            </div>
            <el-button size="small" @click="variablesKV.push({ key: '', value: '' })">
              <el-icon><Plus /></el-icon> 添加变量
            </el-button>
            <div style="color:var(--nb-text-muted); font-size:12px; margin-top:6px;">在内容中使用 <span v-pre>{{变量名}}</span> 引用变量</div>
          </div>
        </el-form-item>
        <el-row :gutter="12">
          <el-col :xs="24" :sm="12">
            <el-form-item label="全局可用">
              <el-switch v-model="form.is_global" disabled />
            </el-form-item>
          </el-col>
          <el-col :xs="24" :sm="12">
            <el-form-item label="排序权重">
              <el-input-number v-model="form.sort_order" :min="0" :max="999" style="width: 100%" />
            </el-form-item>
          </el-col>
        </el-row>
      </el-form>
      <template #footer>
        <el-button @click="dialogVisible = false">取消</el-button>
        <el-button type="primary" :loading="submitting" @click="submitForm">确定</el-button>
      </template>
    </el-dialog>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, watch } from 'vue'
import { useRoute } from 'vue-router'
import { ElMessage, ElMessageBox } from 'element-plus'
import { Delete, Download, MagicStick, Plus, Search, Upload } from '@element-plus/icons-vue'
import type { FormInstance, FormRules } from 'element-plus'
import { getApiErrorMessage, promptPresetApi } from '@/api'
import { useAuthStore } from '@/stores/auth'
import { useLocaleStore } from '@/stores/locale'
import { useProjectStore } from '@/stores/project'

interface PromptPreset {
  id: string
  project_id: string | null
  name: string
  content: string
  category: string
  variables: Record<string, string> | null
  is_global: boolean
  sort_order: number
  created_at: string
}

const route = useRoute()
const auth = useAuthStore()
const localeStore = useLocaleStore()
const projectStore = useProjectStore()
const projectId = computed(() => route.params.projectId as string | undefined)
const promptLanguage = computed(() => {
  if (!projectId.value) return localeStore.locale
  return projectStore.projects.find(project => project.id === projectId.value)?.language || 'zh-CN'
})

const presets = ref<PromptPreset[]>([])
const loading = ref(false)
const activeTab = ref(projectId.value ? 'project' : 'global')
const search = ref('')
const filterCategory = ref('')

const dialogVisible = ref(false)
const editingPreset = ref<PromptPreset | null>(null)
const submitting = ref(false)
const optimizing = ref(false)
const optimizeHint = ref('')
const formRef = ref<FormInstance>()
const importInput = ref<HTMLInputElement>()
const variablesKV = ref<Array<{ key: string; value: string }>>([])

const form = ref({
  name: '',
  content: '',
  category: 'system',
  is_global: true,
  sort_order: 0,
})

const rules: FormRules = {
  name: [{ required: true, message: '请输入预设名称', trigger: 'blur' }],
  content: [{ required: true, message: '请输入提示词内容', trigger: 'blur' }],
  category: [{ required: true, message: '请选择分类', trigger: 'change' }],
}

const filteredPresets = computed(() =>
  presets.value.filter(p => {
    const matchSearch = !search.value || p.name.includes(search.value) || p.content.includes(search.value)
    const matchCat = !filterCategory.value || p.category === filterCategory.value
    return matchSearch && matchCat
  })
)
const canCreate = computed(() => activeTab.value === 'project' ? Boolean(projectId.value) : auth.role === 'admin')

function canManagePreset(preset: PromptPreset) {
  if (auth.role === 'admin') return true
  return Boolean(projectId.value && !preset.is_global && preset.project_id === projectId.value)
}

const categoryLabel = (c: string) => {
  const map: Record<string, string> = {
    system: '系统提示',
    worldbuilding: '世界观',
    character: '角色',
    chapter: '章节生成',
    other: '其他',
  }
  return map[c] ?? c
}

function truncate(text: string, len: number) {
  return text.length > len ? text.slice(0, len) + '...' : text
}

function validateVariablesJson() { /* no-op: replaced by KV editor */ }

function normalizePresetList(payload: any): PromptPreset[] {
  if (Array.isArray(payload)) return payload
  if (!payload || typeof payload !== 'object') return []

  const nested = payload.data ?? payload.items ?? payload.presets
  return Array.isArray(nested) ? nested : []
}

async function loadPresets() {
  loading.value = true
  try {
    let res
    if (activeTab.value === 'project' && projectId.value) {
      res = await promptPresetApi.listForProject(projectId.value)
    } else {
      res = await promptPresetApi.listGlobal()
    }
    presets.value = normalizePresetList(res.data?.data ?? res.data)
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '加载预设列表失败'))
  } finally {
    loading.value = false
  }
}

function handleTabChange() {
  loadPresets()
}

function openCreateDialog() {
  editingPreset.value = null
  form.value = { name: '', content: '', category: 'system', is_global: activeTab.value === 'global', sort_order: 0 }
  variablesKV.value = []
  optimizeHint.value = ''
  dialogVisible.value = true
}

function openEditDialog(preset: PromptPreset) {
  editingPreset.value = preset
  form.value = {
    name: preset.name,
    content: preset.content,
    category: preset.category,
    is_global: preset.is_global,
    sort_order: preset.sort_order ?? 0,
  }
  const vars = preset.variables && typeof preset.variables === 'object' && !Array.isArray(preset.variables)
    ? preset.variables as Record<string, string>
    : {}
  variablesKV.value = Object.entries(vars).map(([key, value]) => ({ key, value: String(value) }))
  optimizeHint.value = ''
  dialogVisible.value = true
}

async function optimizePromptContent() {
  const content = form.value.content.trim()
  if (!content) return
  optimizing.value = true
  optimizeHint.value = ''
  try {
    const res = await promptPresetApi.optimize({
      content,
      target_chars: Math.max(280, Math.floor(content.length * 0.7)),
      language: promptLanguage.value,
      project_id: activeTab.value === 'project' ? projectId.value : undefined,
    })
    const data = res.data?.data ?? {}
    if (data.content) {
      form.value.content = data.content
      optimizeHint.value = `${data.original_chars ?? content.length} → ${data.optimized_chars ?? data.content.length}`
      ElMessage.success('已生成精简版本')
    } else {
      ElMessage.warning('未返回可用内容')
    }
  } catch (e: any) {
    ElMessage.error(getApiErrorMessage(e, 'AI 精简失败'))
  } finally {
    optimizing.value = false
  }
}

async function submitForm() {
  if (!formRef.value) return

  await formRef.value.validate(async valid => {
    if (!valid) return
    submitting.value = true
    try {
      // Build variables object from KV pairs (skip rows with empty keys)
      const variables: Record<string, string> = {}
      for (const kv of variablesKV.value) {
        const k = kv.key.trim()
        if (k) variables[k] = kv.value
      }

      const payload = { ...form.value, variables }

      if (editingPreset.value) {
        await promptPresetApi.update(editingPreset.value.id, payload)
        ElMessage.success('更新成功')
      } else {
        const pid = activeTab.value === 'project' ? projectId.value : undefined
        await promptPresetApi.create(payload, pid)
        ElMessage.success('创建成功')
      }
      dialogVisible.value = false
      await loadPresets()
    } catch (error: any) {
      ElMessage.error(getApiErrorMessage(error, '操作失败'))
    } finally {
      submitting.value = false
    }
  })
}

async function deletePreset(id: string) {
  try {
    await ElMessageBox.confirm('确定删除该预设？', '删除确认', { type: 'warning' })
  } catch {
    return
  }
  try {
    await promptPresetApi.delete(id)
    ElMessage.success('已删除')
    presets.value = presets.value.filter(p => p.id !== id)
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '删除失败'))
  }
}

async function exportProjectPresets() {
  if (!projectId.value) return
  try {
    const response = await promptPresetApi.exportProject(projectId.value)
    const blob = new Blob([JSON.stringify(response.data, null, 2)], { type: 'application/json;charset=utf-8' })
    const url = URL.createObjectURL(blob)
    const anchor = document.createElement('a')
    anchor.href = url
    anchor.download = `prompt-presets-${projectId.value}.json`
    anchor.click()
    URL.revokeObjectURL(url)
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '导出失败'))
  }
}

async function importProjectPresets(event: Event) {
  const input = event.target as HTMLInputElement
  const file = input.files?.[0]
  input.value = ''
  if (!file || !projectId.value) return
  if (file.size > 5 * 1024 * 1024) {
    ElMessage.error('导入文件不能超过 5 MiB')
    return
  }
  try {
    const bundle = JSON.parse(await file.text())
    await ElMessageBox.confirm('导入会覆写当前项目的全部提示词预设。', '导入项目预设', { type: 'warning' })
    await promptPresetApi.importProject(projectId.value, bundle)
    ElMessage.success('项目预设已导入')
    await loadPresets()
  } catch (error: any) {
    if (error === 'cancel' || error === 'close') return
    ElMessage.error(getApiErrorMessage(error, '导入失败'))
  }
}

watch(() => route.params.projectId, () => {
  activeTab.value = projectId.value ? 'project' : 'global'
  loadPresets()
})

onMounted(loadPresets)
</script>

<style scoped>
.prompt-presets-page {
  padding: 0;
  max-width: 1480px;
}

.page-header {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  margin-bottom: 8px;
  flex-wrap: wrap;
  gap: 12px;
}

.header-actions { display: flex; align-items: center; gap: 8px; }
.file-input { display: none; }

.page-header h2 {
  font-size: 22px;
  font-weight: 600;
  color: var(--nb-text-primary);
  margin: 0;
}

.subtitle {
  font-size: 13px;
  color: var(--nb-text-muted);
  margin-top: 4px;
}

.toolbar {
  display: flex;
  gap: 12px;
  align-items: center;
  margin-bottom: 20px;
}

.preset-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(320px, 1fr));
  gap: 16px;
}

.preset-card {
  background: var(--nb-card-bg) !important;
  border: 1px solid var(--nb-card-border) !important;
  transition: border-color 0.2s;
}

.preset-card:hover {
  border-color: #409eff44 !important;
}

.card-header {
  display: flex;
  justify-content: space-between;
  align-items: flex-start;
  margin-bottom: 10px;
}

.card-title {
  display: flex;
  gap: 6px;
  align-items: center;
}

.name {
  font-weight: 600;
  color: var(--nb-text-primary);
  font-size: 15px;
}

.card-content {
  font-size: 12px;
  color: var(--nb-text-secondary);
  line-height: 1.6;
  margin-bottom: 10px;
  white-space: pre-wrap;
  word-break: break-word;
}

.card-vars {
  margin-bottom: 10px;
  font-size: 12px;
}

.vars-label {
  color: var(--nb-text-muted);
  margin-right: 4px;
}

.card-footer {
  display: flex;
  justify-content: space-between;
  align-items: center;
  border-top: 1px solid var(--nb-divider);
  padding-top: 8px;
}

.sort-order {
  font-size: 12px;
  color: var(--nb-text-muted);
}

.card-actions {
  display: flex;
  gap: 4px;
}

.readonly-label {
  color: var(--nb-text-secondary);
  font-size: 12px;
}

.json-error {
  color: var(--nb-danger);
  font-size: 12px;
  margin-top: 4px;
}

.prompt-editor {
  width: 100%;
}

.preset-variable-row {
  display: grid;
  grid-template-columns: 140px 16px minmax(0, 1fr) auto;
  gap: 8px;
  margin-bottom: 8px;
  align-items: center;
}

.variable-arrow {
  color: var(--nb-text-muted);
  font-size: 13px;
}

@media (max-width: 760px) {
  .preset-variable-row {
    grid-template-columns: minmax(0, 1fr) auto;
  }

  .variable-key {
    grid-column: 1 / -1;
  }

  .variable-arrow {
    display: none;
  }
}

.prompt-editor-actions {
  display: flex;
  align-items: center;
  gap: 10px;
  margin-top: 8px;
}

.optimize-hint {
  color: var(--nb-text-secondary);
  font-size: 12px;
}

.empty-state {
  margin-top: 40px;
  text-align: center;
}
</style>
