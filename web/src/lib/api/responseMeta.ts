const responseTotalCountMap = new WeakMap<object, number>()

export function parseTotalCountHeader(headers?: Pick<Headers, 'get'> | null): number | undefined {
  if (!headers) return undefined
  const raw = headers.get('X-Total-Count') ?? headers.get('x-total-count')
  if (!raw || !/^\d+$/.test(raw.trim())) return undefined
  const parsed = Number.parseInt(raw.trim(), 10)
  return Number.isSafeInteger(parsed) && parsed >= 0 ? parsed : undefined
}

export function attachResponseTotalCount<T extends object>(payload: T, total: number): T {
  if (payload && typeof payload === 'object' && Number.isSafeInteger(total) && total >= 0) {
    responseTotalCountMap.set(payload, total)
  }
  return payload
}

export function getResponseTotalCount(payload: unknown): number | undefined {
  if (!payload || typeof payload !== 'object') return undefined
  return responseTotalCountMap.get(payload)
}
