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
import { api } from '@/lib/api/client'
import { useAuthStore } from '@/stores/authStore'
import MediaDetailPage from './MediaDetailPage'

describe('Batch 5A: MediaDetailPage 剧集组隔离回归 (H10-R29-01)', () => {
  beforeEach(() => {
    localStorage.clear()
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
    localStorage.clear()
    useToastStore.setState({ items: [] })
    useAuthStore.setState({ token: null, user: null, hydrated: false })
  })

  it('H10-R29-01: 主剧集选中剧集组后，点击相关推荐卡片订阅不泄漏主剧集 selectedEpisodeGroup，主剧集自身订阅仍正常透传', async () => {
    const requestedGroupSeasonCalls: Array<{ url: string; params: unknown }> = []

    vi.spyOn(api, 'get').mockImplementation((async (url: string, params?: unknown) => {
      if (url === 'media/tmdb:1001' || url === 'media/tmdb%3A1001') {
        return {
          source: 'tmdb',
          type: '电视剧',
          title: '主剧集A',
          year: '2026',
          tmdb_id: 1001,
          number_of_seasons: 2,
          season_info: [
            { season_number: 1, name: '第 1 季', episode_count: 12 },
            { season_number: 2, name: '第 2 季', episode_count: 12 },
          ],
          episode_groups: [
            { id: 'grp-show-a', name: 'A剧集组', group_count: 1, episode_count: 24 },
          ],
          recommendations: [
            {
              source: 'tmdb',
              type: '电视剧',
              title: '推荐剧集B',
              year: '2026',
              tmdb_id: 2002,
            },
          ],
        }
      }
      if (url === 'media/tmdb:2002' || url === 'media/tmdb%3A2002') {
        return {
          source: 'tmdb',
          type: '电视剧',
          title: '推荐剧集B',
          year: '2026',
          tmdb_id: 2002,
          season_info: [{ season_number: 1, name: '第 1 季', episode_count: 10 }],
          episode_groups: [],
        }
      }
      if (url.startsWith('media/group/seasons/')) {
        requestedGroupSeasonCalls.push({ url, params })
        return [{ season_number: 1, name: '重组第 1 季', episode_count: 24 }]
      }
      if (url === 'media/seasons') {
        return [{ season_number: 1, name: '第 1 季', episode_count: 10 }]
      }
      if (url === 'mediaserver/exists') return { item: null }
      if (url === 'subscribe/') return []
      return []
    }) as typeof api.get)

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <TooltipProvider delayDuration={0}>
          <MemoryRouter initialEntries={['/media/tmdb%3A1001?type=%E7%94%B5%E8%A7%86%E5%89%A7']}>
            <Routes>
              <Route path="/media/:id" element={<MediaDetailPage />} />
            </Routes>
          </MemoryRouter>
        </TooltipProvider>
      </QueryClientProvider>,
    )

    // 等待主剧集和相关推荐渲染完成
    await waitFor(() => {
      expect(screen.getByText('主剧集A')).toBeInTheDocument()
      expect(screen.getByText('推荐剧集B')).toBeInTheDocument()
    })

    // 主剧集选中剧集组 grp-show-a
    const groupBtn = await screen.findByRole('button', { name: /A剧集组/ })
    fireEvent.click(groupBtn)
    await waitFor(() => {
      expect(requestedGroupSeasonCalls.some(c => c.url === 'media/group/seasons/grp-show-a')).toBe(true)
    })

    requestedGroupSeasonCalls.length = 0

    // 悬停并点击「相关推荐」中「推荐剧集B」卡片的订阅按钮
    const recCardLink = screen.getByRole('link', { name: /推荐剧集B/ })
    fireEvent.mouseEnter(recCardLink.parentElement || recCardLink)
    fireEvent.pointerEnter(recCardLink.parentElement || recCardLink)
    const recSubBtn = await screen.findByRole('button', { name: /订阅 推荐剧集B/ })
    fireEvent.click(recSubBtn)

    await waitFor(() => {
      expect(screen.getByRole('dialog')).toBeInTheDocument()
    })
    await new Promise(resolve => setTimeout(resolve, 30))

    // 推荐剧集 B 的弹窗绝不能携带主剧集 A 的 grp-show-a 请求剧集组接口
    const leakedCalls = requestedGroupSeasonCalls.filter(
      c => c.url === 'media/group/seasons/grp-show-a' && (c.params as { tmdbid?: number })?.tmdbid === 2002,
    )
    expect(leakedCalls).toHaveLength(0)

    // 关闭推荐卡片弹窗后，点击主剧集 A 的「订阅」按钮应正常透传 grp-show-a
    fireEvent.keyDown(document.body, { key: 'Escape' })
    const mainSubBtn = screen.getAllByRole('button', { name: '订阅' })[0]
    fireEvent.click(mainSubBtn)
    await waitFor(() => {
      expect(
        requestedGroupSeasonCalls.some(
          c => c.url === 'media/group/seasons/grp-show-a' && (c.params as { tmdbid?: number })?.tmdbid === 1001,
        ),
      ).toBe(true)
    })
  })
})
