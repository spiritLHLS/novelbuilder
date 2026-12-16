<template>
  <div class="quality">
    <div class="page-header">
      <h1>质量监控中心</h1>
      <div class="header-actions">
        <el-button @click="runGlobalReview" :loading="longReviewRunning" :disabled="checking">
          <el-icon><RefreshRight /></el-icon>全书长审
        </el-button>
        <el-button type="primary" @click="runFullCheck" :loading="checking" :disabled="longReviewRunning">
          <el-icon><DataAnalysis /></el-icon>长短期全书复审
        </el-button>
      </div>
    </div>

    <div v-if="checking && activeRecheckTask" class="recheck-progress">
      <el-progress :percentage="recheckPercentage" :stroke-width="8" :format="formatRecheckProgress" />
      <el-tag :type="activeRecheckTask.status === 'paused' ? 'warning' : 'info'" size="small">
        {{ activeRecheckTask.status === 'paused' ? '已暂停' : recheckPhaseLabel }}
      </el-tag>
    </div>

    <div v-if="longReviewRunning && activeLongReviewTask" class="recheck-progress">
      <el-progress
        :percentage="activeLongReviewTask.status === 'pending' ? 0 : 50"
        :indeterminate="activeLongReviewTask.status === 'running'"
        :duration="3"
        :format="formatLongReviewProgress"
      />
      <el-tag :type="activeLongReviewTask.status === 'paused' ? 'warning' : 'info'" size="small">
        {{ activeLongReviewTask.status === 'paused' ? '已暂停' : '持久任务' }}
      </el-tag>
    </div>

    <VolumeAICleanupPanel :project-id="projectId" @completed="fetchReports" />

    <!-- Overview Stats -->
    <el-row :gutter="20">
      <el-col :xs="24" :sm="12" :md="6">
        <el-card shadow="hover" class="stat-card">
          <el-statistic v-if="avgScore != null" title="短审平均分" :value="avgScore" :precision="1">
            <template #suffix>/ 10</template>
          </el-statistic>
          <div v-else class="stat-empty">
            <span>短审平均分</span>
            <strong>—</strong>
            <small>暂无有效短审评分</small>
          </div>
        </el-card>
      </el-col>
      <el-col :xs="24" :sm="12" :md="6">
        <el-card shadow="hover" class="stat-card">
          <el-statistic title="短审有效章节" :value="checkedCount">
            <template #suffix>/ {{ chapterReports.length }}</template>
          </el-statistic>
          <small v-if="deferredReviewCount" class="stat-note">{{ deferredReviewCount }} 章待复审</small>
        </el-card>
      </el-col>
      <el-col :xs="24" :sm="12" :md="6">
        <el-card shadow="hover" class="stat-card">
            <el-statistic title="当前未闭环严重问题" :value="criticalCount">
            <template #prefix><el-icon style="color: #f56c6c;"><Warning /></el-icon></template>
          </el-statistic>
        </el-card>
      </el-col>
      <el-col :xs="24" :sm="12" :md="6">
        <el-card shadow="hover" class="stat-card">
          <el-statistic v-if="avgAiProb != null" title="AI概率均值" :value="avgAiProb" :precision="1">
            <template #suffix>%</template>
          </el-statistic>
          <div v-else class="stat-empty">
            <span>AI概率均值</span>
            <strong>—</strong>
            <small>暂无有效 AI 检测数据</small>
          </div>
        </el-card>
      </el-col>
    </el-row>

    <el-card shadow="hover" class="long-review-panel">
      <template #header>
        <div class="card-header">
          <span>长期审查检查点</span>
          <div v-if="longReviews.length" class="review-header-stats">
            <el-tag :type="longOpenIssueCount > 0 ? 'danger' : 'success'">未闭环 {{ longOpenIssueCount }}</el-tag>
            <el-tag type="success">已解决 {{ longResolvedIssueCount }}</el-tag>
            <el-tag type="info">检查点 {{ longReviews.length }}</el-tag>
          </div>
          <el-tag v-else type="info">暂无长期审查结果</el-tag>
        </div>
      </template>
      <PagedTable :data="longReviews" empty-text="暂无长期审查报告">
        <el-table-column type="expand" width="48">
          <template #default="{ row }">
            <div class="review-detail">
              <div class="dimension-grid">
                <div v-for="key in dimensionOrder" :key="key" class="dimension-item">
                  <span>{{ dimensionLabel(key) }}</span>
                  <strong>{{ formatOptionalScore(row.dimensions?.[key]) }}</strong>
                </div>
              </div>
              <PagedTable :data="row.issues || []" size="small" empty-text="本检查点没有长期问题" pagination-small pagination-compact>
                <el-table-column label="级别" width="90">
                  <template #default="scope">
                    <el-tag :type="severityTag(scope.row.severity)" size="small">
                      {{ severityLabel(scope.row.severity) }}
                    </el-tag>
                  </template>
                </el-table-column>
                <el-table-column label="章节" width="100">
                  <template #default="scope">
                    {{ scope.row.chapter_start }}-{{ scope.row.chapter_end }}
                  </template>
                </el-table-column>
                <el-table-column label="类型" width="110">
                  <template #default="scope">
                    <el-tag :type="scope.row.type === 'short_term_gate' ? 'danger' : 'info'" size="small">
                      {{ issueTypeLabel(scope.row.type) }}
                    </el-tag>
                  </template>
                </el-table-column>
                <el-table-column label="状态" width="90">
                  <template #default="scope">
                    <el-tooltip :content="scope.row.tracking_id || '-'" placement="top">
                      <el-tag :type="scope.row.lifecycle === 'new' ? 'danger' : 'warning'" size="small">
                        {{ lifecycleLabel(scope.row.lifecycle) }}
                      </el-tag>
                    </el-tooltip>
                  </template>
                </el-table-column>
                <el-table-column prop="message" label="问题" min-width="220" />
                <el-table-column prop="evidence" label="证据" min-width="240" />
                <el-table-column prop="suggestion" label="修复方向" min-width="240" />
              </PagedTable>
              <div v-if="row.resolved_issues?.length" class="resolved-review-list">
                <strong>本检查点已解决</strong>
                <div v-for="item in row.resolved_issues" :key="item.tracking_id" class="resolved-review-item">
                  <el-tag type="success" size="small">第{{ item.resolved_at_chapter }}章</el-tag>
                  <span>{{ item.evidence }}</span>
                </div>
              </div>
            </div>
          </template>
        </el-table-column>
        <el-table-column label="范围" width="150">
          <template #default="{ row }">
            <el-tag :type="row.scope === 'global' ? 'primary' : 'info'" size="small">
              {{ row.scope === 'global' ? '全书' : '分卷' }}
            </el-tag>
            <span class="review-range">{{ row.chapter_start }}-{{ row.chapter_end }}章</span>
          </template>
        </el-table-column>
        <el-table-column label="得分" width="90">
          <template #default="{ row }">
            <el-tag :type="row.passed ? 'success' : 'danger'">{{ formatOptionalScore(row.overall_score) }}</el-tag>
          </template>
        </el-table-column>
        <el-table-column prop="summary" label="结论" min-width="320" show-overflow-tooltip />
        <el-table-column label="问题" width="90">
          <template #default="{ row }">
            <el-badge :value="row.issues?.length || 0" :type="row.passed ? 'info' : 'danger'" />
          </template>
        </el-table-column>
        <el-table-column label="后续约束" min-width="260">
          <template #default="{ row }">
            <el-tooltip
              :content="(row.carry_forward || []).join('；') || '-'"
              placement="top"
              :show-after="400"
            >
              <span class="carry-forward">{{ (row.carry_forward || []).join('；') || '-' }}</span>
            </el-tooltip>
          </template>
        </el-table-column>
      </PagedTable>
    </el-card>

    <el-row :gutter="20" style="margin-top: 20px;">
      <!-- Score Trend Chart -->
      <el-col :xs="24" :lg="12">
        <el-card shadow="hover">
          <template #header><span>质量趋势</span></template>
          <v-chart v-if="scoredChapterReports.length" :option="trendChartOption" style="height: 350px;" autoresize />
          <el-empty v-else description="暂无有效短审评分" :image-size="72" />
        </el-card>
      </el-col>

      <!-- 4-Role Radar -->
      <el-col :xs="24" :lg="12">
        <el-card shadow="hover">
          <template #header><span>四角色评分雷达图</span></template>
          <v-chart v-if="scoredChapterReports.length" :option="radarChartOption" style="height: 350px;" autoresize />
          <el-empty v-else description="暂无有效四角色评分" :image-size="72" />
        </el-card>
      </el-col>
    </el-row>

    <el-row :gutter="20" style="margin-top: 20px;">
      <!-- AI Detection -->
      <el-col :xs="24" :lg="12">
        <el-card shadow="hover">
          <template #header><span>AI检测指标</span></template>
          <v-chart v-if="aiChapterReports.length" :option="aiDetectionChart" style="height: 300px;" autoresize />
          <el-empty v-else description="暂无有效 AI 检测数据" :image-size="72" />
        </el-card>
      </el-col>

      <!-- Issues List -->
      <el-col :xs="24" :lg="12">
        <el-card shadow="hover">
          <template #header>
            <div class="card-header">
              <span>质量问题</span>
              <el-badge :value="allIssues.length" type="danger" />
            </div>
          </template>
          <div class="issues-list">
            <div v-for="(issue, i) in allIssues" :key="i" class="issue-row">
              <el-tag :type="issue.severity === 'critical' ? 'danger' : 'warning'" size="small">
                {{ issue.severity === 'critical' ? '严重' : '警告' }}
              </el-tag>
              <span class="issue-chapter">第{{ issue.chapter }}章</span>
              <span class="issue-desc">{{ issue.description }}</span>
              <el-tag size="small" type="info">{{ issue.role }}</el-tag>
            </div>
            <el-empty v-if="!allIssues.length" description="暂无问题" :image-size="60" />
          </div>
        </el-card>
      </el-col>
    </el-row>

    <!-- Chapter-level Details -->
    <el-card shadow="hover" style="margin-top: 20px;">
      <template #header><span>各章质量详情</span></template>
      <PagedTable :data="chapterReports" style="width: 100%;">
        <el-table-column prop="chapter_number" label="章节" width="80" />
        <el-table-column prop="title" label="标题" />
        <el-table-column label="总分" width="100">
          <template #default="{ row }">
            <el-tag :type="qualityPassTag(row)">
              {{ row.review_available ? formatOptionalScore(row.overall_score) : '—' }}
            </el-tag>
          </template>
        </el-table-column>
        <el-table-column label="门禁" width="90">
          <template #default="{ row }">
            <el-tag v-if="row.review_stale" type="warning">待复检</el-tag>
            <el-tag v-else-if="row.review_deferred" type="info">待复审</el-tag>
            <el-tag v-else-if="!row.review_available" type="info">待检查</el-tag>
            <el-tag v-else-if="row.generation_control?.state === 'accepted_after_limit'" type="warning">待卷末清理</el-tag>
            <el-tag v-else-if="row.generation_control?.state === 'accepted_after_volume_cleanup'" type="warning">清理后采用</el-tag>
            <el-tag v-else :type="row.pass ? 'success' : 'danger'">
              {{ row.pass ? '通过' : '未通过' }}
            </el-tag>
          </template>
        </el-table-column>
        <el-table-column label="编辑" width="80">
          <template #default="{ row }">
            <el-tag size="small" :type="readingRoleTag(row, 'editor')">
              {{ row.review_available ? formatOptionalScore(row.scores?.editor) : '—' }}
            </el-tag>
          </template>
        </el-table-column>
        <el-table-column label="读者" width="80">
          <template #default="{ row }">
            <el-tag size="small" :type="readingRoleTag(row, 'reader')">
              {{ row.review_available ? formatOptionalScore(row.scores?.reader) : '—' }}
            </el-tag>
          </template>
        </el-table-column>
        <el-table-column label="逻辑" width="80">
          <template #default="{ row }">{{ row.review_available ? formatOptionalScore(row.scores?.logic_reviewer) : '—' }}</template>
        </el-table-column>
        <el-table-column label="反AI" width="80">
          <template #default="{ row }">{{ row.review_available ? formatOptionalScore(row.scores?.anti_ai) : '—' }}</template>
        </el-table-column>
		<el-table-column label="终稿尝试" width="160">
		  <template #default="{ row }">
			<el-tag v-if="row.review_deferred" type="info">全文优先，待复审</el-tag>
			<el-tag v-else-if="row.generation_control?.state === 'accepted_after_limit'" type="warning">
			  已采用 {{ row.generation_control.attempt_count }}/{{ row.generation_control.max_attempts }}
			</el-tag>
			<el-tag v-else-if="row.generation_control?.state === 'accepted_after_volume_cleanup'" type="warning">
			  清理后采用
			</el-tag>
			<el-tag v-else-if="row.generation_control?.paused" type="danger">
			  已用尽 {{ row.generation_control.attempt_count }}/{{ row.generation_control.max_attempts }}
			</el-tag>
			<el-tag v-else-if="(row.generation_control?.attempt_count || 0) > 1" type="warning">
			  第 {{ row.generation_control.attempt_count }}/{{ row.generation_control.max_attempts }} 次
			</el-tag>
			<el-tag v-else-if="row.generation_control?.attempt_count" type="info">
			  第 1/{{ row.generation_control.max_attempts }} 次
			</el-tag>
			<span v-else>-</span>
		  </template>
		</el-table-column>
        <el-table-column label="AI概率" width="100">
          <template #default="{ row }">
            <el-progress v-if="row.ai_probability != null" :percentage="row.ai_probability * 100" :stroke-width="6"
              :color="aiProbColor(row.ai_probability)" :format="(p: number) => p.toFixed(0) + '%'" />
            <span v-else>—</span>
          </template>
        </el-table-column>
        <el-table-column label="问题数" width="80">
          <template #default="{ row }">
            <el-badge :value="row.issue_count || 0" :type="row.issue_count > 0 ? 'danger' : 'info'" />
          </template>
        </el-table-column>
      </PagedTable>
    </el-card>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, onUnmounted } from 'vue'
