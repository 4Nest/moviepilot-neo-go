import { useCallback, useMemo, useRef, useState } from 'react'
import { Link, useNavigate, useParams, useSearchParams } from 'react-router-dom'
import { useInfiniteQuery, useQuery } from '@tanstack/react-query'
import { AlertTriangle, ArrowLeft, Film, RefreshCw, Search, User } from 'lucide-react'
import {
  Badge,
  Button,
  EmptyState,
  HeaderTab,
  InfiniteScrollSentinel,
  ProgressiveGrid,
  QueryErrorState,
  Skeleton,
  TextReveal,
  ToggleGroup,
} from '@/design-system'
import { api } from '@/lib/api/client'
import { getResponsePaginationMeta } from '@/lib/api/responseMeta'
import { formatDepartmentLabel } from '@/lib/displayLabels'
import { resolveMediaImageUrl } from '@/lib/mediaImage'
import type { PersonItem, SubscribeItem } from '@/lib/api/types'
import { SubscribeFormDialog } from '@/features/subscribe/SubscribeFormDialog'
import { useOpenEditAfterAddSubscribe, useQuickMovieSubscribe } from '@/features/subscribe/subscribePreferences'
import { useUIStore } from '@/stores/uiStore'
import {
  type ExtendedMediaItem,
  MediaCard,
  buildSubscribedMediaKeySet,
  findMatchingSubscribe,
  isMediaInSubscribedSet,
  normalizeMediaTypeText,
  resolveMediaRouteId,
} from './MediaCard'
import { SubscribeSeasonDialog } from './SubscribeSeasonDialog'
import { buildKeywordResourceSearchHref } from './mediaHref'

export type MediaBrowseSource = 'themoviedb' | 'douban' | 'bangumi' | 'anilist'
export type MediaBrowseType = 'media' | 'collection' | 'person'

const BROWSE_SOURCE_TABS: Array<{ value: MediaBrowseSource; label: string }> = [
  { value: 'themoviedb', label: 'TheMovieDb' },
  { value: 'douban', label: '豆瓣' },
  { value: 'bangumi', label: 'Bangumi' },
  { value: 'anilist', label: 'AniList' },
]

const ALLOWED_BROWSE_API_PREFIXES = new Set([
  'media',
  'recommend',
  'discover',
  'tmdb',
  'douban',
  'bangumi',
  'anilist',
])

/**
 * 严格校验 `/browse/*` 路由通配段，仅允许站内相对影视浏览 API 路径，
 * 拒绝含协议头（`http:`/`https:`）、协议相对（`//`）、反斜杠、路径穿越或未知前缀的不可信输入。
 */
export function sanitizeBrowseApiPath(raw?: string | null): string | null {
  const trimmed = (raw || '').trim()
  if (!trimmed) return 'media/search'
  if (
    trimmed.startsWith('/') ||
    trimmed.includes('://') ||
    trimmed.includes('//') ||
    trimmed.includes(':') ||
    trimmed.includes('\\') ||
    trimmed.includes('?') ||
    trimmed.includes('#')
  ) {
    return null
  }
  for (let i = 0; i < trimmed.length; i += 1) {
    const code = trimmed.charCodeAt(i)
    if (code <= 0x1f || code === 0x7f) return null
  }
  const segments = trimmed.split('/')
  if (segments.length === 0) return null
  for (const seg of segments) {
    if (!seg || seg === '.' || seg === '..' || !/^[A-Za-z0-9._-]+$/.test(seg)) {
      return null
    }
  }
  if (!ALLOWED_BROWSE_API_PREFIXES.has(segments[0].toLowerCase())) {
    return null
  }
  return segments.join('/')
}

function normalizeBrowseSource(raw?: string | null): MediaBrowseSource {
  const v = (raw || '').trim().toLowerCase()
  if (v === 'douban') return 'douban'
  if (v === 'bangumi') return 'bangumi'
  if (v === 'anilist') return 'anilist'
  return 'themoviedb'
}

function normalizeBrowseType(raw?: string | null): MediaBrowseType {
  const v = (raw || '').trim().toLowerCase()
  if (v === 'person') return 'person'
  if (v === 'collection') return 'collection'
  return 'media'
}

interface BrowseMediaItem extends ExtendedMediaItem {
  exists?: boolean
}

function getBrowseItemIdentity(item: BrowseMediaItem | PersonItem, isPerson: boolean, source: MediaBrowseSource): string {
  if (isPerson) {
    const p = item as PersonItem
    return `person:${p.source || source}:${p.id ?? p.name ?? ''}`
  }
  const m = item as BrowseMediaItem
  return `media:${resolveMediaRouteId(m, source === 'themoviedb' ? 'tmdb' : source)}:${m.year || ''}:${m.title || ''}`
}

