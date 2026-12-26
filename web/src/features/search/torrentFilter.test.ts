import { describe, expect, it } from 'vitest'
import type { SearchResultContext } from '@/lib/api/types'
import {
  EMPTY_TORRENT_FILTER,
  computeCascadingFilterOptions,
  filterAndSortTorrents,
  getEditionLabel,
  getPromotionInfo,
  groupTorrentsForCards,
} from './torrentFilter'

function makeItem(overrides: {
  site?: string
  title?: string
  mediaTitle?: string
  seasonEp?: string
  pix?: string
  encode?: string
  edition?: string
  resourceType?: string
  effect?: string
  team?: string
  labels?: string[]
  dl?: number | null
  ul?: number | null
  vf?: string
  size?: number
  seeders?: number
  pubdate?: string
  pri?: number
  encodedPriority?: number
  passed?: boolean
}): SearchResultContext {
  return {
    media_info: {
      title: overrides.mediaTitle ?? '葬送的芙莉莲',
    },
    meta_info: {
      title: overrides.mediaTitle ?? '葬送的芙莉莲',
      season_episode: overrides.seasonEp,
      resource_pix: overrides.pix,
      video_encode: overrides.encode,
      resource_type: overrides.resourceType,
      resource_effect: overrides.effect,
      resource_team: overrides.team,
      ...(overrides.edition ? ({ edition: overrides.edition } as Record<string, string>) : {}),
    },
    torrent_info: {
      site_name: overrides.site ?? 'Audiences',
      title: overrides.title ?? 'Sample.Torrent',
      size: overrides.size ?? 2_000_000_000,
      seeders: overrides.seeders ?? 10,
      peers: 2,
      pubdate: overrides.pubdate,
      downloadvolumefactor: overrides.dl ?? 1,
      uploadvolumefactor: overrides.ul ?? 1,
      volume_factor: overrides.vf,
      labels: overrides.labels,
      pri_order: overrides.pri ?? 0,
    },
    filter_trace:
      overrides.encodedPriority !== undefined || overrides.passed !== undefined
        ? {
            passed: overrides.passed ?? true,
            l1_passed: overrides.passed ?? true,
            l3_score: 0,
            encoded_priority: overrides.encodedPriority ?? 0,
            score_breakdown: [],
          }
        : undefined,
  }
}

