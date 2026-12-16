<template>
  <div class="deepseek-harness">
    <el-card class="harness-intro" shadow="never">
      <div class="harness-title-row">
        <div>
          <div class="harness-kicker">DEEPSEEK HARNESS</div>
          <h1>{{ isAdminHarnessRoute ? 'DeepSeek Harness 插件' : 'DeepSeek 创作助手' }}</h1>
          <p v-if="isAdminHarnessRoute">为 DeepSeek Harness 开发应用下载插件。左侧“创作工作区”内可使用完整平台；服务器可通过插件调用本机 DSH 已配置的模型，无须复制模型密钥。</p>
          <p v-else>在当前项目中进行创作对话。生成使用当前选择的模型来源，模型密钥不会发送到网页。</p>
        </div>
        <el-tag type="success" effect="plain">平台内置</el-tag>
      </div>
      <div class="harness-links" aria-label="平台快捷入口">
        <el-button v-for="link in quickLinks" :key="link.path" text @click="router.push(link.path)">
          <el-icon><component :is="link.icon" /></el-icon>
          {{ link.label }}
        </el-button>
      </div>
    </el-card>

    <el-row :gutter="16" class="harness-grid">
      <el-col v-if="!isAdminHarnessRoute" :xs="24" :lg="16">
        <el-card class="harness-chat" shadow="never">
          <template #header>
            <div class="harness-card-header">
              <span class="title-with-icon"><el-icon><ChatDotRound /></el-icon>Harness 对话</span>
              <el-button v-if="messages.length" text size="small" :disabled="sending" @click="clearConversation">清空</el-button>
            </div>
          </template>

          <div ref="messageList" class="harness-messages" aria-live="polite">
            <div v-if="messages.length === 0" class="harness-empty">
              <el-empty description="输入创作问题，开始与 DeepSeek 协作" />
            </div>
            <div
              v-for="(message, index) in messages"
              :key="`${message.role}-${index}`"
              class="harness-message"
              :class="`harness-message-${message.role}`"
            >
              <div class="harness-message-role">{{ message.role === 'user' ? '你' : 'DeepSeek' }}</div>
              <div class="harness-message-content">{{ message.content }}</div>
            </div>
            <div v-if="sending" class="harness-message harness-message-assistant">
              <div class="harness-message-role">DeepSeek</div>
              <el-icon class="harness-loading"><Loading /></el-icon>
              <span>正在结合项目上下文思考…</span>
            </div>
          </div>

          <el-alert v-if="error" type="error" :closable="false" show-icon class="harness-error">
            {{ error }}
          </el-alert>
          <div class="harness-composer">
            <el-input
              v-model="draft"
              type="textarea"
              :rows="4"
              maxlength="12000"
              show-word-limit
              resize="vertical"
              placeholder="例如：结合当前蓝图，给出下一章的冲突升级方案…"
              @keydown.ctrl.enter.prevent="sendMessage"
            />
            <div class="harness-composer-footer">
              <span class="harness-hint">Ctrl + Enter 发送 · 最多保留最近 8 条消息</span>
              <div>
                <el-button v-if="sending" @click="cancelRequest">取消</el-button>
                <el-button type="primary" :loading="sending" :disabled="!canSend" @click="sendMessage">
                  发送
                </el-button>
              </div>
            </div>
          </div>
        </el-card>
      </el-col>

      <el-col :xs="24" :lg="isAdminHarnessRoute ? 24 : 8">
        <el-card v-if="!isAdminHarnessRoute" shadow="never" class="harness-settings">
          <template #header>
            <span class="title-with-icon"><el-icon><Setting /></el-icon>Harness 设置</span>
          </template>
          <el-form label-position="top">
            <el-form-item label="模型配置">
              <el-select v-model="selectedProfileId" clearable style="width: 100%" :loading="loadingProfiles">
                <el-option
                  v-for="profile in profiles"
                  :key="profile.id"
                  :label="`${profile.name} · ${profile.model_name}`"
                  :value="profile.id"
                />
              </el-select>
              <div class="harness-field-hint">留空使用平台默认路由；推荐选择 DeepSeek 或 OpenAI 兼容配置。</div>
            </el-form-item>
            <el-form-item label="输出上限">
              <el-input-number v-model="maxTokens" :min="256" :max="12288" :step="256" style="width: 100%" />
              <div class="harness-field-hint">思考模型的推理也会占用输出额度；若未返回正文，可提高上限后重试。</div>
            </el-form-item>
          </el-form>
          <el-divider />
          <div class="harness-status">
            <div><span>当前项目</span><strong>{{ projectTitle }}</strong></div>
            <div><span>会话</span><strong>{{ auth.username || '已登录' }}</strong></div>
            <div v-if="lastMeta"><span>实际模型</span><strong>{{ lastMeta.model || '未返回' }}</strong></div>
            <div v-if="lastMeta && lastMeta.model_match === false" class="harness-warning">
              请求模型与服务实际返回不一致，平台已保留诊断信息。
            </div>
          </div>
        </el-card>

        <el-card shadow="never" class="harness-install-card">
          <template #header>
            <span class="title-with-icon"><el-icon><Monitor /></el-icon>Windows 原生插件</span>
          </template>
          <p>在 Windows PowerShell 中执行命令并登录平台。命令会下载并校验原生插件包；在 DSH 的“插件 → 添加 → 安装第三方插件”中粘贴输出的文件路径并安装。</p>
          <p>当前插件为 v2.1.5，支持 DSH Desktop 0.2.2-rc.1 及以上版本。安装最后选择“立即启用”，并确认插件包和组件均已启用。旧安装来源若以 \pkg 结尾，先在 DSH 内卸载该插件，再安装命令输出的新 .tgz；更新后完全退出并重开 DSH，确认详情显示“运行中”。服务器上的作品会保留。</p>
          <p>切换插件或对话时保留工作区；重启后会重新创建网页并恢复有效登录及原位置。临时断网请重试，登录真正过期仍须重新登录。本机章节草稿保留原版本检查；完全重启后请重新启用本机模型。</p>
          <p>打开左侧“创作工作区”，输入自己的 HTTPS 地址，点击“打开”并登录，选择本机模型并点击“启用本机模型”。项目、蓝图、章节、设置和任务均在插件页面操作。安装命令不包含当前浏览器会话。</p>
          <el-input :model-value="installCommand" readonly class="install-command" aria-label="Windows 安装命令" />
          <el-button type="primary" plain @click="copyInstallCommand">复制安装命令</el-button>
          <el-button text @click="openExtensionGuide">查看安装说明</el-button>
        </el-card>
      </el-col>
    </el-row>
    <el-dialog v-model="guideVisible" title="DSH 原生插件安装" width="min(560px, 94vw)">
      <ol class="install-guide">
        <li>复制安装命令，在 Windows PowerShell 中执行。</li>
        <li>在凭据窗口输入平台账号密码，命令下载插件并进行 SHA-256 校验。</li>
        <li>打开 DeepSeek Harness 开发应用的“插件 → 添加 → 安装第三方插件”，粘贴命令输出的 .tgz 绝对路径并安装。</li>
        <li>如果此前来源以 \pkg 结尾，先通过 DSH 插件管理卸载旧插件再安装新包。安装最后选择“立即启用”，确保插件包和组件均开启；更新后完全退出并重新打开 DSH，确认 v2.1.5 和“运行中”。</li>
        <li>打开 DSH 左侧“创作工作区”，输入自己的 HTTPS 地址，点击“打开”并登录。</li>
        <li>选择本机已有模型和思考强度，点击“启用本机模型”。该账号项目的生成、修改和审查调用会交给本机 DSH。</li>
        <li>直接在插件页面操作完整平台。关闭 DSH 后，本机模型显示离线；如需改用平台原有配置，点击“恢复服务器模型”。</li>
      </ol>
    </el-dialog>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { ElMessage } from 'element-plus'