import { useRoute } from 'vue-router'
import { ElMessage } from 'element-plus'
import {
  chapterApi,
  getApiErrorMessage,
  qualityApi,
  taskApi,
  type NarrativeReviewReport,
} from '@/api'
import VChart from 'vue-echarts'
import VolumeAICleanupPanel from '@/components/VolumeAICleanupPanel.vue'
import { hasQualityReviewMetrics, isQualityReviewDeferred, isQualityReportCurrent } from '@/utils/qualityReport'

interface QualityRecheckTask {
  id: string
  status: string
  error_message?: string
  payload?: {
    phase?: string
    total_chapters?: number
    processed_chapters?: number
    failed_chapter_count?: number
    error_chapter_count?: number
    failed_long_reviews?: string[]
    failed_long_review_count?: number
    long_review_requests?: unknown[]
    long_review_index?: number
    long_term_refreshed?: boolean
    long_term_skipped_reason?: string
  }
}

const route = useRoute()
const projectId = route.params.projectId as string

const checking = ref(false)
const longReviewRunning = ref(false)
const chapterReports = ref<any[]>([])
const longReviews = ref<NarrativeReviewReport[]>([])
const activeRecheckTask = ref<QualityRecheckTask | null>(null)
const activeLongReviewTask = ref<QualityRecheckTask | null>(null)
let recheckPollTimer: number | undefined
let longReviewPollTimer: number | undefined
let recheckPollFailures = 0
let longReviewPollFailures = 0

