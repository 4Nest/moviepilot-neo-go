import React from 'react'
import ReactDOM from 'react-dom'
import * as ReactQuery from '@tanstack/react-query'
import {
  Activity,
  AlertTriangle,
  ArrowLeft,
  ArrowUpRight,
  Calendar,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Clock,
  Cloud,
  Copy,
  Download,
  Edit3,
  ExternalLink,
  Eye,
  File,
  Film,
  Filter,
  FlaskConical,
  Folder,
  Globe,
  HardDrive,
  Info,
  KeyRound,
  Lock,
  Pause,
  Play,
  Plus,
  Power,
  Puzzle,
  RefreshCw,
  RotateCcw,
  Save,
  ScrollText,
  Search,
  Send,
  Settings,
  Shield,
  ShieldAlert,
  ShieldCheck,
  Sparkles,
  Trash2,
  Upload,
  User,
  UserPlus,
  Users,
  Workflow,
  X,
  XCircle,
  Zap,
} from 'lucide-react'
import * as DesignSystem from '@/design-system'
import { api } from '@/lib/api/client'
import { createFetchSSE } from '@/lib/api/sse'
import { useAuthStore } from '@/stores/authStore'
import { useUIStore, type ThemeMode } from '@/stores/uiStore'
import { collectHostDesignTokens } from './designTokens'
import { observePanelViewport, panelViewportHeight } from './panelViewport'

export const pluginIconRegistry = {
  Activity,
  AlertTriangle,
  ArrowLeft,
  ArrowUpRight,
  Calendar,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Clock,
  Cloud,
  Copy,
  Download,
  Edit3,
  ExternalLink,
  Eye,
  File,
  Film,
  Filter,
  FlaskConical,
  Folder,
  Globe,
  HardDrive,
  Info,
  KeyRound,
  Lock,
  Pause,
  Play,
  Plus,
  Power,
  Puzzle,
  RefreshCw,
  RotateCcw,
  Save,
  ScrollText,
  Search,
  Send,
  Settings,
  Shield,
  ShieldAlert,
  ShieldCheck,
  Sparkles,
  Trash2,
  Upload,
  User,
  UserPlus,
  Users,
  Workflow,
  X,
  XCircle,
  Zap,
}

const LUCIDE_ICON_NAME_PATTERN = /^[A-Z][A-Za-z0-9]*$/
const LUCIDE_PASSTHROUGH_PROPS = new Set<string>([
  '__esModule',
  'default',
  'then',
  'toJSON',
  '$$typeof',
])

/**
 * 为插件 SDK 暴露的 lucide 图标表包裹轻量安全 Proxy 兜底：
 * - 已登记图标、Symbol、原型方法、模块互操作与特殊属性及非大写开头属性按原生行为透传；
 * - 未登记的大写开头 Lucide 图标名降级返回兜底图标（默认 Puzzle），且每图标名仅告警一次，
 *   避免插件因单个缺失图标触发 React error #130 整页崩溃。
 */
export function createPluginLucideProxy<T extends Record<string, unknown>>(
  registry: T,
  fallbackIcon: T[keyof T],
): T {
  const warnedMissingIcons = new Set<string>()
  return new Proxy(registry, {
    get(target, prop, receiver) {
      if (
        typeof prop !== 'string' ||
        prop in target ||
        LUCIDE_PASSTHROUGH_PROPS.has(prop) ||
        !LUCIDE_ICON_NAME_PATTERN.test(prop)
      ) {
        return Reflect.get(target, prop, receiver)
      }
      if (!warnedMissingIcons.has(prop)) {
        warnedMissingIcons.add(prop)
        console.warn(
          `[MPPluginSDK] 未登记的 Lucide 图标 "${prop}"，已降级为兜底图标 Puzzle，请补充至 pluginIconRegistry`,
        )
      }
      return fallbackIcon
    },
  })
}

export interface MPPluginSDK {
  version: string
  /** 标识宿主已原生支持按需去重挂载官方插件 ui/dist/style.css，供插件跳过老宿主内联样式兜底 */
  supportsPluginCss: boolean
  React: typeof React
  ReactDOM: typeof ReactDOM
  ReactQuery: typeof ReactQuery
  lucide: typeof pluginIconRegistry
  ui: typeof DesignSystem
  api: typeof api
  createFetchSSE: typeof createFetchSSE
  toast: typeof DesignSystem.toast
  openLogModal: (opts?: { scope?: string; traceId?: string; search?: string }) => void
}

export type PluginTrustLevel = 'official' | 'verified' | 'community'
export type PluginTheme = ThemeMode

export interface PluginToastApi {
  success: (title: string, description?: string) => void
  info: (title: string, description?: string) => void
  warning: (title: string, description?: string) => void
  error: (title: string, description?: string) => void
}

export interface PluginActionCallInit {
  method?: 'GET' | 'POST' | 'PUT' | 'DELETE' | string
  body?: unknown
  query?: Record<string, string | number | boolean | undefined>
  headers?: Record<string, string>
}

export type PluginDirectoryPickerScope = 'configured_roots'

export interface PluginPickDirectoryOptions {
  storage?: string
  initialPath?: string
  scope?: PluginDirectoryPickerScope | string
  title?: string
}

export type PluginPickDirectoryResult =
  | { cancelled: true }
  | { cancelled: false; storage: string; path: string }

/**
 * 阶段 D1 标准插件挂载上下文（Shadow DOM 的 mount(container, ctx) 与 community iframe postMessage 桥共用同一契约）。
 */
export interface PluginMountContext {
  pluginId: string
  trustLevel: PluginTrustLevel
  portalRoot: HTMLElement | null
  proxyBaseUrl: string
  /** 当前挂载宿主表面：插件详情页（page）或主仪表盘卡片（dashboard） */
  surface?: 'page' | 'dashboard'
  /** 当 surface === 'dashboard' 时标识当前注册的仪表盘组件 ID */
  widgetId?: string
  fetch: (input: string, init?: RequestInit) => Promise<Response>
  /** 受限的同插件动作调用器：严格限定在本插件 /api/v1/plugin/<id>/action/* 范围内（遵循 manifest.action_routes min_role 白名单，未声明默认 admin） */
  callAction: <T = unknown>(actionPath: string, init?: PluginActionCallInit) => Promise<T>
  signUrl: (path: string) => Promise<string>
  toast: PluginToastApi
  navigate: (to: string) => void
  readonly theme: PluginTheme
  getTheme: () => PluginTheme
  onThemeChange: (listener: (theme: PluginTheme) => void) => () => void
  /** 订阅宿主刷新信号（例如主仪表盘手动刷新或定时周期触发），返回取消订阅函数 */
  onRefresh: (listener: () => void) => () => void
  openLogModal: (opts?: { traceId?: string; search?: string }) => void
  /** 宿主渲染受限白名单（configured_roots）目录选择器（需插件已获授权 storage:read） */
  pickDirectory?: (opts?: PluginPickDirectoryOptions) => Promise<PluginPickDirectoryResult>
}

