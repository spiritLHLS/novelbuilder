<template>
  <div class="chapters">
    <div class="page-header">
      <h1>章节管理</h1>
      <div class="header-actions">
        <el-button type="primary" @click="showGenerate" :disabled="!canGenerate || loading">
          <el-icon><EditPen /></el-icon>生成新章节
        </el-button>
        <el-button plain @click="router.push('/projects/' + projectId + '/workshop')">互动构思</el-button>
        <el-button @click="showBatchDialog = true" :disabled="!canGenerate || loading || agentBatchRunning">批量生成</el-button>
        <el-button :loading="importing" :disabled="!listReady || importing" @click="triggerImport">导入章节JSON</el-button>
        <el-dropdown trigger="click" @command="handleExport">
          <el-button>
            导出<el-icon class="el-icon--right"><ArrowDown /></el-icon>
          </el-button>
          <template #dropdown>
            <el-dropdown-menu>
              <el-dropdown-item command="final:txt">最终稿 TXT</el-dropdown-item>
              <el-dropdown-item command="final:markdown">最终稿 Markdown</el-dropdown-item>
              <el-dropdown-item command="final:epub">最终稿 EPUB</el-dropdown-item>
              <el-dropdown-item command="working:txt" divided>工作稿 TXT（含待审）</el-dropdown-item>
              <el-dropdown-item command="working:markdown">工作稿 Markdown（含待审）</el-dropdown-item>
              <el-dropdown-item command="working:epub">工作稿 EPUB（含待审）</el-dropdown-item>
              <el-dropdown-item command="json" divided>章节 JSON（全部状态，可回导）</el-dropdown-item>
            </el-dropdown-menu>
          </template>
        </el-dropdown>
        <input ref="importInput" type="file" accept=".json,application/json" style="display:none" @change="handleImportFile" />
      </div>
    </div>

    <el-alert v-if="generationNotice" type="warning" :closable="false" show-icon style="margin-bottom: 16px;">
      {{ generationNotice }}
    </el-alert>
    <div v-if="listError" role="alert" class="list-error">
      <span>章节列表未能刷新，{{ listError }}</span>
      <el-button size="small" :loading="loading" @click="fetchChapters">重试</el-button>
    </div>

    <el-alert
      v-if="activeAgentBatch"
      :type="agentBatchStatus?.status === 'error' ? 'error' : agentBatchStatus?.status === 'done' ? 'success' : 'info'"
      :closable="agentBatchStatus?.status === 'done' || agentBatchStatus?.status === 'error'"
      show-icon
      style="margin-bottom: 16px;"
      @close="activeAgentBatch = ''"
    >
      <template #title>
        智能体批量生成：{{ agentBatchStatus?.completed ?? 0 }} / {{ agentBatchStatus?.total ?? agentBatchTotal }} 章
      </template>
      <el-progress
        :percentage="agentBatchProgress"
        :status="agentBatchStatus?.status === 'error' ? 'exception' : agentBatchStatus?.status === 'done' ? 'success' : undefined"
      />
      <div v-if="agentBatchStatus?.error" class="agent-batch-error">{{ agentBatchError }}</div>
    </el-alert>

    <!-- Chapter List -->
    <PagedTable :data="chapters" v-loading="loading" style="width: 100%;" :empty-text="listError ? '加载失败' : '暂无章节'">
      <el-table-column prop="chapter_num" label="章号" width="80" sortable />
      <el-table-column prop="title" label="章节标题" min-width="156">
        <template #default="{ row }">
          <button class="chapter-link" @click="viewChapter(row)">{{ row.title || '未命名章节' }}</button>
          <span class="mobile-detail">{{ row.status === 'approved' && row.quality_review_stale ? '待复检' : chapterStatusLabel(row.status) }} · {{ postProcessStatusLabel(row.post_process_status) }} · v{{ row.version }}</span>
        </template>
      </el-table-column>
      <el-table-column label="字数" width="100">
        <template #default="{ row }">{{ row.word_count || 0 }}</template>
      </el-table-column>
      <el-table-column prop="status" label="状态" width="120">
        <template #default="{ row }">
          <el-tag v-if="row.status === 'approved' && row.quality_review_stale" disable-transitions type="warning" size="small">待复检</el-tag>
          <el-tag v-else disable-transitions :type="chapterStatusType(row.status)" size="small">{{ chapterStatusLabel(row.status) }}</el-tag>
        </template>
      </el-table-column>
	  <el-table-column prop="post_process_status" label="后处理" width="110">
		<template #default="{ row }">
		  <el-tag :type="postProcessStatusType(row.post_process_status)" size="small" effect="plain">
			{{ postProcessStatusLabel(row.post_process_status) }}
		  </el-tag>
		</template>
	  </el-table-column>
      <el-table-column prop="version" label="版本" width="80" />
      <el-table-column label="创建时间" width="180">
        <template #default="{ row }">{{ formatDate(row.created_at) }}</template>
      </el-table-column>
      <el-table-column label="操作" width="390">
        <template #default="{ row }">
          <el-button size="small" @click="viewChapter(row)">查看</el-button>
          <el-button size="small" plain :loading="copyingChapterId === row.id" @click="copyChapter(row)">复制</el-button>
          <el-button
            v-if="['draft', 'needs_recheck', 'generated', 'pending_review'].includes(row.status)"
            :disabled="!listReady || importing"
            size="small"
            type="success"
            @click="approveChapter(row)"
          >确认为正文</el-button>
          <el-button size="small" type="primary" plain @click="regenerateChapter(row)"
            v-if="row.status !== 'deleting'" :disabled="!canGenerate || row.post_process_status === 'processing'">重新生成</el-button>
          <el-button
            v-if="row.chapter_num === latestChapterNum"
            :disabled="!listReady || importing"
            size="small"
            type="danger"
            plain
            @click="deleteChapter(row)"
          >删除</el-button>
        </template>
      </el-table-column>
    </PagedTable>

    <!-- Generate Dialog -->
    <el-dialog v-model="showGenerateDialog" :title="regenerateTarget ? '重新生成章节' : '生成章节'"
      width="min(700px, 94vw)" :close-on-click-modal="false" :close-on-press-escape="!generating" :show-close="!generating">
      <el-alert v-if="regenerateTarget" type="warning" :closable="false" show-icon
        :title="`第 ${regenerateTarget.chapter_num} 章《${regenerateTarget.title || '未命名章节'}》 · 版本 ${regenerateTarget.version}`"
        description="新稿写入后会替换本章，即使后续审稿未通过。原稿保存在版本快照中，本章及后续章节需要重新核对。" />
      <el-form :model="genForm" label-position="top" :disabled="generating">
        <el-row :gutter="16">
          <el-col :span="12">
            <el-form-item label="章节号">
              <el-input-number v-model="genForm.chapter_num" :min="1" disabled :controls="false" style="width: 100%;" />
            </el-form-item>
          </el-col>
          <el-col :span="12">
            <el-form-item label="字数下限">
              <el-input-number v-model="genForm.chapter_words_min" :min="500" :max="20000" :step="500" style="width: 100%;" />
            </el-form-item>
          </el-col>
          <el-col :span="12">
            <el-form-item label="字数上限">
              <el-input-number v-model="genForm.chapter_words_max" :min="500" :max="20000" :step="500" style="width: 100%;" />
            </el-form-item>
          </el-col>
        </el-row>
        <el-form-item label="本章方向提示（可选）">
          <el-input v-model="genForm.context_hint" type="textarea" :rows="3"
            placeholder="描述本章的大致方向或特殊要求，如：本章重点写师徒矛盾" />
        </el-form-item>
      </el-form>

      <el-collapse v-if="promptPreview" class="prompt-preview">
        <el-collapse-item name="system">
          <template #title>
            <span>System Prompt</span>
            <el-tag size="small" type="info" effect="plain" class="prompt-meta">
              第 {{ promptPreview.chapter_num }} 章 · {{ promptPreview.words_min }}-{{ promptPreview.words_max }} 字
            </el-tag>
          </template>
          <pre>{{ promptPreview.system_prompt }}</pre>
        </el-collapse-item>
        <el-collapse-item name="user" title="User Prompt">
          <pre>{{ promptPreview.user_prompt }}</pre>
        </el-collapse-item>
        <el-collapse-item v-if="promptPreview.outline_events" name="outline" title="本章大纲事件">
          <pre>{{ promptPreview.outline_events }}</pre>
        </el-collapse-item>
      </el-collapse>

      <template #footer>
        <el-button @click="previewGeneratePrompt" :loading="previewing" :disabled="generating">预览 Prompt</el-button>
        <el-button @click="showGenerateDialog = false" :disabled="generating">取消</el-button>
        <el-button type="primary" @click="startGenerate" :loading="generating" :disabled="previewing">{{ regenerateTarget ? '重新生成' : '开始生成' }}</el-button>
      </template>
    </el-dialog>

    <!-- Batch Generate Dialog -->
    <el-dialog v-model="showBatchDialog" title="批量生成章节" width="min(460px, 94vw)"
      :close-on-click-modal="false" :show-close="!batching" :close-on-press-escape="!batching">
      <div class="space-y-4">
        <p class="text-sm text-gray-500">从下一可写章节开始，按数量、卷范围或全书目标字数严格顺序生成。</p>
        <el-form label-position="top" :disabled="batching">
          <el-form-item label="执行方式">
            <el-radio-group v-model="batchEngine">
              <el-radio-button value="workflow">任务队列</el-radio-button>
              <el-radio-button value="agent" :disabled="batchMode === 'target'">智能体短批实验</el-radio-button>
            </el-radio-group>
          </el-form-item>
          <el-form-item label="生成模式">
            <el-radio-group v-model="batchMode">
              <el-radio value="count">按数量生成</el-radio>
              <el-radio value="volume">按卷生成</el-radio>
              <el-radio value="target">补齐目标字数</el-radio>
            </el-radio-group>
          </el-form-item>
          <el-form-item label="生成章节数量" v-if="batchMode === 'count'">
              <el-input-number v-model="batchCount" :min="1" :max="10000" style="width: 100%;" />
          </el-form-item>
          <el-form-item label="选择卷" v-if="batchMode === 'volume'">
            <el-select v-model="batchVolumeId" placeholder="选择要生成的卷" style="width: 100%;" :loading="volumesLoading">
              <el-option
                v-for="vol in volumes"
                :key="vol.id"
                :label="`${volumeLabel(vol)}（第${vol.chapter_start}–${vol.chapter_end}章，共${vol.chapter_end - vol.chapter_start + 1}章）`"
                :value="vol.id"
              />
            </el-select>
            <div v-if="batchMode === 'volume' && volumes.length === 0 && !volumesLoading" class="text-xs text-gray-400 mt-1">
              暂无卷数据，请先在蓝图中设置章节范围。
            </div>
          </el-form-item>
          <el-form-item label="全书目标字数" v-if="batchMode === 'target'">
            <el-input-number v-model="batchTargetWords" :min="10000" :max="100000000" :step="100000" style="width: 100%;" />
            <div class="text-xs text-gray-400 mt-1">
              当前正文约 {{ currentNovelWords.toLocaleString() }} 字，系统将按实际输出动态分配剩余章节并持久续跑。
            </div>
          </el-form-item>
        </el-form>
      </div>
      <template #footer>
        <el-button @click="showBatchDialog = false" :disabled="batching">取消</el-button>
        <el-button type="primary" @click="startBatchGenerate" :loading="batching">提交生成</el-button>
      </template>
    </el-dialog>
  </div>
