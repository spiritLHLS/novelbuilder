<template>
  <div class="radar-page">
    <header class="page-header">
      <div>
        <h1>市场雷达</h1>
        <p>平台与榜单材料分析</p>
      </div>
      <el-tag v-if="latestResult" :type="evidenceTagType" effect="plain">
        {{ evidenceLabel }}
      </el-tag>
    </header>

    <el-alert v-if="error" class="page-alert" type="error" show-icon :title="error" @close="error = ''" />

    <section class="scan-section">
      <div class="section-title">
        <h2>新建分析</h2>
      </div>
      <el-form :model="scanForm" label-position="top">
        <div class="form-grid">
          <el-form-item label="小说类型" required>
            <el-select v-model="scanForm.genre" filterable allow-create default-first-option placeholder="选择或输入类型">
              <el-option v-for="genre in genreList" :key="genre" :label="genre" :value="genre" />
            </el-select>
          </el-form-item>
          <el-form-item label="目标平台">
            <el-select v-model="scanForm.platform" filterable allow-create default-first-option placeholder="不限平台" clearable>
              <el-option v-for="platform in platforms" :key="platform" :label="platform" :value="platform" />
            </el-select>
          </el-form-item>
          <el-form-item label="分析重点">
            <el-select v-model="scanForm.focus" placeholder="综合分析" clearable>
              <el-option v-for="focus in focusList" :key="focus" :label="focus" :value="focus" />
            </el-select>
          </el-form-item>
        </div>
        <el-form-item label="榜单或平台证据">
          <el-input
            v-model="scanForm.source_context"
            type="textarea"
            :rows="7"
            maxlength="50000"
            show-word-limit
            placeholder="粘贴榜单条目、分类排名、平台公告、编辑反馈或读者评论；留空时结果会明确标记为模型假设"
          />
        </el-form-item>
        <div class="scan-actions">
          <span class="evidence-state">
            {{ scanForm.source_context.trim() ? '本次将按已提供材料分析' : '本次不含外部证据' }}
          </span>
          <el-button type="primary" :icon="Search" :loading="scanning" :disabled="!scanForm.genre.trim()" @click="scan">
            开始分析
          </el-button>
        </div>
      </el-form>
    </section>

    <section v-if="latestResult" class="result-section">
      <div class="section-title result-title">
        <div>
          <h2>分析结果</h2>
          <span>{{ latestResult.genre }} · {{ platformLabel(latestResult.platform) }}</span>
        </div>
        <time>{{ formatTime(latestResult.created_at) }}</time>
      </div>

      <el-alert
        class="evidence-alert"
        :type="parsedResult.evidence_level === 'provided_source' ? 'success' : 'warning'"
        show-icon
        :closable="false"
        :title="parsedResult.evidence_note || fallbackEvidenceNote"
        :description="parsedResult.source_summary || undefined"
      />

      <div class="result-grid">
        <div class="trend-panel">
          <h3>方向优先级</h3>
          <v-chart v-if="normalizedTrends.length" :option="trendChartOption" class="trend-chart" autoresize />
          <el-empty v-else description="没有可用趋势数据" :image-size="72" />
        </div>
        <div class="opportunity-panel">
          <h3>机会判断</h3>
          <p>{{ parsedResult.opportunity_note || '暂无机会判断' }}</p>
          <h3>文风建议</h3>
          <p>{{ styleGuideText || '暂无文风建议' }}</p>
        </div>
      </div>

      <div v-if="normalizedTrends.length" class="trend-detail-list">
        <article v-for="trend in normalizedTrends" :key="trend.title" class="trend-row">
          <div class="trend-heading">
            <strong>{{ trend.title }}</strong>
            <span>{{ formatScore(trend.score) }}</span>
          </div>
          <p>{{ trend.description || '暂无说明' }}</p>
          <div v-if="trend.keywords.length" class="keyword-list">
            <el-tag v-for="keyword in trend.keywords" :key="keyword" size="small" effect="plain">{{ keyword }}</el-tag>
          </div>
        </article>
      </div>

      <div class="list-grid">
        <div class="analysis-list">
          <h3>读者痛点</h3>
          <ol v-if="parsedResult.reader_pain_points?.length">
            <li v-for="item in parsedResult.reader_pain_points" :key="item">{{ item }}</li>
          </ol>
          <p v-else class="empty-text">暂无数据</p>
        </div>
        <div class="analysis-list">
          <h3>规避模式</h3>
          <ol v-if="parsedResult.avoid_patterns?.length">
            <li v-for="item in parsedResult.avoid_patterns" :key="item">{{ item }}</li>
          </ol>
          <p v-else class="empty-text">暂无数据</p>
        </div>
        <div class="analysis-list prompt-directions">
          <h3>提示词方向</h3>
          <ol v-if="parsedResult.prompt_directions?.length">
            <li v-for="item in parsedResult.prompt_directions" :key="item">{{ item }}</li>
          </ol>
          <p v-else class="empty-text">暂无数据</p>
        </div>
      </div>
    </section>

    <section class="history-section">
      <div class="section-title">
        <h2>历史记录</h2>
        <el-button :icon="Refresh" text :loading="loading" @click="load">刷新</el-button>
      </div>
      <PagedTable :data="history" v-loading="loading" stripe @row-click="selectHistory">
        <el-table-column prop="genre" label="类型" min-width="120" />
        <el-table-column label="平台" min-width="150">
          <template #default="{ row }">{{ platformLabel(row.platform) }}</template>
        </el-table-column>
        <el-table-column label="证据" width="130">
          <template #default="{ row }">
            <el-tag :type="resultEvidenceLevel(row) === 'provided_source' ? 'success' : 'warning'" size="small" effect="plain">
              {{ resultEvidenceLevel(row) === 'provided_source' ? '已有材料' : '模型假设' }}
            </el-tag>
          </template>
        </el-table-column>
        <el-table-column label="分析时间" width="190">
          <template #default="{ row }">{{ formatTime(row.created_at) }}</template>
        </el-table-column>
      </PagedTable>
      <el-empty v-if="!loading && history.length === 0" description="暂无分析记录" :image-size="80" />
    </section>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useRoute } from 'vue-router'