export const MP_PLUGIN_BRIDGE_CHANNEL = 'mp-plugin-bridge'
export const MP_PLUGIN_BRIDGE_LEGACY_VERSION = 1
export const MP_PLUGIN_BRIDGE_VERSION = 2
export const MP_PLUGIN_BRIDGE_NONCE_PARAM = 'mp_bridge_nonce'

export type PluginBridgeDiagnosticCode =
  | 'legacy_v1'
  | 'missing_nonce'
  | 'invalid_nonce'
  | 'handshake_timeout'

export interface PluginBridgeDiagnostic {
  code: PluginBridgeDiagnosticCode
  message: string
  generation: number
  receivedVersion?: unknown
  messageType?: string
}

export type PluginBridgeMethod =
  | 'fetch'
  | 'callAction'
  | 'signUrl'
  | 'toast'
  | 'navigate'
  | 'getTheme'
  | 'getTokens'
  | 'openLogModal'
  | 'pickDirectory'

export interface PluginBridgeRequestMessage {
  channel: typeof MP_PLUGIN_BRIDGE_CHANNEL
  version?: number
  type: 'request'
  id: string
  method: PluginBridgeMethod
  payload?: Record<string, unknown>
  nonce?: string
}

export interface PluginBridgeResponseMessage {
  channel: typeof MP_PLUGIN_BRIDGE_CHANNEL
  version: number
  type: 'response'
  id: string
  ok: boolean
  data?: unknown
  error?: string
}

export interface PluginBridgeResizeMessage {
  channel: typeof MP_PLUGIN_BRIDGE_CHANNEL
  version?: number
  type: 'resize'
  height: number
  nonce?: string
}

export interface PluginBridgeReadyMessage {
  channel: typeof MP_PLUGIN_BRIDGE_CHANNEL
  version?: number
  type: 'ready'
  nonce?: string
}

export interface PluginBridgeUnloadMessage {
  channel: typeof MP_PLUGIN_BRIDGE_CHANNEL
  version?: number
  type: 'unload'
  nonce?: string
}

export interface PluginBridgeThemeMessage {
  channel: typeof MP_PLUGIN_BRIDGE_CHANNEL
  version: number
  type: 'theme'
  theme: PluginTheme
  colorScheme: PluginTheme
  tokens: Record<string, string>
}

export interface PluginBridgeRefreshMessage {
  channel: typeof MP_PLUGIN_BRIDGE_CHANNEL
  version: number
  type: 'refresh'
  widgetId?: string
}

export interface SerializedBridgeFetchResponse {
  status: number
  statusText: string
  ok: boolean
  headers: Record<string, string>
  body: string
  bodyEncoding: 'text' | 'base64'
}

declare global {
  interface Window {
    __MP_PLUGIN_SDK__?: MPPluginSDK
    MoviePilotAPI?: typeof api
  }
}

/**
 * Host Singleton Bridge：保留给 official 官方插件旧 React 直挂协议使用，保持 100% 向下兼容。
 */
export function initHostPluginSDK(): MPPluginSDK {
  if (typeof window === 'undefined') {
    return buildSDK()
  }
  if (!window.__MP_PLUGIN_SDK__) {
    window.__MP_PLUGIN_SDK__ = buildSDK()
  }
  if (!window.MoviePilotAPI) {
    window.MoviePilotAPI = api
  }
  return window.__MP_PLUGIN_SDK__
}

function buildSDK(): MPPluginSDK {
  return {
    version: '2.0.0',
    supportsPluginCss: true,
    React,
    ReactDOM,
    ReactQuery,
    lucide: createPluginLucideProxy(pluginIconRegistry, Puzzle),
    ui: DesignSystem,
    api,
    createFetchSSE,
    toast: DesignSystem.toast,
    openLogModal: opts => useUIStore.getState().openLogModal(opts),
  }
}

export function getPluginProxyBaseUrl(pluginId: string): string {
  return `/api/v1/plugin/proxy/${encodeURIComponent(pluginId)}`
}

const ENCODED_TRAVERSAL_PATTERN = /%(?:2e|2f|5c|00|23)/i
const CONTROL_CHAR_PATTERN = /[\x00-\x1f\x7f]/
const URL_SCHEME_PATTERN = /^[a-zA-Z][a-zA-Z0-9+.-]*:/

function assertSafePluginId(pluginId: string): string {
  const clean = (pluginId || '').trim()
  if (
    !clean ||
    clean === '.' ||
    clean === '..' ||
    clean.includes('/') ||
    clean.includes('\\') ||
    clean.includes('?') ||
    clean.includes('#') ||
    CONTROL_CHAR_PATTERN.test(clean)
  ) {
    throw new Error('插件标识非法，无法构造插件请求路径')
  }
  return clean
}

function splitPathAndQuery(raw: string): { pathPart: string; queryPart: string } {
  const qIdx = raw.indexOf('?')
  if (qIdx < 0) {
    return { pathPart: raw, queryPart: '' }
  }
  return {
    pathPart: raw.slice(0, qIdx),
    queryPart: raw.slice(qIdx),
  }
}

function assertNoPathTraversal(pathPart: string, rawForError: string): void {
  if (ENCODED_TRAVERSAL_PATTERN.test(pathPart)) {
    throw new Error(`插件请求越界：禁止编码路径穿越或分隔符 (${rawForError})`)
  }
  for (const seg of pathPart.split('/')) {
    if (seg === '.' || seg === '..') {
      throw new Error(`插件请求越界：禁止路径穿越段 (${rawForError})`)
    }
  }
  try {
    const decoded = decodeURIComponent(pathPart)
    if (
      decoded.includes('\\') ||
      decoded.includes('?') ||
      decoded.includes('#') ||
      CONTROL_CHAR_PATTERN.test(decoded)
    ) {
      throw new Error(`插件请求越界：路径包含非法字符 (${rawForError})`)
    }
    for (const seg of decoded.split('/')) {
      if (seg === '.' || seg === '..') {
        throw new Error(`插件请求越界：路径解码后包含穿越段 (${rawForError})`)
      }
    }
  } catch (err) {
    if (err instanceof Error && err.message.startsWith('插件请求越界')) {
      throw err
    }
    throw new Error(`插件请求越界：无效的 URL 编码路径 (${rawForError})`)
  }
}

