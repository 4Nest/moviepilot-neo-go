import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { api } from '@/lib/api/client'
import type { SubscribeItem } from '@/lib/api/types'
import { useAuthStore } from '@/stores/authStore'
import * as normalizeSubscribe from './normalizeSubscribe'
import SubscribePage from './SubscribePage'

function buildMockSubscribes(count: number): SubscribeItem[] {
  const baseTs = Date.UTC(2026, 11, 20, 12, 0, 0)
  return Array.from({ length: count }, (_, idx) => {
    const id = idx + 1
    return {
      id,
      name: `测试剧集-${String(id).padStart(4, '0')}`,
      year: '2026',
      type: '电视剧',
      tmdbid: 100000 + id,
      season: 1,
      total_episode: 24,
      completed_episodes: [1, 2, 3],
      lack_episode: 21,
      state: 'R',
      last_update: new Date(baseTs - idx * 60_000).toISOString(),
      date: new Date(baseTs - idx * 60_000).toISOString(),
    }
  })
}

function mockMobileViewport(width = 500, height = 800) {
  Object.defineProperty(window, 'innerWidth', { configurable: true, writable: true, value: width })
  Object.defineProperty(window, 'innerHeight', { configurable: true, writable: true, value: height })
  Object.defineProperty(window, 'scrollY', { configurable: true, writable: true, value: 0 })

  const scrollToSpy = vi.fn((options?: ScrollToOptions | number, y?: number) => {
    if (typeof options === 'number') {
      Object.defineProperty(window, 'scrollY', { configurable: true, writable: true, value: y ?? 0 })
    } else if (options && typeof options.top === 'number') {
      Object.defineProperty(window, 'scrollY', { configurable: true, writable: true, value: options.top })
    }
  })
  Object.defineProperty(window, 'scrollTo', { configurable: true, writable: true, value: scrollToSpy })

  vi.spyOn(window, 'matchMedia').mockImplementation((query: string) => ({
    matches: query.includes('599.98px'),
    media: query,
    onchange: null,
    addEventListener: vi.fn(),
    removeEventListener: vi.fn(),
    addListener: vi.fn(),
    removeListener: vi.fn(),
    dispatchEvent: vi.fn(),
  }))

  return { scrollToSpy }
}

function renderSubscribePage(qc?: QueryClient) {
  const queryClient =
    qc ??
    new QueryClient({
      defaultOptions: {
        queries: { retry: false },
        mutations: { retry: false },
      },
    })
  const view = render(
    <QueryClientProvider client={queryClient}>
      <MemoryRouter initialEntries={['/subscribe/tv']}>
        <SubscribePage defaultMediaType="tv" />
      </MemoryRouter>
    </QueryClientProvider>,
  )
  return { ...view, queryClient }
}

function setWindowScrollY(top: number) {
  Object.defineProperty(window, 'scrollY', { configurable: true, writable: true, value: top })
  fireEvent.scroll(window)
}

beforeEach(() => {
  useAuthStore.setState({
    token: 'tok-mobile-grid-test',
    hydrated: true,
    user: { id: 1, name: 'admin', is_active: true, is_superuser: true },
  })
})

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
  useAuthStore.setState({ token: null, user: null, hydrated: false })
})

