import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

const memoryStorage = new Map<string, string>()

vi.hoisted(() => {
  const storageStub: Storage = {
    getItem: (k: string) => memoryStorage.get(k) ?? null,
    setItem: (k: string, v: string) => {
      memoryStorage.set(k, String(v))
    },
    removeItem: (k: string) => {
      memoryStorage.delete(k)
    },
    clear: () => {
      memoryStorage.clear()
    },
    key: (index: number) => Array.from(memoryStorage.keys())[index] ?? null,
    get length() {
      return memoryStorage.size
    },
  }
  if (typeof globalThis.localStorage?.getItem !== 'function') {
    Object.defineProperty(globalThis, 'localStorage', { configurable: true, value: storageStub })
  }
  if (typeof window !== 'undefined' && typeof window.localStorage?.getItem !== 'function') {
    Object.defineProperty(window, 'localStorage', { configurable: true, value: storageStub })
  }
})

import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { TooltipProvider } from '@/design-system'
import { api } from '@/lib/api/client'
import { useAuthStore } from '@/stores/authStore'
import { useUIStore } from '@/stores/uiStore'
import DashboardPage from './DashboardPage'
import { Cloud115Widget } from './DashboardWidgets'

function wrap(ui: React.ReactNode, qc?: QueryClient) {
  const client = qc ?? new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return (
    <QueryClientProvider client={client}>
      <TooltipProvider delayDuration={0}>
        <MemoryRouter>{ui}</MemoryRouter>
      </TooltipProvider>
    </QueryClientProvider>
  )
}

