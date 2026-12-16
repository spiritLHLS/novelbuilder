<template>
  <div class="chapter-detail">
    <div class="page-header">
      <div>
        <el-button text @click="goBack"><el-icon><ArrowLeft /></el-icon>返回章节列表</el-button>
        <h1 v-if="chapter">第{{ chapter.chapter_num }}章 {{ chapter.title || '' }}</h1>
      </div>
	  <div class="header-actions" v-if="chapter">
		<el-tag :type="statusType" size="large">{{ statusLabel }}</el-tag>
		<el-tag :type="postProcessStatusType" size="large" effect="plain">{{ postProcessStatusLabel }}</el-tag>
        <el-button
          v-if="chapter.status === 'draft' || chapter.status === 'needs_recheck' || chapter.status === 'generated'"
          type="success"
          :loading="approving"
          :disabled="checking || isEditing"
          @click="confirmAs正文"
        >确认为正文</el-button>
        <el-button
          v-if="chapter.status === 'draft' || chapter.status === 'needs_recheck' || chapter.status === 'generated'"
          type="warning"
          :disabled="isEditing || checking || approving"
          @click="submitReview"
        >提交审核</el-button>
        <el-button v-if="chapter.status === 'pending_review'" type="success" :loading="approving" :disabled="checking || isEditing" @click="approveChapter">通过</el-button>
        <el-button v-if="chapter.status === 'pending_review'" type="danger" :disabled="checking || approving || isEditing" @click="rejectChapter">驳回</el-button>
        <el-button
          v-if="isQualityPaused"
          type="primary"
          plain
          :loading="reconciling"
          :disabled="approving || checking || isEditing"
          @click="reconcileQualityReport()"
        ><el-icon><Refresh /></el-icon>重整证据</el-button>
		<el-tag v-if="isQualityStale" type="warning" effect="plain">审稿依据已变化，需重新质检</el-tag>
		<el-tag v-else-if="isQualityDeferred" type="info" effect="plain">质量复审待执行</el-tag>
		<el-tag
		  v-else-if="isQualityFinalized"
		  :type="isAcceptedAfterLimit || isAcceptedAfterVolumeCleanup ? 'warning' : 'success'"
		  effect="plain"
		>当前版本质检已完成</el-tag>
		<el-button v-if="!isQualityFinalized" type="info" @click="runQualityCheck()" :loading="checking" :disabled="approving || isQualityPaused || reconciling || isEditing">质量检查</el-button>
        <el-button plain @click="openBranches"><el-icon><Share /></el-icon>版本分支</el-button>
        <el-button plain @click="copyChapter" :loading="copying">复制章节</el-button>
        <el-button type="danger" plain :disabled="isEditing || checking || approving || reconciling" @click="deleteChapter">删除章节</el-button>
      </div>
    </div>

    <el-row :gutter="20" v-if="chapter" class="chapter-layout">
      <!-- Content -->
      <el-col :span="16" class="chapter-main">
        <el-card shadow="hover">
          <template #header>
            <div class="card-header">
              <div class="card-title-group">
                <span>章节内容</span>
                <span style="color: var(--nb-text-muted); font-size: 13px;">{{ chapter.word_count || 0 }} 字 | 版本 {{ chapter.version }}</span>
              </div>
              <div class="card-actions">
                <span v-if="loadingDraft" role="status">正在恢复本机草稿…</span>
                <el-button v-if="!isEditing" size="small" type="primary" plain :disabled="loadingDraft || approving || checking || reconciling || !!restoringSnapshotId" @click="startEdit">编辑正文</el-button>
                <template v-else>
                  <el-button size="small" :loading="draftClearing" :disabled="saving" @click="cancelEdit">取消</el-button>
                  <el-button size="small" type="primary" :loading="saving" :disabled="draftClearing || !!restoringSnapshotId" @click="saveEdit">保存修改</el-button>
                </template>
              </div>
            </div>
          </template>
          <div v-if="isEditing" class="chapter-editor">
            <el-input v-model="editTitle" :disabled="saving || draftClearing || !!restoringSnapshotId" class="editor-title" placeholder="章节标题" />
            <div class="memory-editor">
              <div class="card-header">
                <el-checkbox v-model="overrideSummary" :disabled="saving || draftClearing || !!restoringSnapshotId">手动校正续写摘要</el-checkbox>
                <span v-if="overrideSummary" :class="{ 'summary-error': !validSummary }">{{ summaryLength }} / 900 字</span>
              </div>
              <p v-if="!overrideSummary">修改正文时自动生成摘要。若人物位置、知情范围或物品归属有误，可勾选后修正。</p>
              <template v-else>
                <el-input v-model="editSummary" class="summary-input" type="textarea" :rows="7" aria-label="续写摘要"
                  :disabled="saving || draftClearing || !!restoringSnapshotId" placeholder="记录已发生的事件、人物最新状态、未决线索和章末位置" />
                <p>此摘要会随当前正文保存并用于后续创作。修改后会保留旧版快照，需要重新质检。</p>
              </template>
            </div>
            <div class="editor-toolbar">
              <el-radio-group v-model="editorMode" size="small">
                <el-radio-button value="source">编辑</el-radio-button>
                <el-radio-button value="preview">预览</el-radio-button>
              </el-radio-group>
            </div>
            <el-input
              v-if="editorMode === 'source'"
              v-model="editContent"
              :disabled="saving || draftClearing || !!restoringSnapshotId"
              type="textarea"
              :rows="26"
              resize="vertical"
              placeholder="输入章节正文"
            />
            <div v-else class="editor-preview rich-text" v-html="renderRichText(editContent)"></div>
          </div>
          <div v-else class="chapter-content rich-text" v-html="renderedContent"></div>
          <details v-if="!isEditing && chapter.summary" class="chapter-memory">
            <summary>续写摘要</summary>
            <p>{{ chapter.summary }}</p>
          </details>
        </el-card>
      </el-col>

      <!-- Side Panel -->
      <el-col :span="8" class="chapter-side">
        <!-- Chapter Info -->
        <el-card shadow="hover">
          <template #header><span>章节信息</span></template>
          <el-descriptions :column="1" size="small" border>
            <el-descriptions-item label="章节号">{{ chapter.chapter_num }}</el-descriptions-item>
            <el-descriptions-item label="字数">{{ chapter.word_count || 0 }}</el-descriptions-item>
            <el-descriptions-item label="版本">{{ chapter.version }}</el-descriptions-item>
			<el-descriptions-item label="状态">
			  <el-tag :type="statusType" size="small">{{ statusLabel }}</el-tag>
			</el-descriptions-item>
			<el-descriptions-item label="后处理">
			  <el-tag :type="postProcessStatusType" size="small" effect="plain">{{ postProcessStatusLabel }}</el-tag>
			</el-descriptions-item>
			<el-descriptions-item v-if="chapter.post_processed_at" label="结算时间">
			  {{ formatDate(chapter.post_processed_at) }}
			</el-descriptions-item>
            <el-descriptions-item label="创建时间">{{ formatDate(chapter.created_at) }}</el-descriptions-item>
            <el-descriptions-item label="更新时间">{{ formatDate(chapter.updated_at) }}</el-descriptions-item>
          </el-descriptions>
        </el-card>

        <el-card shadow="hover" style="margin-top: 16px;">
          <template #header>
            <div class="card-header">
              <span>AI 辅助</span>
              <el-tag v-if="aiSessionId" size="small" type="info">{{ aiSessionId.slice(0, 8) }}</el-tag>
            </div>
          </template>
          <div class="ai-panel">
            <el-input
              v-model="aiPrompt"
              type="textarea"
              :rows="3"
              resize="vertical"
              placeholder="向 AI 询问本章问题，或要求局部润色、补情绪、补动作"
            />
            <div class="ai-actions">
              <el-button size="small" type="primary" :loading="aiRunning" @click="askChapterAI('chat')">
                询问本章
              </el-button>
              <el-button size="small" :loading="aiRunning" @click="askChapterAI('continue')">
                续写一段
              </el-button>
              <el-button size="small" :disabled="!aiOutput.trim()" @click="appendAIToDraft">
                追加到草稿
              </el-button>
            </div>
            <el-alert
              v-if="aiError"
              :title="aiError"
              type="warning"
              :closable="false"
              show-icon
            />
            <div v-if="aiOutput" class="ai-output">{{ aiOutput }}</div>
          </div>
        </el-card>

        <el-card v-if="generationPrompt" shadow="hover" style="margin-top: 16px;">
          <template #header>
            <div class="card-header">
              <span>本版本生成 Prompt</span>
              <el-tag v-if="generationMetadata?.llm?.model" size="small" type="info" effect="plain">
                {{ generationMetadata.llm.model }}
              </el-tag>
            </div>
          </template>
          <div v-if="generationMetadata?.generated_at" class="prompt-timestamp">
            {{ formatDate(generationMetadata.generated_at) }}
          </div>
          <el-collapse>
            <el-collapse-item name="system" title="System Prompt">
              <pre class="prompt-content">{{ generationPrompt.system }}</pre>
            </el-collapse-item>
            <el-collapse-item name="user" title="User Prompt">
              <pre class="prompt-content">{{ generationPrompt.user }}</pre>
            </el-collapse-item>
          </el-collapse>
        </el-card>

        <!-- Quality Report -->
        <el-card shadow="hover" style="margin-top: 16px;" v-if="hasQualityReport">
          <template #header>
            <div class="card-header">
              <span>质量报告</span>
              <el-tag v-if="isQualityDeferred" type="info" size="small">待复审</el-tag>
              <el-tag v-else-if="hasQualityMetrics" :type="isQualityStale || isAcceptedAfterLimit || isAcceptedAfterVolumeCleanup ? 'warning' : qualityReportPassesApproval(qualityReport, chapter || undefined) ? 'success' : 'warning'" size="small">
                {{ Number(qualityReport.overall_score).toFixed(1) }} 分
              </el-tag>
              <el-tag v-else type="info" size="small">暂无评分</el-tag>
            </div>
          </template>

          <el-alert
            v-if="qualityGate"
            :title="qualityGateTitle"
            :description="qualityGateDescription"
            :type="isQualityStale ? 'warning' : isQualityDeferred ? 'info' : isQualityPaused ? 'error' : qualityReport.pass ? 'success' : 'warning'"
            :closable="false"
            show-icon
            style="margin-bottom: 16px;"
          />

          <div v-if="latestQualityReconciliation?.recovered?.length" class="reconciliation-audit">
            <div class="reconciliation-heading">
              <strong>证据重整记录</strong>
              <el-tag size="small" type="success">
                {{ latestQualityReconciliation.recovered.length }} 项
              </el-tag>
            </div>
            <div
              v-for="item in latestQualityReconciliation.recovered"
              :key="`${latestQualityReconciliation.reconciled_at}-${item.location}`"
              class="reconciliation-item"
            >
              <div class="reconciliation-contract">
                <el-tag size="small" effect="plain">{{ item.location }}</el-tag>
                <span>{{ item.requirement }}</span>
              </div>
              <blockquote>{{ item.evidence }}</blockquote>
            </div>
          </div>

          <div v-if="hasQualityMetrics" class="score-grid">
            <div class="score-item" v-for="(score, role) in qualityReport.scores" :key="role">
              <div class="score-label">{{ roleLabel(role as unknown as string) }}</div>
              <el-progress :percentage="(score as number) * 10" :color="scoreColor(score as number)"
                :stroke-width="8" />
            </div>
          </div>

          <div v-if="qualityReport?.reward_events?.length" class="reward-evidence">
            <div class="reward-evidence-header">
              <h4>回报证据</h4>
              <el-tag size="small" type="info">{{ qualityReport.reward_event_count }} 项</el-tag>
            </div>
            <div class="reward-event-list">
              <div v-for="(reward, index) in qualityReport.reward_events" :key="`${index}-${reward.location}`" class="reward-event">
                <div class="reward-event-title">
                  <el-tag size="small" effect="plain">{{ reward.location || '位置未标注' }}</el-tag>
                  <strong>{{ reward.event || '行动未标注' }}</strong>
                </div>
                <dl class="reward-event-details">
                  <div>
                    <dt>结果</dt>
                    <dd>{{ reward.result || '-' }}</dd>
                  </div>
                  <div>
                    <dt>代价</dt>
                    <dd>{{ reward.cost || '-' }}</dd>
                  </div>
                  <div>
                    <dt>原文</dt>
                    <dd>{{ reward.evidence || '-' }}</dd>
                  </div>
                </dl>
              </div>
            </div>
          </div>

          <el-divider v-if="!isQualityDeferred" />

          <div v-if="!isQualityDeferred && qualityReport.issues?.length">
            <h4 style="color: var(--nb-danger); margin-bottom: 8px;">发现问题</h4>
            <div v-for="(issue, i) in qualityReport.issues" :key="i" class="issue-item">
              <el-tag :type="issue.severity === 'critical' ? 'danger' : 'warning'" size="small">
                {{ issue.severity === 'critical' ? '严重' : '警告' }}
              </el-tag>
              <span>{{ issue.message || issue.description || '-' }}</span>
            </div>
          </div>
          <el-result v-else-if="hasQualityMetrics" icon="success" title="质量良好" sub-title="未发现明显问题" />
          <el-empty v-else-if="!isQualityDeferred" description="暂无有效质量评分" :image-size="56" />
        </el-card>

        <!-- Review History -->
        <el-card shadow="hover" style="margin-top: 16px;">
          <template #header><span>审核记录</span></template>
          <el-timeline v-if="reviews.length">
            <el-timeline-item
              v-for="r in reviews" :key="r.id"
              :type="r.decision === 'approved' ? 'success' : r.decision === 'rejected' ? 'danger' : 'primary'"
              :timestamp="formatDate(r.created_at)" placement="top">
              <div class="review-item">
                <el-tag :type="r.decision === 'approved' ? 'success' : 'danger'" size="small">
                  {{ r.decision === 'approved' ? '通过' : '驳回' }}
                </el-tag>
                <span>{{ r.role_name }}</span>
              </div>
              <p v-if="r.comment" class="review-comment">{{ r.comment }}</p>
            </el-timeline-item>
          </el-timeline>
          <el-empty v-else description="暂无审核记录" :image-size="60" />
        </el-card>

        <el-card shadow="hover" style="margin-top: 16px;">
          <template #header>
            <div class="card-header">
              <span>最近版本</span>
              <el-tag size="small" type="info">{{ snapshots.length }}</el-tag>
            </div>
          </template>
          <div v-loading="loadingSnapshots">
            <div v-for="snapshot in snapshots" :key="snapshot.id" class="snapshot-item">
              <div class="snapshot-main">
                <div class="snapshot-title-row">
                  <strong>V{{ snapshot.version }}</strong>
                  <el-tag size="small" effect="plain">{{ snapshotSourceLabel(snapshot.source) }}</el-tag>
                  <el-tag v-if="isQualityReviewDeferred(snapshot.quality_report)" size="small" type="info">待复审</el-tag>
                  <el-tag v-else-if="hasQualityReviewMetrics(snapshot.quality_report)" size="small" type="success">
                    {{ Number(snapshot.quality_report.overall_score).toFixed(1) }} 分
                  </el-tag>
                </div>
                <div class="snapshot-meta">{{ formatDate(snapshot.created_at) }}</div>
                <div v-if="snapshot.note" class="snapshot-note">{{ snapshot.note }}</div>
              </div>
              <div class="snapshot-actions">
                <el-button size="small" :loading="restoringSnapshotId === snapshot.id" :disabled="!!restoringSnapshotId" @click="restoreSnapshot(snapshot)">
                  恢复此版
                </el-button>
              </div>
            </div>
            <el-empty v-if="!snapshots.length && !loadingSnapshots" description="暂无版本快照" :image-size="50" />
          </div>
        </el-card>
      </el-col>
    </el-row>

    <el-skeleton v-if="!chapter" :rows="10" animated />
  </div>
