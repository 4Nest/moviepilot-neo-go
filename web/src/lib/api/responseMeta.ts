export interface ResponsePaginationMeta {
  total?: number
  pageLimit?: number
  maxOffset?: number
}

const responseMetaMap = new WeakMap<object, ResponsePaginationMeta>()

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
