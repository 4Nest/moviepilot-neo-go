import { useAuthStore } from '@/stores/authStore'
import { toast } from '@/design-system'
import {
  attachResponseDownloadErrors,
  attachResponsePaginationMeta,
  attachResponseRevisionMeta,
  attachResponseTotalCount,
  getResponseConfigRevision,
  getResponseDownloadErrors,
  getResponseETag,
  getResponsePaginationMeta,
  getResponseRevisionMeta,
  getResponseTotalCount,
  parseDownloadErrorsHeader,
  parsePaginationMetaHeaders,
  parseRevisionMetaHeaders,
  type DownloadInstanceErrorMeta,
} from './responseMeta'

export {
  attachResponseDownloadErrors,
  attachResponsePaginationMeta,
  attachResponseRevisionMeta,
  attachResponseTotalCount,
  getResponseConfigRevision,
  getResponseDownloadErrors,
  getResponseETag,
  getResponsePaginationMeta,
  getResponseRevisionMeta,
  getResponseTotalCount,
  type DownloadInstanceErrorMeta,
}

const API_BASE = '/api/v1'

const AUTH_EXEMPT_PREFIXES = [
  'login/access-token',
  'auth/exchange',
  'auth/providers',
  'mfa/passkey/authenticate/',
  'mfa/otp/verify',
  'mfa/otp/disable',
  'mfa/passkey/delete',
]

let redirectingToLogin = false
let lastForbiddenToastAt = 0

export class ApiError extends Error {
  status: number
  payload: unknown
  configRevision?: string
  etag?: string

  constructor(
    message: string,
    status: number,
    payload?: unknown,
    meta?: { configRevision?: string; etag?: string },
  ) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.payload = payload
    this.configRevision = meta?.configRevision
    this.etag = meta?.etag
  }
}

export interface RequestOptions extends Omit<RequestInit, 'body'> {
  params?: Record<string, string | number | boolean | null | undefined>
  body?: unknown
  formUrlEncoded?: Record<string, string>
  skipAuthRedirect?: boolean
  skipForbiddenToast?: boolean
  rawResponse?: boolean
}

function normalizePath(path: string): string {
  return path.replace(/^\/+/, '').split('?')[0].toLowerCase()
}

function isAuthExempt(path: string, skip?: boolean): boolean {
  if (skip) return true
  const norm = normalizePath(path)
  return AUTH_EXEMPT_PREFIXES.some(p => norm === p || norm.startsWith(p))
}

/**
 * 判断请求 URL 是否为同源或站内相对路径：
 * 仅同源/相对请求允许自动附带 `Authorization: Bearer`，防止不可信绝对 URL 或协议相对 URL 跨域泄露 JWT。
 */
export function isSameOriginApiUrl(url: string): boolean {
  const trimmed = (url || '').trim()
  if (!trimmed) return false
  // 拒绝控制字符与反斜杠（防止 `/\evil.example` 等浏览器协议相对解析）
  if (trimmed.includes('\\')) return false
  for (let i = 0; i < trimmed.length; i += 1) {
    const code = trimmed.charCodeAt(i)
    if (code <= 0x1f || code === 0x7f) return false
  }
  // 协议相对 URL 明确视为不可信外域
  if (trimmed.startsWith('//')) return false
  // 站内绝对路径（如 `/api/v1/...`）直接视为同源
  if (trimmed.startsWith('/')) return true

  const hasWindowOrigin =
    typeof window !== 'undefined' &&
    Boolean(window.location?.origin) &&
    window.location.origin !== 'null'

  if (/^[a-zA-Z][a-zA-Z\d+.-]*:/.test(trimmed)) {
    if (!hasWindowOrigin) return false
    try {
      const parsed = new URL(trimmed)
      return (
        (parsed.protocol === 'http:' || parsed.protocol === 'https:') &&
        parsed.origin === window.location.origin
      )
    } catch {
      return false
    }
  }

  return true
}

export function buildApiUrl(path: string, params?: RequestOptions['params']): string {
  const trimmedPath = path.trim()
  const normalized =
    trimmedPath.startsWith('http://') ||
    trimmedPath.startsWith('https://') ||
    trimmedPath.startsWith('//')
      ? trimmedPath
      : trimmedPath.startsWith('/api/')
        ? trimmedPath
        : `${API_BASE}/${trimmedPath.replace(/^\/+/, '')}`

  if (!params) return normalized
  const qs = new URLSearchParams()
  for (const [key, val] of Object.entries(params)) {
    if (val !== undefined && val !== null && val !== '') {
      qs.set(key, String(val))
    }
  }
  const queryStr = qs.toString()
  if (!queryStr) return normalized
  return normalized.includes('?') ? `${normalized}&${queryStr}` : `${normalized}?${queryStr}`
}

function extractErrorMessage(payload: unknown, fallback: string): string {
  if (payload && typeof payload === 'object') {
    const obj = payload as Record<string, unknown>
    if (typeof obj.message === 'string' && obj.message) return obj.message
    if (typeof obj.detail === 'string' && obj.detail) return obj.detail
    if (Array.isArray(obj.detail)) {
      const first = obj.detail[0] as Record<string, unknown> | undefined
      if (first && typeof first.msg === 'string') return first.msg
    }
  }
  return fallback
}

