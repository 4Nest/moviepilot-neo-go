import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

vi.hoisted(() => {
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
})
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { CommentThread, TooltipProvider, useToastStore } from '@/design-system'
import { api } from '@/lib/api/client'
import type { SubscribeItem } from '@/lib/api/types'
import { useAuthStore } from '@/stores/authStore'
import { useUIStore } from '@/stores/uiStore'
import { LogModal } from '@/features/logs/LogModal'
import { SubscribeCard } from './SubscribeCard'
import { SubscribeDecisionDialog } from './SubscribeDecisionDialog'
import { SubscribeFormDialog } from './SubscribeFormDialog'
import SubscribePage from './SubscribePage'
import type { NormalizedDecisionHistory } from './normalizeSubscribe'

function renderWithProviders(ui: React.ReactElement, qc?: QueryClient) {
  const client =
    qc ||
    new QueryClient({
      defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
    })
  return {
    qc: client,
    ...render(
      <QueryClientProvider client={client}>
        <TooltipProvider delayDuration={0}>
          <MemoryRouter>{ui}</MemoryRouter>
        </TooltipProvider>
      </QueryClientProvider>,
    ),
  }
}

const SAMPLE_TV_SUB: SubscribeItem = {
  id: 42,
  name: '测试剧集特别篇',
  year: '2026',
  type: '电视剧',
  tmdbid: 55001,
  season: 0,
  state: 'R',
  total_episode: 4,
  lack_episode: 2,
  last_error_trace_id: 'trace-sub-42',
  note: { explicit_season_zero: true },
}

const SAMPLE_ROUND_2 = {
  round_id: 'round-2',
  trigger: 'manual',
  timestamp: '2026-12-26T10:00:00Z',
  trace_id: 'trace-round-2',
  total_found: 2,
  selected_count: 0,
  rejected_l1_count: 1,
  rejected_blacklist_count: 0,
  covered_inflight_count: 0,
  covered_existing_count: 0,
  delta_insufficient_count: 1,
  folded_by_season_pack_count: 0,
  season_pack_used: false,
  skip_reason: '最新轮跳过原因_ALPHA',
  candidates: [
    {
      candidate_id: 'cand-unsafe',
      title: 'Unsafe.Release.S01E01.1080p',
      site_name: 'DemoSite',
      outcome: 'rejected_l1' as const,
      reason: '分辨率不满足规则',
      episodes: [1],
      is_season_pack: false,
      seeders: 10,
      size: 1024 * 1024 * 500,
      page_url: 'javascript:alert(1)',
      traces: [],
    },
    {
      candidate_id: 'cand-safe',
      title: 'Safe.Release.S01E01.2160p',
      site_name: 'DemoSite',
      outcome: 'rejected_delta' as const,
      reason: '分差不足',
      episodes: [1],
      is_season_pack: false,
      seeders: 25,
      size: 1024 * 1024 * 900,
      page_url: 'https://tracker.example/details?id=100',
      traces: [],
    },
  ],
}

const SAMPLE_ROUND_1 = {
  round_id: 'round-1',
  trigger: 'auto',
  timestamp: '2026-12-25T10:00:00Z',
  trace_id: 'trace-round-1',
  total_found: 0,
  selected_count: 0,
  rejected_l1_count: 0,
  rejected_blacklist_count: 0,
  covered_inflight_count: 0,
  covered_existing_count: 0,
  delta_insufficient_count: 0,
  folded_by_season_pack_count: 0,
  season_pack_used: false,
  skip_reason: '历史轮跳过原因_BETA',
  candidates: [],
}

const SAMPLE_HISTORY: NormalizedDecisionHistory = {
  holdMode: false,
  latest: SAMPLE_ROUND_2,
  rounds: [SAMPLE_ROUND_2, SAMPLE_ROUND_1],
}

