import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

// 兜底补全 jsdom / Node localStorage 与 sessionStorage，确保偏好持久化测试独立稳定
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
import DiscoverPage from '../DiscoverPage'
import { MediaCard, MediaCardSkeleton, clearMediaExistsCache } from '../MediaCard'
import { clearDiscoverSession } from '../discoverSession'
import {
  DISCOVER_CARD_DISPLAY_MODE_KEY,
  clearDiscoverCardDisplayMode,
  parseDiscoverCardDisplayMode,
  readDiscoverCardDisplayMode,
  writeDiscoverCardDisplayMode,
} from '../discoverDisplayPreference'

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

class ControllableIntersectionObserver {
  static instances: ControllableIntersectionObserver[] = []
  cb: IntersectionObserverCallback
  observed = new Set<Element>()
  disconnected = false

  constructor(cb: IntersectionObserverCallback) {
    this.cb = cb
    ControllableIntersectionObserver.instances.push(this)
  }

  observe(target: Element) {
    this.observed.add(target)
  }

  unobserve(target: Element) {
    this.observed.delete(target)
  }

  disconnect() {
    this.disconnected = true
    this.observed.clear()
  }

  takeRecords() {
    return []
  }

  trigger(target: Element, isIntersecting: boolean) {
    if (this.disconnected || !this.observed.has(target)) return
    this.cb([{ isIntersecting, target } as IntersectionObserverEntry], this as unknown as IntersectionObserver)
  }
}

describe('discoverDisplayPreference 本地偏好读写与容错', () => {
  beforeEach(() => {
    window.localStorage.clear()
    clearDiscoverCardDisplayMode()
  })

  afterEach(() => {
    vi.restoreAllMocks()
    window.localStorage.clear()
  })

  it('默认回退为「纯海报」(poster)，合法写入 title/poster 正常持久化，非法值安全回退 poster', () => {
    expect(readDiscoverCardDisplayMode()).toBe('poster')
    expect(parseDiscoverCardDisplayMode(null)).toBe('poster')
    expect(parseDiscoverCardDisplayMode('')).toBe('poster')
    expect(parseDiscoverCardDisplayMode('invalid-mode')).toBe('poster')
    expect(parseDiscoverCardDisplayMode(123)).toBe('poster')
    expect(parseDiscoverCardDisplayMode('title')).toBe('title')

    writeDiscoverCardDisplayMode('title')
    expect(window.localStorage.getItem(DISCOVER_CARD_DISPLAY_MODE_KEY)).toBe('title')
    expect(readDiscoverCardDisplayMode()).toBe('title')

    window.localStorage.setItem(DISCOVER_CARD_DISPLAY_MODE_KEY, 'corrupted_value')
    expect(readDiscoverCardDisplayMode()).toBe('poster')

    writeDiscoverCardDisplayMode('poster')
    expect(window.localStorage.getItem(DISCOVER_CARD_DISPLAY_MODE_KEY)).toBe('poster')
    expect(readDiscoverCardDisplayMode()).toBe('poster')
  })

  it('隐私模式或 localStorage 抛错时读写均安全容错不抛异常并回退 poster', () => {
    const originalStorage = window.localStorage
    Object.defineProperty(window, 'localStorage', {
      configurable: true,
      get() {
        throw new Error('SecurityError: storage denied')
      },
    })

    try {
      expect(() => readDiscoverCardDisplayMode()).not.toThrow()
      expect(readDiscoverCardDisplayMode()).toBe('poster')
      expect(() => writeDiscoverCardDisplayMode('title')).not.toThrow()
      expect(() => clearDiscoverCardDisplayMode()).not.toThrow()
    } finally {
      Object.defineProperty(window, 'localStorage', {
        configurable: true,
        value: originalStorage,
      })
    }
  })
})

