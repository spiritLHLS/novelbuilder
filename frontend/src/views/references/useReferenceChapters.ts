import { ref, computed, nextTick, watch } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { getApiErrorMessage, referenceApi } from '@/api'
import type { ReferenceChapter } from '@/api'
import { referenceMutationErrorMessage } from './referenceUiErrors'

export function mergeVisibleChapterSelection(
  selectedIds: string[],
  visibleIds: string[],
  selectedRows: Pick<ReferenceChapter, 'id'>[],
): string[] {
  const visible = new Set(visibleIds)
  const result = selectedIds.filter(id => !visible.has(id))
  const seen = new Set(result)
  for (const row of selectedRows) {
    if (row.id && !seen.has(row.id)) {
      seen.add(row.id)
      result.push(row.id)
    }
  }
  return result
}

export function setVisibleChapterSelection(
  selectedIds: string[],
  visibleIds: string[],
  checked: boolean,
): string[] {
  const visible = new Set(visibleIds)
  const result = selectedIds.filter((id, index, all) => !visible.has(id) && all.indexOf(id) === index)
  if (checked) {
    const seen = new Set(result)
    for (const id of visibleIds) {
      if (id && !seen.has(id)) {
        seen.add(id)
        result.push(id)
      }
    }
  }
  return result
}