describe('torrentFilter 促销分类、8 维级联筛选、排序与卡片聚合', () => {
  it('准确识别 Free / 2xFree / 50% / 2x 上传加成与无促销', () => {
    expect(getPromotionInfo({ size: 1, seeders: 1, peers: 0, downloadvolumefactor: 0, uploadvolumefactor: 1 })).toEqual({
      kind: 'free',
      label: 'Free',
    })
    expect(getPromotionInfo({ size: 1, seeders: 1, peers: 0, downloadvolumefactor: 0, uploadvolumefactor: 2 })).toEqual({
      kind: 'free',
      label: '2xFree',
    })
    expect(getPromotionInfo({ size: 1, seeders: 1, peers: 0, downloadvolumefactor: 0.5, uploadvolumefactor: 1 })).toEqual({
      kind: 'discount',
      label: '50%',
    })
    expect(getPromotionInfo({ size: 1, seeders: 1, peers: 0, downloadvolumefactor: 1, uploadvolumefactor: 2 })).toEqual({
      kind: 'bonus',
      label: '2x',
    })
    expect(getPromotionInfo({ size: 1, seeders: 1, peers: 0, downloadvolumefactor: 1, uploadvolumefactor: 1 })).toBeNull()
    expect(getPromotionInfo({ size: 1, seeders: 1, peers: 0, downloadvolumefactor: 1, uploadvolumefactor: 1, volume_factor: '未知' })).toBeNull()
    expect(getPromotionInfo({ size: 1, seeders: 1, peers: 0, downloadvolumefactor: 1, uploadvolumefactor: 1.5, volume_factor: '未知' })).toEqual({
      kind: 'bonus',
      label: '1.5x',
    })
    expect(getPromotionInfo({ size: 1, seeders: 1, peers: 0, downloadvolumefactor: 0.75, uploadvolumefactor: 1, volume_factor: '普通' })).toEqual({
      kind: 'discount',
      label: '75%',
    })
  })

  it('从 resource_type + resource_effect 或 edition 兼容提取质量版本', () => {
    expect(getEditionLabel({ resource_type: 'WEB-DL', resource_effect: 'HDR' })).toBe('WEB-DL HDR')
    expect(getEditionLabel({ resource_type: 'REMUX' })).toBe('REMUX')
  })

  it('级联收敛 8 维选项并对季集按「整季置顶倒序 -> 单集倒序」排序', () => {
    const items = [
      makeItem({ site: 'Mikan', seasonEp: 'S01 E02', pix: '1080p', encode: 'HEVC', team: 'ANi', dl: 0, labels: ['中字'] }),
      makeItem({ site: 'Audiences', seasonEp: 'S01', pix: '2160p', encode: 'H265', team: 'FRDS', dl: 0.5, labels: ['特效'] }),
      makeItem({ site: 'Audiences', seasonEp: 'S02', pix: '2160p', encode: 'H265', team: 'FRDS', dl: 0, labels: ['中字', '特效'] }),
      makeItem({ site: 'Mikan', seasonEp: 'S01 E10', pix: '1080p', encode: 'HEVC', team: 'ANi', dl: 1 }),
    ]

    const allOpts = computeCascadingFilterOptions(items, EMPTY_TORRENT_FILTER)
    expect(allOpts.season).toEqual(['S02', 'S01', 'S01 E10', 'S01 E02'])
    expect(allOpts.subtitle).toEqual(['中字', '特效'])
    expect(allOpts.freeState).toEqual(['Free', '50%'])

    // 选中站点 Mikan 后，分辨率收敛为仅 1080p，但站点自身仍保留所有站点供多选
    const narrowed = computeCascadingFilterOptions(items, { ...EMPTY_TORRENT_FILTER, site: ['Mikan'] })
    expect(narrowed.resolution).toEqual(['1080p'])
    expect(narrowed.site).toEqual(['Mikan', 'Audiences'])
  })

  it('支持 5 维排序与升降序切换', () => {
    const a = makeItem({ site: 'B-Site', size: 100, seeders: 5, pubdate: '2026-04-01T10:00:00Z', encodedPriority: 200 })
    const b = makeItem({ site: 'A-Site', size: 500, seeders: 80, pubdate: '2026-04-03T10:00:00Z', encodedPriority: 500 })
    const c = makeItem({ site: 'C-Site', size: 300, seeders: 20, pubdate: '2026-04-02T10:00:00Z', encodedPriority: 100 })

    expect(filterAndSortTorrents([a, b, c], EMPTY_TORRENT_FILTER, 'default', 'desc').map(i => i.torrent_info.site_name)).toEqual([
      'A-Site',
      'B-Site',
      'C-Site',
    ])
    expect(filterAndSortTorrents([a, b, c], EMPTY_TORRENT_FILTER, 'size', 'asc').map(i => i.torrent_info.size)).toEqual([
      100,
      300,
      500,
    ])
    expect(filterAndSortTorrents([a, b, c], EMPTY_TORRENT_FILTER, 'seeder', 'desc').map(i => i.torrent_info.seeders)).toEqual([
      80,
      20,
      5,
    ])
    expect(filterAndSortTorrents([a, b, c], EMPTY_TORRENT_FILTER, 'publishTime', 'desc').map(i => i.torrent_info.site_name)).toEqual([
      'A-Site',
      'C-Site',
      'B-Site',
    ])
    expect(filterAndSortTorrents([a, b, c], EMPTY_TORRENT_FILTER, 'site', 'asc').map(i => i.torrent_info.site_name)).toEqual([
      'A-Site',
      'B-Site',
      'C-Site',
    ])
  })

  it('卡片视图将同媒体/分辨率/质量/制作组/季集/大小资源自动聚合为更多来源，且单源共享空数组引用', () => {
    const main = makeItem({ site: 'Audiences', pix: '2160p', resourceType: 'WEB-DL', team: 'ADWeb', seasonEp: 'S01', size: 40_000, seeders: 100 })
    const dup = makeItem({ site: 'MTeam', pix: '2160p', resourceType: 'WEB-DL', team: 'ADWeb', seasonEp: 'S01', size: 40_000, seeders: 30 })
    const other = makeItem({ site: 'Mikan', pix: '1080p', resourceType: 'WEB-DL', team: 'ANi', seasonEp: 'S01 E01', size: 700, seeders: 60 })
    const other2 = makeItem({ site: 'TestSiteB', pix: '1080p', resourceType: 'BluRay', team: 'GroupB', seasonEp: 'S01 E02', size: 900, seeders: 20 })

    const grouped = groupTorrentsForCards([main, dup, other, other2])
    expect(grouped).toHaveLength(3)
    expect(grouped[0].primary.torrent_info.site_name).toBe('Audiences')
    expect(grouped[0].more).toHaveLength(1)
    expect(grouped[0].more[0].torrent_info.site_name).toBe('MTeam')
    expect(grouped[1].more).toHaveLength(0)
    expect(grouped[1].more).toBe(grouped[2].more)
  })

  it('单遍 O(8N) 级联收敛保持选项原始顺序不跳动、支持多值字幕且保留无命中已选值', () => {
    const items = [
      makeItem({ site: 'TestSiteA', pix: '1080p', dl: 1, resourceType: 'WEB-DL', team: 'GroupA', labels: [] }),
      makeItem({ site: 'TestSiteB', pix: '2160p', dl: 0, resourceType: 'BluRay', team: 'GroupB', labels: ['中字'] }),
      makeItem({ site: 'TestSiteC', pix: '2160p', dl: 0, resourceType: 'REMUX', team: 'GroupC', labels: ['中字', '特效'] }),
      makeItem({ site: 'TestSiteC', pix: '1080p', dl: 0.5, resourceType: 'WEB-DL', team: 'GroupA', labels: ['特效'] }),
    ]
    const form = {
      ...EMPTY_TORRENT_FILTER,
      site: ['TestSiteC'],
      resolution: ['2160p'],
      freeState: ['Free'],
    }
    const opts = computeCascadingFilterOptions(items, form)
    // 排除 site 后满足 2160p+Free 的站点保持出现顺序：TestSiteB 在 TestSiteC 之前（选中 TestSiteC 不跳到首位）
    expect(opts.site).toEqual(['TestSiteB', 'TestSiteC'])
    // 排除 resolution 后满足 TestSiteC+Free 的分辨率：仅 2160p（TestSiteC 1080p 是 50%）
    expect(opts.resolution).toEqual(['2160p'])
    // 排除 freeState 后满足 TestSiteC+2160p 的促销：仅 Free
    expect(opts.freeState).toEqual(['Free'])
    // 其余维度（同时满足全部 3 个已选条件）：仅 TestSiteC+2160p+Free 对应条目
    expect(opts.releaseGroup).toEqual(['GroupC'])
    expect(opts.edition).toEqual(['REMUX'])
    expect(opts.subtitle).toEqual(['中字', '特效'])

    // 选中未命中当前条目的维度值时仍保留在末尾供取消，且支持多值 subtitle 维度
    const unmatchedForm = {
      ...EMPTY_TORRENT_FILTER,
      site: ['GhostSite'],
      subtitle: ['特效'],
    }
    const unmatchedOpts = computeCascadingFilterOptions(items, unmatchedForm)
    expect(unmatchedOpts.site).toEqual(['TestSiteC', 'GhostSite'])
    expect(unmatchedOpts.subtitle).toEqual(['特效'])
  })

  it('默认「规则推荐」排序将断种(0做种)与1保种默认排在健康多做种(>=2)之后', () => {
    const deadHighScore = makeItem({
      site: 'SiteA',
      title: 'Demo.2023.2160p.HDR.Dead',
      seeders: 0,
      encodedPriority: 5200,
    })
    const singleHighScore = makeItem({
      site: 'SiteA',
      title: 'Demo.2023.2160p.HDR.Single',
      seeders: 1,
      encodedPriority: 5100,
    })
    const healthyNormal = makeItem({
      site: 'SiteB',
      title: 'Demo.2023.2160p.WEB.Healthy24',
      seeders: 24,
      encodedPriority: 3200,
    })
    const healthyHigher = makeItem({
      site: 'SiteC',
      title: 'Demo.2023.2160p.REMUX.Healthy8',
      seeders: 8,
      encodedPriority: 4200,
    })

    const sortedDesc = filterAndSortTorrents(
      [deadHighScore, singleHighScore, healthyNormal, healthyHigher],
      EMPTY_TORRENT_FILTER,
      'default',
      'desc',
    )
    expect(sortedDesc.map(i => i.torrent_info.title)).toEqual([
      'Demo.2023.2160p.REMUX.Healthy8',
      'Demo.2023.2160p.WEB.Healthy24',
      'Demo.2023.2160p.HDR.Single',
      'Demo.2023.2160p.HDR.Dead',
    ])
  })
})
