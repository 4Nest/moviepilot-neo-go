import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import { TooltipProvider } from '@/design-system'
import { FilterRuleGroupModal } from './FilterRuleModals'
import { normalizeSourceValue, type StructuredFilterProfile } from './settingsTypes'

afterEach(() => {
  cleanup()
})

function renderRuleModal(initial: StructuredFilterProfile, onSave = vi.fn(), onOpenChange = vi.fn()) {
  return {
    onSave,
    onOpenChange,
    ...render(
      <TooltipProvider delayDuration={0}>
        <FilterRuleGroupModal
          open
          isNew={false}
          initial={initial}
          onOpenChange={onOpenChange}
          onSave={onSave}
        />
      </TooltipProvider>,
    ),
  }
}

describe('FilterRuleGroupModal source case-insensitive chip toggle (Issue #244)', () => {
  it('normalizes source case and aliases consistently', () => {
    expect(normalizeSourceValue('REMUX')).toBe('Remux')
    expect(normalizeSourceValue('Remux')).toBe('Remux')
    expect(normalizeSourceValue('remux')).toBe('Remux')
    expect(normalizeSourceValue('WEBDL')).toBe('WEB-DL')
    expect(normalizeSourceValue('BLURAY')).toBe('BluRay')
    expect(normalizeSourceValue('BDRip')).toBe('BDRIP')
    expect(normalizeSourceValue('pure_webdl')).toBe('PUREWEBDL')
  })

  it('highlights and toggles REMUX cleanly when stored as uppercase REMUX in L1 and L2', () => {
    const profile: StructuredFilterProfile = {
      name: '示例规则组',
      enabled: true,
      media_type: '电影',
      l1: {
        blocked_sources: ['REMUX', 'CAM'],
      },
      l2_tiers: [
        {
          name: '1080p 档',
          resolutions: ['1080p'],
          sources: ['REMUX', 'BDRIP'],
          video_codecs: [],
          dynamic_ranges: [],
        },
      ],
      l3_weights: [],
      upgrade_min_delta: 20,
    }

    const { onSave } = renderRuleModal(profile)

    // 1. L1 中已存 'REMUX' 时按钮必须立即高亮（aria-pressed=true），点击一次干净取消选中
    const l1RemuxBtn = screen.getByRole('button', { name: 'REMUX' })
    expect(l1RemuxBtn).toHaveAttribute('aria-pressed', 'true')
    fireEvent.click(l1RemuxBtn)
    expect(l1RemuxBtn).toHaveAttribute('aria-pressed', 'false')

    // 2. 切到 L2 品质分档，已存 'REMUX' 与 'BDRIP' 均必须正确高亮，点击可干净取消并可重新选中且无重复
    fireEvent.click(screen.getByRole('tab', { name: /品质分档/ }))
    const l2RemuxBtn = screen.getByRole('button', { name: 'REMUX' })
    const l2BdripBtn = screen.getByRole('button', { name: 'BDRip 蓝光压制' })
    expect(l2RemuxBtn).toHaveAttribute('aria-pressed', 'true')
    expect(l2BdripBtn).toHaveAttribute('aria-pressed', 'true')

    // 取消选中 REMUX
    fireEvent.click(l2RemuxBtn)
    expect(l2RemuxBtn).toHaveAttribute('aria-pressed', 'false')

    // 再次点击重新选中 REMUX，并保存验证无重复项
    fireEvent.click(l2RemuxBtn)
    expect(l2RemuxBtn).toHaveAttribute('aria-pressed', 'true')

    fireEvent.click(screen.getByRole('button', { name: /保存/ }))
    expect(onSave).toHaveBeenCalledTimes(1)
    const saved = onSave.mock.calls[0][0] as StructuredFilterProfile
    expect(saved.l1.blocked_sources).toEqual(['CAM'])
    expect(saved.l2_tiers[0].sources).toEqual(['BDRIP', 'Remux'])
  })

  it('deduplicates mixed-case REMUX/Remux stored values and does not trigger unsaved prompt on immediate close', () => {
    const profile: StructuredFilterProfile = {
      name: '存量混合大小写组',
      enabled: true,
      media_type: '电影',
      l1: { blocked_sources: [] },
      l2_tiers: [
        {
          name: 'T1',
          resolutions: ['2160p'],
          sources: ['REMUX', 'Remux'],
          video_codecs: [],
          dynamic_ranges: [],
        },
      ],
      l3_weights: [],
      upgrade_min_delta: 20,
    }

    const { onOpenChange } = renderRuleModal(profile)
    fireEvent.click(screen.getByRole('tab', { name: /品质分档/ }))

    const l2RemuxBtn = screen.getByRole('button', { name: 'REMUX' })
    expect(l2RemuxBtn).toHaveAttribute('aria-pressed', 'true')

    // 未改动任何选项直接取消关闭，不应触发未保存拦截
    fireEvent.click(screen.getByRole('button', { name: '取消' }))
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })
})