/**
 * 1:1 复刻旧版 `PersonCard.vue` 的 2:3 肖像卡片（用于人物搜索结果页）。
 */
function BrowsePersonCard({ person, fallbackSource }: { person: PersonItem; fallbackSource: MediaBrowseSource }) {
  const [imgFailed, setImgFailed] = useState(false)
  const personSource = person.source || fallbackSource
  const targetId = person.id ?? person.name ?? ''
  const href = `/person/${encodeURIComponent(String(targetId))}?source=${encodeURIComponent(personSource)}`
  const name = person.name || person.original_name || '未知人物'
  const subtitle =
    formatDepartmentLabel(person.known_for_department) || person.character || person.original_name || ''
  const avatarUrl =
    resolveMediaImageUrl(person.profile_path || (person as PersonItem & { poster_path?: string }).poster_path, 'w342') || ''

  return (
    <Link to={href} className="group flex flex-col w-full select-none">
      <div className="relative aspect-[2/3] w-full rounded-[12px] overflow-hidden bg-[var(--surface-recessed)] border border-[var(--border-hairline)] [box-shadow:var(--card-shadow)] group-hover:-translate-y-0.5 group-hover:border-[var(--border-strong)] group-hover:[box-shadow:var(--card-hover-shadow)] transition-[transform,border-color,box-shadow] duration-200 flex items-center justify-center">
        {avatarUrl && !imgFailed ? (
          <img
            src={avatarUrl}
            alt={name}
            loading="lazy"
            referrerPolicy="no-referrer"
            onError={() => setImgFailed(true)}
            className="w-full h-full object-cover transition-transform duration-300 group-hover:scale-[1.035]"
          />
        ) : (
          <div className="flex flex-col items-center gap-1.5 text-[var(--fg-muted)]">
            <User className="h-9 w-9 opacity-50" />
            <span className="text-xs font-semibold">{name.slice(0, 2)}</span>
          </div>
        )}
      </div>
      <div className="mt-2 px-0.5 text-center">
        <div
          title={name}
          className="text-sm font-semibold text-[var(--fg-primary)] truncate group-hover:text-[var(--accent-text)] transition-colors"
        >
          {name}
        </div>
        {subtitle && (
          <div
            title={subtitle}
            className="mt-0.5 mp-text-ui text-[var(--fg-muted)] truncate"
          >
            {subtitle}
          </div>
        )}
      </div>
    </Link>
  )
}

/**
 * 1:1 复刻旧版 MoviePilot-Neo `browse.vue` + `MediaCardListView` / `PersonCardListView`：
 * 顶栏 `HeaderTab` 切换数据源（TheMovieDb / 豆瓣 / Bangumi / AniList）+ 右侧「直搜站点资源」快捷按钮；
 * 主体以 `ProgressiveGrid(minItemWidth=144, gap=16)` 复用 `MediaCard` 展示带海报/年份/评分/已入库绿勾的影视卡片，
 * 支持分页加载更多、一键订阅以及悬停精准跳转 `/resource?mediaid=...&type=...&title=...&year=...`。
 */
