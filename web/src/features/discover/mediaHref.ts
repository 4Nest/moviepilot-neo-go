import type { MediaItem, SubscribeItem } from '@/lib/api/types'

function safeTrim(raw: unknown): string {
  if (typeof raw === 'string') return raw.trim()
  if (typeof raw === 'number' && Number.isFinite(raw)) return String(raw)
  return ''
}

function parsePositiveInt(raw: unknown): number | undefined {
  if (typeof raw === 'number') {
    return Number.isInteger(raw) && raw > 0 ? raw : undefined
  }
  if (typeof raw === 'string') {
    const s = raw.trim()
    if (/^\d+$/.test(s)) {
      const n = Number(s)
      return Number.isSafeInteger(n) && n > 0 ? n : undefined
    }
  }
  return undefined
}

function normalizeSourcePrefix(raw: unknown): string {
  const s = safeTrim(raw).toLowerCase()
  if (s === 'themoviedb') return 'tmdb'
  return s
}

export interface ResolvedMediaExternalIds {
  tmdb_id?: number
  douban_id?: string
  bangumi_id?: number
  imdb_id?: string
}

type MediaIdentityLike = MediaItem & {
  tmdbid?: unknown
  doubanid?: unknown
  bangumiid?: unknown
  imdbid?: unknown
}

/**
 * 统一提取媒体对象的外部标识，兼容 `tmdb_id` / `tmdbid` / `mediaid_prefix + media_id` / `source + media_id`。
 */
export function resolveMediaExternalIds(item?: MediaIdentityLike | null): ResolvedMediaExternalIds {
  if (!item) return {}
  let tmdbId = parsePositiveInt(item.tmdb_id) ?? parsePositiveInt(item.tmdbid)
  let doubanId = safeTrim(item.douban_id) || safeTrim(item.doubanid) || undefined
  let bangumiId = parsePositiveInt(item.bangumi_id) ?? parsePositiveInt(item.bangumiid)
  let imdbId = safeTrim(item.imdb_id) || safeTrim(item.imdbid) || undefined

  const rawMediaId = safeTrim(item.media_id)
  if (rawMediaId) {
    let prefix = normalizeSourcePrefix(item.mediaid_prefix || item.source)
    let idBody = rawMediaId
    const colonIdx = rawMediaId.indexOf(':')
    if (colonIdx > 0) {
      const explicitPrefix = normalizeSourcePrefix(rawMediaId.slice(0, colonIdx))
      if (explicitPrefix) {
        prefix = explicitPrefix
        idBody = rawMediaId.slice(colonIdx + 1).trim()
      }
    }
    if (!tmdbId && prefix === 'tmdb') {
      tmdbId = parsePositiveInt(idBody)
    } else if (!doubanId && prefix === 'douban' && idBody) {
      doubanId = idBody
    } else if (!bangumiId && prefix === 'bangumi') {
      bangumiId = parsePositiveInt(idBody)
    } else if (!imdbId && prefix === 'imdb' && idBody) {
      imdbId = idBody
    }
  }

  return {
    tmdb_id: tmdbId,
    douban_id: doubanId,
    bangumi_id: bangumiId,
    imdb_id: imdbId,
  }
}

/**
 * 判定订阅记录与媒体卡片是否属于同一媒体：
 * 1) 优先按相同外部 ID 精确匹配，同源 ID 冲突时禁止回退片名；
 * 2) 当媒体卡片具备明确 TMDB/豆瓣/Bangumi 身份，而订阅未绑定该源却显式绑定另一外部源时，禁止跨源同名误命中。
 */
export function doesSubscribeMatchMedia(sub: SubscribeItem, item?: MediaIdentityLike | null): boolean {
  if (!item) return false
  const ids = resolveMediaExternalIds(item)
  const subTmdb = parsePositiveInt(sub.tmdbid)
  const subDouban = safeTrim(sub.doubanid)
  const subBangumi = parsePositiveInt(sub.bangumiid)
  const subImdb = safeTrim(sub.imdbid)

  if (ids.tmdb_id && subTmdb) {
    return ids.tmdb_id === subTmdb
  }
  if (ids.douban_id && subDouban) {
    return ids.douban_id === subDouban
  }
  if (ids.bangumi_id && subBangumi) {
    return ids.bangumi_id === subBangumi
  }
  if (ids.imdb_id && subImdb) {
    return ids.imdb_id.toLowerCase() === subImdb.toLowerCase()
  }

  if (ids.tmdb_id && !subTmdb && (subDouban !== '' || subBangumi !== undefined)) {
    return false
  }
  if (ids.douban_id && !subDouban && (subTmdb !== undefined || subBangumi !== undefined)) {
    return false
  }
  if (ids.bangumi_id && !subBangumi && (subTmdb !== undefined || subDouban !== '')) {
    return false
  }

  const titleKey = safeTrim(item.title).toLowerCase()
  if (titleKey && safeTrim(sub.name).toLowerCase() === titleKey) {
    return true
  }
  return false
}