const recheckPercentage = computed(() => {
  const task = activeRecheckTask.value
  const payload = task?.payload || {}
  if (task?.status === 'done' || payload.phase === 'done') return 100
  const shortTotal = Math.max(1, Number(payload.total_chapters) || 1)
  const shortDone = Math.min(shortTotal, Number(payload.processed_chapters) || 0)
  if (payload.phase !== 'long_review') {
    return Math.min(80, Math.round((shortDone / shortTotal) * 80))
  }
  const longTotal = Math.max(1, payload.long_review_requests?.length || 1)
  const longDone = Math.min(longTotal, Number(payload.long_review_index) || 0)
  return Math.min(99, 80 + Math.round((longDone / longTotal) * 20))
})

const recheckPhaseLabel = computed(() => {
  const payload = activeRecheckTask.value?.payload || {}
  if (payload.phase === 'long_review') return '长期检查点审查'
  return '逐章短期审查'
})

function formatRecheckProgress() {
  const payload = activeRecheckTask.value?.payload || {}
  if (payload.phase === 'long_review') {
    return `长审 ${Number(payload.long_review_index) || 0}/${payload.long_review_requests?.length || 0}`
  }
  return `短审 ${Number(payload.processed_chapters) || 0}/${Number(payload.total_chapters) || 0}`
}

