export type CustomWordsSectionKey =
  | 'CustomIdentifiers'
  | 'CustomReleaseGroups'
  | 'Customization'
  | 'ContentVariantRules'
  | 'TransferExcludeWords'

export type WordTokenType =
  | 'text'
  | 'comment'
  | 'section'
  | 'directive'
  | 'operator'
  | 'regex'
  | 'escape'
  | 'replacement'
  | 'anchor-brace'
  | 'anchor-key'
  | 'anchor-val'
  | 'offset'
  | 'trailing-space'

export interface WordToken {
  type: WordTokenType
  text: string
}

export type WordRuleKind =
  | 'empty'
  | 'comment'
  | 'section'
  | 'directive'
  | 'block'
  | 'replace'
  | 'offset'
  | 'replace_offset'
  | 'plain'

export interface ParsedAnchorField {
  key: string
  value: string
  label: string
}

export interface WordLineDiagnostic {
  line: number
  severity: 'error' | 'warning'
  message: string
}

export interface ParsedWordLine {
  line: number
  raw: string
  kind: WordRuleKind
  tokens: WordToken[]
  sectionTitle?: string
  pattern?: string
  replacement?: string
  front?: string
  back?: string
  offsetExpr?: string
  anchors: ParsedAnchorField[]
  hasTrailingReplacementSpace?: boolean
  diagnostic?: WordLineDiagnostic
}

export interface WordSectionHeading {
  line: number
  title: string
  count: number
}

export interface WordsDocumentAnalysis {
  lines: ParsedWordLine[]
  sections: WordSectionHeading[]
  diagnostics: WordLineDiagnostic[]
  stats: {
    totalLines: number
    nonEmptyLines: number
    ruleCount: number
    commentCount: number
    replaceCount: number
    offsetCount: number
    replaceOffsetCount: number
    blockCount: number
  }
}

export interface WordInsertSnippet {
  id: string
  label: string
  description: string
  template: string
  selectStart: number
  selectEnd: number
}

export const IDENTIFIER_INSERT_SNIPPETS: WordInsertSnippet[] = [
  {
    id: 'replace',
    label: '替换词',
    description: '匹配词或正则 => 替换为目标文本',
    template: '原片名或正则 => 标准片名',
    selectStart: 0,
    selectEnd: 6,
  },
  {
    id: 'anchor',
    label: '指定 TMDB 锚点',
    description: '强制绑定 TMDB ID、类型与季号',
    template: '原片名 => 标准片名.{[tmdbid=12345;type=tv;s=1]}',
    selectStart: 0,
    selectEnd: 3,
  },
  {
    id: 'offset',
    label: '集数偏移',
    description: '前定位 <> 后定位 >> EP 偏移表达式',
    template: '前定位词 <> 后定位词 >> EP-12',
    selectStart: 0,
    selectEnd: 4,
  },
  {
    id: 'compound',
    label: '复合规则（替换 + 偏移）',
    description: '先替换名称再对命中区间做集数偏移',
    template: '原片名 => 标准片名 && S02E <> WebRip >> EP-12',
    selectStart: 0,
    selectEnd: 3,
  },
  {
    id: 'section',
    label: '分组标题注释',
    description: '为词表划分清晰章节，支持目录快跳',
    template: '# ============ 分组名称 ============',
    selectStart: 15,
    selectEnd: 19,
  },
]

const SECTION_DECORATOR_RE = /^\s*(?:#+\s*)?[=\-*~_]{3,}\s*([^=\-*~_#\r\n]+?)\s*[=\-*~_]{3,}\s*$/
const HASH_SECTION_RE = /^\s*#+\s*(.+?)\s*$/
const ANCHOR_BLOCK_RE = /\{\[([^\]]*)\]\}/g

const ANCHOR_KEY_LABELS: Record<string, string> = {
  tmdbid: 'TMDB',
  tmdb: 'TMDB',
  doubanid: '豆瓣',
  douban: '豆瓣',
  bangumiid: 'Bangumi',
  bangumi: 'Bangumi',
  anilistid: 'AniList',
  type: '类型',
  s: '季',
  season: '季',
  e: '集',
  ep: '集',
  episode: '集',
  episode_group: '剧集组',
}