</template>

<script setup lang="ts">
import { ref, onMounted, onBeforeUnmount, computed, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { ElMessage, ElMessageBox } from 'element-plus'
import { ArrowDown } from '@element-plus/icons-vue'
import { chapterApi, exportApi, exportExtApi, batchWriteApi, volumeApi, projectApi, agentApi, getAgentErrorMessage, getApiErrorMessage, type ChapterRecord } from '@/api'
import { DEFAULT_PROJECT_CHAPTER_WORDS, DEFAULT_PROJECT_TARGET_WORDS, chapterWordRangeForTarget } from '@/stores/project'
import { importConfirmation, importNumbers } from './chapterImport'

const route = useRoute()
const router = useRouter()
const projectId = route.params.projectId as string

const loading = ref(true)
const listError = ref('')
const importing = ref(false)
const listReady = computed(() => !loading.value && !listError.value)
let listRequest = 0
const chapters = ref<ChapterRecord[]>([])
const importInput = ref<HTMLInputElement | null>(null)
const projectStatus = ref('')
const projectWritable = computed(() => ['draft', 'active'].includes(projectStatus.value))
const canGenerate = computed(() => projectWritable.value && listReady.value && !importing.value)
const generationNotice = computed(() => !projectStatus.value || projectWritable.value ? '' :
  projectStatus.value === 'unavailable' ? '项目信息加载失败，请刷新后再生成。' : '项目已暂停或结束，请先在项目页恢复后再生成章节。')
const continuationStartChapter = ref(0)
const projectTargetWords = ref(DEFAULT_PROJECT_TARGET_WORDS)

const showGenerateDialog = ref(false)
const generating = ref(false)
const previewing = ref(false)
const promptPreview = ref<any | null>(null)
const copyingChapterId = ref<string | null>(null)
const regenerateTarget = ref<ChapterRecord | null>(null)

const defaultChapterRange = chapterWordRangeForTarget(DEFAULT_PROJECT_CHAPTER_WORDS)
const genForm = ref({
  chapter_num: 1,
  chapter_words_min: defaultChapterRange.min,
  chapter_words_max: defaultChapterRange.max,
  context_hint: '',
})

let previewRequest = 0
watch([showGenerateDialog, regenerateTarget, genForm], () => {
  // Closing a dialog or editing its inputs invalidates a pending preview.
  previewRequest++
  previewing.value = false
  promptPreview.value = null
}, { deep: true, flush: 'sync' })

const showBatchDialog = ref(false)
const batchCount = ref(3)
const batchTargetWords = ref(DEFAULT_PROJECT_TARGET_WORDS)
const batching = ref(false)
const batchMode = ref<'count' | 'volume' | 'target'>('count')
const batchEngine = ref<'workflow' | 'agent'>('workflow')
watch(batchMode, mode => {
  if (mode === 'target') batchEngine.value = 'workflow'
})
const batchVolumeId = ref('')
const activeAgentBatch = ref('')
const agentBatchStatus = ref<any | null>(null)
const agentBatchRunning = computed(() => !!activeAgentBatch.value && !['done', 'error'].includes(agentBatchStatus.value?.status))
const agentBatchError = computed(() => getAgentErrorMessage(
  agentBatchStatus.value,
  '智能体批量生成失败',
))
const agentBatchTotal = ref(0)
let agentBatchPollTimer: ReturnType<typeof setTimeout> | null = null
let disposed = false
function volumeLabel(volume: { volume_num: number; title?: string }) {
  const name = volume.title?.trim()
  if (name && /^第[一二三四五六七八九十百零〇两\d]+卷(?:[\s：:—-]|$)/.test(name)) return name
  return `第${volume.volume_num}卷「${name || '未命名'}」`
}

const volumes = ref<any[]>([])
const volumesLoading = ref(false)

const latestChapterNum = computed(() => chapters.value.reduce((m: number, c: any) => Math.max(m, c.chapter_num || 0), 0))
const nextWritableChapterNum = computed(() => Math.max(latestChapterNum.value + 1, continuationStartChapter.value || 1))
const currentNovelWords = computed(() => chapters.value.reduce((sum: number, chapter: any) => sum + Number(chapter.word_count || 0), 0))
const agentBatchProgress = computed(() => {
  const total = Number(agentBatchStatus.value?.total || agentBatchTotal.value || 0)
  const completed = Number(agentBatchStatus.value?.completed || 0)
  return total > 0 ? Math.min(100, Math.round((completed / total) * 100)) : 0
})

function chapterStatusType(s: string) {
  const m: Record<string, string> = {
    draft: 'info', generated: 'info', pending_review: 'warning', approved: 'success', rejected: 'danger', needs_recheck: 'warning',
  }
  return (m[s] || 'info') as any
}

function chapterStatusLabel(s: string) {
  const m: Record<string, string> = {
    draft: '草稿', generated: '草稿', pending_review: '待审核', approved: '正文', rejected: '已驳回', needs_recheck: '待复核',
  }
  return m[s] || s
}

function postProcessStatusType(s: string) {
	const m: Record<string, string> = {
		not_required: 'info', pending: 'warning', processing: 'primary', completed: 'success', failed: 'danger',
	}
	return (m[s] || 'info') as any
}

function postProcessStatusLabel(s: string) {
	const m: Record<string, string> = {
		not_required: '无需结算', pending: '待结算', processing: '结算中', completed: '已结算', failed: '结算失败',
	}
	return m[s] || s || '未知'
}

function formatDate(d: string) {
  return d ? new Date(d).toLocaleString('zh-CN') : '-'
}

onMounted(async () => {
  await Promise.all([fetchProject(), fetchChapters(), fetchVolumes()])
})

onBeforeUnmount(() => {
  disposed = true
  listRequest++
  previewRequest++
  if (agentBatchPollTimer) clearTimeout(agentBatchPollTimer)
})

async function fetchProject() {
  try {
    const res = await projectApi.get(projectId)
    const project = res.data?.data ?? res.data
    projectStatus.value = project?.status || 'unavailable'
    projectTargetWords.value = Number(project?.target_words || DEFAULT_PROJECT_TARGET_WORDS)
    batchTargetWords.value = projectTargetWords.value
    const chapterRange = chapterWordRangeForTarget(project?.chapter_words)
    genForm.value.chapter_words_min = chapterRange.min
    genForm.value.chapter_words_max = chapterRange.max
    if (project?.project_type === 'continuation' && Number(project?.continuation_start_chapter) > 1) {
      continuationStartChapter.value = Number(project.continuation_start_chapter)
    } else {
      continuationStartChapter.value = 0
    }
  } catch {
    projectStatus.value = 'unavailable'
    continuationStartChapter.value = 0
  }
}

async function fetchVolumes() {
  volumesLoading.value = true
  try {
    const res = await volumeApi.list(projectId)
    volumes.value = (res.data.data || []).sort((a: any, b: any) => a.volume_num - b.volume_num)
  } catch {
    volumes.value = []
  } finally {
    volumesLoading.value = false
  }
}

async function fetchChapters() {
  const request = ++listRequest
  loading.value = true
  try {
    const res = await chapterApi.listMetadata(projectId)
    if (disposed || request !== listRequest) return
    chapters.value = (res.data.data || []).sort((a, b) => a.chapter_num - b.chapter_num)
    listError.value = ''
  } catch (error) {
    if (!disposed && request === listRequest) listError.value = getApiErrorMessage(error, '请稍后重试')
  } finally {
    if (request === listRequest) loading.value = false
  }
}

function viewChapter(ch: ChapterRecord) {
  router.push({ name: 'chapter-detail', params: { projectId, chapterId: ch.id } })
}

type NovelExportFormat = 'txt' | 'markdown' | 'epub'
type NovelExportScope = 'final' | 'working'

async function handleExport(command: string) {
  try {
    let res: any
    let ext: string
    const isJSON = command === 'json'
    const [rawScope, rawFormat] = isJSON ? ['working', 'json'] : command.split(':')
    const scope: NovelExportScope = rawScope === 'working' ? 'working' : 'final'
    const format = rawFormat as NovelExportFormat | 'json'
    if (format === 'epub') {
      res = await exportExtApi.epub(projectId, scope)
      ext = 'epub'
    } else if (format === 'json') {
      res = await chapterApi.exportJson(projectId)
      ext = 'json'
    } else if (format === 'txt') {
      res = await exportApi.txt(projectId, scope)
      ext = 'txt'
    } else {
      res = await exportApi.markdown(projectId, scope)
      ext = 'md'
    }
    const data = format === 'json' ? JSON.stringify(res.data, null, 2) : res.data
    const mimeTypes = {
      txt: 'text/plain;charset=utf-8',
      markdown: 'text/markdown;charset=utf-8',
      epub: 'application/epub+zip',
      json: 'application/json;charset=utf-8',
    }
    const url = URL.createObjectURL(new Blob([data], { type: mimeTypes[format] }))
    const a = document.createElement('a')
    a.href = url
    const scopeSuffix = format !== 'json' && scope === 'working' ? '_working' : ''
    a.download = `novel_${projectId}${scopeSuffix}.${ext}`
    document.body.appendChild(a)
    a.click()
    a.remove()
    window.setTimeout(() => URL.revokeObjectURL(url), 0)
    ElMessage.success('导出成功')
  } catch (e: any) {
    ElMessage.error(getApiErrorMessage(e, '导出失败'))
  }
}

function triggerImport() {
  if (listReady.value && !importing.value) importInput.value?.click()
}

async function handleImportFile(event: Event) {
  const input = event.target as HTMLInputElement
  const file = input.files?.[0]
  if (!file || importing.value || !listReady.value) {
    input.value = ''
    return
  }
  importing.value = true
  try {
    if (file.size > 64 * 1024 * 1024) {
      throw new Error('章节 JSON 文件不能超过 64 MiB')
    }
    const parsed = JSON.parse(await file.text())
    if (disposed) return
    const numbers = importNumbers(parsed)
    const target = await chapterApi.listMetadata(projectId, Math.min(...numbers))
    if (disposed) return
    const plan = importConfirmation(numbers, target.data)
    await ElMessageBox.confirm(
      plan.message,
      '确认导入章节',
      { type: 'warning', confirmButtonText: '确认导入', cancelButtonText: '取消' },
    )
    if (disposed) return
    await chapterApi.importJson(projectId, { ...parsed, expected_chapter_revision: plan.revision })
    if (disposed) return
    ElMessage.success('章节导入完成')
    await fetchChapters()
  } catch (e: any) {
    if (!disposed && e !== 'cancel' && e !== 'close') {
      ElMessage.error(getApiErrorMessage(e, '章节导入失败，请检查 JSON 格式'))
      if (e?.response?.status === 409) await fetchChapters()
    }
  } finally {
    importing.value = false
    input.value = ''
  }
}

async function startBatchGenerate() {
  if (batching.value || !canGenerate.value || agentBatchRunning.value) return
  batching.value = true
  try {
    if (batchMode.value === 'count' && (!Number.isInteger(batchCount.value) || batchCount.value < 1 || batchCount.value > 10000)) {
      ElMessage.warning('请输入 1 到 10000 之间的整数章数')
      return
    }
    if (batchMode.value === 'target' && (!Number.isInteger(batchTargetWords.value) || batchTargetWords.value < 10000 || batchTargetWords.value > 100000000)) {
      ElMessage.warning('请输入 10000 到 100000000 之间的目标字数')
      return
    }
    if (batchEngine.value === 'agent') {
      await startAgentBatchGenerate()
      return
    }
    if (batchMode.value === 'volume') {
      if (!batchVolumeId.value) {
        ElMessage.warning('请选择要生成的卷')
        return
      }
      const volRes = await batchWriteApi.generateByVolume(projectId, batchVolumeId.value)
      const vol = volumes.value.find((v: any) => v.id === batchVolumeId.value)
      const total = volRes.data?.total ?? (vol ? vol.chapter_end - vol.chapter_start + 1 : '?')
      ElMessage.success(`第${vol?.volume_num}卷共 ${total} 章将按顺序生成，可在“任务队列”页面查看进度`)
    } else if (batchMode.value === 'target') {
      const targetRes = await batchWriteApi.generateToTarget(projectId, batchTargetWords.value)
      const total = targetRes.data?.total ?? '?'
      ElMessage.success(`已创建补齐至 ${batchTargetWords.value.toLocaleString()} 字的顺序任务，预计 ${total} 章`)
    } else {
      const cntRes = await batchWriteApi.generate(projectId, batchCount.value)
      const started = cntRes.data?.total ?? batchCount.value
      ElMessage.success(`${started} 章将按顺序生成，可在“任务队列”页面查看进度`)
    }
    showBatchDialog.value = false
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '批量生成失败'))
  } finally {
    batching.value = false
  }
}

