import { describe, expect, it } from 'vitest'
import type { MediaItem, SubscribeItem } from '@/lib/api/types'
import {
  buildSubscribedMediaKeySet,
  findMatchingSubscribe,
  isMediaInSubscribedSet,
} from './MediaCard'
import {
  buildQuickMovieSubscribePayload,
  resolveSubscribeMediaIdentity,
} from '@/features/subscribe/subscribePreferences'

describe('Issue #60: 跨数据源已订阅判定隔离与媒体来源身份字段', () => {
  const doubanOnlySub: SubscribeItem = {
    id: 25,
    name: 'FX战士久留美',
    year: '2026',
    type: '电视剧',
    tmdbid: 0,
    doubanid: '37923549',
    media_source: 'douban',
    media_id: '37923549',
    season: 1,
    state: 'R',
  }

  const tmdbCardItem: MediaItem = {
    title: 'FX战士久留美',
    year: '2026',
    type: '电视剧',
    source: 'themoviedb',
    tmdb_id: 311842,
  }

  it('存在仅绑定 douban_id 且 tmdbid=0 的同名订阅时，TMDB 卡片不得误判为已订阅', () => {
    const keySet = buildSubscribedMediaKeySet([doubanOnlySub])
    expect(isMediaInSubscribedSet(tmdbCardItem, keySet)).toBe(false)
    expect(findMatchingSubscribe(tmdbCardItem, [doubanOnlySub])).toBeUndefined()

    // 同一豆瓣条目本身仍应匹配成功
    const doubanCardItem: MediaItem = {
      title: 'FX战士久留美',
      year: '2026',
      type: '电视剧',
      source: 'douban',
      douban_id: '37923549',
    }
    expect(isMediaInSubscribedSet(doubanCardItem, keySet)).toBe(true)
    expect(findMatchingSubscribe(doubanCardItem, [doubanOnlySub])?.id).toBe(25)
  })

  it('仅当卡片与订阅均无任何外部 ID 时才允许回退按片名匹配', () => {
    const manualSub: SubscribeItem = {
      id: 99,
      name: '无ID测试剧',
      year: '2026',
      type: '电视剧',
      season: 1,
      state: 'R',
    }
    const manualItem: MediaItem = {
      title: '无ID测试剧',
      year: '2026',
      type: '电视剧',
    }
    const keySet = buildSubscribedMediaKeySet([manualSub])
    expect(isMediaInSubscribedSet(manualItem, keySet)).toBe(true)
    expect(findMatchingSubscribe(manualItem, [manualSub])?.id).toBe(99)

    // 带明确 TMDB ID 的卡片不得命中无 ID 手工订阅
    expect(isMediaInSubscribedSet({ ...manualItem, tmdb_id: 12345 }, keySet)).toBe(false)
    expect(findMatchingSubscribe({ ...manualItem, tmdb_id: 12345 }, [manualSub])).toBeUndefined()
  })

  it('resolveSubscribeMediaIdentity 与 buildQuickMovieSubscribePayload 正确生成 media_source 与 media_id', () => {
    expect(resolveSubscribeMediaIdentity(tmdbCardItem)).toEqual({
      media_source: 'themoviedb',
      media_id: '311842',
    })
    const payload = buildQuickMovieSubscribePayload({
      title: '测试电影',
      year: '2026',
      type: '电影',
      tmdb_id: 54321,
    })
    expect(payload.tmdbid).toBe(54321)
    expect(payload.media_source).toBe('themoviedb')
    expect(payload.media_id).toBe('54321')
  })
})
