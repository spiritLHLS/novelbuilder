<template>
  <div class="analytics-page">
    <div class="page-header analytics-toolbar">
      <h1>数据分析</h1>
      <el-button :icon="Refresh" :loading="loading || timingLoading" @click="loadAll">刷新</el-button>
    </div>

    <div v-if="error" class="analytics-error">{{ error }}</div>

    <div class="analytics-stack">
      <div class="metric-grid">
        <div v-for="card in overviewCards1" :key="card.label" class="metric-cell">
          <span class="metric-accent" :style="{ backgroundColor: card.color }" />
          <strong>{{ card.value }}</strong>
          <span>{{ card.label }}</span>
        </div>
      </div>

      <section
        v-if="timingData || timingLoading || timingError"
        v-loading="timingLoading && !timingData"
        class="timing-band"
      >
        <div class="timing-header">
          <div>
            <h2>生成耗时与完成预测</h2>
            <p v-if="timingData">
              <template v-if="data">
                正文已生成 {{ data.total_chapters }} 章 · {{ data.total_words.toLocaleString() }} 字；
              </template>
              质量定稿至第 {{ timingData.current_chapter }} 章 · {{ timingData.current_words.toLocaleString() }} 字
              <template v-if="timingData.active_operation">
                · 正在{{ operationLabel(timingData.active_operation) }}
                <template v-if="timingData.active_chapter">第 {{ timingData.active_chapter }} 章</template>
                · 已耗时 {{ formatDuration(timingData.active_elapsed_seconds || 0) }}
              </template>
            </p>
          </div>
          <el-tag
            v-if="timingData"
            :type="timingData.generation_complete ? 'success' : timingData.operation === 'all' ? 'info' : confidenceTagType(timingData.regression.confidence)"
            effect="plain"
          >
            {{ timingHeaderSummary }}
          </el-tag>
        </div>

        <div class="timing-controls">
          <el-segmented
            v-model="timingDraftFilters.group_by"
            :options="groupOptions"
            aria-label="统计口径"
          />
          <el-select v-model="timingDraftFilters.operation" aria-label="操作类型">
            <el-option label="完整章节流水线" value="chapter_pipeline" />
            <el-option label="短期审查" value="short_review" />
            <el-option label="长期审查" value="long_review" />
            <el-option label="卷末句级清理" value="volume_cleanup" />
            <el-option label="全部操作" value="all" />
          </el-select>
          <el-select v-model="timingDraftFilters.status" aria-label="运行状态">
            <el-option label="全部状态" value="all" />
            <el-option label="已完成" value="completed" />
            <el-option label="运行中" value="running" />
            <el-option label="失败/中断/暂缓" value="unsuccessful" />
          </el-select>
          <el-select v-model="timingDraftFilters.source" aria-label="数据来源">
            <el-option label="全部数据" value="all" />
            <el-option label="精确计时" value="exact" />
            <el-option label="历史估算" value="estimated" />
          </el-select>
          <div class="chapter-range">
            <el-input-number
              v-model="timingDraftFilters.from_chapter"
              :min="0"
              :controls="false"
              aria-label="起始章节"
              placeholder="起始章"
            />
            <span>至</span>
            <el-input-number
              v-model="timingDraftFilters.to_chapter"
              :min="0"
              :controls="false"
              aria-label="结束章节"
              placeholder="结束章"
            />
          </div>
          <el-input-number
            v-model="timingDraftFilters.target_words"
            :min="0"
            :max="100000000"
            :step="100000"
            :controls="false"
            aria-label="自定义目标字数"
            placeholder="自定义目标字数"
          />
          <el-button :icon="Filter" @click="applyTimingFilters">应用</el-button>
        </div>

        <div v-if="timingError" class="timing-error">{{ timingError }}</div>
        <div v-if="timingData" class="timing-content" v-loading="timingLoading">
          <div class="timing-chart-wrap">
            <v-chart v-if="timingData.points.length" class="timing-chart" :option="timingChartOption" autoresize />
            <el-empty v-else class="timing-chart-empty" :image-size="64" description="当前筛选暂无耗时记录" />
          </div>
          <div class="eta-panel">
            <div class="model-stats">
              <template v-if="timingData.operation === 'all'">
                <div><span>本口径记录</span><strong>{{ timingData.points.length }}</strong></div>
                <div><span>回归模型</span><strong>按操作类型查看</strong></div>
                <div><span>拟合度 R²</span><strong>—</strong></div>
              </template>
              <template v-else-if="timingData.regression.sample_count > 0">
                <div><span>本口径平均</span><strong>{{ formatDuration(timingData.regression.mean_seconds) }}</strong></div>
                <div><span>趋势斜率</span><strong>{{ formatSlope(timingData.regression.slope_seconds_per_chapter) }}</strong></div>
                <div><span>拟合度 R²</span><strong>{{ timingData.regression.r_squared.toFixed(2) }}</strong></div>
              </template>
              <template v-else>
                <div><span>本口径平均</span><strong>—</strong></div>
                <div><span>趋势斜率</span><strong>—</strong></div>
                <div><span>拟合度 R²</span><strong>—</strong></div>
              </template>
            </div>
            <div class="eta-heading">
              <strong>章节流水线阶段预测</strong>
              <span>
                {{ confidenceLabel(timingData.prediction_model.confidence) }} · {{ timingData.prediction_model.sample_count }} 个样本
                <template v-if="timingData.queue_delay_seconds"> · 外部排队 {{ formatDuration(timingData.queue_delay_seconds) }}</template>
                <template v-if="timingData.project_serial_delay_seconds"> · 项目串行 {{ formatDuration(timingData.project_serial_delay_seconds) }}</template>
              </span>
            </div>
            <el-result
              v-if="timingData.generation_complete"
              icon="success"
              title="生成目标已完成"
              :sub-title="`已完成第 ${timingData.current_chapter} 章，共 ${timingData.current_words.toLocaleString()} 字`"
              class="completion-result"
            />
            <div v-else-if="timingData.etas.length" class="eta-list">
              <div v-for="eta in timingData.etas" :key="eta.key" class="eta-row">
                <div>
                  <strong>{{ eta.label }}</strong>
                  <span>
                    约余 {{ eta.remaining_chapters }} 章 · {{ formatDateTime(eta.estimated_completion_at) }}
                    <template v-if="eta.plan_adjusted"> · 计划末章动态补足</template>
                  </span>
                </div>
                <div class="eta-duration">
                  <strong>{{ formatDuration(eta.predicted_seconds) }}</strong>
                  <span>{{ formatDuration(eta.lower_seconds) }} - {{ formatDuration(eta.upper_seconds) }}</span>
                </div>
              </div>
            </div>
            <el-empty v-else :image-size="48" description="暂无足够的完成样本用于预测" />
          </div>
        </div>
      </section>

      <div v-if="data" class="metric-grid">
        <div v-for="card in overviewCards2" :key="card.label" class="metric-cell">
          <span class="metric-accent" :style="{ backgroundColor: card.color }" />
          <strong>{{ card.value }}</strong>
          <span>{{ card.label }}</span>
        </div>
      </div>

      <!-- AIGC Distribution -->
      <section v-if="data" class="analysis-panel">
        <div class="panel-heading"><h2>AIGC 检测分布</h2></div>
        <div v-if="data.audited_chapters > 0" class="aigc-distribution">
          <div v-for="(bucket, key) in aigcBuckets" :key="key" class="aigc-bucket">
            <div class="aigc-plot">
              <span
                class="aigc-bar"
                :style="{ height: (bucket as any).pct + '%', minHeight: '4px', backgroundColor: (bucket as any).color }"
              />
            </div>
            <span>{{ (bucket as any).label }}</span>
            <strong>{{ (bucket as any).count }}</strong>
          </div>
        </div>
        <el-empty v-else description="暂无独立审计数据" :image-size="64" />
      </section>

      <!-- Top Failing Audit Dimensions -->
      <section v-if="data?.top_issues?.length" class="analysis-panel">
        <div class="panel-heading"><h2>高频审计问题</h2></div>
        <div class="issue-list">
          <div v-for="issue in data.top_issues" :key="issue.dimension" class="issue-row">
            <div class="issue-label" :title="issue.dimension">{{ issue.dimension }}</div>
            <div class="issue-track">
              <span class="issue-fill" :style="{ width: barPct(issue.count) + '%' }" />
            </div>
            <span class="issue-count">{{ issue.count }}</span>
          </div>
        </div>
      </section>

      <!-- Per-Chapter Table -->
      <section v-if="data" class="analysis-panel chapter-panel">
        <div class="panel-heading">
          <h2>章节明细</h2>
        </div>
        <div class="chapter-table-scroll">
          <table class="chapter-table">
            <thead>
              <tr>
                <th>#</th>
                <th>标题</th>
                <th class="is-number">字数</th>
                <th class="is-center">状态</th>
                <th class="is-center">审计</th>
                <th class="is-number">审计分</th>
                <th class="is-number">AI 概率</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="ch in pagedChapterStats" :key="ch.chapter_num">
                <td class="chapter-number">{{ ch.chapter_num }}</td>
                <td class="chapter-title" :title="ch.title || '未命名章节'">{{ ch.title || '未命名章节' }}</td>
                <td class="is-number">{{ ch.word_count.toLocaleString() }}</td>
                <td class="is-center">
                  <span class="status-chip" :class="chapterStatusClass(ch.status)">{{ chapterStatusLabel(ch.status) }}</span>
                </td>
                <td class="is-center">
                  <span v-if="ch.audit_passed == null" class="empty-value">—</span>
                  <el-icon v-else-if="ch.audit_passed" class="audit-pass" aria-label="通过"><CircleCheck /></el-icon>
                  <el-icon v-else class="audit-fail" aria-label="未通过"><CircleClose /></el-icon>
                </td>
                <td class="is-number">
                  <span v-if="ch.audit_passed != null && ch.audit_score != null" :class="scoreClass(ch.audit_score)">
                    {{ (ch.audit_score * 100).toFixed(0) }}
                  </span>
                  <span v-else class="empty-value">—</span>
                </td>
                <td class="is-number">
                  <span v-if="ch.audit_passed != null && ch.ai_probability != null" :class="aiClass(ch.ai_probability)">
                    {{ (ch.ai_probability * 100).toFixed(0) }}%
                  </span>
                  <span v-else class="empty-value">—</span>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
        <TablePagination
          v-model:page="chapterPage"
          v-model:page-size="chapterPageSize"
          :total="chapterStats.length"
        />
      </section>
    </div>

    <div v-if="!data && !timingData && !loading && !timingLoading && !error && !timingError" class="analytics-empty">
      暂无数据，点击刷新加载。
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, onUnmounted, watch } from 'vue'
import { useRoute } from 'vue-router'
import { CircleCheck, CircleClose, Filter, Refresh } from '@element-plus/icons-vue'
import VChart from 'vue-echarts'
import { useThemeStore } from '@/stores/theme'
import {
  analyticsApi,
  getApiErrorMessage,
  type TimingAnalytics,
  type TimingGroupBy,
  type TimingOperation,
} from '@/api'
import { validateTimingFilterRange } from './analyticsTiming'

