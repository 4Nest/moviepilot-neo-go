import { useEffect, useRef, useState } from 'react'
import { api } from '@/lib/api/client'
import { getSafeHttpUrl } from '@/lib/safeUrl'
import type { SearchResultContext, SiteItem, SiteStatisticItem } from '@/lib/api/types'
import { normalizeSearchContext } from '@/features/search/normalizeSearch'
import { Avatar, cn } from '@/design-system'

export interface ApiWriteResult {
  success?: boolean
  message?: string
  data?: Record<string, unknown>
}

export interface NormalizedAuthParamSpec {
  key: string
  label: string
  placeholder?: string
  secret?: boolean
}

export interface NormalizedAuthSiteSpec {
  site: string
  name: string
  params: NormalizedAuthParamSpec[]
}

export interface NormalizedSiteAuthStatus {
  authenticated: boolean
  auth_level: number
  primary_site?: string
  backup_site?: string
  in_grace_period?: boolean
  grace_until?: string
  last_verified_at?: string
  available_sites: NormalizedAuthSiteSpec[]
}

export interface DownloaderClientOption {
  name: string
  type?: string
  default?: boolean
}

export type SiteStatusFilter = 'all' | 'active' | 'inactive' | 'connected' | 'slow' | 'failed' | 'unknown'
export type SiteTypeFilter = 'all' | 'private' | 'public'
export type SiteViewMode = 'card' | 'table'

export type SiteFormDraft = Partial<SiteItem> & {
  token?: string
  render?: boolean | number
  timeout?: number
  note?: Record<string, unknown> | string | null
}

export const SITE_STATUS_FILTER_OPTIONS: Array<{ value: SiteStatusFilter; label: string }> = [
  { value: 'all', label: '全部状态' },
  { value: 'active', label: '已启用' },
  { value: 'inactive', label: '已停用' },
  { value: 'connected', label: '连接正常' },
  { value: 'slow', label: '响应较慢' },
  { value: 'failed', label: '连接失败' },
  { value: 'unknown', label: '状态未知' },
]

export function getConnectionStatusLabel(status: 'connected' | 'slow' | 'failed' | 'unknown'): string {
  switch (status) {
    case 'connected':
      return '正常'
    case 'slow':
      return '较慢'
    case 'failed':
      return '失败'
    default:
      return '未测'
  }
}

/**
 * 提取站点地址或域名的规范化主机名（小写、去除前导 www.），
 * 用于判断隐藏 domain 字段是否仍由站点 URL 自动派生。
 */
export function extractNormalizedSiteHost(raw?: string | null): string {
  const trimmed = typeof raw === 'string' ? raw.trim() : ''
  if (!trimmed) return ''
  try {
    const withScheme = /^[a-z][a-z0-9+.-]*:\/\//i.test(trimmed) ? trimmed : `https://${trimmed}`
    const host = new URL(withScheme).hostname.toLowerCase()
    return host.replace(/^www\./, '')
  } catch {
    return trimmed.toLowerCase().replace(/^www\./, '')
  }
}

/**
 * 校验并清洗站点外链地址：严格仅允许 http: 与 https: 协议且具备有效主机名的 URL，
 * 拒绝 javascript: / data: / vbscript: / file: 等危险伪协议，防止存储型 XSS。
 */
export function getSafeSiteHttpUrl(raw?: string | null): string | null {
  return getSafeHttpUrl(raw)
}

/**
 * 脱敏导出时清洗 RSS 地址：剥离查询参数（含 passkey/key/token）、用户信息与 hash；
 * 若路径段中内嵌疑似 passkey/token 凭据或无法解析为合法 URL，则直接置空防泄。
 */
export function sanitizeRssUrlForExport(raw?: string): string {
  const trimmed = (raw || '').trim()
  if (!trimmed) return ''
  try {
    const u = new URL(trimmed)
    if ((u.protocol !== 'http:' && u.protocol !== 'https:') || !u.hostname) return ''
    const segments = u.pathname.split('/').filter(Boolean)
    const hasSecretSegment = segments.some(
      seg =>
        /^(?:passkey|secret|token|apikey|api_key)$/i.test(seg) ||
        /^[0-9a-f]{24,}$/i.test(seg) ||
        /^[A-Za-z0-9_-]{32,}$/.test(seg),
    )
    if (hasSecretSegment) return ''
    u.username = ''
    u.password = ''
    u.search = ''
    u.hash = ''
    return u.toString()
  } catch {
    return ''
  }
}

