import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { TooltipProvider, useToastStore } from '@/design-system'
import { api } from '@/lib/api/client'
import { useAuthStore } from '@/stores/authStore'
import { SubscribeFormDialog } from './SubscribeFormDialog'

function renderWithProviders(ui: React.ReactElement) {
  const qc = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
  return render(
    <QueryClientProvider client={qc}>
      <TooltipProvider delayDuration={0}>
        <MemoryRouter>{ui}</MemoryRouter>
      </TooltipProvider>
    </QueryClientProvider>,
  )
}

describe('SubscribeFormDialog 新建订阅自动回填默认订阅规则模板 (R14-08)', () => {
  beforeEach(() => {
    useToastStore.setState({ items: [] })
    useAuthStore.setState({
      token: 'admin-token',
      hydrated: true,
      user: { id: 1, name: 'admin', is_active: true, is_superuser: true },
    })
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
    useToastStore.setState({ items: [] })
    useAuthStore.setState({ token: null, user: null, hydrated: false })
  })

  it('新建电视剧订阅弹窗自动加载 DefaultTvSubscribeConfig 回填字段，提交时带出模板值且允许手动覆写', async () => {
    const getSpy = vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'system/setting/DefaultTvSubscribeConfig') {
        return {
          success: true,
          data: {
            value: {
              include: 'DefaultTVTag',
              exclude: 'CAM|TS',
              resolution: '1080[pi]|x1080',
              best_version: true,
              hold_for_best_version: true,
            },
          },
        }
      }
      if (url === 'system/setting/DefaultMovieSubscribeConfig') {
        return {
          success: true,
          data: {
            value: {
              include: 'DefaultMovieTag',
              resolution: '4K|2160p|x2160',
            },
          },
        }
      }
      return []
    }) as any)
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true, data: { id: 1 } } as any)

    renderWithProviders(
      <SubscribeFormDialog
        open
        onOpenChange={() => {}}
        media={{
          title: '模板回填测试剧',
          year: '2026',
          type: '电视剧',
          tmdb_id: 991234,
          season: 1,
        }}
      />,
    )

    await waitFor(() => {
      expect(getSpy).toHaveBeenCalledWith('system/setting/DefaultTvSubscribeConfig')
    })

    // 切换到高级 Tab 验证包含词/排除词已自动回填
    fireEvent.click(screen.getByRole('tab', { name: '高级' }))
    await waitFor(() => {
      expect(screen.getByDisplayValue('DefaultTVTag')).toBeInTheDocument()
      expect(screen.getByDisplayValue('CAM|TS')).toBeInTheDocument()
    })

    // 手动修改包含词验证用户覆盖优先
    fireEvent.change(screen.getByDisplayValue('DefaultTVTag'), {
      target: { value: 'UserOverrideTag' },
    })

    fireEvent.click(screen.getByRole('button', { name: '确认订阅' }))

    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledTimes(1)
    })
    const payload = postSpy.mock.calls[0][1] as Record<string, unknown>
    expect(payload.include).toBe('UserOverrideTag')
    expect(payload.exclude).toBe('CAM|TS')
    expect(payload.resolution).toBe('1080[pi]|x1080')
    expect(payload.best_version).toBe(true)
    expect(payload.hold_for_best_version).toBe(true)
  })

  it('新建电影订阅弹窗自动加载 DefaultMovieSubscribeConfig 回填电影默认模板', async () => {
    const getSpy = vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'system/setting/DefaultMovieSubscribeConfig') {
        return {
          success: true,
          data: {
            value: {
              include: 'MovieRemuxOnly',
              resolution: '4K|2160p|x2160',
              best_version: false,
            },
          },
        }
      }
      return []
    }) as any)
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true, data: { id: 2 } } as any)

    renderWithProviders(
      <SubscribeFormDialog
        open
        onOpenChange={() => {}}
        media={{
          title: '模板回填测试电影',
          year: '2026',
          type: '电影',
          tmdb_id: 991235,
        }}
      />,
    )

    await waitFor(() => {
      expect(getSpy).toHaveBeenCalledWith('system/setting/DefaultMovieSubscribeConfig')
    })

    fireEvent.click(screen.getByRole('tab', { name: '高级' }))
    await waitFor(() => {
      expect(screen.getByDisplayValue('MovieRemuxOnly')).toBeInTheDocument()
    })

    fireEvent.click(screen.getByRole('button', { name: '确认订阅' }))

    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledTimes(1)
    })
    const payload = postSpy.mock.calls[0][1] as Record<string, unknown>
    expect(payload.include).toBe('MovieRemuxOnly')
    expect(payload.resolution).toBe('4K|2160p|x2160')
    expect(payload.best_version).toBe(false)
  })
})