const route = useRoute()
const themeStore = useThemeStore()
const projectId = computed(() => String(route.params.projectId || ''))
const chapterPage = ref(1)
const chapterPageSize = ref(10)

const loading = ref(false)
const error = ref('')
const data = ref<any>(null)
const chapterStats = computed(() => Array.isArray(data.value?.chapter_stats) ? data.value.chapter_stats : [])
const pagedChapterStats = computed(() => {
  const start = (chapterPage.value - 1) * chapterPageSize.value
  return chapterStats.value.slice(start, start + chapterPageSize.value)
})
const timingData = ref<TimingAnalytics | null>(null)
const timingLoading = ref(false)
const timingError = ref('')
let refreshTimer: number | undefined
let analyticsRequestSequence = 0
const analyticsLoadingRequests = new Set<number>()
let timingRequestSequence = 0
let disposed = false

watch([chapterStats, chapterPageSize], () => {
  const maxPage = Math.max(1, Math.ceil(chapterStats.value.length / chapterPageSize.value))
  if (chapterPage.value > maxPage) chapterPage.value = maxPage
  if (chapterPage.value < 1) chapterPage.value = 1
})

type TimingFilters = {
  group_by: TimingGroupBy
  operation: TimingOperation
  status: string
  source: string
  from_chapter?: number
  to_chapter?: number
  target_words?: number
}

