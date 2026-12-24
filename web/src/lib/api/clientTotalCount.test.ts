import { afterEach, describe, expect, it, vi } from 'vitest'

vi.hoisted(() => {
  if (typeof globalThis.localStorage?.getItem !== 'function') {
    const map = new Map<string, string>()
    Object.defineProperty(globalThis, 'localStorage', {
      configurable: true,
      value: {
        getItem: (k: string) => map.get(k) ?? null,
        setItem: (k: string, v: string) => {
          map.set(k, String(v))
        },
        removeItem: (k: string) => {
          map.delete(k)
        },
        clear: () => map.clear(),
      },
    })
  }
})

import { api, getResponseTotalCount } from './client'

describe('api.get X-Total-Count 响应头透传 (WeakMap)', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('通过真实 api.get 解析 X-Total-Count 响应头并绑定到返回数组对象', async () => {
    const mockFetch = vi.fn(async () =>
      new Response(JSON.stringify([{ id: 1, title: '测试番剧' }]), {
        status: 200,
        headers: {
          'Content-Type': 'application/json',
          'X-Total-Count': '35',
        },
      }),
    )
    vi.stubGlobal('fetch', mockFetch)

    const items = await api.get<Array<{ id: number; title: string }>>('discover/bangumi', { page: 1 })
    expect(items).toEqual([{ id: 1, title: '测试番剧' }])
    expect(getResponseTotalCount(items)).toBe(35)
    expect(mockFetch).toHaveBeenCalledTimes(1)
  })

  it('缺少或非法 X-Total-Count 响应头时 getResponseTotalCount 返回 undefined', async () => {
    const mockFetch = vi.fn(async () =>
      new Response(JSON.stringify([{ id: 2, title: '无总数番剧' }]), {
        status: 200,
        headers: {
          'Content-Type': 'application/json',
          'X-Total-Count': 'not-a-number',
        },
      }),
    )
    vi.stubGlobal('fetch', mockFetch)

    const items = await api.get<Array<{ id: number; title: string }>>('discover/tmdb_movies', { page: 1 })
    expect(getResponseTotalCount(items)).toBeUndefined()
  })
})