import { Refresh, Search } from '@element-plus/icons-vue'
import VChart from 'vue-echarts'
import { getApiErrorMessage, radarApi } from '@/api'

type RadarTrend = {
  title?: string
  name?: string
  score?: number
  heat?: number
  keywords?: string[]
  description?: string
}

type RadarResult = {
  evidence_level?: 'provided_source' | 'model_hypothesis'
  evidence_note?: string
  source_summary?: string
  trends?: RadarTrend[]
  reader_pain_points?: string[]
  style_guide?: string | string[]
  opportunity_note?: string
  avoid_patterns?: string[]
  prompt_directions?: string[]
}

const route = useRoute()
const projectId = route.params.projectId as string
const history = ref<any[]>([])
const latestResult = ref<any>(null)
const scanning = ref(false)
const loading = ref(false)
const error = ref('')
const scanForm = ref({ genre: '', platform: '', focus: '', source_context: '' })

const genreList = ['玄幻', '仙侠', '西幻', '都市', '科幻', '历史', '游戏', '武侠', '军事', '悬疑', '言情', '同人', '其他']
const platforms = ['起点中文网', '晋江文学城', '番茄小说', '七猫小说', 'Webnovel']
const focusList = ['趋势分析', '读者痛点', '竞品分析', '文风建议', '节奏把控']

const parsedResult = computed<RadarResult>(() => parseResult(latestResult.value))
const normalizedTrends = computed(() => (parsedResult.value.trends || []).map((trend) => ({
  title: String(trend.title || trend.name || '').trim(),
  score: normalizeScore(trend.score, trend.heat),
  keywords: Array.isArray(trend.keywords) ? trend.keywords.filter(Boolean).map(String) : [],
  description: String(trend.description || '').trim(),
})).filter(trend => trend.title))
const styleGuideText = computed(() => Array.isArray(parsedResult.value.style_guide)
  ? parsedResult.value.style_guide.join('；')
  : String(parsedResult.value.style_guide || ''))
const evidenceLabel = computed(() => parsedResult.value.evidence_level === 'provided_source' ? '基于已提供材料' : '模型假设')
const evidenceTagType = computed(() => parsedResult.value.evidence_level === 'provided_source' ? 'success' : 'warning')
const fallbackEvidenceNote = computed(() => parsedResult.value.evidence_level === 'provided_source'
  ? '分析基于本次提交的材料。'
  : '未提供外部证据；以下内容是模型假设。')
const trendChartOption = computed(() => ({
  grid: { top: 12, right: 24, bottom: 28, left: 120 },
  xAxis: { type: 'value', min: 0, max: 1, axisLabel: { formatter: (value: number) => `${Math.round(value * 100)}%` } },
  yAxis: { type: 'category', inverse: true, data: normalizedTrends.value.map(item => item.title), axisLabel: { width: 100, overflow: 'truncate' } },
  tooltip: { trigger: 'axis', axisPointer: { type: 'shadow' }, valueFormatter: (value: number) => formatScore(value) },
  series: [{ type: 'bar', data: normalizedTrends.value.map(item => item.score), barMaxWidth: 20, itemStyle: { color: '#409eff' } }],
}))

