import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { Breadcrumb } from '@/components/ui/breadcrumb-clean'
import { Select } from '@/components/ui/select-clean'

describe('React #185 防护回归（Breadcrumb / Select）', () => {
  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
    vi.unstubAllGlobals()
  })

  it('Breadcrumb 在 60 项窄容器下一次性收敛折叠，不触发 Maximum update depth exceeded', () => {
    const items = Array.from({ length: 60 }, (_, idx) => ({
      label: `dir-level-${idx + 1}`,
      onClick: () => {},
    }))

    const origClientWidth = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'clientWidth')
    const origScrollWidth = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'scrollWidth')
    const origRect = HTMLElement.prototype.getBoundingClientRect

    Object.defineProperty(HTMLElement.prototype, 'clientWidth', {
      configurable: true,
      get() {
        if (this instanceof HTMLElement && (this.tagName === 'NAV' || this.tagName === 'OL')) {
          return 240
        }
        return 0
      },
    })
    Object.defineProperty(HTMLElement.prototype, 'scrollWidth', {
      configurable: true,
      get() {
        if (this instanceof HTMLElement && this.hasAttribute('data-label')) {
          return 90
        }
        return 0
      },
    })
    const rectSpy = vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(function (
      this: HTMLElement,
    ) {
      let width = 0
      if (this.classList.contains('ui-bcrc__sep')) width = 20
      else if (this.classList.contains('ui-bcrc__item')) {
        width = this.querySelector('.ui-bcrc__more') ? 24 : 90
      } else if (this.hasAttribute('data-label')) {
        width = 90
      }
      return {
        x: 0,
        y: 0,
        left: 0,
        top: 0,
        right: width,
        bottom: 20,
        width,
        height: 20,
        toJSON: () => ({}),
      }
    })

    try {
      let container!: HTMLElement
      expect(() => {
        const res = render(<Breadcrumb items={items} maxItems={60} aria-label="深层路径" />)
        container = res.container
      }).not.toThrow()

      // 已一次性收敛折叠出 “…” 菜单按钮，且可见节点远少于 60
      const moreBtn = container.querySelector('.ui-bcrc__more')
      expect(moreBtn).toBeTruthy()
      const visibleItems = container.querySelectorAll('.ui-bcrc__item')
      expect(visibleItems.length).toBeLessThanOrEqual(4)
      expect(screen.getByText('dir-level-1')).toBeInTheDocument()
      expect(screen.getByText('dir-level-60')).toBeInTheDocument()
    } finally {
      rectSpy.mockRestore()
      if (origClientWidth) Object.defineProperty(HTMLElement.prototype, 'clientWidth', origClientWidth)
      if (origScrollWidth) Object.defineProperty(HTMLElement.prototype, 'scrollWidth', origScrollWidth)
      HTMLElement.prototype.getBoundingClientRect = origRect
    }
  })

  it('Breadcrumb ResizeObserver 监听外层 <nav> 且自身折叠变窄不触发无限重置循环', () => {
    const items = Array.from({ length: 12 }, (_, idx) => ({
      label: `segment-${idx + 1}`,
      onClick: () => {},
    }))

    const observedTargets: Element[] = []
    let roCallback: ResizeObserverCallback | null = null
    class FakeResizeObserver {
      constructor(cb: ResizeObserverCallback) {
        roCallback = cb
      }
      observe(target: Element) {
        observedTargets.push(target)
      }
      unobserve() {}
      disconnect() {}
    }
    vi.stubGlobal('ResizeObserver', FakeResizeObserver)

    let navWidth = 300
    const origClientWidth = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'clientWidth')
    const origScrollWidth = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'scrollWidth')

    Object.defineProperty(HTMLElement.prototype, 'clientWidth', {
      configurable: true,
      get() {
        if (this instanceof HTMLElement && this.tagName === 'NAV') return navWidth
        if (this instanceof HTMLElement && this.tagName === 'OL') return Math.min(navWidth, 200)
        return 0
      },
    })
    Object.defineProperty(HTMLElement.prototype, 'scrollWidth', {
      configurable: true,
      get() {
        if (this instanceof HTMLElement && this.hasAttribute('data-label')) return 80
        return 0
      },
    })
    const rectSpy = vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(function (
      this: HTMLElement,
    ) {
      let width = 0
      if (this.classList.contains('ui-bcrc__sep')) width = 20
      else if (this.classList.contains('ui-bcrc__item')) {
        width = this.querySelector('.ui-bcrc__more') ? 24 : 80
      } else if (this.hasAttribute('data-label')) {
        width = 80
      }
      return {
        x: 0,
        y: 0,
        left: 0,
        top: 0,
        right: width,
        bottom: 20,
        width,
        height: 20,
        toJSON: () => ({}),
      }
    })

    try {
      const { container } = render(<Breadcrumb items={items} maxItems={12} />)
      // 监听目标为稳定的 <nav> 而非 <ol>
      expect(observedTargets.length).toBe(1)
      expect(observedTargets[0].tagName).toBe('NAV')

      const initialMoreBtn = container.querySelector('.ui-bcrc__more')
      expect(initialMoreBtn).toBeTruthy()
      const initialVisibleCount = container.querySelectorAll('.ui-bcrc__item').length

      // 模拟折叠后宽度变窄，反复触发 ResizeObserver 回调：不应重置展开为 12 项或重建折叠按钮
      navWidth = 220
      act(() => {
        for (let i = 0; i < 5; i++) {
          roCallback?.([], {} as ResizeObserver)
        }
      })
      expect(container.querySelector('.ui-bcrc__more')).toBe(initialMoreBtn)
      expect(container.querySelectorAll('.ui-bcrc__item').length).toBeLessThanOrEqual(initialVisibleCount)

      // 外部容器显著变宽后，才重新评估并展开所有项
      navWidth = 2000
      act(() => {
        roCallback?.([], {} as ResizeObserver)
      })
      expect(container.querySelector('.ui-bcrc__more')).toBeNull()
      expect(container.querySelectorAll('.ui-bcrc__item').length).toBe(12)
    } finally {
      rectSpy.mockRestore()
      if (origClientWidth) Object.defineProperty(HTMLElement.prototype, 'clientWidth', origClientWidth)
      if (origScrollWidth) Object.defineProperty(HTMLElement.prototype, 'scrollWidth', origScrollWidth)
    }
  })

  it('Select 长列表在 listbox 内部滚动时不会重复触发 scrollIntoView 或重测定位循环', () => {
    const options = Array.from({ length: 40 }, (_, idx) => ({
      value: `opt-${idx}`,
      label: `选项 ${idx + 1}`,
    }))

    const scrollIntoViewSpy = vi.fn()
    const origHtmlScrollIntoView = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'scrollIntoView')
    const origElemScrollIntoView = Object.getOwnPropertyDescriptor(Element.prototype, 'scrollIntoView')
    Object.defineProperty(HTMLElement.prototype, 'scrollIntoView', {
      configurable: true,
      writable: true,
      value: scrollIntoViewSpy,
    })

    try {
      render(<Select aria-label="测试下拉" options={options} value="opt-15" />)
      const trigger = screen.getByRole('combobox', { name: '测试下拉' })

      const triggerRectSpy = vi.spyOn(trigger, 'getBoundingClientRect').mockReturnValue({
        x: 40,
        y: 120,
        left: 40,
        top: 120,
        right: 260,
        bottom: 152,
        width: 220,
        height: 32,
        toJSON: () => ({}),
      })

      fireEvent.click(trigger)

      const listbox = screen.getByRole('listbox', { name: '测试下拉' })
      expect(listbox).toBeInTheDocument()

      const measureCallsAfterOpen = triggerRectSpy.mock.calls.length
      const scrollIntoViewCallsAfterOpen = scrollIntoViewSpy.mock.calls.length
      expect(measureCallsAfterOpen).toBe(1)
      expect(scrollIntoViewCallsAfterOpen).toBe(1)

      // 连续在 listbox 自身派发 scroll 事件（捕获阶段会到达 window），必须被忽略
      act(() => {
        for (let i = 0; i < 20; i++) {
          listbox.dispatchEvent(new Event('scroll', { bubbles: false }))
        }
      })

      expect(triggerRectSpy.mock.calls.length).toBe(measureCallsAfterOpen)
      expect(scrollIntoViewSpy.mock.calls.length).toBe(scrollIntoViewCallsAfterOpen)

      // 即使外部 window 发生 resize（未改变位置数值），也不应再次调用 scrollIntoView
      act(() => {
        window.dispatchEvent(new Event('resize'))
      })
      expect(scrollIntoViewSpy.mock.calls.length).toBe(scrollIntoViewCallsAfterOpen)
    } finally {
      if (origHtmlScrollIntoView) {
        Object.defineProperty(HTMLElement.prototype, 'scrollIntoView', origHtmlScrollIntoView)
      } else {
        delete (HTMLElement.prototype as { scrollIntoView?: unknown }).scrollIntoView
      }
      if (origElemScrollIntoView) {
        Object.defineProperty(Element.prototype, 'scrollIntoView', origElemScrollIntoView)
      }
    }
  })
})
