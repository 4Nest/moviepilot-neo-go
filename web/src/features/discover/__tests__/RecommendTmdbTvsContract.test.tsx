import { describe, expect, it } from 'vitest'
import { RECOMMEND_SHELVES } from '../RecommendPage'

describe('RecommendPage TMDB 热门剧集接口契约回归', () => {
  it('tmdb_tvs 榜单使用无非法竖线语言参数的 recommend/tmdb_tvs 路径并保持 15 轨配置', () => {
    expect(RECOMMEND_SHELVES).toHaveLength(15)
    const tmdbTvs = RECOMMEND_SHELVES.find(shelf => shelf.id === 'tmdb_tvs')
    expect(tmdbTvs).toBeDefined()
    expect(tmdbTvs?.apipath).toBe('recommend/tmdb_tvs')
    expect(tmdbTvs?.apipath).not.toContain('with_original_language=')
    expect(tmdbTvs?.apipath).not.toContain('|')
    expect(tmdbTvs?.moreHref).toBe(`/browse/recommend/tmdb_tvs?title=${encodeURIComponent('TMDB 热门剧集')}`)
  })
})