const scoredChapterReports = computed(() => chapterReports.value.filter(report => report.review_available))
const aiChapterReports = computed(() => scoredChapterReports.value.filter(report => report.ai_probability != null))
const deferredReviewCount = computed(() => chapterReports.value.filter(report => report.review_deferred).length)

const avgScore = computed<number | null>(() => {
  const scores = scoredChapterReports.value.map(report => Number(report.overall_score))
  return scores.length ? scores.reduce((a, b) => a + b, 0) / scores.length : null
})

const checkedCount = computed(() => scoredChapterReports.value.length)

const currentLongReviews = computed(() => {
  const latest = new Map<string, NarrativeReviewReport>()
  for (const review of longReviews.value) {
    const current = latest.get(review.scope_key)
    if (!current || review.chapter_end > current.chapter_end ||
      (review.chapter_end === current.chapter_end && review.updated_at > current.updated_at)) {
      latest.set(review.scope_key, review)
    }
  }
  return [...latest.values()]
})

const currentLongIssues = computed(() => {
  const issues = new Map<string, NarrativeReviewReport['issues'][number]>()
  const resolved = new Set<string>()
  for (const review of currentLongReviews.value) {
    for (const resolution of review.resolved_issues || []) resolved.add(resolution.tracking_id)
    for (const trackingID of review.resolved_tracking_ids || []) resolved.add(trackingID)
    for (const issue of review.issues || []) {
      const key = issue.tracking_id || `${review.scope_key}:${issue.type}:${issue.message}`
      issues.set(key, issue)
    }
  }
  for (const trackingID of resolved) issues.delete(trackingID)
  return [...issues.values()]
})

const longOpenIssueCount = computed(() => currentLongIssues.value.length)

