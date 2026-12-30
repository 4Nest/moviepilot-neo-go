import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { TooltipProvider, useToastStore } from '@/design-system'
import { api } from '@/lib/api/client'
import { useAuthStore } from '@/stores/authStore'
import { SubscribeFormDialog } from './SubscribeFormDialog'
import { sanitizeSubscribeUpdatePayload } from './subscribeHelpers'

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

describe('Issue #603 洗版时限（极简原生内置）前端表单与载荷保护', () => {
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

  it('默认订阅规则弹窗支持按电影/剧集独立设置默认洗版时限且无多余重置开关', async () => {
    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'system/setting/DefaultMovieSubscribeConfig') {
        return { success: true, data: { value: { best_version: true, best_version_timeout_days: 14 } } }
      }
      if (url === 'system/setting/DefaultTvSubscribeConfig') {
        return { success: true, data: { value: { best_version: false, best_version_timeout_days: 30 } } }
      }
      return []
    }) as any)
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true } as any)

    renderWithProviders(
      <SubscribeFormDialog open onOpenChange={() => {}} defaultConfigMode defaultMediaType="movie" />,
    )

    const input = await screen.findByLabelText('默认电影洗版时限（天）')
    await waitFor(() => {
      expect(input).toHaveValue('14')
    })

    // 确认未引入冗余「重置计时」开关
    expect(screen.queryByText(/重置计时/)).not.toBeInTheDocument()

    fireEvent.change(input, { target: { value: '21' } })
    fireEvent.click(screen.getByRole('button', { name: '保存默认规则' }))

    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith(
        'system/setting/DefaultMovieSubscribeConfig',
        expect.objectContaining({ best_version_timeout_days: 21 }),
      )
    })
  })

  it('单订阅新建模式留空继承全局默认（不固化默认值），支持显式 0 与自定义正数覆盖并拦截非法输入', async () => {
    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'system/setting/DefaultMovieSubscribeConfig') {
        return { success: true, data: { value: { best_version: true, best_version_timeout_days: 14 } } }
      }
      return []
    }) as any)
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true, data: { id: 11 } } as any)

    renderWithProviders(
      <SubscribeFormDialog
        open
        onOpenChange={() => {}}
        media={{ title: '时限测试电影', year: '2026', type: '电影', tmdb_id: 603900 }}
      />,
    )

    const input = await screen.findByLabelText('洗版时限（天）')
    await waitFor(() => {
      expect(screen.getByText(/留空沿用默认（当前 14 天），0 表示不限/)).toBeInTheDocument()
    })
    // 新建时单订阅输入框必须保持留空，以便动态继承全局默认
    expect(input).toHaveValue('')

    // 非法输入（负数）实时提示并阻止提交
    fireEvent.change(input, { target: { value: '-2' } })
    expect(screen.getByRole('alert')).toHaveTextContent('请输入大于等于 0 的整数天数，或留空')
    fireEvent.click(screen.getByRole('button', { name: '确认订阅' }))
    expect(postSpy).not.toHaveBeenCalled()

    // 显式输入 0（本订阅不限）提交 best_version_timeout_days: 0
    fireEvent.change(input, { target: { value: '0' } })
    fireEvent.click(screen.getByRole('button', { name: '确认订阅' }))

    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledTimes(1)
    })
    const payload = postSpy.mock.calls[0][1] as Record<string, unknown>
    expect(payload.best_version_timeout_days).toBe(0)
  })

  it('单订阅编辑模式清空洗版时限时显式提交 null 恢复沿用默认，且清理受保护运行态 note 键', async () => {
    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'system/setting/DefaultMovieSubscribeConfig') {
        return { success: true, data: { value: { best_version_timeout_days: 10 } } }
      }
      return []
    }) as any)
    const putSpy = vi.spyOn(api, 'put').mockResolvedValue({ success: true } as any)

    renderWithProviders(
      <SubscribeFormDialog
        open
        onOpenChange={() => {}}
        subscribe={{
          id: 88,
          name: '编辑清空时限电影',
          year: '2026',
          type: '电影',
          state: 'R',
          best_version: true,
          best_version_timeout_days: 7,
        }}
      />,
    )

    const input = await screen.findByLabelText('洗版时限（天）')
    expect(input).toHaveValue('7')

    fireEvent.change(input, { target: { value: '' } })
    fireEvent.click(screen.getByRole('button', { name: '保存修改' }))

    await waitFor(() => {
      expect(putSpy).toHaveBeenCalledTimes(1)
    })
    const payload = putSpy.mock.calls[0][1] as Record<string, unknown>
    expect(payload.best_version_timeout_days).toBeNull()

    // 校验 sanitizeSubscribeUpdatePayload 会剥离运行态计时器 note 键与 archive_reason
    const sanitized = sanitizeSubscribeUpdatePayload({
      id: 88,
      best_version_timeout_days: 0,
      archive_reason: 'best_version_timeout',
      note: {
        user_note: 'keep',
        best_version_started_at: '2026-01-01T00:00:00Z',
        best_version_paused_at: '2026-01-02T00:00:00Z',
        best_version_elapsed_seconds: 86400,
        best_version_last_upgrade_at: '2026-01-01T12:00:00Z',
        archive_reason: 'best_version_timeout',
      },
    })
    expect(sanitized.best_version_timeout_days).toBe(0)
    expect(sanitized.archive_reason).toBeUndefined()
    expect(sanitized.note).toEqual({ user_note: 'keep' })
  })
})
