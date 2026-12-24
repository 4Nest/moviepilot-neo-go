/**
 * 定位临时 textarea 的安全挂载容器：
 * 在 Radix Dialog / AlertDialog / Popover 等带 Focus Trap 的弹层内，
 * 若把临时 textarea 挂在 document.body 上，FocusScope 会立刻把焦点抢回弹层导致 execCommand('copy') 失败；
 * 挂载到当前激活弹层容器内部可彻底规避焦点陷阱。
 */
function resolveCopyContainer(): HTMLElement {
  const active = document.activeElement
  if (active instanceof HTMLElement) {
    const trapContainer = active.closest<HTMLElement>(
      '[role="dialog"], [role="alertdialog"], [data-radix-popper-content-wrapper], dialog',
    )
    if (trapContainer) return trapContainer
  }
  const openDialogs = document.querySelectorAll<HTMLElement>(
    '[role="dialog"][data-state="open"], [role="alertdialog"][data-state="open"], dialog[open]',
  )
  if (openDialogs.length > 0) {
    return openDialogs[openDialogs.length - 1]
  }
  return document.body
}

/**
 * 同步 execCommand('copy') 降级写入：
 * - 不经 await 微任务，完整保留浏览器用户点击手势（transient user activation）；
 * - 挂载在当前弹层容器内，避免被 Radix Dialog Focus Trap 抢夺焦点；
 * - 使用视口内 1px 透明 16px 字号只读 textarea，兼容 iOS Safari 且不触发页面缩放/滚动；
 * - 执行完毕自动还原原有焦点与文本选区。
 */
export function copyTextSyncFallback(text: string): boolean {
  if (typeof document === 'undefined' || !document.body) {
    return false
  }
  if (typeof document.execCommand !== 'function') {
    return false
  }
  const value = String(text ?? '')
  const container = resolveCopyContainer()
  const prevActive = document.activeElement instanceof HTMLElement ? document.activeElement : null
  const selection = typeof window !== 'undefined' && typeof window.getSelection === 'function' ? window.getSelection() : null
  const savedRanges: Range[] = []
  if (selection) {
    for (let i = 0; i < selection.rangeCount; i += 1) {
      savedRanges.push(selection.getRangeAt(i).cloneRange())
    }
  }

  const textarea = document.createElement('textarea')
  textarea.value = value
  textarea.setAttribute('readonly', '')
  textarea.setAttribute('aria-hidden', 'true')
  textarea.tabIndex = -1
  textarea.style.position = 'fixed'
  textarea.style.top = '0'
  textarea.style.left = '0'
  textarea.style.width = '1px'
  textarea.style.height = '1px'
  textarea.style.padding = '0'
  textarea.style.border = '0'
  textarea.style.outline = 'none'
  textarea.style.boxShadow = 'none'
  textarea.style.background = 'transparent'
  textarea.style.opacity = '0'
  textarea.style.fontSize = '16px'
  textarea.style.pointerEvents = 'none'

  let ok = false
  try {
    container.appendChild(textarea)
    textarea.focus({ preventScroll: true })
    textarea.select()
    textarea.setSelectionRange(0, value.length)
    ok = Boolean(document.execCommand('copy'))
  } catch {
    ok = false
  } finally {
    if (textarea.parentNode) {
      textarea.parentNode.removeChild(textarea)
    }
    if (selection && savedRanges.length > 0) {
      try {
        selection.removeAllRanges()
        for (const range of savedRanges) {
          selection.addRange(range)
        }
      } catch {
        // 忽略还原选区时的边界异常
      }
    }
    if (prevActive && prevActive.isConnected && typeof prevActive.focus === 'function') {
      try {
        prevActive.focus({ preventScroll: true })
      } catch {
        // 忽略还原焦点异常
      }
    }
  }
  return ok
}

/**
 * 跨安全上下文剪贴板写入工具：
 * - 在 NAS / Unraid 局域网纯 HTTP（`window.isSecureContext === false`）下，
 *   优先同步执行 Dialog-safe `execCommand('copy')`，保留用户点击手势并规避 Radix 焦点陷阱；
 * - 在 HTTPS / localhost 安全上下文优先使用 `navigator.clipboard.writeText`，
 *   权限拒绝或不可用时自动降级到 `copyTextSyncFallback`。
 */
export async function copyTextToClipboard(text: string): Promise<boolean> {
  if (typeof window === 'undefined' || typeof document === 'undefined') {
    return false
  }
  const value = String(text ?? '')
  const isKnownInsecure = window.isSecureContext === false

  // 1. 明确处于非安全上下文（如 http://192.168.x.x）：同步走 execCommand 保留用户手势
  if (isKnownInsecure) {
    if (copyTextSyncFallback(value)) {
      return true
    }
  }

  // 2. 安全上下文或存在 Clipboard API 时尝试现代异步写入
  if (typeof navigator !== 'undefined' && typeof navigator.clipboard?.writeText === 'function') {
    try {
      await navigator.clipboard.writeText(value)
      return true
    } catch {
      // 权限被拒或受限上下文，继续走降级方案
    }
  }

  // 3. 最终降级回退
  return copyTextSyncFallback(value)
}
