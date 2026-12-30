import type { SubscribeItem } from '@/lib/api/types'
import { extractUserNote, getSubscribeProgress, getSubscribeStateMeta } from './normalizeSubscribe'

/** 订阅洗版策略预设/扩展字段（供表单、默认配置模板与分类规则共用）。 */
export interface SubscribeBestVersionPreset {
  best_version?: boolean | number
  best_version_full?: boolean | number
  hold_for_best_version?: boolean
  replace_old_on_upgrade?: boolean | number
}

/** 补齐洗版自动替旧字段的订阅条目扩展类型。 */
export type SubscribeItemWithUpgrade = SubscribeItem & {
  replace_old_on_upgrade?: boolean | number
}

function parseOptionalBoolean(raw: unknown): boolean | undefined {
  if (typeof raw === 'boolean') return raw
  if (typeof raw === 'number' && Number.isFinite(raw)) return raw !== 0
  if (typeof raw === 'string') {
    const s = raw.trim().toLowerCase()
    if (s === 'true' || s === '1') return true
    if (s === 'false' || s === '0') return false
  }
  return undefined
}

/**
 * 安全读取订阅的「洗版自动替旧（replace_old_on_upgrade）」开关：
 * 优先读顶层 `sub.replace_old_on_upgrade`，其次兜底读 `sub.note?.replace_old_on_upgrade`（兼容对象或 JSON 字符串）。
 */
export function extractReplaceOldOnUpgrade(
  sub?: { replace_old_on_upgrade?: unknown; note?: unknown } | null,
): boolean {
  if (!sub || typeof sub !== 'object') return false
  const direct = parseOptionalBoolean(sub.replace_old_on_upgrade)
  if (direct !== undefined) return direct

  let noteObj: Record<string, unknown> | null = null
  if (sub.note && typeof sub.note === 'object' && !Array.isArray(sub.note)) {
    noteObj = sub.note as Record<string, unknown>
  } else if (typeof sub.note === 'string') {
    const trimmed = sub.note.trim()
    if (trimmed.startsWith('{') && trimmed.endsWith('}')) {
      try {
        const parsed = JSON.parse(trimmed)
        if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
          noteObj = parsed as Record<string, unknown>
        }
      } catch {
        // 非 JSON 字符串备注直接忽略
      }
    }
  }
  if (noteObj) {
    const fromNote = parseOptionalBoolean(noteObj.replace_old_on_upgrade)
    if (fromNote !== undefined) return fromNote
  }
  return false
}

export type SubscribeMediaTypeFilter = 'all' | '电影' | '电视剧'
export type SubscribeStateFilter = 'all' | 'R' | 'H' | 'S' | 'P' | 'completed'
export type SubscribeSortKey = 'last_update' | 'date' | 'lack_episode'

export interface SubscribeFilterOptions {
  mediaType: SubscribeMediaTypeFilter
  state: SubscribeStateFilter
  keyword: string
  sortBy: SubscribeSortKey
}

export interface BestVersionProgressSegments {
  isDualSegment: boolean
  downloadedPercent: number
  washedPercent: number
}

function toTimestampMs(raw?: string | null): number {
  if (!raw) return 0
  const ts = Date.parse(raw)
  if (Number.isFinite(ts)) return ts
  const normalized = Date.parse(raw.replace(' ', 'T'))
  return Number.isFinite(normalized) ? normalized : 0
}

/**
 * 格式化剧集季号（电影返回空串，S0 显示「特别篇」，S1+ 显示 `S01`）。
 */
export function formatSeasonBadge(season?: number | null, type?: string): string {
  if (type === '电影') return ''
  if (season === undefined || season === null) return ''
  if (season === 0) return '特别篇'
  if (season > 0) return `S${String(season).padStart(2, '0')}`
  return ''
}

/**
 * 计算订阅卡底边进度条单段 / 洗版双段百分比：
 * - 电视剧开启洗版时：buffer 段 = 已下载占比，model 段 = 已洗版完成占比（取 completed_episode 或待机态 100%）。
 * - 其余场景：单段绿。
 */
export function getBestVersionProgressSegments(sub: SubscribeItem): BestVersionProgressSegments {
  const progress = getSubscribeProgress(sub)
  const downloadedPercent = Math.round(progress.percent)
  const isTv = sub.type !== '电影'
  const isBestVersion = Boolean(sub.best_version) && isTv

  if (!isBestVersion || progress.total <= 0) {
    return {
      isDualSegment: false,
      downloadedPercent,
      washedPercent: downloadedPercent,
    }
  }

  const washedCount =
    typeof sub.completed_episode === 'number' && Number.isFinite(sub.completed_episode)
      ? Math.max(0, Math.min(progress.total, Math.trunc(sub.completed_episode)))
      : 0
  const washedPercent = Math.min(downloadedPercent, Math.round((washedCount / progress.total) * 100))

  return {
    isDualSegment: true,
    downloadedPercent,
    washedPercent,
  }
}

