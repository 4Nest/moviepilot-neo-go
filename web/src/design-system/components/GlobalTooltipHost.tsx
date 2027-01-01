import React, { useEffect, useLayoutEffect, useRef, useState } from 'react'
import { createPortal } from 'react-dom'
import { cn } from '../cn'

const TOOLTIP_ATTR = 'data-mp-tooltip'
const OPEN_DELAY_MS = 200
const WARM_OPEN_DELAY_MS = 45
const WARM_WINDOW_MS = 400
const VIEWPORT_MARGIN = 8
const SIDE_OFFSET = 8

interface ActiveTooltipState {
  target: Element
  text: string
  placement: 'top' | 'bottom'
  left: number
  top: number
  ready: boolean
}

/**
 * 读取并接管元素的提示文本：
 * - 若存在原生 title 属性，立即迁移到 data-mp-tooltip 并移除 title，彻底禁止浏览器弹出原生黑框；
 * - 兼容 React / 第三方插件在运行时动态更新 title 属性。
 */
function claimTooltipText(el: Element): string {
  const nativeTitle = el.getAttribute('title')
  if (nativeTitle !== null) {
    const trimmed = nativeTitle.trim()
    el.removeAttribute('title')
    if (trimmed) {
      el.setAttribute(TOOLTIP_ATTR, trimmed)
      // 若无可见文本且未显式设置 aria-label，保留无障碍朗读标签
      if (!el.getAttribute('aria-label') && !(el.textContent || '').trim()) {
        el.setAttribute('aria-label', trimmed)
      }
      return trimmed
    }
    el.removeAttribute(TOOLTIP_ATTR)
    return ''
  }
  return (el.getAttribute(TOOLTIP_ATTR) || '').trim()
}

function isManagedByRadixTooltip(el: Element): boolean {
  const state = el.getAttribute('data-state')
  if (state === 'delayed-open' || state === 'instant-open') return true
  if (state === 'closed' && el.hasAttribute('data-radix-collection-item') === false) {
    // Radix TooltipTrigger 会挂 data-state（closed / delayed-open / instant-open）且配合 aria-describedby
    const describedBy = el.getAttribute('aria-describedby') || ''
    if (describedBy.includes('radix')) return true
  }
  return false
}

function isInteractiveTooltipElement(el: Element): boolean {
  const tag = el.tagName
  if (
    tag === 'BUTTON' ||
    tag === 'A' ||
    tag === 'INPUT' ||
    tag === 'TEXTAREA' ||
    tag === 'SELECT' ||
    tag === 'SUMMARY'
  ) {
    return true
  }
  const role = (el.getAttribute('role') || '').toLowerCase()
  return (
    role === 'button' ||
    role === 'link' ||
    role === 'tab' ||
    role === 'menuitem' ||
    role === 'switch' ||
    role === 'checkbox' ||
    role === 'radio'
  )
}

/**
 * 判断非交互纯文本元素上的提示是否属于“原地复读”噪音：
 * 若元素未发生溢出截断（横向/纵向均完整可见），且可见文本已完整呈现提示内容，则静默抑制，
 * 避免鼠标划过完整卡片标题/正文时弹出遮挡内容的冗余黑框。
 */
function isRedundantTextTooltip(el: Element, tipText: string): boolean {
  if (isInteractiveTooltipElement(el)) return false
  if (!(el instanceof HTMLElement)) return false
  const visible = (el.textContent || '').replace(/\s+/g, ' ').trim()
  const normalizedTip = tipText.replace(/\s+/g, ' ').trim()
  if (!visible || !normalizedTip) return false
  const isOverflowed =
    el.scrollWidth > el.clientWidth + 1 ||
    el.scrollHeight > el.clientHeight + 1
  if (isOverflowed) return false
  return visible === normalizedTip || visible.includes(normalizedTip)
}

function isExpandedPopupTrigger(el: Element): boolean {
  return el.getAttribute('aria-expanded') === 'true' || el.getAttribute('data-state') === 'open'
}

/**
 * 沿 composedPath（原生穿透任意深度 Shadow DOM，覆盖所有官方/ESM 插件）查找首个带提示的元素。
 */
function findTooltipCandidate(path: EventTarget[]): { el: Element; text: string } | null {
  for (const node of path) {
    if (!(node instanceof Element)) continue
    const tag = node.tagName
    if (tag === 'IFRAME' || tag === 'HTML' || tag === 'BODY') continue
    if (node.getAttribute('data-mp-native-tooltip') === 'off') {
      if (node.hasAttribute('title')) node.removeAttribute('title')
      continue
    }
    const text = claimTooltipText(node)
    if (!text) continue
    // 若该元素已由 Radix <Tooltip> 接管或正处于展开态弹层触发器，则不弹出重复浮层（但已清理原生 title 避免双框）
    if (isManagedByRadixTooltip(node) || isExpandedPopupTrigger(node)) return null
    if (isRedundantTextTooltip(node, text)) continue
    return { el: node, text }
  }
  return null
}

