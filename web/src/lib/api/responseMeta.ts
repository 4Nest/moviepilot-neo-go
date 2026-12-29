export interface ResponsePaginationMeta {
  total?: number
  pageLimit?: number
  maxOffset?: number
}

export interface ResponseRevisionMeta {
  revision?: string
  etag?: string
}

export interface DownloadInstanceErrorMeta {
  downloader: string
  code: string
  message: string
}

const responseMetaMap = new WeakMap<object, ResponsePaginationMeta>()
const responseRevisionMetaMap = new WeakMap<object, ResponseRevisionMeta>()
const responseDownloadErrorsMap = new WeakMap<object, DownloadInstanceErrorMeta[]>()

function parseNonNegativeIntHeader(
  headers: Pick<Headers, 'get'> | null | undefined,
  ...names: string[]
): number | undefined {
  if (!headers) return undefined
  for (const name of names) {
    const raw = headers.get(name)
    if (!raw) continue
    const trimmed = raw.trim()
    if (!/^\d+$/.test(trimmed)) return undefined
    const parsed = Number.parseInt(trimmed, 10)
    return Number.isSafeInteger(parsed) && parsed >= 0 ? parsed : undefined
  }
  return undefined
}

export function parseTotalCountHeader(headers?: Pick<Headers, 'get'> | null): number | undefined {
  return parseNonNegativeIntHeader(headers, 'X-Total-Count', 'x-total-count')
}

export function parsePaginationMetaHeaders(headers?: Pick<Headers, 'get'> | null): ResponsePaginationMeta {
  const total = parseNonNegativeIntHeader(headers, 'X-Total-Count', 'x-total-count')
  const pageLimit = parseNonNegativeIntHeader(headers, 'X-Page-Limit', 'x-page-limit')
  const maxOffset = parseNonNegativeIntHeader(headers, 'X-Max-Offset', 'x-max-offset')
  return {
    ...(total !== undefined ? { total } : {}),
    ...(pageLimit !== undefined && pageLimit > 0 ? { pageLimit } : {}),
    ...(maxOffset !== undefined && maxOffset > 0 ? { maxOffset } : {}),
  }
}

export function parseRevisionMetaHeaders(headers?: Pick<Headers, 'get'> | null): ResponseRevisionMeta {
  if (!headers) return {}
  const rawRev = headers.get('X-Config-Revision') ?? headers.get('x-config-revision')
  const rawEtag = headers.get('ETag') ?? headers.get('etag')
  const revision = rawRev?.trim() || undefined
  const etag = rawEtag?.trim() || undefined
  return {
    ...(revision ? { revision } : {}),
    ...(etag ? { etag } : {}),
  }
}

export function attachResponseRevisionMeta<T extends object>(payload: T, meta: ResponseRevisionMeta): T {
  if (!payload || typeof payload !== 'object') return payload
  const prev = responseRevisionMetaMap.get(payload) ?? {}
  const next: ResponseRevisionMeta = { ...prev }
  if (meta.revision?.trim()) {
    next.revision = meta.revision.trim()
  }
  if (meta.etag?.trim()) {
    next.etag = meta.etag.trim()
  }
  if (next.revision || next.etag) {
    responseRevisionMetaMap.set(payload, next)
  }
  return payload
}

export function getResponseRevisionMeta(payload: unknown): ResponseRevisionMeta | undefined {
  if (!payload || typeof payload !== 'object') return undefined
  return responseRevisionMetaMap.get(payload)
}

export function getResponseConfigRevision(payload: unknown): string | undefined {
  const meta = getResponseRevisionMeta(payload)
  return meta?.revision ?? meta?.etag
}

export function getResponseETag(payload: unknown): string | undefined {
  const meta = getResponseRevisionMeta(payload)
  return meta?.etag ?? meta?.revision
}

export function attachResponsePaginationMeta<T extends object>(payload: T, meta: ResponsePaginationMeta): T {
  if (!payload || typeof payload !== 'object') return payload
  const prev = responseMetaMap.get(payload) ?? {}
  const next: ResponsePaginationMeta = { ...prev }
  if (typeof meta.total === 'number' && Number.isSafeInteger(meta.total) && meta.total >= 0) {
    next.total = meta.total
  }
  if (typeof meta.pageLimit === 'number' && Number.isSafeInteger(meta.pageLimit) && meta.pageLimit > 0) {
    next.pageLimit = meta.pageLimit
  }
  if (typeof meta.maxOffset === 'number' && Number.isSafeInteger(meta.maxOffset) && meta.maxOffset > 0) {
    next.maxOffset = meta.maxOffset
  }
  if (next.total !== undefined || next.pageLimit !== undefined || next.maxOffset !== undefined) {
    responseMetaMap.set(payload, next)
  }
  return payload
}

export function getResponsePaginationMeta(payload: unknown): ResponsePaginationMeta | undefined {
  if (!payload || typeof payload !== 'object') return undefined
  return responseMetaMap.get(payload)
}

export function attachResponseTotalCount<T extends object>(payload: T, total: number): T {
  return attachResponsePaginationMeta(payload, { total })
}

export function getResponseTotalCount(payload: unknown): number | undefined {
  return getResponsePaginationMeta(payload)?.total
}

export function parseDownloadErrorsHeader(
  headers?: Pick<Headers, 'get'> | null,
): DownloadInstanceErrorMeta[] {
  if (!headers) return []
  const raw = headers.get('X-Download-Errors') ?? headers.get('x-download-errors')
  if (!raw || !raw.trim()) return []
  try {
    const parsed = JSON.parse(raw)
    if (!Array.isArray(parsed)) return []
    const out: DownloadInstanceErrorMeta[] = []
    for (const item of parsed) {
      if (!item || typeof item !== 'object') continue
      const obj = item as Record<string, unknown>
      const downloader = typeof obj.downloader === 'string' ? obj.downloader.trim() : ''
      const message = typeof obj.message === 'string' ? obj.message.trim() : ''
      const code = typeof obj.code === 'string' ? obj.code.trim() : 'driver_error'
      if (!downloader && !message) continue
      out.push({
        downloader: downloader || '未知下载器',
        code: code || 'driver_error',
        message: message || `下载器「${downloader || '未知下载器'}」查询失败`,
      })
    }
    return out
  } catch {
    return []
  }
}

export function attachResponseDownloadErrors<T extends object>(
  payload: T,
  errors: DownloadInstanceErrorMeta[],
): T {
  if (!payload || typeof payload !== 'object' || !Array.isArray(errors) || errors.length === 0) {
    return payload
  }
  responseDownloadErrorsMap.set(payload, errors.map(e => ({ ...e })))
  return payload
}

export function getResponseDownloadErrors(payload: unknown): DownloadInstanceErrorMeta[] {
  if (!payload || typeof payload !== 'object') return []
  return responseDownloadErrorsMap.get(payload) ?? []
}
