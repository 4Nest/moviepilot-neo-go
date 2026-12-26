import React from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

vi.hoisted(() => {
  if (typeof globalThis.localStorage?.setItem !== 'function') {
    const memoryStorage = new Map<string, string>()
    Object.defineProperty(globalThis, 'localStorage', {
      configurable: true,
      value: {
        getItem: (k: string) => memoryStorage.get(k) ?? null,
        setItem: (k: string, v: string) => {
          memoryStorage.set(k, String(v))
        },
        removeItem: (k: string) => {
          memoryStorage.delete(k)
        },
        clear: () => memoryStorage.clear(),
      },
    })
  }
})

import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { formatRelativeTime, parseTimestampMs } from '@/design-system/cn'
import { formatCompactNaturalTime } from '@/features/history/HistoryPage'
import { api } from '@/lib/api/client'
import { useUIStore } from '@/stores/uiStore'
import DashboardPage from './DashboardPage'

function wrapQuery(ui: React.ReactNode) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return (
    <QueryClientProvider client={qc}>
      <MemoryRouter>{ui}</MemoryRouter>
    </QueryClientProvider>
  )
}

describe('Group 5 前端回归测试（BUG-263 / BUG-270）', () => {
  beforeEach(() => {
    localStorage.clear()
    useUIStore.getState().resetBentoWidgets()
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
    vi.useRealTimers()
  })

  it('BUG-263: 用户在初始远端布局 GET 延迟返回前修改卡片跨度并保存，迟到的旧 GET 被取消且不覆盖本地与 UI', async () => {
    let resolveRemoteLayout!: (value: unknown) => void
    let capturedSignal: AbortSignal | undefined

    vi.spyOn(api, 'get').mockImplementation(((url: string, _params?: unknown, opts?: { signal?: AbortSignal }) => {
      if (url === 'user/config/DashboardGridLayout') {
        capturedSignal = opts?.signal
        return new Promise(resolve => {
          resolveRemoteLayout = resolve
        })
      }
      if (url === 'dashboard/downloader') {
        return Promise.resolve({ download_speed: 0, upload_speed: 0, download_size: 0, upload_size: 0, free_space: 0 })
      }
      if (url === 'dashboard/storage') return Promise.resolve({ total_storage: 1000, used_storage: 400 })
      if (url === 'dashboard/statistic') return Promise.resolve({ movie_count: 1, tv_count: 2, user_count: 1 })
      if (url === 'storage/usage/u115') return Promise.resolve({ configured: false })
      if (url === 'cloud/guard') return Promise.resolve({ state: 'healthy' })
      if (url === 'subscribe/') return Promise.resolve([])
      if (url === 'subscribe/calendar') return Promise.resolve([])
      if (url === 'download/') return Promise.resolve([])
      if (url === 'site/statistic') return Promise.resolve([])
      if (url === 'mediaproxy/metrics') return Promise.resolve({ enabled: false })
      if (url === 'history/transfer') return Promise.resolve({ list: [] })
      return Promise.resolve([])
    }) as any)

    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true } as any)

    render(wrapQuery(<DashboardPage />))

    // 点击「自定义」进入布局编辑态
    const customizeBtn = await screen.findByRole('button', { name: /自定义/ })
    fireEvent.click(customizeBtn)

    // 修改存储空间卡片跨度为 2/3（span=8）
    const twoThirdsBtns = screen.getAllByRole('button', { name: '2/3' })
    expect(twoThirdsBtns.length).toBeGreaterThan(0)
    fireEvent.click(twoThirdsBtns[0])

    // 本地编辑后应立即中止在途初始 GET 请求
    expect(capturedSignal?.aborted).toBe(true)

    // 等待 350ms 防抖 POST 落地
    await waitFor(
      () => {
        expect(postSpy).toHaveBeenCalledWith(
          'user/config/DashboardGridLayout',
          expect.objectContaining({ spans: expect.any(Object) }),
        )
      },
      { timeout: 1500 },
    )

    const savedBeforeLateGet = JSON.parse(localStorage.getItem('mp-neo-dashboard-grid-layout') || '{}')
    expect(savedBeforeLateGet.spans).toBeDefined()
    expect(Object.values(savedBeforeLateGet.spans)).toContain(8)
    const editedSpans = { ...savedBeforeLateGet.spans }

    // 模拟迟到 3 秒的旧远端 GET 快照（将所有跨度改为 12）到达
    await act(async () => {
      resolveRemoteLayout({
        data: {
          value: {
            order: savedBeforeLateGet.order,
            spans: {
              opsStatus: 12,
              storage: 12,
              weeklyOverview: 12,
              mediaStats: 12,
              recentImports: 12,
            },
            heights: {},
            hidden: [],
          },
        },
      })
      await Promise.resolve()
    })

    // localStorage 绝不能被迟到的旧快照回滚覆盖
    const savedAfterLateGet = JSON.parse(localStorage.getItem('mp-neo-dashboard-grid-layout') || '{}')
    expect(savedAfterLateGet.spans).toEqual(editedSpans)
  })

  it('BUG-270: parseTimestampMs / formatRelativeTime / formatCompactNaturalTime 优先使用服务端绝对毫秒时间戳 date_ts，避免跨时区偏移', () => {
    // 构造一个明确带偏移的绝对时间戳：UTC 2026-12-16 15:45:00Z
    const utcMs = Date.UTC(2026, 11, 16, 15, 45, 0)
    const rawNoTz = '2026-12-16 15:45:00'

    // 1. parseTimestampMs 传入绝对数字时间戳优先于无时区字符串
    expect(parseTimestampMs(utcMs, rawNoTz)).toBe(utcMs)
    expect(parseTimestampMs(undefined, '2026-12-16T15:45:00Z')).toBe(utcMs)

    // 2. formatCompactNaturalTime 优先按 date_ts 渲染浏览器本地时间，不把 UTC 墙上时间误当本地墙上时间
    const expectedDate = new Date(utcMs)
    const pad = (n: number) => String(n).padStart(2, '0')
    const expectedFull = `${expectedDate.getFullYear()}-${pad(expectedDate.getMonth() + 1)}-${pad(expectedDate.getDate())} ${pad(expectedDate.getHours())}:${pad(expectedDate.getMinutes())}:${pad(expectedDate.getSeconds())}`
    const meta = formatCompactNaturalTime(rawNoTz, utcMs)
    expect(meta.full).toBe(expectedFull)

    // 3. formatRelativeTime 优先使用绝对毫秒时间戳，误差不随无时区字符串偏移
    vi.useFakeTimers()
    vi.setSystemTime(utcMs + 5 * 60 * 1000)
    expect(formatRelativeTime(utcMs, '1999-01-01 00:00:00')).toBe('5 分钟前')
    // 回退到带时区字符串同样准确
    expect(formatRelativeTime(undefined, '2026-12-16T15:45:00Z')).toBe('5 分钟前')
  })

  it('H10-R29-03: 350ms 防抖窗口内卸载时通过 keepalive 补发最新布局并同步更新 React Query 缓存，重进仪表板不回滚', async () => {
    let serverLayout = {
      order: ['opsStatus', 'storage', 'mediaStatistic', 'cloud115', 'neowarp', 'recentImports', 'airingToday'],
      spans: { opsStatus: 12, storage: 4 },
      heights: {},
      hidden: [
        'scheduler',
        'speed',
        'mediaRecommend',
        'library',
        'latest',
        'playing',
        'weeklyOverview',
        'cpu',
        'memory',
        'network',
        'quickActions',
        'systemInfo',
      ],
    }

    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'user/config/DashboardGridLayout') {
        return { data: { value: serverLayout } }
      }
      if (url === 'dashboard/downloader') {
        return { download_speed: 0, upload_speed: 0, download_size: 0, upload_size: 0, free_space: 0 }
      }
      if (url === 'dashboard/storage') return { total_storage: 1000, used_storage: 400 }
      if (url === 'dashboard/statistic') return { movie_count: 10, tv_count: 5, episode_count: 20, user_count: 1 }
      if (url === 'storage/usage/u115') return { configured: false }
      if (url === 'cloud/guard') return { state: 'healthy' }
      if (url === 'history/transfer') return { list: [] }
      return []
    }) as any)

    const postSpy = vi.spyOn(api, 'post').mockImplementation((async (url: string, body?: unknown) => {
      if (url === 'user/config/DashboardGridLayout' && body && typeof body === 'object') {
        serverLayout = body as typeof serverLayout
      }
      return { success: true }
    }) as any)

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const firstRender = render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <DashboardPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    // 等待初始远端布局同步完成
    await waitFor(() => {
      expect(useUIStore.getState().bentoWidgets.find(w => w.id === 'cpu')?.visible).toBe(false)
    })

    // 进入自定义编辑并切换为「运维监控」预设（启用 cpu 等卡片）
    fireEvent.click(screen.getByRole('button', { name: '自定义' }))
    fireEvent.click(await screen.findByRole('button', { name: '运维监控' }))
    expect(useUIStore.getState().bentoWidgets.find(w => w.id === 'cpu')?.visible).toBe(true)

    // 仍在 350ms 防抖窗口内：卸载前尚未触发常规 POST
    expect(postSpy.mock.calls.filter(c => c[0] === 'user/config/DashboardGridLayout')).toHaveLength(0)

    // 在防抖到期前路由跳走卸载组件：立即 keepalive 补发并同步更新 React Query 缓存
    firstRender.unmount()

    const layoutPostCalls = postSpy.mock.calls.filter(c => c[0] === 'user/config/DashboardGridLayout')
    expect(layoutPostCalls).toHaveLength(1)
    expect(layoutPostCalls[0][2]).toEqual({ keepalive: true })
    expect((layoutPostCalls[0][1] as { hidden?: string[] }).hidden).not.toContain('cpu')

    const cachedLayout = qc.getQueryData<{ hidden?: string[] }>(['user', 'config', 'DashboardGridLayout'])
    expect(cachedLayout).toBeDefined()
    expect(cachedLayout?.hidden).not.toContain('cpu')

    // 重进仪表板：服务端与本地均保持新布局，不再被旧配置回滚
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <DashboardPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )
    await screen.findByRole('button', { name: '自定义' })
    await act(async () => {
      await Promise.resolve()
    })
    expect(useUIStore.getState().bentoWidgets.find(w => w.id === 'cpu')?.visible).toBe(true)
    const savedAfterRemount = JSON.parse(localStorage.getItem('mp-neo-dashboard-grid-layout') || '{}')
    expect(savedAfterRemount.hidden).not.toContain('cpu')
  })
})