export async function apiRequest<T = any>(path: string, options: RequestOptions = {}): Promise<T> {
  const { params, body, formUrlEncoded, skipAuthRedirect, skipForbiddenToast, rawResponse, headers: inputHeaders, ...init } = options
  const url = buildApiUrl(path, params)
  const token = useAuthStore.getState().token
  const headers = new Headers(inputHeaders)

  if (token && !headers.has('Authorization') && isSameOriginApiUrl(url)) {
    headers.set('Authorization', `Bearer ${token}`)
  }

  let fetchBody: BodyInit | undefined
  if (formUrlEncoded) {
    headers.set('Content-Type', 'application/x-www-form-urlencoded')
    fetchBody = new URLSearchParams(formUrlEncoded).toString()
  } else if (body instanceof FormData) {
    fetchBody = body
  } else if (body !== undefined) {
    headers.set('Content-Type', 'application/json')
    fetchBody = JSON.stringify(body)
  }

  const res = await fetch(url, {
    ...init,
    headers,
    body: fetchBody,
    credentials: 'same-origin',
  })

  if (rawResponse) {
    if (!res.ok) {
      throw new ApiError(`请求失败 (${res.status})`, res.status)
    }
    return res as unknown as T
  }

  const contentType = res.headers.get('content-type') || ''
  let payload: unknown = null
  if (contentType.includes('application/json')) {
    payload = await res.json().catch(() => null)
  } else {
    const text = await res.text().catch(() => '')
    payload = text || null
  }

  if (res.status === 403) {
    const msg = extractErrorMessage(payload, '权限不足，无法执行该操作')
    if (!skipForbiddenToast) {
      const now = Date.now()
      if (now - lastForbiddenToastAt > 3000) {
        lastForbiddenToastAt = now
        toast.warning(msg)
      }
    }
    throw new ApiError(msg, 403, payload)
  }

  if (res.status === 401 && !isAuthExempt(path, skipAuthRedirect)) {
    if (!redirectingToLogin) {
      redirectingToLogin = true
      useAuthStore.getState().resetSession()
      if (typeof window !== 'undefined' && window.location.pathname !== '/login') {
        window.location.assign('/login')
      }
      setTimeout(() => {
        redirectingToLogin = false
      }, 1500)
    }
    throw new ApiError(extractErrorMessage(payload, '登录会话已过期'), 401, payload)
  }

  if (!res.ok) {
    const revMeta = parseRevisionMetaHeaders(res.headers)
    const obj = payload && typeof payload === 'object' ? (payload as Record<string, unknown>) : undefined
    const payloadRev =
      obj && (typeof obj.current_revision === 'string' || typeof obj.current_revision === 'number')
        ? String(obj.current_revision).trim() || undefined
        : undefined
    const payloadEtag = obj && typeof obj.etag === 'string' ? obj.etag.trim() || undefined : undefined
    const configRevision = revMeta.revision || payloadRev || revMeta.etag || payloadEtag
    const etag = revMeta.etag || payloadEtag
    throw new ApiError(extractErrorMessage(payload, `请求失败 (${res.status})`), res.status, payload, {
      configRevision,
      etag,
    })
  }

  if (payload && typeof payload === 'object') {
    const meta = parsePaginationMetaHeaders(res.headers)
    if (meta.total !== undefined || meta.pageLimit !== undefined || meta.maxOffset !== undefined) {
      attachResponsePaginationMeta(payload, meta)
    }
    const revMeta = parseRevisionMetaHeaders(res.headers)
    if (revMeta.revision !== undefined || revMeta.etag !== undefined) {
      attachResponseRevisionMeta(payload, revMeta)
    }
    const downloadErrors = parseDownloadErrorsHeader(res.headers)
    if (downloadErrors.length > 0) {
      attachResponseDownloadErrors(payload, downloadErrors)
    }
  }

  return payload as T
}

export const api = {
  get: <T = any>(path: string, params?: RequestOptions['params'], opts?: Omit<RequestOptions, 'params' | 'method'>) =>
    apiRequest<T>(path, { ...opts, method: 'GET', params }),
  post: <T = any>(path: string, body?: unknown, opts?: Omit<RequestOptions, 'body' | 'method'>) =>
    apiRequest<T>(path, { ...opts, method: 'POST', body }),
  put: <T = any>(path: string, body?: unknown, opts?: Omit<RequestOptions, 'body' | 'method'>) =>
    apiRequest<T>(path, { ...opts, method: 'PUT', body }),
  delete: <T = any>(path: string, opts?: Omit<RequestOptions, 'method'>) =>
    apiRequest<T>(path, { ...opts, method: 'DELETE' }),
  postForm: <T = any>(path: string, formUrlEncoded: Record<string, string>, opts?: Omit<RequestOptions, 'formUrlEncoded' | 'method'>) =>
    apiRequest<T>(path, { ...opts, method: 'POST', formUrlEncoded }),
}
