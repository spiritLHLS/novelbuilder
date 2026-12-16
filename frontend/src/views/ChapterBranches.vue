<template>
  <div class="branch-page">
    <header class="page-header">
      <div>
        <el-button text @click="goBack"><el-icon><ArrowLeft /></el-icon>返回章节</el-button>
        <h1>章节分支</h1>
        <p v-if="chapter" class="subtitle">第{{ chapter.chapter_num }}章 {{ chapter.title }}</p>
      </div>
      <el-button type="primary" @click="createDialogVisible = true">
        <el-icon><Plus /></el-icon>新建分支
      </el-button>
    </header>

    <div class="branch-layout">
      <aside class="branch-list" v-loading="loadingList">
        <button
          v-for="item in branches"
          :key="item.id"
          type="button"
          class="branch-list-item"
          :class="{ active: item.id === selectedId }"
          @click="selectBranch(item.id)"
        >
          <span class="branch-name">{{ item.name }}</span>
          <span class="branch-meta">
            <el-tag size="small" :type="statusType(item.status)">{{ statusLabel(item.status) }}</el-tag>
            <span>V{{ item.version }}</span>
          </span>
          <span v-if="item.has_merge_conflict" class="conflict-label">主线存在冲突</span>
        </button>
        <el-empty v-if="!loadingList && !branches.length" description="暂无分支" :image-size="56" />
      </aside>

      <main class="branch-workspace" v-loading="loadingDetail">
        <template v-if="selected">
          <div class="workspace-toolbar">
            <div>
              <div class="workspace-title-row">
                <h2>{{ selected.name }}</h2>
                <el-tag :type="statusType(selected.status)">{{ statusLabel(selected.status) }}</el-tag>
              </div>
              <p class="subtitle">基于主线 V{{ selected.base_version }}，当前分支 V{{ selected.version }}</p>
            </div>
            <div class="workspace-actions">
              <el-button
                v-if="selected.status === 'open'"
                type="success"
                :loading="merging"
                @click="mergeBranch('auto')"
              >合并到主线</el-button>
              <el-button
                v-if="selected.status === 'open'"
                type="danger"
                plain
                @click="archiveBranch"
              >归档</el-button>
            </div>
          </div>

          <el-alert
            v-if="selected.has_merge_conflict"
            type="warning"
            title="主线和分支都已修改"
            description="自动合并会停止。请比较三个版本，确认后可选择以分支内容覆盖主线。"
            :closable="false"
            show-icon
          />

          <el-tabs v-model="activeDocument" class="document-tabs">
            <el-tab-pane label="分支草稿" name="branch">
              <div class="editor-stack">
                <el-input v-model="draftTitle" :disabled="!isEditable" maxlength="200" placeholder="章节标题" />
                <el-input
                  v-model="draftContent"
                  :disabled="!isEditable"
                  type="textarea"
                  :rows="24"
                  resize="vertical"
                  placeholder="分支正文"
                />
                <div v-if="isEditable" class="commit-row">
                  <el-input v-model="commitMessage" maxlength="500" placeholder="本次提交说明" />
                  <el-button type="primary" :loading="saving" @click="saveBranch">
                    <el-icon><Check /></el-icon>保存提交
                  </el-button>
                </div>
              </div>
            </el-tab-pane>
            <el-tab-pane label="当前主线" name="main">
              <h3 class="document-title">{{ selected.main_title || '未命名章节' }}</h3>
              <pre class="readonly-document">{{ selected.main_content }}</pre>
            </el-tab-pane>
            <el-tab-pane :label="`分叉基线 V${selected.base_version}`" name="base">
              <h3 class="document-title">{{ selected.base_title || '未命名章节' }}</h3>
              <pre class="readonly-document">{{ selected.base_content }}</pre>
            </el-tab-pane>
          </el-tabs>

          <section class="commit-history">
            <div class="section-heading">
              <h2>提交记录</h2>
              <span>{{ commits.length }} 条</span>
            </div>
            <el-timeline v-if="commits.length">
              <el-timeline-item
                v-for="commit in commits"
                :key="commit.id"
                :timestamp="formatDate(commit.created_at)"
                placement="top"
              >
                <div class="commit-item">
                  <div>
                    <strong>V{{ commit.version }} · {{ commit.message || '未填写说明' }}</strong>
                    <p>{{ commit.word_count }} 字 · {{ commitSourceLabel(commit.source) }}</p>
                  </div>
                  <el-button
                    v-if="isEditable && commit.version !== selected.version"
                    size="small"
                    :loading="restoringCommitId === commit.id"
                    @click="restoreCommit(commit)"
                  >回退到此提交</el-button>
                </div>
              </el-timeline-item>
            </el-timeline>
          </section>
        </template>
        <el-empty v-else description="选择或创建一个分支开始编辑" />
      </main>
    </div>

    <el-dialog v-model="createDialogVisible" title="新建章节分支" width="460px" :close-on-click-modal="false">
      <el-form label-position="top">
        <el-form-item label="分支名称" required>
          <el-input v-model="createForm.name" maxlength="100" placeholder="例如：alternate-opening" />
        </el-form-item>
        <el-form-item label="说明">
          <el-input v-model="createForm.description" type="textarea" :rows="3" maxlength="1000" />
        </el-form-item>
      </el-form>
      <template #footer>
        <el-button @click="createDialogVisible = false">取消</el-button>
        <el-button type="primary" :loading="creating" @click="createBranch">创建</el-button>
      </template>
    </el-dialog>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { ElMessage, ElMessageBox } from 'element-plus'
