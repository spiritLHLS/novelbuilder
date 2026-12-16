<template>
  <div class="blueprint">
    <div class="page-header">
      <h1>
        蓝图管理
        <el-tag v-if="isContinuationMode" type="warning" size="small" style="margin-left:8px;vertical-align:middle;">
          续写模式 · 续集从第 {{ continuationStartChapter }} 章开始
        </el-tag>
      </h1>
      <div class="blueprint-tools">
        <el-button type="primary" plain @click="openWorkshop">
          <el-icon><ChatLineRound /></el-icon>{{ volumes.length ? '互动构思 · 追加下一卷' : '互动构思 · 先写一卷' }}
        </el-button>
        <el-button type="info" plain @click="exportTemplate">
          <el-icon><Download /></el-icon>导出空白模板
        </el-button>
        <el-button v-if="currentBlueprint" type="success" plain @click="exportBlueprint">
          <el-icon><Download /></el-icon>导出蓝图
        </el-button>
        <el-button type="primary" plain @click="showImportDialog = true">
          <el-icon><Upload /></el-icon>导入蓝图
        </el-button>
      </div>
    </div>

    <!-- Import Blueprint Dialog -->
    <el-dialog v-model="showImportDialog" title="导入蓝图" width="600px">
      <el-alert type="warning" :closable="false" style="margin-bottom: 16px;">
        导入蓝图将覆盖世界观、角色、伏笔、卷册和章节大纲。章节正文会保留，但旧摘要、审查、人物沉淀、RAG 与图谱状态会失效并等待重建。
      </el-alert>
      <el-upload
        drag
        :auto-upload="false"
        :limit="1"
        accept=".json"
        :on-change="handleImportFileChange"
        :file-list="importFileList"
      >
        <el-icon class="el-icon--upload"><upload-filled /></el-icon>
        <div class="el-upload__text">
          将蓝图JSON文件拖到此处，或<em>点击上传</em>
        </div>
      </el-upload>
      <el-checkbox v-model="optimizeAfterImport" style="margin-top: 12px;">
        导入后立即用 AI 优化整书蓝图
      </el-checkbox>
      <template #footer>
        <el-button @click="showImportDialog = false">取消</el-button>
        <el-button type="primary" :loading="importing" @click="confirmImport">
          确认导入
        </el-button>
      </template>
    </el-dialog>

    <!-- Regenerate Config Dialog (only used for re-generation) -->
    <el-dialog v-model="dialogVisible" title="重新生成蓝图" width="520px" :close-on-click-modal="false">
      <el-form ref="genFormRef" :model="genForm" :rules="genFormRules" label-width="120px">
        <el-form-item label="卷数" prop="volume_count" required>
          <el-input-number v-model="genForm.volume_count" :min="1" :max="10" :step="1" style="width: 160px;" />
          <span class="form-hint">卷（必填，规划整本书的卷册数量）</span>
        </el-form-item>
        <el-form-item label="每章最少字数">
          <el-input-number v-model="genForm.chapter_words_min" :min="500" :max="20000" :step="500" style="width: 160px;" />
          <span class="form-hint">字</span>
        </el-form-item>
        <el-form-item label="每章最多字数">
          <el-input-number v-model="genForm.chapter_words_max" :min="500" :max="20000" :step="500" style="width: 160px;" />
          <span class="form-hint">字</span>
        </el-form-item>
        <el-form-item label="补充创意方向">
          <el-input v-model="genForm.idea" type="textarea" :rows="3"
            placeholder="可选：额外的创作方向或改动要点；留空则完全使用项目描述" />
        </el-form-item>
      </el-form>

      <el-alert type="warning" :closable="false" style="margin-top:4px;">
        整书重建会替换所有分卷、章纲和蓝图规划，保留正文。若只想追加一卷，请改用互动构思。
      </el-alert>

      <template #footer>
        <el-button @click="dialogVisible = false">取消</el-button>
        <el-button type="primary" :loading="generating" @click="confirmGenerate">
          确认重新生成
        </el-button>
      </template>
    </el-dialog>

    <!-- No Blueprint – inline config panel -->
    <el-alert v-if="blueprintLoadError" type="error" :closable="false" :title="blueprintLoadError">
      <el-button @click="fetchAll">重新加载</el-button>
    </el-alert>
    <el-card v-if="loaded && !blueprintLoadError && !currentBlueprint && !generating" shadow="hover" class="generate-panel">
      <div class="generate-panel-header">
        <el-icon :size="40" style="color: var(--nb-accent); flex-shrink: 0;"><Document /></el-icon>
        <div>
          <h3 style="margin: 0 0 4px; font-size: 18px; color: var(--nb-text-primary);">选择规划方式</h3>
          <p style="margin: 0; color: var(--nb-text-muted); font-size: 13px;">已经想好全书结构，可以一次规划所有卷。只有开头或一卷想法，也可以先讨论再开写。</p>
        </div>
      </div>

      <el-divider />

      <el-form ref="genFormRef" :model="genForm" :rules="genFormRules" label-width="130px" style="max-width: 560px; margin: 0 auto;">
        <el-form-item label="卷数" prop="volume_count" required>
          <el-input-number v-model="genForm.volume_count" :min="1" :max="10" :step="1" style="width: 160px;" />
          <span class="form-hint">卷（规划整本书的卷册数量）</span>
        </el-form-item>
        <el-form-item label="每章最少字数">
          <el-input-number v-model="genForm.chapter_words_min" :min="500" :max="20000" :step="500" style="width: 160px;" />
          <span class="form-hint">字</span>
        </el-form-item>
        <el-form-item label="每章最多字数">
          <el-input-number v-model="genForm.chapter_words_max" :min="500" :max="20000" :step="500" style="width: 160px;" />
          <span class="form-hint">字</span>
        </el-form-item>
        <el-form-item label="补充创意方向">
          <el-input v-model="genForm.idea" type="textarea" :rows="3"
            placeholder="可选：额外的创作方向或改动要点；留空则完全使用项目描述" style="width: 340px;" />
        </el-form-item>
      </el-form>

      <div class="blueprint-tools start-options">
        <el-button size="large" plain type="primary" @click="openWorkshop">互动构思 · 只定首卷</el-button>
        <el-button type="primary" size="large" :loading="generating" @click="quickGenerate">
          <el-icon><Promotion /></el-icon>
          一键生成整书蓝图
        </el-button>
      </div>
    </el-card>

    <!-- Generating Progress -->
    <el-card v-if="generating" shadow="hover" style="text-align: center; padding: 40px 20px;">
      <el-icon :size="48" class="is-loading" style="color: var(--nb-accent);"><Loading /></el-icon>
      <h3 :style="{ color: 'var(--nb-text-primary)', marginTop: '16px' }">正在生成蓝图...</h3>
      <p style="color: var(--nb-text-muted); margin-bottom: 24px;">AI正在构建世界设定、角色体系、故事大纲和卷册结构，请稍候</p>
      <el-steps :active="generatingStep" align-center style="max-width: 600px; margin: 0 auto;">
        <el-step title="初始化" description="创建任务" />
        <el-step title="AI创作" description="调用大模型" />
        <el-step title="解析数据" description="处理返回内容" />
        <el-step title="写入数据库" description="保存世界圣经/角色/大纲" />
        <el-step title="完成" description="蓝图就绪" />
      </el-steps>
    </el-card>

    <!-- Generation Failed -->
    <el-alert v-if="generationError" type="error" :title="'蓝图生成失败: ' + generationError"
      show-icon closable style="margin-bottom: 16px;" @close="generationError = ''" />

    <!-- Blueprint Content -->
    <template v-if="currentBlueprint && !generating">
      <div v-if="currentBlueprint.plan_mode && lastVolume" class="serial-plan">
        <div>
          <strong>逐卷规划 · 已到第 {{ lastVolume.volume_num }} 卷《{{ lastVolume.title }}》</strong>
          <p>第 {{ lastVolume.chapter_start }}–{{ lastVolume.chapter_end }} 章 · {{ currentBlueprint.plan_mode === 'serial_final' ? '已指定终卷' : '后续开放' }}</p>
          <p v-if="currentBlueprint.status !== 'approved'">先审核这版蓝图，批准后可以单独生成本卷细纲。卷级审核留到正文完成后。</p>
          <p v-else>可以先写已规划的部分，后续再追加新卷。</p>
        </div>
        <div class="blueprint-tools">
          <el-button v-if="currentBlueprint.status === 'approved'" plain type="primary"
            :loading="generatingOutlines.has(lastVolume.volume_num)" @click="generateChapterOutlines(lastVolume.volume_num)">补齐本卷细纲</el-button>
          <el-button v-if="currentBlueprint.status === 'approved'" @click="router.push('/projects/' + projectId + '/chapters')">进入章节</el-button>
        </div>
      </div>
      <!-- Status Bar -->
      <el-card shadow="hover" class="status-bar">
        <el-row :gutter="20" align="middle">
          <el-col :span="6">
            <div class="status-label">蓝图状态</div>
            <el-tag :type="blueprintStatusType" size="large">{{ blueprintStatusLabel }}</el-tag>
          </el-col>
          <el-col :span="6">
            <div class="status-label">创建时间</div>
            <div class="status-value">{{ formatDate(currentBlueprint.created_at) }}</div>
          </el-col>
          <el-col :span="12" style="text-align: right;">
            <el-button v-if="currentBlueprint.status === 'draft' || currentBlueprint.status === 'rejected'"
              type="success" @click="submitReview">提交审核</el-button>
            <el-button v-if="currentBlueprint.status === 'pending_review'"
              type="success" @click="approveBlueprint">批准</el-button>
            <el-button v-if="currentBlueprint.status === 'pending_review'"
              type="danger" @click="rejectBlueprint">驳回</el-button>
            <el-button v-if="currentBlueprint.status === 'draft' || currentBlueprint.status === 'rejected' || currentBlueprint.status === 'failed'"
              type="warning" :loading="generating" @click="openGenerateDialog(true)">
              <el-icon><Refresh /></el-icon>重建整书
            </el-button>
          </el-col>
        </el-row>
      </el-card>

      <!-- Asset Overview -->
      <el-row :gutter="20" style="margin-top: 20px;">
        <el-col :span="6">
          <el-card shadow="hover" class="asset-card">
            <el-statistic title="世界设定" :value="worldBibleCount" suffix="项">
              <template #prefix><el-icon style="color: #409eff;"><Document /></el-icon></template>
            </el-statistic>
          </el-card>
        </el-col>
        <el-col :span="6">
          <el-card shadow="hover" class="asset-card">
            <el-statistic title="角色数量" :value="characterCount">
              <template #prefix><el-icon style="color: #e6a23c;"><User /></el-icon></template>
            </el-statistic>
          </el-card>
        </el-col>
        <el-col :span="6">
          <el-card shadow="hover" class="asset-card">
            <el-statistic title="大纲节点" :value="outlineCount">
              <template #prefix><el-icon style="color: #67c23a;"><List /></el-icon></template>
            </el-statistic>
          </el-card>
        </el-col>
        <el-col :span="6">
          <el-card shadow="hover" class="asset-card">
            <el-statistic title="伏笔数量" :value="foreshadowingCount">
              <template #prefix><el-icon style="color: #f56c6c;"><Connection /></el-icon></template>
            </el-statistic>
          </el-card>
        </el-col>
      </el-row>

      <!-- Volume Plan -->
      <el-card shadow="hover" style="margin-top: 20px;">
        <template #header><span>卷册规划</span></template>
        <PagedTable :data="volumes" style="width: 100%;">
          <el-table-column prop="volume_num" label="卷号" width="80" />
          <el-table-column prop="title" label="卷名" />
          <el-table-column prop="chapter_start" label="起始章" width="100" />
          <el-table-column prop="chapter_end" label="结束章" width="100" />
          <el-table-column prop="status" label="状态" width="120">
            <template #default="{ row }">
              <el-tag :type="getBlueprintStatusType(row.status)" size="small">
                {{ getBlueprintStatusLabel(row.status) }}
              </el-tag>
              <div v-if="row.status !== 'approved' && reviewBlocker(row)" class="volume-hint">{{ reviewBlocker(row) }}</div>
            </template>
          </el-table-column>
          <el-table-column label="操作" width="430">
            <template #default="{ row }">
              <el-button v-if="row.status === 'draft' || row.status === 'rejected'" size="small" type="primary"
                :disabled="!!reviewBlocker(row) || reviewingVolumes.has(row.id)"
                @click="reviewVolume(row.id, 'submit')">提交审核</el-button>
              <el-button v-if="row.status === 'pending_review'" size="small" type="success"
                :disabled="!!reviewBlocker(row) || reviewingVolumes.has(row.id)"
                @click="reviewVolume(row.id, 'approve')">批准</el-button>
              <el-button v-if="row.status === 'pending_review'" size="small" type="danger"
                :disabled="reviewingVolumes.has(row.id)" @click="reviewVolume(row.id, 'reject')">驳回</el-button>
              <el-button size="small" type="primary" 
                :loading="generatingOutlines.has(row.volume_num)"
                @click="generateChapterOutlines(row.volume_num)">
                生成章节大纲
              </el-button>
              <el-button size="small" type="warning" 
                :loading="generatingOutlines.has(row.volume_num)"
                @click="regenerateChapterOutlines(row.volume_num)">
                重新生成
              </el-button>
              <el-button size="small" type="info" 
                @click="viewVolumeOutlines(row.volume_num)">
                查看大纲
              </el-button>
            </template>
          </el-table-column>
        </PagedTable>
      </el-card>

      <!-- Chapter Outlines View Dialog -->
      <el-dialog v-model="showOutlinesDialog" :title="`第${viewingVolumeNum}卷章节大纲`" width="70%" @open="volumeOutlinePage = 1">
        <div v-if="volumeOutlines.length > 0">
          <div style="display:flex; justify-content:space-between; align-items:center; margin-bottom:16px;">
            <el-tag type="info" size="small">共 {{ volumeOutlines.length }} 章</el-tag>
            <el-pagination
              v-model:current-page="volumeOutlinePage"
              v-model:page-size="outlinePageSize"
              :page-sizes="[10, 20, 50, 100]"
              :total="volumeOutlines.length"
              layout="total,sizes,prev,pager,next"
              size="small"
              background
            />
          </div>
          <el-collapse accordion>
            <el-collapse-item v-for="outline in pagedVolumeOutlines" :key="outline.id" :name="outline.id">
              <template #title>
                <span style="font-weight: 500; margin-right: 8px;">第{{ outline.order_num }}章</span>
                <span style="color: var(--nb-text-secondary);">{{ outline.title }}</span>
              </template>
              <div class="outline-edit-surface" @dblclick.stop="openOutlineEditor(outline)">
                <div v-if="outline.content && outline.content.events" class="chapter-events">
                  <div v-for="(event, idx) in outline.content.events" :key="idx" class="event-item">
                    <el-icon style="color: #409eff; margin-right: 4px;"><Finished /></el-icon>
                    <div class="event-content bp-rich-text" v-html="renderRichText(event)"></div>
                  </div>
                  <div class="outline-edit-hint">双击此处可编辑本章细纲</div>
                </div>
                <el-empty v-else description="暂无事件，双击可补充" :image-size="60" style="padding: 20px 0;" />
              </div>
            </el-collapse-item>
          </el-collapse>
          <el-pagination
            v-if="volumeOutlines.length > 10"
            v-model:current-page="volumeOutlinePage"
            v-model:page-size="outlinePageSize"
            :page-sizes="[10, 20, 50, 100]"
            :total="volumeOutlines.length"
            layout="total,sizes,prev,pager,next,jumper"
            style="margin-top:16px; justify-content:center; display:flex;"
            background
          />
        </div>
        <el-empty v-else description="该卷暂无章节大纲，请先生成" :image-size="80" />
      </el-dialog>

      <!-- Chapter Outlines -->
      <el-card v-if="chapterOutlines.length > 0" shadow="hover" style="margin-top: 20px;">
        <template #header>
          <div style="display:flex; justify-content:space-between; align-items:center;">
            <div><span>章节大纲</span><el-tag size="small" type="info" style="margin-left: 8px;">{{ chapterOutlines.length }} 章</el-tag></div>
            <el-pagination
              v-model:current-page="outlinePage"
              v-model:page-size="outlinePageSize"
              :page-sizes="[10, 20, 50, 100]"
              :total="chapterOutlines.length"
              layout="total,sizes,prev,pager,next"
              size="small"
              background
            />
          </div>
        </template>
        <el-collapse accordion>
          <el-collapse-item v-for="outline in pagedChapterOutlines" :key="outline.id" :name="outline.id">
            <template #title>
              <span style="font-weight: 500; margin-right: 8px;">第{{ outline.order_num }}章</span>
              <span style="color: var(--nb-text-secondary);">{{ outline.title }}</span>
            </template>
            <div class="outline-edit-surface" @dblclick.stop="openOutlineEditor(outline)">
              <div v-if="outline.content && outline.content.events" class="chapter-events">
                <div v-for="(event, idx) in outline.content.events" :key="idx" class="event-item">
                  <el-icon style="color: #409eff; margin-right: 4px;"><Finished /></el-icon>
                  <div class="event-content bp-rich-text" v-html="renderRichText(event)"></div>
                </div>
                <div class="outline-edit-hint">双击此处可编辑本章细纲</div>
              </div>
              <el-empty v-else description="暂无事件，双击可补充" :image-size="60" style="padding: 20px 0;" />
            </div>
          </el-collapse-item>
        </el-collapse>
        <el-pagination
          v-if="chapterOutlines.length > 10"
          v-model:current-page="outlinePage"
          v-model:page-size="outlinePageSize"
          :page-sizes="[10, 20, 50, 100]"
          :total="chapterOutlines.length"
          layout="total,sizes,prev,pager,next,jumper"
          style="margin-top:16px; justify-content:center; display:flex;"
          background
        />
      </el-card>

      <!-- Blueprint Raw Content -->
      <el-card shadow="hover" style="margin-top: 20px;">
        <template #header>
          <div class="bp-card-header">
            <span>蓝图详情</span>
            <div class="bp-card-actions">
              <span class="bp-edit-hint">双击任一分区可快速编辑</span>
              <el-button size="small" type="primary" plain @click="openBlueprintEditor">编辑蓝图</el-button>
            </div>
          </div>
        </template>
        <template v-if="hasData(currentBlueprint.master_outline) || hasData(currentBlueprint.relation_graph) || hasData(currentBlueprint.global_timeline)">
          <div v-if="hasData(currentBlueprint.master_outline)" class="bp-section bp-editable" @dblclick="openBlueprintEditor">
            <div class="bp-section-title">总体大纲</div>
            <div class="bp-outline-list">
              <div v-for="(item, idx) in parseMasterOutline(currentBlueprint.master_outline)" :key="idx" class="bp-outline-item">
                <span v-if="item.vol" class="bp-outline-vol">{{ item.vol }}</span>
                <div class="bp-outline-desc bp-rich-text" v-html="renderRichText(item.desc)"></div>
              </div>
            </div>
          </div>
          <div v-if="hasData(currentBlueprint.relation_graph)" class="bp-section bp-editable" @dblclick="openBlueprintEditor">
            <div class="bp-section-title">角色关系</div>
            <div class="bp-relation-list">
              <div v-for="(rel, idx) in parseRelationGraph(currentBlueprint.relation_graph)" :key="idx" class="bp-relation-item">
                <el-tag size="small" type="info" style="flex-shrink: 0;">{{ rel.pair }}</el-tag>
                <div class="bp-relation-desc bp-rich-text" v-html="renderRichText(rel.desc)"></div>
              </div>
            </div>
          </div>
          <div v-if="hasData(currentBlueprint.global_timeline)" class="bp-section bp-editable" @dblclick="openBlueprintEditor">
            <div class="bp-section-title">全局时间线</div>
            <div class="bp-timeline-list">
              <div v-for="(event, idx) in parseGlobalTimeline(currentBlueprint.global_timeline)" :key="idx" class="bp-timeline-item">
                <span class="bp-timeline-point">{{ event.point }}</span>
                <div class="bp-timeline-event bp-rich-text" v-html="renderRichText(event.event)"></div>
              </div>
            </div>
          </div>
        </template>
        <el-empty v-else description="蓝图内容正在解析或生成失败，请查看错误信息" />
      </el-card>

      <el-dialog v-model="showBlueprintEditor" title="编辑蓝图详情" width="min(92vw, 820px)">
        <el-alert v-if="volumes.length" type="warning" :closable="false" title="这里编辑的是整份蓝图，保存后所有卷都需要重新审核。只追加新卷请使用互动构思。" />
        <el-form label-position="top">
          <el-form-item label="总体大纲">
            <el-input v-model="blueprintEditForm.master_outline" type="textarea" :rows="8" placeholder="按卷或按主线输入总体大纲" />
          </el-form-item>
          <el-form-item label="角色关系">
            <el-input v-model="blueprintEditForm.relation_graph" type="textarea" :rows="6" placeholder="例如：角色A-角色B: 盟友兼竞争者；角色C-角色D: 师徒" />
          </el-form-item>
          <el-form-item label="全局时间线">
            <el-input v-model="blueprintEditForm.global_timeline" type="textarea" :rows="6" placeholder="例如：序章: 世界规则建立；第一卷末: 主角第一次重大转折" />
          </el-form-item>
        </el-form>
        <template #footer>
          <el-button @click="showBlueprintEditor = false">取消</el-button>
          <el-button type="primary" :loading="savingBlueprint" @click="saveBlueprintEdits">保存蓝图</el-button>
        </template>
      </el-dialog>

      <el-dialog v-model="showOutlineEditor" title="编辑章节细纲" width="720px">
        <el-form label-position="top">
          <el-form-item label="章节标题">
            <el-input v-model="outlineEditForm.title" placeholder="输入章节标题" />
          </el-form-item>
          <el-form-item label="本章摘要">
            <el-input v-model="outlineEditForm.summary" type="textarea" :rows="4" placeholder="概述本章推进、冲突与情绪目标" />
          </el-form-item>
          <el-form-item label="关键事件（每行一条）">
            <el-input v-model="outlineEditForm.events" type="textarea" :rows="8" placeholder="每行一条关键事件，便于生成时严格遵循" />
          </el-form-item>
        </el-form>
        <template #footer>
          <el-button @click="showOutlineEditor = false">取消</el-button>
          <el-button type="primary" :loading="savingOutline" @click="saveOutlineEdits">保存细纲</el-button>
        </template>
      </el-dialog>
    </template>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, onBeforeUnmount } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { carryIdea } from '@/api/workshop'