export function useReferenceChapters() {
  const showChaptersDialog = ref(false)
  const chapterRefId = ref('')
  const chapterRefTitle = ref('')
  const chapters = ref<ReferenceChapter[]>([])
  const chaptersLoading = ref(false)
  const chapterSearch = ref('')
  const chapterSearchPage = ref(1)
  const chapterPageSize = ref(10)
  const selectedChapterIds = ref<string[]>([])
  const deletingChapters = ref(false)
  const chapterTableRef = ref<any>(null)
  const deletedCount = ref(0)
  let chaptersLoadGeneration = 0
  let syncingTableSelection = false

  const filteredChapters = computed(() => {
    const q = chapterSearch.value.trim().toLowerCase()
    if (!q) return chapters.value
    return chapters.value.filter(c => c.title.toLowerCase().includes(q))
  })

  const pagedChapters = computed(() => {
    const start = (chapterSearchPage.value - 1) * chapterPageSize.value
    return filteredChapters.value.slice(start, start + chapterPageSize.value)
  })

  const isChapterIndeterminate = computed(() => {
    const pageIds = pagedChapters.value.map(c => c.id)
    const selected = selectedChapterIds.value.filter(id => pageIds.includes(id))
    return pageIds.length > 0 && selected.length > 0 && selected.length < pageIds.length
  })

  const chapterSelectAll = computed<boolean>({
    get: () => {
      const pageIds = pagedChapters.value.map(c => c.id)
      return pageIds.length > 0 && pageIds.every(id => selectedChapterIds.value.includes(id))
    },
    set: checked => toggleSelectAllChapters(checked),
  })

  async function syncTableSelection() {
    await nextTick()
    const table = chapterTableRef.value
    if (!table) return
    const selected = new Set(selectedChapterIds.value)
    syncingTableSelection = true
    try {
      table.clearSelection()
      for (const row of pagedChapters.value) {
        if (selected.has(row.id)) table.toggleRowSelection(row, true)
      }
    } finally {
      syncingTableSelection = false
    }
  }

  watch([pagedChapters, selectedChapterIds], () => {
    void syncTableSelection()
  }, { deep: true })

  watch(filteredChapters, value => {
    const maxPage = Math.max(1, Math.ceil(value.length / chapterPageSize.value))
    if (chapterSearchPage.value > maxPage) chapterSearchPage.value = maxPage
  }, { deep: true })

  watch(chapterPageSize, () => {
    chapterSearchPage.value = 1
  })

  async function openChaptersDialog(row: any) {
    chapterRefId.value = row.id
    chapterRefTitle.value = row.title || row.id
    chapterSearch.value = ''
    chapterSearchPage.value = 1
    selectedChapterIds.value = []
    deletedCount.value = 0
    showChaptersDialog.value = true
    await loadChapters()
  }

  async function loadChapters() {
    const generation = ++chaptersLoadGeneration
    const refId = chapterRefId.value
    chaptersLoading.value = true
    try {
      const res = await referenceApi.listChapters(refId)
      if (generation !== chaptersLoadGeneration || refId !== chapterRefId.value) return
      chapters.value = (res.data as any).data || []
      selectedChapterIds.value = []
      chapterSearchPage.value = 1
    } catch (e: any) {
      if (generation === chaptersLoadGeneration && refId === chapterRefId.value) {
        ElMessage.error(getApiErrorMessage(e, '加载章节失败'))
      }
    } finally {
      if (generation === chaptersLoadGeneration) chaptersLoading.value = false
    }
  }

  function handleChapterSelectionChange(rows: ReferenceChapter[]) {
    if (syncingTableSelection) return
    const pageIds = pagedChapters.value.map(c => c.id)
    selectedChapterIds.value = mergeVisibleChapterSelection(selectedChapterIds.value, pageIds, rows)
  }

  function toggleSelectAllChapters(val: boolean) {
    const pageIds = pagedChapters.value.map(row => row.id)
    selectedChapterIds.value = setVisibleChapterSelection(selectedChapterIds.value, pageIds, val)
    void syncTableSelection()
  }

  async function deleteSingleChapter(id: string) {
    const generation = chaptersLoadGeneration
    const refId = chapterRefId.value
    try {
      await referenceApi.deleteChapter(id)
      if (generation !== chaptersLoadGeneration || refId !== chapterRefId.value) return
      chapters.value = chapters.value.filter(c => c.id !== id)
      selectedChapterIds.value = selectedChapterIds.value.filter(selectedId => selectedId !== id)
      deletedCount.value++
      ElMessage.success('章节已删除')
    } catch (error) {
      if (generation === chaptersLoadGeneration && refId === chapterRefId.value) {
        ElMessage.error(referenceMutationErrorMessage(error, '删除失败'))
      }
    }
  }

  async function batchDeleteChapters() {
    if (selectedChapterIds.value.length === 0) return
    const ids = [...selectedChapterIds.value]
    const refId = chapterRefId.value
    const generation = chaptersLoadGeneration
    try {
      await ElMessageBox.confirm(
        `确定删除选中的 ${ids.length} 章吗？`,
        '批量删除',
        { type: 'warning', confirmButtonText: '删除', cancelButtonText: '取消' },
      )
    } catch { return }
    deletingChapters.value = true
    try {
      await referenceApi.batchDeleteChapters(refId, ids)
      if (generation !== chaptersLoadGeneration || refId !== chapterRefId.value) return
      const deletedSet = new Set(ids)
      deletedCount.value += deletedSet.size
      chapters.value = chapters.value.filter(c => !deletedSet.has(c.id))
      selectedChapterIds.value = selectedChapterIds.value.filter(id => !deletedSet.has(id))
      ElMessage.success('批量删除成功')
    } catch (error) {
      if (generation === chaptersLoadGeneration && refId === chapterRefId.value) {
        ElMessage.error(referenceMutationErrorMessage(error, '批量删除失败'))
      }
    } finally {
      if (generation === chaptersLoadGeneration) deletingChapters.value = false
    }
  }

  function resetReferenceChapters() {
    chaptersLoadGeneration++
    showChaptersDialog.value = false
    chapterRefId.value = ''
    chapterRefTitle.value = ''
    chapters.value = []
    chaptersLoading.value = false
    chapterSearch.value = ''
    chapterSearchPage.value = 1
    selectedChapterIds.value = []
    deletingChapters.value = false
    deletedCount.value = 0
  }

  return {
    showChaptersDialog,
    chapterRefId,
    chapterRefTitle,
    chapters,
    chaptersLoading,
    chapterSearch,
    chapterSearchPage,
    chapterPageSize,
    selectedChapterIds,
    chapterSelectAll,
    deletingChapters,
    chapterTableRef,
    deletedCount,
    filteredChapters,
    pagedChapters,
    isChapterIndeterminate,
    openChaptersDialog,
    loadChapters,
    handleChapterSelectionChange,
    toggleSelectAllChapters,
    deleteSingleChapter,
    batchDeleteChapters,
    resetReferenceChapters,
  }
}