import {
  chapterApi,
  chapterBranchApi,
  getApiErrorMessage,
  type ChapterBranch,
  type ChapterBranchCommit,
} from '@/api'

const route = useRoute()
const router = useRouter()
const projectId = route.params.projectId as string
const chapterId = route.params.chapterId as string

const chapter = ref<any>(null)
const branches = ref<ChapterBranch[]>([])
const selected = ref<ChapterBranch | null>(null)
const selectedId = ref('')
const commits = ref<ChapterBranchCommit[]>([])
const draftTitle = ref('')
const draftContent = ref('')
const commitMessage = ref('')
const activeDocument = ref('branch')
const loadingList = ref(false)
const loadingDetail = ref(false)
const saving = ref(false)
const creating = ref(false)
const merging = ref(false)
const restoringCommitId = ref('')
const createDialogVisible = ref(false)
const createForm = ref({ name: '', description: '' })

const isEditable = computed(() => selected.value?.status === 'open')

function goBack() {
  router.push({ name: 'chapter-detail', params: { projectId, chapterId } })
}

function statusType(status: string) {
  const labels: Record<string, string> = { open: 'primary', merging: 'warning', merged: 'success', archived: 'info' }
  return (labels[status] || 'info') as any
}

function statusLabel(status: string) {
  const labels: Record<string, string> = { open: '编辑中', merging: '合并中', merged: '已合并', archived: '已归档' }
  return labels[status] || status
}

function commitSourceLabel(source: string) {
  const labels: Record<string, string> = { create: '创建分支', edit: '编辑提交', restore: '历史回退' }
  return labels[source] || source
}

function formatDate(value: string) {
  return value ? new Date(value).toLocaleString('zh-CN') : '-'
}

async function loadChapter() {
  try {
    const response = await chapterApi.get(projectId, chapterId)
    chapter.value = response.data?.data
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '加载章节失败'))
  }
}

async function loadBranches(preferredId = selectedId.value) {
  loadingList.value = true
  try {
    const response = await chapterBranchApi.list(chapterId)
    branches.value = response.data.data || []
    const nextId = branches.value.some((item) => item.id === preferredId)
      ? preferredId
      : branches.value[0]?.id || ''
    if (nextId) await selectBranch(nextId)
    else {
      selectedId.value = ''
      selected.value = null
      commits.value = []
    }
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '加载分支失败'))
  } finally {
    loadingList.value = false
  }
}

async function selectBranch(branchId: string) {
  if (!branchId) return
  selectedId.value = branchId
  loadingDetail.value = true
  try {
    const [branchResponse, commitResponse] = await Promise.all([
      chapterBranchApi.get(branchId),
      chapterBranchApi.commits(branchId),
    ])
    selected.value = branchResponse.data.data
    commits.value = commitResponse.data.data || []
    draftTitle.value = selected.value.title || ''
    draftContent.value = selected.value.content || ''
    commitMessage.value = ''
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '加载分支详情失败'))
  } finally {
    loadingDetail.value = false
  }
}

async function createBranch() {
  if (!createForm.value.name.trim()) {
    ElMessage.warning('请输入分支名称')
    return
  }
  creating.value = true
  try {
    const response = await chapterBranchApi.create(chapterId, {
      name: createForm.value.name.trim(),
      description: createForm.value.description.trim(),
    })
    createDialogVisible.value = false
    createForm.value = { name: '', description: '' }
    ElMessage.success('分支已创建')
    await loadBranches(response.data.data.id)
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '创建分支失败'))
  } finally {
    creating.value = false
  }
}

async function saveBranch() {
  if (!selected.value || !draftTitle.value.trim() || !draftContent.value.trim()) {
    ElMessage.warning('标题和正文不能为空')
    return
  }
  saving.value = true
  try {
    const response = await chapterBranchApi.update(selected.value.id, {
      title: draftTitle.value,
      content: draftContent.value,
      message: commitMessage.value,
      version: selected.value.version,
    })
    selected.value = response.data.data
    commitMessage.value = ''
    ElMessage.success('分支提交已保存')
    await loadBranches(selected.value.id)
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '保存分支失败'))
  } finally {
    saving.value = false
  }
}

async function restoreCommit(commit: ChapterBranchCommit) {
  if (!selected.value) return
  try {
    await ElMessageBox.confirm(`将分支回退到 V${commit.version}？当前草稿会作为历史提交保留。`, '回退分支', {
      type: 'warning',
    })
  } catch {
    return
  }
  restoringCommitId.value = commit.id
  try {
    await chapterBranchApi.restore(selected.value.id, commit.id, selected.value.version)
    ElMessage.success('分支已回退')
    await loadBranches(selected.value.id)
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '回退失败'))
  } finally {
    restoringCommitId.value = ''
  }
}

