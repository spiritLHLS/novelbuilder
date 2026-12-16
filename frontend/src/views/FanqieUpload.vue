<template>
  <div class="fanqie-upload-page">
    <h2>番茄小说网自动上传</h2>
    <p class="page-desc">配置番茄小说作者账号，将生成的章节自动上传到番茄小说网</p>
    <el-alert
      v-if="capabilitiesLoaded && !browserAvailable"
      type="info"
      :closable="false"
      :title="`当前部署架构（${deploymentProfile || '未知'}）未包含浏览器自动化，上传操作已禁用。请使用重型或完整架构。`"
      show-icon
      class="capability-alert"
    />

    <!-- 账号配置 -->
    <el-card class="config-card">
      <template #header>
        <div class="card-header">
          <span>账号配置</span>
		  <el-tag v-if="account.configured" :type="account.status === 'active' ? 'success' : account.status === 'invalid' ? 'danger' : 'warning'">
			{{ accountStatusLabel }}
          </el-tag>
          <el-tag v-else type="info">未配置</el-tag>
        </div>
      </template>

      <el-form label-width="100px">
        <el-form-item label="Cookie">
          <el-input
            v-model="cookieInput"
            type="textarea"
            :rows="3"
            placeholder="在番茄小说网作者后台登录后，按 F12 打开控制台，输入 document.cookie 复制结果粘贴到此处"
          />
        </el-form-item>
        <el-form-item label="作品 ID">
          <div style="display: flex; gap: 8px; width: 100%">
            <el-input v-model="bookIdInput" placeholder="番茄小说上的作品 ID" style="flex: 1" />
            <el-button :disabled="browserControlsDisabled" @click="fetchBooks" :loading="loadingBooks">获取作品列表</el-button>
          </div>
        </el-form-item>
        <el-form-item v-if="books.length > 0" label="选择作品">
          <el-select v-model="selectedBook" placeholder="选择目标作品" style="width: 100%"
                     @change="onBookSelect">
            <el-option
              v-for="b in books"
              :key="b.book_id"
              :label="`${b.title} (${b.book_id})`"
              :value="b.book_id"
            />
          </el-select>
        </el-form-item>
        <el-form-item label="作品名称">
          <el-input v-model="bookTitleInput" placeholder="可选，便于识别" />
        </el-form-item>
        <el-form-item>
          <el-button type="primary" @click="saveConfig" :loading="saving">保存配置</el-button>
          <el-button :disabled="browserControlsDisabled" @click="validateCookies" :loading="validating">验证 Cookie</el-button>
          <el-button :disabled="browserControlsDisabled" @click="showLoginScreenshot" :loading="loadingScreenshot">查看登录页</el-button>
        </el-form-item>
      </el-form>
    </el-card>

    <!-- 登录页截图弹窗 -->
    <el-dialog v-model="screenshotVisible" title="番茄小说登录页" width="800px">
      <div v-if="screenshotData" style="text-align: center">
        <img :src="screenshotData" style="max-width: 100%; border: 1px solid #ddd; border-radius: 4px" />
        <p style="margin-top: 12px; color: var(--nb-text-muted)">
          请使用番茄小说 / 今日头条 APP 扫描二维码登录，然后从浏览器复制 Cookie
        </p>
      </div>
      <div v-else style="text-align: center; padding: 40px">
        <el-icon class="is-loading" :size="32"><Loading /></el-icon>
        <p>正在加载登录页...</p>
      </div>
    </el-dialog>

    <!-- 章节上传 -->
    <el-card class="upload-card" style="margin-top: 16px">
      <template #header>
        <div class="card-header">
          <span>章节上传</span>
          <div>
            <el-button
              type="primary"
              size="small"
			  :disabled="selectedChapters.length === 0 || !canPublish"
              :loading="uploading"
              @click="batchUpload"
            >
              批量上传 ({{ selectedChapters.length }})
            </el-button>
            <el-button size="small" @click="refreshUploads">刷新状态</el-button>
          </div>
        </div>
      </template>

	  <PagedTable
		ref="chaptersTable"
		:data="chaptersWithStatus"
		row-key="id"
        @selection-change="onSelectionChange"
        v-loading="loadingChapters"
        style="width: 100%"
      >
        <el-table-column type="selection" width="45" reserve-selection :selectable="isChapterSelectable" />
        <el-table-column prop="chapter_num" label="章节" width="70" />
        <el-table-column prop="title" label="标题" min-width="200" />
		<el-table-column prop="word_count" label="字数" width="80" />
		<el-table-column label="审核状态" width="100">
		  <template #default="{ row }">
			<el-tag :type="hasCurrentApproval(row) ? 'success' : 'warning'" size="small">
			  {{ row.quality_review_stale ? '待复检' : row.status === 'approved' && row.post_process_status !== 'completed' ? '待后处理' : row.status === 'approved' ? '已通过' : '未通过' }}
			</el-tag>
		  </template>
		</el-table-column>
        <el-table-column label="上传状态" width="120">
          <template #default="{ row }">
            <el-tag v-if="row.upload_status === 'success'" type="success" size="small">已上传</el-tag>
            <el-tag v-else-if="row.upload_status === 'uploading'" type="warning" size="small">上传中</el-tag>
			<el-tag v-else-if="row.upload_status === 'failed'" type="danger" size="small">失败</el-tag>
			<el-tag v-else-if="row.upload_status === 'uncertain'" type="warning" size="small">结果待确认</el-tag>
            <el-tag v-else type="info" size="small">未上传</el-tag>
          </template>
        </el-table-column>
        <el-table-column label="错误信息" min-width="150">
          <template #default="{ row }">
            <span v-if="row.error_message" class="error-text">{{ row.error_message }}</span>
          </template>
        </el-table-column>
        <el-table-column label="上传时间" width="160">
          <template #default="{ row }">
            {{ row.uploaded_at ? new Date(row.uploaded_at).toLocaleString('zh-CN') : '-' }}
          </template>
        </el-table-column>
        <el-table-column label="操作" width="100" fixed="right">
          <template #default="{ row }">
            <el-button
              size="small"
              type="primary"
              link
			  :disabled="!isChapterSelectable(row)"
              :loading="row._uploading"
              @click="uploadSingle(row)"
            >
              上传
            </el-button>
          </template>
        </el-table-column>
      </PagedTable>
    </el-card>

    <!-- 上传结果截图弹窗 -->
    <el-dialog v-model="resultVisible" title="上传结果" width="800px">
      <div v-if="resultScreenshot" style="text-align: center">
        <img :src="resultScreenshot" style="max-width: 100%; border: 1px solid #ddd; border-radius: 4px" />
      </div>
      <p v-if="resultMessage" style="margin-top: 12px; text-align: center">{{ resultMessage }}</p>
    </el-dialog>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, onUnmounted } from 'vue'
