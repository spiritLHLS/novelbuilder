<template>
  <div class="agent-review-page">
    <!-- Config Panel -->
    <el-card class="config-card" shadow="never">
      <template #header>
        <div class="card-header">
          <span class="title-with-icon"><el-icon><ChatDotRound /></el-icon>多智能体深度评审</span>
          <el-tag type="info" size="small">5位专家 AI 辩论</el-tag>
        </div>
      </template>

      <el-form :model="form" inline label-width="80px">
        <el-form-item label="评审范围">
          <el-select v-model="form.scope" style="width: 160px">
            <el-option label="完整项目" value="full" />
            <el-option label="整书蓝图" value="blueprint" />
            <el-option label="指定章节" value="chapter" />
          </el-select>
        </el-form-item>

        <el-form-item v-if="form.scope === 'chapter'" label="目标章节">
          <el-select v-model="form.targetId" style="width: 200px" placeholder="选择章节">
            <el-option
              v-for="ch in chapters"
              :key="ch.id"
              :label="`第${ch.chapter_num}章 ${ch.title}`"
              :value="ch.id"
            />
          </el-select>
        </el-form-item>

        <el-form-item label="辩论轮次">
          <el-input-number v-model="form.rounds" :min="1" :max="3" style="width: 120px" />
        </el-form-item>

        <el-form-item>
          <el-button
            type="primary"
            :loading="isStreaming"
            :disabled="isStreaming"
            @click="startReview"
          >
            <el-icon><VideoPlay /></el-icon>
            {{ isStreaming ? '评审中...' : '开始评审' }}
          </el-button>
          <el-button v-if="isStreaming" @click="stopReview">
            <el-icon><VideoPause /></el-icon>
            停止
          </el-button>
          <el-button v-if="messages.length > 0 && !isStreaming" @click="exportReport">
            <el-icon><Download /></el-icon>
            导出报告
          </el-button>
        </el-form-item>
      </el-form>
    </el-card>

    <!-- Agent Legend -->
    <div class="agent-legend">
      <el-tag
        v-for="agent in agentLegend"
        :key="agent.role"
        :color="agent.bg"
        :style="{ color: agent.color, borderColor: agent.border, marginRight: '8px' }"
        size="small"
      >
        {{ agent.label }}
      </el-tag>
    </div>

    <el-row :gutter="16" style="row-gap: 16px;">
      <!-- Chat Panel -->
      <el-col :xs="24" :md="16">
        <el-card class="chat-card" shadow="never">
          <template #header>
            <div class="card-header">
              <span class="title-with-icon"><el-icon><ChatLineRound /></el-icon>辩论实录</span>
              <el-badge v-if="messages.length > 0" :value="messages.length" type="info" />
            </div>
          </template>

          <div ref="chatScroll" class="chat-container">
            <div v-if="messages.length === 0 && !isStreaming" class="chat-empty">
              <el-empty description="点击「开始评审」启动多智能体辩论" />
            </div>

            <!-- Streaming indicator -->
            <div v-if="isStreaming && messages.length === 0" class="thinking-indicator">
              <el-icon class="spin"><Loading /></el-icon>
              <span>智能体正在分析项目材料...</span>
            </div>

            <transition-group name="msg-fade" tag="div">
              <div
                v-for="(msg, idx) in messages"
                :key="idx"
                class="message-item"
                :class="getRoleClass(msg.agent)"
              >
                <div class="message-header">
                  <span class="agent-name" :style="{ color: getAgentColor(msg.agent) }">
                    {{ msg.agent_name }}
                  </span>
                  <el-tag
                    v-for="tag in msg.tags"
                    :key="tag"
                    :type="getTagType(tag)"
                    size="small"
                    style="margin-left: 4px"
                  >
                    {{ getTagLabel(tag) }}
                  </el-tag>
                  <span class="round-badge">第 {{ msg.round }} 轮</span>
                </div>
                <div class="message-content" v-html="formatContent(msg.content)" />
              </div>
            </transition-group>

            <!-- Typing indicator -->
            <div v-if="isStreaming && messages.length > 0" class="typing-indicator">
              <span>{{ currentAgentName }} 正在发言</span>
              <span class="dots"><span>.</span><span>.</span><span>.</span></span>
            </div>
          </div>
        </el-card>
      </el-col>

      <!-- Issues & Sessions Panel -->
      <el-col :xs="24" :md="8">
        <!-- Issues list -->
        <el-card class="issues-card" shadow="never" style="margin-bottom: 16px">
          <template #header>
            <div class="card-header">
              <span class="title-with-icon"><el-icon><Warning /></el-icon>发现问题</span>
              <el-badge v-if="issues.length > 0" :value="issues.length" type="warning" />
            </div>
          </template>

          <div v-if="issues.length === 0" class="issues-empty">
            <p style="color: var(--nb-text-muted); text-align: center; font-size: 13px">评审完成后显示问题列表</p>
          </div>

          <div v-for="(issue, idx) in issues" :key="idx" class="issue-item">
            <div class="issue-header">
              <el-tag :type="getSeverityType(issue.severity)" size="small">
                {{ severityLabel(issue.severity) }}
              </el-tag>
              <el-tag type="info" size="small" style="margin-left: 4px">
                {{ categoryLabel(issue.category) }}
              </el-tag>
            </div>
            <div class="issue-title">{{ issue.title }}</div>
            <div v-if="issue.suggestion" class="issue-suggestion">
              {{ issue.suggestion }}
            </div>
          </div>
        </el-card>

        <!-- Consensus -->
        <el-card v-if="consensusText" class="consensus-card" shadow="never" style="margin-bottom: 16px">
          <template #header>
            <span class="title-with-icon"><el-icon><Finished /></el-icon>主持人综合报告</span>
          </template>
          <div class="consensus-text" v-html="formatContent(consensusText)" />
        </el-card>

        <!-- Past Sessions -->
        <el-card class="sessions-card" shadow="never">
          <template #header>
            <div class="card-header">
              <span class="title-with-icon"><el-icon><Tickets /></el-icon>历史评审</span>
              <el-button link size="small" @click="loadSessions">刷新</el-button>
            </div>
          </template>
          <div v-if="sessions.length === 0" style="color: var(--nb-text-muted); font-size: 13px; text-align: center">
            暂无历史评审
          </div>
          <div
            v-for="s in sessions"
            :key="s.id"
            class="session-item"
            @click="loadSession(s.id)"
          >
            <div>
              <el-tag :type="sessionStatusType(s.status)" size="small">
                {{ sessionStatusLabel(s.status) }}
              </el-tag>
              <span style="margin-left: 8px; font-size: 12px">{{ scopeLabel(s.review_scope) }}</span>
            </div>
            <div style="font-size: 11px; color: var(--nb-text-muted); margin-top: 4px">
              {{ formatTime(s.created_at) }}
            </div>
          </div>
        </el-card>
      </el-col>
    </el-row>
  </div>