function parseResult(row: any): RadarResult {
  const value = row?.result
  if (!value) return {}
  if (typeof value === 'object') return value
  try { return JSON.parse(value) } catch { return {} }
}

function normalizeScore(score?: number, heat?: number) {
  const raw = Number.isFinite(score) ? Number(score) : Number(heat) / 10
  return Math.min(1, Math.max(0, Number.isFinite(raw) ? raw : 0))
}

function formatScore(score: number) {
  return `${Math.round(score * 100)}%`
}

function platformLabel(platform: string) {
  return !platform || platform === 'general' ? '综合平台' : platform
}

function formatTime(value: string) {
  if (!value) return ''
  return new Date(value).toLocaleString('zh-CN', { hour12: false })
}

function resultEvidenceLevel(row: any) {
  return parseResult(row).evidence_level || 'model_hypothesis'
}

function selectHistory(row: any) {
  latestResult.value = row
  window.scrollTo({ top: 0, behavior: 'smooth' })
}

async function load() {
  loading.value = true
  error.value = ''
  try {
    const response = await radarApi.history(projectId)
    history.value = response.data.data || []
    if (!latestResult.value && history.value.length) latestResult.value = history.value[0]
  } catch (requestError: any) {
    error.value = getApiErrorMessage(requestError, '加载市场分析记录失败')
  } finally {
    loading.value = false
  }
}

async function scan() {
  if (!scanForm.value.genre.trim() || scanning.value) return
  scanning.value = true
  error.value = ''
  try {
    const response = await radarApi.scan(projectId, scanForm.value)
    latestResult.value = response.data.data
    await load()
  } catch (requestError: any) {
    error.value = getApiErrorMessage(requestError, '市场分析失败')
  } finally {
    scanning.value = false
  }
}

onMounted(load)
</script>

<style scoped>
.radar-page { max-width: 1280px; margin: 0 auto; }
.page-header, .section-title, .scan-actions, .result-title { display: flex; align-items: center; justify-content: space-between; gap: 16px; }
.page-header { margin-bottom: 20px; }
.page-header h1 { margin: 0; font-size: 24px; color: var(--nb-text-primary); }
.page-header p, .section-title span, .section-title time, .evidence-state { margin-top: 4px; color: var(--nb-text-secondary); font-size: 13px; }
.page-alert { margin-bottom: 16px; }
.scan-section, .result-section, .history-section { padding: 20px 0; border-top: 1px solid var(--nb-divider); }
.section-title { margin-bottom: 18px; }
.section-title h2 { margin: 0; font-size: 17px; color: var(--nb-text-primary); }
.form-grid { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 16px; }
.form-grid :deep(.el-select) { width: 100%; }
.evidence-alert { margin-bottom: 20px; }
.result-grid { display: grid; grid-template-columns: minmax(0, 1.4fr) minmax(280px, 1fr); gap: 28px; }
.trend-panel, .opportunity-panel { min-width: 0; }
.trend-panel h3, .opportunity-panel h3, .analysis-list h3 { margin: 0 0 10px; font-size: 14px; color: var(--nb-text-primary); }
.opportunity-panel h3:not(:first-child) { margin-top: 24px; }
.opportunity-panel p, .trend-row p, .analysis-list li, .empty-text { color: var(--nb-text-secondary); font-size: 14px; line-height: 1.7; }
.trend-chart { height: 300px; width: 100%; }
.trend-detail-list { margin-top: 20px; border-top: 1px solid var(--nb-divider); }
.trend-row { padding: 14px 0; border-bottom: 1px solid var(--nb-divider); }
.trend-heading { display: flex; justify-content: space-between; gap: 12px; color: var(--nb-text-primary); }
.trend-heading span { color: var(--nb-text-secondary); font-variant-numeric: tabular-nums; }
.trend-row p { margin: 6px 0; }
.keyword-list { display: flex; flex-wrap: wrap; gap: 6px; }
.list-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 28px; margin-top: 24px; }
.analysis-list { border-top: 1px solid var(--nb-divider); padding-top: 16px; }
.analysis-list ol { margin: 0; padding-left: 22px; }
.analysis-list li { margin-bottom: 6px; }
.prompt-directions { grid-column: 1 / -1; }
.history-section :deep(.el-table__row) { cursor: pointer; }
@media (max-width: 820px) {
  .form-grid, .result-grid, .list-grid { grid-template-columns: 1fr; }
  .prompt-directions { grid-column: auto; }
  .scan-actions { align-items: flex-start; flex-direction: column; }
}
</style>
