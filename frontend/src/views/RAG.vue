<template>
  <div class="rag-page">
    <div class="page-header">
      <div>
        <h2>知识记忆</h2>
        <p class="subtitle">参考样本、关系图谱与语义记忆</p>
      </div>
      <el-button :icon="Refresh" circle title="刷新" @click="refreshActiveTab" />
    </div>

    <el-tabs v-model="activeTab" @tab-change="handleTabChange">
      <el-tab-pane label="参考样本" name="references">

    <!-- Status Cards -->
    <el-alert
      v-if="capabilitiesLoaded && !vectorAvailable"
      type="info"
      :closable="false"
      title="当前部署档位未启用 Qdrant；参考书样本与关系数据库记忆仍会继续参与生成。"
      class="capability-alert"
    />

    <el-row v-if="vectorAvailable" :gutter="16" class="status-row">
      <el-col :span="8">
        <el-card class="stat-card">
          <div class="stat-value">{{ totalChunks }}</div>
          <div class="stat-label">向量片段总数</div>
        </el-card>
      </el-col>
      <el-col v-for="col in collections" :key="col.collection" :span="8">
        <el-card class="stat-card">
          <div class="stat-value">{{ col.count }}</div>
          <div class="stat-label">{{ collectionLabel(col.collection) }}</div>
        </el-card>
      </el-col>
    </el-row>

    <!-- Actions -->
    <el-card class="action-card">
      <template #header>
        <div class="card-header">
          <span>索引操作</span>
          <el-tag :type="!vectorAvailable ? 'info' : embeddingConfigured ? 'success' : 'warning'" size="small">
            {{ !vectorAvailable ? 'Qdrant 未启用' : embeddingConfigured ? 'Embedding 已配置' : '需配置 EMBEDDING_API_KEY' }}
          </el-tag>
        </div>
      </template>

      <div class="action-section">
        <div class="action-desc">
          <h4>重建知识库索引</h4>
          <p>
            根据当前项目的参考书、世界设定、角色和章节摘要写入新版索引，成功后再清理旧版。<br/>
            每次新增或重新分析参考书后，可点此手动同步。
          </p>
        </div>
        <el-button
          type="primary"
          :icon="Refresh"
          :disabled="!vectorAvailable"
          :loading="startingRebuild"
          @click="handleRebuild"
        >
          {{ isRagRebuildActive(rebuildJobStatus) ? '查看重建进度' : '重建索引' }}
        </el-button>
      </div>

      <el-divider />

      <div class="action-section">
        <div class="action-desc">
          <h4>参考书列表</h4>
          <p>{{ vectorAvailable ? '以下参考书已完成分析，其文本样本会用于向量检索。' : '以下参考书已完成分析，其文本样本会作为生成上下文使用。' }}</p>
        </div>
      </div>

      <PagedTable :data="references" style="width: 100%" v-loading="loadingRefs">
        <el-table-column prop="title" label="书名" />
        <el-table-column prop="author" label="作者" width="120" />
        <el-table-column prop="genre" label="类型" width="100" />
        <el-table-column prop="status" label="分析状态" width="120">
          <template #default="{ row }">
            <el-tag :type="statusType(row.status)" size="small">{{ statusLabel(row.status) }}</el-tag>
          </template>
        </el-table-column>

        <el-table-column label="样本缓存" width="100">
          <template #default="{ row }">
            <el-icon v-if="row.sample_texts" color="#67c23a"><CircleCheck /></el-icon>
            <el-icon v-else color="#909399"><CircleClose /></el-icon>
          </template>
        </el-table-column>
        <el-table-column label="操作" width="120">
          <template #default="{ row }">
            <el-button
              v-if="row.status !== 'completed'"
              size="small"
              type="primary"
              :loading="submitting.has(row.id) || row.status === 'analyzing'"
              @click="handleAnalyze(row)"
            >
              分析
            </el-button>
            <el-button
              v-else
              size="small"
              :loading="submitting.has(row.id) || row.status === 'analyzing'"
              @click="handleAnalyze(row)"
            >
              重析
            </el-button>
          </template>
        </el-table-column>
      </PagedTable>
    </el-card>

      </el-tab-pane>

      <el-tab-pane label="关系图谱" name="graph">
        <div class="tab-toolbar">
          <el-button type="primary" :icon="Share" :loading="syncingGraph" :disabled="!graphAvailable" @click="syncGraph">
            同步图谱
          </el-button>
        </div>
        <el-alert
          v-if="!graphAvailable"
          type="info"
          :closable="false"
          title="当前部署档位未启用 Neo4j，关系数据库记忆仍会继续参与生成。"
        />
        <template v-else>
          <el-row :gutter="16" class="status-row">
            <el-col :span="8">
              <div class="metric"><strong>{{ graphData.nodes.length }}</strong><span>实体</span></div>
            </el-col>
            <el-col :span="8">
              <div class="metric"><strong>{{ graphData.edges.length }}</strong><span>关系</span></div>
            </el-col>
            <el-col :span="8">
              <div class="metric"><strong>{{ graphTypes }}</strong><span>实体类型</span></div>
            </el-col>
          </el-row>
          <PagedTable :data="graphData.nodes" v-loading="loadingGraph" empty-text="暂无图谱实体" pagination-small pagination-compact>
            <el-table-column prop="type" label="类型" width="140" />
            <el-table-column prop="label" label="名称" min-width="180" />
            <el-table-column label="属性" min-width="320">
              <template #default="{ row }">
                <span class="property-preview">{{ formatProperties(row.properties) }}</span>
              </template>
            </el-table-column>
            <el-table-column label="关系数" width="100" align="right">
              <template #default="{ row }">{{ graphDegree(row.id) }}</template>
            </el-table-column>
          </PagedTable>
        </template>
      </el-tab-pane>

      <el-tab-pane label="语义检索" name="vector">
        <el-alert
          v-if="!vectorAvailable"
          type="info"
          :closable="false"
          title="当前部署档位未启用 Qdrant，关系数据库上下文仍会继续参与生成。"
        />
        <template v-else>
          <div class="search-toolbar">
            <el-input
              v-model="searchQuery"
              clearable
              placeholder="输入情节、角色或风格关键词"
              @keyup.enter="runVectorSearch"
            />
            <el-select v-model="searchCollection" clearable placeholder="全部集合">
              <el-option
                v-for="collection in collections"
                :key="collection.collection"
                :label="collectionLabel(collection.collection)"
                :value="collection.collection"
              />
            </el-select>
            <el-button type="primary" :icon="Search" :loading="searching" @click="runVectorSearch">
              检索
            </el-button>
          </div>
          <PagedTable :data="searchResults" v-loading="searching" empty-text="暂无检索结果" pagination-small pagination-compact>
            <el-table-column label="相关度" width="110">
              <template #default="{ row }">{{ formatScore(row.score) }}</template>
            </el-table-column>
            <el-table-column label="集合" width="150">
              <template #default="{ row }">{{ collectionLabel(row.collection || row.metadata?.collection || '') }}</template>
            </el-table-column>
            <el-table-column label="内容" min-width="420">
              <template #default="{ row }">{{ vectorResultText(row) }}</template>
            </el-table-column>
          </PagedTable>
        </template>
      </el-tab-pane>
    </el-tabs>

  </div>

  <!-- Rebuild progress dialog -->
  <el-dialog
    v-model="rebuildDialogVisible"
    title="重建知识库索引"
    width="420px"
    :close-on-click-modal="false"
    :close-on-press-escape="false"

  >
    <div class="rebuild-progress">
      <template v-if="isRagRebuildActive(rebuildJobStatus)">
        <el-icon class="spinning" style="font-size:32px"><Loading /></el-icon>
        <p>{{ rebuildStatusMessage }}</p>
      </template>
      <template v-else-if="rebuildJobStatus === 'completed'">
        <el-icon color="#67c23a" style="font-size:32px"><CircleCheck /></el-icon>
        <p>索引重建完成，已同步 <strong>{{ rebuildSources }}</strong> 条参考书。</p>
      </template>
      <template v-else-if="rebuildJobStatus === 'failed'">
        <el-icon color="#f56c6c" style="font-size:32px"><CircleClose /></el-icon>
        <p>重建失败：{{ rebuildError || '请检查 Embedding API 配置' }}</p>
      </template>
      <template v-else-if="rebuildJobStatus === 'cancelled'">
        <el-icon color="#909399" style="font-size:32px"><CircleClose /></el-icon>
        <p>索引重建已取消。</p>
      </template>
    </div>
    <template #footer>
      <el-button
        type="primary"
        @click="rebuildDialogVisible = false"
      >{{ isRagRebuildActive(rebuildJobStatus) ? '后台运行' : '关闭' }}</el-button>
    </template>
  </el-dialog>

