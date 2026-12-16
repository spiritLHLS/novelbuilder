export const REFERENCE_UPLOAD_MAX_BYTES = 50 << 20
// Portable JSON exports carry the same source-content budget as ordinary
// reference files, so a downloaded reference can be imported again directly.
export const REFERENCE_JSON_MAX_BYTES = REFERENCE_UPLOAD_MAX_BYTES
export const REFERENCE_FILE_EXTENSIONS = ['txt', 'text', 'md', 'markdown', 'pdf', 'epub'] as const

export function referenceFileKind(name: string): 'json' | 'text' | 'unsupported' {
  const ext = name.trim().toLowerCase().split('.').pop() ?? ''
  if (ext === 'json') return 'json'
  if ((REFERENCE_FILE_EXTENSIONS as readonly string[]).includes(ext)) return 'text'
  return 'unsupported'
}

export function validateReferenceFile(file: Pick<File, 'name' | 'size'>): string | null {
  const kind = referenceFileKind(file.name)
  if (kind === 'unsupported') return '仅支持 TXT/TEXT、Markdown、PDF、EPUB 或 JSON 文件'
  if (file.size <= 0) return '文件不能为空'
  const maxBytes = kind === 'json' ? REFERENCE_JSON_MAX_BYTES : REFERENCE_UPLOAD_MAX_BYTES
  if (file.size > maxBytes) {
    return kind === 'json' ? 'JSON 导入包不能超过 50 MiB' : '参考文件不能超过 50 MiB'
  }
  return null
}

export function referenceBundleSummary(bundle: any, file: Pick<File, 'size'>) {
  const items = Array.isArray(bundle?.references) ? bundle.references : []
  if (items.length === 0) throw new Error('参考书导入包中没有 references 数据')
  const chapters = items.reduce((total: number, item: any) => total + (Array.isArray(item?.chapters) ? item.chapters.length : 0), 0)
  return { books: items.length, chapters, mib: (file.size / 1024 / 1024).toFixed(2) }
}