function selectedAgentChapterNumbers(): number[] {
  const start = nextWritableChapterNum.value
  let count = batchCount.value
  if (batchMode.value === 'target') return []
  if (batchMode.value === 'volume') {
    const volume = volumes.value.find(item => item.id === batchVolumeId.value)
    if (!volume || !Number.isSafeInteger(volume.chapter_start) || volume.chapter_start < 1 || volume.chapter_start > start) return []
    count = Number(volume.chapter_end) - start + 1
  }
  if (!Number.isSafeInteger(count) || count <= 0) return []
  if (count > 200) throw new Error('单次智能体生成不能超过 200 章')
  return Array.from({ length: count }, (_, index) => start + index)
}

async function startAgentBatchGenerate() {
  if (batchMode.value === 'volume' && !batchVolumeId.value) {
    ElMessage.warning('请选择要生成的卷')
    return
  }
  const chapterNums = selectedAgentChapterNumbers()
  if (!chapterNums.length) {
    ElMessage.warning('所选卷必须包含下一可写章节，且尚有未生成章节')
    return
  }
  const res = await agentApi.runBatch(projectId, {
    chapter_nums: chapterNums,
  })
  activeAgentBatch.value = res.data.batch_id
  agentBatchTotal.value = chapterNums.length
  agentBatchStatus.value = { status: 'running', completed: 0, total: chapterNums.length }
  showBatchDialog.value = false
  ElMessage.success('智能体批量生成已启动，达到质量终稿状态的章节会按审核策略保存并结算状态')
  await pollAgentBatch()
}