import { getApiErrorStatus } from '@/api'
import { ElMessage, type FormInstance } from 'element-plus'
import { blueprintApi, volumeApi, worldBibleApi, characterApi, outlineApi, foreshadowingApi, projectApi, getApiErrorMessage, type VolumeRecord } from '@/api'
import { renderRichText } from '@/utils/richText'
import { DEFAULT_PROJECT_CHAPTER_WORDS, chapterWordRangeForTarget } from '@/stores/project'
import {
  blueprintHasData as hasData,
  extractBlueprintFieldText,
  formatBlueprintDate as formatDate,
  getBlueprintStatusLabel,
  getBlueprintStatusType,
  loadBlueprintGenerationDefaults,
  parseGlobalTimeline,
  parseMasterOutline,
  parseRelationGraph,
  useBlueprintTransfer,
  type BlueprintGenerationForm,
} from '@/views/blueprint/blueprintHelpers'
import { useBlueprintOutlineOperations } from '@/views/blueprint/useBlueprintOutlineOperations'
import { Download, Upload, UploadFilled, Finished } from '@element-plus/icons-vue'

const router = useRouter()
const route = useRoute()
const projectId = route.params.projectId as string

const currentBlueprint = ref<any>(null)
const isContinuationMode = ref(false)
const continuationStartChapter = ref(0)
const generating = ref(false)
const generatingStep = ref(0)
const generationError = ref('')
const volumes = ref<VolumeRecord[]>([])
const lastVolume = computed(() => volumes.value[volumes.value.length - 1])
const loaded = ref(false)
const blueprintLoadError = ref('')
function openWorkshop() {
  carryIdea(projectId, currentBlueprint.value ? '' : genForm.value.idea)
  void router.push(`/projects/${projectId}/workshop`)
}
const reviewingVolumes = ref(new Set<string>())
let fetchId = 0

