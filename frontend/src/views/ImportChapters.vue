<template>
  <div class="import-chapters p-6 max-w-4xl mx-auto">
    <div class="flex items-center justify-between mb-6">
      <div>
        <h1 class="text-2xl font-bold">导入章节</h1>
        <p class="text-gray-500 mt-1">粘贴已有作品，自动分章并生成导入分析结果</p>
      </div>
      <button @click="$router.back()" class="px-4 py-2 border rounded hover:bg-gray-50">返回</button>
    </div>

    <!-- Past imports list -->
    <div v-if="imports.length" class="bg-white border rounded-lg p-4 mb-6">
      <h2 class="font-semibold mb-3">历史导入记录</h2>
      <div class="space-y-2">
        <div v-for="imp in imports" :key="imp.id" class="py-2 border-b last:border-0">
          <div class="flex items-center justify-between gap-3">
            <div class="text-sm min-w-0">
              <span class="font-mono text-gray-400 mr-2">{{ imp.id.slice(0, 8) }}</span>
              <span class="px-2 py-0.5 rounded text-xs mr-2" :class="statusClass(imp.status)">
                {{ statusLabel(imp.status) }}
              </span>
              <span v-if="imp.total_chapters">{{ imp.total_chapters }} 章</span>
              <span v-if="imp.fanfic_mode" class="ml-2 text-purple-600 text-xs">[{{ imp.fanfic_mode }}]</span>
            </div>
            <div class="flex gap-2 shrink-0">
              <button
                v-if="imp.status === 'pending' || imp.status === 'failed'"
                class="px-3 py-1 text-sm bg-blue-600 text-white rounded hover:bg-blue-700"
                @click="startProcess(imp.id as string)"
              >
                开始处理
              </button>
              <button
                v-if="imp.status === 'paused'"
                class="px-3 py-1 text-sm bg-blue-600 text-white rounded hover:bg-blue-700 disabled:opacity-50"
                :disabled="!imp.task_id"
                @click="resumeProcess(imp)"
              >
                继续处理
              </button>
              <button
                v-if="imp.status === 'completed'"
                class="px-3 py-1 text-sm border rounded hover:bg-gray-50 disabled:opacity-50"
                :disabled="viewingImportId === imp.id"
                @click="viewReverse(imp)"
              >
                {{ viewingImportId === imp.id ? '加载中…' : '查看分析结果' }}
              </button>
            </div>
          </div>
          <p v-if="imp.error_message" class="mt-1 text-xs text-red-600 break-words">{{ imp.error_message }}</p>
        </div>
      </div>
    </div>

    <!-- New import form -->
    <div class="bg-white border rounded-lg p-6">
      <h2 class="font-semibold mb-4">新建导入</h2>
      <div class="space-y-4">
        <div>
          <label class="block text-sm font-medium text-gray-700 mb-1">
            原始文本 <span class="text-red-500">*</span>
          </label>
          <textarea v-model="sourceText" rows="12"
            class="w-full border rounded p-3 text-sm font-mono focus:ring-2 focus:ring-blue-500"
            placeholder="粘贴小说全文或片段…" />
        </div>
        <div class="grid grid-cols-2 gap-4">
          <div>
            <label class="block text-sm font-medium text-gray-700 mb-1">
              章节分割正则
              <span class="ml-1 text-xs text-gray-400">(默认: 第.{1,4}[章节回])</span>
            </label>
            <input v-model="splitPattern" type="text"
              class="w-full border rounded p-2 text-sm font-mono"
              placeholder="第.{1,4}[章节回]" />
          </div>
          <div>
            <label class="block text-sm font-medium text-gray-700 mb-1">同人模式 (可选)</label>
            <select v-model="fanficMode" class="w-full border rounded p-2 text-sm">
              <option value="">无 (原创续写)</option>
              <option value="canon">Canon (正典)</option>
              <option value="au">AU (架空)</option>
              <option value="ooc">OOC (性格偏差)</option>
              <option value="cp">CP (角色配对)</option>
            </select>
          </div>
        </div>
        <div class="flex justify-end gap-3">
          <button @click="createImport" :disabled="creating || !sourceText.trim()"
            class="px-5 py-2 bg-blue-600 text-white rounded hover:bg-blue-700 disabled:opacity-50">
            {{ creating ? '创建中…' : '创建导入任务' }}
          </button>
        </div>
      </div>
    </div>

    <!-- Error -->
    <div v-if="error" class="bg-red-50 border border-red-200 rounded p-3 text-red-700 text-sm mt-4">
      {{ error }}
    </div>

    <!-- Import analysis results modal -->
    <div v-if="selectedImport" class="fixed inset-0 bg-black/50 flex items-center justify-center z-50 p-4">
      <div class="bg-white rounded-xl shadow-2xl max-w-2xl w-full max-h-[80vh] overflow-y-auto">
        <div class="p-5 border-b flex items-center justify-between">
          <h2 class="font-semibold text-lg">导入分析结果</h2>
          <button @click="selectedImport = null" class="text-gray-400 hover:text-gray-700 text-xl">×</button>
        </div>
        <div class="p-5 space-y-4">
          <div v-for="(val, key) in selectedImport.reverse_engineered" :key="key">
            <h3 class="font-medium text-sm text-gray-600 uppercase tracking-wide mb-1">
              {{ String(key) }}
            </h3>
            <div v-if="typeof val === 'object'" class="bg-gray-50 border rounded p-3 text-sm font-mono">
              <pre class="whitespace-pre-wrap">{{ JSON.stringify(val, null, 2) }}</pre>
            </div>
            <p v-else class="text-sm whitespace-pre-wrap bg-gray-50 border rounded p-3">{{ val }}</p>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, onMounted, onUnmounted } from 'vue'