export function normalizeMediaTypeText(raw?: unknown): '电影' | '电视剧' | '其他' {
  const s = safeTrim(raw).toLowerCase()
  if (s === '电影' || s === 'movie' || s === 'movies' || s === 'film' || s === 'films') return '电影'
  if (s === '电视剧' || s === '剧集' || s === 'tv' || s === 'series' || s === 'tvshows' || s === 'anime' || s === '动漫') {
    return '电视剧'
  }
  return '其他'
}

export function resolveMediaRouteId(item: MediaItem, fallbackSource = 'tmdb'): string {
  const ids = resolveMediaExternalIds(item)
  if (ids.tmdb_id) return `tmdb:${ids.tmdb_id}`
  if (ids.douban_id) return `douban:${ids.douban_id}`
  if (ids.bangumi_id) return `bangumi:${ids.bangumi_id}`
  if (item.anilist_id) return `anilist:${item.anilist_id}`
  if (item.mediaid_prefix && item.media_id) return `${item.mediaid_prefix}:${item.media_id}`
  const normSource = item.source === 'themoviedb' ? 'tmdb' : item.source || fallbackSource
  return `${normSource}:${item.media_id || encodeURIComponent(item.title || 'unknown')}`
}

export function buildMediaDetailHref(item: MediaItem, fallbackSource = 'tmdb', fallbackType?: string): string {
  const routeId = resolveMediaRouteId(item, fallbackSource)
  const typeText = normalizeMediaTypeText(item.type || fallbackType)
  const typeParam = typeText === '其他' ? fallbackType || '电影' : typeText
  const params = new URLSearchParams({ type: typeParam })
  if (
    routeId.startsWith('bilibili:') ||
    routeId.startsWith('tencentvideo:') ||
    routeId.startsWith('mangguo:')
  ) {
    if (item.title) params.set('title', item.title)
    if (item.year) params.set('year', String(item.year))
  }
  return `/media/${encodeURIComponent(routeId)}?${params.toString()}`
}

export interface MediaResourceSearchHrefOptions {
  fallbackSource?: string
  fallbackType?: string
  siteIds?: number[]
  ruleGroups?: string
  area?: 'title' | 'imdbid'
  season?: number
}

/**
 * 构造媒体条目直达 `/resource` 的资源搜索链接：
 * 默认不附带 `sites` / `rule_groups`，由后端自动按系统默认搜索站点（IndexerSites）与默认过滤规则执行检索。
 */
export function buildMediaResourceSearchHref(
  item: MediaItem,
  options: MediaResourceSearchHrefOptions = {},
): string {
  const fallbackSource = options.fallbackSource ?? 'tmdb'
  const routeId = resolveMediaRouteId(item, fallbackSource)
  const typeText = normalizeMediaTypeText(item.type || options.fallbackType)
  const typeParam = typeText === '其他' ? options.fallbackType || '电影' : typeText
  const title = safeTrim(item.title) || safeTrim(item.original_title) || '未命名'
  const season = options.season ?? item.season

  const params = new URLSearchParams()
  params.set('mediaid', routeId)
  params.set('type', typeParam)
  if (title) params.set('title', title)
  if (item.year) params.set('year', String(item.year))
  if (typeof season === 'number' && Number.isInteger(season) && season >= 0) {
    params.set('season', String(season))
  }
  if (options.area) params.set('area', options.area)
  if (options.siteIds && options.siteIds.length > 0) {
    params.set('sites', options.siteIds.join(','))
  }
  if (options.ruleGroups) {
    params.set('rule_groups', options.ruleGroups)
  }
  return `/resource?${params.toString()}`
}

/**
 * 构造按关键词直搜站点资源的 `/resource` 链接（不指定站点与规则组，自动沿用系统默认配置）。
 */
export function buildKeywordResourceSearchHref(keyword?: string | null, area = 'title'): string {
  const trimmed = safeTrim(keyword)
  if (!trimmed) return '/resource'
  const params = new URLSearchParams()
  params.set('keyword', trimmed)
  if (area) params.set('area', area)
  return `/resource?${params.toString()}`
}