const timingFilters = ref<TimingFilters>({
  group_by: 'chapter',
  operation: 'chapter_pipeline',
  status: 'all',
  source: 'all',
  from_chapter: undefined,
  to_chapter: undefined,
  target_words: undefined,
})
const timingDraftFilters = ref<TimingFilters>({ ...timingFilters.value })

const groupOptions = [
  { label: '每章', value: 'chapter' },
  { label: '每10章', value: 'ten_chapters' },
  { label: '每卷', value: 'volume' },
]

const timingHeaderSummary = computed(() => {
  const payload = timingData.value
  if (!payload) return ''
  if (payload.generation_complete) return '目标已完成'
  if (payload.operation === 'all') return `混合操作 · ${payload.points.length} 条记录`
  return `${confidenceLabel(payload.regression.confidence)} · ${payload.regression.sample_count} 个样本`
})

async function load(showLoading = true) {
  const requestProjectId = projectId.value
  if (!requestProjectId || disposed) return
  const requestSequence = ++analyticsRequestSequence
  if (showLoading) {
    analyticsLoadingRequests.add(requestSequence)
    loading.value = true
  }
  error.value = ''
  try {
    const res = await analyticsApi.get(requestProjectId)
    if (!disposed && requestProjectId === projectId.value && requestSequence === analyticsRequestSequence) {
      data.value = res.data.data
    }
  } catch (e: any) {
    if (!disposed && requestProjectId === projectId.value && requestSequence === analyticsRequestSequence) {
      error.value = getApiErrorMessage(e, '加载分析数据失败')
    }
  } finally {
    if (showLoading) {
      analyticsLoadingRequests.delete(requestSequence)
      if (!disposed) loading.value = analyticsLoadingRequests.size > 0
    }
  }
}