function matchPluginNamespacePrefix(pathPart: string, prefixes: string[]): string | null {
  for (const prefix of prefixes) {
    if (pathPart === prefix) return ''
    if (pathPart.startsWith(`${prefix}/`)) {
      return pathPart.slice(prefix.length)
    }
  }
  return null
}

/**
 * 将插件发起的相对路径或完整 proxy 路径严格约束在本插件 /api/v1/plugin/proxy/<id> 范围内。
 * 拒绝任何外站 URL、跨插件路径、编码穿越、hash 绕过或 .. 路径穿越。
 */
export function resolveScopedProxyUrl(pluginId: string, input: string): string {
  const cleanPluginId = assertSafePluginId(pluginId)
  const trimmed = (input || '').trim()
  if (!trimmed) {
    throw new Error('插件请求路径不能为空')
  }
  if (
    URL_SCHEME_PATTERN.test(trimmed) ||
    trimmed.startsWith('//') ||
    trimmed.includes('\\') ||
    trimmed.includes('#') ||
    CONTROL_CHAR_PATTERN.test(trimmed)
  ) {
    throw new Error(`插件请求越界：禁止访问外部或非代理地址 (${trimmed})`)
  }

  const { pathPart, queryPart } = splitPathAndQuery(trimmed)
  assertNoPathTraversal(pathPart, trimmed)

  const proxyBase = getPluginProxyBaseUrl(cleanPluginId)
  const rawProxyBase = `/api/v1/plugin/proxy/${cleanPluginId}`

  let candidate: string
  const matchedSuffix = matchPluginNamespacePrefix(pathPart, [proxyBase, rawProxyBase])
  if (matchedSuffix !== null) {
    candidate = `${proxyBase}${matchedSuffix}${queryPart}`
  } else if (/^\/api\//i.test(pathPart)) {
    throw new Error(`插件请求越界：仅允许访问本插件代理前缀 ${proxyBase}`)
  } else {
    const rel = pathPart.replace(/^\/+/, '')
    candidate = rel ? `${proxyBase}/${rel}${queryPart}` : `${proxyBase}${queryPart}`
  }

  const parsed = new URL(candidate, 'http://mp-plugin-scope.invalid')
  if (parsed.origin !== 'http://mp-plugin-scope.invalid') {
    throw new Error('插件请求越界：非法目标源')
  }
  if (parsed.hash) {
    throw new Error('插件请求越界：禁止包含 URL Fragment')
  }
  if (parsed.pathname !== proxyBase && !parsed.pathname.startsWith(`${proxyBase}/`)) {
    throw new Error(`插件请求越界：路径规范化后逃逸出代理前缀 ${proxyBase}`)
  }

  return `${parsed.pathname}${parsed.search}`
}

/**
 * 将声明式 JSON UI Schema 中的 data_action / submit_action / actions[].action 严格收敛至当前 pluginId 命名空间：
 * - 允许相对动作路径（如 config/get、/config?format=schema）-> plugin/<id>/action/<rel>
 * - 允许显式本插件动作路径 /api/v1/plugin/<id>/action/<rel> -> plugin/<id>/action/<rel>
 * - 允许显式本插件代理路径 /api/v1/plugin/proxy/<id>/<rel> -> /api/v1/plugin/proxy/<id>/<rel>
 * - 严格拒绝任意宿主 /api/*、跨插件路径、协议 URL、// 协议相对 URL、# hash、编码穿越及 _internal/_proxy 内部端点。
 */
export function resolveDeclarativeActionUrl(pluginId: string, actionPath: string): string {
  const cleanPluginId = assertSafePluginId(pluginId)
  const trimmed = (actionPath || '').trim()
  if (!trimmed) {
    throw new Error('插件动作路径不能为空')
  }
  if (
    URL_SCHEME_PATTERN.test(trimmed) ||
    trimmed.startsWith('//') ||
    trimmed.includes('\\') ||
    trimmed.includes('#') ||
    CONTROL_CHAR_PATTERN.test(trimmed)
  ) {
    throw new Error(`插件动作越界：禁止访问外部或非法地址 (${trimmed})`)
  }

  const { pathPart, queryPart } = splitPathAndQuery(trimmed)
  assertNoPathTraversal(pathPart, trimmed)

  const encodedId = encodeURIComponent(cleanPluginId)
  const proxyBase = getPluginProxyBaseUrl(cleanPluginId)
  const rawProxyBase = `/api/v1/plugin/proxy/${cleanPluginId}`
  const actionBase = `/api/v1/plugin/${encodedId}/action`
  const rawActionBase = `/api/v1/plugin/${cleanPluginId}/action`

  // 显式 /api/* 路径仅放行当前插件自身的 proxy 或 action 命名空间，绝不允许直通宿主 API
  if (/^\/api\//i.test(pathPart)) {
    if (matchPluginNamespacePrefix(pathPart, [proxyBase, rawProxyBase]) !== null) {
      return resolveScopedProxyUrl(cleanPluginId, trimmed)
    }
    const actionSuffix = matchPluginNamespacePrefix(pathPart, [actionBase, rawActionBase])
    if (actionSuffix === null) {
      throw new Error(`插件动作越界：禁止访问当前插件命名空间之外的宿主接口 (${trimmed})`)
    }
    const rel = actionSuffix.replace(/^\/+/, '')
    if (!rel) {
      throw new Error('插件动作越界：缺少具体动作子路径')
    }
    return buildScopedActionRelativePath(encodedId, rel, queryPart, trimmed)
  }

  const rel = pathPart.replace(/^\/+/, '')
  if (!rel) {
    throw new Error('插件动作越界：动作路径不能为空')
  }
  return buildScopedActionRelativePath(encodedId, rel, queryPart, trimmed)
}

function buildScopedActionRelativePath(
  encodedId: string,
  relPath: string,
  queryPart: string,
  rawForError: string,
): string {
  const expectedPrefix = `/api/v1/plugin/${encodedId}/action/`
  const parsed = new URL(`${expectedPrefix}${relPath}${queryPart}`, 'http://mp-plugin-scope.invalid')
  if (parsed.origin !== 'http://mp-plugin-scope.invalid' || parsed.hash) {
    throw new Error(`插件动作越界：非法动作路径 (${rawForError})`)
  }
  if (!parsed.pathname.startsWith(expectedPrefix)) {
    throw new Error(`插件动作越界：路径规范化后逃逸出插件动作命名空间 (${rawForError})`)
  }
  const normalizedRel = parsed.pathname.slice(expectedPrefix.length)
  if (!normalizedRel) {
    throw new Error(`插件动作越界：缺少有效动作子路径 (${rawForError})`)
  }
  const firstSeg = normalizedRel.split('/')[0].toLowerCase()
  if (firstSeg === '_internal' || firstSeg === '_proxy') {
    throw new Error(`插件动作越界：禁止访问插件内部端点 (${rawForError})`)
  }
  return `plugin/${encodedId}/action/${normalizedRel}${parsed.search}`
}