async function pollAgentBatch() {
  if (disposed || !activeAgentBatch.value) return
  const batch = activeAgentBatch.value
  try {
    const res = await agentApi.batchStatus(batch)
    if (disposed || batch !== activeAgentBatch.value) return
    agentBatchStatus.value = res.data
    if (res.data.status === 'done' || res.data.status === 'error') {
      await fetchChapters()
      return
    }
  } catch (error: any) {
    if (disposed || batch !== activeAgentBatch.value) return
    agentBatchStatus.value = {
      ...(agentBatchStatus.value || {}),
      status: 'error',
      error: getApiErrorMessage(error, '智能体批量状态获取失败'),
    }
    return
  }
  if (!disposed) agentBatchPollTimer = setTimeout(pollAgentBatch, 3000)
}

function showGenerate() {
  regenerateTarget.value = null
  genForm.value.chapter_num = nextWritableChapterNum.value
  genForm.value.context_hint = ''
  promptPreview.value = null
  showGenerateDialog.value = true
}

function regenerateChapter(ch: any) {
  regenerateTarget.value = ch
  genForm.value.chapter_num = ch.chapter_num
  genForm.value.context_hint = ''
  promptPreview.value = null
  showGenerateDialog.value = true
}

async function approveChapter(ch: ChapterRecord) {
  if (!listReady.value || importing.value) return
  try {
    await chapterApi.approve(projectId, ch.id, 'confirmed as final text', ch.version)
    ElMessage.success('已确认为正文')
    await fetchChapters()
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '确认失败'))
    if (error?.response?.status === 409 && !disposed) await fetchChapters()
  }
}