describe('GY-4A 仪表板多云状态与刷新同步正向回归测试（GY-62 / GY-60）', () => {
  beforeEach(() => {
    memoryStorage.clear()
    useUIStore.setState({ privacyMode: false })
    useUIStore.getState().resetBentoWidgets()
    useAuthStore.setState({ isSuperuser: true } as any)
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
  })

  it('GY-62: 光鸭 healthy=false 展示异常徽标与告警条，点击 115 Tab 不弹回串显示，115 403 不遮蔽健康光鸭，光鸭报错不标绿', () => {
    // 场景 1：115 未配置 + 光鸭已配置但 healthy=false
    const view1 = render(
      wrap(
        <Cloud115Widget
          loading={false}
          account={{ configured: false }}
          guard={{ state: 'unconfigured' }}
          cloudGuangya={{
            configured: true,
            healthy: false,
            error: '光鸭 RefreshToken 已过期，请重新扫码',
            user_name: '光鸭测试账号',
            total: 1000,
            used: 200,
          }}
        />,
      ),
    )

    expect(screen.getByRole('heading', { name: '光鸭云盘' })).toBeInTheDocument()
    expect(screen.getByText('连接异常')).toBeInTheDocument()
    expect(screen.queryByText('已授权')).toBeNull()
    expect(screen.getByRole('alert')).toHaveTextContent('光鸭 RefreshToken 已过期，请重新扫码')

    // 点击「115」Tab 必须真正切换至 115 视图而非弹回光鸭
    const tab115 = screen.getByRole('tab', { name: '115' })
    fireEvent.click(tab115)
    expect(screen.getByRole('heading', { name: '115 网盘' })).toBeInTheDocument()
    expect(tab115.getAttribute('aria-selected')).toBe('true')
    expect(screen.getByText('尚未连接 115 网盘')).toBeInTheDocument()
    view1.unmount()

    // 场景 2：115 接口 403 报错但光鸭健康可用 -> 默认展示健康光鸭，不被 115 报错遮蔽
    const view2 = render(
      wrap(
        <Cloud115Widget
          loading={false}
          account={null}
          guard={null}
          error={new Error('HTTP 403 Forbidden')}
          cloudGuangya={{
            configured: true,
            healthy: true,
            user_name: '光鸭正常账号',
            total: 2000,
            used: 400,
          }}
        />,
      ),
    )

    expect(screen.getByRole('heading', { name: '光鸭云盘' })).toBeInTheDocument()
    expect(screen.getByText('光鸭正常账号')).toBeInTheDocument()
    expect(screen.queryByText('115 网盘状态加载失败')).toBeNull()

    // 手动切到 115 Tab 后独立展示 115 加载失败态
    fireEvent.click(screen.getByRole('tab', { name: '115' }))
    expect(screen.getByText('115 网盘状态加载失败')).toBeInTheDocument()
    view2.unmount()

    // 场景 3：光鸭查询报错时绝不静默标绿，展示光鸭错误重试态
    render(
      wrap(
        <Cloud115Widget
          loading={false}
          account={{ configured: false }}
          guard={{ state: 'unconfigured' }}
          cloudGuangya={null}
          cloudGuangyaError={new Error('光鸭状态接口 500')}
        />,
      ),
    )

    fireEvent.click(screen.getByRole('tab', { name: '光鸭' }))
    expect(screen.getByText('光鸭云盘状态加载失败')).toBeInTheDocument()
    expect(screen.queryByText('已授权')).toBeNull()
  })

  it('GY-60: DashboardPage 刷新按钮同步失效 storage/usage 前缀与光鸭状态并重新拉取最新数据', async () => {
    let gyCalls = 0
    let u139Calls = 0
    let u115Calls = 0

    vi.spyOn(api, 'get').mockImplementation((async (endpoint: string) => {
      if (endpoint === 'cloud/guangya/status') {
        gyCalls += 1
        return {
          configured: true,
          healthy: gyCalls > 1,
          error: gyCalls > 1 ? undefined : '令牌失效',
          user_name: '光鸭同步账号',
          total: 1000,
          used: 200,
        }
      }
      if (endpoint === 'storage/usage/u115') {
        u115Calls += 1
        return { configured: false }
      }
      if (endpoint === 'storage/usage/u139') {
        u139Calls += 1
        return { configured: false }
      }
      if (endpoint === 'cloud/guard') return { state: 'unconfigured' }
      if (endpoint === 'dashboard/storage') return { total_storage: 1000, used_storage: 400 }
      if (endpoint === 'dashboard/statistic') return { movie_count: 1, tv_count: 1, user_count: 1 }
      if (endpoint === 'dashboard/downloader') return { download_speed: 0, upload_speed: 0 }
      if (endpoint === 'subscribe/') return []
      if (endpoint === 'subscribe/calendar') return []
      if (endpoint === 'download/') return []
      if (endpoint === 'site/statistic') return []
      if (endpoint === 'mediaproxy/metrics') return { enabled: false }
      if (endpoint === 'history/transfer') return { list: [] }
      return { data: {} }
    }) as any)

    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: 60_000 } },
    })
    const invalidateSpy = vi.spyOn(qc, 'invalidateQueries')

    render(wrap(<DashboardPage />, qc))

    await screen.findByRole('heading', { name: '仪表板' })
    await waitFor(() => {
      expect(gyCalls).toBe(1)
      expect(u115Calls).toBe(1)
      expect(u139Calls).toBe(1)
    })
    expect(await screen.findByText('令牌失效')).toBeInTheDocument()

    // 点击「刷新仪表板」：前缀 ['storage', 'usage'] 与 ['cloud', 'guangya', 'status'] 全部重新拉取
    fireEvent.click(screen.getByRole('button', { name: '刷新仪表板' }))
    await act(async () => {
      await new Promise(r => setTimeout(r, 420))
    })

    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['storage', 'usage'] })
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['cloud', 'guangya', 'status'] })
    await waitFor(() => {
      expect(gyCalls).toBeGreaterThanOrEqual(2)
      expect(u115Calls).toBeGreaterThanOrEqual(2)
      expect(u139Calls).toBeGreaterThanOrEqual(2)
    })
    expect(await screen.findByText('已授权')).toBeInTheDocument()
  })
})
