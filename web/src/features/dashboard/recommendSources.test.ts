import { beforeEach, describe, expect, it } from 'vitest'
import { buildMediaDetailHref } from '@/features/discover/mediaHref'
import {
  DASHBOARD_RECOMMEND_GROUPS,
  DASHBOARD_RECOMMEND_SOURCES,
  DEFAULT_RECOMMEND_SOURCE_ID,
  MAX_RECOMMEND_SOURCES,
  MULTI_SOURCE_MAX_SLIDES,
  RECOMMEND_SOURCE_STORAGE_KEY,
  SINGLE_SOURCE_MAX_SLIDES,
  getRecommendSourceById,
  loadLocalRecommendSources,
  mergeRecommendSlides,
  normalizeRecommendSourceIds,
  parsePersistedRecommendSources,
  saveLocalRecommendSources,
  serializeLocalRecommendSources,
} from './recommendSources'

describe('recommendSources 分组目录、持久化兼容与多源去重合并', () => {
  beforeEach(() => {
    if (typeof globalThis.localStorage?.clear === 'function') {
      globalThis.localStorage.clear()
    }
  })

  it('覆盖全部 7 大平台分组且每个数据源 ID 唯一、参数合法', () => {
    const platforms = DASHBOARD_RECOMMEND_GROUPS.map(g => g.platform)
    expect(platforms).toEqual(['tmdb', 'douban', 'bangumi', 'anilist', 'bilibili', 'tencentvideo', 'mangguo'])

    const groupedCount = DASHBOARD_RECOMMEND_GROUPS.reduce((sum, g) => sum + g.sources.length, 0)
    expect(groupedCount).toBe(DASHBOARD_RECOMMEND_SOURCES.length)
    expect(DASHBOARD_RECOMMEND_SOURCES.length).toBeGreaterThanOrEqual(27)

    const idSet = new Set(DASHBOARD_RECOMMEND_SOURCES.map(s => s.id))
    expect(idSet.size).toBe(DASHBOARD_RECOMMEND_SOURCES.length)

    // 保留原有 5 个历史 ID 完全不变
    for (const legacyId of [
      'recommend/tmdb_trending',
      'recommend/tmdb_movies',
      'recommend/tmdb_tvs',
      'recommend/douban_movie_hot',
      'recommend/douban_tv_hot',
    ]) {
      expect(getRecommendSourceById(legacyId)).toBeDefined()
    }

    // 核实国内平台、豆瓣综艺、Bangumi、TMDB 高分准确参数
    expect(getRecommendSourceById('discover/douban_tvs?sort=T&tags=综艺')?.apiParams).toMatchObject({
      sort: 'T',
      tags: '综艺',
    })
    expect(getRecommendSourceById('discover/bangumi?type=2&sort=rank')?.apiParams).toMatchObject({
      type: 2,
      sort: 'rank',
    })
    expect(getRecommendSourceById('discover/bilibili?mtype=bangumi&order=2')?.apiParams).toMatchObject({
      mtype: 'bangumi',
      order: '2',
      exclude_short_drama: true,
    })
    expect(getRecommendSourceById('discover/tencentvideo?mtype=variety&sort=75')?.apiParams).toMatchObject({
      mtype: 'variety',
      sort: '75',
      exclude_short_drama: true,
    })
    expect(getRecommendSourceById('discover/mangguo?mtype=variety&sort=c2')?.apiParams).toMatchObject({
      mtype: 'variety',
      sort: 'c2',
      exclude_short_drama: true,
    })
  })

  it('向后兼容旧 localStorage 纯字符串，支持新版多源 JSON 持久化与上限裁剪', () => {
    // 1. 旧版纯字符串平滑读取
    expect(parsePersistedRecommendSources('recommend/douban_movie_hot')).toEqual(['recommend/douban_movie_hot'])

    // 2. 新版对象与数组读取
    expect(
      parsePersistedRecommendSources(
        JSON.stringify({ mode: 'multi', sources: ['recommend/tmdb_trending', 'recommend/bangumi_calendar'] }),
      ),
    ).toEqual(['recommend/tmdb_trending', 'recommend/bangumi_calendar'])

    // 3. 过滤非法/重复 ID 并限制最多 6 个
    const sevenIds = DASHBOARD_RECOMMEND_SOURCES.slice(0, 7).map(s => s.id)
    const normalized = normalizeRecommendSourceIds(['unknown/foo', ...sevenIds, sevenIds[0]])
    expect(normalized).toHaveLength(MAX_RECOMMEND_SOURCES)
    expect(normalized[0]).toBe(sevenIds[0])

    // 4. 全非法或空输入回退默认源
    expect(normalizeRecommendSourceIds(['invalid/path'])).toEqual([DEFAULT_RECOMMEND_SOURCE_ID])
    expect(parsePersistedRecommendSources('{broken-json')).toBeNull()

    // 5. 单源写纯字符串兼容旧版，多源写 JSON
    expect(serializeLocalRecommendSources(['recommend/tmdb_tvs'])).toBe('recommend/tmdb_tvs')
    const multiSerialized = serializeLocalRecommendSources([
      'recommend/tmdb_trending',
      'anilist/trending',
    ])
    expect(JSON.parse(multiSerialized)).toEqual({
      mode: 'multi',
      sources: ['recommend/tmdb_trending', 'anilist/trending'],
    })

    // 6. localStorage 读写闭环
    if (typeof globalThis.localStorage?.setItem === 'function') {
      localStorage.setItem(RECOMMEND_SOURCE_STORAGE_KEY, 'recommend/douban_tv_hot')
      expect(loadLocalRecommendSources()).toEqual(['recommend/douban_tv_hot'])

      saveLocalRecommendSources(['recommend/bangumi_calendar', 'discover/bilibili?mtype=bangumi&order=2'])
      expect(loadLocalRecommendSources()).toEqual([
        'recommend/bangumi_calendar',
        'discover/bilibili?mtype=bangumi&order=2',
      ])
    }
  })

  it('mergeRecommendSlides 单源横图优先取 5 帧，多源 Round-Robin 交错合并去重并保留来源信息', () => {
    const tmdbSrc = getRecommendSourceById('recommend/tmdb_trending')!
    const bgmSrc = getRecommendSourceById('recommend/bangumi_calendar')!
    const biliSrc = getRecommendSourceById('discover/bilibili?mtype=bangumi&order=2')!

    // 1. 单源：横图排在纯竖图之前，最多 5 帧
    const singleSlides = mergeRecommendSlides([
      {
        source: tmdbSrc,
        items: [
          { title: '仅海报1', year: '2026', tmdb_id: 101, poster_path: '/p1.jpg' },
          { title: '无图无效', year: '2026', tmdb_id: 102 },
          { title: '横图1', year: '2026', tmdb_id: 103, backdrop_path: '/b1.jpg' },
          { title: '横图2', year: '2026', tmdb_id: 104, backdrop_path: '/b2.jpg' },
          { title: '横图3', year: '2026', tmdb_id: 105, backdrop_path: '/b3.jpg' },
          { title: '横图4', year: '2026', tmdb_id: 106, backdrop_path: '/b4.jpg' },
          { title: '横图5', year: '2026', tmdb_id: 107, backdrop_path: '/b5.jpg' },
        ],
      },
    ])
    expect(singleSlides).toHaveLength(SINGLE_SOURCE_MAX_SLIDES)
    expect(singleSlides.map(s => s.title)).toEqual(['横图1', '横图2', '横图3', '横图4', '横图5'])

    // 2. 多源交错 + 按 ID 与 title+year 去重（翻拍不同年份保留）
    const multiSlides = mergeRecommendSlides([
      {
        source: tmdbSrc,
        items: [
          { title: '葬送的芙莉莲', year: '2023', type: '电视剧', tmdb_id: 209867, backdrop_path: '/frieren.jpg' },
          { title: '沙丘', year: '2021', type: '电影', tmdb_id: 438631, backdrop_path: '/dune2021.jpg' },
          { title: 'TMDB 独享 1', year: '2026', tmdb_id: 301, backdrop_path: '/t1.jpg' },
          { title: 'TMDB 独享 2', year: '2026', tmdb_id: 302, backdrop_path: '/t2.jpg' },
        ],
      },
      {
        source: bgmSrc,
        items: [
          // 同名同年份（含标点差异）应被去重
          { title: '葬送的芙莉莲！', year: '2023', bangumi_id: 400602, poster_path: '/bgm-frieren.jpg' },
          // 同名不同年份（经典版翻拍）应保留
          { title: '沙丘', year: '1984', bangumi_id: 198401, poster_path: '/dune1984.jpg' },
          { title: '药屋少女的呢喃', year: '2025', bangumi_id: 5001, poster_path: '/kusuriya.jpg' },
          { title: 'Bangumi 独享 2', year: '2026', bangumi_id: 5002, poster_path: '/bgm2.jpg' },
        ],
      },
      {
        source: biliSrc,
        items: [
          // 缺年份但同名应与已有「药屋少女的呢喃」或「葬送的芙莉莲」去重
          { title: '葬送的芙莉莲', media_id: 'md2822', poster_path: '/bili-frieren.jpg' },
          { title: '凡人修仙传', year: '2026', media_id: 'md28223043', poster_path: '/bili-fanren.jpg' },
          { title: '牧神记', year: '2025', media_id: 'md28229999', poster_path: '/bili-mushen.jpg' },
          { title: 'B站 独享 3', year: '2026', media_id: 'md28230001', poster_path: '/bili3.jpg' },
        ],
      },
    ])

    expect(multiSlides).toHaveLength(MULTI_SOURCE_MAX_SLIDES)
    // 第一轮交错：TMDB(葬送的芙莉莲) -> Bangumi(沙丘 1984，因为芙莉莲被去重) -> B站(凡人修仙传，因为芙莉莲被去重)
    expect(multiSlides[0].title).toBe('葬送的芙莉莲')
    expect(multiSlides[0]._fallbackSource).toBe('tmdb')

    expect(multiSlides[1].title).toBe('沙丘')
    expect(multiSlides[1].year).toBe('1984')
    expect(multiSlides[1]._fallbackSource).toBe('bangumi')

    expect(multiSlides[2].title).toBe('凡人修仙传')
    expect(multiSlides[2]._fallbackSource).toBe('bilibili')

    // 第二轮中，TMDB 的 沙丘(2021) 不被 1984 误杀
    expect(multiSlides.some(s => s.title === '沙丘' && s.year === '2021')).toBe(true)

    // 每条记录的 _fallbackSource 能正确生成对应平台详情链接（含 B站 title/year 参数）
    const biliSlide = multiSlides.find(s => s.title === '凡人修仙传')!
    const biliHref = buildMediaDetailHref(biliSlide, biliSlide._fallbackSource, biliSlide._fallbackType)
    expect(biliHref).toContain('/media/bilibili%3Amd28223043?')
    expect(biliHref).toContain('title=%E5%87%A1%E4%BA%BA%E4%BF%AE%E4%BB%99%E4%BC%A0')
    expect(biliHref).toContain('year=2026')
  })

  it('去重区分 TMDB 电影/剧集 ID 命名空间、识别 original_title 跨语言去重（AniList vs TMDB），且空白 backdrop_path 视为无效横图', () => {
    const tmdbMovies = getRecommendSourceById('recommend/tmdb_movies')!
    const tmdbTvs = getRecommendSourceById('recommend/tmdb_tvs')!
    const anilistTrending = getRecommendSourceById('anilist/trending')!

    const slides = mergeRecommendSlides([
      {
        source: tmdbMovies,
        items: [
          // TMDB 电影 ID=1396 与 TMDB 剧集 ID=1396（绝命毒师）属不同命名空间，均应保留
          { title: '电影1396', year: '2020', type: '电影', tmdb_id: 1396, backdrop_path: '/m1396.jpg' },
        ],
      },
      {
        source: tmdbTvs,
        items: [
          { title: '绝命毒师', year: '2008', type: '电视剧', tmdb_id: 1396, backdrop_path: '/tv1396.jpg' },
          // 空白 backdrop_path 应自动按仅 poster_path 排序保留，不因空白串误判为横图
          {
            title: '仅海报剧集',
            first_air_date: '2025-04-01',
            type: '电视剧',
            tmdb_id: 209999,
            backdrop_path: '   ',
            poster_path: '/only-poster.jpg',
          },
          {
            title: '葬送的芙莉莲',
            original_title: '葬送のフリーレン',
            first_air_date: '2023-09-29',
            type: '电视剧',
            tmdb_id: 209867,
            backdrop_path: '/frieren-bg.jpg',
          },
        ],
      },
      {
        source: anilistTrending,
        items: [
          // Round 1 被选中后，Round 2 中 TMDB 的「葬送的芙莉莲」(original_title=葬送のフリーレン, first_air_date=2023) 应命中跨语言去重
          {
            title: '葬送のフリーレン',
            year: '2023',
            anilist_id: 154587,
            poster_path: 'https://s4.anilist.co/frieren.jpg',
          },
          {
            title: '独自番剧',
            year: '2026',
            anilist_id: 999999,
            poster_path: 'https://s4.anilist.co/solo.jpg',
          },
        ],
      },
    ])

    expect(slides.map(s => s.title)).toEqual(['电影1396', '绝命毒师', '葬送のフリーレン', '仅海报剧集', '独自番剧'])
    expect(slides.some(s => s.title === '葬送的芙莉莲')).toBe(false)
  })
})
