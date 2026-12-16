import { computed, onUnmounted, ref } from 'vue'
import { ElMessage } from 'element-plus'

import { getApiErrorMessage, referenceApi } from '@/api'

export function useReferenceDeepAnalysis(fetchRefs: () => Promise<void>) {
  const showDeepAnalysisDialog = ref(false)
  const deepAnalysisRef = ref<any>(null)
  const deepAnalysisJob = ref<any>(null)
  const deepAnalysisDialogLoading = ref(false)
  const deepAnalysisStarting = ref(false)
  const deepAnalysisImporting = ref(false)
  const deepAnalysisResetting = ref(false)
  let deepAnalysisPollTimer: ReturnType<typeof setInterval> | null = null
  let deepAnalysisDialogRequest = 0
  let deepAnalysisPollEpoch = 0

  const daStatusType = computed(() => {
    const status = deepAnalysisJob.value?.status
    if (status === 'completed') return 'success'
    if (status === 'failed') return 'danger'
    if (status === 'cancelled') return 'info'
    if (status === 'paused') return 'warning'
    return 'warning'
  })

  const daStatusText = computed(() => {
    const map: Record<string, string> = {
      pending: '等待中',
      running: '分析中',
      completed: '已完成',
      failed: '失败',
      cancelled: '已取消',
      paused: '已暂停',
    }
    return map[deepAnalysisJob.value?.status] ?? deepAnalysisJob.value?.status ?? '—'
  })

  const daImportStatusText = computed(() => {
    const map: Record<string, string> = {
      pending: '尚未导入',
      processing: '正在导入',
      completed: '已导入项目',
      failed: '导入失败',
    }
    return map[deepAnalysisJob.value?.import_status] ?? '尚未导入'
  })

  const deepAnalysisImportInProgress = computed(
    () => deepAnalysisJob.value?.import_status === 'processing',
  )

  function shouldPollJob(job: any): boolean {
    return job?.status === 'pending' || job?.status === 'running' || job?.import_status === 'processing'
  }

  const daChars = computed<any[]>(() => {
    const raw = deepAnalysisJob.value?.extracted_characters
    if (!raw) return []
    try {
      return Array.isArray(raw) ? raw : JSON.parse(raw)
    } catch {
      return []
    }
  })

  const daWorld = computed<any>(() => {
    const raw = deepAnalysisJob.value?.extracted_world
    if (!raw) return {}
    try {
      return typeof raw === 'object' && !Array.isArray(raw) ? raw : JSON.parse(raw)
    } catch {
      return {}
    }
  })

  const daOutline = computed<any[]>(() => {
    const raw = deepAnalysisJob.value?.extracted_outline
    if (!raw) return []
    try {
      return Array.isArray(raw) ? raw : JSON.parse(raw)
    } catch {
      return []
    }
  })

  const daGlossary = computed<any[]>(() => {
    const raw = deepAnalysisJob.value?.extracted_glossary
    if (!raw) return []
    try {
      return Array.isArray(raw) ? raw : JSON.parse(raw)
    } catch {
      return []
    }
  })

  const daForeshadowings = computed<any[]>(() => {
    const raw = deepAnalysisJob.value?.extracted_foreshadowings
    if (!raw) return []
    try {
      return Array.isArray(raw) ? raw : JSON.parse(raw)
    } catch {
      return []
    }
  })

  function roleTagType(role: string): string {
    const normalized = (role || '').toLowerCase()
    if (normalized.includes('主角') || normalized === 'protagonist') return 'success'
    if (normalized.includes('反派') || normalized === 'antagonist') return 'danger'
    if (normalized.includes('配角') || normalized === 'supporting') return 'warning'
    return 'info'
  }

  function currentDeepAnalysisReferenceID(): string {
    return String(deepAnalysisRef.value?.id ?? '').trim()
  }

  function ownsDeepAnalysisDialog(referenceID: string, request: number): boolean {
    return showDeepAnalysisDialog.value &&
      deepAnalysisDialogRequest === request &&
      currentDeepAnalysisReferenceID() === referenceID
  }

  function stopDeepAnalysisPoll(expectedEpoch?: number) {
    if (expectedEpoch !== undefined && deepAnalysisPollEpoch !== expectedEpoch) return
    if (deepAnalysisPollTimer) {
      clearInterval(deepAnalysisPollTimer)
      deepAnalysisPollTimer = null
    }
    deepAnalysisPollEpoch += 1
  }

  function resetReferenceDeepAnalysis() {
    deepAnalysisDialogRequest++
    stopDeepAnalysisPoll()
    showDeepAnalysisDialog.value = false
    deepAnalysisRef.value = null
    deepAnalysisJob.value = null
    deepAnalysisDialogLoading.value = false
    deepAnalysisStarting.value = false
    deepAnalysisImporting.value = false
    deepAnalysisResetting.value = false
  }

  function startDeepAnalysisPoll(referenceId: string, request = deepAnalysisDialogRequest) {
    stopDeepAnalysisPoll()
    if (!ownsDeepAnalysisDialog(referenceId, request)) return
    const pollEpoch = ++deepAnalysisPollEpoch
    let pollInFlight = false
    deepAnalysisPollTimer = setInterval(async () => {
      if (pollInFlight || !ownsDeepAnalysisDialog(referenceId, request) || pollEpoch !== deepAnalysisPollEpoch) {
        return
      }
      pollInFlight = true
      try {
        const res = await referenceApi.getDeepAnalysisJob(referenceId)
        if (ownsDeepAnalysisDialog(referenceId, request) && pollEpoch === deepAnalysisPollEpoch) {
          deepAnalysisJob.value = (res.data as any).data ?? deepAnalysisJob.value
        }
      } catch {
        // Keep polling after transient provider or network failures.
      } finally {
        pollInFlight = false
      }

      if (ownsDeepAnalysisDialog(referenceId, request) &&
          pollEpoch === deepAnalysisPollEpoch &&
          !shouldPollJob(deepAnalysisJob.value)) {
        stopDeepAnalysisPoll(pollEpoch)
      }
    }, 3000)
  }

  async function openDeepAnalysisDialog(referenceRow: any) {
    const referenceId = String(referenceRow?.id ?? '').trim()
    if (!referenceId) return
    const request = ++deepAnalysisDialogRequest
    stopDeepAnalysisPoll()
    deepAnalysisRef.value = referenceRow
    deepAnalysisJob.value = null
    deepAnalysisDialogLoading.value = true
    deepAnalysisStarting.value = false
    deepAnalysisImporting.value = false
    deepAnalysisResetting.value = false
    showDeepAnalysisDialog.value = true
    try {
      const res = await referenceApi.getDeepAnalysisJob(referenceId)
      if (ownsDeepAnalysisDialog(referenceId, request)) {
        deepAnalysisJob.value = (res.data as any).data ?? null
      }
    } catch {
      if (ownsDeepAnalysisDialog(referenceId, request)) {
        deepAnalysisJob.value = null
      }
    } finally {
      if (ownsDeepAnalysisDialog(referenceId, request)) {
        deepAnalysisDialogLoading.value = false
      }
    }

    if (ownsDeepAnalysisDialog(referenceId, request) && shouldPollJob(deepAnalysisJob.value)) {
      startDeepAnalysisPoll(referenceId, request)
    }
  }

  async function doStartDeepAnalysis() {
    const referenceId = currentDeepAnalysisReferenceID()
    const request = deepAnalysisDialogRequest
    if (!referenceId || !ownsDeepAnalysisDialog(referenceId, request)) return
    deepAnalysisStarting.value = true
    try {
      const res = await referenceApi.startDeepAnalysis(referenceId)
      if (!ownsDeepAnalysisDialog(referenceId, request)) return
      deepAnalysisJob.value = (res.data as any).data
      if (shouldPollJob(deepAnalysisJob.value)) {
        startDeepAnalysisPoll(referenceId, request)
      }
    } catch (error: any) {
      if (ownsDeepAnalysisDialog(referenceId, request)) {
        ElMessage.error(getApiErrorMessage(error, '启动深度分析失败'))
      }
    } finally {
      if (ownsDeepAnalysisDialog(referenceId, request)) {
        deepAnalysisStarting.value = false
      }
    }
  }

  async function cancelDeepAnalysis() {
    const referenceId = currentDeepAnalysisReferenceID()
    const request = deepAnalysisDialogRequest
    if (!referenceId || !ownsDeepAnalysisDialog(referenceId, request)) return
    try {
      await referenceApi.cancelDeepAnalysis(referenceId)
      if (!ownsDeepAnalysisDialog(referenceId, request)) return
      if (deepAnalysisJob.value) {
        deepAnalysisJob.value = { ...deepAnalysisJob.value, status: 'cancelled' }
      }
      stopDeepAnalysisPoll()
      ElMessage.success('已取消')
    } catch (error) {
      if (ownsDeepAnalysisDialog(referenceId, request)) {
        ElMessage.error(getApiErrorMessage(error, '取消失败'))
      }
    }
  }

  async function importDeepAnalysisResult() {
    const referenceId = currentDeepAnalysisReferenceID()
    const request = deepAnalysisDialogRequest
    if (!referenceId || !ownsDeepAnalysisDialog(referenceId, request)) return
    if (deepAnalysisJob.value?.import_status === 'completed' || deepAnalysisImportInProgress.value) return
    deepAnalysisImporting.value = true
    try {
      if (deepAnalysisJob.value) {
        deepAnalysisJob.value = { ...deepAnalysisJob.value, import_status: 'processing', import_error: '' }
      }
      await referenceApi.importDeepAnalysisResult(referenceId)
      if (!ownsDeepAnalysisDialog(referenceId, request)) return
      if (deepAnalysisJob.value) {
        deepAnalysisJob.value = {
          ...deepAnalysisJob.value,
          import_status: 'completed',
          import_error: '',
          imported_at: new Date().toISOString(),
        }
      }
      ElMessage.success('分析证据已导入；世界、人物和事件会按创作模式与新书正史隔离')
      await fetchRefs()
    } catch (error: any) {
      if (!ownsDeepAnalysisDialog(referenceId, request)) return
      try {
        const res = await referenceApi.getDeepAnalysisJob(referenceId)
        if (ownsDeepAnalysisDialog(referenceId, request)) {
          deepAnalysisJob.value = (res.data as any).data ?? deepAnalysisJob.value
        }
      } catch {
        // Preserve the latest visible state when a follow-up status request fails.
      }
      if (ownsDeepAnalysisDialog(referenceId, request)) {
        ElMessage.error(getApiErrorMessage(error, '导入失败'))
      }
    } finally {
      if (ownsDeepAnalysisDialog(referenceId, request)) {
        deepAnalysisImporting.value = false
      }
    }
  }

  async function doResetDeepAnalysis() {
    const referenceId = currentDeepAnalysisReferenceID()
    const request = deepAnalysisDialogRequest
    if (!referenceId || !ownsDeepAnalysisDialog(referenceId, request)) return
    deepAnalysisResetting.value = true
    try {
      stopDeepAnalysisPoll()
      await referenceApi.resetDeepAnalysis(referenceId)
      if (!ownsDeepAnalysisDialog(referenceId, request)) return
      deepAnalysisJob.value = null
      ElMessage.success('已清除历史分析记录，点击「开始深度分析」重新开始')
    } catch (error: any) {
      if (ownsDeepAnalysisDialog(referenceId, request)) {
        ElMessage.error(getApiErrorMessage(error, '重置失败'))
      }
    } finally {
      if (ownsDeepAnalysisDialog(referenceId, request)) {
        deepAnalysisResetting.value = false
      }
    }
  }

  onUnmounted(resetReferenceDeepAnalysis)

  return {
    showDeepAnalysisDialog,
    deepAnalysisRef,
    deepAnalysisJob,
    deepAnalysisDialogLoading,
    deepAnalysisStarting,
    deepAnalysisImporting,
    deepAnalysisResetting,
    daStatusType,
    daStatusText,
    daImportStatusText,
    deepAnalysisImportInProgress,
    daChars,
    daWorld,
    daOutline,
    daGlossary,
    daForeshadowings,
    roleTagType,
    openDeepAnalysisDialog,
    doStartDeepAnalysis,
    stopDeepAnalysisPoll,
    resetReferenceDeepAnalysis,
    cancelDeepAnalysis,
    importDeepAnalysisResult,
    doResetDeepAnalysis,
  }
}
