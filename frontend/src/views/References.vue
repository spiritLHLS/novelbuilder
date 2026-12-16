<template>
  <div class="references">
    <div class="page-header">
      <h1>参考书管理</h1>
      <div class="header-actions">
        <!-- Local reference files accepted by the upload API. -->
        <input
          ref="localFileInput"
          type="file"
          accept=".txt,.text,.md,.markdown,.pdf,.epub"
          style="display:none"
          @change="handleLocalFile"
        />
        <el-button type="default" @click="localFileInput?.click()">
          <el-icon><Upload /></el-icon>本地添加
        </el-button>
        <!-- Replace semantics belong to exported JSON bundles, not ordinary files. -->
        <input
          ref="bundleFileInput"
          type="file"
          accept=".json,application/json"
          style="display:none"
          @change="handleLocalFile"
        />
        <div class="json-import-actions">
          <span>JSON 包：</span>
          <el-select v-model="localImportMode" size="default" style="width: 126px">
            <el-option label="同名新建" value="create" />
            <el-option label="同名覆写" value="replace" />
          </el-select>
          <el-button type="default" @click="bundleFileInput?.click()">导入</el-button>
        </div>

        <!-- Batch export selected -->
        <el-button
          v-if="selectedIds.length > 0"
          type="success"
          @click="exportBatch"
          :loading="exportingBatch"
        >
          <el-icon><DocumentCopy /></el-icon>导出已选 ({{ selectedIds.length }})
        </el-button>

        <!-- Multi-site search & download -->
        <el-button type="primary" @click="openFetchDialog">
          <el-icon><Search /></el-icon>从书库搜索导入
        </el-button>
      </div>
    </div>

    <PagedTable
      :data="references"
	  row-key="id"
      v-loading="loading"
      style="width: 100%"
      @selection-change="handleSelectionChange"
    >
      <el-table-column type="selection" width="45" reserve-selection />
      <el-table-column prop="title" label="书名" min-width="140" />
      <el-table-column prop="author" label="作者" width="110" />
      <el-table-column prop="genre" label="类型" width="80" />
      <el-table-column label="来源" width="90">
        <template #default="{ row }">
          <el-tag v-if="row.source_url" type="success" size="small">网络</el-tag>
          <el-tag v-else-if="row.fetch_site" type="primary" size="small">{{ row.fetch_site }}</el-tag>
          <el-tag v-else type="info" size="small">本地</el-tag>
        </template>
      </el-table-column>
      <el-table-column label="内容状态" width="140">
        <template #default="{ row }">
          <template v-if="row.status === 'importing'">
            <el-progress
              :percentage="row.fetch_total > 0 ? Math.round(row.fetch_done / row.fetch_total * 100) : 0"
              :stroke-width="8"
            />
            <span class="progress-text">正在导入 {{ row.fetch_done }}/{{ row.fetch_total }}</span>
          </template>
          <template v-else-if="row.status === 'import_failed'">
            <el-tag type="danger" size="small">导入失败</el-tag>
          </template>
          <template v-else-if="row.fetch_status === 'downloading'">
            <el-progress
              :percentage="row.fetch_total > 0 ? Math.round(row.fetch_done / row.fetch_total * 100) : 0"
              :stroke-width="6"
              style="width:100px"
            />
            <span class="progress-text">{{ row.fetch_done }}/{{ row.fetch_total }}</span>
          </template>
          <el-tag v-else-if="row.fetch_status === 'completed'" type="success" size="small">已下载</el-tag>
          <el-tag v-else-if="row.fetch_status === 'paused'" type="warning" size="small">已暂停</el-tag>
          <el-tag v-else-if="row.fetch_status === 'failed'" type="danger" size="small">下载失败</el-tag>
          <el-tag v-else type="info" size="small">—</el-tag>
        </template>
      </el-table-column>
      <el-table-column prop="status" label="分析状态" width="90">
        <template #default="{ row }">
          <el-tag :type="referenceStatusType(row.status)" size="small">
            {{ referenceStatusText(row.status) }}
          </el-tag>
        </template>
      </el-table-column>
      <el-table-column label="操作" width="218" fixed="right" align="center">
        <template #default="{ row }">
          <div class="reference-actions">
            <el-tooltip content="章节管理" placement="top">
              <span><el-button class="table-icon-action" text :icon="Collection" aria-label="章节管理" :disabled="row.status === 'importing' || row.status === 'import_failed'" @click="openChaptersDialog(row)" /></span>
            </el-tooltip>
            <el-tooltip content="全书结构分析：提取人物、世界观、结构、术语与伏笔" placement="top">
              <span><el-button class="table-icon-action" text type="primary" :icon="DataAnalysis" aria-label="全书结构分析" :disabled="row.status === 'importing' || row.status === 'import_failed'" @click="openDeepAnalysisDialog(row)" /></span>
            </el-tooltip>
            <el-tooltip content="设为续写底本" placement="top">
              <span><el-button class="table-icon-action" text type="warning" :icon="Reading" aria-label="设为续写底本" :loading="settingContinuation === row.id" :disabled="row.status === 'importing' || row.status === 'import_failed' || settingContinuation !== null" @click="setAsContinuationSource(row)" /></span>
            </el-tooltip>
            <el-tooltip content="导出参考书" placement="top">
              <span><el-button class="table-icon-action" text type="success" :icon="Download" aria-label="导出参考书" :disabled="row.status === 'importing' || row.status === 'import_failed'" :loading="exporting.has(row.id)" @click="exportSingle(row)" /></span>
            </el-tooltip>
            <el-tooltip v-if="row.fetch_status === 'paused' || row.fetch_status === 'failed'" content="继续下载" placement="top">
              <span><el-button class="table-icon-action" text type="warning" :icon="RefreshRight" aria-label="继续下载" :loading="resuming.has(row.id)" :disabled="resuming.has(row.id)" @click="resumeReferenceDownload(row)" /></span>
            </el-tooltip>
            <el-tooltip content="删除参考书" placement="top">
              <span><el-button class="table-icon-action" text type="danger" :icon="Delete" aria-label="删除参考书" :disabled="row.status === 'importing'" :loading="deleting.has(row.id)" @click="deleteReference(row.id)" /></span>
            </el-tooltip>
          </div>
        </template>
      </el-table-column>
    </PagedTable>

    <!-- ── Chapter Management Dialog ────────────────────────────────────── -->
    <el-dialog
      v-model="showChaptersDialog"
      :title="`章节管理：${chapterRefTitle}`"
      width="780px"
      top="5vh"
    >
      <div class="chapter-toolbar">
        <el-input
          v-model="chapterSearch"
          placeholder="搜索章节标题…"
          clearable
          style="width:240px"
          @input="chapterSearchPage = 1"
        />
        <div class="chapter-toolbar-right">
          <el-checkbox
            v-model="chapterSelectAll"
            :indeterminate="isChapterIndeterminate"
          >全选本页</el-checkbox>
          <el-button
            size="small"
            type="danger"
            :disabled="selectedChapterIds.length === 0"
            :loading="deletingChapters"
            @click="batchDeleteChapters"
          >
            <el-icon><Delete /></el-icon>删除选中 ({{ selectedChapterIds.length }})
          </el-button>
        </div>
      </div>

      <div v-if="chaptersLoading" class="loading-block">
        <el-icon class="is-loading"><Loading /></el-icon> 加载章节…
      </div>
      <el-table
        v-else
        :data="pagedChapters"
        size="small"
        style="width:100%"
        @selection-change="handleChapterSelectionChange"
        ref="chapterTableRef"
      >
        <el-table-column type="selection" width="45" />
        <el-table-column prop="chapter_no" label="序号" width="60" />
        <el-table-column prop="title" label="章节标题" min-width="200" />
        <el-table-column prop="word_count" label="字数" width="70" />
        <el-table-column label="操作" width="80">
          <template #default="{ row }">
            <el-button size="small" type="danger" link @click="deleteSingleChapter(row.id)">删除</el-button>
          </template>
        </el-table-column>
      </el-table>

      <div class="chapter-pagination">
        <el-pagination
          v-model:current-page="chapterSearchPage"
          v-model:page-size="chapterPageSize"
          :page-sizes="[10, 20, 50, 100]"
          :total="filteredChapters.length"
          layout="total, sizes, prev, pager, next, jumper"
          size="small"
        />
      </div>

      <div class="chapter-footer-hint" v-if="chapters.length > 0">
        共 {{ chapters.length }} 章（已删 {{ deletedCount }} 章）
      </div>

      <el-empty v-if="!chaptersLoading && filteredChapters.length === 0" description="暂无章节" />
    </el-dialog>

    <!-- ── Multi-step Fetch Dialog ─────────────────────────────────────── -->
    <el-dialog
      v-model="showFetchDialog"
      :title="fetchDialogTitle"
      width="660px"
      :close-on-click-modal="fetchStep !== 'importing'"
      :before-close="handleFetchDialogClose"
      top="6vh"
    >
      <!-- STEP 1: search -->
      <div v-if="fetchStep === 'search'" class="fetch-step">
        <el-input
          v-model="searchKeyword"
          placeholder="输入书名或作者名搜索…"
          size="large"
          clearable
          @keydown.enter="doSearch"
        >
          <template #append>
            <el-button :loading="searchLoading" @click="doSearch">搜索</el-button>
          </template>
        </el-input>
        <div class="step-hint">支持笔趣阁、起点、晋江等多站点聚合搜索</div>

        <div class="site-settings-card">
          <div class="site-settings-header">
            <div>
              <div class="site-settings-title">搜索书源</div>
              <div class="site-settings-meta" v-if="siteCatalog">
                默认已启用全部 {{ siteCatalog.count }} 个可搜索站点
                <span v-if="siteCatalog.legado_source_count">，另有 {{ siteCatalog.legado_source_count }} 个阅读书源支持下方 URL 直导</span>
              </div>
              <div class="site-settings-meta" v-else>
                未加载到书源清单时，将回退到后端默认站点集合
              </div>
            </div>
            <div class="site-settings-actions">
              <el-button link :disabled="siteCatalogLoading || !siteCatalog?.sites?.length" @click="resetSearchSiteSelection">全选</el-button>
              <el-button link :disabled="siteCatalogLoading || !selectedSearchSites.length" @click="selectedSearchSites = []">清空</el-button>
            </div>
          </div>

          <el-skeleton :loading="siteCatalogLoading" animated :rows="2">
            <template #default>
              <el-select
                v-model="selectedSearchSites"
                multiple
                filterable
                clearable
                collapse-tags
                collapse-tags-tooltip
                placeholder="选择搜索站点（默认全选）"
                style="width: 100%"
              >
                <el-option v-for="site in siteCatalog?.sites ?? []" :key="site" :label="site" :value="site" />
              </el-select>
              <div class="site-settings-footer">
                <span v-if="siteCatalog">已选 {{ selectedSearchSites.length }} / {{ siteCatalog.count }} 个搜索站点</span>
                <span v-if="siteCatalog?.legado_source_count">阅读书源不参与聚合搜索，但支持 URL 解析导入</span>
              </div>
            </template>
          </el-skeleton>
        </div>

        <el-divider>或直接粘贴书籍 URL</el-divider>

        <el-input
          v-model="directBookURL"
          placeholder="粘贴书籍详情页 URL，支持 novel-downloader 内置站点与阅读书源"
          clearable
          @keydown.enter="resolveBookURLImport"
        >
          <template #append>
            <el-button :loading="urlResolving" @click="resolveBookURLImport">解析 URL</el-button>
          </template>
        </el-input>
        <div class="step-hint">URL 导入会先解析站点与 book_id，再进入章节选择。</div>
      </div>

      <!-- STEP 2: results -->
      <div v-else-if="fetchStep === 'results'" class="fetch-step">
        <div class="results-header">
          <span class="results-count">
            <template v-if="searchLoading">
              <el-icon class="is-loading"><Loading /></el-icon>
              {{ searchStreamStatus || '搜索中…' }}
            </template>
            <template v-else>
              共 {{ searchResults.length }} 条结果
              <span v-if="totalPages > 1">（第 {{ searchPage + 1 }} / {{ totalPages }} 页）</span>
            </template>
          </span>
          <el-button link @click="fetchStep = 'search'">重新搜索</el-button>
        </div>
        <div class="results-list">
          <div
            v-for="(r, i) in pagedResults"
            :key="`${r.site}-${r.book_id}-${i}`"
            class="result-item"
            @click="selectBook(r)"
          >
            <div class="result-main">
              <span class="result-title">{{ r.title }}</span>
              <el-tag size="small" type="primary" class="site-tag">{{ r.site }}</el-tag>
            </div>
            <div class="result-meta">
              <span v-if="r.author">作者：{{ r.author }}</span>
              <span v-if="r.word_count">字数：{{ r.word_count }}</span>
              <span v-if="r.latest_chapter" class="latest-chap">最新：{{ r.latest_chapter }}</span>
            </div>
          </div>
          <el-empty v-if="searchResults.length === 0" description="未找到相关结果，请换个关键字" />
        </div>
        <!-- Pagination -->
        <div v-if="totalPages > 1" class="results-pagination">
          <el-button size="small" :disabled="searchPage === 0" @click="searchPage--">上一页</el-button>
          <span class="page-indicator">{{ searchPage + 1 }} / {{ totalPages }}</span>
          <el-button size="small" :disabled="searchPage >= totalPages - 1" @click="searchPage++">下一页</el-button>
        </div>
      </div>

      <!-- STEP 3: chapters preview -->
      <div v-else-if="fetchStep === 'chapters'" class="fetch-step">
        <div v-if="bookInfoLoading" class="loading-block">
          <el-icon class="is-loading"><Loading /></el-icon>
          <span>正在获取章节列表…</span>
        </div>
        <template v-else-if="bookInfo">
          <div v-if="resolvedSourceMeta" class="source-url-info">
            <el-tag size="small" :type="resolvedSourceMeta.source_kind === 'legado' ? 'warning' : 'success'">
              {{ resolvedSourceMeta.source_kind === 'legado' ? '阅读书源 URL' : '书籍 URL' }}
            </el-tag>
            <span v-if="resolvedSourceMeta.source_name">{{ resolvedSourceMeta.source_name }}</span>
            <a :href="resolvedSourceMeta.url" target="_blank" rel="noreferrer noopener">{{ resolvedSourceMeta.url }}</a>
          </div>

          <!-- Book header -->
          <div class="book-header">
            <img v-if="bookInfo.cover_url" :src="bookInfo.cover_url" class="book-cover" alt="封面" />
            <div class="book-meta">
              <div class="book-title">{{ bookInfo.title }}</div>
              <div class="book-author" v-if="bookInfo.author">作者：{{ bookInfo.author }}</div>
              <div class="book-chapters">共 {{ bookInfo.total_chapters }} 章</div>
              <div class="book-summary" v-if="bookInfo.summary">{{ bookInfo.summary.slice(0, 120) }}{{ bookInfo.summary.length > 120 ? '…' : '' }}</div>
            </div>
          </div>

          <!-- Genre -->
          <el-form label-width="80px" style="margin-top:16px">
            <el-form-item label="分类">
              <el-select v-model="fetchGenre" placeholder="选择类型" style="width:180px" clearable>
                <el-option v-for="g in genres" :key="g" :label="g" :value="g" />
              </el-select>
            </el-form-item>
            <el-form-item label="章节范围">
              <el-slider
                v-model="selectedChapterRange"
                range
                :min="0"
                :max="Math.max(flatChapters.length - 1, 0)"
                :marks="chapterRangeMarks"
                style="width: 100%; margin: 0 8px;"
              />
              <div class="range-label">
                第 {{ selectedChapterRange[0] + 1 }} 章 ～ 第 {{ selectedChapterRange[1] + 1 }} 章
                （共 {{ selectedChapterRange[1] - selectedChapterRange[0] + 1 }} 章）
              </div>
            </el-form-item>
          </el-form>

          <!-- Volume / chapter tree (collapsed) -->
          <el-collapse class="volume-collapse">
            <el-collapse-item
              v-for="(vol, vi) in bookInfo.volumes"
              :key="vi"
              :title="`${vol.volume_name}（${vol.chapters.length} 章）`"
            >
              <div class="chapter-list">
                <div
                  v-for="(ch, ci) in vol.chapters"
                  :key="ch.chapter_id"
                  class="chapter-item"
                  :class="{ inaccessible: !ch.accessible }"
                >
                  <el-icon v-if="!ch.accessible" title="VIP/付费章节"><Lock /></el-icon>
                  <span>{{ ci + 1 }}. {{ ch.title }}</span>
                </div>
              </div>
            </el-collapse-item>
          </el-collapse>
        </template>
        <el-alert v-else type="error" :closable="false" title="获取章节列表失败，请返回重试" />

        <div class="step-actions">
          <el-button @click="fetchStep = 'results'">返回</el-button>
          <el-button
            type="primary"
            :disabled="!bookInfo || bookInfoLoading || importStarting"
            :loading="importStarting"
            @click="startFetchImport"
          >
            开始导入
          </el-button>
        </div>
      </div>

      <!-- STEP 4: importing — now background, show brief confirmation -->
      <div v-else-if="fetchStep === 'importing'" class="fetch-step importing-step">
        <el-result icon="success" title="下载已在后台启动">
          <template #sub-title>
            <p>《{{ importingBookTitle }}》正在后台下载，共 {{ importStartedTotal }} 章。</p>
            <p>您可以切换到其他页面，右下角下载管理器会持续显示进度。</p>
          </template>
          <template #extra>
            <el-button type="primary" @click="showFetchDialog = false">知道了</el-button>
          </template>
        </el-result>
      </div>
    </el-dialog>

    <!-- ── Deep Analysis Dialog ─────────────────────────────────────────── -->
    <el-dialog
      v-model="showDeepAnalysisDialog"
      title="全书结构分析"
      width="720px"
      @closed="stopDeepAnalysisPoll"
    >
      <div v-if="deepAnalysisDialogLoading" class="loading-block">
        <el-icon class="is-loading"><Loading /></el-icon> 正在查询分析状态…
      </div>
      <template v-else>
        <div v-if="deepAnalysisJob" class="deep-analysis-status">
          <div class="da-header">
            <span class="da-title">{{ deepAnalysisRef?.title }}</span>
            <el-tag :type="daStatusType" size="small">{{ daStatusText }}</el-tag>
          </div>
          <template v-if="deepAnalysisJob.status === 'running' || deepAnalysisJob.status === 'pending'">
            <el-progress
              :percentage="deepAnalysisJob.total_chunks > 0
                ? Math.round(deepAnalysisJob.done_chunks / deepAnalysisJob.total_chunks * 100)
                : 0"
              :stroke-width="10"
              :format="() => `${deepAnalysisJob.done_chunks} / ${deepAnalysisJob.total_chunks} 块`"
              style="margin: 16px 0"
            />
            <p class="da-hint">分析在后台运行中，可关闭此窗口稍后回看进度</p>
          </template>
          <el-alert v-else-if="deepAnalysisJob.status === 'failed'"
            type="error" :title="deepAnalysisJob.error_message || '分析失败'" :closable="false"
            style="margin-top:12px" show-icon />
          <template v-else-if="deepAnalysisJob.status === 'completed'">
            <el-alert
              type="success" title="深度分析完成，以下为提取结果预览" :closable="false"
              style="margin: 12px 0" show-icon />
            <el-alert
              v-if="deepAnalysisJob.import_status === 'completed'"
              type="success"
              :title="daImportStatusText"
              :closable="false"
              style="margin: 12px 0"
              show-icon
            />
            <el-alert
              v-else-if="deepAnalysisJob.import_status === 'processing'"
              type="info"
              :title="daImportStatusText"
              :closable="false"
              style="margin: 12px 0"
              show-icon
            />
            <el-alert
              v-else-if="deepAnalysisJob.import_status === 'failed'"
              type="error"
              :title="deepAnalysisJob.import_error || daImportStatusText"
              :closable="false"
              style="margin: 12px 0"
              show-icon
            />
            <el-tabs class="da-result-tabs">
              <el-tab-pane :label="`人物设定（${daChars.length} 个）`">
                <div class="da-result-scroll">
                  <div v-if="daChars.length > 0">
                    <div v-for="ch in daChars" :key="ch.name" class="da-char-item">
                      <div class="da-char-header">
                        <strong class="da-char-name">{{ ch.name }}</strong>
                        <el-tag size="small" :type="roleTagType(ch.role)">{{ ch.role || '其他' }}</el-tag>
                      </div>
                      <p class="da-char-desc">{{ ch.description }}</p>
                      <div v-if="ch.traits?.length" class="da-char-traits">
                        <el-tag v-for="t in ch.traits" :key="t" size="small" type="info" style="margin:2px">{{ t }}</el-tag>
                      </div>
                    </div>
                  </div>
                  <el-empty v-else description="未提取到人物信息" />
                </div>
              </el-tab-pane>
              <el-tab-pane label="世界观">
                <div class="da-result-scroll" v-if="daWorld && Object.keys(daWorld).length > 0">
                  <div class="da-world-item" v-if="daWorld.setting">
                    <div class="da-world-label">世界背景</div>
                    <div class="da-world-value">{{ daWorld.setting }}</div>
                  </div>
                  <div class="da-world-item" v-if="daWorld.time_period">
                    <div class="da-world-label">时代背景</div>
                    <div class="da-world-value">{{ daWorld.time_period }}</div>
                  </div>
                  <div class="da-world-item" v-if="daWorld.locations?.length">
                    <div class="da-world-label">主要场景</div>
                    <div class="da-world-tags">
                      <el-tag v-for="loc in daWorld.locations" :key="loc" size="small" style="margin:2px">{{ loc }}</el-tag>
                    </div>
                  </div>
                  <div class="da-world-item" v-if="daWorld.systems?.length">
                    <div class="da-world-label">体系设定</div>
                    <div class="da-world-tags">
                      <el-tag v-for="sys in daWorld.systems" :key="sys" size="small" type="warning" style="margin:2px">{{ sys }}</el-tag>
                    </div>
                  </div>
                </div>
                <el-empty v-else description="未提取到世界观信息" />
              </el-tab-pane>
              <el-tab-pane :label="`大纲（${daOutline.length} 条）`">
                <div class="da-result-scroll">
                  <div v-if="daOutline.length > 0">
                    <div v-for="(node, idx) in daOutline" :key="idx" class="da-outline-item"
                      :class="node.level === 'meso' ? 'da-outline-sub' : node.level === 'micro' ? 'da-outline-sub2' : ''">
                      <span class="da-outline-idx">{{ idx + 1 }}.</span>
                      <span class="da-outline-title">{{ node.title }}</span>
                      <span class="da-outline-summary" v-if="node.summary || node.key_events">— {{ node.summary || node.key_events }}</span>
                    </div>
                  </div>
                  <el-empty v-else description="未提取到大纲信息" />
                </div>
              </el-tab-pane>
              <el-tab-pane :label="`术语（${daGlossary.length} 条）`">
                <div class="da-result-scroll">
                  <div v-if="daGlossary.length > 0">
                    <div v-for="(term, idx) in daGlossary" :key="idx" class="da-outline-item">
                      <el-tag size="small" type="info" style="margin-right:8px">{{ term.category || '概念' }}</el-tag>
                      <strong>{{ term.term }}</strong>
                      <span class="da-outline-summary" v-if="term.definition"> — {{ term.definition }}</span>
                    </div>
                  </div>
                  <el-empty v-else description="未提取到术语信息" />
                </div>
              </el-tab-pane>
              <el-tab-pane :label="`伏笔（${daForeshadowings.length} 条）`">
                <div class="da-result-scroll">
                  <div v-if="daForeshadowings.length > 0">
                    <div v-for="(fs, idx) in daForeshadowings" :key="idx" class="da-outline-item">
                      <span class="da-outline-idx">{{ idx + 1 }}.</span>
                      <span class="da-outline-title">{{ fs.content }}</span>
                      <div v-if="fs.related_characters?.length" style="margin-left:20px;margin-top:4px">
                        <el-tag v-for="c in fs.related_characters" :key="c" size="small" style="margin:2px">{{ c }}</el-tag>
                      </div>
                    </div>
                  </div>
                  <el-empty v-else description="未提取到伏笔信息" />
                </div>
              </el-tab-pane>
            </el-tabs>
          </template>
          <el-alert v-else-if="deepAnalysisJob.status === 'cancelled'"
            type="info"
            :title="deepAnalysisJob.done_chunks > 0
              ? `分析已取消（已完成 ${deepAnalysisJob.done_chunks}/${deepAnalysisJob.total_chunks} 块），点击「继续分析」可从断点续跑`
              : '分析已取消'"
            :closable="false"
            style="margin-top:12px" />
          <el-alert v-else-if="deepAnalysisJob.status === 'paused'"
            type="warning"
            title="深度分析已暂停，可在任务总控中继续"
            :closable="false"
            style="margin-top:12px" />
        </div>
        <div v-else class="da-empty">
          <p>点击「开始深度分析」将对整本参考书进行分块分析，自动提取人物设定、世界观和大纲，并可导入当前项目。</p>
          <p class="da-hint">大型小说（≥100万字）分析可能需要较长时间，任务在后台运行不影响其他操作。</p>
        </div>
      </template>
      <template #footer>
        <el-button @click="showDeepAnalysisDialog = false">关闭</el-button>
        <el-button
          v-if="!deepAnalysisJob || ['failed','cancelled'].includes(deepAnalysisJob.status)"
          type="primary"
          :loading="deepAnalysisStarting"
          @click="doStartDeepAnalysis"
        >{{ deepAnalysisJob?.done_chunks > 0 ? '继续分析' : '开始深度分析' }}</el-button>
        <el-button
          v-if="deepAnalysisJob && ['failed','cancelled','completed'].includes(deepAnalysisJob.status)"
          type="danger"
          plain
          :loading="deepAnalysisResetting"
          :disabled="deepAnalysisImportInProgress"
          @click="doResetDeepAnalysis"
        >重新分析</el-button>
        <el-button
          v-if="deepAnalysisJob?.status === 'pending' || deepAnalysisJob?.status === 'running'"
          type="warning"
          @click="cancelDeepAnalysis"
        >取消分析</el-button>
        <el-button
          v-if="deepAnalysisJob?.status === 'completed' && deepAnalysisJob.import_status !== 'completed'"
          type="success"
          :loading="deepAnalysisImporting || deepAnalysisImportInProgress"
          :disabled="deepAnalysisImportInProgress"
          @click="importDeepAnalysisResult"
        ><el-icon><Download /></el-icon>{{ deepAnalysisJob.import_status === 'failed' ? '重试导入' : '导入到项目' }}</el-button>
        <el-button
          v-else-if="deepAnalysisJob?.status === 'completed'"
          type="success"
          disabled
        ><el-icon><Download /></el-icon>已导入项目</el-button>
      </template>
    </el-dialog>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, watch } from 'vue'