</template>

<script setup lang="ts">
import { ref, reactive, nextTick, onMounted } from 'vue'
import { useRoute } from 'vue-router'
import { agentReviewApi, chapterApi, getApiErrorMessage } from '@/api/index'
import { ElMessage } from 'element-plus'
import { renderRichText } from '@/utils/richText'

const route = useRoute()
const projectId = route.params.projectId as string

// Form state
const form = reactive({ scope: 'full', targetId: '', rounds: 3 })

// Chat state
const messages = ref<any[]>([])
const issues = ref<any[]>([])
const consensusText = ref('')
const isStreaming = ref(false)
const currentAgentName = ref('')
const chatScroll = ref<HTMLElement>()

// Data
const chapters = ref<any[]>([])
const sessions = ref<any[]>([])

let abortController: AbortController | null = null

const agentLegend = [
  { role: 'outline_critic', label: '大纲批评家', color: '#4e79a7', bg: 'rgba(78, 121, 167, 0.12)', border: '#4e79a7' },
  { role: 'timeline_inspector', label: '时间线审核员', color: '#59a14f', bg: 'rgba(89, 161, 79, 0.12)', border: '#59a14f' },
  { role: 'plot_coherence', label: '剧情连贯性专家', color: '#f28e2b', bg: 'rgba(242, 142, 43, 0.12)', border: '#f28e2b' },
  { role: 'character_analyst', label: '角色设计分析师', color: '#af7aa1', bg: 'rgba(175, 122, 161, 0.12)', border: '#af7aa1' },
  { role: 'devils_advocate', label: '反方审稿人', color: '#e15759', bg: 'rgba(225, 87, 89, 0.12)', border: '#e15759' },
  { role: 'moderator', label: '主持人', color: '#edc949', bg: 'rgba(237, 201, 73, 0.12)', border: '#edc949' },
]

const agentColorMap: Record<string, string> = Object.fromEntries(agentLegend.map(a => [a.role, a.color]))

function getAgentColor(role: string) {
  return agentColorMap[role] ?? '#6d6d6d'
}