const longResolvedIssueCount = computed(() => {
  const resolved = new Set<string>()
  for (const review of currentLongReviews.value) {
    for (const trackingID of review.resolved_tracking_ids || []) {
      if (trackingID) resolved.add(trackingID)
    }
    for (const issue of review.resolved_issues || []) {
      if (issue.tracking_id) resolved.add(issue.tracking_id)
    }
  }
  return resolved.size
})

const criticalCount = computed(() =>
  allIssues.value.filter(i => i.severity === 'critical').length +
  currentLongIssues.value.filter(issue => issue.severity === 'critical').length
)

const avgAiProb = computed<number | null>(() => {
  const probs = aiChapterReports.value.map(report => Number(report.ai_probability))
  return probs.length ? (probs.reduce((a, b) => a + b, 0) / probs.length) * 100 : null
})

const allIssues = computed(() => {
  const issues: any[] = []
  scoredChapterReports.value.forEach(r => {
    (r.issues || []).forEach((issue: any) => {
      issues.push({
        ...issue,
        chapter: r.chapter_number,
        description: issue.message || issue.description || '-',
        role: issue.reviewer || issue.role || issue.type || '-',
      })
    })
  })
  return issues
})

const trendChartOption = computed(() => ({
  backgroundColor: 'transparent',
  xAxis: {
    type: 'category',
    data: scoredChapterReports.value.map(r => `第${r.chapter_number}章`),
    axisLabel: { color: '#888' },
  },
  yAxis: { type: 'value', max: 10, axisLabel: { color: '#888' } },
  series: [
    {
      name: '总分', type: 'line', smooth: true,
      data: scoredChapterReports.value.map(r => r.overall_score),
      lineStyle: { color: '#409eff' }, itemStyle: { color: '#409eff' },
    },
    {
      name: '编辑', type: 'line', smooth: true,
      data: scoredChapterReports.value.map(r => r.scores?.editor ?? null),
      lineStyle: { color: '#67c23a' }, itemStyle: { color: '#67c23a' },
    },
    {
      name: '读者', type: 'line', smooth: true,
      data: scoredChapterReports.value.map(r => r.scores?.reader ?? null),
      lineStyle: { color: '#e6a23c' }, itemStyle: { color: '#e6a23c' },
    },
    {
      name: '反AI', type: 'line', smooth: true,
      data: scoredChapterReports.value.map(r => r.scores?.anti_ai ?? null),
      lineStyle: { color: '#f56c6c' }, itemStyle: { color: '#f56c6c' },
    },
  ],
  tooltip: { trigger: 'axis' },
  legend: { data: ['总分', '编辑', '读者', '反AI'], textStyle: { color: '#888' }, bottom: 0 },
  grid: { top: 20, right: 20, bottom: 40, left: 40 },
}))

const radarChartOption = computed(() => {
  const avgScores = { editor: 0, reader: 0, logic_reviewer: 0, anti_ai: 0 }
  let count = 0
  scoredChapterReports.value.forEach(r => {
    if (r.scores) {
      count++
      Object.keys(avgScores).forEach(k => {
        (avgScores as any)[k] += r.scores[k] || 0
      })
    }
  })
  if (count > 0) {
    Object.keys(avgScores).forEach(k => { (avgScores as any)[k] /= count })
  }
  return {
    backgroundColor: 'transparent',
    radar: {
      indicator: [
        { name: '编辑审核', max: 10 },
        { name: '读者体验', max: 10 },
        { name: '逻辑审核', max: 10 },
        { name: '反AI检测', max: 10 },
      ],
      shape: 'circle',
    },
    series: [{
      type: 'radar',
      data: [{
        value: [avgScores.editor, avgScores.reader, avgScores.logic_reviewer, avgScores.anti_ai],
        name: '平均得分',
        areaStyle: { opacity: 0.3 },
      }],
    }],
    tooltip: {},
  }
})

const aiDetectionChart = computed(() => ({
  backgroundColor: 'transparent',
  xAxis: {
    type: 'category',
    data: aiChapterReports.value.map(r => `第${r.chapter_number}章`),
    axisLabel: { color: '#888' },
  },
  yAxis: [
    { type: 'value', max: 1, name: 'AI概率', axisLabel: { color: '#888' }, nameTextStyle: { color: '#888' } },
    { type: 'value', name: '突发度', axisLabel: { color: '#888' }, nameTextStyle: { color: '#888' } },
  ],
  series: [
    {
      name: 'AI概率', type: 'bar',
      data: aiChapterReports.value.map(r => r.ai_probability),
      itemStyle: {
        color: (params: any) => {
          const v = params.value
          return v > 0.7 ? '#f56c6c' : v > 0.4 ? '#e6a23c' : '#67c23a'
        },
      },
    },
    {
      name: '突发度', type: 'line', yAxisIndex: 1, smooth: true,
      data: aiChapterReports.value.map(r => r.burstiness ?? null),
      lineStyle: { color: '#909399' }, itemStyle: { color: '#909399' },
    },
  ],
  tooltip: { trigger: 'axis' },
  legend: { data: ['AI概率', '突发度'], textStyle: { color: '#888' }, bottom: 0 },
  grid: { top: 30, right: 60, bottom: 40, left: 50 },
}))

