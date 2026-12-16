import type { ChapterRecord } from '@/api'

export function importNumbers(bundle: unknown) {
  const { version, chapters } = (bundle || {}) as { version?: unknown, chapters?: unknown }
  if (version !== 1) throw new Error(`不支持的章节 JSON 版本：${String(version ?? '缺失')}`)
  if (!Array.isArray(chapters) || !chapters.length) throw new Error('JSON 中没有可导入的章节')
  if (chapters.length > 10000) throw new Error('每次最多导入 10000 章')
  const numbers = new Set<number>()
  for (const ch of chapters) {
    const num = ch?.chapter_num
    if (!Number.isSafeInteger(num) || num < 1 || num > 10000000) throw new Error('文件中的章节号无效')
    if (numbers.has(num)) throw new Error(`文件中第 ${num} 章重复，请检查后重试`)
    numbers.add(num)
  }
  return numbers
}

export function importConfirmation(numbers: Set<number>, target: {
  data: Pick<ChapterRecord, 'chapter_num'>[], chapter_revision?: string
}) {
  if (!Array.isArray(target?.data) || !target.chapter_revision?.match(/^[0-9a-f]{64}$/)) {
    throw new Error('未能核对目标章节的当前版本，请刷新后重试')
  }
  const from = Math.min(...numbers)
  let overwritten = 0, downstream = 0
  for (const row of target.data) {
    if (numbers.has(row.chapter_num)) overwritten++
    else if (row.chapter_num > from) downstream++
  }
  return {
    revision: target.chapter_revision,
    message: [
      `将导入 ${numbers.size} 章，新增 ${numbers.size - overwritten} 章，覆盖 ${overwritten} 章。`,
      downstream ? `另有 ${downstream} 个后续章节会保留正文、清空摘要，等待重新结算。` : '',
      '导入的已批准章节需要复审。是否继续？',
    ].join(''),
  }
}