async function loadTimings() {
  const requestProjectId = projectId.value
  if (!requestProjectId || disposed) return
  const requestSequence = ++timingRequestSequence
  timingError.value = ''
  const validationError = validateTimingFilterRange(timingFilters.value)
  if (validationError) {
    timingLoading.value = false
    timingError.value = validationError
    return
  }
  timingLoading.value = true
  try {
    const res = await analyticsApi.timings(requestProjectId, { ...timingFilters.value })
    if (!disposed && requestProjectId === projectId.value && requestSequence === timingRequestSequence) {
      timingData.value = res.data.data
    }
  } catch (cause: any) {
    if (!disposed && requestProjectId === projectId.value && requestSequence === timingRequestSequence) {
      timingError.value = getApiErrorMessage(cause, '加载耗时统计失败')
    }
  } finally {
    if (!disposed && requestProjectId === projectId.value && requestSequence === timingRequestSequence) {
      timingLoading.value = false
    }
  }
}

function applyTimingFilters() {
  const validationError = validateTimingFilterRange(timingDraftFilters.value)
  if (validationError) {
    timingError.value = validationError
    return
  }
  timingFilters.value = { ...timingDraftFilters.value }
  void loadTimings()
}

async function loadAll() {
  await Promise.all([load(), loadTimings()])
}

onMounted(() => {
  disposed = false
  void loadAll()
  refreshTimer = window.setInterval(() => {
    void Promise.all([load(false), loadTimings()])
  }, 30_000)
})

watch(projectId, (nextProjectId, previousProjectId) => {
  if (!nextProjectId || nextProjectId === previousProjectId) return
  analyticsRequestSequence++
  timingRequestSequence++
  analyticsLoadingRequests.clear()
  loading.value = false
  timingLoading.value = false
  data.value = null
  timingData.value = null
  error.value = ''
  timingError.value = ''
  void loadAll()
})

onUnmounted(() => {
  disposed = true
  analyticsRequestSequence++
  timingRequestSequence++
  if (refreshTimer) window.clearInterval(refreshTimer)
})