</template>

<script setup lang="ts">
import { ref, computed, watch, onMounted, onUnmounted } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { ElMessage, ElMessageBox } from 'element-plus'
import { agentApi, chapterApi, getAgentErrorMessage, getApiErrorMessage, qualityApi, taskApi, type ChapterRecord, type SSEConnection } from '@/api'
import { renderRichText } from '@/utils/richText'
import { hasQualityReviewMetrics, isQualityReviewDeferred, isQualityReportCurrent, qualityReportPassesApproval } from '@/utils/qualityReport'
import { useAuthStore } from '@/stores/auth'
import { isDSHEmbed, syncDSHChapterDraft } from '@/utils/dshEmbed'
import { chapterDraftKey, draftForEditor, readChapterDraft } from '@/utils/chapterDraft'

const route = useRoute()
const router = useRouter()
const projectId = route.params.projectId as string
const chapterId = route.params.chapterId as string

const chapter = ref<ChapterRecord | null>(null)
const qualityReport = ref<any>(null)
const reviews = ref<any[]>([])
const snapshots = ref<any[]>([])
const checking = ref(false)
const reconciling = ref(false)
const approving = ref(false)
const isEditing = ref(false)
const saving = ref(false)
const copying = ref(false)
const loadingSnapshots = ref(false)
const restoringSnapshotId = ref('')
const editTitle = ref('')
const editContent = ref('')
const editSummary = ref('')
const overrideSummary = ref(false)
const summaryLength = computed(() => Array.from(editSummary.value.trim()).length)
const validSummary = computed(() => summaryLength.value > 0 && summaryLength.value <= 900)
const editVersion = ref(0)
const loadingDraft = ref(false)
const draftClearing = ref(false)
const draftUserId = useAuthStore().userId
const draftKey = isDSHEmbed() && draftUserId ? chapterDraftKey(draftUserId, chapterId) : ''
let draftTimer: ReturnType<typeof setTimeout> | undefined
let draftWarning = false
const draftWriterId = crypto.randomUUID()
let lastDraftId: string | undefined
function warnDraft(message = '无法保存本机草稿，请及时保存或复制正文') {
  if (!draftWarning) { draftWarning = true; ElMessage.warning(message) }
}
function flushDraft() {
  clearTimeout(draftTimer)
  if (!draftKey || !isEditing.value || draftClearing.value) return
  const value = { id: draftWriterId, title: editTitle.value, content: editContent.value, version: editVersion.value,
    ...(overrideSummary.value ? { summaryOverride: editSummary.value } : {}) }
  lastDraftId = value.id
  try { localStorage.setItem(draftKey, JSON.stringify(value)) } catch { warnDraft() }
  void syncDSHChapterDraft({ op: 'put', userId: draftUserId, chapterId, value }).then(result => {
    if (!result.persistent) warnDraft('请升级到 v2.1.1 以支持 DSH 重启后的草稿恢复；请及时保存正文')
  }).catch(() => warnDraft())
}
async function clearDraft() {
  clearTimeout(draftTimer)
  if (draftKey && lastDraftId) await syncDSHChapterDraft({ op: 'remove', userId: draftUserId, chapterId, expectedId: lastDraftId })
  if (draftKey) { try { localStorage.removeItem(draftKey) } catch { /* Storage may be disabled. */ } }
  lastDraftId = undefined
}
watch([editTitle, editContent, editSummary, overrideSummary, isEditing], () => {
  clearTimeout(draftTimer)
  if (isEditing.value) draftTimer = setTimeout(flushDraft, 300)
})
onMounted(() => { window.addEventListener('pagehide', flushDraft); window.addEventListener('beforeunload', flushDraft); window.addEventListener('dsh-before-session-end', flushDraft) })
onUnmounted(() => {
  flushDraft(); clearTimeout(draftTimer)
  window.removeEventListener('pagehide', flushDraft); window.removeEventListener('beforeunload', flushDraft)
  window.removeEventListener('dsh-before-session-end', flushDraft)
})
const editorMode = ref<'source' | 'preview'>('source')
const aiPrompt = ref('')
const aiOutput = ref('')
const aiRunning = ref(false)
const aiSessionId = ref('')
const aiError = ref('')
let aiEventSource: SSEConnection | null = null
let qualityPollGeneration = 0