function aiProbColor(prob: number) {
  if (prob > 0.7) return '#f56c6c'
  if (prob > 0.4) return '#e6a23c'
  return '#67c23a'
}

function qualityPassTag(row: any): 'success' | 'danger' | 'info' {
  if (!row.review_available) return 'info'
  return row.pass ? 'success' : 'danger'
}

function readingRoleTag(row: any, role: 'editor' | 'reader'): 'success' | 'danger' | 'info' {
  if (!row.review_available) return 'info'
  const score = Number(row.scores?.[role])
  if (!Number.isFinite(score)) return 'info'
  const thresholdKey = role === 'editor' ? 'editor_score_min' : 'reader_score_min'
  const configured = Number(row.thresholds?.[thresholdKey])
  const threshold = Number.isFinite(configured) && configured > 0 ? configured : 7.5
  return score >= threshold ? 'success' : 'danger'
}

function formatOptionalScore(value: unknown) {
  const score = Number(value)
  return Number.isFinite(score) ? score.toFixed(1) : '—'
}

function optionalMetric(value: unknown): number | null {
  if (value == null) return null
  const metric = Number(value)
  return Number.isFinite(metric) ? metric : null
}

const dimensionNames: Record<string, string> = {
  causal_continuity: '因果连续',
  character_arcs: '人物弧线',
  foreshadowing: '伏笔回收',
  timeline_state: '时间状态',
  pacing_repetition: '节奏重复',
  volume_structure: '分卷结构',
  originality: '原创性',
  style_naturalness: '文风自然',
}

const dimensionOrder = [
  'causal_continuity',
  'character_arcs',
  'foreshadowing',
  'timeline_state',
  'pacing_repetition',
  'volume_structure',
  'originality',
  'style_naturalness',
]

function dimensionLabel(key: string) {
  return dimensionNames[key] || key
}

function severityLabel(severity: string) {
  if (severity === 'critical') return '严重'
  if (severity === 'warning') return '警告'
  return '提示'
}

function severityTag(severity: string) {
  if (severity === 'critical') return 'danger'
  if (severity === 'warning') return 'warning'
  return 'info'
}

function lifecycleLabel(lifecycle: string) {
  return lifecycle === 'ongoing' ? '持续' : '新发现'
}

const issueTypeNames: Record<string, string> = {
  short_term_gate: '短审门禁',
  continuity: '因果连续',
  character_arc: '人物弧线',
  foreshadowing: '伏笔回收',
  timeline: '时间线',
  resource: '资源状态',
  pacing: '节奏',
  repetition: '重复',
  volume_structure: '分卷结构',
  originality: '原创性',
  style_ai: '文风自然',
}

function issueTypeLabel(type: string) {
  return issueTypeNames[type] || type || '其他'
}

onMounted(async () => {
  await fetchReports()
  await Promise.all([restoreActiveRecheck(), restoreActiveLongReview()])
})

onUnmounted(() => {
  if (recheckPollTimer !== undefined) window.clearTimeout(recheckPollTimer)
  if (longReviewPollTimer !== undefined) window.clearTimeout(longReviewPollTimer)
})

async function fetchReports() {
  try {
    const [chapRes, longRes] = await Promise.all([
      chapterApi.listReviewMetadata(projectId),
      qualityApi.listLongReviews(projectId),
    ])
    const chapters = (chapRes.data.data || []).sort((a: any, b: any) => a.chapter_num - b.chapter_num)
    chapterReports.value = chapters.map((ch: any) => {
      const report = ch.quality_report || null
      const reviewDeferred = isQualityReviewDeferred(report)
      const reviewAvailable = hasQualityReviewMetrics(report) && isQualityReportCurrent(report, ch)
      return {
        chapter_number: ch.chapter_num,
        title: ch.title,
        pass: reviewAvailable ? Boolean(report?.pass) : null,
        overall_score: reviewAvailable ? Number(report?.overall_score) : null,
        scores: reviewAvailable ? report?.scores : null,
        thresholds: reviewAvailable ? report?.thresholds : null,
        issues: reviewAvailable && Array.isArray(report?.issues) ? report.issues : [],
        issue_count: reviewAvailable && Array.isArray(report?.issues) ? report.issues.length : 0,
        ai_probability: reviewAvailable ? optionalMetric(report?.ai_probability) : null,
        burstiness: reviewAvailable ? optionalMetric(report?.burstiness ?? report?.estimated_burstiness) : null,
        generation_control: report?.generation_control,
        review_available: reviewAvailable,
        review_stale: hasQualityReviewMetrics(report) && !isQualityReportCurrent(report, ch),
        review_deferred: reviewDeferred,
      }
    })
    longReviews.value = longRes.data.data || []
  } catch (error) {
    ElMessage.error(getApiErrorMessage(error, '质量报告加载失败'))
  }
}

