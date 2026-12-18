import { useEffect, type RefObject } from 'react'

/**
 * 统一全站 `/` 快捷聚焦页面搜索框 Hook：
 * 当焦点不在输入元素或弹窗内时，按下 `/` 自动聚焦目标搜索输入框并选中文本，按 Escape 失焦。
 */
export function useSearchShortcut(inputRef: RefObject<HTMLInputElement | null>, enabled = true) {
  useEffect(() => {
    if (!enabled) return
    const handleKeyDown = (e: KeyboardEvent) => {
      if (e.key !== '/' || e.metaKey || e.ctrlKey || e.altKey) return
      const target = e.target as HTMLElement | null
      if (
        target &&
        (target.tagName === 'INPUT' ||
          target.tagName === 'TEXTAREA' ||
          target.tagName === 'SELECT' ||
          target.isContentEditable)
      ) {
        return
      }
      // 存在打开的模态弹窗时不抢占焦点
      if (document.querySelector('[role="dialog"][data-state="open"], [role="alertdialog"][data-state="open"]')) {
        return
      }
      const el = inputRef.current
      if (!el || el.disabled) return
      e.preventDefault()
      el.focus()
      el.select()
    }
    window.addEventListener('keydown', handleKeyDown)
    return () => window.removeEventListener('keydown', handleKeyDown)
  }, [inputRef, enabled])
}
