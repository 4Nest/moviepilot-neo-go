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
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { api } from '@/lib/api/client'
import type { PluginDashboardWidget } from '@/api/plugins'
import { useAuthStore } from '@/stores/authStore'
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

function mockDashboardWithPlugins(pluginWidgets: PluginDashboardWidget[], statePayload?: Record<string, unknown>) {
  return vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
    if (url === 'plugin/dashboard/widgets') return pluginWidgets
    if (url === 'plugin/HardDiskGuard/action/state') {
      return statePayload ?? {
        counts: { waiting: 5, moved: 19 },
        capabilities: { storage_move: { supported: true } },
      }
    }
    if (url === 'dashboard/downloader') {
      return { download_speed: 0, upload_speed: 0, download_size: 0, upload_size: 0, free_space: 0 }
    }
    if (url === 'dashboard/storage') return { total_storage: 1000, used_storage: 200 }
    if (url === 'dashboard/statistic') {
      return { movie_count: 10, tv_count: 5, episode_count: 50, user_count: 1 }
    }
    if (url === 'storage/usage/u115') return { configured: false }
    if (url === 'cloud/guard') return { state: 'unconfigured' }
    if (url === 'mediaproxy/metrics') return { enabled: false }
    if (url === 'history/transfer') return { list: [] }
    return []
  }) as any)
}

