import { ref } from 'vue'
import { ElMessage } from 'element-plus'
import type { UploadFile } from 'element-plus'

import { blueprintApi, projectApi } from '@/api'
import { DEFAULT_PROJECT_CHAPTER_WORDS, chapterWordRangeForTarget } from '@/stores/project'

export type BlueprintField = 'master_outline' | 'relation_graph' | 'global_timeline'

export interface BlueprintGenerationForm {
  volume_count: number
  chapter_words_min: number
  chapter_words_max: number
  idea: string
}

export const BLUEPRINT_AUTO_VOLUME_TARGET_WORDS = 750_000
export const BLUEPRINT_MAX_VOLUMES = 10

export function suggestedBlueprintVolumeCount(targetWords: number): number {
  if (!Number.isFinite(targetWords) || targetWords <= 0) return 1
  return Math.min(
    BLUEPRINT_MAX_VOLUMES,
    Math.max(1, Math.ceil(targetWords / BLUEPRINT_AUTO_VOLUME_TARGET_WORDS)),
  )
}

const blueprintStatusTypes: Record<string, string> = {
  generating: 'info',
  draft: 'info',
  pending_review: 'warning',
  approved: 'success',
  rejected: 'danger',
  failed: 'danger',
  paused: 'warning',
}

const blueprintStatusLabels: Record<string, string> = {
  generating: '生成中',
  paused: '已暂停',
  draft: '草稿',
  pending_review: '待审核',
  approved: '已批准',
  rejected: '已驳回',
  failed: '生成失败',
}

export function getBlueprintStatusType(status?: string) {
  return blueprintStatusTypes[status || ''] || 'info'
}

export function getBlueprintStatusLabel(status?: string) {
  return blueprintStatusLabels[status || ''] || status || '-'
}

export function formatBlueprintDate(value: string) {
  return value ? new Date(value).toLocaleString('zh-CN') : '-'
}

export function blueprintHasData(value: unknown): boolean {
  if (value == null) return false
  if (typeof value === 'string') return value.trim() !== ''
  if (Array.isArray(value)) return value.length > 0
  if (typeof value === 'object') {
    const record = value as Record<string, unknown>
    if (record.raw_content) {
      try {
        const parsed = JSON.parse(String(record.raw_content))
        return parsed != null && Object.keys(parsed).length > 0
      } catch {
        return String(record.raw_content).trim() !== ''
      }
    }
    return Object.keys(record).length > 0
  }
  return Boolean(value)
}

export function extractBlueprintFieldText(value: unknown, field: BlueprintField): string {
  if (value == null) return ''
  if (typeof value === 'string') return value
  if (typeof value === 'object' && !Array.isArray(value) && 'raw_content' in value) {
    try {
      const parsed = JSON.parse(String((value as Record<string, unknown>).raw_content))
      if (parsed && typeof parsed[field] === 'string') {
        return parsed[field]
      }
      return String((value as Record<string, unknown>).raw_content)
    } catch {
      return String((value as Record<string, unknown>).raw_content)
    }
  }
  return JSON.stringify(value, null, 2)
}

function parseStructuredText<T>(
  value: unknown,
  field: BlueprintField,
  splitter: RegExp,
  leftKey: keyof T,
  rightKey: keyof T,
): T[] {
  if (value == null) return []
  if (typeof value !== 'string' && !(typeof value === 'object' && !Array.isArray(value) && 'raw_content' in value)) {
    return [{ [leftKey]: '', [rightKey]: JSON.stringify(value, null, 2) } as T]
  }

  const text = extractBlueprintFieldText(value, field)
  return text
    .split(splitter)
    .filter((item) => item.trim())
    .map((item) => {
      const separatorIndex = item.indexOf('：') !== -1 ? item.indexOf('：') : item.indexOf(':')
      if (separatorIndex > 0) {
        return {
          [leftKey]: item.slice(0, separatorIndex).trim(),
          [rightKey]: item.slice(separatorIndex + 1).trim(),
        } as T
      }
      return {
        [leftKey]: '',
        [rightKey]: item.trim(),
      } as T
    })
}

export function parseMasterOutline(value: unknown): Array<{ vol: string; desc: string }> {
  const text = extractBlueprintFieldText(value, 'master_outline')
  const separator = /(?:^|\n)第\d+卷《/.test(text) ? /\n+(?=第\d+卷《)/ : /。\s*/
  return parseStructuredText(value, 'master_outline', separator, 'vol', 'desc')
}