</template>

<script setup lang="ts">
import { ref, onMounted, onUnmounted, computed } from 'vue'
import { useRoute } from 'vue-router'
import { ElMessage } from 'element-plus'
import { Refresh, CircleCheck, CircleClose, Loading, Search, Share } from '@element-plus/icons-vue'
import { getApiErrorMessage, graphApi, ragApi, referenceApi, setupApi, vectorApi } from '@/api/index'
import {
  isRagRebuildActive,
  normalizeRagRebuildStatus,
  parseRagRuntimeCapabilities,
  type RagRebuildStatus,
} from './ragCapabilities'

type GraphNode = { id: string; label: string; type: string; properties: Record<string, unknown> }
type GraphEdge = { id: string; source: string; target: string; relation: string }
type GraphData = { nodes: GraphNode[]; edges: GraphEdge[] }

const route = useRoute()
const projectId = computed(() => route.params.projectId as string)

/** UUID v4 pattern guard — prevents poll requests when route param is stale */
const isValidProjectId = computed(() =>
  /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(projectId.value ?? '')
)

const totalChunks = ref(0)
const collections = ref<{ collection: string; count: number }[]>([])
const references = ref<any[]>([])
const loadingRefs = ref(false)
const submitting = ref(new Set<string>())
const startingRebuild = ref(false)
let listRevision = 0
const embeddingConfigured = ref(true)
const activeTab = ref<'references' | 'graph' | 'vector'>('references')
const capabilitiesLoaded = ref(false)
const graphAvailable = ref(false)
const loadingGraph = ref(false)
const syncingGraph = ref(false)
const graphData = ref<GraphData>({ nodes: [], edges: [] })
const vectorAvailable = ref(false)
const searchQuery = ref('')
const searchCollection = ref('')
const searching = ref(false)
const searchResults = ref<any[]>([])