/**
 * 单站资源列表稳定内容指纹：替代易随筛选/排序漂移的数组下标。
 */
export function getSiteResourceItemKey(ctx: SearchResultContext): string {
  const t = ctx.torrent_info
  return t.enclosure || t.page_url || `${t.title || ''}::${t.size ?? 0}::${t.pubdate || ''}`
}

export function extractAuthParams(rawParams: unknown): NormalizedAuthParamSpec[] {
  if (Array.isArray(rawParams)) {
    return rawParams
      .filter((p): p is Record<string, unknown> => Boolean(p && typeof p === 'object'))
      .map(p => ({
        key: String(p.key || p.name || '').trim(),
        label: String(p.label || p.name || p.key || '').trim(),
        placeholder: typeof p.placeholder === 'string' ? p.placeholder : undefined,
        secret: Boolean(p.secret || p.type === 'password'),
      }))
      .filter(p => p.key)
  }
  if (rawParams && typeof rawParams === 'object') {
    return Object.entries(rawParams as Record<string, unknown>)
      .map(([k, v]) => {
        const obj = v && typeof v === 'object' ? (v as Record<string, unknown>) : {}
        return {
          key: k,
          label: String(obj.name || obj.label || k),
          placeholder: typeof obj.placeholder === 'string' ? obj.placeholder : undefined,
          secret: Boolean(obj.secret || obj.type === 'password' || /pass|token|key|cookie/i.test(k)),
        }
      })
      .filter(p => p.key)
  }
  return []
}

export function normalizeSiteAuthStatus(raw: unknown): NormalizedSiteAuthStatus {
  const obj = raw && typeof raw === 'object' ? (raw as Record<string, any>) : {}
  const st = obj.status && typeof obj.status === 'object' ? (obj.status as Record<string, any>) : {}

  const sitesMap: Record<string, any> =
    obj.sites && typeof obj.sites === 'object' && !Array.isArray(obj.sites) ? obj.sites : {}
  const specByKey = new Map<string, NormalizedAuthSiteSpec>()

  for (const [k, v] of Object.entries(sitesMap)) {
    const rec = v && typeof v === 'object' ? (v as Record<string, any>) : {}
    specByKey.set(k, {
      site: k,
      name: String(rec.name || rec.label || k),
      params: extractAuthParams(rec.params),
    })
  }

  const rawAvail = Array.isArray(obj.available_sites)
    ? obj.available_sites
    : Array.isArray(obj.sites)
      ? obj.sites
      : []

  for (const entry of rawAvail) {
    if (!entry || typeof entry !== 'object') continue
    const rec = entry as Record<string, any>
    const key = String(rec.site || rec.key || '').trim()
    if (!key) continue
    const existing = specByKey.get(key)
    const params = extractAuthParams(rec.params)
    specByKey.set(key, {
      site: key,
      name: String(rec.name || rec.label || existing?.name || key),
      params: params.length > 0 ? params : existing?.params || [],
    })
  }

  return {
    authenticated: Boolean(obj.authenticated ?? st.authenticated),
    auth_level: Number(obj.auth_level ?? st.auth_level ?? 1) || 1,
    primary_site: String(obj.primary_site ?? st.primary_site ?? '') || undefined,
    backup_site: String(obj.backup_site ?? st.backup_site ?? '') || undefined,
    in_grace_period: Boolean(obj.in_grace_period ?? obj.in_grace_mode ?? st.in_grace_mode),
    grace_until: (obj.grace_until ?? st.grace_until) || undefined,
    last_verified_at: (obj.last_verified_at ?? st.last_verified_at) || undefined,
    available_sites: Array.from(specByKey.values()),
  }
}

export function parseSiteNote(site?: Partial<SiteItem> | SiteFormDraft | null): Record<string, unknown> {
  const note = (site as { note?: unknown } | null)?.note
  if (!note) return {}
  if (typeof note === 'string') {
    try {
      const parsed = JSON.parse(note) as unknown
      return parsed && typeof parsed === 'object' && !Array.isArray(parsed) ? (parsed as Record<string, unknown>) : {}
    } catch {
      return {}
    }
  }
  if (typeof note === 'object' && !Array.isArray(note)) {
    return { ...(note as Record<string, unknown>) }
  }
  return {}
}

export function readCookieCloudBlacklist(site?: Partial<SiteItem> | SiteFormDraft | null): boolean {
  return Boolean(parseSiteNote(site).cookiecloud_blacklist)
}