export function parseRelationGraph(value: unknown): Array<{ pair: string; desc: string }> {
  return parseStructuredText(value, 'relation_graph', /[;；]\s*/, 'pair', 'desc')
}

export function parseGlobalTimeline(value: unknown): Array<{ point: string; event: string }> {
  return parseStructuredText(value, 'global_timeline', /[;；]\s*/, 'point', 'event')
}

function downloadJsonFile(data: unknown, filename: string) {
  const blob = new Blob([JSON.stringify(data, null, 2)], { type: 'application/json' })
  const url = URL.createObjectURL(blob)
  const anchor = document.createElement('a')
  anchor.href = url
  anchor.download = filename
  anchor.click()
  URL.revokeObjectURL(url)
}

async function readBlueprintImportFile(file: File) {
  const content = await file.text()
  return JSON.parse(content)
}

export function useBlueprintTransfer(projectId: string, fetchAll: () => Promise<void>, afterImportOptimize?: () => Promise<void>) {
  const showImportDialog = ref(false)
  const importing = ref(false)
  const importFileList = ref<UploadFile[]>([])
  const importFileContent = ref<unknown>(null)
  const optimizeAfterImport = ref(false)

  async function exportBlueprint() {
    try {
      const res = await blueprintApi.export(projectId)
      const data = res?.data
      if (!data) {
        ElMessage.error('导出失败：无数据')
        return
      }
      downloadJsonFile(data, `blueprint-${projectId}-${Date.now()}.json`)
      ElMessage.success('蓝图已导出')
    } catch {
      ElMessage.error('导出失败')
    }
  }

  async function exportTemplate() {
    try {
      const res = await blueprintApi.template(projectId)
      const data = res?.data
      if (!data) {
        ElMessage.error('模板导出失败：无数据')
        return
      }
      downloadJsonFile(data, `blueprint-template-${projectId}.json`)
      ElMessage.success('空白蓝图模板已导出')
    } catch {
      ElMessage.error('模板导出失败')
    }
  }

  async function handleImportFileChange(file: UploadFile) {
    if (!file.raw) return
    try {
      importFileContent.value = await readBlueprintImportFile(file.raw)
      importFileList.value = [file]
    } catch {
      ElMessage.error('JSON文件格式错误')
      importFileList.value = []
      importFileContent.value = null
    }
  }

  async function confirmImport() {
    if (!importFileContent.value) {
      ElMessage.warning('请先选择文件')
      return
    }
    importing.value = true
    try {
      await blueprintApi.import(projectId, importFileContent.value)
      ElMessage.success('蓝图已导入')
      showImportDialog.value = false
      importFileList.value = []
      importFileContent.value = null
      await fetchAll()
      if (optimizeAfterImport.value && afterImportOptimize) {
        await afterImportOptimize()
      }
    } catch {
      ElMessage.error('导入失败')
    } finally {
      importing.value = false
    }
  }

  return {
    showImportDialog,
    importing,
    importFileList,
    optimizeAfterImport,
    exportBlueprint,
    exportTemplate,
    handleImportFileChange,
    confirmImport,
  }
}

export async function loadBlueprintGenerationDefaults(
  projectId: string,
  currentForm: BlueprintGenerationForm,
): Promise<BlueprintGenerationForm> {
  try {
    const res = await projectApi.get(projectId)
    const project = res?.data?.data
    if (!project) {
      return currentForm
    }

    const targetWords = project.target_words || 0
    const chapterWords = project.chapter_words || DEFAULT_PROJECT_CHAPTER_WORDS
    let volumeCount = currentForm.volume_count
    let wordsMin = currentForm.chapter_words_min
    let wordsMax = currentForm.chapter_words_max

    if (targetWords > 0) {
      volumeCount = suggestedBlueprintVolumeCount(targetWords)
    }
    if (chapterWords > 0) {
      const range = chapterWordRangeForTarget(chapterWords)
      wordsMin = range.min
      wordsMax = range.max
    }

    return {
      ...currentForm,
      volume_count: volumeCount,
      chapter_words_min: wordsMin,
      chapter_words_max: wordsMax,
      idea: '',
    }
  } catch {
    return currentForm
  }
}