describe('MediaCard 与 MediaCardSkeleton「显示片名」及已入库检测零回归', () => {
  const originalIO = globalThis.IntersectionObserver

  beforeEach(() => {
    clearMediaExistsCache()
    mockedGet.mockReset()
    ControllableIntersectionObserver.instances = []
    Object.defineProperty(globalThis, 'IntersectionObserver', {
      configurable: true,
      value: ControllableIntersectionObserver,
    })
  })

  afterEach(() => {
    cleanup()
    clearMediaExistsCache()
    Object.defineProperty(globalThis, 'IntersectionObserver', {
      configurable: true,
      value: originalIO,
    })
  })

  it('默认 showTitleBelow=false 不渲染外部片名槽位；开启后在海报外部下方渲染与海报一致的原生链接并保留 Hover 操作', async () => {
    const onSubscribe = vi.fn()
    const onSearch = vi.fn()
    const item = {
      source: 'tmdb',
      type: '电视剧',
      title: '葬送的芙莉莲：漫长旅途的超长副标题验证',
      year: '2023',
      tmdb_id: 209867,
      vote_average: 8.9,
      genres: ['动画', '奇幻'],
      poster_path: 'https://image.tmdb.org/t/p/w500/example.jpg',
    }

    const qc = createTestQueryClient()
    const { container, rerender } = render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/']}>
          <Routes>
            <Route
              path="/"
              element={<MediaCard item={item} subscribed onSubscribe={onSubscribe} onSearch={onSearch} />}
            />
            <Route path="/media/:id" element={<div data-testid="detail-page">详情页</div>} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    )

    // 默认（非探索页复用）不渲染外部下方片名区域
    expect(container.querySelector('[data-media-card-title]')).toBeNull()
    expect(container.querySelector('[data-card-title-link]')).toBeNull()

    // 开启 showTitleBelow 后，海报外部下方渲染独立片名链接，且 href 与海报主链接完全一致
    rerender(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/']}>
          <Routes>
            <Route
              path="/"
              element={
                <MediaCard
                  item={item}
                  showTitleBelow
                  subscribed
                  onSubscribe={onSubscribe}
                  onSearch={onSearch}
                />
              }
            />
            <Route path="/media/:id" element={<div data-testid="detail-page">详情页</div>} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    )

    const posterLink = container.querySelector('a[data-card-detail-link]') as HTMLAnchorElement | null
    const titleSlot = container.querySelector('[data-media-card-title]') as HTMLElement | null
    const titleLink = container.querySelector('a[data-card-title-link]') as HTMLAnchorElement | null

    expect(posterLink).not.toBeNull()
    expect(titleSlot).not.toBeNull()
    expect(titleLink).not.toBeNull()
    // 片名位于海报容器外部，不被 overflow-hidden 的海报容器包裹
    expect(posterLink!.parentElement?.contains(titleSlot!)).toBe(false)
    expect(titleLink!.getAttribute('href')).toBe(posterLink!.getAttribute('href'))
    expect(titleLink!.getAttribute('title')).toBe(item.title)
    expect(titleLink!.textContent).toBe(item.title)

    // Hover 展开遮罩后，搜索/订阅按钮依然可用
    fireEvent.mouseEnter(container.querySelector('[data-media-card]')!)
    fireEvent.click(screen.getByRole('link', { name: `搜索 ${item.title}` }))
    expect(onSearch).toHaveBeenCalledTimes(1)
    fireEvent.click(screen.getByRole('button', { name: `已订阅 ${item.title}` }))
    expect(onSubscribe).toHaveBeenCalledTimes(1)

    // 点击下方片名链接可正常跳转到与海报一致的详情路由
    fireEvent.click(titleLink!)
    expect(await screen.findByTestId('detail-page')).toBeInTheDocument()
  })

  it('MediaCardSkeleton 根据 showTitleBelow 同步预留外部片名占位，且海报与标题骨架显式覆盖 .ui-shm 默认 12px 高度', () => {
    const { container, rerender } = render(<MediaCardSkeleton showTitleBelow={false} />)
    expect(container.querySelector('[data-media-card-skeleton]')).not.toBeNull()
    expect(container.querySelector('[data-media-card-skeleton-title]')).toBeNull()

    // 海报外框由独立 aspect-[2/3] 容器承托（不带 .ui-shm），内部 shimmer 显式铺满 100% 避免落回 .ui-shm 默认 12px 高度
    const posterWrap = container.querySelector('[data-media-card-skeleton-poster]') as HTMLElement | null
    expect(posterWrap).not.toBeNull()
    expect(posterWrap!.className).toContain('aspect-[2/3]')
    expect(posterWrap!.className).toContain('w-full')
    expect(posterWrap!.className).not.toContain('ui-shm')

    const posterShimmer = posterWrap!.querySelector('.ui-shm') as HTMLElement | null
    expect(posterShimmer).not.toBeNull()
    expect(posterShimmer!.style.height).toBe('100%')
    expect(posterShimmer!.style.position).toBe('absolute')

    rerender(<MediaCardSkeleton showTitleBelow />)
    const titleWrap = container.querySelector('[data-media-card-skeleton-title]') as HTMLElement | null
    expect(titleWrap).not.toBeNull()
    expect(titleWrap!.className).toContain('mt-2')
    expect(titleWrap!.className).toContain('h-[36px]')

    const titleShimmers = Array.from(titleWrap!.querySelectorAll('.ui-shm')) as HTMLElement[]
    expect(titleShimmers).toHaveLength(2)
    for (const bar of titleShimmers) {
      expect(bar.style.height).toBe('14px')
    }
  })

  it('两种模式下右上角「已入库」实绿勾均正常渲染，实时切换模式不卸载节点、保留检测状态且后续进入视口仍触发 mediaserver/exists', async () => {
    const itemA = {
      source: 'tmdb',
      type: '电影',
      title: '沙丘2',
      year: '2024',
      tmdb_id: 693134,
      poster_path: 'https://image.tmdb.org/t/p/w500/dune2.jpg',
    }
    const itemB = {
      source: 'tmdb',
      type: '电视剧',
      title: '迷宫饭',
      year: '2024',
      tmdb_id: 207468,
      poster_path: 'https://image.tmdb.org/t/p/w500/dungeon.jpg',
    }

    let existsCallsA = 0
    let existsCallsB = 0
    mockedGet.mockImplementation(async (path: string, params?: Record<string, unknown>) => {
      if (path === 'mediaserver/exists') {
        if (params?.tmdbid === 693134) {
          existsCallsA += 1
          return { item: { id: 'emby-dune2' } }
        }
        if (params?.tmdbid === 207468) {
          existsCallsB += 1
          return { exists: true }
        }
      }
      return []
    })

    const qc = createTestQueryClient()
    const { container, rerender } = render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <div>
            <MediaCard item={itemA} showTitleBelow={false} />
            <MediaCard item={itemB} showTitleBelow={false} />
          </div>
        </MemoryRouter>
      </QueryClientProvider>,
    )

    const initialCards = Array.from(container.querySelectorAll('[data-media-card]'))
    expect(initialCards).toHaveLength(2)
    const [cardAEl, cardBEl] = initialCards

    // 1. 纯海报模式下，卡片 A 先进入视口触发入库检测并亮起实绿勾
    act(() => {
      for (const inst of ControllableIntersectionObserver.instances) {
        inst.trigger(cardAEl, true)
      }
    })

    await waitFor(() => {
      expect(existsCallsA).toBe(1)
    })
    expect(cardAEl.querySelector('[title="已入库"]')).not.toBeNull()
    expect(existsCallsB).toBe(0)

    // 2. 实时切换到「显示片名」模式：两张卡的 DOM 根元素保持同一引用、不卸载重挂载、不重复请求 A
    rerender(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <div>
            <MediaCard item={itemA} showTitleBelow />
            <MediaCard item={itemB} showTitleBelow />
          </div>
        </MemoryRouter>
      </QueryClientProvider>,
    )

    const cardsAfterToggle = Array.from(container.querySelectorAll('[data-media-card]'))
    expect(cardsAfterToggle[0]).toBe(cardAEl)
    expect(cardsAfterToggle[1]).toBe(cardBEl)
    expect(cardAEl.querySelector('[title="已入库"]')).not.toBeNull()
    expect(cardAEl.querySelector('[data-media-card-title]')?.textContent).toBe('沙丘2')
    expect(existsCallsA).toBe(1)

    // 3. 切换模式后，尚未检测的卡片 B 进入视口，原有 IntersectionObserver 依然生效并亮起绿勾
    act(() => {
      for (const inst of ControllableIntersectionObserver.instances) {
        inst.trigger(cardBEl, true)
      }
    })

    await waitFor(() => {
      expect(existsCallsB).toBe(1)
    })
    expect(cardBEl.querySelector('[title="已入库"]')).not.toBeNull()
    expect(cardBEl.querySelector('[data-media-card-title]')?.textContent).toBe('迷宫饭')

    // 4. 切回「纯海报」模式后，两张卡的实绿勾均持续保持可见
    rerender(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <div>
            <MediaCard item={itemA} showTitleBelow={false} />
            <MediaCard item={itemB} showTitleBelow={false} />
          </div>
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect(cardAEl.querySelector('[title="已入库"]')).not.toBeNull()
    expect(cardBEl.querySelector('[title="已入库"]')).not.toBeNull()
    expect(cardAEl.querySelector('[data-media-card-title]')).toBeNull()
    expect(cardBEl.querySelector('[data-media-card-title]')).toBeNull()
  })
})

