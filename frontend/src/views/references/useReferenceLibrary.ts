import { onBeforeUnmount, ref, watch } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'

import { getApiErrorMessage, projectApi, referenceApi } from '@/api'
import { useDownloadStore } from '@/stores/download'
import { referenceBundleSummary, validateReferenceFile } from './referenceImport'

type ProjectIDSource = string | (() => string)

export function useReferenceLibrary(projectIdSource: ProjectIDSource) {
  const projectId = () => (
    typeof projectIdSource === 'function' ? projectIdSource() : projectIdSource
  ).trim()
  const downloadStore = useDownloadStore()

  const loading = ref(false)
  const references = ref<any[]>([])
  const deleting = ref(new Set<string>())
  const settingContinuation = ref<string | null>(null)
  const exporting = ref(new Set<string>())
  const exportingBatch = ref(false)
  const resuming = ref(new Set<string>())
  const selectedIds = ref<string[]>([])
  const localFileInput = ref<HTMLInputElement | null>(null)
  const bundleFileInput = ref<HTMLInputElement | null>(null)
  const localImportMode = ref<'create' | 'replace'>('create')

  let listRequest = 0
  let projectGeneration = 0
  let mounted = true

  function referenceStatusText(status: string) {
    const map: Record<string, string> = {
      pending: '待分析', processing: '处理中', importing: '正在导入',
      import_failed: '导入失败', analyzing: '分析中', paused: '已暂停',
      completed: '已分析', failed: '失败',
    }
    return map[status] || '未分析'
  }

  function referenceStatusType(status: string) {
    const map: Record<string, string> = {
      analyzing: 'warning', importing: 'warning', import_failed: 'danger',
      paused: 'warning', completed: 'success', failed: 'danger',
    }
    return (map[status] || 'info') as any
  }

  function mergeTrackedDownloadState() {
    const currentProjectId = projectId()
    for (const reference of references.value) {
      const task = downloadStore.tasks[reference.id]
      if (!task || task.projectId !== currentProjectId) continue
      reference.fetch_status = task.fetchStatus
      reference.fetch_done = task.fetchDone
      reference.fetch_total = task.fetchTotal
      reference.fetch_error = task.fetchError || ''
    }
  }

  async function fetchRefs() {
    const requestedProjectId = projectId()
    if (!requestedProjectId) return
    const request = ++listRequest
    loading.value = true
    try {
      const res = await referenceApi.list(requestedProjectId)
      if (!mounted || request !== listRequest || requestedProjectId !== projectId()) return
      const rows = Array.isArray((res.data as any).data) ? (res.data as any).data : []
      references.value = rows
      downloadStore.syncProjectReferences(requestedProjectId, rows)
      mergeTrackedDownloadState()
    } catch (error) {
      if (mounted && request === listRequest && requestedProjectId === projectId()) {
        ElMessage.error(getApiErrorMessage(error, '加载参考书失败'))
      }
    } finally {
      if (request === listRequest) loading.value = false
    }
  }

  function resetForProjectChange() {
    projectGeneration++
    listRequest++
    references.value = []
    selectedIds.value = []
    loading.value = false
    deleting.value.clear()
    settingContinuation.value = null
    exporting.value.clear()
    exportingBatch.value = false
    resuming.value.clear()
  }

  function handleSelectionChange(rows: any[]) {
    selectedIds.value = rows.map(row => row.id)
  }

  async function setAsContinuationSource(row: any) {
    if (settingContinuation.value) return
    const requestedProjectId = projectId()
    const generation = projectGeneration
    if (!requestedProjectId) return
    settingContinuation.value = row.id
    try {
      await projectApi.setContinuationMode(requestedProjectId, row.id, 0)
      if (generation === projectGeneration && requestedProjectId === projectId()) {
        ElMessage.success(`已将《${row.title}》设为本项目的续写底本，开始章节将自动从章节数量推算`)
      }
    } catch (error: any) {
      if (generation === projectGeneration && requestedProjectId === projectId()) {
        ElMessage.error(getApiErrorMessage(error, '设置续写底本失败'))
      }
    } finally {
      if (generation === projectGeneration && settingContinuation.value === row.id) {
        settingContinuation.value = null
      }
    }
  }

  async function resumeReferenceDownload(row: any) {
    const requestedProjectId = projectId()
    const referenceId = String(row?.id || '')
    const generation = projectGeneration
    if (!requestedProjectId || !referenceId || resuming.value.has(referenceId)) return
    resuming.value.add(referenceId)
    try {
      const res = await referenceApi.resumeDownload(referenceId)
      const data: any = res.data || {}
      const fetchStatus = data.status === 'completed' ? 'completed' : 'downloading'
      const fetchTotal = data.fetch_total ?? row.fetch_total ?? 0
      downloadStore.syncProjectReferences(requestedProjectId, [{
        ...row,
        id: referenceId,
        fetch_status: fetchStatus,
        fetch_done: fetchStatus === 'completed' ? fetchTotal : data.fetch_done ?? row.fetch_done ?? 0,
        fetch_total: fetchTotal,
        fetch_error: '',
      }])
      if (fetchStatus === 'downloading') downloadStore.schedulePoll()
      if (generation === projectGeneration && requestedProjectId === projectId()) {
        mergeTrackedDownloadState()
        ElMessage.success(fetchStatus === 'completed' ? '章节已全部下载' : '已重新开始下载')
      }
    } catch (error) {
      if (generation === projectGeneration && requestedProjectId === projectId()) {
        ElMessage.error(getApiErrorMessage(error, '重新下载失败'))
      }
    } finally {
      resuming.value.delete(referenceId)
    }
  }

  async function deleteReference(id: string) {
    if (deleting.value.has(id)) return
    const requestedProjectId = projectId()
    const generation = projectGeneration
    try {
      await ElMessageBox.confirm('确定要删除该参考书吗？此操作不可撤销。', '删除确认', {
        confirmButtonText: '删除', cancelButtonText: '取消', type: 'warning',
      })
    } catch {
      return
    }
    if (generation !== projectGeneration || requestedProjectId !== projectId()) return
    deleting.value.add(id)
    try {
      await referenceApi.delete(id)
      if (generation === projectGeneration && requestedProjectId === projectId()) {
        references.value = references.value.filter(reference => reference.id !== id)
        selectedIds.value = selectedIds.value.filter(selectedID => selectedID !== id)
        downloadStore.removeTask(id)
        ElMessage.success('已删除')
      }
    } catch (error: any) {
      if (generation === projectGeneration && requestedProjectId === projectId()) {
        ElMessage.error(getApiErrorMessage(error, '删除失败'))
      }
    } finally {
      deleting.value.delete(id)
    }
  }

  async function exportSingle(row: any) {
    if (exporting.value.has(row.id)) return
    exporting.value.add(row.id)
    try {
      const res = await referenceApi.exportSingle(row.id)
      downloadBlob(res.data, `ref_${safeDownloadName(row.title || row.id)}.json`)
    } catch (error) {
      ElMessage.error(getApiErrorMessage(error, '导出失败'))
    } finally {
      exporting.value.delete(row.id)
    }
  }

  async function exportBatch() {
    if (selectedIds.value.length === 0 || exportingBatch.value) return
    const requestedProjectId = projectId()
    const generation = projectGeneration
    const ids = [...selectedIds.value]
    exportingBatch.value = true
    try {
      const res = await referenceApi.exportBatch(requestedProjectId, ids)
      if (generation === projectGeneration && requestedProjectId === projectId()) {
        downloadBlob(res.data, 'references_export.json')
      }
    } catch (error) {
      if (generation === projectGeneration && requestedProjectId === projectId()) {
        ElMessage.error(getApiErrorMessage(error, '批量导出失败'))
      }
    } finally {
      if (generation === projectGeneration) exportingBatch.value = false
    }
  }

  function downloadBlob(data: Blob, filename: string) {
    const url = URL.createObjectURL(data)
    const anchor = document.createElement('a')
    anchor.href = url
    anchor.download = filename
    anchor.click()
    window.setTimeout(() => URL.revokeObjectURL(url), 0)
  }

  function safeDownloadName(value: string) {
    const normalized = value
      .replace(/[\\/:*?"<>|\u0000-\u001f]/g, '_')
      .trim()
      .slice(0, 120)
    return normalized || 'reference'
  }

  async function handleLocalFile(event: Event) {
    const file = (event.target as HTMLInputElement).files?.[0]
    if (!file) return
    const requestedProjectId = projectId()
    const generation = projectGeneration
    try {
      const validationError = validateReferenceFile(file)
      if (validationError) {
        ElMessage.warning(validationError)
        return
      }
      if (file.name.toLowerCase().endsWith('.json')) {
        const text = await file.text()
        const bundle = JSON.parse(text)
        const summary = referenceBundleSummary(bundle, file)
        const importMode = localImportMode.value
        const replacing = importMode === 'replace'
        try {
          await ElMessageBox.confirm(
            `${replacing ? '同名参考书将被安全覆写' : '将新建参考书'}：${summary.books} 本、${summary.chapters} 章、${summary.mib} MiB。` +
              (replacing ? '覆写期间该参考书不会用于生成，完成后才会切换为可用内容。确定继续吗？' : '导入期间参考书不会用于生成，完成后自动可用。确定导入吗？'),
            replacing ? '确认覆写参考书' : '确认导入参考书',
            {
              type: replacing ? 'warning' : 'info',
              confirmButtonText: replacing ? '确认覆写' : '确认导入',
              cancelButtonText: '取消',
            },
          )
        } catch {
          return
        }
        if (generation !== projectGeneration || requestedProjectId !== projectId()) return
        const res = await referenceApi.importLocal(requestedProjectId, bundle, importMode)
        if (generation !== projectGeneration || requestedProjectId !== projectId()) return
        const data: any = res.data
        ElMessage.success(`${replacing ? '覆写' : '导入'}成功，共处理 ${data.count} 本参考书`)
      } else {
        if (generation !== projectGeneration || requestedProjectId !== projectId()) return
        const formData = new FormData()
        formData.append('file', file)
        formData.append('title', file.name.replace(/\.[^.]+$/, ''))
        formData.append('author', '')
        formData.append('genre', '')
        const res = await referenceApi.upload(requestedProjectId, formData)
        if (generation !== projectGeneration || requestedProjectId !== projectId()) return
        if ((res.data as any).data) references.value.push((res.data as any).data)
        ElMessage.success('上传成功')
      }
      await fetchRefs()
    } catch (error: any) {
      if (generation === projectGeneration && requestedProjectId === projectId()) {
        ElMessage.error(getApiErrorMessage(error, '参考书导入失败'))
      }
    } finally {
      if (localFileInput.value) localFileInput.value.value = ''
      if (bundleFileInput.value) bundleFileInput.value.value = ''
    }
  }

  watch(() => downloadStore.tasks, mergeTrackedDownloadState, { deep: true })
  onBeforeUnmount(() => {
    mounted = false
    projectGeneration++
    listRequest++
  })

  return {
    loading, references, deleting, settingContinuation, exporting, exportingBatch, resuming,
    selectedIds, localFileInput, bundleFileInput, localImportMode,
    referenceStatusText, referenceStatusType, fetchRefs, resetForProjectChange,
    handleSelectionChange, setAsContinuationSource, resumeReferenceDownload, deleteReference,
    exportSingle, exportBatch, handleLocalFile,
  }
}