const MUTATING_HTTP_METHODS = new Set(['POST', 'PUT', 'PATCH', 'DELETE'])

/**
 * 判断 HTTP 方法是否为会改变后端状态的写请求。
 */
export function isPluginMutatingMethod(method?: string): boolean {
  return MUTATING_HTTP_METHODS.has((method || 'GET').trim().toUpperCase())
}

/**
 * 包装宿主 api 客户端，仅在插件写请求（POST/PUT/DELETE/postForm）成功后触发宿主状态刷新。
 */
export function createScopedPluginSdkApi(baseApi: typeof api, onMutated?: () => void): typeof api {
  return {
    get: (...args) => baseApi.get(...args),
    post: async (...args) => {
      const res = await baseApi.post(...args)
      onMutated?.()
      return res
    },
    put: async (...args) => {
      const res = await baseApi.put(...args)
      onMutated?.()
      return res
    },
    delete: async (...args) => {
      const res = await baseApi.delete(...args)
      onMutated?.()
      return res
    },
    postForm: async (...args) => {
      const res = await baseApi.postForm(...args)
      onMutated?.()
      return res
    },
  }
}

/**
 * 构造限定在 /api/v1/plugin/proxy/<id> 前缀内的受限 fetch。
 * 自动附带当前宿主会话令牌，并清除插件试图伪造的 X-MP-* 头。
 */
export function createScopedPluginFetch(
  pluginId: string,
  opts: { onMutated?: () => void } = {},
): (input: string, init?: RequestInit) => Promise<Response> {
  return async (input: string, init?: RequestInit) => {
    const scopedUrl = resolveScopedProxyUrl(pluginId, input)
    const method = (init?.method || 'GET').toUpperCase()
    const headers = new Headers(init?.headers)
    // 防御性清洗插件侧伪造的宿主身份头
    for (const key of Array.from(headers.keys())) {
      if (key.toLowerCase().startsWith('x-mp-')) {
        headers.delete(key)
      }
    }
    const token = useAuthStore.getState().token
    if (token) {
      headers.set('Authorization', `Bearer ${token}`)
    }
    const res = await fetch(scopedUrl, {
      ...init,
      headers,
      credentials: 'same-origin',
    })
    if (res.ok && isPluginMutatingMethod(method)) {
      opts.onMutated?.()
    }
    return res
  }
}

/**
 * 调用宿主 POST /api/v1/plugin/proxy-sign 签发 60s 短时代理访问 URL（用于 <img>、文件下载等无法附带 Bearer 头的场景）。
 */
export async function requestPluginProxySign(pluginId: string, rawPath: string): Promise<string> {
  const scopedUrl = resolveScopedProxyUrl(pluginId, rawPath)
  const proxyBase = getPluginProxyBaseUrl(pluginId)
  const relWithQuery = scopedUrl.slice(proxyBase.length).replace(/^\/+/, '')

  const res = await api.post<Record<string, unknown>>('plugin/proxy-sign', {
    plugin_id: pluginId,
    path: relWithQuery,
  })
  const payload = (res && typeof res === 'object' && 'data' in res && res.data && typeof res.data === 'object'
    ? (res.data as Record<string, unknown>)
    : res) as Record<string, unknown> | null

  if (payload && typeof payload.url === 'string' && payload.url.trim()) {
    return payload.url.trim()
  }
  if (payload && typeof payload.signed_url === 'string' && payload.signed_url.trim()) {
    return payload.signed_url.trim()
  }
  if (payload && typeof payload.sig === 'string' && payload.sig.trim()) {
    const sep = scopedUrl.includes('?') ? '&' : '?'
    return `${scopedUrl}${sep}sig=${encodeURIComponent(payload.sig.trim())}`
  }
  throw new Error('宿主未返回有效的代理签名 URL')
}

function safeNavigate(to: string, routerNavigate?: (path: string) => void) {
  const target = (to || '').trim()
  if (!target.startsWith('/') || target.startsWith('//')) {
    throw new Error('插件仅允许跳转到站内相对路径')
  }
  if (routerNavigate) {
    routerNavigate(target)
    return
  }
  if (typeof window !== 'undefined') {
    window.history.pushState({}, '', target)
    window.dispatchEvent(new PopStateEvent('popstate'))
  }
}

export interface ManagedPluginMountContext {
  ctx: PluginMountContext
  emitRefresh: () => void
  dispose: () => void
}

// 严格限定插件调用同插件动作（/api/v1/plugin/<id>/action/*）允许透传的请求头白名单，
// 防止插件伪造 X-API-KEY、Authorization、X-MP-*、X-Forwarded-*、X-Real-IP 等敏感头。
const ALLOWED_PLUGIN_ACTION_REQUEST_HEADERS = new Set([
  'if-match',
  'x-config-revision',
  'if-none-match',
  'accept',
  'content-type',
])

/**
 * 构建受限的同插件动作调用器，严格收敛到 /api/v1/plugin/<id>/action/*。
 */
export function createScopedPluginActionCaller(
  pluginId: string,
  opts: { onMutated?: () => void } = {},
): <T = unknown>(actionPath: string, init?: PluginActionCallInit) => Promise<T> {
  return async <T = unknown>(actionPath: string, init?: PluginActionCallInit): Promise<T> => {
    const scopedPath = resolveDeclarativeActionUrl(pluginId, actionPath)
    const method = (init?.method || 'GET').toUpperCase()
    const cleanParams: Record<string, string | number | boolean | undefined> | undefined = init?.query
    let cleanHeaders: Record<string, string> | undefined
    if (init?.headers) {
      for (const [k, v] of Object.entries(init.headers)) {
        const lower = k.trim().toLowerCase()
        if (!ALLOWED_PLUGIN_ACTION_REQUEST_HEADERS.has(lower)) {
          continue
        }
        if (typeof v === 'string' && v.trim() && !CONTROL_CHAR_PATTERN.test(v)) {
          if (!cleanHeaders) cleanHeaders = {}
          cleanHeaders[k.trim()] = v.trim()
        }
      }
    }
    let res: T
    if (method === 'GET') {
      res = cleanHeaders
        ? await api.get<T>(scopedPath, cleanParams, { headers: cleanHeaders })
        : await api.get<T>(scopedPath, cleanParams)
    } else if (method === 'DELETE') {
      res =
        cleanParams || cleanHeaders
          ? await api.delete<T>(scopedPath, {
              ...(cleanParams ? { params: cleanParams } : {}),
              ...(cleanHeaders ? { headers: cleanHeaders } : {}),
            })
          : await api.delete<T>(scopedPath)
    } else if (method === 'PUT') {
      res = cleanHeaders
        ? await api.put<T>(scopedPath, init?.body, { headers: cleanHeaders })
        : await api.put<T>(scopedPath, init?.body)
    } else if (method === 'POST') {
      res = cleanHeaders
        ? await api.post<T>(scopedPath, init?.body, { headers: cleanHeaders })
        : await api.post<T>(scopedPath, init?.body)
    } else {
      throw new Error(`不支持的插件动作 HTTP 方法: ${method}`)
    }
    if (isPluginMutatingMethod(method)) {
      opts.onMutated?.()
    }
    return res
  }
}