const timingChartOption = computed(() => {
  const dark = themeStore.theme === 'dark'
  const textColor = dark ? '#cccccc' : '#4b4b4b'
  const mutedColor = dark ? '#999999' : '#777777'
  const gridColor = dark ? '#45494d' : '#d9d9d9'
  const chartBackground = dark ? '#24272a' : '#ffffff'
  const payload = timingData.value
  const points = payload?.points || []
  const completed = points.filter(point => point.status === 'completed')
  const running = points.filter(point => point.status === 'running')
  const failed = points.filter(point => !['completed', 'running'].includes(point.status))
  const scatterData = (items: typeof points) => items.map(point => ({
    value: [point.chapter_end, point.seconds_per_chapter],
    point,
  }))
  const line = payload?.regression.line || []
  return {
    animation: false,
    backgroundColor: chartBackground,
    textStyle: { color: textColor, fontFamily: 'Arial, PingFang SC, Microsoft YaHei, sans-serif' },
    grid: { left: 62, right: 24, top: 48, bottom: 58 },
    legend: { top: 8, textStyle: { color: textColor, fontSize: 11 }, data: ['完成', '运行中', '失败/中断/暂缓', '回归趋势'] },
    tooltip: {
      trigger: 'item',
      renderMode: 'richText',
      confine: true,
      formatter: (params: any) => {
        const point = params.data?.point
        if (!point) return `${params.seriesName}\n${formatDuration(Number(params.value?.[1] || 0))}`
        return [
          point.label,
          `操作：${operationLabel(point.operation)}`,
          `每章：${formatDuration(point.seconds_per_chapter)}`,
          `总耗时：${formatDuration(point.duration_seconds)}`,
          `状态：${statusLabel(point.status)} · ${sourceLabel(point.source)}`,
          point.word_count ? `字数：${point.word_count.toLocaleString()}` : '',
        ].filter(Boolean).join('\n')
      },
    },
    xAxis: {
      type: 'value',
      name: timingAxisName(payload?.group_by),
      minInterval: 1,
      nameTextStyle: { color: mutedColor },
      axisLine: { lineStyle: { color: gridColor } },
      axisTick: { lineStyle: { color: gridColor } },
      splitLine: { lineStyle: { color: gridColor, type: 'dotted' } },
      axisLabel: { color: textColor, formatter: (value: number) => `#${value}` },
    },
    yAxis: {
      type: 'value',
      name: '每章耗时',
      min: 0,
      nameTextStyle: { color: mutedColor },
      axisLine: { lineStyle: { color: gridColor } },
      axisTick: { lineStyle: { color: gridColor } },
      splitLine: { lineStyle: { color: gridColor, type: 'dotted' } },
      axisLabel: { color: textColor, formatter: (value: number) => formatDuration(value) },
    },
    dataZoom: points.length > 40 ? [{ type: 'inside' }, { type: 'slider', height: 18, bottom: 10 }] : [],
    series: [
      { name: '完成', type: 'scatter', symbolSize: 8, itemStyle: { color: '#4e79a7' }, data: scatterData(completed) },
      { name: '运行中', type: 'scatter', symbolSize: 11, itemStyle: { color: '#59a14f' }, data: scatterData(running) },
      { name: '失败/中断/暂缓', type: 'scatter', symbolSize: 9, itemStyle: { color: '#e15759' }, data: scatterData(failed) },
      {
        name: '回归趋势', type: 'line', showSymbol: false, silent: true,
        lineStyle: { color: '#f28e2b', width: 2, type: 'dashed' }, data: line,
      },
    ],
    media: [{
      query: { maxWidth: 520 },
      option: {
        grid: { left: 58, right: 8, top: 84, bottom: 72 },
        legend: {
          top: 4,
          left: 0,
          right: 0,
          itemWidth: 10,
          itemHeight: 8,
          itemGap: 6,
          textStyle: { fontSize: 10 },
        },
        xAxis: {
          nameLocation: 'middle',
          nameGap: 34,
          axisLabel: { fontSize: 9, formatter: (value: number) => `#${value}` },
        },
        yAxis: {
          name: '',
          axisLabel: { fontSize: 9, formatter: (value: number) => formatDuration(value) },
        },
      },
    }],
  }
})

const overviewCards1 = computed(() => data.value ? [
  { color: '#4e79a7', label: '总章节', value: data.value.total_chapters },
  { color: '#59a14f', label: '正文已定稿', value: data.value.finalized_chapters ?? data.value.approved_chapters ?? 0 },
  { color: '#edc949', label: '总字数', value: data.value.total_words.toLocaleString() },
  { color: '#f28e2b', label: '未定稿章节', value: Math.max(0, (data.value.total_chapters ?? 0) - (data.value.finalized_chapters ?? data.value.approved_chapters ?? 0)) },
] : [])

const overviewCards2 = computed(() => data.value ? [
  {
    color: '#76b7b2',
    label: '质量可发布（硬/限次/清理）',
    value: `${data.value.quality_approved_chapters ?? 0}（${data.value.quality_hard_pass_chapters ?? 0} / ${data.value.quality_bounded_accepted_chapters ?? 0} / ${data.value.quality_volume_cleanup_accepted_chapters ?? 0}）`,
  },
  {
    color: '#f28e2b',
    label: '定稿后质量复审延期',
    value: data.value.quality_deferred_chapters ?? 0,
  },
  { color: '#9c755f', label: '独立审计章节', value: data.value.audited_chapters },
  { color: '#af7aa1', label: '独立审计通过率', value: formatPercentMetric(data.value.audit_pass_rate) },
  {
    color: '#e15759',
    label: '独立审计均值（评分 / AI概率）',
    value: `${formatScoreMetric(data.value.avg_audit_score)} / ${formatPercentMetric(data.value.avg_ai_probability)}`,
  },
] : [])