function getRoleClass(role: string) {
  return `role-${role.replace(/_/g, '-')}`
}

function getTagType(tag: string) {
  const map: Record<string, string> = {
    issue: 'danger', suggestion: 'success', agreement: 'info',
    disagreement: 'warning', final: 'primary', consensus: 'success',
  }
  return map[tag] ?? 'info'
}

function getTagLabel(tag: string) {
  const map: Record<string, string> = {
    issue: '问题', suggestion: '建议', agreement: '认同',
    disagreement: '质疑', final: '终轮', consensus: '共识',
  }
  return map[tag] ?? tag
}

function getSeverityType(sev: string) {
  return sev === 'critical' ? 'danger' : sev === 'major' ? 'warning' : 'info'
}

function severityLabel(sev: string) {
  return sev === 'critical' ? '严重' : sev === 'major' ? '主要' : '次要'
}

function categoryLabel(cat: string) {
  const m: Record<string, string> = { outline: '大纲', timeline: '时间线', plot: '剧情', character: '角色', general: '综合' }
  return m[cat] ?? cat
}

function scopeLabel(scope: string) {
  return scope === 'full' ? '完整项目' : scope === 'blueprint' ? '蓝图' : '章节'
}

function sessionStatusLabel(status: string) {
  if (status === 'completed') return '已完成'
  if (status === 'failed') return '失败'
  return '进行中'
}

function sessionStatusType(status: string) {
  if (status === 'completed') return 'success'
  if (status === 'failed') return 'danger'
  return 'warning'
}

function formatTime(iso: string) {
  return new Date(iso).toLocaleString('zh-CN')
}

function formatContent(text: string) {
  return renderRichText(text)
}

async function scrollToBottom() {
  await nextTick()
  if (chatScroll.value) {
    chatScroll.value.scrollTop = chatScroll.value.scrollHeight
  }
}

async function startReview() {
  if (form.scope === 'chapter' && !form.targetId) {
    ElMessage.warning('请先选择目标章节')
    return
  }

  messages.value = []
  issues.value = []
  consensusText.value = ''
  isStreaming.value = true
  currentAgentName.value = ''

  abortController = new AbortController()

  agentReviewApi.stream(
    projectId,
    { scope: form.scope, target_id: form.scope === 'chapter' ? form.targetId : undefined, rounds: form.rounds },
    (msg: any) => {
      if (msg.agent === 'moderator') {
        consensusText.value = msg.content
      }
      currentAgentName.value = msg.agent_name ?? ''
      messages.value.push(msg)
      scrollToBottom()
    },
    async () => {
      isStreaming.value = false
      currentAgentName.value = ''
      // Load the latest session to get structured issues
      await loadSessions()
      if (sessions.value.length > 0) {
        const sess = await agentReviewApi.get(sessions.value[0].id)
        if (sess.data?.issues) issues.value = sess.data.issues
      }
    },
    (error: unknown) => {
      isStreaming.value = false
      currentAgentName.value = ''
      const message = error instanceof Error ? error.message : String(error || '评审失败')
      ElMessage.error(message)
      void loadSessions()
    },
    abortController.signal,
  )
}

function stopReview() {
  abortController?.abort()
  isStreaming.value = false
}

async function loadSessions() {
  try {
    const res = await agentReviewApi.list(projectId)
    sessions.value = res.data ?? []
  } catch (error) {
    ElMessage.error(getApiErrorMessage(error, '加载评审会话失败'))
  }
}

async function loadSession(id: string) {
  try {
    const res = await agentReviewApi.get(id)
    const data = res.data
    messages.value = data.messages ?? []
    issues.value = data.issues ?? []
    if (data.consensus) consensusText.value = data.consensus
    scrollToBottom()
  } catch (error) {
    ElMessage.error(getApiErrorMessage(error, '加载历史评审失败'))
  }
}

function exportReport() {
  const lines: string[] = ['# 多智能体评审报告\n']
  for (const msg of messages.value) {
    lines.push(`## [第${msg.round}轮] ${msg.agent_name}`)
    lines.push(msg.content)
    lines.push('')
  }
  lines.push('---\n## 主持人综合报告')
  lines.push(consensusText.value)

  const blob = new Blob([lines.join('\n')], { type: 'text/markdown' })
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = `agent-review-${Date.now()}.md`
  a.click()
  URL.revokeObjectURL(url)
}

onMounted(async () => {
  try {
    const res = await chapterApi.listMetadata(projectId)
    chapters.value = res.data.data ?? []
  } catch (error) {
    ElMessage.error(getApiErrorMessage(error, '加载章节列表失败'))
  }
  await loadSessions()
})
</script>