/**
 * 构建阶段 D1 的标准插件上下文对象（支持 Shadow DOM 与 iframe postMessage 桥）。
 */
export function createPluginMountContext(opts: {
  pluginId: string
  trustLevel: PluginTrustLevel
  portalRoot: HTMLElement | null
  surface?: 'page' | 'dashboard'
  widgetId?: string
  navigate?: (to: string) => void
  onMutated?: () => void
  pickDirectory?: (opts?: PluginPickDirectoryOptions) => Promise<PluginPickDirectoryResult>
}): ManagedPluginMountContext {
  const {
    pluginId,
    trustLevel,
    portalRoot,
    surface = 'page',
    widgetId,
    navigate: routerNavigate,
    onMutated,
    pickDirectory,
  } = opts
  const proxyBaseUrl = getPluginProxyBaseUrl(pluginId)
  const scopedFetch = createScopedPluginFetch(pluginId, { onMutated })
  const scopedCallAction = createScopedPluginActionCaller(pluginId, { onMutated })
  const unsubscribers = new Set<() => void>()
  const refreshListeners = new Set<() => void>()

  const ctx: PluginMountContext = {
    pluginId,
    trustLevel,
    portalRoot,
    proxyBaseUrl,
    surface,
    widgetId,
    fetch: scopedFetch,
    callAction: scopedCallAction,
    signUrl: (path: string) => requestPluginProxySign(pluginId, path),
    toast: {
      success: (title, description) => DesignSystem.toast.success(title, description),
      info: (title, description) => DesignSystem.toast.info(title, description),
      warning: (title, description) => DesignSystem.toast.warning(title, description),
      error: (title, description) => DesignSystem.toast.error(title, description),
    },
    navigate: (to: string) => safeNavigate(to, routerNavigate),
    get theme(): PluginTheme {
      return useUIStore.getState().theme
    },
    getTheme: () => useUIStore.getState().theme,
    onThemeChange: listener => {
      let lastTheme = useUIStore.getState().theme
      const unsub = useUIStore.subscribe(state => {
        if (state.theme !== lastTheme) {
          lastTheme = state.theme
          listener(state.theme)
        }
      })
      const wrapped = () => {
        unsub()
        unsubscribers.delete(wrapped)
      }
      unsubscribers.add(wrapped)
      return wrapped
    },
    onRefresh: listener => {
      refreshListeners.add(listener)
      const wrapped = () => {
        refreshListeners.delete(listener)
        unsubscribers.delete(wrapped)
      }
      unsubscribers.add(wrapped)
      return wrapped
    },
    openLogModal: logOpts => {
      useUIStore.getState().openLogModal({
        scope: `plugin:${pluginId}`,
        traceId: logOpts?.traceId,
        search: logOpts?.search,
      })
    },
    ...(pickDirectory ? { pickDirectory } : {}),
  }

  return {
    ctx,
    emitRefresh: () => {
      for (const listener of Array.from(refreshListeners)) {
        try {
          listener()
        } catch {
          // 隔离单个监听器异常，避免影响宿主刷新流程
        }
      }
    },
    dispose: () => {
      for (const unsub of Array.from(unsubscribers)) {
        unsub()
      }
      unsubscribers.clear()
      refreshListeners.clear()
    },
  }
}

function decodeBase64ToBytes(b64: string): Uint8Array {
  const bin = atob(b64)
  const out = new Uint8Array(bin.length)
  for (let i = 0; i < bin.length; i += 1) {
    out[i] = bin.charCodeAt(i)
  }
  return out
}

function encodeBytesToBase64(bytes: Uint8Array): string {
  let bin = ''
  const chunk = 0x8000
  for (let i = 0; i < bytes.length; i += chunk) {
    bin += String.fromCharCode(...bytes.subarray(i, i + chunk))
  }
  return btoa(bin)
}

function isTextualContentType(contentType: string): boolean {
  const lower = contentType.toLowerCase()
  return (
    !lower ||
    lower.startsWith('text/') ||
    lower.includes('application/json') ||
    lower.includes('application/xml') ||
    lower.includes('application/javascript') ||
    lower.includes('+json') ||
    lower.includes('+xml')
  )
}

function clampIframeHeight(height: number): number {
  return Math.max(200, Math.min(4096, Math.ceil(height)))
}

/**
 * 为社区沙箱 iframe 生成不可预测的 per-document 随机握手凭据（128-bit hex）。
 */
export function generateCommunityBridgeNonce(): string {
  const cryptoApi = typeof globalThis !== 'undefined' ? globalThis.crypto : undefined
  if (cryptoApi && typeof cryptoApi.getRandomValues === 'function') {
    const bytes = new Uint8Array(16)
    cryptoApi.getRandomValues(bytes)
    let out = ''
    for (let i = 0; i < bytes.length; i += 1) {
      out += bytes[i].toString(16).padStart(2, '0')
    }
    return out
  }
  if (cryptoApi && typeof cryptoApi.randomUUID === 'function') {
    return cryptoApi.randomUUID().replace(/-/g, '')
  }
  throw new Error('当前运行环境缺少安全随机数生成器，无法创建社区沙箱桥接凭据')
}

/**
 * 从 URL 或 hash fragment 中提取 mp_bridge_nonce 参数。
 */
export function extractBridgeNonceFromUrl(rawUrl: string | null | undefined): string | null {
  if (!rawUrl || typeof rawUrl !== 'string') return null
  const hashIdx = rawUrl.indexOf('#')
  if (hashIdx < 0) return null
  const fragment = rawUrl.slice(hashIdx + 1)
  if (!fragment) return null
  const match = /(?:^|&)mp_bridge_nonce=([^&]+)/.exec(fragment)
  if (!match || !match[1]) return null
  try {
    const decoded = decodeURIComponent(match[1]).trim()
    return decoded || null
  } catch {
    return null
  }
}