import { ChatDotRound, Loading, Monitor, Setting } from '@element-plus/icons-vue'
import { harnessApi, llmProfileApi, getApiErrorMessage } from '@/api'
import { projectApi } from '@/api/index'
import { useAuthStore } from '@/stores/auth'
import { useProjectStore } from '@/stores/project'
import { harnessInstallCommand } from '@/api/harnessInstallCommand'

type HarnessMessage = { role: 'user' | 'assistant'; content: string }
type HarnessProfile = { id: string; name: string; model_name: string; provider: string; is_default?: boolean }

const route = useRoute()
const router = useRouter()
const auth = useAuthStore()
const projectStore = useProjectStore()
const isAdminHarnessRoute = computed(() => route.name === 'deepseek-harness-settings')
const projectId = computed(() => String(route.params.projectId || ''))
const projectTitle = computed(() => isAdminHarnessRoute.value
  ? '管理员插件设置'
  : projectStore.projects.find(item => item.id === projectId.value)?.title || projectId.value || '未选择项目')

const profiles = ref<HarnessProfile[]>([])
const loadingProfiles = ref(false)
const selectedProfileId = ref('')
const maxTokens = ref(2048)
const draft = ref('')
const messages = ref<HarnessMessage[]>([])
const sending = ref(false)
const error = ref('')
const lastMeta = ref<Record<string, any> | null>(null)
const messageList = ref<HTMLElement>()
const guideVisible = ref(false)
let requestController: AbortController | null = null
let requestRevision = 0