export default function MediaBrowsePage() {
  const { '*': splat = '' } = useParams()
  const [searchParams, setSearchParams] = useSearchParams()
  const navigate = useNavigate()
  const privacyMode = useUIStore(s => s.privacyMode)

  const title = (searchParams.get('title') || searchParams.get('keyword') || searchParams.get('q') || '').trim()
  const searchType = normalizeBrowseType(searchParams.get('type'))
  const source = normalizeBrowseSource(searchParams.get('source'))
  const safeApiPath = sanitizeBrowseApiPath(splat)
  const isInvalidBrowsePath = safeApiPath === null
  const apiPath = safeApiPath ?? ''
  const isMediaSearchRoute = apiPath === 'media/search'
  const isPersonMode = searchType === 'person'

  const [subTarget, setSubTarget] = useState<ExtendedMediaItem | null>(null)
  const [editingSub, setEditingSub] = useState<SubscribeItem | null>(null)
  const [seasonSubTarget, setSeasonSubTarget] = useState<ExtendedMediaItem | null>(null)
  const { openEditAfterAdd } = useOpenEditAfterAddSubscribe()
  const { quickSubscribeMovie } = useQuickMovieSubscribe()

  const subscribesQ = useQuery({
    queryKey: ['subscribe', 'list', 'for-cards'],
    queryFn: async () => {
      const res = await api.get<SubscribeItem[]>('subscribe/')
      return Array.isArray(res) ? res : []
    },
    staleTime: 60_000,
    retry: false,
  })

  const subscribedKeys = useMemo(() => buildSubscribedMediaKeySet(subscribesQ.data), [subscribesQ.data])

  const subscribeActionDepsRef = useRef({
    subscribes: subscribesQ.data,
    openEditAfterAdd,
    quickSubscribeMovie,
  })
  subscribeActionDepsRef.current = {
    subscribes: subscribesQ.data,
    openEditAfterAdd,
    quickSubscribeMovie,
  }

  const handleCardSubscribe = useCallback((media: ExtendedMediaItem) => {
    const { subscribes, openEditAfterAdd: openEdit, quickSubscribeMovie: quickSub } =
      subscribeActionDepsRef.current
    const matched = findMatchingSubscribe(media, subscribes)
    if (matched) {
      setSubTarget(null)
      setSeasonSubTarget(null)
      setEditingSub(matched)
    } else if (normalizeMediaTypeText(media.type) === '电视剧') {
      setEditingSub(null)
      setSubTarget(null)
      setSeasonSubTarget({ ...media, type: '电视剧' })
    } else if (openEdit) {
      setEditingSub(null)
      setSeasonSubTarget(null)
      setSubTarget(media)
    } else {
      void quickSub(media)
    }
  }, [])

  const canQuery = !isInvalidBrowsePath && (isMediaSearchRoute ? Boolean(title) : Boolean(apiPath))
  const isBangumiCalendarRoute = apiPath.includes('bangumi_calendar') || apiPath.includes('bangumi/calendar')

  const listQuery = useInfiniteQuery({
    queryKey: ['browse', 'results', apiPath, title, searchType, source],
    initialPageParam: 1,
    queryFn: async ({ pageParam }) => {
      const pageNum = typeof pageParam === 'number' ? pageParam : 1
      const params: Record<string, string | number | undefined> = {
        page: pageNum,
      }
      if (isMediaSearchRoute) {
        params.title = title
        params.type = searchType
        params.source = source
      } else {
        searchParams.forEach((val, key) => {
          if (key !== 'page' && val) params[key] = val
        })
      }
      type BrowsePayload = Array<BrowseMediaItem | PersonItem> | { data?: Array<BrowseMediaItem | PersonItem> }
      const rawPayload = await api.get<BrowsePayload>(apiPath, params)
      const meta = getResponsePaginationMeta(rawPayload)
      const items = Array.isArray(rawPayload)
        ? rawPayload.filter(Boolean)
        : Array.isArray(rawPayload?.data)
          ? rawPayload.data.filter(Boolean)
          : []
      return {
        items,
        total: meta?.total,
        pageLimit: meta?.pageLimit,
        maxOffset: meta?.maxOffset,
      }
    },
    getNextPageParam: (lastPage, allPages) => {
      if (isBangumiCalendarRoute) return undefined
      const items = Array.isArray(lastPage?.items) ? lastPage.items : []
      if (items.length === 0) return undefined
      const loadedCount = allPages.reduce((sum, p) => sum + (Array.isArray(p?.items) ? p.items.length : 0), 0)
      if (typeof lastPage.maxOffset === 'number' && lastPage.maxOffset > 0) {
        const step = typeof lastPage.pageLimit === 'number' && lastPage.pageLimit > 0 ? lastPage.pageLimit : 20
        if (allPages.length * step >= lastPage.maxOffset || loadedCount >= lastPage.maxOffset) {
          return undefined
        }
      }
      if (typeof lastPage.total === 'number' && lastPage.total >= 0) {
        if (loadedCount >= lastPage.total) return undefined
      } else if (typeof lastPage.pageLimit === 'number' && lastPage.pageLimit > 0) {
        if (items.length < lastPage.pageLimit) return undefined
      } else if (items.length < 10) {
        return undefined
      }
      if (allPages.length >= 2) {
        const prevKeys = new Set<string>()
        for (let i = 0; i < allPages.length - 1; i++) {
          for (const it of allPages[i].items) prevKeys.add(getBrowseItemIdentity(it, isPersonMode, source))
        }
        const hasFresh = items.some(it => !prevKeys.has(getBrowseItemIdentity(it, isPersonMode, source)))
        if (!hasFresh) return undefined
      }
      return allPages.length + 1
    },
    enabled: canQuery,
    staleTime: 60_000,
  })

  const accumulated = useMemo(() => {
    const pages = listQuery.data?.pages || []
    const seen = new Set<string>()
    const merged: Array<BrowseMediaItem | PersonItem> = []
    for (const p of pages) {
      if (!Array.isArray(p?.items)) continue
      for (const item of p.items) {
        const key = getBrowseItemIdentity(item, isPersonMode, source)
        if (!seen.has(key)) {
          seen.add(key)
          merged.push(item)
        }
      }
    }
    return merged
  }, [listQuery.data, isPersonMode, source])

  const handleSourceChange = (nextSource: string) => {
    const normalized = normalizeBrowseSource(nextSource)
    setSearchParams(prev => {
      const next = new URLSearchParams(prev)
      next.set('source', normalized)
      return next
    })
  }

  const directSiteSearchHref = useMemo(() => buildKeywordResourceSearchHref(title), [title])

  const headingSuffix =
    searchType === 'person' ? '人物搜索' : searchType === 'collection' ? '合集搜索' : '搜索结果'
  const headingTitle = isMediaSearchRoute
    ? title
      ? `“${title}” · ${headingSuffix}`
      : '影视搜索'
    : title || '推荐榜单'
  const fallbackCardSource = source === 'themoviedb' ? 'tmdb' : source
  const loadedPageCount = listQuery.data?.pages.length || 1
  const hasMore = Boolean(listQuery.hasNextPage)

  return (
    <div className="space-y-4">
      {/* 仅在搜索路由渲染数据源切换 HeaderTab；榜单「更多」路由不展示无关切源栏 */}
      {isMediaSearchRoute && (
        <HeaderTab
          heading={false}
          items={BROWSE_SOURCE_TABS}
          value={source}
          onChange={handleSourceChange}
          append={
            title ? (
              <Button asChild size="sm" variant="secondary">
                <Link to={directSiteSearchHref}>
                  <Search className="h-3.5 w-3.5" />
                  <span>直搜站点资源</span>
                </Link>
              </Button>
            ) : undefined
          }
        />
      )}

      {/* 简洁标题行 + 结果数徽章（榜单路由展示榜单名与返回推荐入口） */}
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-2 min-w-0">
          {!isMediaSearchRoute && (
            <Button
              size="sm"
              variant="secondary"
              onClick={() => navigate('/recommend')}
              className="mp-touch-target shrink-0"
            >
              <ArrowLeft className="h-3.5 w-3.5" />
              <span>返回推荐</span>
            </Button>
          )}
          <TextReveal
            as="h1"
            by="char"
            text={headingTitle}
            className="text-[20px] font-semibold tracking-[-0.02em] text-[var(--fg-primary)] leading-7 truncate"
          />
          {!listQuery.isLoading && accumulated.length > 0 && (
            <Badge tone="neutral">{accumulated.length} 项</Badge>
          )}
        </div>
        {isMediaSearchRoute && title && (
          <ToggleGroup<MediaBrowseType>
            type="single"
            size="sm"
            variant="tray"
            aria-label="搜索结果类别"
            value={searchType}
            onChange={next => {
              if (!next) return
              setSearchParams(prev => {
                const updated = new URLSearchParams(prev)
                updated.set('type', next)
                return updated
              })
            }}
            items={[
              { value: 'media', label: '影视' },
              { value: 'collection', label: '合集' },
              { value: 'person', label: '人物' },
            ]}
          />
        )}
      </div>

      {/* 主体网格区域 */}
      {isInvalidBrowsePath ? (
        <EmptyState
          icon={<AlertTriangle className="h-8 w-8" />}
          title="无效的浏览路径"
          description="该浏览地址不受支持或包含非法路径段，请返回推荐页重新进入。"
          action={
            <Button variant="secondary" size="sm" onClick={() => navigate('/recommend')}>
              返回推荐
            </Button>
          }
        />
      ) : !canQuery ? (
        <EmptyState
          icon={<Film className="h-8 w-8" />}
          title="请输入搜索关键词"
          description="在顶部搜索栏输入影视片名、合集或演员姓名回车，即可在此浏览媒体海报并精准搜索站点资源。"
          action={
            <Button variant="secondary" size="sm" onClick={() => navigate('/discover')}>
              前往探索发现
            </Button>
          }
        />
      ) : listQuery.isLoading ? (
        <ProgressiveGrid minItemWidth={144} gap={16}>
          {Array.from({ length: 18 }).map((_, idx) => (
            <Skeleton key={idx} className="aspect-[2/3] w-full rounded-[12px]" />
          ))}
        </ProgressiveGrid>
      ) : listQuery.isError && accumulated.length === 0 ? (
        <QueryErrorState
          title="加载影视列表失败"
          error={listQuery.error}
          onRetry={() => void listQuery.refetch()}
          retrying={listQuery.isFetching}
        />
      ) : accumulated.length === 0 ? (
        <EmptyState
          icon={isPersonMode ? <User className="h-8 w-8" /> : <Film className="h-8 w-8" />}
          title={isMediaSearchRoute ? '未找到匹配的影视条目' : '该榜单暂无可展示内容'}
          description={
            isMediaSearchRoute
              ? privacyMode
                ? `在当前数据源下暂未查到相关${searchType === 'person' ? '人物' : searchType === 'collection' ? '合集' : '影视'}，可切换上方数据源或直接检索站点资源。`
                : `在当前数据源下暂未查到与“${title}”相关的${searchType === 'person' ? '人物' : searchType === 'collection' ? '合集' : '影视'}，可切换上方数据源或直接检索站点资源。`
              : '当前推荐榜单暂无返回条目，可返回推荐页查看其他榜单。'
          }
          action={
            isMediaSearchRoute ? (
              <Button asChild variant="primary" size="sm">
                <Link to={directSiteSearchHref}>
                  <Search className="h-3.5 w-3.5" />
                  <span>直搜站点资源</span>
                </Link>
              </Button>
            ) : (
              <Button variant="secondary" size="sm" onClick={() => navigate('/recommend')}>
                <ArrowLeft className="h-3.5 w-3.5" />
                返回推荐
              </Button>
            )
          }
        />
      ) : (
        <>
          <ProgressiveGrid minItemWidth={144} gap={16}>
            {isPersonMode
              ? (accumulated as PersonItem[]).map((person, idx) => (
                  <BrowsePersonCard
                    key={`${getBrowseItemIdentity(person, true, source)}-${idx}`}
                    person={person}
                    fallbackSource={source}
                  />
                ))
              : (accumulated as BrowseMediaItem[]).map(item => (
                  <MediaCard
                    key={getBrowseItemIdentity(item, false, source)}
                    item={item}
                    fallbackSource={fallbackCardSource}
                    subscribed={isMediaInSubscribedSet(item, subscribedKeys)}
                    exists={Boolean(item.exists)}
                    onSubscribe={handleCardSubscribe}
                  />
                ))}
          </ProgressiveGrid>

          {listQuery.isFetchNextPageError ? (
            <div className="mp-well px-3.5 py-2.5 flex items-center justify-between gap-3 text-xs">
              <span className="inline-flex items-center gap-1.5 text-[var(--status-err)] min-w-0">
                <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
                <span className="truncate">
                  加载第 {loadedPageCount + 1} 页失败：
                  {listQuery.error instanceof Error && listQuery.error.message
                    ? listQuery.error.message
                    : '网络请求异常'}
                </span>
              </span>
              <Button
                size="xs"
                variant="secondary"
                loading={listQuery.isFetchingNextPage}
                onClick={() => void listQuery.fetchNextPage()}
                className="shrink-0"
              >
                {!listQuery.isFetchingNextPage && <RefreshCw className="h-3 w-3" />}
                重试翻页
              </Button>
            </div>
          ) : (
            <InfiniteScrollSentinel
              hasMore={hasMore}
              isLoadingMore={listQuery.isFetchingNextPage}
              onLoadMore={() => {
                void listQuery.fetchNextPage()
              }}
              loadedCount={accumulated.length}
              nextPageNumber={loadedPageCount + 1}
            />
          )}
        </>
      )}

      {/* 电视剧分季多选订阅弹窗 */}
      {seasonSubTarget && (
        <SubscribeSeasonDialog
          open={Boolean(seasonSubTarget)}
          onOpenChange={open => {
            if (!open) setSeasonSubTarget(null)
          }}
          media={seasonSubTarget}
          subscribes={subscribesQ.data}
          onOpenEdit={sub => {
            setSubTarget(null)
            setEditingSub(sub)
          }}
        />
      )}

      {/* 一键订阅 / 编辑已有订阅弹窗 */}
      <SubscribeFormDialog
        open={Boolean(subTarget || editingSub)}
        onOpenChange={open => {
          if (!open) {
            setSubTarget(null)
            setEditingSub(null)
          }
        }}
        subscribe={editingSub}
        media={editingSub ? undefined : subTarget || undefined}
      />
    </div>
  )
}
