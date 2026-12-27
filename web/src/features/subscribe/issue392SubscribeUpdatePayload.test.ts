import { describe, expect, it } from 'vitest'
import {
  PROTECTED_SUBSCRIBE_UPDATE_FIELDS,
  PROTECTED_SUBSCRIBE_UPDATE_NOTE_KEYS,
  sanitizeSubscribeUpdatePayload,
} from './subscribeHelpers'

describe('sanitizeSubscribeUpdatePayload (Issue #392 严格 PUT 422 兼容防回归)', () => {
  it('剥离所有受保护运行态顶层字段、username 及 note 运行态子键，并保留合法可编辑字段', () => {
    const rawFromGetResponse: Record<string, unknown> = {
      id: 42,
      name: '示例剧集',
      year: '2025',
      type: '电视剧',
      season: 1,
      total_episode: 12,
      manual_total_episode: true,
      start_episode: 1,
      best_version: true,
      best_version_full: false,
      hold_for_best_version: true,
      replace_old_on_upgrade: true,
      user_note: '优先 4K 杜比视界',
      state: 'R',
      // 以下全部为受保护运行态或归属字段
      username: 'admin',
      decision_summary: { rounds: [] },
      completed_episodes: [1, 2, 3],
      completed_variants: { Plus: [1] },
      missing_episodes: { '1': [4, 5] },
      existing_rel_paths: { 1: '/media/s01e01.mkv' },
      episode_priority: { '1': 4500 },
      current_priority: 4500,
      version_progress: { default: { completed: false } },
      last_update: '2026-12-27 09:00:00',
      in_flight_episodes: [4],
      search_status: 'running',
      best_version_satisfied: true,
      best_version_satisfied_episodes: [1, 2, 3],
      date: '2026-12-01 08:00:00',
      note: {
        user_note: '保留的用户备注',
        hold_for_best_version: true,
        missing_episodes: { '1': [4] },
        completed_episodes: [1, 2, 3],
        completed_variants: { Plus: [1] },
        existing_rel_paths: { 1: '/media/s01e01.mkv' },
        rss_unlocked_episodes: [4],
        early_release: true,
        early_release_days: 2,
        main_completed_at: '2026-12-20T00:00:00Z',
        top_tier_reached: true,
        backfill_fields: ['resolution'],
        best_version_satisfied_episodes: [1, 2, 3],
        best_version_satisfied_episodes_by_version: { v1: [1, 2] },
      },
    }

    const sanitized = sanitizeSubscribeUpdatePayload(rawFromGetResponse)

    // 1. 合法可编辑字段完整保留
    expect(sanitized.id).toBe(42)
    expect(sanitized.name).toBe('示例剧集')
    expect(sanitized.total_episode).toBe(12)
    expect(sanitized.best_version).toBe(true)
    expect(sanitized.user_note).toBe('优先 4K 杜比视界')
    expect(sanitized.state).toBe('R')

    // 2. 所有受保护顶层字段已彻底剥离
    for (const field of PROTECTED_SUBSCRIBE_UPDATE_FIELDS) {
      expect(sanitized).not.toHaveProperty(field)
    }

    // 3. note 中仅保留非运行态键，受保护运行态子键全部剥离
    const cleanNote = sanitized.note as Record<string, unknown>
    expect(cleanNote).toEqual({
      user_note: '保留的用户备注',
      hold_for_best_version: true,
    })
    for (const key of PROTECTED_SUBSCRIBE_UPDATE_NOTE_KEYS) {
      expect(cleanNote).not.toHaveProperty(key)
    }
  })

  it('数组形式 note（存量已完成集数数组）直接剥离，全运行态 note 对象清空后不发送空 note 键', () => {
    const withArrayNote = sanitizeSubscribeUpdatePayload({
      id: 7,
      name: '示例电影',
      note: [1, 2, 3],
    })
    expect(withArrayNote).toEqual({ id: 7, name: '示例电影' })

    const withRuntimeOnlyNote = sanitizeSubscribeUpdatePayload({
      id: 8,
      name: '示例剧集 2',
      note: {
        completed_episodes: [1],
        top_tier_reached: true,
      },
    })
    expect(withRuntimeOnlyNote).toEqual({ id: 8, name: '示例剧集 2' })
  })
})