describe('DashboardPage 插件仪表盘组件集成回归', () => {
  beforeEach(() => {
    localStorage.clear()
    useAuthStore.setState({ token: 't', user: { id: 1, name: 'admin', is_superuser: true } as any, hydrated: true })
    useUIStore.getState().resetBentoWidgets()
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
  })

  it('无可用插件组件时零占位、零插件数据轮询', async () => {
    const getSpy = mockDashboardWithPlugins([])
    render(wrapQuery(<DashboardPage />))

    await waitFor(() => {
      expect(getSpy).toHaveBeenCalledWith('plugin/dashboard/widgets')
    })
    expect(screen.queryByText('硬盘守卫')).not.toBeInTheDocument()
    expect(getSpy.mock.calls.some(([url]) => String(url).includes('/action/'))).toBe(false)
  })

  it('渲染已启用插件组件并支持编辑模式隐藏（立即停止轮询）与按需添加 default_enabled=false 组件', async () => {
    const hdgWidget: PluginDashboardWidget = {
      key: 'plugin:HardDiskGuard:default',
      plugin_id: 'HardDiskGuard',
      plugin_name: '硬盘守卫',
      plugin_version: '0.2.0',
      trust_level: 'community',
      widget_id: 'default',
      title: '硬盘守卫',
      mode: 'json_schema',
      data_action: '/state',
      refresh_interval_sec: 30,
      cols: 4,
      order: 0,
      default_enabled: true,
      cards: [
        { type: 'metric', label: '等待保种', data_path: 'counts.waiting' },
        { type: 'metric', label: '已移动', data_path: 'counts.moved' },
        { type: 'status', label: '真实移动能力', data_path: 'capabilities.storage_move.supported', true_label: '已支持' },
      ],
    }
    const optionalWidget: PluginDashboardWidget = {
      key: 'plugin:OptPlug:extra',
      plugin_id: 'OptPlug',
      plugin_name: '扩展插件',
      plugin_version: '1.0.0',
      trust_level: 'official',
      widget_id: 'extra',
      title: '按需统计',
      mode: 'json_schema',
      data_action: '/metrics',
      refresh_interval_sec: 30,
      cols: 4,
      order: 1,
      default_enabled: false,
      cards: [{ type: 'metric', label: '总数', data_path: 'total' }],
    }

    const getSpy = mockDashboardWithPlugins([hdgWidget, optionalWidget])
    vi.spyOn(api, 'post').mockResolvedValue({ success: true } as any)

    render(wrapQuery(<DashboardPage />))

    // 1. default_enabled=true 的 HardDiskGuard 自动渲染；default_enabled=false 的按需卡片未自动拉取数据
    await waitFor(() => {
      expect(screen.getByRole('heading', { level: 2, name: '硬盘守卫' })).toBeInTheDocument()
      expect(screen.getByText('等待保种')).toBeInTheDocument()
      expect(screen.getByText('19')).toBeInTheDocument()
      expect(screen.getByText('已支持')).toBeInTheDocument()
    })
    expect(screen.queryByRole('heading', { level: 2, name: '按需统计' })).not.toBeInTheDocument()
    expect(getSpy).not.toHaveBeenCalledWith('plugin/OptPlug/action/metrics')

    // 2. 进入自定义编辑模式隐藏 HardDiskGuard 卡片
    fireEvent.click(screen.getByRole('button', { name: '自定义' }))
    fireEvent.click(screen.getByRole('button', { name: '隐藏 硬盘守卫' }))

    await waitFor(() => {
      expect(screen.queryByRole('heading', { level: 2, name: '硬盘守卫' })).not.toBeInTheDocument()
    })

    // 3. 在添加卡片弹窗中可以看到被隐藏的插件卡片并重新加入画布
    fireEvent.click(screen.getByRole('button', { name: /添加卡片/ }))
    const restoreBtn = await screen.findByRole('button', { name: /硬盘守卫/ })
    fireEvent.click(restoreBtn)

    await waitFor(() => {
      expect(screen.getByRole('heading', { level: 2, name: '硬盘守卫' })).toBeInTheDocument()
    })
  })

  it('插件禁用后聚合列表不再返回该组件时立即从画布卸载并停止轮询', async () => {
    const hdgWidget: PluginDashboardWidget = {
      key: 'plugin:HardDiskGuard:default',
      plugin_id: 'HardDiskGuard',
      plugin_name: '硬盘守卫',
      plugin_version: '0.2.0',
      trust_level: 'community',
      widget_id: 'default',
      title: '硬盘守卫',
      mode: 'json_schema',
      data_action: '/state',
      refresh_interval_sec: 15,
      cols: 4,
      order: 0,
      default_enabled: true,
      cards: [{ type: 'metric', label: '等待保种', data_path: 'counts.waiting' }],
    }

    let pluginEnabled = true
    let stateCalls = 0
    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'plugin/dashboard/widgets') return pluginEnabled ? [hdgWidget] : []
      if (url === 'plugin/HardDiskGuard/action/state') {
        stateCalls += 1
        return { counts: { waiting: 3 } }
      }
      if (url === 'dashboard/downloader') {
        return { download_speed: 0, upload_speed: 0, download_size: 0, upload_size: 0, free_space: 0 }
      }
      if (url === 'dashboard/storage') return { total_storage: 1000, used_storage: 200 }
      if (url === 'dashboard/statistic') {
        return { movie_count: 10, tv_count: 5, episode_count: 50, user_count: 1 }
      }
      if (url === 'storage/usage/u115') return { configured: false }
      if (url === 'cloud/guard') return { state: 'unconfigured' }
      if (url === 'mediaproxy/metrics') return { enabled: false }
      if (url === 'history/transfer') return { list: [] }
      return []
    }) as any)

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <DashboardPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    await waitFor(() => {
      expect(screen.getByRole('heading', { level: 2, name: '硬盘守卫' })).toBeInTheDocument()
      expect(stateCalls).toBe(1)
    })

    // 模拟插件被禁用，刷新聚合列表后组件卸载且不触发额外 action 请求
    pluginEnabled = false
    await qc.invalidateQueries({ queryKey: ['plugin', 'dashboard', 'widgets'] })

    await waitFor(() => {
      expect(screen.queryByRole('heading', { level: 2, name: '硬盘守卫' })).not.toBeInTheDocument()
    })
    expect(stateCalls).toBe(1)
  })
})