export function readSentinelAlert(site?: Partial<SiteItem> | SiteFormDraft | null): boolean {
  const note = parseSiteNote(site)
  return note.sentinel_alert === undefined ? true : Boolean(note.sentinel_alert)
}

export function getApiFailureMessage(res: unknown, fallback: string): string | null {
  if (res && typeof res === 'object' && (res as ApiWriteResult).success === false) {
    const msg = (res as ApiWriteResult).message
    return typeof msg === 'string' && msg.trim() ? msg.trim() : fallback
  }
  return null
}

export function normalizeSiteResourceItem(raw: unknown, siteName: string): SearchResultContext {
  const rec = raw && typeof raw === 'object' ? (raw as Record<string, unknown>) : {}
  const ctx =
    'torrent_info' in rec
      ? normalizeSearchContext(rec)
      : normalizeSearchContext({
          torrent_info: rec,
          meta_info: { title: typeof rec.title === 'string' ? rec.title : '' },
          media_info: {},
        })
  if (!ctx.torrent_info.site_name) {
    ctx.torrent_info = { ...ctx.torrent_info, site_name: siteName }
  }
  return ctx
}

export function getConnectionStatus(stat?: SiteStatisticItem): 'connected' | 'slow' | 'failed' | 'unknown' {
  if (!stat) return 'unknown'
  if (stat.circuit_open || stat.lst_state === 1) return 'failed'
  if (stat.lst_state === 0 && typeof stat.seconds === 'number' && stat.seconds > 0) {
    return stat.seconds >= 5 ? 'slow' : 'connected'
  }
  if ((stat.fail || 0) > 0 && (stat.success || 0) === 0) return 'failed'
  if ((stat.success || 0) > 0) return typeof stat.seconds === 'number' && stat.seconds >= 5 ? 'slow' : 'connected'
  return 'unknown'
}

export interface CircuitStatusMeta {
  active: boolean
  label: string
  shortLabel: string
  tone: 'err' | 'warn' | 'info'
  remainingText: string
}

export function formatCircuitRemaining(untilISO?: string | null): string {
  if (!untilISO) return ''
  const ts = Date.parse(untilISO)
  if (!Number.isFinite(ts)) return ''
  const diffSec = Math.ceil((ts - Date.now()) / 1000)
  if (diffSec <= 0) return ''
  if (diffSec < 60) return `剩 ${diffSec}s`
  const mins = Math.ceil(diffSec / 60)
  return `剩 ${mins}m`
}

export function formatCircuitStatusMeta(stat?: SiteStatisticItem): CircuitStatusMeta | null {
  if (!stat) return null
  if (!stat.circuit_open && !stat.half_open) return null
  const rem = formatCircuitRemaining(stat.circuit_until || stat.rate_limited_until)
  const kind = stat.circuit_kind || (stat.auth_failed ? 'auth' : stat.half_open ? 'half_open' : 'network')
  switch (kind) {
    case 'rate_limit':
      return {
        active: true,
        label: rem ? `限流冷却 · ${rem}` : '限流冷却',
        shortLabel: rem ? `限流 ${rem}` : '限流中',
        tone: 'warn',
        remainingText: rem,
      }
    case 'auth':
      return {
        active: true,
        label: rem ? `凭据失效 · ${rem}` : '凭据失效',
        shortLabel: '凭据失效',
        tone: 'err',
        remainingText: rem,
      }
    case 'half_open':
      return {
        active: true,
        label: '半开试探中',
        shortLabel: '试探中',
        tone: 'info',
        remainingText: '',
      }
    default:
      return {
        active: true,
        label: rem ? `已熔断 · ${rem}` : '已熔断',
        shortLabel: rem ? `熔断 ${rem}` : '已熔断',
        tone: 'err',
        remainingText: rem,
      }
  }
}

export function formatRatio(ratio?: number): string {
  if (typeof ratio !== 'number' || !Number.isFinite(ratio)) return '—'
  if (ratio >= 100) return ratio.toFixed(0)
  return ratio.toFixed(2)
}

export function formatSiteLatency(seconds?: number): string {
  if (typeof seconds !== 'number' || !Number.isFinite(seconds) || seconds <= 0) return ''
  if (seconds < 1) return `${Math.round(seconds * 1000)}ms`
  return `${seconds.toFixed(1)}s`
}

// 站点真实图标模块级缓存与并发去重（带 TTL、单站/全局世代隔离与跨懒加载路由清缓存同步）
interface SiteFaviconCacheEntry {
  icon: string
  expiresAt: number
}