async function mergeBranch(strategy: 'auto' | 'branch') {
  if (!selected.value) return
  try {
    await ElMessageBox.confirm(
      strategy === 'branch'
        ? '主线也有改动。确认用当前分支正文覆盖主线？此操作会触发后续章节复核。'
        : '确认将当前分支合并到主线？主线内容变化后会重新执行质量与状态检查。',
      '合并章节分支',
      { type: strategy === 'branch' ? 'warning' : 'info' },
    )
  } catch {
    return
  }
  merging.value = true
  try {
    await chapterBranchApi.merge(
      selected.value.id,
      selected.value.version,
      selected.value.main_version,
      strategy,
    )
    ElMessage.success('分支已合并到主线')
    await Promise.all([loadChapter(), loadBranches(selected.value.id)])
  } catch (error: any) {
    if (error?.response?.data?.code === 'BR_001' && strategy === 'auto') {
      merging.value = false
      await mergeBranch('branch')
      return
    }
    ElMessage.error(getApiErrorMessage(error, '合并失败'))
    await loadBranches(selected.value.id)
  } finally {
    merging.value = false
  }
}

async function archiveBranch() {
  if (!selected.value) return
  try {
    await ElMessageBox.confirm('归档后该分支不能继续编辑或合并，历史提交仍会保留。', '归档分支', { type: 'warning' })
  } catch {
    return
  }
  try {
    await chapterBranchApi.archive(selected.value.id)
    ElMessage.success('分支已归档')
    await loadBranches(selected.value.id)
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '归档失败'))
  }
}

onMounted(async () => {
  await Promise.all([loadChapter(), loadBranches()])
})
</script>

<style scoped>
.branch-page { max-width: 1400px; margin: 0 auto; }
.page-header { align-items: flex-start; }
.page-header h1 { margin-top: 6px; }
.subtitle { margin-top: 5px; color: var(--nb-text-secondary); font-size: 13px; }
.branch-layout { display: grid; grid-template-columns: minmax(220px, 280px) minmax(0, 1fr); min-height: 680px; border: 1px solid var(--nb-card-border); background: var(--nb-card-bg); }
.branch-list { border-right: 1px solid var(--nb-card-border); padding: 10px; min-width: 0; }
.branch-list-item { width: 100%; display: flex; flex-direction: column; align-items: flex-start; gap: 7px; padding: 11px; border: 1px solid transparent; border-radius: 6px; background: transparent; color: var(--nb-text-primary); cursor: pointer; text-align: left; }
.branch-list-item:hover { background: var(--nb-table-header-bg); }
.branch-list-item.active { border-color: var(--nb-accent); background: var(--nb-tag-bg); }
.branch-name { max-width: 100%; overflow: hidden; text-overflow: ellipsis; font-weight: 600; }
.branch-meta { display: flex; align-items: center; gap: 8px; color: var(--nb-text-secondary); font-size: 12px; }
.conflict-label { color: var(--nb-warning); font-size: 12px; }
.branch-workspace { min-width: 0; padding: 20px; }
.workspace-toolbar { display: flex; align-items: flex-start; justify-content: space-between; gap: 16px; margin-bottom: 16px; }
.workspace-title-row { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; }
.workspace-title-row h2 { font-size: 20px; color: var(--nb-text-primary); }
.workspace-actions { display: flex; gap: 8px; flex-wrap: wrap; justify-content: flex-end; }
.document-tabs { margin-top: 16px; }
.editor-stack { display: flex; flex-direction: column; gap: 12px; }
.commit-row { display: grid; grid-template-columns: minmax(0, 1fr) auto; gap: 10px; }
.document-title { margin-bottom: 12px; font-size: 16px; color: var(--nb-text-primary); }
.readonly-document { min-height: 460px; max-height: 70vh; overflow: auto; white-space: pre-wrap; overflow-wrap: anywhere; line-height: 1.9; color: var(--nb-text-primary); font-family: inherit; }
.commit-history { margin-top: 26px; padding-top: 18px; border-top: 1px solid var(--nb-divider); }
.section-heading { display: flex; align-items: center; justify-content: space-between; margin-bottom: 16px; }
.section-heading h2 { font-size: 17px; color: var(--nb-text-primary); }
.section-heading span { color: var(--nb-text-secondary); font-size: 13px; }
.commit-item { display: flex; align-items: flex-start; justify-content: space-between; gap: 14px; }
.commit-item p { margin-top: 4px; color: var(--nb-text-secondary); font-size: 12px; }
@media (max-width: 860px) {
  .branch-layout { grid-template-columns: 1fr; }
  .branch-list { border-right: 0; border-bottom: 1px solid var(--nb-card-border); max-height: 260px; overflow-y: auto; }
  .workspace-toolbar { flex-direction: column; }
  .commit-row { grid-template-columns: 1fr; }
}
</style>