const statusType = computed(() => {
  if (chapter.value?.status === 'approved' && (chapter.value.quality_review_stale || isQualityStale.value)) return 'warning'
  const m: Record<string, string> = {
    draft: 'info', generated: 'info', pending_review: 'warning', approved: 'success', rejected: 'danger', needs_recheck: 'warning',
  }
	return (m[chapter.value?.status || ''] || 'info') as any
})

const statusLabel = computed(() => {
  if (chapter.value?.status === 'approved' && (chapter.value.quality_review_stale || isQualityStale.value)) return '待复检'
  const m: Record<string, string> = {
    draft: '草稿', generated: '草稿', pending_review: '待审核', approved: '正文', rejected: '已驳回', needs_recheck: '待复核',
  }
	const status = chapter.value?.status || ''
	return m[status] || status
})

const postProcessStatusType = computed(() => {
	const m: Record<string, string> = {
		not_required: 'info', pending: 'warning', processing: 'primary', completed: 'success', failed: 'danger',
	}
	return (m[chapter.value?.post_process_status || ''] || 'info') as any
})

const postProcessStatusLabel = computed(() => {
	const m: Record<string, string> = {
		not_required: '无需结算', pending: '待结算', processing: '结算中', completed: '已结算', failed: '结算失败',
	}
	const status = chapter.value?.post_process_status || ''
	return m[status] || status || '未知'
})