import { useRoute } from 'vue-router'
import { ElMessage } from 'element-plus'
import { Loading } from '@element-plus/icons-vue'
import { fanqieApi, chapterApi, getApiErrorMessage, setupApi } from '@/api'
import { runtimeServiceEnabled } from './setupProfiles'

const route = useRoute()
const projectId = computed(() => route.params.projectId as string)

// ── State ──
const account = ref<{
  configured: boolean
  book_id: string
  book_title: string
  status: string
}>({ configured: false, book_id: '', book_title: '', status: 'unconfigured' })

const cookieInput = ref('')
const bookIdInput = ref('')
const bookTitleInput = ref('')
const books = ref<{ title: string; book_id: string }[]>([])
const selectedBook = ref('')

const chapters = ref<any[]>([])
const chaptersTable = ref<any>(null)
const uploads = ref<any[]>([])
const selectedChapters = ref<any[]>([])

const saving = ref(false)
const validating = ref(false)
const loadingBooks = ref(false)
const loadingChapters = ref(false)
const loadingScreenshot = ref(false)
const uploading = ref(false)
const uploadingChapterIds = ref<string[]>([])
let uploadPollTimer: ReturnType<typeof setInterval> | null = null
let uploadPollInFlight = false
let disposed = false

const screenshotVisible = ref(false)
const screenshotData = ref('')

const resultVisible = ref(false)
const resultScreenshot = ref('')
const resultMessage = ref('')
const capabilitiesLoaded = ref(false)
const browserAvailable = ref(false)
const deploymentProfile = ref('')

// ── Computed ──
const browserControlsDisabled = computed(() => capabilitiesLoaded.value && !browserAvailable.value)
const canPublish = computed(() => browserAvailable.value && account.value.configured && account.value.status === 'active' && Boolean(account.value.book_id))
const accountStatusLabel = computed(() => {
  if (account.value.status === 'active') return '已验证'
  if (account.value.status === 'invalid') return '验证失败'
  return '待验证'
})

