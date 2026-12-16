export interface TimingFilterRange {
  from_chapter?: number | null
  to_chapter?: number | null
  target_words?: number | null
}

export function validateTimingFilterRange(filters: TimingFilterRange) {
  const { from_chapter: from, to_chapter: to, target_words: target } = filters
  if (from != null && (!Number.isInteger(from) || from < 0)) return '起始章节必须是非负整数'
  if (to != null && (!Number.isInteger(to) || to < 0)) return '结束章节必须是非负整数'
  if (from != null && to != null && to > 0 && from > to) return '起始章节不能大于结束章节'
  if (target != null && (!Number.isInteger(target) || target < 0 || target > 100_000_000)) {
    return '自定义目标字数必须是 0 到 1 亿之间的整数'
  }
  return ''
}