function computeTooltipPosition(
  targetRect: DOMRect,
  tipWidth: number,
  tipHeight: number,
): { left: number; top: number; placement: 'top' | 'bottom' } {
  const vw = window.innerWidth
  const vh = window.innerHeight

  let placement: 'top' | 'bottom' = 'top'
  let top = targetRect.top - tipHeight - SIDE_OFFSET
  if (top < VIEWPORT_MARGIN) {
    const bottomTop = targetRect.bottom + SIDE_OFFSET
    if (bottomTop + tipHeight <= vh - VIEWPORT_MARGIN || bottomTop > Math.abs(top)) {
      placement = 'bottom'
      top = bottomTop
    }
  }
  top = Math.max(VIEWPORT_MARGIN, Math.min(top, Math.max(VIEWPORT_MARGIN, vh - tipHeight - VIEWPORT_MARGIN)))

  const centerX = targetRect.left + targetRect.width / 2 - tipWidth / 2
  const left = Math.max(
    VIEWPORT_MARGIN,
    Math.min(centerX, Math.max(VIEWPORT_MARGIN, vw - tipWidth - VIEWPORT_MARGIN)),
  )

  return { left, top, placement }
}

/**
 * 全站统一 Tooltip 托管器（含 Shadow DOM 穿透）：
 * 挂载在应用根节点，自动将主站及所有插件（含 Shadow DOM ESM 插件）中的原生 title / data-mp-tooltip
 * 统一接管为与设计系统 TooltipContent 完全同源的高级悬浮提示，彻底消除浏览器原生黑框。
 */