const graphTypes = computed(() => new Set(graphData.value.nodes.map(node => node.type)).size)

// Rebuild dialog state
const rebuildDialogVisible = ref(false)
const rebuildJobStatus = ref<RagRebuildStatus>('idle')
const rebuildSources = ref(0)
const rebuildError = ref('')

let rebuildPoller: ReturnType<typeof setInterval> | null = null
let analyzePoller: ReturnType<typeof setInterval> | null = null
let rebuildPollInFlight = false
let analyzePollInFlight = false
let disposed = false

const REBUILD_STORAGE_KEY = computed(() => `rag_rebuild_${projectId.value}`)
const rebuildStatusMessage = computed(() => {
  if (rebuildJobStatus.value === 'queued') return '索引重建已排队，将在当前项目任务完成后开始。'
  if (rebuildJobStatus.value === 'paused') return '索引重建已暂停，可在任务中心恢复。'
  return '正在后台重建索引，刷新页面不影响执行进度…'
})

function collectionLabel(col: string): string {
  const map: Record<string, string> = {
    style_samples: '风格样本',
    sensory_samples: '感官片段',
  }
  return map[col] ?? col
}

function statusLabel(status: string): string {
  const map: Record<string, string> = {
    processing: '处理中',
    analyzing: '分析中',
    paused: '已暂停',
    completed: '已完成',
    failed: '失败',
  }
  return map[status] ?? status
}

function statusType(status: string): 'success' | 'warning' | 'danger' | 'info' {
  if (status === 'completed') return 'success'
  if (status === 'failed') return 'danger'
  if (status === 'analyzing' || status === 'paused') return 'warning'
  return 'warning'
}

async function loadStatus() {
  if (!vectorAvailable.value) {
    collections.value = []
    totalChunks.value = 0
    return
  }
  try {
    const res = await vectorApi.status(projectId.value)
    totalChunks.value = res.data.total_chunks ?? 0
    collections.value = res.data.collections ?? []
    vectorAvailable.value = true
  } catch (error) {
    if (!disposed) ElMessage.error(getApiErrorMessage(error, '索引状态暂时不可用'))
  }
}