function buildGeneratePayload() {
  const { chapter_words_min: min, chapter_words_max: max } = genForm.value
  if (!Number.isInteger(min) || !Number.isInteger(max) || min < 500 || max > 20000 || min > max) {
    throw new Error('字数范围应为 500 到 20000 之间的整数，下限不能超过上限')
  }
  return {
    chapter_num: regenerateTarget.value?.chapter_num ?? genForm.value.chapter_num,
    expected_version: regenerateTarget.value?.version,
    chapter_words_min: genForm.value.chapter_words_min,
    chapter_words_max: genForm.value.chapter_words_max,
    context_hint: genForm.value.context_hint,
  }
}

async function previewGeneratePrompt() {
  if (generating.value || previewing.value) return
  const request = ++previewRequest
  previewing.value = true
  try {
    const payload = buildGeneratePayload()
    const res = regenerateTarget.value?.id
      ? await chapterApi.previewRegeneratePrompt(projectId, regenerateTarget.value.id, payload)
      : await chapterApi.previewPrompt(projectId, payload)
    if (request === previewRequest) promptPreview.value = res.data?.data ?? res.data
  } catch (e: any) {
    if (request === previewRequest) ElMessage.error(getApiErrorMessage(e, 'Prompt 预览失败'))
  } finally {
    if (request === previewRequest) previewing.value = false
  }
}