const renderedContent = computed(() => {
  return renderRichText(chapter.value?.content || '')
})

const generationMetadata = computed<Record<string, any> | null>(() => {
  const raw = chapter.value?.gen_params
  if (!raw) return null
  if (typeof raw === 'object') return raw
  try {
    return JSON.parse(raw)
  } catch {
    return null
  }
})

const generationPrompt = computed<{ system: string; user: string } | null>(() => {
  const prompt = generationMetadata.value?.prompt
  if (!prompt || typeof prompt.system !== 'string' || typeof prompt.user !== 'string') return null
  return { system: prompt.system, user: prompt.user }
})

const qualityGate = computed(() => qualityReport.value?.generation_control || null)

const hasQualityReport = computed(() => Boolean(qualityReport.value && Object.keys(qualityReport.value).length))

const isQualityDeferred = computed(() => isQualityReviewDeferred(qualityReport.value))

const hasQualityMetrics = computed(() => hasQualityReviewMetrics(qualityReport.value))

const isQualityStale = computed(() => hasQualityMetrics.value && !isQualityReportCurrent(qualityReport.value, chapter.value || undefined))

const isQualityPaused = computed(() => !isQualityStale.value && Boolean(qualityGate.value?.paused))

const isAcceptedAfterLimit = computed(() => !isQualityDeferred.value && qualityGate.value?.state === 'accepted_after_limit')

const isAcceptedAfterVolumeCleanup = computed(() => qualityGate.value?.state === 'accepted_after_volume_cleanup')

const isQualityFinalized = computed(() => qualityReportPassesApproval(qualityReport.value, chapter.value || undefined))

const latestQualityReconciliation = computed(() => {
  const entries = qualityReport.value?.reconciliations
  return Array.isArray(entries) && entries.length ? entries[entries.length - 1] : null
})

const qualityGateTitle = computed(() => {
  if (isQualityStale.value) return '历史审稿报告已失效'
  if (!qualityGate.value) return ''
  if (isQualityDeferred.value) return '正文已生成，质量复审后置'
  if (qualityGate.value.paused) {
    return `终稿尝试已用尽（${qualityGate.value.attempt_count}/${qualityGate.value.max_attempts}）`
  }
  if (isAcceptedAfterLimit.value) {
    return `已采用第 ${qualityGate.value.attempt_count}/${qualityGate.value.max_attempts} 稿`
  }
  if (isAcceptedAfterVolumeCleanup.value) {
    return '卷末逐句清理版已采用'
  }
  if ((qualityGate.value.attempt_count || 0) > 1) {
    return `当前为第 ${qualityGate.value.attempt_count}/${qualityGate.value.max_attempts} 次终稿尝试`
  }
  return qualityReport.value?.pass ? '当前版本已通过质量门禁' : '当前版本未通过质量门禁'
})

