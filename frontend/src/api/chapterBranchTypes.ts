export interface ChapterBranch {
  id: string
  chapter_id: string
  name: string
  description: string
  base_version: number
  base_title: string
  base_content?: string
  title: string
  content?: string
  word_count: number
  version: number
  status: 'open' | 'merging' | 'merged' | 'archived'
  main_version: number
  main_title?: string
  main_content?: string
  main_changed: boolean
  branch_changed: boolean
  has_merge_conflict: boolean
  created_at: string
  updated_at: string
  merged_at?: string
}

export interface ChapterBranchCommit {
  id: string
  branch_id: string
  parent_commit_id?: string
  version: number
  title: string
  content: string
  word_count: number
  message: string
  source: string
  created_at: string
}
