const RE_HTML_SCRIPT = /<script\b[^>]*>[\s\S]*?<\/script\s*>/gi
const RE_HTML_STYLE = /<style\b[^>]*>[\s\S]*?<\/style\s*>/gi
const RE_HTML_COMMENT = /<!--[\s\S]*?-->/g

// 块级/换行标签替换为空格，避免段落或句尾单词粘连。
const RE_HTML_BLOCK_TAG =
  /<\/?(?:br|p|div|li|ul|ol|blockquote|hr|h[1-6]|tr|section|article|header|footer|pre)(?:[ \t\r\n]+[a-zA-Z_:@][a-zA-Z0-9_.:-]*(?:[ \t\r\n]*=[ \t\r\n]*(?:"[^"]*"|'[^']*'|[^\s"'=<>`]+))?)*[ \t\r\n]*\/?>/gi

// 其余合法 HTML 标签剥离为空串，避免在标点符号前插入多余空格，同时不对 `1 < 2`、`a<b && c>d` 或 `<普通非标签文本>` 产生误伤。
const RE_HTML_INLINE_TAG =
  /<\/?[a-zA-Z][a-zA-Z0-9:-]*(?:[ \t\r\n]+[a-zA-Z_:@][a-zA-Z0-9_.:-]*(?:[ \t\r\n]*=[ \t\r\n]*(?:"[^"]*"|'[^']*'|[^\s"'=<>`]+))?)*[ \t\r\n]*\/?>/g

const NAMED_HTML_ENTITIES: Record<string, string> = {
  amp: '&',
  lt: '<',
  gt: '>',
  quot: '"',
  apos: "'",
  nbsp: ' ',
  ndash: '–',
  mdash: '—',
  hellip: '…',
  lsquo: '‘',
  rsquo: '’',
  ldquo: '“',
  rdquo: '”',
}

const RE_HTML_ENTITY = /&(?:#x([0-9a-fA-F]+)|#(\d+)|([a-zA-Z]+));/g

function stripHtmlTagsOnly(input: string): string {
  if (!input.includes('<')) return input
  return input
    .replace(RE_HTML_SCRIPT, ' ')
    .replace(RE_HTML_STYLE, ' ')
    .replace(RE_HTML_COMMENT, ' ')
    .replace(RE_HTML_BLOCK_TAG, ' ')
    .replace(RE_HTML_INLINE_TAG, '')
}

function decodeHtmlEntitiesOnce(input: string): string {
  if (!input.includes('&')) return input
  return input.replace(RE_HTML_ENTITY, (full, hex?: string, dec?: string, named?: string) => {
    if (hex) {
      const cp = Number.parseInt(hex, 16)
      return Number.isFinite(cp) && cp > 0 && cp <= 0x10ffff ? String.fromCodePoint(cp) : full
    }
    if (dec) {
      const cp = Number.parseInt(dec, 10)
      return Number.isFinite(cp) && cp > 0 && cp <= 0x10ffff ? String.fromCodePoint(cp) : full
    }
    if (named) {
      const mapped = NAMED_HTML_ENTITIES[named.toLowerCase()]
      if (mapped !== undefined) return mapped
    }
    return full
  })
}

/**
 * 纯字符串安全 HTML 清洗（严禁使用 innerHTML / dangerouslySetInnerHTML）：
 * 1. 先剥离原始 HTML 标签（块级/换行标签转空格、内联标签去壳、script/style/注释剔除）；
 * 2. 单轮解码常见 HTML 命名与数字实体；
 * 3. 若解码后暴露二次实体编码的标签（如 `&lt;i&gt;...&lt;/i&gt;`），再做一次安全标签剥离；
 * 4. 折叠所有空白字符为单空格并去除首尾空白，同时对 `1 < 2`、`<普通非标签文本>` 零误伤。
 */
export function stripHtmlToPlainText(raw?: string | null): string {
  if (typeof raw !== 'string' || !raw) return ''
  let text = raw
  if (text.includes('<')) {
    text = stripHtmlTagsOnly(text)
  }
  if (text.includes('&')) {
    text = decodeHtmlEntitiesOnce(text)
    if (text.includes('<')) {
      text = stripHtmlTagsOnly(text)
    }
  }
  return text.replace(/[\s\u00a0\u3000]+/g, ' ').trim()
}
