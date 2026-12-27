import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { GlobalTooltipHost } from './components/GlobalTooltipHost'

function mockElementRect(el: Element, rect: Partial<DOMRect>) {
  const full: DOMRect = {
    x: rect.left ?? 100,
    y: rect.top ?? 120,
    left: rect.left ?? 100,
    top: rect.top ?? 120,
    right: (rect.left ?? 100) + (rect.width ?? 120),
    bottom: (rect.top ?? 120) + (rect.height ?? 28),
    width: rect.width ?? 120,
    height: rect.height ?? 28,
    toJSON: () => ({}),
  }
  vi.spyOn(el, 'getBoundingClientRect').mockReturnValue(full)
}

describe('GlobalTooltipHost', () => {
  beforeEach(() => {
    vi.useFakeTimers()
  })

  afterEach(() => {
    cleanup()
    vi.useRealTimers()
    vi.restoreAllMocks()
  })

  it('接管主站原生 title 属性并剥离浏览器黑框，渲染统一 Tooltip', () => {
    render(
      <>
        <GlobalTooltipHost />
        <span data-testid="trunc-title" title="29岁单身冒险家的日常">
          29岁单身冒险...
        </span>
      </>,
    )

    const target = screen.getByTestId('trunc-title')
    mockElementRect(target, { left: 200, top: 200, width: 140, height: 24 })

    fireEvent.pointerOver(target, { bubbles: true, pointerType: 'mouse' })
    // 立即剥离原生 title，阻止浏览器弹出默认黑框
    expect(target.getAttribute('title')).toBeNull()
    expect(target.getAttribute('data-mp-tooltip')).toBe('29岁单身冒险家的日常')

    act(() => {
      vi.advanceTimersByTime(220)
    })

    const tooltip = screen.getByRole('tooltip')
    expect(tooltip).toHaveTextContent('29岁单身冒险家的日常')
    expect(tooltip.getAttribute('data-mp-global-tooltip')).toBe('true')

    // 移出后自动隐藏
    fireEvent.pointerOut(target, { bubbles: true, pointerType: 'mouse', relatedTarget: document.body })
    expect(screen.queryByRole('tooltip')).toBeNull()
  })

  it('穿透 Shadow DOM 接管插件内部的原生 title 提示', () => {
    render(<GlobalTooltipHost />)
    const host = document.createElement('div')
    document.body.appendChild(host)
    const shadow = host.attachShadow({ mode: 'open' })
    const btn = document.createElement('button')
    btn.title = '推送当前分册至通知渠道'
    btn.textContent = '推送'
    shadow.appendChild(btn)
    mockElementRect(btn, { left: 320, top: 240, width: 100, height: 32 })

    const ev = new Event('pointerover', { bubbles: true, composed: true }) as PointerEvent
    Object.defineProperty(ev, 'pointerType', { value: 'mouse' })
    btn.dispatchEvent(ev)

    expect(btn.getAttribute('title')).toBeNull()
    act(() => {
      vi.advanceTimersByTime(220)
    })
    expect(screen.getByRole('tooltip')).toHaveTextContent('推送当前分册至通知渠道')

    // 按 Escape 立即关闭
    fireEvent.keyDown(document, { key: 'Escape' })
    expect(screen.queryByRole('tooltip')).toBeNull()
    host.remove()
  })

  it('顶部空间不足时自动向下翻转定位', () => {
    render(
      <>
        <GlobalTooltipHost />
        <button data-testid="top-edge" title="顶边按钮提示">
          顶边
        </button>
      </>,
    )

    const btn = screen.getByTestId('top-edge')
    mockElementRect(btn, { left: 100, top: 4, width: 80, height: 24 })

    fireEvent.pointerOver(btn, { bubbles: true, pointerType: 'mouse' })
    act(() => {
      vi.advanceTimersByTime(220)
    })

    const tooltip = screen.getByRole('tooltip')
    expect(tooltip.getAttribute('data-side')).toBe('bottom')
  })

  it('右缘长文案悬停场景下离屏首测、重算次数受限且不触发 React #185', () => {
    const originalGetBoundingClientRect = HTMLElement.prototype.getBoundingClientRect
    let tipMeasureCount = 0
    const measuredLefts: string[] = []

    const rectSpy = vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(function (
      this: HTMLElement,
    ) {
      if (this.getAttribute('data-mp-global-tooltip') === 'true') {
        tipMeasureCount += 1
        measuredLefts.push(this.style.left)
        // 模拟若首测落在右缘会产生持续漂移的窄列折行，验证组件在离屏 (0, 0) 完成自然尺寸测量且不陷入循环
        const parsedLeft = Number.parseFloat(this.style.left || '0')
        const width = parsedLeft > 500 ? 48 + (tipMeasureCount % 7) * 6 : 280
        const height = parsedLeft > 500 ? 96 + (tipMeasureCount % 5) * 8 : 36
        return {
          x: parsedLeft,
          y: 0,
          left: parsedLeft,
          top: 0,
          right: parsedLeft + width,
          bottom: height,
          width,
          height,
          toJSON: () => ({}),
        }
      }
      return originalGetBoundingClientRect.call(this)
    })

    try {
      render(
        <>
          <GlobalTooltipHost />
          <button
            data-testid="right-edge-btn"
            title="这是一段非常长的右缘悬浮提示文案，用于验证贴近视口右边界时不会因折行导致无限同步更新循环"
          >
            右缘操作
          </button>
        </>,
      )

      const btn = screen.getByTestId('right-edge-btn')
      mockElementRect(btn, { left: window.innerWidth - 20, top: 200, width: 16, height: 24 })

      expect(() => {
        fireEvent.pointerOver(btn, { bubbles: true, pointerType: 'mouse' })
        act(() => {
          vi.advanceTimersByTime(220)
        })
      }).not.toThrow()

      const tooltip = screen.getByRole('tooltip')
      expect(tipMeasureCount).toBeGreaterThanOrEqual(1)
      expect(tipMeasureCount).toBeLessThanOrEqual(2)
      expect(measuredLefts[0]).toBe('0px')
      expect(tooltip.style.visibility).toBe('visible')
      expect(Number.parseInt(tooltip.style.left, 10)).toBeLessThanOrEqual(window.innerWidth - 280)
    } finally {
      rectSpy.mockRestore()
    }
  })

  it('未截断且与可见文本重复的非交互纯文本不弹出冗余 Tooltip，但交互按钮始终保留提示', () => {
    render(
      <>
        <GlobalTooltipHost />
        <p data-testid="full-text" title="公共 L1 硬门槛：拦截低质与黑名单">
          公共 L1 硬门槛：拦截低质与黑名单
        </p>
        <button type="button" data-testid="action-btn" title="删除规则组">
          删除规则组
        </button>
      </>,
    )

    const fullText = screen.getByTestId('full-text')
    mockElementRect(fullText, { left: 100, top: 200, width: 240, height: 24 })
    Object.defineProperty(fullText, 'clientWidth', { configurable: true, value: 240 })
    Object.defineProperty(fullText, 'scrollWidth', { configurable: true, value: 240 })
    Object.defineProperty(fullText, 'clientHeight', { configurable: true, value: 24 })
    Object.defineProperty(fullText, 'scrollHeight', { configurable: true, value: 24 })

    fireEvent.pointerOver(fullText, { bubbles: true, pointerType: 'mouse' })
    expect(fullText.getAttribute('title')).toBeNull()
    act(() => {
      vi.advanceTimersByTime(300)
    })
    expect(screen.queryByRole('tooltip')).toBeNull()

    const btn = screen.getByTestId('action-btn')
    mockElementRect(btn, { left: 100, top: 240, width: 80, height: 28 })
    fireEvent.pointerOver(btn, { bubbles: true, pointerType: 'mouse' })
    act(() => {
      vi.advanceTimersByTime(300)
    })
    expect(screen.getByRole('tooltip')).toHaveTextContent('删除规则组')
  })
})
