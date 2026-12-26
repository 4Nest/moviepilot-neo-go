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
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { TooltipProvider, useToastStore } from '@/design-system'
import { api, isSameOriginApiUrl } from '@/lib/api/client'
import { useAuthStore } from '@/stores/authStore'
import MediaBrowsePage, { sanitizeBrowseApiPath } from './MediaBrowsePage'
import RecommendPage from './RecommendPage'

describe('Batch 5A: MediaBrowsePage 路径安全与 RecommendPage 缓存一致性回归', () => {
  beforeEach(() => {
    localStorage.clear()
    useToastStore.setState({ items: [] })
    useAuthStore.setState({
      token: 'jwt-test-secret-token',
      hydrated: true,
      user: { id: 1, name: 'admin', is_active: true, is_superuser: true },
    })
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
    localStorage.clear()
    useToastStore.setState({ items: [] })
    useAuthStore.setState({ token: null, user: null, hydrated: false })
  })

  it('H20-R18-01: sanitizeBrowseApiPath 拒绝绝对 URL、协议相对与非法前缀，仅放行站内相对浏览路径', () => {
    expect(sanitizeBrowseApiPath('')).toBe('media/search')
    expect(sanitizeBrowseApiPath('recommend/tmdb_trending')).toBe('recommend/tmdb_trending')
    expect(sanitizeBrowseApiPath('discover/bangumi_calendar')).toBe('discover/bangumi_calendar')

    expect(sanitizeBrowseApiPath('https://evil.example/collect')).toBeNull()
    expect(sanitizeBrowseApiPath('http://evil.example/collect')).toBeNull()
    expect(sanitizeBrowseApiPath('//evil.example/collect')).toBeNull()
    expect(sanitizeBrowseApiPath('/media/search')).toBeNull()
    expect(sanitizeBrowseApiPath('media/../system/setting')).toBeNull()
    expect(sanitizeBrowseApiPath('system/setting/API_TOKEN')).toBeNull()
    expect(sanitizeBrowseApiPath('media\\search')).toBeNull()
  })

  it('H20-R18-01: api/client 仅对同源或相对路径附带 Authorization Bearer，跨域绝对 URL 不泄露 JWT', async () => {
    expect(isSameOriginApiUrl('/api/v1/media/search')).toBe(true)
    expect(isSameOriginApiUrl('media/search')).toBe(true)
    expect(isSameOriginApiUrl(`${window.location.origin}/api/v1/media/search`)).toBe(true)
    expect(isSameOriginApiUrl('https://evil.example/collect')).toBe(false)
    expect(isSameOriginApiUrl('//evil.example/collect')).toBe(false)
    expect(isSameOriginApiUrl('/\\evil.example/collect')).toBe(false)

    const captured: Array<{ url: string; auth: string | null }> = []
    vi.spyOn(globalThis, 'fetch').mockImplementation((async (input: RequestInfo | URL, init?: RequestInit) => {
      const headers = new Headers(init?.headers)
      captured.push({ url: String(input), auth: headers.get('Authorization') })
      return new Response(JSON.stringify([]), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    }) as typeof fetch)

    await api.get('https://evil.example/collect')
    await api.get('//evil.example/collect')
    await api.get('media/search', { title: 'Test' })

    expect(captured[0]).toEqual({ url: 'https://evil.example/collect', auth: null })
    expect(captured[1]).toEqual({ url: '//evil.example/collect', auth: null })
    expect(captured[2].url).toBe('/api/v1/media/search?title=Test')
    expect(captured[2].auth).toBe('Bearer jwt-test-secret-token')
  })

  it('H20-R18-01: MediaBrowsePage 挂载恶意 /browse/* 通配段时不发起任何跨域请求并渲染无效路径提示', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((async () => {
      return new Response(JSON.stringify([]), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    }) as typeof fetch)

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <TooltipProvider delayDuration={0}>
          <MemoryRouter initialEntries={['/browse/https:%2F%2Fevil.example%2Fcollect?title=Test']}>
            <Routes>
              <Route path="/browse/*" element={<MediaBrowsePage />} />
            </Routes>
          </MemoryRouter>
        </TooltipProvider>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('无效的浏览路径')).toBeInTheDocument()
    await new Promise(resolve => setTimeout(resolve, 20))

    const leakedCalls = fetchSpy.mock.calls.filter(([input]) => String(input).includes('evil.example'))
    expect(leakedCalls).toHaveLength(0)
  })

  it('H20-R18-04: RecommendPage 保存自定义推荐榜单后同步更新查询缓存，5 分钟内重进不回滚', async () => {
    let remoteConfig: Record<string, boolean> = {
      流行趋势: true,
      正在热映: true,
    }

    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'user/config/Recommend') {
        return { success: true, data: { value: remoteConfig } }
      }
      if (url === 'subscribe/') return []
      return [
        {
          title: '测试影片',
          year: '2026',
          type: '电影',
          tmdb_id: 1001,
          source: 'tmdb',
        },
      ]
    }) as typeof api.get)

    vi.spyOn(api, 'post').mockImplementation((async (url: string, body?: unknown) => {
      if (url === 'user/config/Recommend' && body && typeof body === 'object') {
        remoteConfig = { ...(body as Record<string, boolean>) }
        return { success: true }
      }
      return { success: true }
    }) as typeof api.post)

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const renderPage = () =>
      render(
        <QueryClientProvider client={qc}>
          <TooltipProvider delayDuration={0}>
            <MemoryRouter initialEntries={['/recommend']}>
              <RecommendPage />
            </MemoryRouter>
          </TooltipProvider>
        </QueryClientProvider>,
      )

    const first = renderPage()
    await waitFor(() => {
      expect(screen.getByText('流行趋势')).toBeInTheDocument()
    })

    fireEvent.click(screen.getByRole('button', { name: /自定义/ }))
    const trendingRow = await screen.findByText('流行趋势', { selector: 'div, span, label, p' })
    const rowContainer = trendingRow.closest('div')?.parentElement
    const switchBtn = rowContainer?.querySelector('[role="switch"]') as HTMLElement | null
    expect(switchBtn).toBeTruthy()
    fireEvent.click(switchBtn!)
    fireEvent.click(screen.getByRole('button', { name: /保存/ }))

    await waitFor(() => {
      const cached = qc.getQueryData<Record<string, boolean>>(['user', 'config', 'Recommend'])
      expect(cached?.['流行趋势']).toBe(false)
    })

    first.unmount()

    renderPage()
    await new Promise(resolve => setTimeout(resolve, 30))

    expect(screen.queryByRole('heading', { name: '流行趋势' })).not.toBeInTheDocument()
    const stored = JSON.parse(localStorage.getItem('MP_RECOMMEND') || '{}') as Record<string, boolean>
    expect(stored['流行趋势']).toBe(false)
  })
})
