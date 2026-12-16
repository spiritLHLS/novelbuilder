export type ChapterDraft = { id?: string; title: string; content: string; version: number; summaryOverride?: string }
export const chapterDraftKey = (userId: string, chapterId: string) => 'nb_chapter_draft:' + JSON.stringify([userId, chapterId])

export function validChapterDraft(value: any): value is ChapterDraft {
  return Boolean(value && typeof value.title === 'string' && typeof value.content === 'string' &&
    (value.summaryOverride === undefined || typeof value.summaryOverride === 'string') &&
    Number.isInteger(value.version) && value.version > 0 &&
    (value.id === undefined || (typeof value.id === 'string' && /^[a-f0-9-]{36}$/.test(value.id))))
}

export function draftForEditor(local: ChapterDraft | null, host: unknown): ChapterDraft | null {
  if (!validChapterDraft(host)) return local
  // Older Desktop versions store only the title and prose. Keep a matching
  // local correction, never merge different authors, revisions or bodies.
  if (host.id && host.id === local?.id && host.version === local.version &&
    host.title === local.title && host.content === local.content &&
    host.summaryOverride === undefined && local.summaryOverride !== undefined) return local
  return host
}

export function readChapterDraft(userId: string, chapterId: string): ChapterDraft | null {
  if (!userId || !chapterId) return null
  try {
    const value = JSON.parse(localStorage.getItem(chapterDraftKey(userId, chapterId)) || 'null')
    if (validChapterDraft(value)) return value
  } catch { /* Corrupt or unavailable optional drafts never replace server data. */ }
  return null
}