async function startGenerate() {
  if (generating.value || previewing.value || !canGenerate.value) return
  generating.value = true
  try {
    const payload = buildGeneratePayload()
    if (regenerateTarget.value?.id) {
      await chapterApi.regenerate(projectId, regenerateTarget.value.id, payload)
    } else {
      await chapterApi.generate(projectId, payload)
    }
    showGenerateDialog.value = false
    ElMessage({
      message: regenerateTarget.value?.id
        ? '章节重生成任务已创建，可在“任务队列”页面查看进度'
        : '章节生成任务已创建，可在“任务队列”页面查看进度',
      type: 'success',
      duration: 5000,
    })
    regenerateTarget.value = null
    await fetchChapters()
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '生成失败'))
  } finally {
    generating.value = false
  }
}

async function deleteChapter(ch: any) {
  try {
    await ElMessageBox.confirm(
      `确认删除第 ${ch.chapter_num} 章《${ch.title || '未命名章节'}》及其历史版本？仅允许删除最后一章。`,
      '删除章节',
      { type: 'warning' },
    )
  } catch {
    return
  }
  if (disposed || !listReady.value || importing.value) return
  try {
    await chapterApi.delete(projectId, ch.id, ch.version)
    ElMessage.success('章节已删除')
    await fetchChapters()
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '删除失败'))
  }
}