/**
 * 解析订阅对应的站内媒体详情路由。
 */
export function resolveSubscribeMediaRoute(sub: SubscribeItem): string {
  const mediaType = encodeURIComponent(sub.type || '电视剧')
  if (sub.tmdbid) return `/media/tmdb:${sub.tmdbid}?type=${mediaType}`
  if (sub.doubanid) return `/media/douban:${sub.doubanid}?type=${mediaType}`
  if (sub.bangumiid) return `/media/bangumi:${sub.bangumiid}?type=${mediaType}`
  if (sub.media_id) return `/media/${encodeURIComponent(sub.media_id)}?type=${mediaType}`
  return '/discover'
}

/**
 * 构造订阅记录的「站点搜索资源」链接：优先用订阅自带的媒体身份走 search/media/{mediaid}/stream，
 * 这样后端会带上 ExpectedMedia 做片名相关度过滤；只有完全拿不到身份时才退回 keyword 直搜。
 */
export function buildSubscribeResourceSearchHref(sub: SubscribeItem): string {
  let mediaid = ''
  if (sub.tmdbid) mediaid = `tmdb:${sub.tmdbid}`
  else if (sub.doubanid) mediaid = `douban:${sub.doubanid}`
  else if (sub.bangumiid) mediaid = `bangumi:${sub.bangumiid}`
  else if (sub.media_id) {
    const rawId = String(sub.media_id).trim()
    if (rawId.includes(':')) mediaid = rawId
    else {
      const source = String(sub.media_source || '').trim().toLowerCase()
      mediaid = source === 'themoviedb' ? `tmdb:${rawId}` : source ? `${source}:${rawId}` : rawId
    }
  }

  const params = new URLSearchParams()
  if (mediaid) {
    params.set('mediaid', mediaid)
    if (sub.type) params.set('type', sub.type)
    if (sub.name) params.set('title', sub.name)
    if (sub.year) params.set('year', String(sub.year))
    if (sub.type !== '电影' && typeof sub.season === 'number' && Number.isFinite(sub.season) && sub.season >= 0) {
      params.set('season', String(sub.season))
    }
    if (Array.isArray(sub.sites) && sub.sites.length > 0) params.set('sites', sub.sites.join(','))
    if (Array.isArray(sub.filter_groups) && sub.filter_groups.length > 0) {
      params.set('rule_groups', sub.filter_groups.join(','))
    }
    return `/resource?${params.toString()}`
  }

  params.set('keyword', sub.name || '')
  params.set('area', 'title')
  return `/resource?${params.toString()}`
}

/**
 * 订阅列表多维筛选（媒体类型 / 5 态 + 已完成 / 关键词）与 3 维排序（更新时间 / 添加时间 / 缺集数）。
 */
export function filterAndSortSubscribes(
  items: SubscribeItem[],
  opts: SubscribeFilterOptions,
): SubscribeItem[] {
  const kw = opts.keyword.trim().toLowerCase()

  const filtered = items.filter(sub => {
    if (opts.mediaType !== 'all' && sub.type !== opts.mediaType) {
      return false
    }

    if (opts.state !== 'all') {
      const stateMeta = getSubscribeStateMeta(sub.state)
      if (opts.state === 'completed') {
        const progress = getSubscribeProgress(sub)
        const isCompleted =
          stateMeta.isHold ||
          (progress.total > 0 && progress.lack === 0 && progress.completed >= progress.total)
        if (!isCompleted) return false
      } else if (stateMeta.code !== opts.state) {
        return false
      }
    }

    if (kw) {
      const userNote = extractUserNote(sub).toLowerCase()
      const haystack = [
        sub.name,
        sub.keyword,
        sub.year,
        sub.username,
        sub.release_group,
        ...(sub.filter_groups || []),
        userNote,
      ]
        .filter(Boolean)
        .join(' ')
        .toLowerCase()
      if (!haystack.includes(kw)) return false
    }

    return true
  })

  return [...filtered].sort((a, b) => {
    if (opts.sortBy === 'date') {
      return toTimestampMs(b.date) - toTimestampMs(a.date)
    }
    if (opts.sortBy === 'lack_episode') {
      const lackA = getSubscribeProgress(a).lack
      const lackB = getSubscribeProgress(b).lack
      if (lackA !== lackB) return lackB - lackA
      return toTimestampMs(b.last_update || b.date) - toTimestampMs(a.last_update || a.date)
    }
    return toTimestampMs(b.last_update || b.date) - toTimestampMs(a.last_update || a.date)
  })
}

/**
 * 订阅选项常量（对齐旧版 MoviePilot-Neo `constants.ts`）。
 */
