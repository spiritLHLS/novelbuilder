<template>
  <div class="project-list">
    <div class="page-header">
      <div class="heading">
        <h1>项目管理</h1>
        <span v-if="projectStore.projects.length" class="project-count">{{ projectStore.projects.length }} 部作品</span>
      </div>
      <el-button type="primary" @click="showCreateDialog = true">
        <el-icon><Plus /></el-icon>新建项目
      </el-button>
    </div>

    <div v-if="projectStore.projects.length" class="library-tools">
      <el-input v-model="search" clearable :prefix-icon="Search" placeholder="搜索项目名称、流派或简介" aria-label="搜索项目" />
      <el-select v-model="status" clearable placeholder="全部状态" aria-label="筛选项目状态">
        <el-option v-for="item in statuses" :key="item" :label="statusLabel(item)" :value="item" />
      </el-select>
    </div>
    <div v-if="loadError" role="alert" class="load-error">
      <span>{{ loadError }}</span>
      <el-button size="small" @click="refresh" :loading="projectStore.loading">重试</el-button>
    </div>
    <el-skeleton v-if="projectStore.loading && !projectStore.projects.length" :rows="4" animated />
    <div v-else-if="visibleProjects.length" class="book-grid">
      <article v-for="project in visibleProjects" :key="project.id" class="project-card" @click="enterProject(project)">
        <div class="card-header">
          <div class="book-mark" aria-hidden="true"><el-icon><Reading /></el-icon></div>
          <div class="book-caption">
            <h2 class="title">
              <router-link :to="'/projects/' + project.id + '/studio'" @click.stop>{{ project.title }}</router-link>
            </h2>
            <div class="book-meta">{{ project.genre }} · {{ languageLabel(project.language) }} · {{ creationModeLabel(project.creation_mode) }}</div>
          </div>
          <el-tag :type="statusTagType(project.status)" size="small">{{ statusLabel(project.status) }}</el-tag>
        </div>
        <p class="style-desc">{{ project.description || project.style_description || '尚未填写简介' }}</p>
        <div class="word-targets">
          <span>目标字数 <strong>{{ formatNumber(project.target_words) }}</strong></span>
          <span>单章字数 <strong>{{ formatNumber(project.chapter_words || DEFAULT_PROJECT_CHAPTER_WORDS) }}</strong></span>
        </div>
        <div class="card-footer">
          <span class="date">{{ formatDate(project.updated_at || project.created_at) }} 更新</span>
          <div class="card-actions">
            <el-button size="small" @click.stop="editProject(project)">编辑</el-button>
            <el-button size="small" type="danger" text @click.stop="confirmDelete(project)">删除</el-button>
          </div>
        </div>
      </article>
    </div>
    <el-empty v-else-if="!loadError && projectStore.projects.length" description="没有匹配的项目">
      <el-button @click="clearFilters">清除筛选</el-button>
    </el-empty>
    <el-empty v-else-if="!loadError" description="还没有项目，点击上方按钮创建" />

    <!-- Create/Edit Dialog -->
    <el-dialog
      v-model="showCreateDialog"
      :title="editingProject ? '编辑项目' : '新建项目'"
      width="min(600px, 96vw)"
      :show-close="!saving"
      :close-on-click-modal="!saving"
      :close-on-press-escape="!saving"
      @close="resetForm"
    >
      <el-form :model="form" :disabled="saving" label-width="86px">
        <el-form-item label="项目名称" required>
          <el-input v-model="form.title" placeholder="请输入项目名称" />
        </el-form-item>
        <el-form-item label="类型/流派">
          <el-select v-model="form.genre" placeholder="选择类型">
            <el-option label="玄幻" value="玄幻" />
            <el-option label="仙侠" value="仙侠" />
            <el-option label="西幻" value="西幻" />
            <el-option label="都市" value="都市" />
            <el-option label="科幻" value="科幻" />
            <el-option label="历史" value="历史" />
            <el-option label="悬疑" value="悬疑" />
            <el-option label="言情" value="言情" />
            <el-option label="武侠" value="武侠" />
            <el-option label="其他" value="其他" />
          </el-select>
        </el-form-item>
        <el-form-item label="写作语言">
          <el-segmented v-model="form.language" :options="languageOptions" />
        </el-form-item>
        <el-form-item label="创建方式">
          <el-select
            v-model="form.creation_mode"
            placeholder="选择创建方式"
            style="width: 100%"
            @change="onCreationModeChange"
          >
            <el-option v-for="option in creationModeOptions" :key="option.value" :label="option.label" :value="option.value" />
          </el-select>
          <p class="form-hint">{{ creationModeHelp }}</p>
        </el-form-item>
        <el-form-item label="目标字数">
          <el-input-number v-model="form.target_words" :min="10000" :max="10000000" :step="10000" />
        </el-form-item>
        <el-form-item label="单章字数">
          <el-input-number v-model="form.chapter_words" :min="500" :max="20000" :step="500" />
        </el-form-item>
        <el-form-item label="项目简介">
          <el-input
            v-model="form.description"
            type="textarea"
            :rows="5"
            :placeholder="descriptionPlaceholder"
          />
        </el-form-item>
        <el-form-item label="风格描述">
          <el-input
            v-model="form.style_description"
            type="textarea"
            :rows="3"
            placeholder="描述期望的写作风格，如：类似天蚕土豆的热血玄幻风格"
          />
        </el-form-item>
        <el-form-item v-if="!editingProject" label="创建后">
          <el-checkbox v-model="autoGenerateBlueprint" :disabled="requiresReferenceSetup">
            {{ requiresReferenceSetup ? '先配置参考资料' : '立即生成整书蓝图' }}
          </el-checkbox>
        </el-form-item>
      </el-form>
      <template #footer>
        <el-button :disabled="saving" @click="showCreateDialog = false">取消</el-button>
        <el-button type="primary" @click="handleSave" :loading="saving">
          {{ editingProject ? '保存' : '创建' }}
        </el-button>
      </template>
    </el-dialog>
  </div>