/**
 * 将 per-document 随机 nonce 附加到 iframe URL 的 hash fragment。
 * fragment 不会随 HTTP 请求或 Referer 外发，302 跳转时自动保留，且跨文档导航至外部页面后自然失效。
 */
export function appendBridgeNonceToIframeSrc(src: string, nonce: string): string {
  const cleanNonce = encodeURIComponent(nonce.trim())
  const param = `${MP_PLUGIN_BRIDGE_NONCE_PARAM}=${cleanNonce}`
  const hashIdx = src.indexOf('#')
  if (hashIdx < 0) {
    return `${src}#${param}`
  }
  const base = src.slice(0, hashIdx)
  const rawHash = src.slice(hashIdx + 1)
  if (!rawHash) {
    return `${base}#${param}`
  }
  const replaced = rawHash.replace(/(^|&)mp_bridge_nonce=[^&]*/, `$1${param}`)
  if (replaced !== rawHash) {
    return `${base}#${replaced}`
  }
  return `${base}#${rawHash}&${param}`
}

function timingSafeEqualString(a: string, b: string): boolean {
  if (a.length !== b.length) {
    return false
  }
  let diff = 0
  for (let i = 0; i < a.length; i += 1) {
    diff |= a.charCodeAt(i) ^ b.charCodeAt(i)
  }
  return diff === 0
}

function isAllowedSandboxOrigin(origin: string): boolean {
  // 真实浏览器中无 allow-same-origin 的 sandbox iframe 的 origin 恒为字面量 "null"；
  // 单元测试中合成的 MessageEvent 未显式传入 origin 时默认为 ""；
  // 任何具名源（如 "https://attacker.example"）均予以拒绝。
  return origin === 'null' || origin === ''
}

export interface AttachCommunityIframeBridgeOptions {
  /** 宿主为本次授权文档生成的不可预测随机握手凭据；缺省时尝试从 iframe.src 提取或自动生成 */
  nonce?: string
  onReady?: () => void
  onResize?: (height: number) => void
  onRevoked?: (reason: 'navigation' | 'unload' | 'dispose') => void
  /** 协议版本不兼容或握手凭据异常时的限频结构化诊断回调（按文档代际 + 错误类型去重） */
  onDiagnostic?: (diagnostic: PluginBridgeDiagnostic) => void
}

/**
 * 为 community 级沙箱 iframe 挂载 postMessage 受限能力桥（Bridge v2）。
 * 严格绑定协议版本（version === 2）、文档代际（generation）、活跃 source WindowProxy、per-document 随机 nonce 与可选 MessageChannel 专属端口：
 * - 宿主绝不降级接受旧版 v1 请求；收到 version === 1、缺失 nonce 或 nonce 不匹配消息时严格拒绝，按文档代际/错误类型限频输出 console.warn（绝不打印任何 nonce 原值）并通知 onDiagnostic；
 * - 受信任文档必须先使用 version === 2 与匹配的 nonce 完成 ready 握手，才允许调用 fetch/signUrl 等桥接方法；
 * - 若客户端在 ready 握手中转交 MessagePort，则后续所有双向通信物理隔离至该专属端口，不再经由 WindowProxy postMessage('*', ...)；
 * - 宿主绝不在任何出站消息（response/theme/refresh）中回传入站认证 nonce；
 * - 一旦检测到非宿主授权的文档导航（二次 load）、文档卸载（unload）或宿主重挂载/清理，
 *   立即递增 generation、关闭专属 MessagePort 并永久作废旧会话与凭据，静默丢弃所有在途 pending 响应，拒绝外部文档的任何请求与伪造握手。
 */