function reviewBlocker(row: VolumeRecord) {
  if (volumes.value.some(v => v.volume_num < row.volume_num && v.status !== 'approved')) return '待前卷批准'
  if ((row.chapter_start || row.chapter_end) && !row.ai_cleanup_ready) return '待全卷审核结算'
  return ''
}

async function reviewVolume(id: string, action: 'submit' | 'approve' | 'reject') {
  if (reviewingVolumes.value.has(id)) return
  reviewingVolumes.value.add(id)
  try {
    await ({ submit: submitVolume, approve: approveVolume, reject: rejectVolume }[action])(id)
  } finally {
    reviewingVolumes.value.delete(id)
  }
}

const generatingOutlines = ref<Set<number>>(new Set())
const showBlueprintEditor = ref(false)
const savingBlueprint = ref(false)
const blueprintEditForm = ref({ master_outline: '', relation_graph: '', global_timeline: '', version: 1 })
const showOutlineEditor = ref(false)
const savingOutline = ref(false)
const outlineEditForm = ref({ id: '', title: '', summary: '', events: '', tension_target: 0 })

const worldBibleCount = ref(0)
const characterCount = ref(0)
const outlineCount = ref(0)
const foreshadowingCount = ref(0)

// Outline data
const outlines = ref<any[]>([])
const chapterOutlines = computed(() => {
  return outlines.value
    .filter(o => o.level === 'chapter')
    .sort((a, b) => a.order_num - b.order_num)
})

