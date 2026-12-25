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
import { attachResponsePaginationMeta } from '@/lib/api/responseMeta'
import DiscoverPage, {
  BANGUMI_SEARCH_MAX_OFFSET,
  getDiscoverExpectedPageSize,
  isBangumiDecadeYear,
  isBangumiSearchRoute,
  resolveDiscoverNextPageParam,
  type DiscoverPageBatch,
} from '../DiscoverPage'
import { clearDiscoverSession } from '../discoverSession'
import RecommendPage, {
  RECOMMEND_BANGUMI_CALENDAR_MAX_ITEMS,
  selectRecommendBangumiCalendarItems,
} from '../RecommendPage'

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
    post: vi.fn(async () => ({ success: true })),
    postForm: vi.fn(async () => ({})),
    delete: vi.fn(async () => ({ success: true })),
  },
}))

const mockedGet = vi.mocked(api.get)

function createTestQueryClient() {
  return new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
}

function buildItems(startId: number, count: number) {
  return Array.from({ length: count }, (_, idx) => {
    const id = startId + idx
    return {
      source: 'bangumi',
      type: '电视剧',
      title: `测试番剧-${id}`,
      year: '2026',
      bangumi_id: id,
      rank: id,
      vote_average: 8.1,
      genres: ['TV', '科幻'],
    }
  })
}

