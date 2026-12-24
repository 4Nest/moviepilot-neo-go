import { describe, expect, it, vi, beforeEach, afterEach } from 'vitest'

vi.hoisted(() => {
  const createMemoryStorage = () => {
    const map = new Map<string, string>()
    return {
      getItem: (k: string) => map.get(k) ?? null,
      setItem: (k: string, v: string) => {
        map.set(k, String(v))
      },
      removeItem: (k: string) => {
        map.delete(k)
      },
      clear: () => map.clear(),
      get length() {
        return map.size
      },
      key: (idx: number) => Array.from(map.keys())[idx] ?? null,
    }
  }
  if (typeof globalThis.localStorage?.getItem !== 'function') {
    Object.defineProperty(globalThis, 'localStorage', {
      configurable: true,
      value: createMemoryStorage(),
    })
  }
  if (typeof globalThis.sessionStorage?.getItem !== 'function') {
    Object.defineProperty(globalThis, 'sessionStorage', {
      configurable: true,
      value: createMemoryStorage(),
    })
  }
})

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { HEADER_TAB_SLOT_ID } from '@/design-system'
import { api } from '@/lib/api/client'
import DiscoverPage, {
  getDiscoverExpectedPageSize,
  parseTotalCountHeader,
  resolveCalendarItemWeekday,
  resolveDiscoverNextPageParam,
  type DiscoverPageBatch,
} from '../DiscoverPage'
import { clearDiscoverSession } from '../discoverSession'

vi.mock('@/lib/api/client', () => ({
  ApiError: class ApiError extends Error {
    status: number
    payload: unknown
    constructor(message: string, status: number, payload?: unknown) {
      super(message)
      this.status = status
      this.payload = payload
    }
  },
  api: {
    get: vi.fn(async () => []),
    getWithHeaders: vi.fn(),
    post: vi.fn(async () => ({ success: true })),
    postForm: vi.fn(async () => ({})),
    delete: vi.fn(async () => ({ success: true })),
  },
}))

const mockedGet = vi.mocked(api.get)
const mockedGetWithHeaders = vi.mocked(api.getWithHeaders)

function createTestQueryClient() {
  return new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
}

function buildBangumiItems(startId: number, count: number) {
  return Array.from({ length: count }, (_, idx) => {
    const id = startId + idx
    return {
      source: 'bangumi',
      type: '电视剧',
      title: `番剧-${id}`,
      year: '2026',
      bangumi_id: id,
      rank: idx === 0 ? 0 : id,
      vote_average: 7.8,
      genres: ['TV', '科幻'],
    }
  })
}