describe('DiscoverPage 工具栏「纯海报 / 显示片名」持久化切换与骨架屏联动 (Issue #312)', () => {
  let headerSlot: HTMLDivElement | null = null
  const originalIO = globalThis.IntersectionObserver

  beforeEach(() => {
    window.localStorage.clear()
    window.sessionStorage.clear()
    clearDiscoverSession()
    clearDiscoverCardDisplayMode()
    clearMediaExistsCache()
    mockedGet.mockReset()

    headerSlot = document.createElement('div')
    headerSlot.id = HEADER_TAB_SLOT_ID
    document.body.appendChild(headerSlot)

    ControllableIntersectionObserver.instances = []
    Object.defineProperty(globalThis, 'IntersectionObserver', {
      configurable: true,
      value: ControllableIntersectionObserver,
    })
  })

  afterEach(() => {
    cleanup()
    headerSlot?.remove()
    headerSlot = null
    clearDiscoverSession()
    clearDiscoverCardDisplayMode()
    clearMediaExistsCache()
    Object.defineProperty(globalThis, 'IntersectionObserver', {
      configurable: true,
      value: originalIO,
    })
  })

  it('默认纯海报，切换显示片名后跨数据源生效、持久化至 localStorage、重挂载自动恢复且重置筛选不覆盖该偏好', async () => {
    mockedGet.mockImplementation(async (path: string) => {
      if (path === 'subscribe/') return []
      if (path === 'discover/bangumi_calendar') {
        const todayWd = new Date().getDay() || 7
        return [
          {
            source: 'bangumi',
            type: '电视剧',
            title: 'Bangumi 无中文海报番剧',
            year: '2026',
            bangumi_id: 500001,
            poster_path: 'https://lain.bgm.tv/pic/cover/l/demo.jpg',
            weekday: todayWd,
            extra: { weekday_id: todayWd },
          },
        ]
      }
      return [
        {
          source: 'tmdb',
          type: '电影',
          title: '探索测试电影',
          year: '2026',
          tmdb_id: 900001,
          poster_path: 'https://image.tmdb.org/t/p/w500/demo.jpg',
        },
      ]
    })

    const qc = createTestQueryClient()
    const { container, unmount } = render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/discover']}>
          <DiscoverPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    // 等待首屏卡片渲染完成
    await waitFor(() => {
      expect(container.querySelector('[data-media-card]')).not.toBeNull()
    })

    // 1. 默认「纯海报」：aria-pressed 正确，不渲染外部片名槽位
    const posterBtn = screen.getByRole('button', { name: '纯海报' })
    const titleBtn = screen.getByRole('button', { name: '显示片名' })
    expect(posterBtn).toHaveAttribute('aria-pressed', 'true')
    expect(titleBtn).toHaveAttribute('aria-pressed', 'false')
    expect(container.querySelector('[data-media-card-title]')).toBeNull()

    // 2. 切换「显示片名」：持久化写入 localStorage，立即在卡片外部下方展示片名
    fireEvent.click(titleBtn)
    expect(posterBtn).toHaveAttribute('aria-pressed', 'false')
    expect(titleBtn).toHaveAttribute('aria-pressed', 'true')
    expect(window.localStorage.getItem(DISCOVER_CARD_DISPLAY_MODE_KEY)).toBe('title')
    expect(container.querySelector('[data-media-card-title]')?.textContent).toBe('探索测试电影')

    // 3. 选中筛选并重置筛选，不应重置「显示片名」偏好
    fireEvent.click(screen.getByRole('button', { name: /^筛选/ }))
    fireEvent.click(screen.getByRole('button', { name: '科幻' }))
    fireEvent.click(screen.getByRole('button', { name: /重置/ }))
    expect(screen.getByRole('button', { name: '显示片名' })).toHaveAttribute('aria-pressed', 'true')
    expect(window.localStorage.getItem(DISCOVER_CARD_DISPLAY_MODE_KEY)).toBe('title')

    // 4. 切换到 Bangumi -> 每日放送（无折叠筛选栏的视图）依然保留并展示「显示片名」
    fireEvent.click(screen.getByRole('tab', { name: 'Bangumi' }))
    fireEvent.click(await screen.findByRole('button', { name: '每日放送' }))
    await waitFor(() => {
      expect(container.querySelector('[data-media-card-title]')?.textContent).toBe('Bangumi 无中文海报番剧')
    })
    expect(screen.getByRole('button', { name: '显示片名' })).toHaveAttribute('aria-pressed', 'true')

    // 5. 卸载并重新挂载（模拟刷新），自动恢复「显示片名」持久化偏好
    unmount()
    const freshQc = createTestQueryClient()
    const remounted = render(
      <QueryClientProvider client={freshQc}>
        <MemoryRouter initialEntries={['/discover']}>
          <DiscoverPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )
    expect(screen.getByRole('button', { name: '显示片名' })).toHaveAttribute('aria-pressed', 'true')
    await waitFor(() => {
      expect(remounted.container.querySelector('[data-media-card-title]')).not.toBeNull()
    })
  })

  it('加载态下「显示片名」模式同步渲染骨架屏片名占位区，非法 localStorage 值回退默认纯海报骨架屏', () => {
    // 挂起列表请求以观察骨架屏状态
    mockedGet.mockImplementation(async (path: string) => {
      if (path === 'subscribe/') return []
      return new Promise(() => {})
    })

    // 1. 预置「显示片名」：加载态骨架屏包含外部片名占位
    window.localStorage.setItem(DISCOVER_CARD_DISPLAY_MODE_KEY, 'title')
    const { container, unmount } = render(
      <QueryClientProvider client={createTestQueryClient()}>
        <MemoryRouter initialEntries={['/discover']}>
          <DiscoverPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )
    expect(container.querySelectorAll('[data-media-card-skeleton]').length).toBe(18)
    expect(container.querySelectorAll('[data-media-card-skeleton-title]').length).toBe(18)
    unmount()

    // 2. 预置非法 localStorage 值：安全回退「纯海报」，骨架屏不渲染外部片名占位
    window.localStorage.setItem(DISCOVER_CARD_DISPLAY_MODE_KEY, 'unexpected_garbage')
    const fallbackRender = render(
      <QueryClientProvider client={createTestQueryClient()}>
        <MemoryRouter initialEntries={['/discover']}>
          <DiscoverPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )
    expect(screen.getByRole('button', { name: '纯海报' })).toHaveAttribute('aria-pressed', 'true')
    expect(fallbackRender.container.querySelectorAll('[data-media-card-skeleton]').length).toBe(18)
    expect(fallbackRender.container.querySelectorAll('[data-media-card-skeleton-title]').length).toBe(0)
  })
})