function pushToken(tokens: WordToken[], type: WordTokenType, text: string) {
  if (!text) return
  const last = tokens[tokens.length - 1]
  if (last && last.type === type) {
    last.text += text
  } else {
    tokens.push({ type, text })
  }
}

/**
 * 将正则/匹配片段拆分为文本、正则元字符与转义序列，严格保持字符 1:1 还原。
 */
function tokenizeRegexSegment(text: string, tokens: WordToken[]) {
  let i = 0
  const n = text.length
  while (i < n) {
    const ch = text[i]
    // 转义符：\d \s \w \b \1 \[ \x20 等
    if (ch === '\\' && i + 1 < n) {
      let end = i + 2
      if (text[i + 1] === 'x' && i + 3 < n && /^[0-9a-fA-F]{2}$/.test(text.slice(i + 2, i + 4))) {
        end = i + 4
      } else if (text[i + 1] === 'u' && i + 5 < n && /^[0-9a-fA-F]{4}$/.test(text.slice(i + 2, i + 6))) {
        end = i + 6
      }
      pushToken(tokens, 'escape', text.slice(i, end))
      i = end
      continue
    }
    // 内联标志/前瞻组：(?i) (?: (?= (?! (?<= (?<!
    if (ch === '(' && text[i + 1] === '?') {
      const flagMatch = /^\(\?[imsxU-]+:?\)|^\(\?(?:[:=!]|<=|<!|[imsxU-]+:)/.exec(text.slice(i))
      if (flagMatch) {
        pushToken(tokens, 'regex', flagMatch[0])
        i += flagMatch[0].length
        continue
      }
    }
    // 字符类边界与量词/分组元字符
    if ('()[]{}|*+?^$'.includes(ch)) {
      pushToken(tokens, 'regex', ch)
      i += 1
      continue
    }
    pushToken(tokens, 'text', ch)
    i += 1
  }
}

/**
 * 对替换词右侧文本着色：突出反向引用 `\1`、显式锚点 `{[tmdbid=123;type=tv;s=2]}` 与行尾有意空格。
 */
function tokenizeReplacementSegment(
  text: string,
  tokens: WordToken[],
  anchors: ParsedAnchorField[],
  markTrailingSpaces: boolean,
) {
  let mainText = text
  let trailingSpace = ''
  if (markTrailingSpaces) {
    const match = /([ \t]+)$/.exec(text)
    if (match) {
      mainText = text.slice(0, match.index)
      trailingSpace = match[1]
    }
  }

  let cursor = 0
  ANCHOR_BLOCK_RE.lastIndex = 0
  let m: RegExpExecArray | null
  while ((m = ANCHOR_BLOCK_RE.exec(mainText)) !== null) {
    if (m.index > cursor) {
      tokenizeReplacementPlain(mainText.slice(cursor, m.index), tokens)
    }
    pushToken(tokens, 'anchor-brace', '{[')
    const inner = m[1]
    tokenizeAnchorInner(inner, tokens, anchors)
    pushToken(tokens, 'anchor-brace', ']}')
    cursor = m.index + m[0].length
  }
  if (cursor < mainText.length) {
    tokenizeReplacementPlain(mainText.slice(cursor), tokens)
  }
  if (trailingSpace) {
    pushToken(tokens, 'trailing-space', trailingSpace)
  }
}

function tokenizeReplacementPlain(text: string, tokens: WordToken[]) {
  let i = 0
  while (i < text.length) {
    if (text[i] === '\\' && i + 1 < text.length && /[0-9nrt\\]/.test(text[i + 1])) {
      pushToken(tokens, 'escape', text.slice(i, i + 2))
      i += 2
      continue
    }
    if (text[i] === '$' && i + 1 < text.length && /[0-9&]/.test(text[i + 1])) {
      pushToken(tokens, 'escape', text.slice(i, i + 2))
      i += 2
      continue
    }
    pushToken(tokens, 'replacement', text[i])
    i += 1
  }
}

function tokenizeAnchorInner(inner: string, tokens: WordToken[], anchors: ParsedAnchorField[]) {
  const parts = inner.split(/(;)/)
  for (const part of parts) {
    if (part === ';') {
      pushToken(tokens, 'anchor-brace', ';')
      continue
    }
    const eqIdx = part.indexOf('=')
    if (eqIdx >= 0) {
      const rawKey = part.slice(0, eqIdx)
      const rawVal = part.slice(eqIdx + 1)
      pushToken(tokens, 'anchor-key', rawKey)
      pushToken(tokens, 'anchor-brace', '=')
      pushToken(tokens, 'anchor-val', rawVal)
      const k = rawKey.trim().toLowerCase()
      const v = rawVal.trim()
      if (k && v) {
        const prefix = ANCHOR_KEY_LABELS[k] || rawKey.trim()
        const displayVal =
          k === 'tmdbid' || k === 'tmdb'
            ? `#${v}`
            : k === 'type'
              ? v.toLowerCase() === 'tv'
                ? '剧集'
                : v.toLowerCase() === 'movie'
                  ? '电影'
                  : v
              : k === 's' || k === 'season'
                ? `S${v.padStart(2, '0')}`
                : k === 'e' || k === 'ep' || k === 'episode'
                  ? `E${v.padStart(2, '0')}`
                  : v
        anchors.push({
          key: k,
          value: v,
          label: k === 's' || k === 'season' || k === 'e' || k === 'ep' || k === 'episode' ? displayVal : `${prefix} ${displayVal}`,
        })
      }
    } else if (part) {
      pushToken(tokens, 'anchor-val', part)
    }
  }
}

/**
 * 兼容 Go/PCRE 内联标志（如 `(?i)`、`(?-i)`、`(?ims)`）的前端正则合法性检查。
 */
export function validateRegexPattern(pattern: string): string | null {
  const trimmed = pattern.trim()
  if (!trimmed) return null
  // 去掉 Go/PCRE 支持但 JS RegExp 不支持的内联修饰符前缀或非捕获组修饰符
  const normalized = trimmed
    .replace(/\(\?[imsxU-]+\)/g, '')
    .replace(/\(\?[imsxU-]+:/g, '(?:')
  try {
    new RegExp(normalized)
    return null
  } catch (err) {
    const rawMsg = err instanceof Error ? err.message : '正则表达式语法有误'
    return rawMsg.replace(/^Invalid regular expression:\s*\/.*?\/:\s*/i, '正则语法错误：')
  }
}

function validateOffsetExpression(expr: string): string | null {
  const trimmed = expr.trim()
  if (!trimmed) return '缺少集数偏移表达式（例如 EP-12 或 EP+1）'
  if (!/^[A-Za-z0-9_+\-*/().\s]+$/.test(trimmed)) {
    return `集数偏移表达式包含不支持的字符：${trimmed}`
  }
  return null
}

function findOperatorSplit(raw: string, paddedOp: string, compactOp: string): { index: number; len: number } | null {
  const paddedIdx = raw.indexOf(paddedOp)
  if (paddedIdx >= 0) return { index: paddedIdx, len: paddedOp.length }
  const compactIdx = raw.indexOf(compactOp)
  if (compactIdx >= 0) return { index: compactIdx, len: compactOp.length }
  return null
}

function findLastOperatorSplit(raw: string, op: string): { index: number; len: number } | null {
  const idx = raw.lastIndexOf(op)
  if (idx >= 0) return { index: idx, len: op.length }
  return null
}

/**
 * 解析单行词表：输出 100% 字符保真的语法高亮 token、结构化摘要与实时诊断。
 */
export function parseWordLine(
  raw: string,
  line: number,
  sectionKey: CustomWordsSectionKey,
): ParsedWordLine {
  const trimmed = raw.trim()
  const anchors: ParsedAnchorField[] = []

  if (!trimmed) {
    return {
      line,
      raw,
      kind: 'empty',
      tokens: raw ? [{ type: 'text', text: raw }] : [],
      anchors,
    }
  }

  // 分组分隔标题（如 `============ Anime ============` 或 `# ==== Anime ====`）
  const secMatch = SECTION_DECORATOR_RE.exec(raw)
  if (secMatch) {
    return {
      line,
      raw,
      kind: 'section',
      sectionTitle: secMatch[1].trim(),
      tokens: [{ type: 'section', text: raw }],
      anchors,
    }
  }

  // 普通 `#` 注释行
  if (trimmed.startsWith('#')) {
    const hashMatch = HASH_SECTION_RE.exec(raw)
    return {
      line,
      raw,
      kind: 'comment',
      sectionTitle: hashMatch?.[1]?.trim(),
      tokens: [{ type: 'comment', text: raw }],
      anchors,
    }
  }

  // `@global` 展开指令
  if (trimmed.toLowerCase() === '@global') {
    return {
      line,
      raw,
      kind: 'directive',
      tokens: [{ type: 'directive', text: raw }],
      anchors,
    }
  }

  // 非 CustomIdentifiers 分区（制作组、占位符、变体规则、整理屏蔽）
  if (sectionKey !== 'CustomIdentifiers') {
    const tokens: WordToken[] = []
    tokenizeRegexSegment(raw, tokens)
    const err = validateRegexPattern(trimmed)
    return {
      line,
      raw,
      kind: 'plain',
      pattern: trimmed,
      tokens,
      anchors,
      diagnostic: err ? { line, severity: 'error', message: err } : undefined,
    }
  }

  // 1. 复合规则：pattern => replacement && front <> back >> offset
  if (raw.includes('&&') && raw.includes('=>') && raw.includes('<>') && raw.includes('>>')) {
    const andSplit = findOperatorSplit(raw, ' && ', '&&')
    if (andSplit) {
      const leftRaw = raw.slice(0, andSplit.index)
      const andText = raw.slice(andSplit.index, andSplit.index + andSplit.len)
      const rightRaw = raw.slice(andSplit.index + andSplit.len)
      const repSplit = findOperatorSplit(leftRaw, ' => ', '=>')
      const offSplit = findLastOperatorSplit(rightRaw, '>>')
      const locRaw = offSplit ? rightRaw.slice(0, offSplit.index) : ''
      const locSplit = offSplit ? findOperatorSplit(locRaw, ' <> ', '<>') : null

      if (repSplit && offSplit && locSplit) {
        const patRaw = leftRaw.slice(0, repSplit.index)
        const repOpText = leftRaw.slice(repSplit.index, repSplit.index + repSplit.len)
        const repValRaw = leftRaw.slice(repSplit.index + repSplit.len)

        const frontRaw = locRaw.slice(0, locSplit.index)
        const locOpText = locRaw.slice(locSplit.index, locSplit.index + locSplit.len)
        const backRaw = locRaw.slice(locSplit.index + locSplit.len)
        const offOpText = rightRaw.slice(offSplit.index, offSplit.index + offSplit.len)
        const offValRaw = rightRaw.slice(offSplit.index + offSplit.len)

        const tokens: WordToken[] = []
        tokenizeRegexSegment(patRaw, tokens)
        pushToken(tokens, 'operator', repOpText)
        tokenizeReplacementSegment(repValRaw, tokens, anchors, false)
        pushToken(tokens, 'operator', andText)
        tokenizeRegexSegment(frontRaw, tokens)
        pushToken(tokens, 'operator', locOpText)
        tokenizeRegexSegment(backRaw, tokens)
        pushToken(tokens, 'operator', offOpText)
        pushToken(tokens, 'offset', offValRaw)

        let diagMsg: string | null = null
        if (!patRaw.trim()) {
          diagMsg = '替换规则左侧匹配模式不能为空'
        } else {
          diagMsg =
            validateRegexPattern(patRaw) ||
            validateRegexPattern(frontRaw) ||
            validateRegexPattern(backRaw) ||
            validateOffsetExpression(offValRaw)
        }
        if (!diagMsg && repValRaw.includes('{[') && !repValRaw.includes(']}')) {
          diagMsg = '显式锚点缺少闭合符号 ]}'
        }

        return {
          line,
          raw,
          kind: 'replace_offset',
          pattern: patRaw.trim(),
          replacement: repValRaw,
          front: frontRaw.trim(),
          back: backRaw.trim(),
          offsetExpr: offValRaw.trim(),
          tokens,
          anchors,
          diagnostic: diagMsg ? { line, severity: 'error', message: diagMsg } : undefined,
        }
      }
    }
  }

  // 2. 纯集数偏移：front <> back >> offset
  if (raw.includes('<>') && raw.includes('>>')) {
    const offSplit = findLastOperatorSplit(raw, '>>')
    if (offSplit) {
      const locRaw = raw.slice(0, offSplit.index)
      const locSplit = findOperatorSplit(locRaw, ' <> ', '<>')
      if (locSplit) {
        const frontRaw = locRaw.slice(0, locSplit.index)
        const locOpText = locRaw.slice(locSplit.index, locSplit.index + locSplit.len)
        const backRaw = locRaw.slice(locSplit.index + locSplit.len)
        const offOpText = raw.slice(offSplit.index, offSplit.index + offSplit.len)
        const offValRaw = raw.slice(offSplit.index + offSplit.len)

        const tokens: WordToken[] = []
        tokenizeRegexSegment(frontRaw, tokens)
        pushToken(tokens, 'operator', locOpText)
        tokenizeRegexSegment(backRaw, tokens)
        pushToken(tokens, 'operator', offOpText)
        pushToken(tokens, 'offset', offValRaw)

        const diagMsg =
          (!frontRaw.trim() && !backRaw.trim() ? '前定位词与后定位词不能同时为空' : null) ||
          validateRegexPattern(frontRaw) ||
          validateRegexPattern(backRaw) ||
          validateOffsetExpression(offValRaw)

        return {
          line,
          raw,
          kind: 'offset',
          front: frontRaw.trim(),
          back: backRaw.trim(),
          offsetExpr: offValRaw.trim(),
          tokens,
          anchors,
          diagnostic: diagMsg ? { line, severity: 'error', message: diagMsg } : undefined,
        }
      }
    }
  }

  // 3. 替换词：pattern => replacement
  if (raw.includes('=>')) {
    const repSplit = findOperatorSplit(raw, ' => ', '=>')
    if (repSplit) {
      const patRaw = raw.slice(0, repSplit.index)
      const repOpText = raw.slice(repSplit.index, repSplit.index + repSplit.len)
      const repValRaw = raw.slice(repSplit.index + repSplit.len)
      const hasTrailingSpace = /[ \t]+$/.test(repValRaw) && repValRaw.trim().length > 0

      const tokens: WordToken[] = []
      tokenizeRegexSegment(patRaw, tokens)
      pushToken(tokens, 'operator', repOpText)
      tokenizeReplacementSegment(repValRaw, tokens, anchors, true)

      let diagMsg: string | null = null
      if (!patRaw.trim()) {
        diagMsg = '替换词左侧匹配模式不能为空'
      } else {
        diagMsg = validateRegexPattern(patRaw)
      }
      if (!diagMsg && repValRaw.includes('{[') && !repValRaw.includes(']}')) {
        diagMsg = '显式锚点缺少闭合符号 ]}'
      }

      return {
        line,
        raw,
        kind: 'replace',
        pattern: patRaw.trim(),
        replacement: repValRaw,
        hasTrailingReplacementSpace: hasTrailingSpace,
        tokens,
        anchors,
        diagnostic: diagMsg ? { line, severity: 'error', message: diagMsg } : undefined,
      }
    }
  }

  // 4. 屏蔽词（纯模式，若只写了半截 `<>` 或 `>>` 给出友好提示）
  const tokens: WordToken[] = []
  tokenizeRegexSegment(raw, tokens)
  let diag: WordLineDiagnostic | undefined
  const regexErr = validateRegexPattern(trimmed)
  if (regexErr) {
    diag = { line, severity: 'error', message: regexErr }
  } else if (trimmed.includes('<>') && !trimmed.includes('>>')) {
    diag = { line, severity: 'warning', message: '检测到定位符 <>，若为集数偏移规则请补充 >> EP±N' }
  }

  return {
    line,
    raw,
    kind: 'block',
    pattern: trimmed,
    tokens,
    anchors,
    diagnostic: diag,
  }
}

/**
 * 整份词表文档分析：单遍扫描统计、提取分组目录与全量语法诊断。
 */
export function analyzeWordsDocument(
  text: string,
  sectionKey: CustomWordsSectionKey,
): WordsDocumentAnalysis {
  const rawLines = text.split(/\r?\n/)
  const lines: ParsedWordLine[] = new Array(rawLines.length)
  const diagnostics: WordLineDiagnostic[] = []
  const sections: WordSectionHeading[] = []

  let nonEmptyLines = 0
  let ruleCount = 0
  let commentCount = 0
  let replaceCount = 0
  let offsetCount = 0
  let replaceOffsetCount = 0
  let blockCount = 0

  let activeSectionIdx = -1

  for (let i = 0; i < rawLines.length; i += 1) {
    const parsed = parseWordLine(rawLines[i], i + 1, sectionKey)
    lines[i] = parsed

    if (parsed.kind !== 'empty') {
      nonEmptyLines += 1
    }

    if (parsed.kind === 'section') {
      commentCount += 1
      sections.push({
        line: parsed.line,
        title: parsed.sectionTitle || parsed.raw.trim(),
        count: 0,
      })
      activeSectionIdx = sections.length - 1
    } else if (parsed.kind === 'comment') {
      commentCount += 1
      // 如果整个文档没有使用 `====` 章节分隔，也支持以显著 `#` 注释作为分组目录项（但过滤过长的普通注释）
      if (parsed.sectionTitle && parsed.sectionTitle.length <= 40) {
        const prev = i > 0 ? lines[i - 1] : null
        // 仅在首行、空行之后或紧邻分隔线后且下一行是规则时作为轻量分组标记
        const nextLine = rawLines[i + 1]?.trim() ?? ''
        if ((i === 0 || prev?.kind === 'empty') && nextLine && !nextLine.startsWith('#')) {
          sections.push({
            line: parsed.line,
            title: parsed.sectionTitle,
            count: 0,
          })
          activeSectionIdx = sections.length - 1
        }
      }
    } else if (parsed.kind !== 'empty') {
      ruleCount += 1
      if (activeSectionIdx >= 0) {
        sections[activeSectionIdx].count += 1
      }
      if (parsed.kind === 'replace') replaceCount += 1
      else if (parsed.kind === 'offset') offsetCount += 1
      else if (parsed.kind === 'replace_offset') replaceOffsetCount += 1
      else if (parsed.kind === 'block' || parsed.kind === 'plain') blockCount += 1
    }

    if (parsed.diagnostic) {
      diagnostics.push(parsed.diagnostic)
    }
  }

  return {
    lines,
    sections,
    diagnostics,
    stats: {
      totalLines: rawLines.length,
      nonEmptyLines,
      ruleCount,
      commentCount,
      replaceCount,
      offsetCount,
      replaceOffsetCount,
      blockCount,
    },
  }
}

/**
 * 序列化草稿词表为后端保存所需的字符串数组：
 * - 含 `=>` 的替换词保留右侧有意书写的尾随空格（与 NeoLex v2 MergeCustomWords 对齐）；
 * - 其余行去除首尾空白；
 * - 过滤纯空行。
 */
export function serializeWordsDraftForSave(raw: string): string[] {
  const out: string[] = []
  for (const line of raw.split(/\r?\n/)) {
    const trimmed = line.trim()
    if (!trimmed) continue
    if (line.includes('=>') && !trimmed.startsWith('#')) {
      out.push(line.replace(/^[ \t]+/, ''))
    } else {
      out.push(trimmed)
    }
  }
  return out
}