describe('Bangumi 探索年代/季度、热度评分榜、50/20 双轨分页与推荐页每日放送优化 (Issue #311)', () => {
  let headerSlot: HTMLDivElement | null = null

  beforeEach(() => {
    window.localStorage.clear()
    window.sessionStorage.clear()
    clearDiscoverSession()
    mockedGet.mockReset()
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

  it('双轨分流判定与 50/20 分页及 1000 条上限止步规则精确生效', () => {
    expect(isBangumiDecadeYear('2020s')).toBe(true)
    expect(isBangumiDecadeYear('1980s')).toBe(true)
    expect(isBangumiDecadeYear('2026')).toBe(false)

    // 索引轨（rank/date + 单年/不限）：每页 50
    expect(isBangumiSearchRoute('rank', '', '')).toBe(false)
    expect(isBangumiSearchRoute('date', '2026', '')).toBe(false)
    expect(getDiscoverExpectedPageSize('bangumi', 'index', false)).toBe(50)

    // 搜索轨（heat/score 或年代区间或季度）：每页 20
    expect(isBangumiSearchRoute('heat', '', '')).toBe(true)
    expect(isBangumiSearchRoute('score', '', '')).toBe(true)
    expect(isBangumiSearchRoute('rank', '2020s', '')).toBe(true)
    expect(isBangumiSearchRoute('rank', '2026', 'SPRING')).toBe(true)
    expect(getDiscoverExpectedPageSize('bangumi', 'index', true)).toBe(20)

    // 索引轨无 total 时 49 条 < 50 立即止步；50 条继续
    const idx49: DiscoverPageBatch = { items: buildItems(1, 49), pageSize: 50 }
    const idx50: DiscoverPageBatch = { items: buildItems(1, 50), pageSize: 50 }
    expect(resolveDiscoverNextPageParam(idx49, [idx49], 'bangumi', false)).toBeUndefined()
    expect(resolveDiscoverNextPageParam(idx50, [idx50], 'bangumi', false)).toBe(2)

    // 搜索轨达到 1000 条上限（第 50 页 × 20 = 1000）时即使 total=5000 也立即止步，不发第 51 页
    const pages50: DiscoverPageBatch[] = Array.from({ length: 50 }, (_, p) => ({
      items: buildItems(p * 20 + 1, 20),
      total: 5000,
      pageSize: 20,
      maxOffset: BANGUMI_SEARCH_MAX_OFFSET,
    }))
    expect(resolveDiscoverNextPageParam(pages50[48], pages50.slice(0, 49), 'bangumi', false)).toBe(50)
    expect(resolveDiscoverNextPageParam(pages50[49], pages50, 'bangumi', false)).toBeUndefined()
  })

  it('Bangumi 探索页支持年代/季度筛选，搜索轨禁用分类芯片且不传 cat，切回单年/排名后恢复', async () => {
    const calls: Array<{ path: string; params?: Record<string, unknown> }> = []
    mockedGet.mockImplementation(async (path: string, params?: Record<string, unknown>) => {
      if (path === 'subscribe/') return []
      calls.push({ path, params })
      const isSearch = params?.sort === 'heat' || params?.sort === 'score' || Boolean(params?.season) || String(params?.year || '').endsWith('s')
      return attachResponsePaginationMeta(buildItems(1, 2), {
        total: 2,
        pageLimit: isSearch ? 20 : 50,
        ...(isSearch ? { maxOffset: 1000 } : {}),
      })
    })

    render(
      <QueryClientProvider client={createTestQueryClient()}>
        <MemoryRouter initialEntries={['/discover?source=bangumi&bgm_cat=1']}>
          <DiscoverPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('测试番剧-1')).toBeInTheDocument()
    // 展开筛选栏
    fireEvent.click(screen.getByRole('button', { name: /^筛选/ }))

    // 初始索引模式：分类 TV 可用，且请求携带 cat=1
    const tvChip = screen.getByRole('button', { name: 'TV' })
    expect(tvChip).not.toBeDisabled()
    expect(calls.some(c => c.path === 'discover/bangumi' && c.params?.cat === '1')).toBe(true)

    // 点击年代 2020s：进入搜索轨，分类芯片禁用并展示说明，请求携带 year=2020s 且不带 cat
    fireEvent.click(screen.getByRole('button', { name: '2020s' }))
    await waitFor(() => {
      expect(screen.getByRole('button', { name: 'TV' })).toBeDisabled()
      expect(screen.getByText(/暂不支持精确分类/)).toBeInTheDocument()
      expect(
        calls.some(c => c.path === 'discover/bangumi' && c.params?.year === '2020s' && c.params?.cat === undefined),
      ).toBe(true)
    })

    // 点击「4月 · 春季」：从年代区间自动切换为当前单年份 + season=SPRING
    fireEvent.click(screen.getByRole('button', { name: '4月 · 春季' }))
    const currentYearStr = String(new Date().getFullYear())
    await waitFor(() => {
      expect(
        calls.some(
          c =>
            c.path === 'discover/bangumi' &&
            c.params?.year === currentYearStr &&
            c.params?.season === 'SPRING' &&
            c.params?.cat === undefined,
        ),
      ).toBe(true)
    })

    // 切回季度=全部（仍为当年单年 + rank）：回到索引轨，分类芯片恢复可用并重新携带 cat=1
    const allButtons = screen.getAllByRole('button', { name: '全部' })
    fireEvent.click(allButtons[allButtons.length - 1])
    await waitFor(() => {
      expect(screen.getByRole('button', { name: 'TV' })).not.toBeDisabled()
      expect(
        calls.some(
          c =>
            c.path === 'discover/bangumi' &&
            c.params?.year === currentYearStr &&
            c.params?.season === undefined &&
            c.params?.cat === '1',
        ),
      ).toBe(true)
    })
  })

  it('搜索榜触达上限（X-Max-Offset）后停止翻页并在底部展示简洁上限提示，不触发多余空请求', async () => {
    const requestedPages: number[] = []
    mockedGet.mockImplementation(async (path: string, params?: Record<string, unknown>) => {
      if (path === 'subscribe/') return []
      if (path === 'discover/bangumi') {
        const page = Number(params?.page ?? 1)
        requestedPages.push(page)
        // 模拟 maxOffset=40, pageLimit=20, total=2500（等价于生产 1000/20=50 页的缩比验证）
        return attachResponsePaginationMeta(buildItems((page - 1) * 20 + 1, 20), {
          total: 2500,
          pageLimit: 20,
          maxOffset: 40,
        })
      }
      return []
    })

    render(
      <QueryClientProvider client={createTestQueryClient()}>
        <MemoryRouter initialEntries={['/discover?source=bangumi&bgm_sort=heat']}>
          <DiscoverPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('测试番剧-1')).toBeInTheDocument()
    const loadMoreBtn = await screen.findByRole('button', { name: /加载更多（第 2 页）/ })
    fireEvent.click(loadMoreBtn)

    expect(await screen.findByText('测试番剧-40')).toBeInTheDocument()
    await waitFor(() => {
      expect(screen.queryByRole('button', { name: /加载更多/ })).not.toBeInTheDocument()
      expect(screen.getByText('当前筛选榜单最多展示前 40 条')).toBeInTheDocument()
    })
    expect(requestedPages).toEqual([1, 2])
  })

  it('selectRecommendBangumiCalendarItems 默认聚焦今日放送并按在看人数/真实排名排序，今日为空回退全周并限量', () => {
    const allWeek = [
      // 周一
      { title: '周一高人气', bangumi_id: 11, weekday: 1, rank: 12, extra: { weekday_id: 1, doing: 9000 } },
      // 周三（假设今日=周三）
      { title: '周三一般', bangumi_id: 31, weekday: 3, rank: 50, extra: { weekday_id: 3, doing: 800 } },
      { title: '周三最热', bangumi_id: 32, weekday: 3, rank: 0, extra: { weekday_id: 3, doing: 3500 } },
      { title: '周三同热度高排名', bangumi_id: 33, weekday: 3, rank: 15, extra: { weekday_id: 3, doing: 2000 } },
      { title: '周三同热度低排名', bangumi_id: 34, weekday: 3, rank: 88, extra: { weekday_id: 3, doing: 2000 } },
      { title: '周三同热度无排名', bangumi_id: 35, weekday: 3, rank: 0, extra: { weekday_id: 3, doing: 2000 } },
    ]

    const wedPicked = selectRecommendBangumiCalendarItems(allWeek, 3, 20)
    expect(wedPicked.showingToday).toBe(true)
    expect(wedPicked.subtitle).toContain('今日（周三）')
    expect(wedPicked.items.map(i => i.title)).toEqual([
      '周三最热',
      '周三同热度高排名',
      '周三同热度低排名',
      '周三同热度无排名',
      '周三一般',
    ])

    // 今日（周日=7）无数据时回退全部 7 天按 doing 降序并按 maxItems 裁剪
    const manyItems = Array.from({ length: 30 }, (_, idx) => ({
      title: `番剧-${idx + 1}`,
      bangumi_id: 100 + idx,
      weekday: (idx % 6) + 1, // 仅覆盖周一..周六，周日为空
      rank: idx + 1,
      extra: { weekday_id: (idx % 6) + 1, doing: (idx + 1) * 100 },
    }))
    const fallbackPicked = selectRecommendBangumiCalendarItems(manyItems, 7)
    expect(fallbackPicked.showingToday).toBe(false)
    expect(fallbackPicked.items).toHaveLength(RECOMMEND_BANGUMI_CALENDAR_MAX_ITEMS)
    expect(fallbackPicked.items[0].title).toBe('番剧-30')
    expect(fallbackPicked.items[19].title).toBe('番剧-11')
  })

  it('RecommendPage 每日放送横滑栏展示今日按在看热度排序条目并保留「更多」全周入口', async () => {
    const todayWd = new Date().getDay() || 7
    const otherWd = todayWd === 1 ? 2 : 1

    mockedGet.mockImplementation(async (path: string) => {
      if (path === 'recommend/bangumi_calendar') {
        return [
          {
            source: 'bangumi',
            type: '电视剧',
            title: '非今日高热度番',
            bangumi_id: 901,
            weekday: otherWd,
            extra: { weekday_id: otherWd, doing: 99999 },
          },
          {
            source: 'bangumi',
            type: '电视剧',
            title: '今日次热番',
            bangumi_id: 902,
            weekday: todayWd,
            extra: { weekday_id: todayWd, doing: 600 },
          },
          {
            source: 'bangumi',
            type: '电视剧',
            title: '今日最热番',
            bangumi_id: 903,
            weekday: todayWd,
            extra: { weekday_id: todayWd, doing: 4500 },
          },
        ]
      }
      if (path === 'user/config/Recommend') {
        return { success: true, data: { value: { 'Bangumi 每日放送': true } } }
      }
      return []
    })

    render(
      <QueryClientProvider client={createTestQueryClient()}>
        <MemoryRouter initialEntries={['/recommend']}>
          <RecommendPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('Bangumi 每日放送')).toBeInTheDocument()
    const hotCard = await screen.findByText('今日最热番')
    const subCard = await screen.findByText('今日次热番')
    expect(hotCard).toBeInTheDocument()
    expect(subCard).toBeInTheDocument()
    expect(screen.queryByText('非今日高热度番')).not.toBeInTheDocument()
    // 确认今日最热排在今日次热之前
    expect(hotCard.compareDocumentPosition(subCard) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
  })

  it('URL 直达互斥参数在初始化阶段自动归一化：年代区间清空季度，搜索轨下 date 归为 rank', async () => {
    const calls: Array<{ path: string; params?: Record<string, unknown> }> = []
    mockedGet.mockImplementation(async (path: string, params?: Record<string, unknown>) => {
      if (path === 'subscribe/') return []
      calls.push({ path, params })
      return attachResponsePaginationMeta(buildItems(1, 2), { total: 2, pageLimit: 20, maxOffset: 1000 })
    })

    // 1. 年代区间 + 季度 + date：自动清空 season 且 sort 归为 rank（防止触发后端 400 与 UI 排序文案错位）
    const firstRender = render(
      <QueryClientProvider client={createTestQueryClient()}>
        <MemoryRouter initialEntries={['/discover?source=bangumi&bgm_year=2020s&bgm_season=SPRING&bgm_sort=date']}>
          <DiscoverPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('测试番剧-1')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Bangumi 排序方式' })).toHaveTextContent('排名')
    expect(
      calls.some(
        c =>
          c.path === 'discover/bangumi' &&
          c.params?.year === '2020s' &&
          c.params?.season === undefined &&
          c.params?.sort === 'rank',
      ),
    ).toBe(true)

    firstRender.unmount()
    clearDiscoverSession()
    calls.length = 0

    // 2. 单年 + 季度 + date：保留 season=SPRING 且 sort 归为 rank
    render(
      <QueryClientProvider client={createTestQueryClient()}>
        <MemoryRouter initialEntries={['/discover?source=bangumi&bgm_year=2026&bgm_season=SPRING&bgm_sort=date']}>
          <DiscoverPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('测试番剧-1')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Bangumi 排序方式' })).toHaveTextContent('排名')
    expect(
      calls.some(
        c =>
          c.path === 'discover/bangumi' &&
          c.params?.year === '2026' &&
          c.params?.season === 'SPRING' &&
          c.params?.sort === 'rank',
      ),
    ).toBe(true)
  })
})