describe('Batch 5A: 订阅第 0 季、排序缓存、权限边界、溯源刷新与链接清洗回归', () => {
  beforeEach(() => {
    localStorage.clear()
    useToastStore.setState({ items: [] })
    useUIStore.getState().closeLogModal()
    useAuthStore.setState({
      token: 'admin-token',
      hydrated: true,
      user: { id: 1, name: 'admin', is_active: true, is_superuser: true },
    })
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
    localStorage.clear()
    useToastStore.setState({ items: [] })
    useUIStore.getState().closeLogModal()
    useAuthStore.setState({ token: null, user: null, hydrated: false })
  })

  it('H20-R18-02: SubscribeFormDialog 编辑第 0 季（特别篇）保存时保留 season=0 并透传 explicit_season_zero', async () => {
    vi.spyOn(api, 'get').mockImplementation((async () => []) as typeof api.get)
    const putSpy = vi.spyOn(api, 'put').mockResolvedValue({ success: true })

    renderWithProviders(
      <SubscribeFormDialog open onOpenChange={() => {}} subscribe={SAMPLE_TV_SUB} />,
    )

    const seasonInput = await screen.findByDisplayValue('0')
    expect(seasonInput).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: /保存修改/ }))

    await waitFor(() => {
      expect(putSpy).toHaveBeenCalledTimes(1)
    })
    const [url, payload] = putSpy.mock.calls[0] as [string, Record<string, unknown>]
    expect(url).toBe('subscribe/')
    expect(payload.season).toBe(0)
    expect(payload.explicit_season_zero).toBe(true)
  })

  it('H20-R18-03: SubscribePage 保存自定义排序后同步更新 orderConfigQuery 缓存，60s 内切页不回滚', async () => {
    let remoteTvOrder = [{ id: 101 }, { id: 102 }]
    const tvSubs: SubscribeItem[] = [
      { id: 101, name: '剧集甲', year: '2026', type: '电视剧', tmdbid: 101, season: 1, state: 'R' },
      { id: 102, name: '剧集乙', year: '2026', type: '电视剧', tmdbid: 102, season: 1, state: 'R' },
      { id: 201, name: '电影甲', year: '2026', type: '电影', tmdbid: 201, state: 'R' },
    ]

    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'subscribe/') return tvSubs
      if (url === 'user/config/SubscribeTvOrder') return { data: { value: remoteTvOrder } }
      if (url === 'user/config/SubscribeMovieOrder') return { data: { value: [{ id: 201 }] } }
      if (url === 'subscribe/calendar') return []
      return []
    }) as typeof api.get)

    vi.spyOn(api, 'post').mockImplementation((async (url: string, body?: unknown) => {
      if (url === 'user/config/SubscribeTvOrder' && Array.isArray(body)) {
        remoteTvOrder = body as Array<{ id: number }>
      }
      return { success: true }
    }) as typeof api.post)

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })
    const { rerender } = renderWithProviders(<SubscribePage defaultMediaType="tv" />, qc)

    await waitFor(() => {
      expect(screen.getByText('剧集甲')).toBeInTheDocument()
      expect(screen.getByText('剧集乙')).toBeInTheDocument()
    })

    // 通过「订阅工具菜单」进入排序模式并将「剧集乙」前移到首位
    fireEvent.keyDown(screen.getByRole('button', { name: '订阅工具菜单' }), { key: 'Enter' })
    const sortMenuItem = await screen.findByRole('menuitem', { name: '排序' })
    fireEvent.click(sortMenuItem)
    const moveUpBtn = await screen.findByRole('button', { name: '前移 剧集乙' })
    fireEvent.click(moveUpBtn)

    await waitFor(() => {
      expect(qc.getQueryData(['user', 'config', 'SubscribeTvOrder'])).toEqual([102, 101])
    })

    // 切到「电影订阅」再切回「电视剧订阅」，断言顺序保持 [剧集乙, 剧集甲] 不被 60s 旧缓存覆写
    rerender(
      <QueryClientProvider client={qc}>
        <TooltipProvider delayDuration={0}>
          <MemoryRouter>
            <SubscribePage defaultMediaType="movie" />
          </MemoryRouter>
        </TooltipProvider>
      </QueryClientProvider>,
    )
    await waitFor(() => {
      expect(screen.getByText('电影甲')).toBeInTheDocument()
    })
    rerender(
      <QueryClientProvider client={qc}>
        <TooltipProvider delayDuration={0}>
          <MemoryRouter>
            <SubscribePage defaultMediaType="tv" />
          </MemoryRouter>
        </TooltipProvider>
      </QueryClientProvider>,
    )
    await waitFor(() => {
      const a = screen.getByText('剧集甲')
      const b = screen.getByText('剧集乙')
      expect(Boolean(b.compareDocumentPosition(a) & Node.DOCUMENT_POSITION_FOLLOWING)).toBe(true)
    })
  })

  it('H20-R18-06 & H20-R18-07 & H20-R18-09: 普通成员隐藏强制下载与日志入口，LogModal 拒绝请求管理员接口，危险 page_url 被过滤', async () => {
    useAuthStore.setState({
      token: 'member-token',
      hydrated: true,
      user: { id: 2, name: 'member', is_active: true, is_superuser: false },
    })

    const getSpy = vi.spyOn(api, 'get').mockResolvedValue({ items: [], scopes: [] })
    const onForceRelease = vi.fn()
    const onOpenLogs = vi.fn()

    renderWithProviders(
      <SubscribeDecisionDialog
        open
        onOpenChange={() => {}}
        subscribe={SAMPLE_TV_SUB}
        history={SAMPLE_HISTORY}
        inFlightLabel=""
        onSearchNow={() => {}}
        onEdit={() => {}}
        onToggleState={() => {}}
        onForceRelease={onForceRelease}
        onOpenLogs={onOpenLogs}
      />,
    )

    // H20-R18-06: 普通成员不可见「强制下载」
    expect(screen.queryByRole('button', { name: /强制下载/ })).not.toBeInTheDocument()
    // H20-R18-07: 普通成员不可见「查看详细日志」
    expect(screen.queryByRole('button', { name: /查看详细日志/ })).not.toBeInTheDocument()

    // H20-R18-09: javascript: page_url 不渲染链接，仅 https:// 渲染且带 noopener noreferrer
    expect(screen.queryByRole('link', { name: /Unsafe\.Release/ })).not.toBeInTheDocument()
    const safeLink = screen.getByRole('link', { name: /Safe\.Release/ })
    expect(safeLink).toHaveAttribute('href', 'https://tracker.example/details?id=100')
    expect(safeLink).toHaveAttribute('rel', 'noopener noreferrer')

    cleanup()

    // H20-R18-07: 移动端 SubscribeCard 抽屉也不显示「查看追踪日志」，且 LogModal 拒绝请求管理员接口
    renderWithProviders(
      <>
        <SubscribeCard
          subscribe={SAMPLE_TV_SUB}
          isMobile
          onOpenDecision={() => {}}
          onEdit={() => {}}
          onForceSearch={() => {}}
          onToggleState={() => {}}
          onDelete={() => {}}
          onOpenMediaDetail={() => {}}
          onOpenLogs={onOpenLogs}
        />
        <LogModal />
      </>,
    )

    const moreBtn = screen.getByRole('button', { name: /更多操作/ })
    fireEvent.click(moreBtn)
    expect(screen.queryByText('查看追踪日志')).not.toBeInTheDocument()

    // H20-R18-07: 即使强行触发 openLogModal，LogModal 也拦截并不发 system/logging/* 请求
    act(() => {
      useUIStore.getState().openLogModal({ scope: 'subscribe', traceId: 'trace-sub-42' })
    })
    await new Promise(resolve => setTimeout(resolve, 25))
    expect(screen.queryByText('实时日志')).not.toBeInTheDocument()
    const logApiCalls = getSpy.mock.calls.filter(([url]) => String(url).startsWith('system/logging'))
    expect(logApiCalls).toHaveLength(0)
  })

  it('H20-R18-08: CommentThread 响应 initial prop 更新，且 SubscribeDecisionDialog 切换轮次后溯源对话实时同步', async () => {
    const { rerender } = render(
      <CommentThread
        title="测试对话"
        messages={[
          { id: 'r2', author: { name: '引擎', assistant: true }, createdAt: 1700000000000, text: 'ROUND_TWO_TEXT' },
        ]}
        currentUser={{ name: '管理员' }}
      />,
    )
    expect(screen.getByText('ROUND_TWO_TEXT')).toBeInTheDocument()

    rerender(
      <CommentThread
        title="测试对话"
        messages={[
          { id: 'r1', author: { name: '引擎', assistant: true }, createdAt: 1700000000000, text: 'ROUND_ONE_TEXT' },
        ]}
        currentUser={{ name: '管理员' }}
      />,
    )
    await waitFor(() => {
      expect(screen.getByText('ROUND_ONE_TEXT')).toBeInTheDocument()
      expect(screen.queryByText('ROUND_TWO_TEXT')).not.toBeInTheDocument()
    })

    cleanup()

    renderWithProviders(
      <SubscribeDecisionDialog
        open
        onOpenChange={() => {}}
        subscribe={SAMPLE_TV_SUB}
        history={SAMPLE_HISTORY}
        inFlightLabel=""
        onSearchNow={() => {}}
        onEdit={() => {}}
        onToggleState={() => {}}
        onForceRelease={() => {}}
        onOpenLogs={() => {}}
      />,
    )

    expect(document.querySelector('.ui-ctc__text')?.textContent).toContain('最新轮跳过原因_ALPHA')

    fireEvent.click(screen.getByRole('button', { name: /#1/ }))
    await waitFor(() => {
      const threadText = document.querySelector('.ui-ctc__text')?.textContent || ''
      expect(threadText).toContain('历史轮跳过原因_BETA')
      expect(threadText).not.toContain('最新轮跳过原因_ALPHA')
    })
  })
})