function formatScoreMetric(value: unknown) {
  const score = Number(value)
  return value == null || !Number.isFinite(score) ? '—' : (score * 100).toFixed(1)
}

function formatPercentMetric(value: unknown) {
  const score = Number(value)
  return value == null || !Number.isFinite(score) ? '—' : `${(score * 100).toFixed(1)}%`
}

const aigcBuckets = computed(() => {
  if (!data.value) return {}
  const b = data.value.aigc_buckets || {}
  const total = (b.low ?? 0) + (b.medium ?? 0) + (b.high ?? 0) || 1
  return {
    low:    { label: '低风险', count: b.low ?? 0,    pct: ((b.low ?? 0) / total * 100).toFixed(0),    color: '#59a14f' },
    medium: { label: '中风险', count: b.medium ?? 0, pct: ((b.medium ?? 0) / total * 100).toFixed(0), color: '#f28e2b' },
    high:   { label: '高风险', count: b.high ?? 0,   pct: ((b.high ?? 0) / total * 100).toFixed(0),   color: '#e15759' },
  }
})

function barPct(count: number) {
  if (!data.value?.top_issues?.length) return 0
  const max = Math.max(...data.value.top_issues.map((i: any) => i.count))
  return max ? (count / max * 100).toFixed(0) : 0
}

function chapterStatusLabel(status: string) {
  return ({
    approved: '审核通过',
    pending_review: '待审查',
    needs_recheck: '质量待复审',
    rejected: '需修改',
    draft: '草稿',
  } as Record<string, string>)[status] || status
}

function chapterStatusClass(status: string) {
  return `status-${status || 'draft'}`
}

function scoreClass(score: number) {
  if (score >= 0.8) return 'metric-positive'
  if (score >= 0.6) return 'metric-warning'
  return 'metric-negative'
}

function aiClass(prob: number) {
  if (prob < 0.33) return 'metric-positive'
  if (prob < 0.67) return 'metric-warning'
  return 'metric-negative'
}

function formatDuration(seconds: number) {
  if (!Number.isFinite(seconds) || seconds <= 0) return '0秒'
  const rounded = Math.round(seconds)
  const days = Math.floor(rounded / 86_400)
  const hours = Math.floor((rounded % 86_400) / 3_600)
  const minutes = Math.floor((rounded % 3_600) / 60)
  const secs = rounded % 60
  if (days > 0) return `${days}天${hours}小时`
  if (hours > 0) return `${hours}小时${minutes}分`
  if (minutes > 0) return `${minutes}分${secs}秒`
  return `${secs}秒`
}

function formatSlope(seconds: number) {
  if (!Number.isFinite(seconds) || Math.abs(seconds) < 0.05) return '基本持平'
  return `${seconds > 0 ? '+' : ''}${seconds.toFixed(1)}秒/章`
}

function formatDateTime(value?: string) {
  if (!value) return '待计算'
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return '待计算'
  return new Intl.DateTimeFormat('zh-CN', {
    month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit',
  }).format(date)
}

function confidenceLabel(value: string) {
  return ({ high: '高置信', medium: '中置信', low: '低置信', insufficient: '样本不足' } as Record<string, string>)[value] || '低置信'
}

function confidenceTagType(value: string): 'success' | 'warning' | 'info' {
  if (value === 'high') return 'success'
  if (value === 'medium') return 'warning'
  return 'info'
}

function operationLabel(value: string) {
  return ({ chapter_pipeline: '完整章节流水线', short_review: '短期审查', long_review: '长期审查', volume_cleanup: '卷末句级清理', all: '全部操作' } as Record<string, string>)[value] || value
}

function statusLabel(value: string) {
  return ({ completed: '完成', running: '运行中', failed: '失败', interrupted: '中断', paused: '暂停', cancelled: '取消', deferred: '供应商暂缓', mixed: '混合' } as Record<string, string>)[value] || value
}

function sourceLabel(value: string) {
  return ({ exact: '精确计时', estimated: '历史估算', mixed: '混合来源' } as Record<string, string>)[value] || value
}

function timingAxisName(groupBy?: TimingGroupBy) {
  return ({ chapter: '章节位置', ten_chapters: '章节区间末', volume: '卷结束章' } as Record<string, string>)[groupBy || 'chapter']
}
</script>

<style scoped src="./Analytics.css"></style>