// Pagination for chapter outlines
const outlinePageSize = ref(10)
const outlinePage = ref(1)
const pagedChapterOutlines = computed(() => {
  const start = (outlinePage.value - 1) * outlinePageSize.value
  return chapterOutlines.value.slice(start, start + outlinePageSize.value)
})

// Pagination for the volume dialog
const volumeOutlinePage = ref(1)
const pagedVolumeOutlines = computed(() => {
  const start = (volumeOutlinePage.value - 1) * outlinePageSize.value
  return volumeOutlines.value.slice(start, start + outlinePageSize.value)
})

// Chapter outlines view dialog
const showOutlinesDialog = ref(false)
const viewingVolumeNum = ref<number | null>(null)
const volumeOutlines = computed(() => {
  if (!viewingVolumeNum.value) return []
  const volume = volumes.value.find(v => v.volume_num === viewingVolumeNum.value)
  if (!volume) return []
  return chapterOutlines.value.filter(
    o => o.order_num >= volume.chapter_start && o.order_num <= volume.chapter_end
  )
})

// Generation dialog state
const dialogVisible = ref(false)
const isRegenerate = ref(false)
const genFormRef = ref<FormInstance>()
const defaultChapterRange = chapterWordRangeForTarget(DEFAULT_PROJECT_CHAPTER_WORDS)
const genForm = ref<BlueprintGenerationForm>({
  volume_count: 4,
  chapter_words_min: defaultChapterRange.min,
  chapter_words_max: defaultChapterRange.max,
  idea: '',
})
const genFormRules = {
  volume_count: [
    { required: true, message: '请指定卷数', trigger: 'change' },
    { type: 'number', min: 1, message: '卷数至少1卷', trigger: 'change' },
  ],
}