async function copyChapter(ch: any) {
  copyingChapterId.value = ch.id
  try {
    const res = await chapterApi.get(projectId, ch.id)
    const detail = res.data?.data
    const text = `第${detail.chapter_num}章 ${detail.title || ''}\n\n${detail.content || ''}`.trim()
    await navigator.clipboard.writeText(text)
    ElMessage.success('章节已复制')
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '复制失败'))
  } finally {
    copyingChapterId.value = null
  }
}
</script>

<style scoped>
.chapters { max-width: 1480px; margin: 0 auto; }
.list-error { display: flex; gap: 12px; align-items: center; flex-wrap: wrap; margin-bottom: 12px; color: var(--nb-danger); overflow-wrap: anywhere; }
.chapter-link { text-align: left; color: var(--nb-accent-strong); overflow-wrap: anywhere; }
.chapter-link:hover { text-decoration: underline; }
.header-actions { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.header-actions > .el-button { margin-left: 0; }
.mobile-detail { display: none; }
@media (max-width: 760px) {
  .mobile-detail { display: block; font-size: 11px; margin-top: 4px; color: var(--nb-text-secondary); }
  .chapter-link { min-height: 28px; }
}
.agent-batch-error { margin-top: 8px; color: var(--el-color-danger); }
.page-header { display: flex; justify-content: space-between; align-items: center; margin-bottom: 12px; }
.page-header h1 { font-size: 18px; color: var(--nb-text-primary); }
.prompt-preview {
  margin-top: 16px;
  border-radius: 2px;
}
.prompt-meta {
  margin-left: 12px;
}
.prompt-preview pre {
  max-height: 320px;
  overflow: auto;
  white-space: pre-wrap;
  word-break: break-word;
  margin: 0;
  padding: 12px;
  border-radius: 6px;
  background: var(--el-fill-color-light);
  color: var(--el-text-color-primary);
  line-height: 1.6;
  font-size: 13px;
}
</style>