describe('移动端订阅页双列虚拟网格与单卡状态复用回归测试 (#299)', () => {
  it('500 与 1,000 条订阅首屏仅挂载受限卡片数且规模翻倍时挂载数稳定一致', async () => {
    mockMobileViewport(500, 800)

    const subs500 = buildMockSubscribes(500)
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'subscribe/') return subs500
      if (path === 'subscribe/calendar') return []
      return []
    })

    const view500 = renderSubscribePage()
    expect(await screen.findByText('测试剧集-0001')).toBeInTheDocument()

    const grid500 = screen.getByTestId('mobile-subscribe-grid')
    const mountedCards500 = grid500.querySelectorAll('button[aria-label^="编辑 "]').length
    const domNodes500 = grid500.querySelectorAll('*').length
    const firstRow500 = grid500.querySelector('.grid.grid-cols-2.gap-2')
    expect(firstRow500).toBeTruthy()
    expect(mountedCards500).toBeGreaterThanOrEqual(8)
    expect(mountedCards500).toBeLessThanOrEqual(48)
    expect(domNodes500).toBeLessThan(2000)
    expect(screen.queryByText('测试剧集-0500')).not.toBeInTheDocument()
    view500.unmount()

    const subs1000 = buildMockSubscribes(1000)
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'subscribe/') return subs1000
      if (path === 'subscribe/calendar') return []
      return []
    })

    renderSubscribePage()
    expect(await screen.findByText('测试剧集-0001')).toBeInTheDocument()

    const grid1000 = screen.getByTestId('mobile-subscribe-grid')
    const mountedCards1000 = grid1000.querySelectorAll('button[aria-label^="编辑 "]').length
    const domNodes1000 = grid1000.querySelectorAll('*').length

    expect(mountedCards1000).toBe(mountedCards500)
    expect(mountedCards1000).toBeLessThanOrEqual(48)
    expect(domNodes1000).toBe(domNodes500)
  })

  it('向下滚动可访问中段与末尾订阅，且已挂载卡片数始终保持受限', async () => {
    mockMobileViewport(500, 800)
    const subs = buildMockSubscribes(1000)
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'subscribe/') return subs
      if (path === 'subscribe/calendar') return []
      return []
    })

    renderSubscribePage()
    expect(await screen.findByText('测试剧集-0001')).toBeInTheDocument()

    const grid = screen.getByTestId('mobile-subscribe-grid')
    const totalHeight = parseFloat(grid.style.height)
    expect(totalHeight).toBeGreaterThan(50_000)

    // 滚动到大约中段
    setWindowScrollY(Math.round(totalHeight * 0.5))
    await waitFor(() => {
      expect(screen.queryByText('测试剧集-0001')).not.toBeInTheDocument()
      expect(screen.getByText('测试剧集-0501')).toBeInTheDocument()
    })
    expect(grid.querySelectorAll('button[aria-label^="编辑 "]').length).toBeLessThanOrEqual(48)

    // 滚动到底部，可访问最后一条订阅
    setWindowScrollY(Math.max(0, totalHeight - 400))
    await waitFor(() => {
      expect(screen.getByText('测试剧集-1000')).toBeInTheDocument()
    })
    expect(grid.querySelectorAll('button[aria-label^="编辑 "]').length).toBeLessThanOrEqual(48)
  })

  it('批量全选针对全部匹配订阅生效，而非仅当前已挂载卡片', async () => {
    mockMobileViewport(500, 800)
    const subs = buildMockSubscribes(500)
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'subscribe/') return subs
      if (path === 'subscribe/calendar') return []
      return []
    })
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({
      success: true,
      message: '已加入队列',
      data: { queued: subs.map(s => s.id), already_queued: [], already_running: [], skipped: [] },
    })

    renderSubscribePage()
    expect(await screen.findByText('测试剧集-0001')).toBeInTheDocument()

    // 确认仅挂载了部分卡片
    const grid = screen.getByTestId('mobile-subscribe-grid')
    expect(grid.querySelectorAll('[data-sub-card="true"]').length).toBeLessThan(48)

    // 进入批量管理并点击「全选当前」
    fireEvent.keyDown(screen.getByRole('button', { name: '订阅工具菜单' }), { key: 'Enter' })
    fireEvent.click(await screen.findByRole('menuitem', { name: /批量管理/ }))
    fireEvent.click(await screen.findByRole('button', { name: '全选当前' }))

    expect(screen.getByText('已选 500 / 500 项')).toBeInTheDocument()

    // 触发批量搜索，验证提交了全部 500 条 ID
    fireEvent.click(screen.getByRole('button', { name: /批量立即搜索/ }))
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith('subscribe/batch-search', {
        ids: expect.arrayContaining([1, 250, 500]),
      })
    })
    const submittedPayload = postSpy.mock.calls.find(c => c[0] === 'subscribe/batch-search')?.[1] as {
      ids: number[]
    }
    expect(submittedPayload.ids).toHaveLength(500)
  })

  it('打开编辑弹窗关闭返回后保留滚动位置；切换筛选后回到顶部并正确展示匹配卡片', async () => {
    const { scrollToSpy } = mockMobileViewport(500, 800)
    const subs = buildMockSubscribes(500)
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'subscribe/') return subs
      if (path === 'subscribe/calendar') return []
      return []
    })

    renderSubscribePage()
    expect(await screen.findByText('测试剧集-0001')).toBeInTheDocument()

    const grid = screen.getByTestId('mobile-subscribe-grid')
    const totalHeight = parseFloat(grid.style.height)
    const midScrollY = Math.round(totalHeight * 0.4)
    setWindowScrollY(midScrollY)

    const targetCardTitle = await screen.findByText('测试剧集-0201')
    scrollToSpy.mockClear()

    // 点击卡片打开编辑弹窗，再取消关闭：滚动位置不应被重置
    fireEvent.click(targetCardTitle)
    expect(await screen.findByText('编辑订阅')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '取消' }))
    await waitFor(() => {
      expect(screen.queryByText('编辑订阅')).not.toBeInTheDocument()
    })
    expect(scrollToSpy).not.toHaveBeenCalled()
    expect(window.scrollY).toBe(midScrollY)

    // 打开移动端筛选 Popover 并按关键词精确筛选末尾条目：应自动回滚到顶部并渲染匹配结果
    fireEvent.click(screen.getByRole('button', { name: /筛选/ }))
    const filterInput = await screen.findByRole('textbox', { name: '筛选订阅片名、备注或规则组' })
    fireEvent.change(filterInput, { target: { value: '0499' } })
    fireEvent.scroll(window)

    expect(scrollToSpy).toHaveBeenCalledWith({ top: 0, behavior: 'auto' })
    expect(await screen.findByText('测试剧集-0499')).toBeInTheDocument()
    expect(grid.querySelectorAll('button[aria-label^="编辑 "]')).toHaveLength(1)
  })

  it('移动端排序模式下前移/后移按钮正常工作且提交自定义排序', async () => {
    mockMobileViewport(500, 800)
    const subs = buildMockSubscribes(60)
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'subscribe/') return subs
      if (path === 'subscribe/calendar') return []
      if (path.startsWith('user/config/')) return { success: true, data: { value: [] } }
      return []
    })
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true })

    renderSubscribePage()
    expect(await screen.findByText('测试剧集-0001')).toBeInTheDocument()

    fireEvent.keyDown(screen.getByRole('button', { name: '订阅工具菜单' }), { key: 'Enter' })
    fireEvent.click(await screen.findByRole('menuitem', { name: /^排序$/ }))

    const moveUpSecond = await screen.findByRole('button', { name: '前移 测试剧集-0002' })
    fireEvent.click(moveUpSecond)

    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith(
        'user/config/SubscribeTvOrder',
        expect.arrayContaining([{ id: 2 }, { id: 1 }]),
      )
    })
    const orderPayload = postSpy.mock.calls.find(c => c[0] === 'user/config/SubscribeTvOrder')?.[1] as Array<{
      id: number
    }>
    expect(orderPayload[0].id).toBe(2)
    expect(orderPayload[1].id).toBe(1)
    expect(orderPayload).toHaveLength(60)
  })

  it('单条卡片 searchStatus 变化时仅重渲染该卡片，未变化的已挂载卡片跳过重渲染', async () => {
    mockMobileViewport(500, 800)
    const subs = buildMockSubscribes(100)
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'subscribe/') return subs
      if (path === 'subscribe/calendar') return []
      if (path === 'subscribe/search-statuses') {
        return { statuses: { '1': 'running' }, version: 1 }
      }
      return []
    })

    const progressSpy = vi.spyOn(normalizeSubscribe, 'getSubscribeProgress')
    const { queryClient } = renderSubscribePage()

    expect(await screen.findByText('测试剧集-0001')).toBeInTheDocument()
    const grid = screen.getByTestId('mobile-subscribe-grid')
    const mountedCount = grid.querySelectorAll('button[aria-label^="编辑 "]').length
    expect(mountedCount).toBeGreaterThanOrEqual(8)

    // 稳定后清空计数，仅更新第 1 条订阅的 search_status 为 running
    progressSpy.mockClear()

    act(() => {
      queryClient.setQueryData<SubscribeItem[]>(['subscribe', 'list'], prev => {
        if (!Array.isArray(prev)) return prev
        return prev.map(item => (item.id === 1 ? { ...item, search_status: 'running' } : item))
      })
    })

    expect(await screen.findByText('搜索中')).toBeInTheDocument()

    // 仅第 1 张卡片触发重渲染，其余所有已挂载卡片因 React.memo + 稳定 props 完全跳过
    const renderedIds = new Set(
      progressSpy.mock.calls
        .map(call => (call[0] as SubscribeItem | null | undefined)?.id)
        .filter((id): id is number => typeof id === 'number'),
    )
    expect(renderedIds.has(1)).toBe(true)
    expect(renderedIds.size).toBe(1)
  })

  it('移动端卡片点击更多操作懒挂载底部抽屉并正常触发立即搜索', async () => {
    mockMobileViewport(500, 800)
    const subs = buildMockSubscribes(10)
    const getSpy = vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'subscribe/') return subs
      if (path === 'subscribe/calendar') return []
      if (path === 'subscribe/search/1') {
        return { success: true, message: '已加入后台搜索队列', data: { status: 'queued' } }
      }
      if (path === 'subscribe/search-statuses') {
        return { statuses: { '1': 'queued' }, version: 1 }
      }
      return []
    })

    renderSubscribePage()
    expect(await screen.findByText('测试剧集-0001')).toBeInTheDocument()

    const moreButtons = screen.getAllByRole('button', { name: '更多操作' })
    fireEvent.click(moreButtons[0])

    const searchBtn = await screen.findByRole('button', { name: '立即搜索（仅搜缺集）' })
    fireEvent.click(searchBtn)

    await waitFor(() => {
      expect(getSpy).toHaveBeenCalledWith('subscribe/search/1')
    })
  })
})
