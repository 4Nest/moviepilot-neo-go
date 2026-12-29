import { defaultRangeExtractor, type Range, type Virtualizer } from '@tanstack/react-virtual'

export interface VirtualViewportRect {
  width: number
  height: number
}

/**
 * 读取滚动容器视口尺寸，兼容真实浏览器与 jsdom / 弹窗首帧过渡（clientHeight === 0 时回退安全高度）。
 */
export function readVirtualViewportRect(el: Element, fallbackHeight: number): VirtualViewportRect {
  const htmlEl = el as HTMLElement
  const rect = el.getBoundingClientRect()
  const width = htmlEl.clientWidth > 0 ? htmlEl.clientWidth : rect.width
  const height =
    htmlEl.clientHeight > 0
      ? htmlEl.clientHeight
      : rect.height > 0
        ? rect.height
        : fallbackHeight
  return { width, height }
}

/**
 * 为 @tanstack/react-virtual 提供带安全高度兜底的视口尺寸观察器。
 * 真实浏览器优先读取 clientHeight 并监听 ResizeObserver；jsdom 或首帧未完成布局时回退至 fallbackHeight。
 */
export function createFallbackObserveElementRect(fallbackHeight: number) {
  return <TScrollElement extends Element, TItemElement extends Element>(
    instance: Virtualizer<TScrollElement, TItemElement>,
    cb: (rect: VirtualViewportRect) => void,
  ): (() => void) | undefined => {
    const el = instance.scrollElement
    if (!el) return undefined
    const notify = () => cb(readVirtualViewportRect(el, fallbackHeight))
    notify()
    if (typeof ResizeObserver === 'undefined') return undefined
    const ro = new ResizeObserver(notify)
    ro.observe(el)
    return () => ro.disconnect()
  }
}

/**
 * 兼容 jsdom 与真实浏览器的虚拟滚动定位函数。
 * 在真实浏览器调用原生 scrollTo；当 scrollTo 不可用或处于 jsdom 空实现时直接回退设置 scrollTop。
 */
export function safeElementScrollToFn<TScrollElement extends Element, TItemElement extends Element>(
  offset: number,
  options: { adjustments?: number; behavior?: ScrollBehavior },
  instance: Virtualizer<TScrollElement, TItemElement>,
): void {
  const el = instance.scrollElement as HTMLElement | null
  if (!el) return
  const adjustedOffset = Math.max(0, offset + (options.adjustments ?? 0))
  if (typeof el.scrollTo === 'function') {
    try {
      el.scrollTo({ top: adjustedOffset, behavior: options.behavior })
      if (
        options.behavior !== 'smooth' &&
        el.clientHeight === 0 &&
        Math.abs(el.scrollTop - adjustedOffset) > 1
      ) {
        el.scrollTop = adjustedOffset
        el.dispatchEvent(new Event('scroll'))
      }
      return
    } catch {
      // 某些非标准环境不支持对象参数 scrollTo，回退直接设置 scrollTop
    }
  }
  el.scrollTop = adjustedOffset
  if (el.clientHeight === 0) {
    el.dispatchEvent(new Event('scroll'))
  }
}

/**
 * 同步滚动容器位置并兼容 jsdom（jsdom 直接修改 scrollTop 不会自动派发 scroll 事件）。
 */
export function syncVirtualScrollTop(el: HTMLElement | null, top: number): void {
  if (!el) return
  const clamped = Math.max(0, Math.round(top))
  if (Math.abs(el.scrollTop - clamped) > 0.5) {
    el.scrollTop = clamped
  }
  if (el.clientHeight === 0) {
    el.dispatchEvent(new Event('scroll'))
  }
}

/**
 * 生成保留当前键盘焦点行的 rangeExtractor，避免焦点项滚出视口时被虚拟化卸载而丢焦点。
 */
export function createFocusPreservingRangeExtractor(
  focusedIndex: number | null,
  totalCount: number,
): (range: Range) => number[] {
  return (range: Range) => {
    const indices = defaultRangeExtractor(range)
    if (
      focusedIndex !== null &&
      focusedIndex >= 0 &&
      focusedIndex < totalCount &&
      !indices.includes(focusedIndex)
    ) {
      return [...indices, focusedIndex].sort((a, b) => a - b)
    }
    return indices
  }
}
