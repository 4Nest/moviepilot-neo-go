/**
 * 校验并清洗外部 HTTP(S) 链接地址：
 * 严格仅允许 `http:` 与 `https:` 协议且具备有效主机名的 URL，
 * 拒绝 `javascript:` / `data:` / `vbscript:` / `file:` 等危险伪协议以及空白/控制字符。
 */
export function getSafeHttpUrl(raw?: string | null): string | null {
  const trimmed = typeof raw === 'string' ? raw.trim() : ''
  if (!trimmed) return null
  if (/\s/.test(trimmed)) return null
  for (let i = 0; i < trimmed.length; i += 1) {
    const code = trimmed.charCodeAt(i)
    if (code <= 0x1f || code === 0x7f) return null
  }
  if (!/^https?:\/\//i.test(trimmed)) return null
  try {
    const parsed = new URL(trimmed)
    if ((parsed.protocol !== 'http:' && parsed.protocol !== 'https:') || !parsed.hostname) {
      return null
    }
    return parsed.toString()
  } catch {
    return null
  }
}
