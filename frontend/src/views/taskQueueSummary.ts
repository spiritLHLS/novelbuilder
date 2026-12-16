export interface TaskSummaryInput {
  id: string
  task_type: string
  payload?: unknown
}

function payloadRecord(value: unknown): Record<string, unknown> {
  if (value && typeof value === 'object' && !Array.isArray(value)) {
    return value as Record<string, unknown>
  }
  return {}
}

function payloadNumber(value: unknown): number {
  const parsed = Number(value)
  return Number.isFinite(parsed) ? parsed : 0
}

function volumeCleanupSummary(payload: Record<string, unknown>): string {
  const phaseLabels: Record<string, string> = {
    rewrite: '逐句清理',
    rebuild: '重建派生状态',
    long_review: '长期审查',
    paused: '已暂停',
    done: '已完成',
  }
  const volumeID = String(payload.volume_id || '').trim() || '未知卷'
  const chapterStart = payloadNumber(payload.chapter_start)
  const chapterEnd = payloadNumber(payload.chapter_end)
  const totalChapters = payloadNumber(payload.total_chapters)
  const scannedChapters = Math.max(0, payloadNumber(payload.scanned_chapters))
  const rewrittenSentences = Math.max(0, payloadNumber(payload.rewritten_sentences))
  const deletedSentences = Math.max(0, payloadNumber(payload.deleted_sentences))
  const skippedSentences = Math.max(0, payloadNumber(payload.skipped_sentences))
  const range = chapterStart > 0 && chapterEnd >= chapterStart
    ? `第${chapterStart}-${chapterEnd}章`
    : '章节范围待定'
  const progress = totalChapters > 0
    ? `扫描 ${Math.min(scannedChapters, totalChapters)}/${totalChapters}`
    : '等待扫描'
  const changes = rewrittenSentences || deletedSentences || skippedSentences
    ? `改写 ${rewrittenSentences}，删除 ${deletedSentences}，保留 ${skippedSentences}`
    : ''
  const phase = phaseLabels[String(payload.phase || '')] || String(payload.phase || '处理中')
  return ['卷末人味清理', `卷 ${volumeID}`, range, phase, progress, changes].filter(Boolean).join(' · ')
}

function externalCleanupSummary(payload: Record<string, unknown>): string {
  const sourceIDs = Array.isArray(payload.source_ids)
    ? payload.source_ids.filter((value): value is string => typeof value === 'string' && value.trim() !== '')
    : []
  const legacySourceID = String(payload.source_id || '').trim()
  if (sourceIDs.length === 0 && legacySourceID) sourceIDs.push(legacySourceID)
  const targets = [
    payload.delete_graph ? '图谱' : '',
    payload.delete_vector ? '向量索引' : '',
  ].filter(Boolean)
  const scope = sourceIDs.length > 0
    ? `清理 ${sourceIDs.length} 个来源的外部索引`
    : '清理项目外部索引'
  return targets.length > 0 ? `${scope} · ${targets.join('、')}` : scope
}

export function taskSummary(task: TaskSummaryInput): string {
  const payload = payloadRecord(task.payload)
  const request = payloadRecord(payload.request)

  switch (task.task_type) {
    case 'blueprint_discuss':
      return '互动构思 · 讨论卷纲'
    case 'blueprint_generate':
      return '生成整书蓝图'
    case 'chapter_generate': {
      const chapterNum = payloadNumber(request.chapter_num)
      return chapterNum > 0 ? `生成第${chapterNum}章` : '章节生成'
    }
    case 'chapter_batch_generate': {
      const start = payloadNumber(payload.start_chapter)
      const end = payloadNumber(payload.end_chapter)
      const next = payloadNumber(payload.next_chapter) || start
      if (start > 0 && end >= start) {
        const completed = Math.max(0, Math.min(end - start + 1, next - start))
        return `顺序生成第${start}-${end}章（已完成 ${completed}/${end - start + 1}）`
      }
      return '顺序批量生成章节'
    }
    case 'quality_full_recheck': {
      const shortDone = payloadNumber(payload.processed_chapters)
      const shortTotal = payloadNumber(payload.total_chapters)
      if (payload.phase === 'long_review') {
        const longDone = payloadNumber(payload.long_review_index)
        const longTotal = Array.isArray(payload.long_review_requests) ? payload.long_review_requests.length : 0
        return `全书长期检查点审查（${longDone}/${longTotal}）`
      }
      if (shortTotal > 0) return `全书逐章短审（${shortDone}/${shortTotal}）`
      return '全书质量复审'
    }
    case 'narrative_long_review': {
      const longRequest = payloadRecord(payload.request)
      if (longRequest.scope === 'volume') return `分卷长期审查（至第${longRequest.chapter_end || '?'}章）`
      return `全书长期审查（至第${longRequest.chapter_end || '?'}章）`
    }
    case 'chapter_regenerate': {
      const chapterNum = payloadNumber(request.chapter_num)
      return chapterNum > 0 ? `重生成第${chapterNum}章` : '章节重生成'
    }
    case 'generate_next_chapter':
      return '继续生成下一章'
    case 'chapter_import_process': {
      const importID = String(payload.import_id || '').trim()
      return importID ? `处理章节导入 ${importID}` : `处理章节导入任务 ${task.id}`
    }
    case 'reference_fetch_import':
      return payload.title ? `下载参考书《${payload.title}》` : '参考书下载'
    case 'reference_analyze':
      return payload.ref_id ? `快速提取参考书文风 ${payload.ref_id}` : '参考书文风快速提取'
    case 'reference_analysis':
      return payload.ref_id ? `全书结构分析参考书 ${payload.ref_id}` : '参考书全书结构分析'
    case 'volume_ai_cleanup':
      return volumeCleanupSummary(payload)
    case 'external_data_cleanup':
      return externalCleanupSummary(payload)
    case 'rag_rebuild':
      return '重建 RAG 知识库'
    case 'graph_sync':
      return '同步图谱记忆'
    case 'vector_rebuild':
      return '重建向量索引'
    case 'generate_chapter_outlines': {
      const volumeNum = payloadNumber(payload.volume_num)
      const startChapter = payloadNumber(payload.start_chapter)
      if (volumeNum > 0 && startChapter > 0) {
        return `第${volumeNum}卷章节大纲（从第${startChapter}章开始）`
      }
      if (volumeNum > 0) return `第${volumeNum}卷章节大纲`
      return '章节大纲生成'
    }
    default:
      return '—'
  }
}