async function runGlobalReview() {
  longReviewRunning.value = true
  try {
    const response = await qualityApi.queueLongReview(projectId, { scope: 'global', force: true })
    activeLongReviewTask.value = response.data.data
    longReviewRunning.value = true
    longReviewPollFailures = 0
    ElMessage.success('全书长期审查已进入任务队列')
    scheduleLongReviewPoll(0)
  } catch (error: any) {
    longReviewRunning.value = false
    if (error?.response?.status === 409) {
      await Promise.all([restoreActiveRecheck(), restoreActiveLongReview()])
      ElMessage.info('该项目已有质量审查任务在执行')
      return
    }
    ElMessage.error(getApiErrorMessage(error, '长期审查启动失败'))
  }
}

function formatLongReviewProgress() {
  if (activeLongReviewTask.value?.status === 'pending') return '等待执行'
  if (activeLongReviewTask.value?.status === 'paused') return '已暂停'
  return '全书长期审查中'
}

async function restoreActiveLongReview() {
  try {
    const response = await taskApi.list(projectId, {
      task_type: 'narrative_long_review',
      page: 1,
      page_size: 10,
    })
    const tasks = (response.data.data || []) as QualityRecheckTask[]
    const active = tasks.find(task => ['pending', 'running', 'paused'].includes(task.status))
    if (!active) return
    activeLongReviewTask.value = active
    longReviewRunning.value = true
    longReviewPollFailures = 0
    scheduleLongReviewPoll(0)
  } catch (error) {
    ElMessage.error(getApiErrorMessage(error, '长期审查任务状态加载失败'))
  }
}

function scheduleLongReviewPoll(delay = 2500) {
  if (longReviewPollTimer !== undefined) window.clearTimeout(longReviewPollTimer)
  longReviewPollTimer = window.setTimeout(pollLongReviewTask, delay)
}

async function pollLongReviewTask() {
  const taskID = activeLongReviewTask.value?.id
  if (!taskID) return
  try {
    const response = await taskApi.get(taskID)
    const task = response.data.data as QualityRecheckTask
    activeLongReviewTask.value = task
    longReviewPollFailures = 0
    if (['pending', 'running', 'paused'].includes(task.status)) {
      scheduleLongReviewPoll()
      return
    }
    longReviewRunning.value = false
    activeLongReviewTask.value = null
    await fetchReports()
    if (task.status === 'done') {
      ElMessage.success('全书长期审查完成')
    } else if (task.status === 'cancelled') {
      ElMessage.warning('长期审查任务已取消')
    } else {
      ElMessage.error(task.error_message || '长期审查任务失败')
    }
  } catch (error) {
    longReviewPollFailures++
    if (longReviewPollFailures < 5) {
      scheduleLongReviewPoll(5000)
      return
    }
    if (longReviewPollFailures === 5) {
      ElMessage.warning(getApiErrorMessage(error, '长期审查状态暂时不可用，仍会自动重试'))
    }
    scheduleLongReviewPoll(15000)
  }
}

async function runFullCheck() {
  checking.value = true
  try {
    const response = await qualityApi.recheckProject(projectId)
    activeRecheckTask.value = response.data.data
    checking.value = true
    recheckPollFailures = 0
    ElMessage.success('长短期质量审查已进入任务队列')
    scheduleRecheckPoll(0)
  } catch (error: any) {
    checking.value = false
    if (error?.response?.status === 409) {
      await Promise.all([restoreActiveRecheck(), restoreActiveLongReview()])
      ElMessage.info('该项目已有质量审查任务在执行')
      return
    }
    ElMessage.error(getApiErrorMessage(error, '质量审查启动失败'))
  }
}

async function restoreActiveRecheck() {
  try {
    const response = await taskApi.list(projectId, {
      task_type: 'quality_full_recheck',
      page: 1,
      page_size: 10,
    })
    const tasks = (response.data.data || []) as QualityRecheckTask[]
    const active = tasks.find(task => ['pending', 'running', 'paused'].includes(task.status))
    if (!active) return
    activeRecheckTask.value = active
    checking.value = true
    recheckPollFailures = 0
    scheduleRecheckPoll(0)
  } catch (error) {
    ElMessage.error(getApiErrorMessage(error, '质量审查任务状态加载失败'))
  }
}

function scheduleRecheckPoll(delay = 2500) {
  if (recheckPollTimer !== undefined) window.clearTimeout(recheckPollTimer)
  recheckPollTimer = window.setTimeout(pollRecheckTask, delay)
}

