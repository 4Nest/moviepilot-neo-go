import { useCallback, useState } from 'react'
import { describe, expect, it, vi, beforeEach, afterEach } from 'vitest'

// 兜底补全 jsdom / Node localStorage 与 sessionStorage，确保 Zustand persist 与会话快照可用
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

import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { HEADER_TAB_SLOT_ID } from '@/design-system'
import { api } from '@/lib/api/client'
import type { SubscribeItem } from '@/lib/api/types'
import {
  SUBSCRIBE_OPEN_EDIT_QUERY_KEY,
  clearLocalOpenEditAfterAdd,
  writeLocalOpenEditAfterAdd,
} from '@/features/subscribe/subscribePreferences'
import DiscoverPage from '../DiscoverPage'
import MediaBrowsePage from '../MediaBrowsePage'
import { type ExtendedMediaItem, MediaCard, clearMediaExistsCache } from '../MediaCard'
import * as MediaSourceBadgeModule from '../MediaSourceBadge'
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
    get: vi.fn(),
    post: vi.fn(async () => ({ success: true, data: { id: 901 } })),
    postForm: vi.fn(async () => ({})),
    delete: vi.fn(async () => ({ success: true })),
  },
}))

vi.mock('@/features/subscribe/SubscribeFormDialog', () => ({
  SubscribeFormDialog: ({
    open,
    subscribe,
    media,
    onOpenChange,
  }: {
    open: boolean
    subscribe?: SubscribeItem | null
    media?: ExtendedMediaItem | null
    onOpenChange: (open: boolean) => void
  }) =>
    open ? (
      <div
        data-testid="mock-subscribe-dialog"
        data-mode={subscribe ? 'edit' : 'create'}
        data-sub-id={subscribe?.id ? String(subscribe.id) : ''}
        data-media-title={media?.title || subscribe?.name || ''}
      >
        <button type="button" onClick={() => onOpenChange(false)}>
          关闭弹窗
        </button>
      </div>
    ) : null,
}))

const mockedGet = vi.mocked(api.get)
const mockedPost = vi.mocked(api.post)

function createTestQueryClient() {
  return new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
}

function buildMoviePage(page: number, count = 12): ExtendedMediaItem[] {
  return Array.from({ length: count }, (_, idx) => {
    const seq = (page - 1) * count + idx + 1
    return {
      source: 'themoviedb',
      type: '电影',
      title: `探索影片 P${page}-#${seq}`,
      year: '2025',
      tmdb_id: 20000 + seq,
      vote_average: 8.1,
    }
  })
}