import { useRoute } from 'vue-router'
import { importApi, getApiErrorMessage, taskApi } from '@/api'

const route = useRoute()
const projectId = route.params.projectId as string

const imports = ref<any[]>([])
const sourceText = ref('')
const splitPattern = ref('')
const fanficMode = ref('')
const creating = ref(false)
const error = ref('')
const selectedImport = ref<any>(null)
const viewingImportId = ref('')
const pollTimers = new Map<string, ReturnType<typeof setTimeout>>()

function statusClass(status: string) {
  return {
    pending: 'bg-gray-100 text-gray-600',
    queued: 'bg-amber-100 text-amber-700',
    processing: 'bg-blue-100 text-blue-700',
    paused: 'bg-amber-100 text-amber-700',
    completed: 'bg-green-100 text-green-700',
    failed: 'bg-red-100 text-red-700',
  }[status] ?? 'bg-gray-100 text-gray-600'
}

function statusLabel(status: string) {
  return { pending: '待处理', queued: '排队中', processing: '处理中', paused: '已暂停', completed: '已完成', failed: '失败' }[status] ?? status
}

async function loadImports() {
  try {
    const res = await importApi.list(projectId)
    imports.value = res.data.data ?? []
    for (const item of imports.value) {
      if (['queued', 'processing'].includes(item.status)) pollStatus(item.id)
    }
  } catch (cause: any) {
    error.value = getApiErrorMessage(cause, '加载导入记录失败')
  }
}

async function createImport() {
  if (!sourceText.value.trim()) return
  creating.value = true
  error.value = ''
  try {
    const res = await importApi.create(projectId, {
      source_text: sourceText.value,
      split_pattern: splitPattern.value || undefined,
      fanfic_mode: fanficMode.value || null,
    })
    const imp = res.data.data
    imports.value.unshift(imp)
    sourceText.value = ''
    splitPattern.value = ''
    fanficMode.value = ''
    // Auto-start processing
    await startProcess(imp.id)
  } catch (e: any) {
    error.value = getApiErrorMessage(e, '创建导入任务失败')
  } finally {
    creating.value = false
  }
}

async function startProcess(importId: string) {
  error.value = ''
  try {
    const response = await importApi.process(importId)
    // Update status in list
    const idx = imports.value.findIndex(i => i.id === importId)
    if (idx >= 0) imports.value[idx].status = response.data.status || 'queued'
    // Poll for completion
    pollStatus(importId)
  } catch (e: any) {
    error.value = getApiErrorMessage(e, '启动导入处理失败')
  }
}

async function resumeProcess(imp: any) {
  const taskId = String(imp?.task_id || '').trim()
  if (!taskId) {
    error.value = '导入任务缺少可恢复的任务记录'
    return
  }
  error.value = ''
  try {
    await taskApi.resume(taskId)
    const response = await importApi.get(imp.id)
    const idx = imports.value.findIndex(item => item.id === imp.id)
    if (idx >= 0) imports.value[idx] = { ...imports.value[idx], ...response.data.data }
    pollStatus(imp.id)
  } catch (cause: any) {
    error.value = getApiErrorMessage(cause, '继续导入处理失败')
  }
}

async function pollStatus(importId: string) {
  if (pollTimers.has(importId)) return
  const poll = async () => {
    pollTimers.delete(importId)
    try {
      const res = await importApi.get(importId)
      const imp = res.data.data
      const idx = imports.value.findIndex(i => i.id === importId)
      if (idx >= 0) imports.value[idx] = { ...imports.value[idx], ...imp }
      if (['queued', 'processing'].includes(imp.status)) {
        pollTimers.set(importId, setTimeout(poll, 3000))
      }
    } catch (cause: any) {
      error.value = getApiErrorMessage(cause, '刷新导入进度失败')
      if (cause?.response?.status !== 404) {
        pollTimers.set(importId, setTimeout(poll, 5000))
      }
    }
  }
  pollTimers.set(importId, setTimeout(poll, 500))
}

async function viewReverse(imp: any) {
  viewingImportId.value = imp.id
  error.value = ''
  try {
    const response = await importApi.get(imp.id)
    const current = response.data.data
    let reverseEngineered = current.reverse_engineered ?? {}
    if (typeof reverseEngineered === 'string') {
      reverseEngineered = JSON.parse(reverseEngineered)
    }
    selectedImport.value = {
      ...current,
      reverse_engineered: reverseEngineered,
    }
  } catch (cause: any) {
    error.value = getApiErrorMessage(cause, '加载导入分析结果失败')
  } finally {
    viewingImportId.value = ''
  }
}

onMounted(loadImports)
onUnmounted(() => {
  for (const timer of pollTimers.values()) clearTimeout(timer)
  pollTimers.clear()
})
</script>