async function pollRecheckTask() {
  const taskID = activeRecheckTask.value?.id
  if (!taskID) return
  try {
    const response = await taskApi.get(taskID)
    const task = response.data.data as QualityRecheckTask
    activeRecheckTask.value = task
    recheckPollFailures = 0
    if (['pending', 'running', 'paused'].includes(task.status)) {
      scheduleRecheckPoll()
      return
    }
    checking.value = false
    await fetchReports()
    const payload = task.payload || {}
    if (task.status === 'done') {
      if ((payload.error_chapter_count || 0) > 0) {
        ElMessage.warning(`短审有 ${payload.error_chapter_count} 章执行失败，长期检查点未刷新`)
      } else if (payload.long_term_skipped_reason === 'no_approved_checkpoints') {
        ElMessage.success('逐章短期审查完成；当前没有已批准章节需要长期审查')
      } else if ((payload.failed_chapter_count || 0) > 0 || (payload.failed_long_review_count || 0) > 0) {
        ElMessage.warning(
          `复审完成：${payload.failed_chapter_count || 0} 章未通过短审，${payload.failed_long_review_count || 0} 个长期检查点未通过`,
        )
      } else {
        ElMessage.success('长短期审查及全部检查点已完成')
      }
    } else if (task.status === 'cancelled') {
      ElMessage.warning('质量审查任务已取消')
    } else {
      ElMessage.error(task.error_message || '质量审查任务失败')
    }
  } catch (error) {
    recheckPollFailures++
    if (recheckPollFailures < 5) {
      scheduleRecheckPoll(5000)
      return
    }
    if (recheckPollFailures === 5) {
      ElMessage.warning(getApiErrorMessage(error, '质量审查状态暂时不可用，仍会自动重试'))
    }
    scheduleRecheckPoll(15000)
  }
}
</script>

<style scoped>
.quality { max-width: 1400px; margin: 0 auto; }
.page-header { display: flex; justify-content: space-between; align-items: center; gap: 12px; margin-bottom: 24px; }
.page-header h1 { font-size: 24px; color: var(--nb-text-primary); }
.header-actions { display: flex; gap: 8px; }
.recheck-progress { display: flex; align-items: center; gap: 12px; margin: -8px 0 20px; }
.recheck-progress :deep(.el-progress) { flex: 1; min-width: 0; }
.card-header { display: flex; justify-content: space-between; align-items: center; }
.review-header-stats { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.stat-card { min-height: 112px; text-align: center; }
.stat-empty { display: flex; min-height: 72px; flex-direction: column; align-items: center; justify-content: center; gap: 4px; color: var(--nb-text-secondary); font-size: 13px; }
.stat-empty strong { color: var(--nb-text-primary); font-size: 28px; font-weight: 600; line-height: 1; }
.stat-empty small, .stat-note { color: var(--nb-text-muted); font-size: 12px; }
.stat-note { display: block; margin-top: 4px; }
.long-review-panel { margin-top: 20px; }
.review-range { margin-left: 8px; color: var(--nb-text-secondary); font-size: 13px; }
.carry-forward { display: -webkit-box; overflow: hidden; color: var(--nb-text-secondary); font-size: 13px; -webkit-line-clamp: 2; -webkit-box-orient: vertical; }
.review-detail { padding: 8px 20px 18px 56px; }
.dimension-grid { display: grid; grid-template-columns: repeat(4, minmax(120px, 1fr)); gap: 8px; margin-bottom: 16px; }
.dimension-item { display: flex; flex-direction: column; gap: 4px; padding: 8px; border: 1px solid var(--nb-divider); border-radius: 4px; color: var(--nb-text-secondary); font-size: 12px; }
.dimension-item strong { color: var(--nb-text-primary); font-size: 16px; }
.resolved-review-list { display: grid; gap: 8px; margin-top: 16px; color: var(--nb-text-primary); }
.resolved-review-item { display: flex; align-items: flex-start; gap: 8px; color: var(--nb-text-secondary); font-size: 13px; }
.issues-list { max-height: 300px; overflow-y: auto; }
.issue-row { display: flex; align-items: center; gap: 8px; padding: 8px 0; border-bottom: 1px solid var(--nb-divider); }
.issue-chapter { color: var(--nb-accent); font-size: 13px; white-space: nowrap; }
.issue-desc { color: var(--nb-text-secondary); font-size: 13px; flex: 1; }
@media (max-width: 900px) {
  .page-header { align-items: flex-start; flex-direction: column; }
  .header-actions { width: 100%; flex-wrap: wrap; }
  .review-detail { padding-left: 12px; }
  .dimension-grid { grid-template-columns: repeat(2, minmax(100px, 1fr)); }
}
</style>