</template>

<script setup lang="ts">
import { computed, ref, onMounted, onUnmounted } from 'vue'
import { Search } from '@element-plus/icons-vue'
import { useRouter } from 'vue-router'
import { ElMessage, ElMessageBox } from 'element-plus'
import { blueprintApi, getApiErrorMessage } from '@/api'
import { DEFAULT_PROJECT_CHAPTER_WORDS, DEFAULT_PROJECT_TARGET_WORDS, useProjectStore, type Project } from '@/stores/project'

const router = useRouter()
const projectStore = useProjectStore()

const showCreateDialog = ref(false)
const editingProject = ref<Project | null>(null)
const saving = ref(false)
const autoGenerateBlueprint = ref(true)
const languageOptions = [
  { label: '中文', value: 'zh-CN' },
  { label: 'English', value: 'en-US' },
  { label: '日本語', value: 'ja-JP' },
]
const creationModeOptions = [
  { label: '仅用 prompt 开书', value: 'prompt_only', help: '适合一句话创意、核心卖点和读者体验驱动的项目。' },
  { label: '从零开始共创', value: 'scratch', help: '让系统从题材、主角、世界和冲突开始完整规划。' },
  { label: '我已有大纲', value: 'own_outline', help: '把你的卷纲、章纲、时间线或关键场景放到项目简介里。' },
  { label: '参考书仿写/拆解', value: 'reference_style', help: '先在参考书页导入作品，项目简介里说明要学习的结构、节奏和风格边界。' },
  { label: '基于原文改写', value: 'rewrite_original', help: '把原文或改写目标放到项目简介，后续可在章节导入页继续拆章处理。' },
  { label: '同世界新故事', value: 'same_world_new_story', help: '保留导入作品的世界规则与时代背景，创建新的主角、冲突和事件链。' },
  { label: '续写已有作品', value: 'continuation', help: '创建后到参考书页选择续写底本，系统会从底本尾章接续。' },
  { label: '同风格异世界', value: 'same_style_new_world', help: '学习参考作品的文风和节奏，但要求人物、世界和主线完全新建。' },
] as const

type CreationMode = typeof creationModeOptions[number]['value']
const referenceCreationModes = new Set<CreationMode>([
  'reference_style',
  'rewrite_original',
  'same_world_new_story',
  'continuation',
  'same_style_new_world',
])

const creationModeHelp = computed(() =>
  creationModeOptions.find((option) => option.value === form.value.creation_mode)?.help || ''
)

const requiresReferenceSetup = computed(() => referenceCreationModes.has(form.value.creation_mode))

const descriptionPlaceholder = computed(() => {
  const map: Record<CreationMode, string> = {
    prompt_only: '直接写开书 prompt：题材、主角、核心冲突、卖点、期望读者体验',
    scratch: '写你确定的少量约束即可：题材、禁忌、目标读者、希望避免的套路',
    own_outline: '粘贴你的大纲、时间线、卷结构、关键场景或人物关系',
    reference_style: '说明参考对象、要学习的节奏/结构/文风，以及不能照搬的边界',
    rewrite_original: '粘贴原文片段或说明改写目标：保留什么、替换什么、规避什么',
    same_world_new_story: '说明必须保留的世界规则、时代与既有事实，以及新主角和新故事的边界',
    continuation: '说明续写方向、起始状态、必须继承的角色关系和不可推翻设定',
    same_style_new_world: '说明要学习的风格特征，同时列出新世界观、新主角和新冲突要求',
  }
  return map[form.value.creation_mode] || map.prompt_only
})