export const GlobalTooltipHost: React.FC = () => {
  const [tip, setTip] = useState<ActiveTooltipState | null>(null)
  const tipRef = useRef<HTMLDivElement | null>(null)
  const openTimerRef = useRef<number | null>(null)
  const activeTargetRef = useRef<Element | null>(null)
  const lastClosedAtRef = useRef<number>(0)
  const lastPointerDownRef = useRef<{ time: number; x: number; y: number } | null>(null)
  const measureGuardRef = useRef<{ target: Element | null; text: string; count: number }>({
    target: null,
    text: '',
    count: 0,
  })

  useEffect(() => {
    if (typeof document === 'undefined') return

    const clearOpenTimer = () => {
      if (openTimerRef.current !== null) {
        window.clearTimeout(openTimerRef.current)
        openTimerRef.current = null
      }
    }

    const hide = (markWarm = false) => {
      clearOpenTimer()
      if (activeTargetRef.current) {
        activeTargetRef.current = null
        if (markWarm) {
          lastClosedAtRef.current = Date.now()
        }
        setTip(null)
      }
    }

    const scheduleShow = (el: Element, text: string, immediate = false) => {
      clearOpenTimer()
      if (activeTargetRef.current === el) {
        setTip(prev => {
          if (!prev || prev.target !== el) return prev
          if (prev.text === text) return prev
          // 文案变化时先复位离屏自然测量，避免右缘窄列折行扭曲尺寸
          return { ...prev, text, left: 0, top: 0, ready: false }
        })
        return
      }
      const isWarm = activeTargetRef.current !== null || Date.now() - lastClosedAtRef.current < WARM_WINDOW_MS
      const delay = immediate ? 0 : isWarm ? WARM_OPEN_DELAY_MS : OPEN_DELAY_MS

      const commit = () => {
        if (!el.isConnected) {
          hide(false)
          return
        }
        const latestText = claimTooltipText(el) || text
        if (!latestText || isManagedByRadixTooltip(el) || isExpandedPopupTrigger(el)) {
          hide(false)
          return
        }
        const rect = el.getBoundingClientRect()
        if (rect.width === 0 && rect.height === 0) {
          hide(false)
          return
        }
        activeTargetRef.current = el
        // 未就绪测量阶段固定置于 (0, 0) 离屏（visibility: hidden），防止贴近右缘 shrink-to-fit 折行
        setTip({
          target: el,
          text: latestText,
          placement: 'top',
          left: 0,
          top: 0,
          ready: false,
        })
      }

      if (delay <= 0) {
        commit()
      } else {
        openTimerRef.current = window.setTimeout(commit, delay)
      }
    }

    const handlePointerOver = (e: PointerEvent) => {
      if (e.pointerType === 'touch') return
      const path = typeof e.composedPath === 'function' ? e.composedPath() : e.target ? [e.target] : []
      const hit = findTooltipCandidate(path)
      if (!hit) {
        if (activeTargetRef.current) {
          const related = e.target instanceof Node ? e.target : null
          if (!related || !activeTargetRef.current.contains(related)) {
            hide(true)
          }
        } else {
          clearOpenTimer()
        }
        return
      }
      // 过滤点击关闭弹层解除 body pointer-events: none 后，鼠标未移动时由浏览器原地合成的伪 pointerover
      const lastDown = lastPointerDownRef.current
      if (lastDown && Date.now() - lastDown.time < 160) {
        const hasCoords =
          Number.isFinite(e.clientX) &&
          Number.isFinite(e.clientY) &&
          Number.isFinite(lastDown.x) &&
          Number.isFinite(lastDown.y)
        if (!hasCoords || (Math.abs(e.clientX - lastDown.x) <= 2 && Math.abs(e.clientY - lastDown.y) <= 2)) {
          return
        }
      }
      scheduleShow(hit.el, hit.text)
    }

    const handlePointerOut = (e: PointerEvent) => {
      if (e.pointerType === 'touch') return
      const cur = activeTargetRef.current
      if (!cur) {
        clearOpenTimer()
        return
      }
      const related = e.relatedTarget
      if (related instanceof Node && cur.contains(related)) return
      hide(true)
    }

    const handleFocusIn = (e: FocusEvent) => {
      // 鼠标点击触发的程序化焦点还原（如 DropdownMenu/Dialog 关闭时的 onCloseAutoFocus）不立即弹出提示框
      const lastDown = lastPointerDownRef.current
      if (lastDown && Date.now() - lastDown.time < 400) return
      const target = e.target
      // 仅响应键盘聚焦（:focus-visible），避免鼠标点击按钮后残留提示框
      if (target instanceof Element) {
        try {
          if (!target.matches(':focus-visible')) return
        } catch {
          return
        }
      }
      const path = typeof e.composedPath === 'function' ? e.composedPath() : target ? [target] : []
      const hit = findTooltipCandidate(path)
      if (!hit) return
      scheduleShow(hit.el, hit.text, true)
    }

    const handleFocusOut = () => hide(false)
    const handlePointerDown = (e: PointerEvent) => {
      lastPointerDownRef.current = { time: Date.now(), x: e.clientX, y: e.clientY }
      hide(false)
    }
    const handleScrollOrResize = () => hide(false)
    const handleKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') hide(false)
    }

    document.addEventListener('pointerover', handlePointerOver, true)
    document.addEventListener('pointerout', handlePointerOut, true)
    document.addEventListener('pointerdown', handlePointerDown, true)
    document.addEventListener('focusin', handleFocusIn, true)
    document.addEventListener('focusout', handleFocusOut, true)
    document.addEventListener('scroll', handleScrollOrResize, true)
    document.addEventListener('keydown', handleKeyDown, true)
    window.addEventListener('resize', handleScrollOrResize)
    window.addEventListener('blur', handleFocusOut)

    return () => {
      clearOpenTimer()
      document.removeEventListener('pointerover', handlePointerOver, true)
      document.removeEventListener('pointerout', handlePointerOut, true)
      document.removeEventListener('pointerdown', handlePointerDown, true)
      document.removeEventListener('focusin', handleFocusIn, true)
      document.removeEventListener('focusout', handleFocusOut, true)
      document.removeEventListener('scroll', handleScrollOrResize, true)
      document.removeEventListener('keydown', handleKeyDown, true)
      window.removeEventListener('resize', handleScrollOrResize)
      window.removeEventListener('blur', handleFocusOut)
    }
  }, [])

  const tipTarget = tip?.target ?? null
  const tipText = tip?.text ?? ''

  useLayoutEffect(() => {
    if (!tipTarget || !tipRef.current) {
      measureGuardRef.current = { target: null, text: '', count: 0 }
      return
    }
    if (!tipTarget.isConnected) {
      activeTargetRef.current = null
      measureGuardRef.current = { target: null, text: '', count: 0 }
      setTip(null)
      return
    }
    // 同一 (target, text) 最多测量 2 次，彻底阻断边界尺寸抖动导致的同步更新循环
    const guard = measureGuardRef.current
    if (guard.target !== tipTarget || guard.text !== tipText) {
      guard.target = tipTarget
      guard.text = tipText
      guard.count = 0
    }
    if (guard.count >= 2) return
    guard.count += 1

    const targetRect = tipTarget.getBoundingClientRect()
    const tipRect = tipRef.current.getBoundingClientRect()
    const pos = computeTooltipPosition(targetRect, tipRect.width || 120, tipRect.height || 28)
    setTip(prev => {
      if (!prev || prev.target !== tipTarget || prev.text !== tipText) return prev
      if (
        prev.ready &&
        Math.abs(pos.left - prev.left) <= 0.5 &&
        Math.abs(pos.top - prev.top) <= 0.5 &&
        pos.placement === prev.placement
      ) {
        return prev
      }
      return { ...prev, ...pos, ready: true }
    })
  }, [tipTarget, tipText])

  if (!tip || typeof document === 'undefined') return null

  return createPortal(
    <div
      ref={tipRef}
      role="tooltip"
      data-mp-global-tooltip="true"
      data-side={tip.placement}
      style={{
        position: 'fixed',
        left: tip.ready ? `${Math.round(tip.left)}px` : '0px',
        top: tip.ready ? `${Math.round(tip.top)}px` : '0px',
        visibility: tip.ready ? 'visible' : 'hidden',
      }}
      className={cn(
        'pointer-events-none select-none z-[var(--z-tooltip,120)] max-w-[320px] break-words rounded-lg bg-[var(--bg-elevated)] border border-[var(--border-hairline)] [box-shadow:var(--menu-shadow)] px-2.5 py-1.5 text-xs leading-relaxed text-[var(--fg-primary)]',
        tip.ready && 'mp-anim-tooltip-in',
      )}
    >
      {tip.text}
    </div>,
    document.body,
  )
}
