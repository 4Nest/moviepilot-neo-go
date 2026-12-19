import tokensCssRaw from '@/design-system/tokens.css?raw'
import type { ThemeMode } from '@/stores/uiStore'

export const CSS_TOKEN_NAME_PATTERN = /^--[a-z0-9-]+$/
export const CSS_TOKEN_MAX_VALUE_LENGTH = 1024
const CSS_TOKEN_FORBIDDEN_VALUE_PATTERN =
  /[\u0000-\u001f\u007f;{}<>\\]|(?:url|expression)\s*\(|@import|javascript\s*:/i

export interface ParsedDesignSystemTokens {
  names: string[]
  dark: Record<string, string>
  light: Record<string, string>
}

export function isSafeCssTokenName(name: string): boolean {
  return typeof name === 'string' && CSS_TOKEN_NAME_PATTERN.test(name)
}

export function sanitizeCssTokenValue(value: string): string | null {
  if (typeof value !== 'string') return null
  const normalized = value.replace(/\s+/g, ' ').trim()
  if (!normalized || normalized.length > CSS_TOKEN_MAX_VALUE_LENGTH) return null
  if (CSS_TOKEN_FORBIDDEN_VALUE_PATTERN.test(normalized)) return null
  return normalized
}

/**
 * 剥离 CSS 注释（保留字符串字面量内的字符）。
 */
function stripCssComments(cssText: string): string {
  let out = ''
  let quote: '"' | "'" | null = null
  for (let i = 0; i < cssText.length; i += 1) {
    const ch = cssText[i]
    const next = cssText[i + 1]
    if (quote) {
      out += ch
      if (ch === '\\' && next !== undefined) {
        out += next
        i += 1
      } else if (ch === quote) {
        quote = null
      }
      continue
    }
    if (ch === '"' || ch === "'") {
      quote = ch
      out += ch
      continue
    }
    if (ch === '/' && next === '*') {
      i += 2
      while (i < cssText.length && !(cssText[i] === '*' && cssText[i + 1] === '/')) {
        i += 1
      }
      i += 1
      continue
    }
    out += ch
  }
  return out
}

/**
 * 按顶层分隔符切分字符串（忽略引号与圆括号内部）。
 */
function splitTopLevel(input: string, delimiter: string): string[] {
  const parts: string[] = []
  let start = 0
  let quote: '"' | "'" | null = null
  let parenDepth = 0
  for (let i = 0; i < input.length; i += 1) {
    const ch = input[i]
    if (quote) {
      if (ch === '\\') {
        i += 1
      } else if (ch === quote) {
        quote = null
      }
      continue
    }
    if (ch === '"' || ch === "'") {
      quote = ch
      continue
    }
    if (ch === '(') {
      parenDepth += 1
      continue
    }
    if (ch === ')' && parenDepth > 0) {
      parenDepth -= 1
      continue
    }
    if (ch === delimiter && parenDepth === 0) {
      parts.push(input.slice(start, i))
      start = i + 1
    }
  }
  parts.push(input.slice(start))
  return parts
}

function extractCustomProperties(blockBody: string): Array<[string, string]> {
  const entries: Array<[string, string]> = []
  for (const rawDecl of splitTopLevel(blockBody, ';')) {
    const decl = rawDecl.trim()
    if (!decl.startsWith('--')) continue
    const colonIdx = decl.indexOf(':')
    if (colonIdx <= 2) continue
    const name = decl.slice(0, colonIdx).trim()
    const rawVal = decl.slice(colonIdx + 1)
    if (!isSafeCssTokenName(name)) continue
    const safeVal = sanitizeCssTokenValue(rawVal)
    if (safeVal === null) continue
    entries.push([name, safeVal])
  }
  return entries
}

function classifySelector(selector: string): 'root' | 'dark' | 'light' | null {
  const normalized = selector.replace(/\s+/g, ' ').trim()
  if (normalized === ':root') return 'root'
  if (
    normalized === 'html.dark' ||
    normalized === '.dark' ||
    normalized === 'html[data-theme="dark"]' ||
    normalized === "html[data-theme='dark']" ||
    normalized === '[data-theme="dark"]' ||
    normalized === "[data-theme='dark']"
  ) {
    return 'dark'
  }
  if (
    normalized === 'html.light' ||
    normalized === '.light' ||
    normalized === 'html[data-theme="light"]' ||
    normalized === "html[data-theme='light']" ||
    normalized === '[data-theme="light"]' ||
    normalized === "[data-theme='light']"
  ) {
    return 'light'
  }
  return null
}

/**
 * 以 tokens.css 为唯一真源解析顶层 @theme / :root / html.dark / html.light 声明的全部 CSS 自定义属性。
 */
export function parseDesignSystemTokens(cssText: string): ParsedDesignSystemTokens {
  const cleaned = stripCssComments(cssText)
  const themeTokens: Record<string, string> = {}
  const rootTokens: Record<string, string> = {}
  const darkTokens: Record<string, string> = {}
  const lightTokens: Record<string, string> = {}
  const orderedNames: string[] = []
  const seenNames = new Set<string>()

  const recordToken = (target: Record<string, string>, name: string, value: string) => {
    target[name] = value
    if (!seenNames.has(name)) {
      seenNames.add(name)
      orderedNames.push(name)
    }
  }

  let headerStart = 0
  let blockBodyStart = -1
  let blockHeader = ''
  let braceDepth = 0
  let quote: '"' | "'" | null = null

  for (let i = 0; i < cleaned.length; i += 1) {
    const ch = cleaned[i]
    if (quote) {
      if (ch === '\\') {
        i += 1
      } else if (ch === quote) {
        quote = null
      }
      continue
    }
    if (ch === '"' || ch === "'") {
      quote = ch
      continue
    }

    if (braceDepth === 0 && ch === ';') {
      headerStart = i + 1
      continue
    }

    if (ch === '{') {
      if (braceDepth === 0) {
        blockHeader = cleaned.slice(headerStart, i).trim()
        blockBodyStart = i + 1
      }
      braceDepth += 1
      continue
    }

    if (ch === '}' && braceDepth > 0) {
      braceDepth -= 1
      if (braceDepth === 0 && blockBodyStart >= 0) {
        const body = cleaned.slice(blockBodyStart, i)
        if (blockHeader === '@theme') {
          for (const [name, value] of extractCustomProperties(body)) {
            recordToken(themeTokens, name, value)
          }
        } else if (!blockHeader.startsWith('@')) {
          const buckets = new Set<'root' | 'dark' | 'light'>()
          for (const rawSel of splitTopLevel(blockHeader, ',')) {
            const kind = classifySelector(rawSel)
            if (kind) buckets.add(kind)
          }
          if (buckets.size > 0) {
            const props = extractCustomProperties(body)
            for (const [name, value] of props) {
              if (buckets.has('root')) recordToken(rootTokens, name, value)
              if (buckets.has('dark')) recordToken(darkTokens, name, value)
              if (buckets.has('light')) recordToken(lightTokens, name, value)
            }
          }
        }
        blockHeader = ''
        blockBodyStart = -1
        headerStart = i + 1
      }
    }
  }

  return {
    names: orderedNames,
    dark: {
      ...themeTokens,
      ...rootTokens,
      ...darkTokens,
    },
    light: {
      ...themeTokens,
      ...rootTokens,
      ...lightTokens,
    },
  }
}

const DEFAULT_PARSED_TOKENS = parseDesignSystemTokens(tokensCssRaw)

export function getDesignSystemTokenNames(): string[] {
  return [...DEFAULT_PARSED_TOKENS.names]
}

export function getStaticDesignTokens(theme: ThemeMode): Record<string, string> {
  return { ...(theme === 'light' ? DEFAULT_PARSED_TOKENS.light : DEFAULT_PARSED_TOKENS.dark) }
}

/**
 * 采集宿主当前生效主题的全部设计令牌：
 * - 以 tokens.css 解析表作为唯一真源（保证零手工漂移且在 jsdom 测试环境完整可用）；
 * - 当宿主 documentElement 与目标主题一致时，通过 getComputedStyle 实时读取生效计算值（同步用户自定义强调色与运行期覆盖）。
 */
export function collectHostDesignTokens(
  theme: ThemeMode,
  rootEl?: HTMLElement | null,
): Record<string, string> {
  const staticTokens = getStaticDesignTokens(theme)
  const root = rootEl !== undefined ? rootEl : typeof document !== 'undefined' ? document.documentElement : null
  if (!root) {
    return staticTokens
  }

  const hasLight = root.classList.contains('light') || root.dataset?.theme === 'light'
  const hasDark = root.classList.contains('dark') || root.dataset?.theme === 'dark'
  const domMatchesTheme = theme === 'light' ? hasLight : hasDark || !hasLight
  if (!domMatchesTheme) {
    return staticTokens
  }

  const computed =
    typeof window !== 'undefined' && typeof window.getComputedStyle === 'function'
      ? window.getComputedStyle(root)
      : null

  for (const name of DEFAULT_PARSED_TOKENS.names) {
    const inlineVal = root.style ? root.style.getPropertyValue(name) : ''
    const computedVal = computed ? computed.getPropertyValue(name) : ''
    const liveVal = sanitizeCssTokenValue(computedVal) ?? sanitizeCssTokenValue(inlineVal)
    if (liveVal !== null) {
      staticTokens[name] = liveVal
    }
  }

  return staticTokens
}