let pollTimer: ReturnType<typeof setTimeout> | null = null
let delayedRefreshTimer: ReturnType<typeof setTimeout> | null = null
let disposed = false

function stopPolling() {
  if (pollTimer !== null) {
    clearTimeout(pollTimer)
    pollTimer = null
  }
}

function scheduleBlueprintPoll(delay = 3000) {
  stopPolling()
  if (disposed || !generating.value) return
  pollTimer = setTimeout(() => {
    pollTimer = null
    void pollBlueprintStatus()
  }, delay)
}

function scheduleOutlineRefresh() {
  if (delayedRefreshTimer !== null) clearTimeout(delayedRefreshTimer)
  delayedRefreshTimer = setTimeout(() => {
    delayedRefreshTimer = null
    if (!disposed) void fetchAll()
  }, 2000)
}

/** Direct "one-click" generate from the inline panel (no dialog confirmation needed). */
async function quickGenerate() {
  const valid = await genFormRef.value?.validate().catch(() => false)
  if (!valid) return
  isRegenerate.value = false
  await doGenerate()
}

async function openGenerateDialog(regen: boolean) {
  isRegenerate.value = regen
  // Pre-populate volume count from existing volumes when regenerating.
  if (regen && volumes.value.length > 0) {
    genForm.value = { ...genForm.value, volume_count: volumes.value.length, idea: '' }
  } else {
    genForm.value = await loadBlueprintGenerationDefaults(projectId, genForm.value)
  }
  dialogVisible.value = true
}