<style scoped>
.agent-review-page {
  padding: 0;
  max-width: 1480px;
}

.config-card {
  margin-bottom: 12px;
}

.card-header {
  display: flex;
  align-items: center;
  gap: 12px;
}

.title-with-icon {
  display: inline-flex;
  align-items: center;
  gap: 5px;
}

.agent-legend {
  margin-bottom: 16px;
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}

.chat-card {
  height: calc(100vh - 280px);
  display: flex;
  flex-direction: column;
}

.chat-card :deep(.el-card__body) {
  flex: 1;
  overflow: hidden;
  padding: 0;
}

.chat-container {
  height: 100%;
  overflow-y: auto;
  padding: 16px;
}

.chat-empty {
  display: flex;
  align-items: center;
  justify-content: center;
  height: 200px;
}

.message-item {
  margin-bottom: 10px;
  padding: 10px 12px;
  border-radius: 2px;
  border-left: 4px solid transparent;
  background: var(--nb-pane-bg);
  animation: slideIn 0.3s ease;
}

.message-item.role-outline-critic      { border-left-color: #4e79a7; background: rgba(78, 121, 167, 0.09); }
.message-item.role-timeline-inspector  { border-left-color: #59a14f; background: rgba(89, 161, 79, 0.09); }
.message-item.role-plot-coherence      { border-left-color: #f28e2b; background: rgba(242, 142, 43, 0.09); }
.message-item.role-character-analyst   { border-left-color: #af7aa1; background: rgba(175, 122, 161, 0.09); }
.message-item.role-devils-advocate     { border-left-color: #e15759; background: rgba(225, 87, 89, 0.09); }
.message-item.role-moderator           { border-left-color: #edc949; background: rgba(237, 201, 73, 0.09); }

.message-header {
  display: flex;
  align-items: center;
  gap: 6px;
  margin-bottom: 8px;
}

.agent-name {
  font-weight: 600;
  font-size: 14px;
}

.round-badge {
  margin-left: auto;
  font-size: 11px;
  color: var(--nb-text-muted);
}

.message-content {
  font-size: 14px;
  line-height: 1.7;
  color: var(--nb-text-primary);
}

.typing-indicator {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 8px 16px;
  color: var(--nb-text-muted);
  font-size: 13px;
}

.thinking-indicator {
  display: flex;
  align-items: center;
  gap: 8px;
  justify-content: center;
  padding: 40px;
  color: var(--nb-text-muted);
}

.dots span {
  animation: blink 1.4s infinite;
  font-size: 20px;
}
.dots span:nth-child(2) { animation-delay: 0.2s; }
.dots span:nth-child(3) { animation-delay: 0.4s; }

.spin {
  animation: spin 1s linear infinite;
}

.issues-card {
  max-height: 320px;
  overflow-y: auto;
}

.issues-card :deep(.el-card__body) {
  overflow-y: auto;
  max-height: 260px;
}

.issue-item {
  padding: 8px 0;
  border-bottom: 1px solid var(--nb-divider);
}
.issue-item:last-child { border-bottom: none; }

.issue-header {
  margin-bottom: 4px;
}

.issue-title {
  font-size: 13px;
  color: var(--nb-text-primary);
  font-weight: 500;
  margin-top: 4px;
}

.issue-suggestion {
  font-size: 12px;
  color: var(--nb-success);
  margin-top: 4px;
}

.consensus-card :deep(.el-card__body) {
  max-height: 300px;
  overflow-y: auto;
}

.consensus-text {
  font-size: 13px;
  line-height: 1.8;
  color: var(--nb-text-primary);
}

.session-item {
  padding: 8px 0;
  border-bottom: 1px solid var(--nb-divider);
  cursor: pointer;
  transition: background 0.2s;
}
.session-item:hover { background: var(--nb-hover-bg); }
.session-item:last-child { border-bottom: none; }

.msg-fade-enter-active { transition: all 0.3s ease; }
.msg-fade-enter-from { opacity: 0; transform: translateY(10px); }

@keyframes slideIn {
  from { opacity: 0; transform: translateY(8px); }
  to   { opacity: 1; transform: translateY(0); }
}

@keyframes blink {
  0%, 80%, 100% { opacity: 0; }
  40% { opacity: 1; }
}

@keyframes spin {
  from { transform: rotate(0deg); }
  to   { transform: rotate(360deg); }
}
</style>