async function loadCapabilities() {
  graphAvailable.value = false
  vectorAvailable.value = false
  try {
    const response = await setupApi.status()
    const capabilities = parseRagRuntimeCapabilities(response.data)
    graphAvailable.value = capabilities.graphAvailable
    vectorAvailable.value = capabilities.vectorAvailable
    embeddingConfigured.value = vectorAvailable.value
  } catch {
    embeddingConfigured.value = false
  } finally {
    capabilitiesLoaded.value = true
  }
}

function normalizeGraphData(raw: any): GraphData {
  const nodes = (Array.isArray(raw?.nodes) ? raw.nodes : []).map((node: any): GraphNode => ({
    id: String(node.id || ''),
    type: String(node.type || node.label || 'Entity'),
    label: String(node.name || node.label || node.id || ''),
    properties: node.properties || node.props || {},
  })).filter((node: GraphNode) => node.id)
  const edges = (Array.isArray(raw?.edges) ? raw.edges : []).map((edge: any, index: number): GraphEdge => ({
    id: String(edge.id || `${edge.source || edge.from}-${edge.target || edge.to}-${index}`),
    source: String(edge.source || edge.from || ''),
    target: String(edge.target || edge.to || ''),
    relation: String(edge.relation || edge.type || 'RELATED_TO'),
  })).filter((edge: GraphEdge) => edge.source && edge.target)
  return { nodes, edges }
}

async function loadGraph() {
  if (!graphAvailable.value) return
  loadingGraph.value = true
  try {
    const response = await graphApi.entities(projectId.value)
    graphData.value = normalizeGraphData(response.data)
    graphAvailable.value = true
  } catch (error: any) {
    graphData.value = { nodes: [], edges: [] }
    if (error?.normalized?.status === 502 || error?.normalized?.status === 503) {
      graphAvailable.value = false
    } else {
      ElMessage.error(getApiErrorMessage(error, '加载图谱失败'))
    }
  } finally {
    loadingGraph.value = false
  }
}

async function syncGraph() {
  if (!graphAvailable.value) return
  syncingGraph.value = true
  try {
    await graphApi.sync(projectId.value)
    graphAvailable.value = true
    ElMessage.success('图谱同步任务已加入队列')
  } catch (error: any) {
    if (error?.normalized?.status === 502 || error?.normalized?.status === 503) {
      graphAvailable.value = false
    }
    ElMessage.error(getApiErrorMessage(error, '图谱同步失败'))
  } finally {
    syncingGraph.value = false
  }
}

function graphDegree(nodeId: string) {
  return graphData.value.edges.filter(edge => edge.source === nodeId || edge.target === nodeId).length
}

function formatProperties(properties: Record<string, unknown>) {
  const entries = Object.entries(properties || {}).filter(([, value]) => value !== '' && value != null)
  if (entries.length === 0) return '-'
  return entries.slice(0, 4).map(([key, value]) => `${key}: ${String(value)}`).join('；')
}

async function runVectorSearch() {
  if (!vectorAvailable.value) return
  const query = searchQuery.value.trim()
  if (!query) {
    ElMessage.warning('请输入检索内容')
    return
  }
  searching.value = true
  try {
    const response = await vectorApi.search(projectId.value, {
      query,
      collections: searchCollection.value ? [searchCollection.value] : undefined,
      top_k: 10,
    })
    searchResults.value = response.data.results ?? response.data.hits ?? []
    vectorAvailable.value = true
  } catch (error: any) {
    if (error?.normalized?.status === 502 || error?.normalized?.status === 503) {
      vectorAvailable.value = false
    }
    ElMessage.error(getApiErrorMessage(error, '语义检索失败'))
  } finally {
    searching.value = false
  }
}

function vectorResultText(result: any) {
  return result.content || result.payload?.text || JSON.stringify(result.payload || result.metadata || {})
}

function formatScore(score: unknown) {
  const value = Number(score)
  return Number.isFinite(value) ? value.toFixed(4) : '-'
}

async function handleTabChange(tab: string | number) {
  if (tab === 'graph' && graphAvailable.value) await loadGraph()
  if (tab === 'vector' && vectorAvailable.value) await loadStatus()
}

