import type { Ref } from 'vue'
import { ElMessage } from 'element-plus'
import { blueprintApi, getApiErrorMessage } from '@/api'

interface BlueprintOutlineOperationsOptions {
  projectId: string
  volumes: Ref<any[]>
  chapterOutlines: Readonly<Ref<any[]>>
  generatingOutlines: Ref<Set<number>>
  viewingVolumeNum: Ref<number | null>
  showOutlinesDialog: Ref<boolean>
  scheduleOutlineRefresh: () => void
}

const maxOutlineBatchSize = 20

export function useBlueprintOutlineOperations(options: BlueprintOutlineOperationsOptions) {
  const {
    projectId,
    volumes,
    chapterOutlines,
    generatingOutlines,
    viewingVolumeNum,
    showOutlinesDialog,
    scheduleOutlineRefresh,
  } = options

  function viewVolumeOutlines(volumeNum: number) {
    viewingVolumeNum.value = volumeNum
    showOutlinesDialog.value = true
  }

  async function generateChapterOutlines(volumeNum: number) {
    const volume = volumes.value.find(item => item.volume_num === volumeNum)
    if (!volume) {
      ElMessage.error('找不到卷信息')
      return
    }

    const totalChapters = volume.chapter_end - volume.chapter_start + 1
    const existingCount = chapterOutlines.value.filter(
      outline => outline.order_num >= volume.chapter_start && outline.order_num <= volume.chapter_end
    ).length
    const remaining = totalChapters - existingCount

    if (remaining === 0) {
      ElMessage.info(`第${volumeNum}卷所有章节大纲已生成完成（共${totalChapters}章）`)
      return
    }

    let batchSize = remaining
    if (remaining > 15) {
      try {
        const { ElMessageBox } = await import('element-plus')
        const { value } = await ElMessageBox.prompt(
          `该卷共${totalChapters}章，已生成${existingCount}章，剩余${remaining}章。\n每批生成章节数（推荐5-15章，最多${maxOutlineBatchSize}章）：\n\n系统将自动循环生成，直到该卷所有章节完成。`,
          '设置批次大小',
          {
            inputValue: Math.min(10, remaining).toString(),
            inputPattern: /^[1-9]\d*$/,
            inputErrorMessage: '请输入有效的正整数',
          }
        )
        batchSize = parseInt(value, 10)
        if (batchSize > maxOutlineBatchSize) {
          ElMessage.error(`每批最多生成${maxOutlineBatchSize}章，以保证细纲完整性`)
          return
        }
        batchSize = Math.min(batchSize, remaining)
      } catch {
        return
      }
    }

    try {
      generatingOutlines.value.add(volumeNum)
      const response = await blueprintApi.generateChapterOutlines(projectId, volumeNum, batchSize)
      if (response.data?.task_id) {
        ElMessage.success({
          message: `第${volumeNum}卷章节大纲生成任务已创建（首批${batchSize}章），系统将自动循环生成至完成。请在"任务队列"中查看进度`,
          duration: 8000,
        })
      } else {
        ElMessage.success('章节大纲生成任务已创建')
      }
      scheduleOutlineRefresh()
    } catch (err: any) {
      ElMessage.error(getApiErrorMessage(err, '生成章节大纲失败'))
    } finally {
      generatingOutlines.value.delete(volumeNum)
    }
  }

  async function regenerateChapterOutlines(volumeNum: number) {
    const volume = volumes.value.find(item => item.volume_num === volumeNum)
    if (!volume) {
      ElMessage.error('找不到卷信息')
      return
    }

    const totalChapters = volume.chapter_end - volume.chapter_start + 1
    try {
      const { ElMessageBox } = await import('element-plus')
      const { value: startChapterInput } = await ElMessageBox.prompt(
        `第${volumeNum}卷共${totalChapters}章（第${volume.chapter_start}-${volume.chapter_end}章）。\n请输入要重新生成的起始章节号：`,
        '重新生成章节大纲',
        {
          inputValue: volume.chapter_start.toString(),
          inputPattern: /^[1-9]\d*$/,
          inputErrorMessage: '请输入有效的章节号',
        }
      )

      const startChapter = parseInt(startChapterInput, 10)
      if (startChapter < volume.chapter_start || startChapter > volume.chapter_end) {
        ElMessage.error(`章节号必须在${volume.chapter_start}到${volume.chapter_end}之间`)
        return
      }

      const remainingFromStart = volume.chapter_end - startChapter + 1
      let batchSize = remainingFromStart
      if (remainingFromStart > 15) {
        const { value: batchSizeInput } = await ElMessageBox.prompt(
          `从第${startChapter}章开始，剩余${remainingFromStart}章。\n每批生成章节数（推荐5-15章，最多${maxOutlineBatchSize}章）：\n\n系统将自动循环生成，直到该卷所有章节完成。`,
          '设置批次大小',
          {
            inputValue: Math.min(10, remainingFromStart).toString(),
            inputPattern: /^[1-9]\d*$/,
            inputErrorMessage: '请输入有效的正整数',
          }
        )
        batchSize = parseInt(batchSizeInput, 10)
        if (batchSize > maxOutlineBatchSize) {
          ElMessage.error(`每批最多生成${maxOutlineBatchSize}章，以保证细纲完整性`)
          return
        }
        batchSize = Math.min(batchSize, remainingFromStart)
      }

      await ElMessageBox.confirm(
        `将从第${startChapter}章起重建本卷细纲。已有正文不会被删除，但对应章节的质量审查会失效，后续必须通过章节重生成任务逐章修复；系统会保留正文快照。确认继续？`,
        '确认修复已有正文对应的细纲',
        { confirmButtonText: '继续重建细纲', cancelButtonText: '取消', type: 'warning' },
      )

      generatingOutlines.value.add(volumeNum)
      const response = await blueprintApi.generateChapterOutlines(
        projectId,
        volumeNum,
        batchSize,
        startChapter,
        false,
        true,
        true,
      )
      if (response.data?.task_id) {
        ElMessage.success({
          message: `第${volumeNum}卷章节大纲重新生成任务已创建（从第${startChapter}章开始，首批${batchSize}章），系统将自动循环生成至完成。请在"任务队列"中查看进度`,
          duration: 8000,
        })
      } else {
        ElMessage.success('章节大纲重新生成任务已创建')
      }
      scheduleOutlineRefresh()
    } catch (err: any) {
      if (err === 'cancel') return
      ElMessage.error(getApiErrorMessage(err, '重新生成章节大纲失败'))
    } finally {
      generatingOutlines.value.delete(volumeNum)
    }
  }

  return {
    generateChapterOutlines,
    regenerateChapterOutlines,
    viewVolumeOutlines,
  }
}
