const modelPolicyFields = new Set([
  'scope',
  'allowed_profile_ids',
  'profile_ids',
  'allow_default',
])

function hasOwn(source: Record<string, unknown>, field: string): boolean {
  return Object.prototype.hasOwnProperty.call(source, field)
}

function normalizeProfileIDs(value: unknown, field: string): string[] {
  if (!Array.isArray(value) || value.some((item) => typeof item !== 'string')) {
    throw new Error(`${field} 必须是字符串数组`)
  }
  const normalized: string[] = []
  const seen = new Set<string>()
  for (const item of value) {
    const id = item.trim()
    if (!id) {
      throw new Error(`${field} 不能包含空 Profile ID`)
    }
    if (!seen.has(id)) {
      seen.add(id)
      normalized.push(id)
    }
  }
  return normalized
}

function rejectDuplicateTopLevelFields(raw: string): void {
  const stack: string[] = []
  const fields = new Set<string>()
  for (let index = 0; index < raw.length; index += 1) {
    const character = raw[index]
    if (character === '{' || character === '[') {
      stack.push(character)
      continue
    }
    if (character === '}' || character === ']') {
      stack.pop()
      continue
    }
    if (character !== '"') continue

    const start = index
    for (index += 1; index < raw.length; index += 1) {
      if (raw[index] === '\\') {
        index += 1
        continue
      }
      if (raw[index] === '"') break
    }
    if (index >= raw.length || stack.length !== 1 || stack[0] !== '{') continue

    let cursor = index + 1
    while (cursor < raw.length && /\s/.test(raw[cursor])) cursor += 1
    if (raw[cursor] !== ':') continue

    let field: unknown
    try {
      field = JSON.parse(raw.slice(start, index + 1))
    } catch {
      continue
    }
    if (typeof field !== 'string') continue
    if (fields.has(field)) {
      throw new Error(`模型策略字段 ${field} 重复`)
    }
    fields.add(field)
  }
}

export function normalizeUserModelPolicy(raw: string): string {
  const sourceText = raw.trim() || '{}'
  rejectDuplicateTopLevelFields(sourceText)
  let parsed: unknown
  try {
    parsed = JSON.parse(sourceText)
  } catch {
    throw new Error('请输入合法 JSON')
  }
  if (parsed === null || Array.isArray(parsed) || typeof parsed !== 'object') {
    throw new Error('模型策略必须是 JSON 对象')
  }

  const source = parsed as Record<string, unknown>
  for (const field of Object.keys(source)) {
    if (!modelPolicyFields.has(field)) {
      throw new Error(`不支持模型策略字段 ${field}`)
    }
  }

  const normalized: Record<string, unknown> = {}
  if (hasOwn(source, 'scope')) {
    if (typeof source.scope !== 'string') {
      throw new Error('scope 必须是字符串')
    }
    const scope = source.scope.trim().toLowerCase()
    if (scope !== 'all' && scope !== 'none') {
      throw new Error('scope 只能是 all 或 none')
    }
    normalized.scope = scope
  }
  if (hasOwn(source, 'allowed_profile_ids')) {
    normalized.allowed_profile_ids = normalizeProfileIDs(
      source.allowed_profile_ids,
      'allowed_profile_ids',
    )
  }
  if (hasOwn(source, 'profile_ids')) {
    normalized.profile_ids = normalizeProfileIDs(source.profile_ids, 'profile_ids')
  }
  if (hasOwn(source, 'allow_default')) {
    if (typeof source.allow_default !== 'boolean') {
      throw new Error('allow_default 必须是布尔值')
    }
    normalized.allow_default = source.allow_default
  }
  return JSON.stringify(normalized)
}
