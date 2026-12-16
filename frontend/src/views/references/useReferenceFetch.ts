import { ref, computed, onUnmounted } from 'vue'
import { ElMessage } from 'element-plus'
import { getApiErrorMessage, referenceApi, streamSearchNovels } from '@/api'
import type { NovelSearchResult, FetchBookInfo, FetchChapterInfo, NovelSiteCatalog, ResolvedNovelURL } from '@/api'
import { useDownloadStore } from '@/stores/download'

/**
 * Return only chapters that can be downloaded from a selected range.
 * A missing `accessible` flag is treated as accessible for compatibility with
 * older source adapters that did not expose VIP metadata.
 */
export function accessibleChapterIds(
  chapters: (Pick<FetchChapterInfo, 'chapter_id'> & Partial<Pick<FetchChapterInfo, 'accessible'>>)[],
): string[] {
  return chapters
    .filter(chapter => chapter.accessible !== false)
    .map(chapter => chapter.chapter_id)
}

/**
 * Download APIs require unique, non-empty IDs. Keep the source order while
 * removing malformed or repeated IDs introduced by a source adapter.
 */
export function normalizeAccessibleChapterIds(
  chapters: (Pick<FetchChapterInfo, 'chapter_id'> & Partial<Pick<FetchChapterInfo, 'accessible'>>)[],
): string[] {
  const seen = new Set<string>()
  const result: string[] = []
  for (const chapterID of accessibleChapterIds(chapters)) {
    const normalized = typeof chapterID === 'string' ? chapterID.trim() : ''
    if (!normalized || seen.has(normalized)) continue
    seen.add(normalized)
    result.push(normalized)
  }
  return result
}

type ProjectIDSource = string | (() => string)