const qualityGateDescription = computed(() => {
  if (isQualityStale.value) return '正文或创作依据已修改，以下评分属于旧审稿，需重新检查当前版本。'
  if (!qualityGate.value) return ''
  if (isQualityDeferred.value) {
    return '当前记录只表示全文优先生成已完成，不包含短审评分或 AI 检测结论。'
  }
  if (qualityGate.value.paused) {
    return '最近几版已保留在下方，恢复其中一个版本后可以继续手动修改，再重新执行质量检查。'
  }
  if (isAcceptedAfterLimit.value) {
    const issues = Array.isArray(qualityGate.value.last_issues) ? qualityGate.value.last_issues : []
    return issues.length
      ? `整章不再重写；卷末将按句处理：${issues.join('；')}`
      : '整章不再重写；剩余文风问题将在卷末逐句清理。'
  }
  if (isAcceptedAfterVolumeCleanup.value) {
    const issues = Array.isArray(qualityGate.value.last_issues) ? qualityGate.value.last_issues : []
    return issues.length
      ? `不再进行整章重写；长期审查将核验：${issues.join('；')}`
      : '不再进行整章重写；后续由长期审查核验跨章影响。'
  }
  if (Array.isArray(qualityGate.value.last_issues) && qualityGate.value.last_issues.length) {
    return qualityGate.value.last_issues.join('；')
  }
  return qualityGate.value.recommended_action || ''
})

function formatDate(d: string) {
  return d ? new Date(d).toLocaleString('zh-CN') : '-'
}

function roleLabel(role: string) {
  const m: Record<string, string> = {
    editor: '编辑', reader: '读者', logic_reviewer: '逻辑审核', anti_ai: '反AI检测',
  }
  return m[role] || role
}

function scoreColor(score: number) {
  if (score >= 8) return '#67c23a'
  if (score >= 6) return '#e6a23c'
  return '#f56c6c'
}

async function loadChapter() {
  try {
    const res = await chapterApi.get(projectId, chapterId)
    chapter.value = res.data.data
    if (!isEditing.value && chapter.value) {
      editTitle.value = chapter.value.title || ''
      editContent.value = chapter.value.content || ''
      editSummary.value = chapter.value.summary || ''
      overrideSummary.value = false
      let draft = draftKey ? readChapterDraft(draftUserId, chapterId) : null
      if (draftKey) {
        loadingDraft.value = true
        try {
          const saved = await syncDSHChapterDraft({ op: 'get', userId: draftUserId, chapterId })
          draft = draftForEditor(draft, saved.value)
        } catch { warnDraft('无法读取 DSH 草稿，请检查连接后重试，或及时保存当前内容') }
        finally { loadingDraft.value = false }
      }
      if (isEditing.value) return
      lastDraftId = draft?.id
      if (draft && (draft.title !== editTitle.value || draft.content !== editContent.value ||
          (draft.summaryOverride !== undefined && draft.summaryOverride !== editSummary.value))) {
        editTitle.value = draft.title; editContent.value = draft.content; editVersion.value = draft.version
        overrideSummary.value = draft.summaryOverride !== undefined
        editSummary.value = draft.summaryOverride ?? editSummary.value
        isEditing.value = true
        ElMessage.warning(draft.version === chapter.value.version ? '已恢复本机未保存草稿' : '已恢复本机草稿，但服务器正文已更新。请核对版本，保存仍会检查冲突。')
      } else if (draft) await clearDraft().catch(() => warnDraft('本机草稿清理失败，请重试'))
    }
    if (chapter.value?.quality_report) {
      qualityReport.value = chapter.value.quality_report
    }
    reviews.value = chapter.value?.reviews || []
  } catch (error) {
    ElMessage.error(getApiErrorMessage(error, '加载章节失败'))
  }
}

async function loadSnapshots() {
  loadingSnapshots.value = true
  try {
    const res = await chapterApi.listSnapshots(projectId, chapterId)
    snapshots.value = res.data.data || []
  } catch (error) {
    snapshots.value = []
    ElMessage.error(getApiErrorMessage(error, '加载章节快照失败'))
  } finally {
    loadingSnapshots.value = false
  }
}

onMounted(async () => {
  await Promise.all([loadChapter(), loadSnapshots()])
})

onUnmounted(() => {
  qualityPollGeneration++
  if (aiEventSource) aiEventSource.close()
})

function goBack() {
  router.push({ name: 'chapters', params: { projectId } })
}

function openBranches() {
  router.push({ name: 'chapter-branches', params: { projectId, chapterId } })
}

async function submitReview() {
	const current = chapter.value
	if (!current) return
  try {
    await chapterApi.submitReview(projectId, chapterId)
	if (chapter.value?.id === current.id) chapter.value.status = 'pending_review'
    ElMessage.success('已提交审核')
  } catch (error) { ElMessage.error(getApiErrorMessage(error, '提交审核失败')) }
}

async function confirmAs正文() {
  await approveCurrentChapter('confirmed as final text', '已确认为正文', '确认失败')
}

async function approveChapter() {
  await approveCurrentChapter('', '章节已通过', '审核通过失败')
}

async function approveCurrentChapter(comment: string, successMessage: string, fallbackMessage: string) {
  if (!chapter.value || approving.value) return
  approving.value = true
  try {
    let report = qualityReport.value
    if (!qualityReportPassesApproval(report, chapter.value)) {
      report = !isQualityStale.value && report?.generation_control?.paused
        ? await reconcileQualityReport()
        : await runQualityCheck()
      if (!report) return
    }
    if (!qualityReportPassesApproval(report, chapter.value)) {
      ElMessage.warning('当前版本未通过完整质量审查，请先修复阻断问题')
      return
    }
	const response = await chapterApi.approve(projectId, chapterId, comment, chapter.value.version)
	chapter.value.status = 'approved'
	chapter.value.version = Number(response.data.version) || chapter.value.version + 1
	chapter.value.post_process_status = response.data.post_process_status || 'completed'
	if (qualityReport.value) qualityReport.value.chapter_version = chapter.value.version
	chapter.value.quality_report = qualityReport.value
    ElMessage.success(successMessage)
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, fallbackMessage))
  } finally {
    approving.value = false
  }
}

