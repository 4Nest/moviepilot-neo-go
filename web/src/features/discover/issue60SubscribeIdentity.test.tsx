import type { ReactElement } from 'react'
import { describe, expect, it, vi, beforeEach } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { api } from '@/lib/api/client'
import type { MediaItem, SubscribeItem } from '@/lib/api/types'
import { buildSubscribedMediaKeySet, findMatchingSubscribe, isMediaInSubscribedSet } from './MediaCard'
import { resolveMediaExternalIds } from './mediaHref'
import { SubscribeSeasonDialog } from './SubscribeSeasonDialog'
import { buildQuickMovieSubscribePayload } from '@/features/subscribe/subscribePreferences'

function renderWithProviders(ui: ReactElement) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  return render(
    <QueryClientProvider client={qc}>
      <MemoryRouter>{ui}</MemoryRouter>
    </QueryClientProvider>,
  )
}

describe('Issue #60: TMDB 媒体身份提取、已订阅精确匹配与订阅载荷', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
  })

  it('resolveMediaExternalIds 兼容 tmdb_id、tmdbid 与 mediaid_prefix=tmdb+media_id 形态', () => {
    expect(resolveMediaExternalIds({ title: 'A', tmdb_id: 311842 }).tmdb_id).toBe(311842)
    expect(resolveMediaExternalIds({ title: 'B', tmdbid: 311842 } as MediaItem).tmdb_id).toBe(311842)
    expect(
      resolveMediaExternalIds({
        title: 'C',
        mediaid_prefix: 'tmdb',
        media_id: '311842',
      }).tmdb_id,
    ).toBe(311842)
    expect(
      resolveMediaExternalIds({
        title: 'D',
        source: 'themoviedb',
        media_id: 'tmdb:311842',
      }).tmdb_id,
    ).toBe(311842)
  })

  it('TMDB 卡片(tmdb_id=311842)不会被仅绑定豆瓣ID(tmdbid=0, doubanid=37923549)的同名订阅误判为已订阅', () => {
    const legacyDoubanSub: SubscribeItem = {
      id: 25,
      name: 'FX战士久留美',
      year: '2026',
      type: '电视剧',
      tmdbid: 0,
      doubanid: '37923549',
      season: 1,
      state: 'R',
    }
    const subSet = buildSubscribedMediaKeySet([legacyDoubanSub])
    const tmdbCard: MediaItem = {
      source: 'themoviedb',
      type: '电视剧',
      title: 'FX战士久留美',
      year: '2026',
      tmdb_id: 311842,
    }
    expect(isMediaInSubscribedSet(tmdbCard, subSet)).toBe(false)
    expect(findMatchingSubscribe(tmdbCard, [legacyDoubanSub])).toBeUndefined()

    // 而同 TMDB ID 订阅应精确命中
    const tmdbSub: SubscribeItem = {
      id: 26,
      name: 'FX战士久留美',
      year: '2026',
      type: '电视剧',
      tmdbid: 311842,
      season: 1,
      state: 'R',
    }
    const tmdbSubSet = buildSubscribedMediaKeySet([tmdbSub])
    expect(isMediaInSubscribedSet(tmdbCard, tmdbSubSet)).toBe(true)
    expect(findMatchingSubscribe(tmdbCard, [tmdbSub])?.id).toBe(26)
  })

  it('buildQuickMovieSubscribePayload 对仅有 mediaid_prefix=tmdb+media_id 的媒体也能传入正整数 tmdbid', () => {
    const payload = buildQuickMovieSubscribePayload({
      title: '测试电影',
      year: '2026',
      type: '电影',
      mediaid_prefix: 'tmdb',
      media_id: '311842',
    })
    expect(payload.tmdbid).toBe(311842)
  })

  it('SubscribeSeasonDialog 从携带 tmdbid 或 mediaid_prefix=tmdb 的卡片发起订阅时准确提交 tmdbid=311842', async () => {
    const user = userEvent.setup()
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path.startsWith('media/groups/')) return []
      if (path.startsWith('media/tmdb%3A311842')) {
        return {
          tmdb_id: 311842,
          title: 'FX战士久留美',
          season_info: [{ season_number: 1, name: '第 1 季', episode_count: 12 }],
        }
      }
      return []
    })
    vi.spyOn(api, 'post').mockImplementation(async (path: string) => {
      if (path === 'mediaserver/notexists') {
        return [{ season: 1, episodes: [12], total_episode: 12, start_episode: 1 }]
      }
      if (path === 'subscribe/') {
        return { success: true, data: { id: 26 } }
      }
      return {}
    })

    const media = {
      source: 'themoviedb',
      type: '电视剧',
      title: 'FX战士久留美',
      year: '2026',
      tmdbid: 311842,
    } as unknown as MediaItem

    renderWithProviders(
      <SubscribeSeasonDialog open onOpenChange={vi.fn()} media={media} />,
    )

    const confirmBtn = await screen.findByRole('button', { name: /确认订阅/i })
    await user.click(confirmBtn)

    await waitFor(() => {
      expect(api.post).toHaveBeenCalledWith(
        'subscribe/',
        expect.objectContaining({
          tmdbid: 311842,
          season: 1,
        }),
      )
    })
  })
})