async function confirmGenerate() {
  const valid = await genFormRef.value?.validate().catch(() => false)
  if (!valid) return
  dialogVisible.value = false
  if (isRegenerate.value) {
    stopPolling()
    currentBlueprint.value = null
  }
  await doGenerate()
}

async function pollBlueprintStatus() {
  if (disposed || !generating.value) return
  try {
    const res = await blueprintApi.get(projectId)
    if (disposed) return
    const bp = res?.data?.data
    if (!bp) {
      scheduleBlueprintPoll()
      return
    }
    currentBlueprint.value = bp
    // Advance the step indicator while waiting
    if (generatingStep.value < 3) generatingStep.value++
    if (bp.status !== 'generating') {
      stopPolling()
      generating.value = false
      if (bp.status === 'failed') {
        generationError.value = bp.error_message || '未知错误'
        currentBlueprint.value = null
        ElMessage.error('蓝图生成失败')
      } else if (bp.status === 'paused') {
        ElMessage.warning('蓝图任务已暂停，可在任务总控中继续')
      } else {
        generatingStep.value = 4
        ElMessage.success('蓝图生成完成')
        await fetchAll()
      }
    } else {
      scheduleBlueprintPoll()
    }
  } catch {
    scheduleBlueprintPoll()
  }
}

const blueprintStatusType = computed(() => getBlueprintStatusType(currentBlueprint.value?.status) as any)
const blueprintStatusLabel = computed(() => getBlueprintStatusLabel(currentBlueprint.value?.status))

function openBlueprintEditor() {
  if (!currentBlueprint.value) return
  blueprintEditForm.value = {
    master_outline: extractBlueprintFieldText(currentBlueprint.value.master_outline, 'master_outline'),
    relation_graph: extractBlueprintFieldText(currentBlueprint.value.relation_graph, 'relation_graph'),
    global_timeline: extractBlueprintFieldText(currentBlueprint.value.global_timeline, 'global_timeline'),
    version: currentBlueprint.value.version || 1,
  }
  showBlueprintEditor.value = true
}

