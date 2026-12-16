import { getApiErrorMessage } from '@/api'

export function referenceMutationErrorMessage(error: any, fallback: string): string {
  const status = Number(error?.normalized?.status || error?.response?.status || 0)
  if (status === 409) {
    return '参考书正在下载、分析、重置或导入，当前不能修改章节；请等待任务结束或先取消任务。'
  }
  return getApiErrorMessage(error, fallback)
}