const SITE_FAVICON_TTL_MS = 24 * 60 * 60 * 1000
const SITE_FAVICON_FALLBACK_TTL_MS = 5 * 60 * 1000
const SITE_ICON_CLEARED_SS_KEY = 'mp-neo-site-icon-cleared-at'

const siteIconCache = new Map<number, SiteFaviconCacheEntry>()
const siteIconInflight = new Map<number, Promise<string>>()
const siteIconListeners = new Set<(clearedSiteId?: number) => void>()
const siteIconForceReloadIds = new Set<number>()
const siteIconSiteEpochs = new Map<number, number>()
const siteIconReloadedAllGen = new Map<number, number>()
let siteIconGlobalEpoch = 0
let siteIconForceReloadAllGen = (() => {
  try {
    return typeof sessionStorage !== 'undefined' && sessionStorage.getItem(SITE_ICON_CLEARED_SS_KEY) ? 1 : 0
  } catch {
    return 0
  }
})()

function getCachedSiteFavicon(siteId: number): string | null {
  const hit = siteIconCache.get(siteId)
  if (!hit) return null
  if (Date.now() >= hit.expiresAt) {
    siteIconCache.delete(siteId)
    return null
  }
  return hit.icon
}

function notifySiteIconListeners(clearedSiteId?: number): void {
  for (const fn of siteIconListeners) {
    fn(clearedSiteId)
  }
}

export function clearSiteFaviconCache(siteId?: number, options?: { forceReload?: boolean }): void {
  const forceReload = Boolean(options?.forceReload)
  if (typeof siteId === 'number' && Number.isInteger(siteId) && siteId > 0) {
    siteIconSiteEpochs.set(siteId, (siteIconSiteEpochs.get(siteId) ?? 0) + 1)
    siteIconCache.delete(siteId)
    siteIconInflight.delete(siteId)
    if (forceReload) siteIconForceReloadIds.add(siteId)
    notifySiteIconListeners(siteId)
    return
  }
  siteIconGlobalEpoch += 1
  siteIconCache.clear()
  siteIconInflight.clear()
  if (forceReload) {
    siteIconForceReloadAllGen += 1
  } else {
    siteIconForceReloadIds.clear()
    siteIconReloadedAllGen.clear()
    siteIconForceReloadAllGen = 0
  }
  notifySiteIconListeners(undefined)
}

if (typeof window !== 'undefined') {
  window.addEventListener('mp:site-icon-cache-cleared', ev => {
    const rawId = ev instanceof CustomEvent ? ev.detail?.siteId : undefined
    const siteId = typeof rawId === 'number' && Number.isInteger(rawId) && rawId > 0 ? rawId : undefined
    clearSiteFaviconCache(siteId, { forceReload: true })
  })
}

export async function fetchSiteIconDataUri(siteId: number): Promise<string> {
  const cached = getCachedSiteFavicon(siteId)
  if (cached !== null) {
    return cached
  }
  const existing = siteIconInflight.get(siteId)
  if (existing) return existing

  const reqGlobalEpoch = siteIconGlobalEpoch
  const reqSiteEpoch = siteIconSiteEpochs.get(siteId) ?? 0
  const pendingGlobalReload =
    siteIconForceReloadAllGen > 0 && (siteIconReloadedAllGen.get(siteId) ?? 0) < siteIconForceReloadAllGen
  const shouldBypassHttpCache = siteIconForceReloadIds.delete(siteId) || pendingGlobalReload
  if (pendingGlobalReload) {
    siteIconReloadedAllGen.set(siteId, siteIconForceReloadAllGen)
  }

  const task: Promise<string> = (async () => {
    try {
      const res = shouldBypassHttpCache
        ? await api.get<{ success?: boolean; data?: { icon?: string; fallback?: boolean }; icon?: string }>(
            `site/icon/${siteId}`,
            undefined,
            { cache: 'reload' },
          )
        : await api.get<{ success?: boolean; data?: { icon?: string; fallback?: boolean }; icon?: string }>(
            `site/icon/${siteId}`,
          )
      const icon =
        typeof res?.data?.icon === 'string'
          ? res.data.icon.trim()
          : typeof res?.icon === 'string'
            ? res.icon.trim()
            : ''
      const isFallback = Boolean(res && typeof res === 'object' && res.data?.fallback)
      if (icon && reqGlobalEpoch === siteIconGlobalEpoch && reqSiteEpoch === (siteIconSiteEpochs.get(siteId) ?? 0)) {
        siteIconCache.set(siteId, {
          icon,
          expiresAt: Date.now() + (isFallback ? SITE_FAVICON_FALLBACK_TTL_MS : SITE_FAVICON_TTL_MS),
        })
      }
      return icon
    } catch {
      return ''
    }
  })()

  siteIconInflight.set(siteId, task)
  void task.finally(() => {
    if (siteIconInflight.get(siteId) === task) {
      siteIconInflight.delete(siteId)
    }
  })
  return task
}