describe('DiscoverPage / MediaCard 翻页防重复渲染与回调稳定性 (Issue #341)', () => {
  let headerSlot: HTMLDivElement | null = null
  const originalIO = window.IntersectionObserver

  beforeEach(() => {
    window.localStorage.clear()
    window.sessionStorage.clear()
    clearDiscoverSession()
    clearMediaExistsCache()
    clearLocalOpenEditAfterAdd()
    mockedGet.mockReset()
    mockedPost.mockReset()
    mockedPost.mockResolvedValue({ success: true, data: { id: 901 } })

    headerSlot = document.createElement('div')
    headerSlot.id = HEADER_TAB_SLOT_ID
    document.body.appendChild(headerSlot)
  })

  afterEach(() => {
    cleanup()
    headerSlot?.remove()
    headerSlot = null
    window.IntersectionObserver = originalIO
    vi.restoreAllMocks()
    window.sessionStorage.clear()
    clearDiscoverSession()
    clearMediaExistsCache()
    clearLocalOpenEditAfterAdd()
  })

  it('MediaCard 使用 React.memo 后：追加新卡、单卡订阅变更或单卡数据更新时，未变化卡片渲染次数保持不变', () => {
    const renderCounts = new Map<string, number>()
    const origNormalize = MediaSourceBadgeModule.normalizeMediaSource
    vi.spyOn(MediaSourceBadgeModule, 'normalizeMediaSource').mockImplementation(src => {
      const key = String(src || '')
      renderCounts.set(key, (renderCounts.get(key) ?? 0) + 1)
      return origNormalize(src)
    })

    const initialItems: ExtendedMediaItem[] = [
      { source: 'card-101', type: '电影', title: 'Alpha', year: '2025', tmdb_id: 101, vote_average: 7.5 },
      { source: 'card-102', type: '电影', title: 'Beta', year: '2025', tmdb_id: 102, vote_average: 8.0 },
      { source: 'card-103', type: '电影', title: 'Gamma', year: '2025', tmdb_id: 103, vote_average: 8.5 },
    ]
    const extraItems: ExtendedMediaItem[] = [
      { source: 'card-104', type: '电影', title: 'Delta', year: '2025', tmdb_id: 104, vote_average: 7.8 },
      { source: 'card-105', type: '电影', title: 'Epsilon', year: '2025', tmdb_id: 105, vote_average: 8.2 },
    ]

    function Harness() {
      const [items, setItems] = useState<ExtendedMediaItem[]>(initialItems)
      const [subscribedIds, setSubscribedIds] = useState<Set<number>>(() => new Set())
      const [unrelatedTick, setUnrelatedTick] = useState(0)
      const handleSubscribe = useCallback((_media: ExtendedMediaItem) => {}, [])

      return (
        <div>
          <span data-testid="tick">{unrelatedTick}</span>
          <button type="button" onClick={() => setUnrelatedTick(v => v + 1)}>
            无关状态更新
          </button>
          <button type="button" onClick={() => setItems(prev => [...prev, ...extraItems])}>
            追加卡片
          </button>
          <button
            type="button"
            onClick={() =>
              setSubscribedIds(prev => {
                const next = new Set(prev)
                next.add(102)
                return next
              })
            }
          >
            订阅 Beta
          </button>
          <button
            type="button"
            onClick={() =>
              setItems(prev =>
                prev.map(it => (it.tmdb_id === 101 ? { ...it, title: 'Alpha Updated', vote_average: 9.4 } : it)),
              )
            }
          >
            更新 Alpha
          </button>
          {items.map(item => (
            <MediaCard
              key={String(item.tmdb_id)}
              item={item}
              fallbackSource="tmdb"
              fallbackType="电影"
              subscribed={subscribedIds.has(item.tmdb_id!)}
              onSubscribe={handleSubscribe}
            />
          ))}
        </div>
      )
    }

    render(
      <MemoryRouter>
        <Harness />
      </MemoryRouter>,
    )

    expect(renderCounts.get('card-101')).toBe(1)
    expect(renderCounts.get('card-102')).toBe(1)
    expect(renderCounts.get('card-103')).toBe(1)

    // 1. 父组件无关状态更新：0 张卡片重渲染
    fireEvent.click(screen.getByRole('button', { name: '无关状态更新' }))
    expect(screen.getByTestId('tick')).toHaveTextContent('1')
    expect(renderCounts.get('card-101')).toBe(1)
    expect(renderCounts.get('card-102')).toBe(1)
    expect(renderCounts.get('card-103')).toBe(1)

    // 2. 追加 2 张新卡片：原有 3 张卡片 0 次重渲染，仅新增 2 张各渲染 1 次
    fireEvent.click(screen.getByRole('button', { name: '追加卡片' }))
    expect(renderCounts.get('card-101')).toBe(1)
    expect(renderCounts.get('card-102')).toBe(1)
    expect(renderCounts.get('card-103')).toBe(1)
    expect(renderCounts.get('card-104')).toBe(1)
    expect(renderCounts.get('card-105')).toBe(1)

    // 3. 仅 Beta 订阅状态变更：仅 card-102 重渲染，其余 4 张均保持 1 次（0 次重渲染）
    fireEvent.click(screen.getByRole('button', { name: '订阅 Beta' }))
    expect(renderCounts.get('card-101')).toBe(1)
    expect(renderCounts.get('card-102')).toBeGreaterThan(1)
    expect(renderCounts.get('card-103')).toBe(1)
    expect(renderCounts.get('card-104')).toBe(1)
    expect(renderCounts.get('card-105')).toBe(1)
    const betaCountBeforeAlphaUpdate = renderCounts.get('card-102')!

    // 4. 仅 Alpha 媒体数据对象替换：仅 card-101 重渲染并展示新标题与评分，其余 4 张不变
    fireEvent.click(screen.getByRole('button', { name: '更新 Alpha' }))
    expect(renderCounts.get('card-101')).toBeGreaterThan(1)
    expect(renderCounts.get('card-102')).toBe(betaCountBeforeAlphaUpdate)
    expect(renderCounts.get('card-103')).toBe(1)
    expect(renderCounts.get('card-104')).toBe(1)
    expect(renderCounts.get('card-105')).toBe(1)
    expect(screen.getByText('Alpha Updated')).toBeInTheDocument()
    expect(screen.getByText('9.4')).toBeInTheDocument()
  })

  it('DiscoverPage 追加第 2 页与切换筛选栏时已加载卡片零重复渲染，同时保留键盘焦点与新卡入库检测', async () => {
    const qc = createTestQueryClient()
    const ioCallbacks = new Map<Element, IntersectionObserverCallback>()

    class FakeIntersectionObserver implements IntersectionObserver {
      readonly root = null
      readonly rootMargin = '0px'
      readonly thresholds = [0]
      private cb: IntersectionObserverCallback

      constructor(cb: IntersectionObserverCallback) {
        this.cb = cb
      }

      observe(target: Element) {
        ioCallbacks.set(target, this.cb)
      }

      unobserve(target: Element) {
        ioCallbacks.delete(target)
      }

      disconnect() {}

      takeRecords() {
        return []
      }
    }
    window.IntersectionObserver = FakeIntersectionObserver as unknown as typeof IntersectionObserver

    const page1 = buildMoviePage(1, 12)
    const page2 = buildMoviePage(2, 12)

    mockedGet.mockImplementation(async (path: string, params?: Record<string, unknown>) => {
      if (path === 'subscribe/') return []
      if (path.startsWith('user/config/')) return { data: { value: true } }
      if (path === 'mediaserver/exists') {
        return { exists: Number(params?.tmdbid) === page2[0].tmdb_id }
      }
      const page = Number(params?.page ?? 1)
      return page === 1 ? page1 : page2
    })

    const cardRenderSpy = vi.spyOn(MediaSourceBadgeModule, 'normalizeMediaSource')

    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/discover']}>
          <DiscoverPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    await screen.findByText('探索影片 P1-#1')
    await waitFor(() => {
      expect(document.querySelectorAll('[data-media-card]').length).toBe(12)
    })

    const countAfterPage1 = cardRenderSpy.mock.calls.length
    expect(countAfterPage1).toBe(12)

    // 聚焦到第 1 张卡片链接，验证后续父状态更新与翻页不会打断键盘焦点
    const firstCardLink = screen.getByRole('link', { name: '探索影片 P1-#1' })
    act(() => {
      firstCardLink.focus()
    })
    expect(document.activeElement).toBe(firstCardLink)
    // 聚焦展开该卡片遮罩（MediaCardInner + MediaSourceBadge 各调 1 次 normalizeMediaSource）
    const countAfterFocus = cardRenderSpy.mock.calls.length
    expect(countAfterFocus).toBe(14)

    // 展开/收起筛选面板：已挂载卡片 0 次重渲染
    const filterToggle = screen.getByRole('button', { name: /^筛选/ })
    fireEvent.click(filterToggle)
    expect(filterToggle).toHaveAttribute('aria-expanded', 'true')
    fireEvent.click(filterToggle)
    expect(filterToggle).toHaveAttribute('aria-expanded', 'false')
    expect(cardRenderSpy.mock.calls.length).toBe(countAfterFocus)

    // 追加第 2 页 12 张新卡片：仅 12 张新卡片渲染，原有 12 张卡片 0 次重渲染
    fireEvent.click(await screen.findByRole('button', { name: /加载更多（第 2 页）/ }))
    await screen.findByText('探索影片 P2-#13')
    await waitFor(() => {
      expect(document.querySelectorAll('[data-media-card]').length).toBe(24)
    })
    expect(cardRenderSpy.mock.calls.length - countAfterFocus).toBe(12)
    expect(document.activeElement).toBe(firstCardLink)

    // 验证第 2 页新增卡片进入视口后仍正常触发入库检测并显示已入库绿勾
    const newCardEl = document.querySelectorAll('[data-media-card]')[12]
    const newCardCb = ioCallbacks.get(newCardEl)
    expect(newCardCb).toBeDefined()
    act(() => {
      newCardCb?.(
        [{ isIntersecting: true, target: newCardEl } as IntersectionObserverEntry],
        {} as IntersectionObserver,
      )
    })

    await waitFor(() => {
      expect(newCardEl.querySelector('[title="已入库"]')).not.toBeNull()
    })
  })

  it('DiscoverPage 单张卡片订阅状态变化仅触发该卡片重渲染，且稳定回调无 stale closure', async () => {
    const qc = createTestQueryClient()
    writeLocalOpenEditAfterAdd(false)

    const page1 = buildMoviePage(1, 12)
    let currentSubscribes: SubscribeItem[] = []

    mockedGet.mockImplementation(async (path: string) => {
      if (path === 'subscribe/') return currentSubscribes
      if (path.startsWith('user/config/')) return { data: { value: false } }
      if (path === 'mediaserver/exists') return { exists: false }
      return page1
    })

    const cardRenderSpy = vi.spyOn(MediaSourceBadgeModule, 'normalizeMediaSource')

    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/discover']}>
          <DiscoverPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    await screen.findByText('探索影片 P1-#1')
    await waitFor(() => {
      expect(document.querySelectorAll('[data-media-card]').length).toBe(12)
    })
    // 等待配置与订阅初始查询稳定
    await waitFor(() => {
      expect(mockedGet).toHaveBeenCalledWith('subscribe/')
    })

    const baselineBeforeHover = cardRenderSpy.mock.calls.length

    // 1. 初始 openEditAfterAdd=false 且未订阅：点击第 1 张卡片订阅按钮应直接一键提交 POST subscribe/
    const cards = document.querySelectorAll('[data-media-card]')
    fireEvent.mouseEnter(cards[0])
    const subBtn1 = await screen.findByRole('button', { name: '订阅 探索影片 P1-#1' })
    fireEvent.click(subBtn1)

    await waitFor(() => {
      expect(mockedPost).toHaveBeenCalledWith(
        'subscribe/',
        expect.objectContaining({
          name: '探索影片 P1-#1',
          tmdbid: page1[0].tmdb_id,
          type: '电影',
        }),
      )
    })
    expect(screen.queryByTestId('mock-subscribe-dialog')).not.toBeInTheDocument()
    // 移出悬停后等待一键订阅触发的 subscribe/ 刷新落地，再采样单卡变更前的基线
    fireEvent.mouseLeave(cards[0])
    await waitFor(() => {
      const subCalls = mockedGet.mock.calls.filter(([p]) => p === 'subscribe/').length
      expect(subCalls).toBeGreaterThanOrEqual(2)
    })
    const countBeforeSubUpdate = cardRenderSpy.mock.calls.length
    expect(countBeforeSubUpdate).toBe(baselineBeforeHover + 3)

    // 2. 更新订阅列表仅新增第 1 张卡片订阅：仅第 1 张卡片重渲染，其余 11 张 0 次重渲染
    currentSubscribes = [
      {
        id: 777,
        name: '探索影片 P1-#1',
        year: '2025',
        type: '电影',
        tmdbid: page1[0].tmdb_id,
        state: 'R',
      },
    ]
    await act(async () => {
      qc.setQueryData(['subscribe', 'list', 'for-cards'], currentSubscribes)
    })
    await waitFor(() => {
      expect(cardRenderSpy.mock.calls.length - countBeforeSubUpdate).toBeGreaterThanOrEqual(1)
    })
    // 严格证明并非 12 张全量重渲染，仅涉及发生订阅翻转的 1 张卡片
    expect(cardRenderSpy.mock.calls.length - countBeforeSubUpdate).toBeLessThanOrEqual(2)

    // 3. 再次点击第 1 张卡片：展示「已订阅」且稳定回调读取最新 subscribesQ.data 打开编辑弹窗(id=777)
    fireEvent.mouseEnter(cards[0])
    const subscribedBtn1 = await screen.findByRole('button', { name: '已订阅 探索影片 P1-#1' })
    fireEvent.click(subscribedBtn1)

    const editDialog = await screen.findByTestId('mock-subscribe-dialog')
    expect(editDialog).toHaveAttribute('data-mode', 'edit')
    expect(editDialog).toHaveAttribute('data-sub-id', '777')

    fireEvent.click(screen.getByRole('button', { name: '关闭弹窗' }))
    expect(screen.queryByTestId('mock-subscribe-dialog')).not.toBeInTheDocument()

    // 4. 偏好 openEditAfterAdd 切换为 true：点击第 2 张未订阅卡片立即走新建编辑弹窗（无 stale closure）
    act(() => {
      qc.setQueryData(SUBSCRIBE_OPEN_EDIT_QUERY_KEY, true)
    })
    fireEvent.mouseEnter(cards[1])
    const subBtn2 = await screen.findByRole('button', { name: '订阅 探索影片 P1-#2' })
    fireEvent.click(subBtn2)

    const createDialog = await screen.findByTestId('mock-subscribe-dialog')
    expect(createDialog).toHaveAttribute('data-mode', 'create')
    expect(createDialog).toHaveAttribute('data-media-title', '探索影片 P1-#2')
    // 没有额外错误发起一键 POST subscribe/（排除 mediaserver/exists_batch 批量入库检测）
    const subscribePostCalls = mockedPost.mock.calls.filter(([path]) => path === 'subscribe/')
    expect(subscribePostCalls).toHaveLength(1)
  })

  it('MediaBrowsePage 无限翻页追加新卡片时，已挂载卡片同样不发生重复渲染', async () => {
    const qc = createTestQueryClient()
    const page1 = buildMoviePage(1, 12)
    const page2 = buildMoviePage(2, 12)

    mockedGet.mockImplementation(async (path: string, params?: Record<string, unknown>) => {
      if (path === 'subscribe/') return []
      if (path.startsWith('user/config/')) return { data: { value: true } }
      const page = Number(params?.page ?? 1)
      return page === 1 ? page1 : page2
    })

    const cardRenderSpy = vi.spyOn(MediaSourceBadgeModule, 'normalizeMediaSource')

    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/browse/recommend/tmdb_movies?title=%E7%83%AD%E9%97%A8%E7%94%B5%E5%BD%B1']}>
          <Routes>
            <Route path="/browse/*" element={<MediaBrowsePage />} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    )

    await screen.findByText('探索影片 P1-#1')
    await waitFor(() => {
      expect(document.querySelectorAll('[data-media-card]').length).toBe(12)
    })
    const countAfterPage1 = cardRenderSpy.mock.calls.length
    expect(countAfterPage1).toBe(12)

    fireEvent.click(await screen.findByRole('button', { name: /加载更多（第 2 页）/ }))
    await screen.findByText('探索影片 P2-#13')
    await waitFor(() => {
      expect(document.querySelectorAll('[data-media-card]').length).toBe(24)
    })
    expect(cardRenderSpy.mock.calls.length - countAfterPage1).toBe(12)
  })
})
