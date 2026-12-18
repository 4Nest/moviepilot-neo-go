import { describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import { afterEach } from 'vitest'
import { ChoiceChip, MetricTile, SettingRow } from './Primitives'

afterEach(() => {
  cleanup()
})

describe('Design System Unified Primitives (MetricTile / SettingRow / ChoiceChip)', () => {
  it('MetricTile 渲染标签、tabular-nums 主数值、提示与语义色', () => {
    render(<MetricTile label="今日成功" value={42} hint="共 50 个站点" tone="ok" />)
    expect(screen.getByText('今日成功')).toBeInTheDocument()
    const valEl = screen.getByText('42')
    expect(valEl.className).toContain('tabular-nums')
    expect(valEl.className).toContain('text-[var(--status-ok)]')
    expect(screen.getByText('共 50 个站点')).toBeInTheDocument()
  })

  it('SettingRow 使用无边框凹槽 Well 承载左文案与右控件', () => {
    const { container } = render(
      <SettingRow
        title="启用定时任务"
        description="按 Cron 表达式自动运行"
        control={<button type="button">开关</button>}
      />,
    )
    expect(screen.getByText('启用定时任务')).toBeInTheDocument()
    expect(screen.getByText('按 Cron 表达式自动运行')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '开关' })).toBeInTheDocument()
    expect(container.firstElementChild?.className).toContain('mp-well')
  })

  it('ChoiceChip 正确暴露 aria-pressed 选中态与语义变量（无废弃变量）', () => {
    const onClick = vi.fn()
    const { rerender } = render(
      <ChoiceChip selected={false} onClick={onClick}>
        热门电影
      </ChoiceChip>,
    )
    const btn = screen.getByRole('button', { name: '热门电影' })
    expect(btn).toHaveAttribute('aria-pressed', 'false')
    fireEvent.click(btn)
    expect(onClick).toHaveBeenCalledTimes(1)

    rerender(
      <ChoiceChip selected onClick={onClick}>
        热门电影
      </ChoiceChip>,
    )
    expect(btn).toHaveAttribute('aria-pressed', 'true')
    expect(btn.className).toContain('bg-[var(--accent-soft)]')
    expect(btn.className).toContain('text-[var(--accent-text)]')
    expect(btn.className).not.toContain('var(--accent)')
  })
})