export function formatBytesParts(bytes?: number): { value: number; unit: string; decimals: number } {
  if (typeof bytes !== 'number' || !Number.isFinite(bytes) || bytes <= 0) {
    return { value: 0, unit: 'B', decimals: 0 }
  }
  const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB']
  let v = bytes
  let idx = 0
  while (v >= 1024 && idx < units.length - 1) {
    v /= 1024
    idx += 1
  }
  const decimals = idx === 0 ? 0 : v >= 100 ? 1 : 2
  return { value: Number(v.toFixed(decimals)), unit: units[idx], decimals }
}

export function SiteFavicon({
  site,
  size = 'md',
  className,
}: {
  site: SiteItem
  size?: 'sm' | 'md'
  className?: string
}) {
  const [cacheVersion, setCacheVersion] = useState(0)
  const [iconSrc, setIconSrc] = useState<string>(() => (site.id ? getCachedSiteFavicon(site.id) || '' : ''))
  const [loaded, setLoaded] = useState(false)
  const [failed, setFailed] = useState(false)
  const imgRef = useRef<HTMLImageElement | null>(null)
  const iconSrcRef = useRef(iconSrc)
  iconSrcRef.current = iconSrc

  useEffect(() => {
    const onCleared = (clearedSiteId?: number) => {
      if (clearedSiteId === undefined || clearedSiteId === site.id) {
        setCacheVersion(v => v + 1)
      }
    }
    siteIconListeners.add(onCleared)
    return () => {
      siteIconListeners.delete(onCleared)
    }
  }, [site.id])

  useEffect(() => {
    setFailed(false)
    if (!site.id) {
      setIconSrc('')
      setLoaded(false)
      return
    }
    const cached = getCachedSiteFavicon(site.id)
    if (cached) {
      if (iconSrcRef.current !== cached) {
        setLoaded(false)
      }
      setIconSrc(cached)
      return
    }
    setIconSrc('')
    setLoaded(false)
    let cancelled = false
    void fetchSiteIconDataUri(site.id).then(uri => {
      if (!cancelled) {
        setIconSrc(uri)
        if (!uri) setLoaded(false)
      }
    })
    return () => {
      cancelled = true
    }
  }, [site.id, cacheVersion])

  useEffect(() => {
    if (!iconSrc || failed) return
    const img = imgRef.current
    if (img && img.complete && img.naturalWidth > 0) {
      setLoaded(true)
    }
  }, [iconSrc, failed, site.id, cacheVersion])

  const initial = (site.name || site.domain || 'S').trim().slice(0, 1).toUpperCase()
  const isPrivateSite = !site.public
  const boxCls = size === 'sm' ? 'h-7 w-7 rounded-[var(--aui-radius,8px)]' : 'h-9 w-9 rounded-[var(--aui-radius-lg,10px)]'
  const avatarSize = size === 'sm' ? 24 : 32
  const showFallback = !iconSrc || failed || !loaded

  return (
    <div
      aria-hidden="true"
      className={cn(
        boxCls,
        'relative bg-[var(--aui-subtle,var(--tile-bg))] border border-[var(--aui-border,var(--mp-hairline))] flex items-center justify-center shrink-0 overflow-hidden',
        className,
      )}
    >
      {showFallback && (
        <Avatar
          name={initial}
          seed={site.domain || site.name}
          size={avatarSize}
          shape="square"
          className={cn('!w-full !h-full', isPrivateSite && 'mp-privacy')}
        />
      )}
      {iconSrc && !failed && (
        <img
          key={iconSrc}
          ref={imgRef}
          src={iconSrc}
          alt=""
          decoding="async"
          onLoad={e => {
            if (e.currentTarget.naturalWidth > 0) {
              setLoaded(true)
            } else {
              setFailed(true)
            }
          }}
          onError={() => {
            setLoaded(false)
            setFailed(true)
          }}
          className={cn(
            'absolute inset-0 p-1 h-full w-full object-contain transition-opacity duration-150 motion-reduce:transition-none',
            loaded ? 'opacity-100' : 'opacity-0 pointer-events-none',
            isPrivateSite && 'mp-privacy-media',
          )}
        />
      )}
    </div>
  )
}