async function refreshActiveTab() {
  await loadCapabilities()
  if (disposed) return
  if (activeTab.value === 'graph') {
    await loadGraph()
  } else if (activeTab.value === 'vector') {
    await loadStatus()
  } else {
    await Promise.all([
      vectorAvailable.value ? loadStatus() : Promise.resolve(),
      loadReferences(),
    ])
  }
}

async function loadReferences(background = false) {
  if (disposed || !isValidProjectId.value) return
  const revision = ++listRevision
  if (!background) loadingRefs.value = true
  try {
    const res = await referenceApi.list(projectId.value)
    if (disposed || revision !== listRevision) return
    const previous = new Set(references.value.filter(r => r.status === 'analyzing').map(r => r.id))
    const list: any[] = res.data.data ?? []
    references.value = list
    if (list.some(row => row.status === 'analyzing')) startAnalyzePoller()
    else stopAnalyzePoller()
    const settled = list.filter(row => previous.has(row.id))
    if (settled.some(row => row.status === 'failed')) ElMessage.error('分析失败，请重试')
    if (settled.some(row => row.status === 'completed')) {
      ElMessage.success('分析完成，样本已入库')
      await loadStatus()
    }
  } catch (error) {
    if (!background && !disposed) ElMessage.error(getApiErrorMessage(error, '参考书加载失败'))
  } finally {
    if (!background && revision === listRevision) loadingRefs.value = false
  }
}

async function handleRebuild() {
  if (!vectorAvailable.value || startingRebuild.value) return
  if (isRagRebuildActive(rebuildJobStatus.value)) {
    rebuildDialogVisible.value = true
    return
  }
  const key = REBUILD_STORAGE_KEY.value
  startingRebuild.value = true
  try {
    const response = await ragApi.rebuild(projectId.value)
    localStorage.setItem(key, Date.now().toString())
    if (disposed || key !== REBUILD_STORAGE_KEY.value) return
    const status = normalizeRagRebuildStatus(response.data.status)
    rebuildJobStatus.value = status === 'idle' ? 'queued' : status
    rebuildError.value = ''
    rebuildSources.value = 0
    rebuildDialogVisible.value = true
    startRebuildPoller()
  } catch (error) {
    if (!disposed) ElMessage.error(getApiErrorMessage(error, '启动重建失败'))
  } finally {
    startingRebuild.value = false
  }
}

async function checkRebuild() {
  if (disposed || rebuildPollInFlight || !isValidProjectId.value) return
  rebuildPollInFlight = true
  try {
    const res = await ragApi.rebuildStatus(projectId.value)
    if (disposed) return
    const status = normalizeRagRebuildStatus(res.data.status)
    rebuildJobStatus.value = status
    if (isRagRebuildActive(status)) return
    stopRebuildPoller()
    localStorage.removeItem(REBUILD_STORAGE_KEY.value)
    if (status === 'completed') {
      rebuildSources.value = res.data.rebuilt_sources ?? 0
      await loadStatus()
    } else if (status === 'idle') {
      rebuildDialogVisible.value = false
    } else {
      rebuildError.value = res.data.error ?? ''
    }
  } catch {
    // Retain the marker through temporary network failures.
  } finally {
    rebuildPollInFlight = false
  }
}

function startRebuildPoller() {
  if (disposed || rebuildPoller !== null) return
  rebuildPoller = setInterval(checkRebuild, 2000)
}

function stopRebuildPoller() {
  if (rebuildPoller !== null) {
    clearInterval(rebuildPoller)
    rebuildPoller = null
  }
}

async function recoverRebuildJob() {
  if (disposed || !localStorage.getItem(REBUILD_STORAGE_KEY.value)) return
  rebuildJobStatus.value = 'queued'
  startRebuildPoller()
  await checkRebuild()
  if (!disposed && isRagRebuildActive(rebuildJobStatus.value)) rebuildDialogVisible.value = true
}

async function handleAnalyze(row: any) {
  if (submitting.value.has(row.id) || row.status === 'analyzing') return
  submitting.value.add(row.id)
  try {
    await referenceApi.analyze(row.id)
    if (disposed) return
    // Ignore any list captured before this job was accepted.
    listRevision++
    loadingRefs.value = false
    const current = references.value.find(r => r.id === row.id)
    if (current) current.status = 'analyzing'
    startAnalyzePoller()
  } catch (error) {
    if (!disposed) ElMessage.error(getApiErrorMessage(error, '分析失败'))
  } finally {
    submitting.value.delete(row.id)
  }
}

