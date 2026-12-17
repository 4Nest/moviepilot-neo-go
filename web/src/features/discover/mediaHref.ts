import type { MediaItem } from '@/lib/api/types'

function safeTrim(raw: unknown): string {
  if (typeof raw === 'string') return raw.trim()
  if (typeof raw === 'number' && Number.isFinite(raw)) return String(raw)
  return ''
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
  if (item.tmdb_id) return `tmdb:${item.tmdb_id}`
  if (item.douban_id) return `douban:${item.douban_id}`
  if (item.bangumi_id) return `bangumi:${item.bangumi_id}`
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