const chaptersWithStatus = computed(() => {
  const uploadMap = new Map<string, any>()
  for (const u of uploads.value) {
    uploadMap.set(u.chapter_id, u)
  }
  return chapters.value.map(ch => {
    const u = uploadMap.get(ch.id)
    return {
      ...ch,
      upload_status: u?.status || 'pending',
      error_message: u?.error_message || '',
      uploaded_at: u?.uploaded_at || null,
      fanqie_chapter_id: u?.fanqie_chapter_id || '',
	  _uploading: uploadingChapterIds.value.includes(ch.id),
    }
  })
})

// ── Lifecycle ──
onMounted(async () => {
	disposed = false
	await Promise.all([loadCapabilities(), loadAccount(), loadChapters(), loadUploads()])
	uploadPollTimer = setInterval(() => {
	  if (!disposed && !uploadPollInFlight && uploads.value.some(item => item.status === 'uploading')) {
		uploadPollInFlight = true
		void loadUploads().finally(() => { uploadPollInFlight = false })
	  }
	}, 5000)
})

async function loadCapabilities() {
  try {
    const { data } = await setupApi.status()
    deploymentProfile.value = String(data?.profile || '')
    browserAvailable.value = runtimeServiceEnabled(data, 'browser_automation')
  } catch (error: any) {
    browserAvailable.value = false
    ElMessage.error(getApiErrorMessage(error, '读取运行能力失败'))
  } finally {
    capabilitiesLoaded.value = true
  }
}

onUnmounted(() => {
	disposed = true
  if (uploadPollTimer) clearInterval(uploadPollTimer)
})

// ── Data Loading ──
async function loadAccount() {
  try {
    const { data } = await fanqieApi.getAccount(projectId.value)
    account.value = data
    if (data.book_id) bookIdInput.value = data.book_id
    if (data.book_title) bookTitleInput.value = data.book_title
	} catch (error: any) {
	  ElMessage.error(getApiErrorMessage(error, '加载番茄配置失败'))
	}
}

async function loadChapters() {
  loadingChapters.value = true
  try {
    const { data } = await chapterApi.listMetadata(projectId.value)
    chapters.value = (data.data || []).sort((a: any, b: any) => a.chapter_num - b.chapter_num)
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '加载章节列表失败'))
  } finally {
    loadingChapters.value = false
  }
}

async function loadUploads() {
  try {
    const { data } = await fanqieApi.listUploads(projectId.value)
	uploads.value = data.data || []
	const previousSelection = selectedChapters.value
	const selectedIds = new Set(previousSelection.map(ch => ch.id))
	selectedChapters.value = chaptersWithStatus.value.filter(ch => selectedIds.has(ch.id) && isChapterSelectable(ch))
	const allowedIds = new Set(selectedChapters.value.map(ch => ch.id))
	for (const ch of previousSelection) {
	  if (!allowedIds.has(ch.id)) chaptersTable.value?.toggleRowSelection(ch, false)
	}
	} catch (error: any) {
	  ElMessage.error(getApiErrorMessage(error, '加载上传状态失败'))
	}
}

// ── Account Config ──
async function saveConfig() {
	if (!account.value.configured && !cookieInput.value.trim()) {
	  ElMessage.warning('请填写 Cookie')
    return
  }
  saving.value = true
  try {
    await fanqieApi.configure(projectId.value, {
      cookies: cookieInput.value.trim(),
      book_id: bookIdInput.value.trim(),
      book_title: bookTitleInput.value.trim(),
    })
	ElMessage.success(cookieInput.value.trim() ? '配置已保存，请验证 Cookie' : '作品信息已保存')
	await loadAccount()
	cookieInput.value = ''
  } catch (e: any) {
	ElMessage.error(getApiErrorMessage(e, '保存失败'))
  } finally {
    saving.value = false
  }
}

async function validateCookies() {
  validating.value = true
  try {
    const { data } = await fanqieApi.validate(projectId.value)
	if (data.valid) {
	  ElMessage.success('Cookie 验证通过')
    } else {
      ElMessage.warning(`Cookie 无效: ${data.reason || '未知原因'}`)
	}
	await loadAccount()
  } catch (e: any) {
	ElMessage.error(getApiErrorMessage(e, '验证失败'))
  } finally {
    validating.value = false
  }
}