export function useReferenceFetch(projectIdSource: ProjectIDSource, onImportDone: () => Promise<void>) {
  const downloadStore = useDownloadStore()

  const currentProjectId = () => (
    typeof projectIdSource === 'function' ? projectIdSource() : projectIdSource
  ).trim()

  const showFetchDialog = ref(false)
  const fetchStep = ref<'search' | 'results' | 'chapters' | 'importing'>('search')

  const PAGE_SIZE = 10
  const searchKeyword = ref('')
  const searchLoading = ref(false)
  const searchResults = ref<NovelSearchResult[]>([])
  const searchPage = ref(0)
  const searchStreamStatus = ref('')
  const siteCatalogLoading = ref(false)
  const siteCatalog = ref<NovelSiteCatalog | null>(null)
  const selectedSearchSites = ref<string[]>([])
  const directBookURL = ref('')
  const urlResolving = ref(false)
  const resolvedSourceMeta = ref<ResolvedNovelURL | null>(null)
  let _searchAbort: AbortController | null = null

  const totalPages = computed(() => Math.ceil(searchResults.value.length / PAGE_SIZE))
  const pagedResults = computed(() =>
    searchResults.value.slice(searchPage.value * PAGE_SIZE, (searchPage.value + 1) * PAGE_SIZE)
  )

  const selectedBook = ref<NovelSearchResult | null>(null)
  const bookInfo = ref<FetchBookInfo | null>(null)
  const bookInfoLoading = ref(false)
  const fetchGenre = ref('')
  const selectedChapterRange = ref<[number, number]>([0, 0])

  const importingBookTitle = ref('')
  const importStartedTotal = ref(0)
  const importStarting = ref(false)

  let searchGeneration = 0
  let bookInfoGeneration = 0
  let urlResolutionGeneration = 0
  let siteCatalogGeneration = 0
  let importGeneration = 0

  const fetchDialogTitle = computed(() => {
    if (fetchStep.value === 'search') return '搜索参考书'
    if (fetchStep.value === 'results') return `搜索结果：${searchKeyword.value}`
    if (fetchStep.value === 'chapters') return bookInfo.value?.title ?? '选择章节'
    return '下载已启动'
  })

  const flatChapters = computed((): FetchChapterInfo[] => {
    if (!bookInfo.value) return []
    return bookInfo.value.volumes.flatMap(v => v.chapters)
  })

  const chapterRangeMarks = computed(() => {
    const total = flatChapters.value.length
    if (total === 0) return {}
    return { 0: '1', [total - 1]: String(total) }
  })

  function openFetchDialog() {
    searchGeneration++
    bookInfoGeneration++
    urlResolutionGeneration++
    if (_searchAbort) { _searchAbort.abort(); _searchAbort = null }
    fetchStep.value = 'search'
    searchKeyword.value = ''
    searchLoading.value = false
    searchResults.value = []
    searchStreamStatus.value = ''
    bookInfo.value = null
    selectedBook.value = null
    fetchGenre.value = ''
    directBookURL.value = ''
    resolvedSourceMeta.value = null
    showFetchDialog.value = true
    void ensureNovelSiteCatalog(true)
  }

  function invalidateRequests() {
    searchGeneration++
    bookInfoGeneration++
    urlResolutionGeneration++
    siteCatalogGeneration++
    importGeneration++
    if (_searchAbort) {
      _searchAbort.abort()
      _searchAbort = null
    }
  }

  function resetForProjectChange() {
    invalidateRequests()
    showFetchDialog.value = false
    fetchStep.value = 'search'
    searchKeyword.value = ''
    searchLoading.value = false
    searchResults.value = []
    searchPage.value = 0
    searchStreamStatus.value = ''
    siteCatalogLoading.value = false
    siteCatalog.value = null
    selectedSearchSites.value = []
    directBookURL.value = ''
    urlResolving.value = false
    resolvedSourceMeta.value = null
    selectedBook.value = null
    bookInfo.value = null
    bookInfoLoading.value = false
    fetchGenre.value = ''
    selectedChapterRange.value = [0, 0]
    importingBookTitle.value = ''
    importStartedTotal.value = 0
    importStarting.value = false
  }

  function handleFetchDialogClose(done: () => void) {
    invalidateRequests()
    done()
  }

  function resetSearchSiteSelection() {
    selectedSearchSites.value = [...(siteCatalog.value?.sites ?? [])]
  }

  async function ensureNovelSiteCatalog(resetSelection = false) {
    // A reset (dialog reopen) supersedes an in-flight request so an old
    // response cannot repopulate a newly opened dialog.
    if (siteCatalogLoading.value && !resetSelection) return
    if (siteCatalog.value && !resetSelection) return
    const generation = ++siteCatalogGeneration
    const projectId = currentProjectId()
    if (!projectId) return
    siteCatalogLoading.value = true
    try {
      const res = await referenceApi.listNovelSites(projectId)
      if (generation !== siteCatalogGeneration) return
      const data = res.data as NovelSiteCatalog
      siteCatalog.value = data
      const available = data.sites ?? []
      if (resetSelection || selectedSearchSites.value.length === 0) {
        selectedSearchSites.value = [...available]
      } else {
        const allowed = new Set(available)
        selectedSearchSites.value = selectedSearchSites.value.filter(site => allowed.has(site))
        if (selectedSearchSites.value.length === 0) {
          selectedSearchSites.value = [...available]
        }
      }
    } catch (e: any) {
      if (generation !== siteCatalogGeneration) return
      siteCatalog.value = null
      selectedSearchSites.value = []
      ElMessage.warning(getApiErrorMessage(e, '加载书源列表失败，将使用后端默认站点集合'))
    } finally {
      if (generation === siteCatalogGeneration) siteCatalogLoading.value = false
    }
  }

  function selectedSearchSitesPayload(): string[] | null {
    const available = siteCatalog.value?.sites ?? []
    if (available.length === 0) return null
    const selected = new Set(selectedSearchSites.value)
    if (selected.size === available.length && available.every(site => selected.has(site))) return null
    return [...selectedSearchSites.value]
  }

  async function doSearch() {
    const kw = searchKeyword.value.trim()
    if (!kw) return
    if (siteCatalog.value && selectedSearchSites.value.length === 0) {
      ElMessage.warning('请至少选择一个搜索站点')
      return
    }
    if (_searchAbort) _searchAbort.abort()
    const controller = new AbortController()
    _searchAbort = controller
    const signal = controller.signal
    const generation = ++searchGeneration
    const projectId = currentProjectId()
    if (!projectId) return
    const sites = selectedSearchSitesPayload()
    searchLoading.value = true
    searchResults.value = []
    searchPage.value = 0
    searchStreamStatus.value = '正在连接各站点…'
    fetchStep.value = 'results'
    let siteCount = 0
    try {
      for await (const event of streamSearchNovels(projectId, kw, { signal, sites })) {
        if (generation !== searchGeneration) return
        if (event.type === 'batch') {
          searchResults.value.push(...event.results)
          siteCount++
          searchStreamStatus.value = `已从 ${siteCount} 个站点获取 ${searchResults.value.length} 条结果…`
        } else if (event.type === 'done') {
          searchStreamStatus.value = `搜索完成，共 ${siteCount} 个站点，${event.total} 条结果`
        } else if (event.type === 'error') {
          ElMessage.error(`搜索出错：${event.message}`)
        }
      }
    } catch (e: any) {
      if (signal.aborted || generation !== searchGeneration) return
      try {
        const res = await referenceApi.searchNovels(projectId, kw, sites)
        if (generation !== searchGeneration) return
        searchResults.value = (res.data as any).results ?? []
        searchStreamStatus.value = `共 ${searchResults.value.length} 条结果`
      } catch (e2: any) {
        ElMessage.error(getApiErrorMessage(e2, '搜索失败，请稍后重试'))
      }
    } finally {
      if (generation === searchGeneration) {
        searchLoading.value = false
        if (_searchAbort === controller) _searchAbort = null
      }
    }
  }

  async function selectBook(book: NovelSearchResult, options: { preserveURLResolution?: boolean } = {}) {
    // A direct user selection invalidates a pending URL resolution. The URL
    // flow opts out because it intentionally selects the resolved book below.
    if (!options.preserveURLResolution) urlResolutionGeneration++
    const generation = ++bookInfoGeneration
    const projectId = currentProjectId()
    if (!projectId) return
    resolvedSourceMeta.value = null
    selectedBook.value = book
    bookInfo.value = null
    bookInfoLoading.value = true
    fetchStep.value = 'chapters'
    try {
      const res = await referenceApi.getBookInfo(projectId, book.site, book.book_id)
      if (generation !== bookInfoGeneration) return
      const resolvedBook = res.data as FetchBookInfo
      bookInfo.value = resolvedBook
      const total = resolvedBook.volumes?.reduce((sum, volume) => sum + (volume.chapters?.length ?? 0), 0) ?? 0
      selectedChapterRange.value = [0, Math.max(total - 1, 0)]
    } catch (e: any) {
      if (generation === bookInfoGeneration) {
        ElMessage.error(getApiErrorMessage(e, '获取章节列表失败'))
      }
    } finally {
      if (generation === bookInfoGeneration) bookInfoLoading.value = false
    }
  }

  async function resolveBookURLImport() {
    const rawURL = directBookURL.value.trim()
    if (!rawURL) return
    const generation = ++urlResolutionGeneration
    const projectId = currentProjectId()
    if (!projectId) return
    urlResolving.value = true
    try {
      const res = await referenceApi.resolveNovelURL(projectId, rawURL)
      if (generation !== urlResolutionGeneration) return
      const resolved = res.data as ResolvedNovelURL
      if (!resolved || !resolved.site || !resolved.book_id) {
        throw new Error('URL 解析结果缺少站点或书籍 ID')
      }
      resolvedSourceMeta.value = resolved
      await selectBook({
        site: resolved.site,
        book_id: resolved.book_id,
        book_url: resolved.url,
        cover_url: '',
        title: resolved.source_name || 'URL 导入',
        author: '',
        latest_chapter: '',
        update_date: '',
        word_count: '',
      }, { preserveURLResolution: true })
      if (
        generation === urlResolutionGeneration &&
        selectedBook.value?.site === resolved.site &&
        selectedBook.value?.book_id === resolved.book_id
      ) {
        resolvedSourceMeta.value = resolved
      }
    } catch (e: any) {
      if (generation === urlResolutionGeneration) {
        ElMessage.error(getApiErrorMessage(e, '解析书籍 URL 失败'))
      }
    } finally {
      if (generation === urlResolutionGeneration) urlResolving.value = false
    }
  }

  async function startFetchImport() {
    if (importStarting.value || !selectedBook.value || !bookInfo.value) return
    const flat = flatChapters.value
    if (flat.length === 0) {
      ElMessage.warning('当前书籍没有可用章节')
      return
    }
    const rawStart = Number.isFinite(selectedChapterRange.value[0]) ? selectedChapterRange.value[0] : 0
    const rawEnd = Number.isFinite(selectedChapterRange.value[1]) ? selectedChapterRange.value[1] : flat.length - 1
    const startIdx = Math.max(0, Math.min(flat.length - 1, Math.min(rawStart, rawEnd)))
    const endIdx = Math.max(startIdx, Math.min(flat.length - 1, Math.max(rawStart, rawEnd)))
    const selected = flat.slice(startIdx, endIdx + 1)
    const chapterIds = normalizeAccessibleChapterIds(selected)
    if (chapterIds.length === 0) {
      ElMessage.warning('所选范围内没有可下载的免费章节')
      return
    }
    const skipped = selected.length - chapterIds.length
    if (skipped > 0) {
      ElMessage.info(`已跳过 ${skipped} 个 VIP/付费章节`)
    }

    const projectId = currentProjectId()
    if (!projectId) return
    const generation = ++importGeneration
    const taskTitle = bookInfo.value.title
    const taskBook = selectedBook.value

    importingBookTitle.value = taskTitle
    importStartedTotal.value = chapterIds.length
    fetchStep.value = 'importing'
    importStarting.value = true

    try {
      const res = await referenceApi.startFetchImport(projectId, {
        site: taskBook.site,
        book_id: taskBook.book_id,
        title: taskTitle,
        author: bookInfo.value.author,
        genre: fetchGenre.value,
        chapter_ids: chapterIds,
      })
      const data: any = res.data
      if (!data || typeof data.ref_id !== 'string' || !data.ref_id.trim()) {
        throw new Error('下载任务响应缺少参考书 ID')
      }
      downloadStore.addTask(
        data.ref_id,
        projectId,
        taskTitle,
        data.fetch_total ?? chapterIds.length,
      )
      if (generation !== importGeneration || projectId !== currentProjectId()) return
      try {
        await onImportDone()
      } catch (refreshError: any) {
        // The task is already durable; a list refresh failure must not turn a
        // successful queue operation into a false "start failed" message.
        ElMessage.warning(getApiErrorMessage(refreshError, '下载已启动，但参考书列表刷新失败'))
      }
    } catch (e: any) {
      if (generation !== importGeneration || projectId !== currentProjectId()) return
      ElMessage.error(getApiErrorMessage(e, '启动下载失败'))
      fetchStep.value = 'chapters'
    } finally {
      if (generation === importGeneration) importStarting.value = false
    }
  }

  onUnmounted(invalidateRequests)

  return {
    showFetchDialog,
    fetchStep,
    searchKeyword,
    searchLoading,
    searchResults,
    searchPage,
    searchStreamStatus,
    siteCatalogLoading,
    siteCatalog,
    selectedSearchSites,
    directBookURL,
    urlResolving,
    resolvedSourceMeta,
    totalPages,
    pagedResults,
    selectedBook,
    bookInfo,
    bookInfoLoading,
    fetchGenre,
    selectedChapterRange,
    importingBookTitle,
    importStartedTotal,
    importStarting,
    fetchDialogTitle,
    flatChapters,
    chapterRangeMarks,
    openFetchDialog,
    handleFetchDialogClose,
    resetForProjectChange,
    resetSearchSiteSelection,
    ensureNovelSiteCatalog,
    doSearch,
    selectBook,
    resolveBookURLImport,
    startFetchImport,
  }
}
