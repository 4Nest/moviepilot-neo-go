/**
 * Vitest / jsdom 浏览器原生 API 补齐层（供 affectUI 组件与原生 Top-Layer 浮层在测试环境中稳定运行）：
 * - HTMLDialogElement.prototype.showModal / close
 * - HTMLElement.prototype.showPopover / hidePopover / togglePopover
 * - Element.prototype.animate (Web Animations API)
 * - IntersectionObserver / CSS.supports / PointerEvent / scrollIntoView
 */

export function installAffectUIDomPolyfills(): void {
  if (typeof window === 'undefined' || typeof document === 'undefined') return

  // 1. 原生 <dialog> showModal / close（jsdom 26 默认未实现）
  if (typeof HTMLDialogElement !== 'undefined') {
    const proto = HTMLDialogElement.prototype as HTMLDialogElement & {
      showModal?: () => void
      close?: (returnValue?: string) => void
    }
    if (typeof proto.showModal !== 'function') {
      proto.showModal = function showModal(this: HTMLDialogElement) {
        this.setAttribute('open', '')
        ;(this as unknown as { open: boolean }).open = true
      }
    }
    if (typeof proto.close !== 'function') {
      proto.close = function close(this: HTMLDialogElement, returnValue?: string) {
        if (returnValue !== undefined) {
          this.returnValue = returnValue
        }
        this.removeAttribute('open')
        ;(this as unknown as { open: boolean }).open = false
        this.dispatchEvent(new Event('close'))
      }
    }
  }

  // 2. HTML Popover API（affectUI 10 个浮层组件使用 popover="manual" + showPopover/hidePopover）
  if (typeof HTMLElement !== 'undefined') {
    const htmlProto = HTMLElement.prototype as HTMLElement & {
      showPopover?: () => void
      hidePopover?: () => void
      togglePopover?: (force?: boolean) => boolean
    }
    if (typeof htmlProto.showPopover !== 'function') {
      htmlProto.showPopover = function showPopover(this: HTMLElement) {
        this.dataset.popoverOpen = 'true'
      }
    }
    if (typeof htmlProto.hidePopover !== 'function') {
      htmlProto.hidePopover = function hidePopover(this: HTMLElement) {
        delete this.dataset.popoverOpen
      }
    }
    if (typeof htmlProto.togglePopover !== 'function') {
      htmlProto.togglePopover = function togglePopover(this: HTMLElement, force?: boolean) {
        const next = force ?? this.dataset.popoverOpen !== 'true'
        if (next) this.showPopover()
        else this.hidePopover()
        return next
      }
    }
    if (typeof htmlProto.scrollIntoView !== 'function') {
      htmlProto.scrollIntoView = () => {}
    }
  }

  // 3. Web Animations API（Button/Dialog/NumberInput/OtpInput 宽度变形与微动效依赖）
  if (typeof Element !== 'undefined' && typeof Element.prototype.animate !== 'function') {
    Element.prototype.animate = function animate() {
      const stub = {
        cancel() {},
        finish() {
          if (typeof this.onfinish === 'function') this.onfinish()
        },
        pause() {},
        play() {},
        reverse() {},
        updatePlaybackRate() {},
        addEventListener() {},
        removeEventListener() {},
        finished: Promise.resolve(),
        onfinish: null as null | (() => void),
        oncancel: null as null | (() => void),
        playState: 'finished',
      }
      return stub as unknown as Animation
    }
  }

  // 4. IntersectionObserver（NumberTicker / TextReveal / 插画与懒加载行兼容，跳过无限滚动哨兵避免测试自动抢拉翻页）
  if (typeof globalThis.IntersectionObserver === 'undefined') {
    globalThis.IntersectionObserver = class IntersectionObserverPolyfill {
      readonly root: Element | Document | null = null
      readonly rootMargin = '0px'
      readonly thresholds: ReadonlyArray<number> = [0]
      private cb: IntersectionObserverCallback
      constructor(cb: IntersectionObserverCallback) {
        this.cb = cb
      }
      observe(target: Element) {
        if (target.getAttribute('data-mp-scroll-sentinel') === 'true') return
        this.cb(
          [
            {
              target,
              isIntersecting: true,
              intersectionRatio: 1,
              boundingClientRect: target.getBoundingClientRect(),
              intersectionRect: target.getBoundingClientRect(),
              rootBounds: null,
              time: Date.now(),
            } as IntersectionObserverEntry,
          ],
          this as unknown as IntersectionObserver,
        )
      }
      unobserve() {}
      disconnect() {}
      takeRecords(): IntersectionObserverEntry[] {
        return []
      }
    } as unknown as typeof IntersectionObserver
  }

  // 5. SVGPathElement / SVGElement getTotalLength & getPointAtLength（affectUI IntegrationBeam / Checkbox / 插画 SVG 路径动效依赖）
  if (typeof SVGElement !== 'undefined') {
    const svgProto = SVGElement.prototype as SVGElement & {
      getTotalLength?: () => number
      getPointAtLength?: (distance: number) => { x: number; y: number }
    }
    if (typeof svgProto.getTotalLength !== 'function') {
      svgProto.getTotalLength = () => 100
    }
    if (typeof svgProto.getPointAtLength !== 'function') {
      svgProto.getPointAtLength = () => ({ x: 0, y: 0 })
    }
  }

  // 6. CSS.supports 兜底
  if (typeof globalThis.CSS === 'undefined') {
    ;(globalThis as unknown as { CSS: { supports: () => boolean } }).CSS = {
      supports: () => false,
    }
  } else if (typeof globalThis.CSS.supports !== 'function') {
    globalThis.CSS.supports = () => false
  }
}