const canSend = computed(() => Boolean(projectId.value && draft.value.trim() && !sending.value))
const installCommand = computed(() => harnessInstallCommand(window.location.origin))
const quickLinks = computed(() => {
  const pid = projectId.value
  if (!pid) return []
  return [
    { path: `/projects/${pid}/studio`, icon: 'Edit', label: '创作中枢' },
    { path: `/projects/${pid}/blueprint`, icon: 'Document', label: '蓝图' },
    { path: `/projects/${pid}/chapters`, icon: 'Notebook', label: '章节' },
    { path: `/projects/${pid}/quality`, icon: 'DataAnalysis', label: '质量审稿' },
  ]
})

async function loadProfiles() {
  if (auth.role !== 'admin') return
  loadingProfiles.value = true
  try {
    const response = await llmProfileApi.list()
    profiles.value = response.data.data || []
    const defaultProfile = profiles.value.find(profile => profile.is_default)
    if (defaultProfile) selectedProfileId.value = defaultProfile.id
  } catch (requestError) {
    error.value = getApiErrorMessage(requestError, '读取模型配置失败')
  } finally {
    loadingProfiles.value = false
  }
}

async function ensureProjectLoaded() {
  if (!projectId.value || projectStore.projects.some(item => item.id === projectId.value)) return
  try {
    const response = await projectApi.get(projectId.value)
    if (response.data?.data && !projectStore.projects.some(item => item.id === projectId.value)) {
      projectStore.projects.push(response.data.data)
    }
  } catch {
    // The chat request returns a clearer project-not-found message if the id is stale.
  }
}

async function scrollToLatest() {
  await nextTick()
  if (messageList.value) messageList.value.scrollTop = messageList.value.scrollHeight
}

async function sendMessage() {
  const content = draft.value.trim()
  if (!content || !projectId.value || sending.value) return
  error.value = ''
  const nextMessages = [...messages.value, { role: 'user' as const, content }]
  messages.value = nextMessages
  draft.value = ''
  sending.value = true
  const controller = new AbortController()
  requestController = controller
  const revision = ++requestRevision
  const pid = projectId.value
  await scrollToLatest()
  try {
    const response = await harnessApi.chat(pid, {
      llm_profile_id: selectedProfileId.value || undefined,
      messages: nextMessages.slice(-8).map(message => ({ role: message.role, content: message.content })),
      max_tokens: maxTokens.value,
    }, controller.signal)
    if (revision !== requestRevision || controller.signal.aborted) return
    messages.value.push({ role: 'assistant', content: response.data.data.content })
    lastMeta.value = response.data.data
  } catch (requestError: any) {
    if (revision !== requestRevision) return
    if (requestError?.code === 'ERR_CANCELED' || requestError?.name === 'CanceledError') {
      messages.value = messages.value.slice(0, -1)
      draft.value = content
      return
    }
    error.value = getApiErrorMessage(requestError, 'Harness 请求失败')
  } finally {
    if (revision === requestRevision) {
      requestController = null
      sending.value = false
      await scrollToLatest()
    }
  }
}