async function rejectChapter() {
	const current = chapter.value
	if (!current) return
  let reason = ''
  try {
    const result = await ElMessageBox.prompt('请输入驳回原因', '驳回', { type: 'warning' })
    reason = result.value
  } catch {
    return
  }
  try {
	await chapterApi.reject(projectId, chapterId, reason, current.version)
	if (chapter.value?.id !== current.id) return
	chapter.value.status = 'rejected'
	chapter.value.version += 1
    reviews.value.unshift({
      id: Date.now().toString(), decision: 'rejected', role_name: '人工审核',
      comment: reason, created_at: new Date().toISOString(),
    })
    ElMessage.success('章节已驳回')
  } catch (error) { ElMessage.error(getApiErrorMessage(error, '驳回失败')) }
}

async function runQualityCheck(): Promise<any | null> {
  checking.value = true
  const pollGeneration = ++qualityPollGeneration
  try {
    const res = await qualityApi.runCheck(projectId, chapterId)
    if (res.status === 202 || res.data?.status === 'queued') {
      const taskID = String(res.data?.data?.id || res.data?.task_id || '').trim()
      if (!taskID) throw new Error('质量检查任务未返回任务编号')
      ElMessage.info('质量检查已进入后台任务，页面会持续等待结果')
      const task = await waitForQualityTask(taskID, pollGeneration)
      if (task.status !== 'done') {
        throw new Error(task.error_message || '质量检查任务未完成')
      }
      await loadChapter()
      if (!chapter.value?.quality_report) {
        throw new Error('质量检查任务已完成，但未找到当前版本报告')
      }
      qualityReport.value = chapter.value.quality_report
      ElMessage.success('质量检查完成')
      return qualityReport.value
    }
    qualityReport.value = res.data.data
    if (chapter.value) chapter.value.quality_report = res.data.data
    ElMessage.success(res.data.reused ? '已复用当前版本的质量报告' : '质量检查完成')
    return res.data.data
  } catch (error) {
    ElMessage.error(getApiErrorMessage(error, '质量检查失败'))
    return null
  } finally {
    checking.value = false
  }
}

async function waitForQualityTask(taskID: string, generation: number): Promise<any> {
  const deadline = Date.now() + 90 * 60 * 1000
  for (;;) {
    if (generation !== qualityPollGeneration) {
      throw new Error('页面已离开，质量检查仍在后台任务中继续')
    }
    if (Date.now() >= deadline) {
      throw new Error('质量检查等待超时，请到任务队列查看进度')
    }
    const response = await taskApi.get(taskID)
    const task = response.data.data
    if (!['pending', 'running', 'paused'].includes(task.status)) return task
    await new Promise(resolve => window.setTimeout(resolve, 2500))
  }
}

async function reconcileQualityReport(): Promise<any | null> {
  if (reconciling.value) return null
  reconciling.value = true
  try {
    const res = await qualityApi.reconcile(projectId, chapterId)
    qualityReport.value = res.data.data
    if (chapter.value) chapter.value.quality_report = res.data.data
    if (res.data.changed) {
      ElMessage.success('正文证据已重整')
    } else {
      ElMessage.info('当前报告没有可确定性恢复的问题')
    }
    return res.data.data
  } catch (error) {
    ElMessage.error(getApiErrorMessage(error, '证据重整失败'))
    return null
  } finally {
    reconciling.value = false
  }
}

function startEdit() {
  if (!chapter.value || loadingDraft.value || approving.value || checking.value || reconciling.value || restoringSnapshotId.value) return
  editTitle.value = chapter.value.title || ''
  editContent.value = chapter.value.content || ''
  editSummary.value = chapter.value.summary || ''
  overrideSummary.value = false
  editVersion.value = chapter.value.version
  editorMode.value = 'source'
  isEditing.value = true
}

async function cancelEdit() {
  if (!chapter.value || saving.value || draftClearing.value) return
  draftClearing.value = true
  try {
    await clearDraft()
    editTitle.value = chapter.value.title || ''
    editContent.value = chapter.value.content || ''
    isEditing.value = false
  } catch { ElMessage.error('本机草稿清理失败，已保留编辑内容，请重试') }
  finally { draftClearing.value = false }
}

async function saveEdit() {
  if (!chapter.value || saving.value || draftClearing.value || restoringSnapshotId.value) return
  if (overrideSummary.value && !validSummary.value) {
    ElMessage.warning('请填写 1 到 900 字的续写摘要，或取消勾选手动校正')
    return
  }
  saving.value = true
  try {
    const res = await chapterApi.update(projectId, chapterId, {
      title: editTitle.value,
      content: editContent.value,
      version: editVersion.value,
      ...(overrideSummary.value ? { summary_override: editSummary.value.trim() } : {}),
    })
    chapter.value = res.data.data
    qualityReport.value = chapter.value?.quality_report || null
    editTitle.value = chapter.value.title || ''
    editContent.value = chapter.value.content || ''
    isEditing.value = false
    await clearDraft().catch(() => warnDraft('正文已保存，本机草稿清理失败，请重试'))
    await loadSnapshots()
    ElMessage.success('章节已保存')
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '保存失败'))
  } finally {
    saving.value = false
  }
}

function buildAIPrompt(mode: 'chat' | 'continue') {
  const currentText = (isEditing.value ? editContent.value : chapter.value?.content || '').trim()
  const tail = currentText.slice(-3600)
  const userPrompt = aiPrompt.value.trim()
  const instruction = mode === 'continue'
    ? '请承接当前章节末尾，续写一段 600-1000 字的正文。保持已有文风、人物语气、视角和节奏，不要总结，不要解释。'
    : userPrompt
  return [
    `项目ID：${projectId}`,
    `章节：第${chapter.value?.chapter_num ?? ''}章 ${chapter.value?.title || ''}`,
    `当前章节末尾：\n${tail}`,
    `要求：\n${instruction}`,
  ].join('\n\n')
}

