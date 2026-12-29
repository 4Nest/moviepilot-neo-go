import { describe, expect, it, vi, afterEach } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { FilterRuleDiagnoseModal } from './FilterRuleDiagnoseModal'
import { api } from '@/lib/api/client'
import type { StructuredFilterProfile } from './settingsTypes'

describe('FilterRuleDiagnoseModal', () => {
  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
  })

  it('renders diagnostic report summary, issues, and jumps to edit profile', async () => {
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({
      success: true,
      data: {
        summary: {
          total: 2,
          errors: 1,
          warnings: 1,
          infos: 0,
          profile_count: 2,
          enabled_count: 2,
        },
        issues: [
          {
            code: 'TIER_BLOCKED_BY_L1',
            severity: 'error',
            profile: '华语电影',
            related_profile: '全局前置',
            scope: 'L2',
            title: 'L2 档位被 L1 屏蔽封死',
            detail: '720p 已被全局前置屏蔽',
            suggestion: '移除 720p 档位或取消屏蔽',
          },
          {
            code: 'REDUNDANT_EXCLUDE_REGEX',
            severity: 'warning',
            profile: '全局前置',
            scope: 'L1',
            title: '排除正则与结构化屏蔽项重复',
            detail: 'CAM 已被结构化勾选覆盖',
          },
        ],
      },
    } as never)

    const onEditProfile = vi.fn()
    const onOpenChange = vi.fn()
    const profiles: StructuredFilterProfile[] = [
      {
        name: '全局前置',
        enabled: true,
        is_pre_filter: true,
        l1: {},
        l2_tiers: [],
        l3_weights: [],
        upgrade_min_delta: 15,
      },
      {
        name: '华语电影',
        enabled: true,
        l1: {},
        l2_tiers: [],
        l3_weights: [],
        upgrade_min_delta: 15,
      },
    ]

    render(
      <FilterRuleDiagnoseModal
        open
        profiles={profiles}
        customRules={[]}
        onOpenChange={onOpenChange}
        onEditProfile={onEditProfile}
      />,
    )

    expect(await screen.findByText('L2 档位被 L1 屏蔽封死')).toBeInTheDocument()
    expect(screen.getByText('排除正则与结构化屏蔽项重复')).toBeInTheDocument()
    expect(postSpy).toHaveBeenCalledWith('system/rules/diagnose', { profiles, custom_rules: [] })

    const editButtons = screen.getAllByRole('button', { name: /编辑规则组/ })
    fireEvent.click(editButtons[0])
    await waitFor(() => {
      expect(onOpenChange).toHaveBeenCalledWith(false)
      expect(onEditProfile).toHaveBeenCalledWith('华语电影')
    })
  })
})