export const SUBSCRIBE_QUALITY_OPTIONS = [
  { value: '', label: '全部质量' },
  { value: 'Blu-?Ray.+VC-?1|Blu-?Ray.+AVC|UHD.+blu-?ray.+HEVC|MiniBD', label: '蓝光原盘' },
  { value: 'Remux', label: 'REMUX' },
  { value: 'Blu-?Ray', label: 'BluRay' },
  { value: 'UHD|UltraHD', label: 'UHD' },
  { value: 'WEB-?DL|WEB-?RIP', label: 'WEB-DL' },
  { value: 'HDTV', label: 'HDTV' },
  { value: '[Hx].?265|HEVC', label: 'H.265 / HEVC' },
  { value: '[Hx].?264|AVC', label: 'H.264 / AVC' },
]

export const SUBSCRIBE_RESOLUTION_OPTIONS = [
  { value: '', label: '全部分辨率' },
  { value: '4K|2160p|x2160', label: '4K / 2160p' },
  { value: '1080[pi]|x1080', label: '1080p' },
  { value: '720[pi]|x720', label: '720p' },
]

export const SUBSCRIBE_EFFECT_OPTIONS = [
  { value: '', label: '全部特效' },
  { value: 'Dolby[\\s.]+Vision|DOVI|[\\s.]+DV[\\s.]+', label: '杜比视界 (DoVi)' },
  { value: 'Dolby[\\s.]*\\+?Atmos|Atmos', label: '杜比全景声 (Atmos)' },
  { value: '[\\s.]+HDR[\\s.]+|HDR10|HDR10\\+', label: 'HDR / HDR10+' },
  { value: '[\\s.]+SDR[\\s.]+', label: 'SDR' },
]

export const SUBSCRIBE_VARIANT_TYPE_OPTIONS = [
  { value: 'Plus', label: '加更 (Plus)' },
  { value: 'Pure', label: '纯享 (Pure)' },
  { value: 'Special', label: '特辑 (Special)' },
  { value: 'Pilot', label: '先导 (Pilot)' },
  { value: 'Extra', label: '花絮 (Extra)' },
  { value: 'Egg', label: '彩蛋 (Egg)' },
  { value: 'SideStory', label: '番外 (SideStory)' },
  { value: 'Live', label: '直播 (Live)' },
  { value: 'Preview', label: '预告 (Preview)' },
  { value: 'Backstage', label: '幕后 (Backstage)' },
  { value: 'VIP', label: '会员版 (VIP)' },
]

/**
 * 通用 PUT /api/v1/subscribe/{id} 严格拒绝的受保护归属与运行态顶层字段集合（与后端 routes_subscribe.go 对齐）。
 */
export const PROTECTED_SUBSCRIBE_UPDATE_FIELDS = [
  'username',
  'decision_summary',
  'completed_episodes',
  'completed_variants',
  'missing_episodes',
  'existing_rel_paths',
  'episode_priority',
  'current_priority',
  'version_progress',
  'last_update',
  'in_flight_episodes',
  'search_status',
  'best_version_satisfied',
  'best_version_satisfied_episodes',
  'archive_reason',
  'date',
] as const

/**
 * 通用 PUT /api/v1/subscribe/{id} 中 note 对象内禁止提交的运行态子键集合。
 */
export const PROTECTED_SUBSCRIBE_UPDATE_NOTE_KEYS = [
  'missing_episodes',
  'completed_episodes',
  'completed_variants',
  'existing_rel_paths',
  'rss_unlocked_episodes',
  'early_release',
  'early_release_days',
  'main_completed_at',
  'top_tier_reached',
  'backfill_fields',
  'best_version_satisfied_episodes',
  'best_version_satisfied_episodes_by_version',
  'best_version_started_at',
  'best_version_last_upgrade_at',
  'best_version_elapsed_seconds',
  'best_version_paused_at',
  'archive_reason',
] as const

const PROTECTED_TOP_FIELD_SET = new Set<string>(PROTECTED_SUBSCRIBE_UPDATE_FIELDS)
const PROTECTED_NOTE_KEY_SET = new Set<string>(PROTECTED_SUBSCRIBE_UPDATE_NOTE_KEYS)

/**
 * 清理 PUT /api/v1/subscribe 载荷：剥离全部受保护运行态字段、username 与 note 运行态子键，
 * 避免编辑弹窗或快捷更新因携带 GET 返回的只读/运行态字段触发后端 422 拒绝。
 */
export function sanitizeSubscribeUpdatePayload<T extends Record<string, unknown>>(payload: T): Record<string, unknown> {
  const out: Record<string, unknown> = {}
  for (const [key, value] of Object.entries(payload)) {
    if (PROTECTED_TOP_FIELD_SET.has(key)) {
      continue
    }
    if (key === 'note') {
      if (Array.isArray(value)) {
        continue
      }
      if (value && typeof value === 'object') {
        const cleanNote: Record<string, unknown> = {}
        for (const [nk, nv] of Object.entries(value as Record<string, unknown>)) {
          if (!PROTECTED_NOTE_KEY_SET.has(nk)) {
            cleanNote[nk] = nv
          }
        }
        if (Object.keys(cleanNote).length > 0) {
          out.note = cleanNote
        }
        continue
      }
    }
    out[key] = value
  }
  return out
}