describe('Bangumi 每日放送星期筛选与分页末页判定 (Issue #310)', () => {
  let headerSlot: HTMLDivElement | null = null

  beforeEach(() => {
    window.localStorage.clear()
    window.sessionStorage.clear()
    clearDiscoverSession()
    mockedGet.mockReset()
    mockedGetWithHeaders.mockReset()
    mockedGet.mockResolvedValue([])

    headerSlot = document.createElement('div')
    headerSlot.id = HEADER_TAB_SLOT_ID
    document.body.appendChild(headerSlot)
  })

  afterEach(() => {
    cleanup()
    headerSlot?.remove()
    headerSlot = null
    clearDiscoverSession()
  })

  it('resolveCalendarItemWeekday 同时兼容顶层 weekday/air_weekday 与 extra.weekday_id/weekday_cn', () => {
    expect(resolveCalendarItemWeekday({ title: 'A', weekday: 3 })).toBe(3)
    expect(resolveCalendarItemWeekday({ title: 'B', air_weekday: 5 } as never)).toBe(5)
    expect(resolveCalendarItemWeekday({ title: 'C', extra: { weekday_id: 6 } })).toBe(6)
    expect(resolveCalendarItemWeekday({ title: 'D', extra: { weekday_id: '4' } })).toBe(4)
    expect(resolveCalendarItemWeekday({ title: 'E', extra: { weekday_cn: '星期日' } })).toBe(7)
    expect(resolveCalendarItemWeekday({ title: 'F', extra: { weekday_cn: '周二' } })).toBe(2)
    expect(resolveCalendarItemWeekday({ title: 'G', extra: { weekday_id: 9 } })).toBe(0)
  })

  it('parseTotalCountHeader 与 resolveDiscoverNextPageParam 准确判定末页消除多余空请求', () => {
    expect(parseTotalCountHeader(new Headers({ 'X-Total-Count': '35' }))).toBe(35)
    expect(parseTotalCountHeader(new Headers({ 'x-total-count': '0' }))).toBe(0)
    expect(parseTotalCountHeader(new Headers({ 'X-Total-Count': 'invalid' }))).toBeUndefined()

    // 1. 每日放送无分页，直接停止
    const calPage: DiscoverPageBatch = { items: buildBangumiItems(1, 35), total: 35, pageSize: 0 }
    expect(resolveDiscoverNextPageParam(calPage, [calPage], 'bangumi', true)).toBeUndefined()

    // 2. 恰好满页末页（20/20）：有 X-Total-Count 直接停止，不发第 2 页空请求
    const exactFullLast: DiscoverPageBatch = { items: buildBangumiItems(1, 20), total: 20, pageSize: 20 }
    expect(resolveDiscoverNextPageParam(exactFullLast, [exactFullLast], 'bangumi', false)).toBeUndefined()

    // 3. 多页场景（总计 35 条：第 1 页 20 条继续，第 2 页 15 条停止）
    const p1: DiscoverPageBatch = { items: buildBangumiItems(1, 20), total: 35, pageSize: 20 }
    const p2: DiscoverPageBatch = { items: buildBangumiItems(21, 15), total: 35, pageSize: 20 }
    expect(resolveDiscoverNextPageParam(p1, [p1], 'bangumi', false)).toBe(2)
    expect(resolveDiscoverNextPageParam(p2, [p1, p2], 'bangumi', false)).toBeUndefined()

    // 4. Bangumi 索引无 total 响应头时，10~19 条末页按 pageSize=20 准确停止（不再因旧硬编码 < 10 发空请求）
    const partialNoTotal: DiscoverPageBatch = {
      items: buildBangumiItems(1, 15),
      pageSize: getDiscoverExpectedPageSize('bangumi', 'index'),
    }
    expect(resolveDiscoverNextPageParam(partialNoTotal, [partialNoTotal], 'bangumi', false)).toBeUndefined()

    // 5. 非 Bangumi 源（TMDB / 豆瓣等）无 X-Total-Count 且单页返回 15 条时保留原安全兜底阈值 < 10，仍允许翻下一页
    const nonBangumiMidPage: DiscoverPageBatch = {
      items: buildBangumiItems(1, 15),
      pageSize: getDiscoverExpectedPageSize('douban', 'index'),
    }
    expect(resolveDiscoverNextPageParam(nonBangumiMidPage, [nonBangumiMidPage], 'douban', false)).toBe(2)
    expect(resolveDiscoverNextPageParam(nonBangumiMidPage, [nonBangumiMidPage], 'tmdb', false)).toBe(2)

    const nonBangumiShortLast: DiscoverPageBatch = {
      items: buildBangumiItems(1, 9),
      pageSize: getDiscoverExpectedPageSize('tmdb', 'index'),
    }
    expect(resolveDiscoverNextPageParam(nonBangumiShortLast, [nonBangumiShortLast], 'tmdb', false)).toBeUndefined()
  })

  it('每日放送仅返回 extra.weekday_id/weekday_cn 时点击周一～周日芯片立即准确过滤且无翻页请求', async () => {
    const allWeekItems = [
      {
        source: 'bangumi',
        type: '电视剧',
        title: '周一专属番',
        bangumi_id: 101,
        extra: { weekday_id: 1, weekday_cn: '星期一', doing: 1200 },
      },
      {
        source: 'bangumi',
        type: '电视剧',
        title: '周三专属番',
        bangumi_id: 301,
        extra: { weekday_id: 3, weekday_cn: '星期三', doing: 880 },
      },
      {
        source: 'bangumi',
        type: '电视剧',
        title: '周日专属番',
        bangumi_id: 701,
        extra: { weekday_cn: '星期日', doing: 990 },
      },
    ]

    const calls: Array<{ path: string; params?: Record<string, unknown> }> = []
    mockedGetWithHeaders.mockImplementation(async (path: string, params?: Record<string, unknown>) => {
      calls.push({ path, params })
      // 模拟即使接口返回全量 7 天条目，客户端 visibleItems 也能通过 extra.weekday_id/weekday_cn 精准过滤
      return {
        data: allWeekItems,
        headers: new Headers({ 'X-Total-Count': String(allWeekItems.length) }),
      }
    })

    render(
      <QueryClientProvider client={createTestQueryClient()}>
        <MemoryRouter initialEntries={['/discover?source=bangumi&bgm_mode=calendar&bgm_day=0']}>
          <DiscoverPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    // 初始“全部”展示全部 3 天条目，且不出现加载更多按钮
    expect(await screen.findByText('周一专属番')).toBeInTheDocument()
    expect(screen.getByText('周三专属番')).toBeInTheDocument()
    expect(screen.getByText('周日专属番')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /加载更多/ })).not.toBeInTheDocument()

    // 点击「周三」芯片：立即只展示周三条目，且请求携带 weekday=3
    fireEvent.click(screen.getByRole('button', { name: /^周三/ }))
    await waitFor(() => {
      expect(screen.getByText('周三专属番')).toBeInTheDocument()
      expect(screen.queryByText('周一专属番')).not.toBeInTheDocument()
      expect(screen.queryByText('周日专属番')).not.toBeInTheDocument()
    })
    expect(calls.some(c => c.path === 'discover/bangumi_calendar' && c.params?.weekday === 3)).toBe(true)

    // 点击「周日」芯片：仅含 extra.weekday_cn='星期日' 也能准确匹配
    fireEvent.click(screen.getByRole('button', { name: /^周日/ }))
    await waitFor(() => {
      expect(screen.getByText('周日专属番')).toBeInTheDocument()
      expect(screen.queryByText('周三专属番')).not.toBeInTheDocument()
    })
  })

  it('Bangumi 索引分页结合 X-Total-Count 在第 2 页（15/35）精准止步，且未上榜条目不显示 #0', async () => {
    const requestedPages: number[] = []
    mockedGetWithHeaders.mockImplementation(async (path: string, params?: Record<string, unknown>) => {
      if (path === 'discover/bangumi') {
        const page = Number(params?.page ?? 1)
        requestedPages.push(page)
        if (page === 1) {
          return {
            data: buildBangumiItems(1, 20),
            headers: new Headers({ 'X-Total-Count': '35' }),
          }
        }
        return {
          data: buildBangumiItems(21, 15),
          headers: new Headers({ 'X-Total-Count': '35' }),
        }
      }
      return { data: [], headers: new Headers() }
    })

    render(
      <QueryClientProvider client={createTestQueryClient()}>
        <MemoryRouter initialEntries={['/discover?source=bangumi']}>
          <DiscoverPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('番剧-1')).toBeInTheDocument()
    // 未上榜条目（rank=0）不应渲染 #0
    expect(screen.queryByText('#0')).not.toBeInTheDocument()

    // 第 1 页（20/35）应允许加载第 2 页
    const loadMoreBtn = await screen.findByRole('button', { name: /加载更多（第 2 页）/ })
    fireEvent.click(loadMoreBtn)

    expect(await screen.findByText('番剧-35')).toBeInTheDocument()
    // 第 2 页加载完后已达 35/35，不再展示加载更多按钮，也不发第 3 页空请求
    await waitFor(() => {
      expect(screen.queryByRole('button', { name: /加载更多/ })).not.toBeInTheDocument()
    })
    expect(requestedPages).toEqual([1, 2])
  })
})
