import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { act, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { MediaCard, clearMediaExistsCache } from '../MediaCard'
import { api } from '@/lib/api/client'
import type { MediaItem } from '@/lib/api/types'

function createClient() {
  return new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
}

describe('MediaCard 探索页批量入库检测聚合 (Issue #338)', () => {
  const originalIO = globalThis.IntersectionObserver

  beforeEach(() => {
    clearMediaExistsCache()
    vi.restoreAllMocks()
  })

  afterEach(() => {
    clearMediaExistsCache()
    vi.restoreAllMocks()
    Object.defineProperty(globalThis, 'IntersectionObserver', {
      configurable: true,
      writable: true,
      value: originalIO,
    })
  })

  function installManualIO() {
    const callbacks = new Map<Element, IntersectionObserverCallback>()
    class ManualIO {
      cb: IntersectionObserverCallback
      constructor(cb: IntersectionObserverCallback) {
        this.cb = cb
      }
      observe(el: Element) {
        callbacks.set(el, this.cb)
      }
      unobserve(el: Element) {
        callbacks.delete(el)
      }
      disconnect() {}
      takeRecords() {
        return []
      }
    }
    Object.defineProperty(globalThis, 'IntersectionObserver', {
      configurable: true,
      writable: true,
      value: ManualIO,
    })
    return callbacks
  }

  it('20 张不同影片同时进入视口时合并为 1 次 mediaserver/exists_batch 请求并点亮已入库卡片', async () => {
    const callbacks = installManualIO()
    const getSpy = vi.spyOn(api, 'get')
    const postSpy = vi.spyOn(api, 'post').mockImplementation(async (path: string, body?: unknown) => {
      if (path === 'mediaserver/exists_batch') {
        const reqItems = (body as { items: Array<{ key: string; tmdbid?: number }> }).items
        return {
          items: reqItems.map(it => ({
            key: it.key,
            item: it.tmdbid === 900002 ? { id: 'emby-900002', server: 'Emby' } : null,
          })),
        }
      }
      return {}
    })

    const movies: MediaItem[] = Array.from({ length: 20 }, (_, i) => ({
      source: 'tmdb',
      type: '电影',
      title: `Missing-${i}`,
      year: '2026',
      tmdb_id: 900000 + i,
    }))

    render(
      <QueryClientProvider client={createClient()}>
        <MemoryRouter>
          {movies.map(m => (
            <MediaCard key={m.tmdb_id} item={m} />
          ))}
        </MemoryRouter>
      </QueryClientProvider>,
    )

    const elements = Array.from(callbacks.keys())
    expect(elements).toHaveLength(20)

    act(() => {
      for (const el of elements) {
        callbacks.get(el)!([{ isIntersecting: true, target: el } as IntersectionObserverEntry], {} as IntersectionObserver)
      }
    })

    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledTimes(1)
    })
    expect(postSpy).toHaveBeenCalledWith(
      'mediaserver/exists_batch',
      expect.objectContaining({
        items: expect.arrayContaining([
          expect.objectContaining({ tmdbid: 900000, title: 'Missing-0' }),
          expect.objectContaining({ tmdbid: 900019, title: 'Missing-19' }),
        ]),
      }),
    )
    const sentItems = (postSpy.mock.calls[0][1] as { items: unknown[] }).items
    expect(sentItems).toHaveLength(20)
    expect(getSpy).not.toHaveBeenCalledWith('mediaserver/exists', expect.anything())
    expect(await screen.findAllByTitle('已入库')).toHaveLength(1)
  })

  it('60ms 窗口内离屏卡片自动撤销不入批，批量接口 500 错误不写入负缓存', async () => {
    const callbacks = installManualIO()
    const postSpy = vi.spyOn(api, 'post').mockRejectedValueOnce(Object.assign(new Error('500'), { status: 500 }))

    const items: MediaItem[] = [
      { source: 'tmdb', type: '电影', title: 'Movie-A', year: '2026', tmdb_id: 950001 },
      { source: 'tmdb', type: '电影', title: 'Movie-B', year: '2026', tmdb_id: 950002 },
      { source: 'tmdb', type: '电影', title: 'Movie-C', year: '2026', tmdb_id: 950003 },
    ]

    const { unmount } = render(
      <QueryClientProvider client={createClient()}>
        <MemoryRouter>
          {items.map(m => (
            <MediaCard key={m.tmdb_id} item={m} />
          ))}
        </MemoryRouter>
      </QueryClientProvider>,
    )

    const elements = Array.from(callbacks.keys())
    act(() => {
      for (const el of elements) {
        callbacks.get(el)!([{ isIntersecting: true, target: el } as IntersectionObserverEntry], {} as IntersectionObserver)
      }
      // 第 3 张卡在 60ms 窗口内离屏
      callbacks.get(elements[2])!([{ isIntersecting: false, target: elements[2] } as IntersectionObserverEntry], {} as IntersectionObserver)
    })

    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledTimes(1)
    })
    const firstBatch = (postSpy.mock.calls[0][1] as { items: Array<{ tmdbid: number }> }).items
    expect(firstBatch.map(x => x.tmdbid)).toEqual([950001, 950002])

    // 500 失败后重新挂载同卡片必须重新发起请求（不可误缓存为未收录）
    unmount()
    callbacks.clear()
    postSpy.mockResolvedValueOnce({
      items: [
        { key: 'tmdb:950001:电影', item: { id: 'hit-a', server: 'Emby' } },
        { key: 'tmdb:950002:电影', item: null },
      ],
    })

    render(
      <QueryClientProvider client={createClient()}>
        <MemoryRouter>
          <MediaCard item={items[0]} />
          <MediaCard item={items[1]} />
        </MemoryRouter>
      </QueryClientProvider>,
    )
    const nextElements = Array.from(callbacks.keys())
    act(() => {
      for (const el of nextElements) {
        callbacks.get(el)!([{ isIntersecting: true, target: el } as IntersectionObserverEntry], {} as IntersectionObserver)
      }
    })

    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledTimes(2)
    })
    expect(await screen.findByTitle('已入库')).toBeInTheDocument()
  })
})