const form = ref({
  title: '',
  genre: '玄幻',
  language: 'zh-CN' as 'zh-CN' | 'en-US' | 'ja-JP',
  creation_mode: 'prompt_only' as CreationMode,
  description: '',
  target_words: DEFAULT_PROJECT_TARGET_WORDS,
  chapter_words: DEFAULT_PROJECT_CHAPTER_WORDS,
  style_description: '',
})

const search = ref('')
const status = ref('')
const loadError = ref('')
const statuses = computed(() => [...new Set(projectStore.projects.map(p => p.status))])
const visibleProjects = computed(() => {
  const needle = search.value.trim().toLowerCase()
  return projectStore.projects.filter(project =>
    (!status.value || project.status === status.value) &&
    (!needle || [project.title, project.genre, project.description].some(value => value?.toLowerCase().includes(needle)))
  )
})
function clearFilters() {
  search.value = ''
  status.value = ''
}

let disposed = false
async function refresh() {
  try {
    await projectStore.fetchProjects()
    loadError.value = ''
  } catch (error) {
    loadError.value = getApiErrorMessage(error, '项目列表暂时无法加载')
  }
}

function onVisibilityChange() {
  if (document.visibilityState === 'visible') {
    void refresh()
  }
}

onMounted(() => {
  void refresh()
  document.addEventListener('visibilitychange', onVisibilityChange)
})

onUnmounted(() => {
  disposed = true
  document.removeEventListener('visibilitychange', onVisibilityChange)
})

function enterProject(project: Project) {
  projectStore.setCurrentProject(project.id)
  router.push(`/projects/${project.id}/studio`)
}

function editProject(project: Project) {
  editingProject.value = project
  form.value = {
    title: project.title,
    genre: project.genre,
    language: project.language || 'zh-CN',
    creation_mode: (project.creation_mode || 'prompt_only') as CreationMode,
    description: project.description || '',
    target_words: project.target_words,
    chapter_words: project.chapter_words || DEFAULT_PROJECT_CHAPTER_WORDS,
    style_description: project.style_description,
  }
  showCreateDialog.value = true
}

function onCreationModeChange(mode: CreationMode) {
  if (!editingProject.value) {
    autoGenerateBlueprint.value = !referenceCreationModes.has(mode)
  }
}

async function handleSave() {
  if (saving.value) return
  form.value.title = form.value.title.trim()
  if (!form.value.title) {
    ElMessage.warning('请输入项目名称')
    return
  }
  if (!Number.isInteger(form.value.target_words) || form.value.target_words < 10000 || form.value.target_words > 10000000) {
    ElMessage.warning('目标字数应在 10000 到 10000000 之间')
    return
  }
  if (!Number.isInteger(form.value.chapter_words) || form.value.chapter_words < 500 || form.value.chapter_words > 20000) {
    ElMessage.warning('单章字数应在 500 到 20000 之间')
    return
  }
  const payload = { ...form.value }
  const needsReference = requiresReferenceSetup.value
  const generate = !needsReference && autoGenerateBlueprint.value && payload.description.trim()
  const idea = generate ? buildBlueprintIdea() : ''
  saving.value = true
  try {
    if (editingProject.value) {
      await projectStore.updateProject(editingProject.value.id, payload)
      ElMessage.success('项目已更新')
    } else {
      const project = await projectStore.createProject(payload)
      ElMessage.success('项目创建成功')
      if (generate) {
        try {
          await blueprintApi.generate(project.id, { idea, genre: payload.genre })
          ElMessage.success('整书蓝图任务已创建')
        } catch (err: any) {
          ElMessage.warning(getApiErrorMessage(err, '项目已创建，但蓝图任务启动失败'))
        }
      }
      if (disposed) return
      if (needsReference) {
        projectStore.setCurrentProject(project.id)
        await router.push(`/projects/${project.id}/references`)
      } else {
        enterProject(project)
      }
    }
    showCreateDialog.value = false
  } catch (e: any) {
    ElMessage.error(getApiErrorMessage(e, '操作失败'))
  } finally {
    saving.value = false
  }
}

async function confirmDelete(project: Project) {
  try {
    await ElMessageBox.confirm(`确认删除项目 "${project.title}" 吗？此操作不可恢复。`, '删除确认', {
      type: 'warning',
    })
  } catch {
    return
  }
  try {
    await projectStore.deleteProject(project.id)
    ElMessage.success('项目已删除')
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '删除项目失败'))
  }
}