async function askChapterAI(mode: 'chat' | 'continue') {
  if (!chapter.value) return
  if (mode === 'chat' && !aiPrompt.value.trim()) {
    ElMessage.warning('请先输入要问的问题')
    return
  }
  if (aiEventSource) {
    aiEventSource.close()
    aiEventSource = null
  }
  aiRunning.value = true
  aiOutput.value = ''
  aiError.value = ''
  aiSessionId.value = ''
  const prompt = buildAIPrompt(mode)
  try {
    const res = await agentApi.run(projectId, {
      task_type: mode === 'continue' ? 'chapter_continue_inline' : 'chapter_context_chat',
      project_id: projectId,
      chapter_num: chapter.value.chapter_num,
      user_prompt: prompt,
      outline_hint: prompt.slice(0, 1200),
    })
    const sid = res.data.session_id
    aiSessionId.value = sid
    aiEventSource = agentApi.stream(
      sid,
      (payload) => {
        if (payload.token) {
          aiOutput.value += payload.token
        } else if (payload.content) {
          aiOutput.value += payload.content
        } else if (payload.text) {
          aiOutput.value += payload.text
        }
      },
      async () => {
        try {
          const st = await agentApi.status(sid)
          const finalText = st.data?.result?.final_text
          if (finalText && !aiOutput.value.trim()) {
            aiOutput.value = finalText
          }
          if (st.data?.error) {
            aiError.value = getAgentErrorMessage(st.data)
          }
        } catch (error: any) {
          aiError.value = getApiErrorMessage(error, 'AI 会话状态获取失败')
        } finally {
          aiRunning.value = false
        }
      },
    )
  } catch (error: any) {
    aiError.value = getApiErrorMessage(error, 'AI 辅助启动失败')
    aiRunning.value = false
  }
}

function appendAIToDraft() {
  if (!chapter.value || !aiOutput.value.trim() || saving.value || draftClearing.value || restoringSnapshotId.value) return
  if (!isEditing.value) startEdit()
  if (!isEditing.value) return
  const prefix = editContent.value.trim() ? '\n\n' : ''
  editContent.value = `${editContent.value}${prefix}${aiOutput.value.trim()}`
  editorMode.value = 'source'
  ElMessage.success('已追加到当前草稿')
}

function snapshotSourceLabel(source: string) {
  const labels: Record<string, string> = {
    generated: '初次生成',
    regenerated: '自动重写',
    before_regenerate: '重写前',
    before_manual_edit: '手工修改前',
    before_restore: '恢复前',
    quality_paused: '暂停快照',
    after_auto_revise: '自动修订后',
    before_auto_revise: '自动修订前',
  }
  return labels[source] || source || '版本'
}

async function restoreSnapshot(snapshot: any) {
  if (!chapter.value || saving.value || draftClearing.value || restoringSnapshotId.value) return
  const version = chapter.value.version
  restoringSnapshotId.value = snapshot.id
  try {
    await ElMessageBox.confirm(
      '恢复后会生成一个待复检的新版本，当前正文将保留为快照。未保存的编辑会丢失，确定恢复吗？',
      '恢复章节版本',
      { confirmButtonText: '恢复', cancelButtonText: '取消', type: 'warning' },
    )
    const res = await chapterApi.restoreSnapshot(projectId, chapterId, snapshot.id, version)
    chapter.value = res.data.data
    qualityReport.value = chapter.value?.quality_report || null
    editTitle.value = chapter.value?.title || ''
    editContent.value = chapter.value?.content || ''
    isEditing.value = false
    await clearDraft().catch(() => warnDraft('版本已恢复，本机草稿清理失败，请重试'))
    await loadSnapshots()
    ElMessage.success('已恢复到所选版本')
  } catch (error: any) {
    if (error === 'cancel' || error === 'close') return
    ElMessage.error(getApiErrorMessage(error, '恢复版本失败'))
  } finally {
    restoringSnapshotId.value = ''
  }
}

async function copyChapter() {
  if (!chapter.value?.content) return
  copying.value = true
  try {
    const text = `第${chapter.value.chapter_num}章 ${chapter.value.title || ''}\n\n${chapter.value.content}`.trim()
    await navigator.clipboard.writeText(text)
    ElMessage.success('章节已复制')
  } catch {
    ElMessage.error('复制失败')
  } finally {
    copying.value = false
  }
}

async function deleteChapter() {
  if (!chapter.value || saving.value || draftClearing.value || restoringSnapshotId.value) return
  const target = chapter.value
  try {
    await ElMessageBox.confirm(
      `确认删除第 ${target.chapter_num} 章《${target.title || '未命名章节'}》及其历史版本？当前仅支持删除最后一章。`,
      '删除章节',
      { type: 'warning' },
    )
  } catch {
    return
  }
  try {
    await chapterApi.delete(projectId, target.id, target.version)
    isEditing.value = false
    await clearDraft().catch(() => warnDraft('章节已删除，本机草稿清理失败，请重试'))
    ElMessage.success('章节已删除')
    goBack()
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '删除失败'))
  }
}
</script>