async function fetchBooks() {
	if (account.value.status !== 'active') {
	  ElMessage.warning('请先验证 Cookie')
	  return
	}
  loadingBooks.value = true
  try {
    const { data } = await fanqieApi.listBooks(projectId.value)
    books.value = data.books || []
    if (books.value.length === 0) {
      ElMessage.info('未找到作品，请确认 Cookie 是否有效')
    }
  } catch (e: any) {
	ElMessage.error(getApiErrorMessage(e, '获取作品列表失败'))
  } finally {
    loadingBooks.value = false
  }
}

function onBookSelect(bookId: string) {
  bookIdInput.value = bookId
  const book = books.value.find(b => b.book_id === bookId)
  if (book) bookTitleInput.value = book.title
}

async function showLoginScreenshot() {
  screenshotVisible.value = true
  screenshotData.value = ''
  loadingScreenshot.value = true
  try {
    const { data } = await fanqieApi.loginScreenshot(projectId.value)
    screenshotData.value = data.screenshot || ''
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '获取登录页截图失败'))
    screenshotVisible.value = false
  } finally {
    loadingScreenshot.value = false
  }
}

// ── Upload ──
function onSelectionChange(rows: any[]) {
  selectedChapters.value = rows.filter(isChapterSelectable)
}

function hasCurrentApproval(row: any) {
	return row.status === 'approved' && row.post_process_status === 'completed' && !row.quality_review_stale
}

function isChapterSelectable(row: any) {
	return canPublish.value && hasCurrentApproval(row) && !['success', 'uncertain', 'uploading'].includes(row.upload_status)
}

async function uploadSingle(row: any) {
	if (!isChapterSelectable(row)) return
	uploadingChapterIds.value = [...uploadingChapterIds.value, row.id]
  try {
    const { data } = await fanqieApi.uploadChapter(projectId.value, row.id)
    if (data.screenshot) {
      resultScreenshot.value = data.screenshot
      resultMessage.value = data.message || ''
      resultVisible.value = true
    }
	if (data.status === 'success') {
	  ElMessage.success(`章节 "${row.title}" 上传成功`)
	} else if (data.status === 'uncertain') {
	  ElMessage.warning(`章节 "${row.title}" 的远端结果无法确认，请先人工核对，系统不会自动重试`)
	} else {
	  ElMessage.info(`章节 "${row.title}" 上传请求已完成`)
	}
  } catch (e: any) {
	ElMessage.error(getApiErrorMessage(e, '上传失败'))
  } finally {
	await loadUploads()
	uploadingChapterIds.value = uploadingChapterIds.value.filter(id => id !== row.id)
  }
}

async function batchUpload() {
	if (!canPublish.value || selectedChapters.value.some(ch => !isChapterSelectable(ch))) {
	  ElMessage.warning('只能选择当前审稿通过、后处理完成且尚未发布的章节')
	  return
	}
  uploading.value = true
  const ids = selectedChapters.value.map((c: any) => c.id)
  try {
	const { data } = await fanqieApi.batchUpload(projectId.value, ids)
	const success = Number(data.success || 0)
	const failed = Number(data.failed || 0)
	const uncertain = Number(data.uncertain || 0)
	const total = Number(data.total || ids.length)
	if (uncertain > 0) {
	  ElMessage.warning(`批量上传结果: ${success}/${total} 成功，${failed} 失败，${uncertain} 待确认；请先核对番茄后台`)
	} else if (failed > 0) {
	  ElMessage.error(`批量上传结果: ${success}/${total} 成功，${failed} 失败`)
	} else {
	  ElMessage.success(`批量上传完成: ${success}/${total} 成功`)
	}
  } catch (e: any) {
	ElMessage.error(getApiErrorMessage(e, '批量上传失败'))
  } finally {
	await loadUploads()
	uploading.value = false
  }
}

async function refreshUploads() {
  await loadChapters()
  await loadUploads()
  ElMessage.success('状态已刷新')
}
</script>

<style scoped>
.fanqie-upload-page {
  padding: 0;
  max-width: 1480px;
}
.fanqie-upload-page h2 {
  margin-bottom: 4px;
  font-size: 20px;
}
.page-desc {
  color: var(--nb-text-muted);
  margin-bottom: 20px;
  font-size: 13px;
}
.card-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
}
.config-card :deep(.el-card__body) {
  padding: 20px;
}
.error-text {
  color: var(--nb-danger);
  font-size: 12px;
}
</style>