function resetForm() {
  editingProject.value = null
  form.value = {
    title: '',
    genre: '玄幻',
    language: 'zh-CN',
    creation_mode: 'prompt_only',
    description: '',
    target_words: DEFAULT_PROJECT_TARGET_WORDS,
    chapter_words: DEFAULT_PROJECT_CHAPTER_WORDS,
    style_description: '',
  }
  autoGenerateBlueprint.value = true
}

function creationModeLabel(mode: string) {
  return creationModeOptions.find((option) => option.value === mode)?.label || '仅用 prompt 开书'
}

function languageLabel(language: string) {
  if (language === 'en-US') return 'English'
  if (language === 'ja-JP') return '日本語'
  return '中文'
}

function buildBlueprintIdea() {
  const blocks = [
    `创建方式：${creationModeLabel(form.value.creation_mode)}`,
    form.value.description.trim(),
  ]
  if (form.value.style_description.trim()) {
    blocks.push(`风格要求：${form.value.style_description.trim()}`)
  }
  return blocks.filter(Boolean).join('\n\n')
}

function formatNumber(n: number) {
  return n ? n.toLocaleString() : '0'
}

function formatDate(d: string) {
  return d ? new Date(d).toLocaleDateString('zh-CN') : ''
}

function statusTagType(status: string) {
  const map: Record<string, string> = {
    draft: 'info', active: 'success', in_progress: 'success', paused: 'warning', terminated: 'danger', completed: 'success',
  }
  return (map[status] || 'info') as any
}

function statusLabel(status: string) {
  const map: Record<string, string> = {
    draft: '草稿', active: '创作中', in_progress: '进行中', paused: '已暂停', terminated: '已终止', completed: '已完成',
  }
  return map[status] || status
}
</script>

<style scoped>
.project-list { max-width: 1320px; margin: 0 auto; padding: clamp(4px, 1.8vw, 26px); }
.page-header, .heading, .card-header, .card-footer, .library-tools, .load-error, .word-targets {
  display: flex; align-items: center; gap: 12px;
}
.page-header, .card-footer, .load-error { justify-content: space-between; }
.page-header { margin-bottom: 22px; }
.page-header h1 { font-size: 22px; font-weight: 650; letter-spacing: .02em; margin: 0; }
.page-header .el-icon { margin-right: 5px; }
.heading, .word-targets { flex-wrap: wrap; gap: 6px 14px; }
.project-count, .book-meta, .date, .word-targets, .form-hint { color: var(--nb-text-muted); font-size: 12px; }
.library-tools, .load-error { margin-bottom: 18px; }
.library-tools .el-input { max-width: 360px; min-width: 0; }
.library-tools .el-select { width: 128px; flex: none; }
.load-error { color: var(--nb-danger); }
.book-grid { display: grid; gap: 18px; grid-template-columns: repeat(auto-fill, minmax(min(350px, 100%), 1fr)); }
.project-card {
  min-width: 0; display: flex; flex-direction: column; cursor: pointer;
  padding: 20px; border: 1px solid var(--nb-card-border); border-radius: 14px;
  background: var(--nb-card-bg); box-shadow: var(--nb-card-shadow);
  transition: border-color .18s ease, box-shadow .18s ease;
}
.project-card:hover, .project-card:focus-within { border-color: var(--nb-accent); box-shadow: 0 6px 20px #152e4912; }
.book-mark {
  color: var(--nb-accent-strong); background: var(--nb-accent-soft);
  width: 40px; height: 52px; border-radius: 3px 7px 7px 3px; flex: none;
  display: grid; place-items: center; font-size: 22px;
  border-left: 4px solid var(--nb-accent);
}
.book-caption { min-width: 0; flex: 1; }
.title { font-size: 17px; font-weight: 650; margin: 0 0 4px; overflow-wrap: anywhere; }
.title a { color: var(--nb-text-primary); text-decoration: none; }
.title a:hover { color: var(--nb-accent-strong); }
.book-meta { overflow-wrap: anywhere; }
.style-desc {
  color: var(--nb-text-secondary); font-size: 13px; line-height: 1.8; margin: 16px 0;
  display: -webkit-box; -webkit-box-orient: vertical; -webkit-line-clamp: 3; overflow: hidden; overflow-wrap: anywhere;
}
.word-targets { margin-top: auto; line-height: 1.7; }
.word-targets strong { font-variant-numeric: tabular-nums; font-size: 14px; color: var(--nb-text-primary); margin-left: 4px; }
.card-footer { margin-top: 14px; padding-top: 12px; border-top: 1px solid var(--nb-divider); flex-wrap: wrap; }
.form-hint { margin-top: 6px; line-height: 1.6; }
@media (max-width: 520px) {
  .project-card { padding: 14px; }
  .library-tools { gap: 8px; }
  .library-tools .el-select { width: 108px; }
  .page-header h1 { font-size: 18px; }
}
</style>