<style scoped>
.chapter-detail { max-width: 1400px; margin: 0 auto; }
.page-header { display: flex; justify-content: space-between; align-items: flex-start; margin-bottom: 24px; }
.page-header h1 { font-size: 22px; color: var(--nb-text-primary); margin-top: 8px; }
.header-actions { display: flex; align-items: center; justify-content: flex-end; gap: 8px; flex-wrap: wrap; }
.card-header { display: flex; justify-content: space-between; align-items: center; }
.card-title-group { display: flex; align-items: center; gap: 12px; }
.card-actions { display: flex; align-items: center; gap: 8px; }
.chapter-content { color: var(--nb-text-primary); line-height: 2; font-size: 15px; max-height: 70vh; overflow-y: auto; }
.rich-text :deep(p) { margin-bottom: 16px; text-indent: 2em; }
.rich-text :deep(h1),
.rich-text :deep(h2),
.rich-text :deep(h3) { margin: 1em 0 0.6em; }
.rich-text :deep(ul),
.rich-text :deep(ol) { margin: 0.75em 0; padding-left: 1.4em; }
.chapter-editor { display: flex; flex-direction: column; gap: 12px; }
.memory-editor, .chapter-memory { border-radius: 8px; background: var(--nb-table-header-bg); padding: 10px 14px; font-size: 13px; color: var(--nb-text-secondary); }
.memory-editor p { margin: 4px 0; line-height: 1.65; }
.summary-error { color: var(--el-color-danger); }
.chapter-memory { margin-top: 16px; }
.chapter-memory summary { cursor: pointer; color: var(--nb-text-primary); font-weight: 600; }
.chapter-memory p { white-space: pre-wrap; line-height: 1.9; overflow-wrap: anywhere; margin: 10px 0 0; }
.editor-title { margin-bottom: 4px; }
.editor-toolbar { display: flex; justify-content: flex-end; }
.editor-preview { min-height: 520px; max-height: 70vh; overflow-y: auto; border: 1px solid var(--nb-card-border); border-radius: 6px; padding: 14px; background: var(--nb-table-header-bg); }
.ai-panel { display: flex; flex-direction: column; gap: 10px; }
.ai-actions { display: flex; flex-wrap: wrap; gap: 8px; }
.ai-output { white-space: pre-wrap; line-height: 1.8; color: var(--nb-text-secondary); max-height: 320px; overflow-y: auto; border: 1px solid var(--nb-card-border); border-radius: 6px; padding: 10px; background: var(--nb-table-header-bg); }
.prompt-timestamp { color: var(--nb-text-secondary); font-size: 12px; margin-bottom: 8px; }
.prompt-content { margin: 0; max-height: 360px; overflow: auto; white-space: pre-wrap; overflow-wrap: anywhere; line-height: 1.6; color: var(--nb-text-secondary); font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace; font-size: 12px; }
.score-grid { display: grid; gap: 12px; }
.reconciliation-audit { margin-bottom: 16px; border: 1px solid var(--nb-success-border, var(--nb-card-border)); border-radius: 6px; padding: 12px; background: var(--nb-table-header-bg); }
.reconciliation-heading { display: flex; align-items: center; justify-content: space-between; gap: 8px; margin-bottom: 10px; color: var(--nb-text-primary); font-size: 13px; }
.reconciliation-item + .reconciliation-item { margin-top: 10px; padding-top: 10px; border-top: 1px solid var(--nb-divider); }
.reconciliation-contract { display: flex; align-items: flex-start; gap: 8px; color: var(--nb-text-secondary); font-size: 13px; line-height: 1.55; }
.reconciliation-contract span { min-width: 0; overflow-wrap: anywhere; }
.reconciliation-item blockquote { margin: 8px 0 0; padding-left: 10px; border-left: 3px solid var(--nb-success, #67c23a); color: var(--nb-text-primary); font-size: 13px; line-height: 1.65; overflow-wrap: anywhere; }
.score-item { }
.score-label { color: var(--nb-text-secondary); font-size: 13px; margin-bottom: 4px; }
.reward-evidence { margin-top: 16px; }
.reward-evidence-header { display: flex; align-items: center; justify-content: space-between; margin-bottom: 8px; }
.reward-evidence-header h4 { margin: 0; font-size: 14px; color: var(--nb-text-primary); }
.reward-event-list { border-top: 1px solid var(--nb-divider); }
.reward-event { padding: 12px 0; border-bottom: 1px solid var(--nb-divider); }
.reward-event-title { display: flex; align-items: flex-start; gap: 8px; }
.reward-event-title strong { min-width: 0; color: var(--nb-text-primary); font-size: 13px; line-height: 1.55; overflow-wrap: anywhere; }
.reward-event-details { display: grid; gap: 6px; margin: 10px 0 0; }
.reward-event-details > div { display: grid; grid-template-columns: 40px minmax(0, 1fr); gap: 8px; }
.reward-event-details dt { color: var(--nb-text-secondary); font-size: 12px; }
.reward-event-details dd { min-width: 0; margin: 0; color: var(--nb-text-primary); font-size: 13px; line-height: 1.55; overflow-wrap: anywhere; }
.issue-item { display: flex; align-items: flex-start; gap: 8px; margin-bottom: 8px; color: var(--nb-text-secondary); font-size: 13px; }
.review-item { display: flex; align-items: center; gap: 8px; }
.review-comment { color: var(--nb-text-muted); font-size: 13px; margin-top: 4px; }
.snapshot-item { display: flex; justify-content: space-between; gap: 12px; padding: 10px 0; border-bottom: 1px solid var(--nb-divider); }
.snapshot-item:last-child { border-bottom: none; }
.snapshot-main { min-width: 0; }
.snapshot-title-row { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.snapshot-meta { color: var(--nb-text-secondary); font-size: 12px; margin-top: 4px; }
.snapshot-note { color: var(--nb-text-secondary); font-size: 13px; margin-top: 6px; line-height: 1.5; }
.snapshot-actions { display: flex; align-items: center; }

@media (max-width: 900px) {
  .page-header {
    flex-direction: column;
    gap: 12px;
  }

  .header-actions {
    width: 100%;
    justify-content: flex-start;
  }

  .chapter-main,
  .chapter-side {
    flex: 0 0 100%;
    max-width: 100%;
  }

  .chapter-side {
    margin-top: 16px;
  }
}

@media (max-width: 520px) {
  .page-header { margin-bottom: 16px; }
  .page-header h1 { font-size: 20px; overflow-wrap: anywhere; }
  .card-header,
  .card-title-group { align-items: flex-start; flex-wrap: wrap; }
  .chapter-content { max-height: 65vh; font-size: 15px; line-height: 1.9; }
  .rich-text :deep(p) { text-indent: 0; }
  .snapshot-item { flex-direction: column; }
  .snapshot-actions { align-self: flex-end; }
}
</style>