async function saveBlueprintEdits() {
  if (!currentBlueprint.value) return
  savingBlueprint.value = true
  try {
    const res = await blueprintApi.update(projectId, currentBlueprint.value.id, blueprintEditForm.value)
    currentBlueprint.value = res.data.data
    showBlueprintEditor.value = false
    await fetchAll()
    ElMessage.success('蓝图已保存')
  } catch (err: any) {
    ElMessage.error(getApiErrorMessage(err, '保存蓝图失败'))
  } finally {
    savingBlueprint.value = false
  }
}

function openOutlineEditor(outline: any) {
  const content = outline?.content && typeof outline.content === 'object' ? outline.content : {}
  outlineEditForm.value = {
    id: outline.id,
    title: outline.title || '',
    summary: typeof content.content === 'string' ? content.content : '',
    events: Array.isArray(content.events) ? content.events.join('\n') : '',
    tension_target: outline.tension_target || 0,
  }
  showOutlineEditor.value = true
}

async function saveOutlineEdits() {
  if (!outlineEditForm.value.id) return
  savingOutline.value = true
  try {
    const original = outlines.value.find(o => o.id === outlineEditForm.value.id)
    const originalContent = original?.content && typeof original.content === 'object' ? { ...original.content } : {}
    const events = outlineEditForm.value.events
      .split(/\r?\n/)
      .map(item => item.trim())
      .filter(Boolean)

    await outlineApi.update(projectId, outlineEditForm.value.id, {
      title: outlineEditForm.value.title.trim() || original?.title || '未命名章节',
      content: {
        ...originalContent,
        content: outlineEditForm.value.summary.trim(),
        events,
      },
      tension_target: outlineEditForm.value.tension_target,
    })
    showOutlineEditor.value = false
    ElMessage.success('章节细纲已保存')
    await fetchAll()
  } catch (err: any) {
    ElMessage.error(getApiErrorMessage(err, '保存章节细纲失败'))
  } finally {
    savingOutline.value = false
  }
}

onMounted(async () => {
  disposed = false
  await fetchAll()
  // Load project type to show continuation mode indicator.
  try {
    const projRes = await projectApi.get(projectId)
    const proj = projRes?.data?.data
    if (proj?.project_type === 'continuation') {
      isContinuationMode.value = true
      continuationStartChapter.value = proj.continuation_start_chapter || 1
    }
  } catch {
    // Non-critical — ignore
  }
  // Pre-fill the inline generation form with project defaults (used when no blueprint exists yet).
  if (!currentBlueprint.value) {
    genForm.value = await loadBlueprintGenerationDefaults(projectId, genForm.value)
  }
  // If a generation is already in progress (e.g., after page refresh) resume polling.
  if (currentBlueprint.value?.status === 'generating') {
    generating.value = true
    generatingStep.value = 1
    scheduleBlueprintPoll()
  } else if (currentBlueprint.value?.status === 'failed') {
    // Show the error from the previous attempt and allow the user to retry.
    generationError.value = currentBlueprint.value.error_message || '蓝图生成失败，请重试'
    currentBlueprint.value = null
  } else if (currentBlueprint.value?.status === 'paused') {
    generating.value = false
    generationError.value = '蓝图生成任务已暂停，请在任务总控中继续。'
  }
})

onBeforeUnmount(() => {
  disposed = true
  stopPolling()
  if (delayedRefreshTimer !== null) {
    clearTimeout(delayedRefreshTimer)
    delayedRefreshTimer = null
  }
})

async function fetchAll() {
  const request = ++fetchId
  try {
    const [bpRes, volRes] = await Promise.all([
      blueprintApi.get(projectId).catch(error => {
        if (getApiErrorStatus(error) === 404) return null
        throw error
      }),
      volumeApi.list(projectId),
    ])
    if (disposed || request !== fetchId) return
    currentBlueprint.value = bpRes?.data?.data ?? null
    volumes.value = volRes.data.data || []
    blueprintLoadError.value = ''
    loaded.value = true

    // Fetch asset counts
    const [wbRes, charRes, olRes, fsRes] = await Promise.all([
      worldBibleApi.get(projectId).catch(() => ({ data: { data: null } })),
      characterApi.list(projectId).catch(() => ({ data: { data: [] } })),
      outlineApi.list(projectId, 'project').catch(() => ({ data: { data: [] } })),
      foreshadowingApi.list(projectId).catch(() => ({ data: { data: [] } })),
    ])
    if (disposed || request !== fetchId) return
    // Count distinct world bible fields (not just presence)
    const wbContent = wbRes?.data?.data?.content
    worldBibleCount.value = wbContent && typeof wbContent === 'object'
      ? Object.keys(wbContent).filter(k => wbContent[k] != null && wbContent[k] !== '').length
      : (wbContent ? 1 : 0)
    characterCount.value = (charRes.data.data || []).length
    outlines.value = (olRes.data.data || [])
    outlineCount.value = outlines.value.length
    // Reset pagination when outlines change
    outlinePage.value = 1
    foreshadowingCount.value = (fsRes.data.data || []).length
  } catch (error) {
    if (!disposed && request === fetchId) blueprintLoadError.value = getApiErrorMessage(error, '读取蓝图失败，请重试')
  }
}

