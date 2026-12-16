import { useEffect, useState } from 'react'
import { api } from '@/lib/api/client'

interface CachedSiteIconEntry {
  icon: string | null
  fallback: boolean
  expiresAt: number
}

const SITE_ICON_TTL_MS = 24 * 60 * 60 * 1000
const SITE_ICON_FALLBACK_TTL_MS = 5 * 60 * 1000
const SITE_ICON_CLEARED_SS_KEY = 'mp-neo-site-icon-cleared-at'

const siteIconMemoryCache = new Map<number, CachedSiteIconEntry>()
const siteIconInFlight = new Map<number, Promise<CachedSiteIconEntry>>()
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

function getCachedSiteIconEntry(siteId: number): CachedSiteIconEntry | null {
  const hit = siteIconMemoryCache.get(siteId)
  if (!hit) return null
  if (Date.now() >= hit.expiresAt) {
    siteIconMemoryCache.delete(siteId)
    return null
  }
  return hit
}

function notifyListeners(clearedSiteId?: number): void {
  for (const fn of siteIconListeners) {
    fn(clearedSiteId)
  }
}

/**
 * 清理站点图标内存缓存（供单测或站点图标强制刷新使用）。
 */
export function clearSiteIconCache(siteId?: number, options?: { forceReload?: boolean }): void {
  const forceReload = Boolean(options?.forceReload)
  if (typeof siteId === 'number' && Number.isInteger(siteId) && siteId > 0) {
    siteIconSiteEpochs.set(siteId, (siteIconSiteEpochs.get(siteId) ?? 0) + 1)
    siteIconMemoryCache.delete(siteId)
    siteIconInFlight.delete(siteId)
    if (forceReload) siteIconForceReloadIds.add(siteId)
    notifyListeners(siteId)
    return
  }
  siteIconGlobalEpoch += 1
  siteIconMemoryCache.clear()
  siteIconInFlight.clear()
  if (forceReload) {
    siteIconForceReloadAllGen += 1
  } else {
    siteIconForceReloadIds.clear()
    siteIconReloadedAllGen.clear()
    siteIconForceReloadAllGen = 0
  }
  notifyListeners(undefined)
}

if (typeof window !== 'undefined') {
  window.addEventListener('mp:site-icon-cache-cleared', ev => {
    const rawId = ev instanceof CustomEvent ? ev.detail?.siteId : undefined
    const siteId = typeof rawId === 'number' && Number.isInteger(rawId) && rawId > 0 ? rawId : undefined
    clearSiteIconCache(siteId, { forceReload: true })
  })
}

function fetchSiteIconOnce(siteId: number): Promise<CachedSiteIconEntry> {
  const cached = getCachedSiteIconEntry(siteId)
  if (cached) return Promise.resolve(cached)

  const existing = siteIconInFlight.get(siteId)
  if (existing) return existing

  const reqGlobalEpoch = siteIconGlobalEpoch
  const reqSiteEpoch = siteIconSiteEpochs.get(siteId) ?? 0
  const pendingGlobalReload =
    siteIconForceReloadAllGen > 0 && (siteIconReloadedAllGen.get(siteId) ?? 0) < siteIconForceReloadAllGen
  const shouldBypassHttpCache = siteIconForceReloadIds.delete(siteId) || pendingGlobalReload
  if (pendingGlobalReload) {
    siteIconReloadedAllGen.set(siteId, siteIconForceReloadAllGen)
  }

  const req = (
    shouldBypassHttpCache
      ? api.get<{ success?: boolean; data?: { icon?: string; fallback?: boolean } }>(
          `site/icon/${siteId}`,
          { format: 'json' },
          { cache: 'reload' },
        )
      : api.get<{ success?: boolean; data?: { icon?: string; fallback?: boolean } }>(
          `site/icon/${siteId}`,
          { format: 'json' },
        )
  )
    .then(res => {
      const iconRaw =
        res && typeof res === 'object' && res.data && typeof res.data.icon === 'string'
          ? res.data.icon.trim()
          : ''
      const fallback = Boolean(res && typeof res === 'object' && res.data?.fallback)
      const entry: CachedSiteIconEntry = {
        icon: iconRaw || null,
        fallback,
        expiresAt: Date.now() + (fallback ? SITE_ICON_FALLBACK_TTL_MS : SITE_ICON_TTL_MS),
      }
      if (
        entry.icon &&
        reqGlobalEpoch === siteIconGlobalEpoch &&
        reqSiteEpoch === (siteIconSiteEpochs.get(siteId) ?? 0)
      ) {
        siteIconMemoryCache.set(siteId, entry)
      }
      return entry
    })
    .catch(() => {
      return { icon: null, fallback: true, expiresAt: 0 }
    })
    .finally(() => {
      if (siteIconInFlight.get(siteId) === req) {
        siteIconInFlight.delete(siteId)
      }
    })

  siteIconInFlight.set(siteId, req)
  return req
}

/**
 * 带进程级内存缓存与并发去重的站点真实图标加载 Hook：
 * 命中 `/api/v1/site/icon/{id}` 返回 dataURI（自动携 Bearer token），加载中/无 ID/失败优雅回退 null。
 */
export function useSiteIcon(siteId?: number | null): {
  iconUrl: string | null
  loading: boolean
  isFallback: boolean
} {
  const validId = typeof siteId === 'number' && Number.isInteger(siteId) && siteId > 0 ? siteId : null
  const [cacheVersion, setCacheVersion] = useState(0)
  const initial = validId ? getCachedSiteIconEntry(validId) : null

  const [entry, setEntry] = useState<CachedSiteIconEntry | null>(initial)
  const [loading, setLoading] = useState<boolean>(Boolean(validId && !initial))

  useEffect(() => {
    const onCleared = (clearedSiteId?: number) => {
      if (clearedSiteId === undefined || clearedSiteId === validId) {
        setCacheVersion(v => v + 1)
      }
    }
    siteIconListeners.add(onCleared)
    return () => {
      siteIconListeners.delete(onCleared)
    }
  }, [validId])

  useEffect(() => {
    if (!validId) {
      setEntry(null)
      setLoading(false)
      return
    }
    const hit = getCachedSiteIconEntry(validId)
    if (hit) {
      setEntry(hit)
      setLoading(false)
      return
    }
    let cancelled = false
    setEntry(null)
    setLoading(true)
    void fetchSiteIconOnce(validId).then(result => {
      if (cancelled) return
      setEntry(result)
      setLoading(false)
    })
    return () => {
      cancelled = true
    }
  }, [validId, cacheVersion])

  return {
    iconUrl: entry?.icon ?? null,
    loading,
    isFallback: entry?.fallback ?? true,
  }
}