import { useRoute } from 'vue-router'
import { Upload, Search, Loading, Lock, Delete, DocumentCopy, Download, Collection, DataAnalysis, Reading, RefreshRight } from '@element-plus/icons-vue'
import { useReferenceDeepAnalysis } from '@/views/references/useReferenceDeepAnalysis'
import { useReferenceChapters } from '@/views/references/useReferenceChapters'
import { useReferenceFetch } from '@/views/references/useReferenceFetch'
import { useReferenceLibrary } from '@/views/references/useReferenceLibrary'

const route = useRoute()
const projectId = computed(() => String(route.params.projectId || ''))

const genres = ['玄幻', '修真', '西幻', '都市', '历史', '科幻', '悬疑', '武侠', '其他']

// ─── reference list ───────────────────────────────────────────────────────────
const {
  loading,
  references,
  deleting,
  settingContinuation,
  exporting,
  exportingBatch,
  resuming,
  selectedIds,
  localFileInput,
  bundleFileInput,
  localImportMode,
  referenceStatusText,
  referenceStatusType,
  fetchRefs,
  resetForProjectChange: resetReferenceLibrary,
  handleSelectionChange,
  setAsContinuationSource,
  resumeReferenceDownload,
  deleteReference,
  exportSingle,
  exportBatch,
  handleLocalFile,
} = useReferenceLibrary(() => projectId.value)

// ─── composables ──────────────────────────────────────────────────────────────
const {
  showChaptersDialog,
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
  handleChapterSelectionChange,
  toggleSelectAllChapters,
  deleteSingleChapter,
  batchDeleteChapters,
  resetReferenceChapters,
} = useReferenceChapters()

const {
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
  resetForProjectChange: resetReferenceFetch,
  resetSearchSiteSelection,
  doSearch,
  selectBook,
  resolveBookURLImport,
  startFetchImport,
} = useReferenceFetch(() => projectId.value, fetchRefs)

const {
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
} = useReferenceDeepAnalysis(fetchRefs)

// ─── reference CRUD ───────────────────────────────────────────────────────────
onMounted(fetchRefs)

watch(projectId, (nextProjectId, previousProjectId) => {
  if (nextProjectId === previousProjectId) return
  resetReferenceLibrary()
  resetReferenceChapters()
  resetReferenceFetch()
  resetReferenceDeepAnalysis()
  if (nextProjectId) void fetchRefs()
})
</script>

<style scoped src="./References.css"></style>