async function doGenerate() {
  generating.value = true
  generatingStep.value = 0
  generationError.value = ''
  const payload: Record<string, any> = {
    volume_count: genForm.value.volume_count,
    chapter_words_min: genForm.value.chapter_words_min,
    chapter_words_max: genForm.value.chapter_words_max,
  }
  if (genForm.value.idea.trim()) payload.idea = genForm.value.idea.trim()
  try {
    const res = await blueprintApi.generate(projectId, payload)
    // 202: generation is running in background, start polling
    const bp = res.data?.data
    if (bp) {
      currentBlueprint.value = bp
      generatingStep.value = 1
    }
    stopPolling()
    scheduleBlueprintPoll()
  } catch (err: any) {
    generating.value = false
    ElMessage.error(getApiErrorMessage(err, '蓝图生成请求失败'))
  }
}

const {
  showImportDialog,
  importing,
  importFileList,
  optimizeAfterImport,
  exportBlueprint,
  exportTemplate,
  handleImportFileChange,
  confirmImport,
} = useBlueprintTransfer(projectId, fetchAll, async () => {
  genForm.value.idea = '请基于刚导入的蓝图模板和用户填写内容，优化整书资产包，补全缺失设定并保持原有意图。'
  await doGenerate()
})

async function submitReview() {
  try {
    await blueprintApi.submitReview(projectId, currentBlueprint.value.id)
    currentBlueprint.value.status = 'pending_review'
    ElMessage.success('已提交审核')
  } catch (error: any) { ElMessage.error(getApiErrorMessage(error, '提交失败')) }
}

async function approveBlueprint() {
  try {
    await blueprintApi.approve(projectId, currentBlueprint.value.id)
    currentBlueprint.value.status = 'approved'
    ElMessage.success('蓝图已批准')
    
    // A serial approval must never start a whole-book chain from volume one.
    if (currentBlueprint.value.plan_mode && lastVolume.value) {
      const volume = lastVolume.value
      const { ElMessageBox } = await import('element-plus')
      try {
        await ElMessageBox.confirm(
          `只补齐第 ${volume.volume_num} 卷《${volume.title}》的细纲（第 ${volume.chapter_start}–${volume.chapter_end} 章）？已有细纲会保留。`,
          '生成本卷细纲', { confirmButtonText: '仅生成本卷', cancelButtonText: '稍后手动' })
      } catch { return }
      if (!disposed) await generateChapterOutlines(volume.volume_num)
      return
    }
    if (volumes.value.length > 0) {
      const { ElMessageBox } = await import('element-plus')
      let generateOutlines = true
      try {
        await ElMessageBox.confirm(
          `蓝图已批准，共${volumes.value.length}卷。是否立即生成全书章节细纲？`,
          '生成全书细纲',
          { confirmButtonText: '开始生成', cancelButtonText: '稍后手动', type: 'success' }
        )
      } catch {
        generateOutlines = false
      }
      if (generateOutlines) {
        const firstVolume = volumes.value[0]
        if (firstVolume) {
          const response = await blueprintApi.generateChapterOutlines(projectId, firstVolume.volume_num, 10, 0, true)
          if (response.data?.task_id) {
            ElMessage.success({
              message: '全书细纲任务已启动，系统会按卷连续生成，可在“任务队列”页面查看进度',
              duration: 8000
            })
          }
        }
      }
    }
  } catch (error: any) { ElMessage.error(getApiErrorMessage(error, '操作失败')) }
}

async function rejectBlueprint() {
  let reason = ''
  try {
    const result = await (await import('element-plus')).ElMessageBox.prompt('请输入驳回原因', '驳回蓝图', { type: 'warning' })
    reason = result.value || ''
  } catch {
    return
  }
  try {
    await blueprintApi.reject(projectId, currentBlueprint.value.id, reason || '')
    currentBlueprint.value.status = 'rejected'
    ElMessage.success('蓝图已驳回')
  } catch (error: any) { ElMessage.error(getApiErrorMessage(error, '操作失败')) }
}

async function submitVolume(id: string) {
  try {
    await volumeApi.submitReview(projectId, id)
    ElMessage.success('卷已提交审核')
    await fetchAll()
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '提交卷审核失败'))
  }
}

async function approveVolume(id: string) {
  try {
    await volumeApi.approve(projectId, id)
    ElMessage.success('卷已批准')
    await fetchAll()
  } catch (error: any) { ElMessage.error(getApiErrorMessage(error, '操作失败')) }
}

async function rejectVolume(id: string) {
  let reason = ''
  try {
    const result = await (await import('element-plus')).ElMessageBox.prompt('驳回原因', '驳回', { type: 'warning' })
    reason = result.value || ''
  } catch {
    return
  }
  try {
    if (disposed) return
    await volumeApi.reject(projectId, id, reason || '')
    ElMessage.success('卷已驳回')
    await fetchAll()
  } catch (error: any) { ElMessage.error(getApiErrorMessage(error, '操作失败')) }
}

const {
  generateChapterOutlines,
  regenerateChapterOutlines,
  viewVolumeOutlines,
} = useBlueprintOutlineOperations({
  projectId,
  volumes,
  chapterOutlines,
  generatingOutlines,
  viewingVolumeNum,
  showOutlinesDialog,
  scheduleOutlineRefresh,
})
</script>

<style scoped src="./Blueprint.css"></style>