function startAnalyzePoller() {
  if (disposed || analyzePoller !== null) return
  analyzePoller = setInterval(async () => {
    if (disposed || analyzePollInFlight || loadingRefs.value) return
    analyzePollInFlight = true
    try {
      await loadReferences(true)
    } finally {
      analyzePollInFlight = false
    }
  }, 2500)
}

function stopAnalyzePoller() {
  if (analyzePoller !== null) {
    clearInterval(analyzePoller)
    analyzePoller = null
  }
}

onMounted(async () => {
  disposed = false
  if (!isValidProjectId.value) return
  await loadCapabilities()
  if (disposed) return
  await Promise.all([
    vectorAvailable.value ? loadStatus() : Promise.resolve(),
    loadReferences(),
  ])
  if (vectorAvailable.value) await recoverRebuildJob()
})

onUnmounted(() => {
  disposed = true
  stopRebuildPoller()
  stopAnalyzePoller()
})
</script>

<style scoped>
.rag-page {
  padding: 0;
  max-width: 1480px;
  margin: 0 auto;
}

.capability-alert {
  margin-bottom: 12px;
}

.page-header {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 16px;
  margin-bottom: 24px;
}

.page-header h2 {
  margin: 0;
  font-size: 22px;
  font-weight: 600;
  color: var(--nb-text-primary);
}

.subtitle {
  color: var(--nb-text-secondary);
  margin-top: 4px;
  font-size: 13px;
}

.status-row {
  margin-bottom: 20px;
}

.stat-card {
  text-align: center;
  background: var(--nb-card-bg);
  border-color: var(--nb-card-border);
}

.stat-value {
  font-size: 32px;
  font-weight: 700;
  color: var(--el-color-primary);
  line-height: 1.2;
}

.stat-label {
  color: var(--nb-text-secondary);
  font-size: 13px;
  margin-top: 4px;
}

.action-card {
  margin-bottom: 20px;
  background: var(--nb-card-bg);
  border-color: var(--nb-card-border);
}

.card-header {
  display: flex;
  align-items: center;
  gap: 12px;
}

.action-section {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 20px;
  padding: 8px 0;
}

.action-desc h4 {
  color: var(--nb-text-primary);
  margin-bottom: 6px;
}

.action-desc p {
  color: var(--nb-text-secondary);
  font-size: 13px;
  line-height: 1.6;
}

code {
  background: var(--nb-table-header-bg);
  padding: 1px 5px;
  border-radius: 3px;
  font-size: 12px;
  color: var(--nb-success);
}

.rebuild-progress {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 16px;
  padding: 16px 0;
  text-align: center;
}

.rebuild-progress p {
  color: var(--nb-text-primary);
  font-size: 14px;
  margin: 0;
}

@keyframes spin {
  to { transform: rotate(360deg); }
}
.spinning {
  animation: spin 1s linear infinite;
}

.tab-toolbar {
  display: flex;
  justify-content: flex-end;
  margin-bottom: 16px;
}

.metric {
  display: flex;
  min-height: 92px;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  border: 1px solid var(--nb-card-border);
  border-radius: 6px;
  background: var(--nb-card-bg);
}

.metric strong {
  color: var(--el-color-primary);
  font-size: 28px;
  line-height: 1.2;
}

.metric span {
  margin-top: 4px;
  color: var(--nb-text-secondary);
  font-size: 13px;
}

.property-preview {
  display: block;
  overflow: hidden;
  color: var(--nb-text-secondary);
  text-overflow: ellipsis;
  white-space: nowrap;
}

.search-toolbar {
  display: grid;
  grid-template-columns: minmax(240px, 1fr) minmax(150px, 220px) auto;
  gap: 12px;
  margin-bottom: 16px;
}

@media (max-width: 760px) {
  .rag-page {
    padding: 16px;
  }

  .search-toolbar {
    grid-template-columns: 1fr;
  }

  .action-section {
    align-items: stretch;
    flex-direction: column;
  }
}
</style>