function cancelRequest() {
  requestController?.abort()
}

function clearConversation() {
  messages.value = []
  lastMeta.value = null
  error.value = ''
}

async function copyInstallCommand() {
  try {
    await navigator.clipboard.writeText(installCommand.value)
    ElMessage.success('安装命令已复制')
  } catch {
    ElMessage.error('复制失败，请手动选择命令')
  }
}

function openExtensionGuide() {
  guideVisible.value = true
}

onMounted(async () => {
  const tasks = [ensureProjectLoaded()]
  if (!isAdminHarnessRoute.value) tasks.push(loadProfiles())
  await Promise.all(tasks)
})

watch(projectId, () => {
  requestRevision++
  requestController?.abort()
  requestController = null
  sending.value = false
  draft.value = ''
  clearConversation()
  void ensureProjectLoaded()
})
onBeforeUnmount(() => { requestRevision++; requestController?.abort() })
</script>

<style scoped>
.deepseek-harness { display: flex; flex-direction: column; gap: 16px; max-width: 1280px; margin: 0 auto; }
.harness-intro, .harness-chat, .harness-settings, .harness-install-card { border-color: var(--nb-border-strong); background: var(--nb-pane-bg); }
.harness-title-row, .harness-card-header, .harness-composer-footer { display: flex; align-items: center; justify-content: space-between; gap: 12px; }
.harness-kicker { color: var(--nb-accent-strong); font-size: 11px; font-weight: 700; letter-spacing: .14em; }
h1 { margin: 4px 0; color: var(--nb-text-primary); font-size: 24px; }
.harness-intro p, .harness-install-card p { margin: 0; color: var(--nb-text-secondary); font-size: 13px; line-height: 1.65; }
.harness-links { display: flex; flex-wrap: wrap; gap: 4px; margin-top: 14px; padding-top: 10px; border-top: 1px solid var(--nb-border-subtle); }
.harness-grid { margin: 0 !important; }
.harness-messages { min-height: 360px; max-height: 56vh; overflow-y: auto; padding: 4px 2px 14px; }
.harness-empty { padding: 50px 0; }
.harness-message { max-width: 90%; margin: 10px 0; padding: 10px 12px; border: 1px solid var(--nb-border-subtle); border-radius: 8px; color: var(--nb-text-primary); line-height: 1.65; white-space: pre-wrap; }
.harness-message-user { margin-left: auto; background: var(--nb-selected-bg); border-color: var(--nb-accent-soft); }
.harness-message-assistant { margin-right: auto; background: var(--nb-workspace-bg); }
.harness-message-role { margin-bottom: 4px; color: var(--nb-text-muted); font-size: 11px; font-weight: 650; }
.harness-message-content { word-break: break-word; }
.harness-loading { margin-right: 6px; animation: harness-spin 1s linear infinite; }
@keyframes harness-spin { to { transform: rotate(360deg); } }
.harness-error { margin: 6px 0 10px; }
.harness-composer { border-top: 1px solid var(--nb-border-subtle); padding-top: 12px; }
.harness-composer-footer { margin-top: 8px; }
.harness-hint, .harness-field-hint { color: var(--nb-text-muted); font-size: 11px; line-height: 1.5; }
.harness-status { display: grid; gap: 10px; color: var(--nb-text-secondary); font-size: 12px; }
.harness-status div { display: flex; justify-content: space-between; gap: 10px; }
.harness-status strong { color: var(--nb-text-primary); text-align: right; overflow-wrap: anywhere; }
.install-command { margin: 10px 0; }
.harness-warning { display: block !important; color: var(--el-color-warning); line-height: 1.5; }
code { padding: 2px 4px; border-radius: 3px; background: var(--nb-workspace-bg); }
@media (max-width: 700px) {
  .harness-message { max-width: 100%; }
  .harness-composer-footer { align-items: flex-start; flex-direction: column; }
}
</style>