export function attachCommunityIframeBridge(
  iframe: HTMLIFrameElement,
  ctx: PluginMountContext,
  options: AttachCommunityIframeBridgeOptions = {},
): () => void {
  const initialNonce =
    (typeof options.nonce === 'string' && options.nonce.trim()) ||
    extractBridgeNonceFromUrl(iframe.getAttribute('src')) ||
    generateCommunityBridgeNonce()

  let generation = 1
  let expectedNonce: string | null = initialNonce
  let handshakeCompleted = false
  let boundSource: Window | null = null
  let boundPort: MessagePort | null = null
  let initialLoadObserved = false
  let revoked = false
  let disposed = false
  const reportedDiagnostics = new Set<string>()

  const reportDiagnostic = (
    code: Exclude<PluginBridgeDiagnosticCode, 'handshake_timeout'>,
    message: string,
    receivedVersion?: unknown,
    messageType?: string,
  ) => {
    const dedupeKey = `${generation}:${code}`
    if (reportedDiagnostics.has(dedupeKey)) {
      return
    }
    reportedDiagnostics.add(dedupeKey)
    // 安全硬约束：告警日志严禁包含任何 expectedNonce 或客户端传入的 nonce 原值
    console.warn(`[PluginBridge] ${message}`)
    options.onDiagnostic?.({
      code,
      message,
      generation,
      receivedVersion,
      messageType,
    })
  }

  const closeBoundPort = () => {
    const portToClose = boundPort
    boundPort = null
    if (!portToClose) {
      return
    }
    try {
      portToClose.onmessage = null
      portToClose.close()
    } catch {
      // 端口已关闭时忽略
    }
  }

  const invalidateSession = (reason: 'navigation' | 'unload' | 'dispose') => {
    const firstRevoke = !revoked
    generation += 1
    revoked = true
    handshakeCompleted = false
    expectedNonce = null
    boundSource = null
    closeBoundPort()
    if (firstRevoke) {
      options.onRevoked?.(reason)
    }
  }

  type SessionSnapshot = {
    generation: number
    nonce: string
    source: Window
    port: MessagePort | null
  }

  const isActiveSession = (snapshot?: SessionSnapshot): boolean => {
    if (disposed || revoked || !handshakeCompleted || !expectedNonce || !boundSource) {
      return false
    }
    const currentWin = iframe.contentWindow
    if (!currentWin || currentWin !== boundSource) {
      return false
    }
    if (!snapshot) {
      return true
    }
    return (
      snapshot.generation === generation &&
      snapshot.source === currentWin &&
      snapshot.port === boundPort &&
      timingSafeEqualString(snapshot.nonce, expectedNonce)
    )
  }

  const postToIframe = (
    msg: PluginBridgeResponseMessage | PluginBridgeThemeMessage | PluginBridgeRefreshMessage,
    snapshot?: SessionSnapshot,
  ) => {
    if (!isActiveSession(snapshot) || !boundSource) {
      return
    }
    try {
      // 安全硬约束：绝不在宿主出站消息中回传入站认证 nonce；
      // 若已建立专属 MessagePort，所有出站响应/主题/刷新严格物理隔离于该端口，不走 WindowProxy postMessage(..., '*')
      if (boundPort) {
        boundPort.postMessage(msg)
        return
      }
      boundSource.postMessage(msg, '*')
    } catch {
      // iframe 或端口已被移除/关闭时忽略
    }
  }

  const panelTokens = (theme: PluginTheme) => ({
    ...collectHostDesignTokens(theme),
    '--mp-panel-available-height': panelViewportHeight(iframe) + 'px',
  })
  const pushTheme = (theme: PluginTheme) => {
    postToIframe({
      channel: MP_PLUGIN_BRIDGE_CHANNEL,
      version: MP_PLUGIN_BRIDGE_VERSION,
      type: 'theme',
      theme,
      colorScheme: theme,
      tokens: panelTokens(theme),
    })
  }

  const stopViewport = observePanelViewport(iframe, () => pushTheme(ctx.getTheme()))
  const unsubTheme = ctx.onThemeChange(pushTheme)
  const unsubRefresh = ctx.onRefresh(() => {
    postToIframe({
      channel: MP_PLUGIN_BRIDGE_CHANNEL,
      version: MP_PLUGIN_BRIDGE_VERSION,
      type: 'refresh',
      widgetId: ctx.widgetId,
    })
  })
  let lastTheme = useUIStore.getState().theme
  let lastAccent = useUIStore.getState().accentColor
  const unsubAccent = useUIStore.subscribe(state => {
    const accentChanged = state.accentColor !== lastAccent
    const themeChanged = state.theme !== lastTheme
    lastAccent = state.accentColor
    lastTheme = state.theme
    if (accentChanged && !themeChanged) {
      pushTheme(ctx.getTheme())
    }
  })

  const isUsableMessagePort = (candidate: unknown): candidate is MessagePort =>
    Boolean(
      candidate &&
        typeof candidate === 'object' &&
        typeof (candidate as MessagePort).postMessage === 'function' &&
        typeof (candidate as MessagePort).close === 'function',
    )

  const handlePortMessage = (event: MessageEvent) => {
    if (!boundPort || event.target !== boundPort) {
      return
    }
    const currentWin = iframe.contentWindow
    if (!currentWin || currentWin !== boundSource) {
      return
    }
    void dispatchIncomingMessage(event.data, currentWin, true, null)
  }

  const dispatchIncomingMessage = async (
    raw: unknown,
    currentWin: Window,
    fromPort: boolean,
    transferredPort: MessagePort | null,
  ) => {
    if (disposed || revoked || !expectedNonce) {
      return
    }
    if (!raw || typeof raw !== 'object' || (raw as { channel?: unknown }).channel !== MP_PLUGIN_BRIDGE_CHANNEL) {
      return
    }

    const msg = raw as
      | PluginBridgeRequestMessage
      | PluginBridgeResizeMessage
      | PluginBridgeReadyMessage
      | PluginBridgeUnloadMessage

    const receivedVersion = (msg as { version?: unknown }).version
    const messageType = typeof msg.type === 'string' ? msg.type : undefined

    // 协议版本硬门禁：仅接受 Bridge v2，绝不降级执行 v1 或未知版本消息
    if (receivedVersion !== MP_PLUGIN_BRIDGE_VERSION) {
      if (receivedVersion === MP_PLUGIN_BRIDGE_LEGACY_VERSION || receivedVersion === undefined) {
        reportDiagnostic(
          'legacy_v1',
          `插件 ${ctx.pluginId} 使用旧版 Bridge v1 协议（当前宿主强制要求 Bridge v2），已拒绝执行，请升级插件。`,
          receivedVersion,
          messageType,
        )
      } else {
        const dedupeKey = `${generation}:unsupported_version:${String(receivedVersion)}`
        if (!reportedDiagnostics.has(dedupeKey)) {
          reportedDiagnostics.add(dedupeKey)
          console.warn(
            `[PluginBridge] 插件 ${ctx.pluginId} 发送了不支持的 Bridge 协议版本（收到 ${String(receivedVersion)}，期望 ${MP_PLUGIN_BRIDGE_VERSION}），已拒绝执行。`,
          )
        }
      }
      return
    }

    // 握手凭据硬门禁：v2 消息必须携带合法且常量时间比对一致的 per-document nonce
    if (typeof msg.nonce !== 'string' || !msg.nonce.trim()) {
      reportDiagnostic(
        'missing_nonce',
        `插件 ${ctx.pluginId} 的 Bridge v2 消息缺少握手凭据，已拒绝执行，请升级或检查插件桥接实现。`,
        receivedVersion,
        messageType,
      )
      return
    }

    if (!timingSafeEqualString(msg.nonce, expectedNonce)) {
      reportDiagnostic(
        'invalid_nonce',
        `插件 ${ctx.pluginId} 的 Bridge v2 握手凭据校验失败，已拒绝执行。`,
        receivedVersion,
        messageType,
      )
      return
    }

    if (msg.type === 'unload') {
      invalidateSession('unload')
      return
    }

    if (msg.type === 'ready') {
      if (fromPort || handshakeCompleted) {
        return
      }
      handshakeCompleted = true
      boundSource = currentWin
      if (transferredPort) {
        boundPort = transferredPort
        boundPort.onmessage = handlePortMessage
        if (typeof boundPort.start === 'function') {
          boundPort.start()
        }
      }
      pushTheme(ctx.getTheme())
      options.onReady?.()
      return
    }

    // 握手门禁：完成匹配的受信任文档握手前，拒绝所有 resize 与桥接方法调用；
    // 若本次会话已升级为专属 MessagePort，则后续 resize/request 仅允许经由专属端口进入
    if (!handshakeCompleted || boundSource !== currentWin) {
      return
    }
    if (boundPort && !fromPort) {
      return
    }

    if (msg.type === 'resize') {
      if (typeof msg.height === 'number' && Number.isFinite(msg.height) && msg.height > 0) {
        options.onResize?.(clampIframeHeight(msg.height))
      }
      return
    }

    if (msg.type !== 'request' || typeof msg.id !== 'string') {
      return
    }

    const requestSnapshot: SessionSnapshot = {
      generation,
      nonce: expectedNonce,
      source: currentWin,
      port: boundPort,
    }

    const reply = (ok: boolean, data?: unknown, error?: string) => {
      postToIframe(
        {
          channel: MP_PLUGIN_BRIDGE_CHANNEL,
          version: MP_PLUGIN_BRIDGE_VERSION,
          type: 'response',
          id: msg.id,
          ok,
          data,
          error,
        },
        requestSnapshot,
      )
    }

    try {
      const payload = (msg.payload || {}) as Record<string, unknown>
      switch (msg.method) {
        case 'fetch': {
          const target = typeof payload.path === 'string' ? payload.path : typeof payload.url === 'string' ? payload.url : ''
          const method = typeof payload.method === 'string' ? payload.method.toUpperCase() : 'GET'
          const headersObj =
            payload.headers && typeof payload.headers === 'object' ? (payload.headers as Record<string, string>) : undefined

          let reqBody: BodyInit | undefined
          if (payload.body !== undefined && payload.body !== null && method !== 'GET' && method !== 'HEAD') {
            if (payload.bodyEncoding === 'base64' && typeof payload.body === 'string') {
              const bytes = decodeBase64ToBytes(payload.body)
              reqBody = bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength) as ArrayBuffer
            } else if (typeof payload.body === 'string') {
              reqBody = payload.body
            } else {
              reqBody = JSON.stringify(payload.body)
            }
          }

          const res = await ctx.fetch(target, {
            method,
            headers: headersObj,
            body: reqBody,
          })

          const resHeaders: Record<string, string> = {}
          res.headers.forEach((v, k) => {
            resHeaders[k] = v
          })
          const contentType = res.headers.get('content-type') || ''
          let serialized: SerializedBridgeFetchResponse
          if (isTextualContentType(contentType)) {
            serialized = {
              status: res.status,
              statusText: res.statusText,
              ok: res.ok,
              headers: resHeaders,
              body: await res.text(),
              bodyEncoding: 'text',
            }
          } else {
            const buf = new Uint8Array(await res.arrayBuffer())
            serialized = {
              status: res.status,
              statusText: res.statusText,
              ok: res.ok,
              headers: resHeaders,
              body: encodeBytesToBase64(buf),
              bodyEncoding: 'base64',
            }
          }
          reply(true, serialized)
          return
        }

        case 'callAction': {
          const actionPath =
            typeof payload.action === 'string'
              ? payload.action
              : typeof payload.path === 'string'
                ? payload.path
                : ''
          const method = typeof payload.method === 'string' ? payload.method.toUpperCase() : 'GET'
          const query =
            payload.query && typeof payload.query === 'object' && !Array.isArray(payload.query)
              ? (payload.query as Record<string, string | number | boolean | undefined>)
              : undefined
          const data = await ctx.callAction(actionPath, {
            method,
            body: payload.body,
            query,
          })
          reply(true, data)
          return
        }

        case 'signUrl': {
          const path = typeof payload.path === 'string' ? payload.path : ''
          const signedUrl = await ctx.signUrl(path)
          reply(true, { url: signedUrl })
          return
        }

        case 'toast': {
          const level = typeof payload.level === 'string' ? payload.level : 'info'
          const title = typeof payload.title === 'string' ? payload.title : ''
          const description = typeof payload.description === 'string' ? payload.description : undefined
          if (!title) {
            reply(false, undefined, 'toast title 不能为空')
            return
          }
          if (level === 'success') ctx.toast.success(title, description)
          else if (level === 'warning') ctx.toast.warning(title, description)
          else if (level === 'error') ctx.toast.error(title, description)
          else ctx.toast.info(title, description)
          reply(true, { shown: true })
          return
        }

        case 'navigate': {
          const to = typeof payload.to === 'string' ? payload.to : ''
          ctx.navigate(to)
          reply(true, { navigated: true })
          return
        }

        case 'getTheme': {
          const theme = ctx.getTheme()
          reply(true, {
            theme,
            colorScheme: theme,
            tokens: panelTokens(theme),
          })
          return
        }

        case 'getTokens': {
          const theme = ctx.getTheme()
          reply(true, {
            theme,
            colorScheme: theme,
            tokens: panelTokens(theme),
          })
          return
        }

        case 'openLogModal': {
          ctx.openLogModal({
            traceId: typeof payload.traceId === 'string' ? payload.traceId : undefined,
            search: typeof payload.search === 'string' ? payload.search : undefined,
          })
          reply(true, { opened: true })
          return
        }

        case 'pickDirectory': {
          if (!ctx.pickDirectory) {
            reply(false, undefined, '当前宿主上下文未启用目录选择器 pickDirectory')
            return
          }
          const result = await ctx.pickDirectory({
            storage: typeof payload.storage === 'string' ? payload.storage : undefined,
            initialPath: typeof payload.initialPath === 'string' ? payload.initialPath : undefined,
            scope: typeof payload.scope === 'string' ? payload.scope : undefined,
            title: typeof payload.title === 'string' ? payload.title : undefined,
          })
          reply(true, result)
          return
        }

        default: {
          reply(false, undefined, `不支持的插件桥方法: ${String(msg.method)}`)
        }
      }
    } catch (err) {
      reply(false, undefined, err instanceof Error ? err.message : String(err))
    }
  }

  const handleMessage = (event: MessageEvent) => {
    if (disposed || revoked || !expectedNonce) {
      return
    }
    const currentWin = iframe.contentWindow
    if (!currentWin || event.source !== currentWin) {
      return
    }
    if (!isAllowedSandboxOrigin(event.origin)) {
      return
    }
    const candidatePort = event.ports && event.ports.length > 0 && isUsableMessagePort(event.ports[0]) ? event.ports[0] : null
    void dispatchIncomingMessage(event.data, currentWin, false, candidatePort)
  }

  const handleLoad = () => {
    if (disposed || revoked) {
      return
    }
    // 忽略未设置 src 时的初始 about:blank load 事件
    if (!iframe.getAttribute('src')) {
      return
    }
    if (!initialLoadObserved) {
      initialLoadObserved = true
      if (handshakeCompleted) {
        pushTheme(ctx.getTheme())
      }
      return
    }
    // 二次及以上 load 代表文档发生了非宿主授权的导航或自重载，立即永久吊销当前代际会话
    invalidateSession('navigation')
  }

  window.addEventListener('message', handleMessage)
  iframe.addEventListener('load', handleLoad)

  return () => {
    disposed = true
    invalidateSession('dispose')
    window.removeEventListener('message', handleMessage)
    iframe.removeEventListener('load', handleLoad)
    stopViewport()
    unsubTheme()
    unsubRefresh()
    unsubAccent()
  }
}
