import { afterEach, describe, expect, it, vi } from 'vitest'
import { copyTextToClipboard } from './clipboard'

describe('copyTextToClipboard', () => {
  const originalClipboardDescriptor = Object.getOwnPropertyDescriptor(navigator, 'clipboard')
  const originalExecCommandDescriptor = Object.getOwnPropertyDescriptor(document, 'execCommand')
  const originalSecureContextDescriptor = Object.getOwnPropertyDescriptor(window, 'isSecureContext')

  afterEach(() => {
    vi.restoreAllMocks()
    if (originalClipboardDescriptor) {
      Object.defineProperty(navigator, 'clipboard', originalClipboardDescriptor)
    } else {
      delete (navigator as { clipboard?: unknown }).clipboard
    }
    if (originalExecCommandDescriptor) {
      Object.defineProperty(document, 'execCommand', originalExecCommandDescriptor)
    } else {
      delete (document as { execCommand?: unknown }).execCommand
    }
    if (originalSecureContextDescriptor) {
      Object.defineProperty(window, 'isSecureContext', originalSecureContextDescriptor)
    } else {
      delete (window as { isSecureContext?: unknown }).isSecureContext
    }
    document.body.innerHTML = ''
  })

  it('优先使用 navigator.clipboard.writeText 并返回 true', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText },
    })

    const ok = await copyTextToClipboard('hello-mp')
    expect(ok).toBe(true)
    expect(writeText).toHaveBeenCalledWith('hello-mp')
  })

  it('navigator.clipboard 不可用（如局域网 HTTP）时回退到 execCommand("copy")', async () => {
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: undefined,
    })
    const execCommand = vi.fn().mockReturnValue(true)
    Object.defineProperty(document, 'execCommand', {
      configurable: true,
      value: execCommand,
    })

    const ok = await copyTextToClipboard('http-lan-text')
    expect(ok).toBe(true)
    expect(execCommand).toHaveBeenCalledWith('copy')
    expect(document.querySelector('textarea')).toBeNull()
  })

  it('Clipboard API 拒绝权限时自动回退到 execCommand("copy")', async () => {
    const writeText = vi.fn().mockRejectedValue(new DOMException('NotAllowedError'))
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText },
    })
    const execCommand = vi.fn().mockReturnValue(true)
    Object.defineProperty(document, 'execCommand', {
      configurable: true,
      value: execCommand,
    })

    const ok = await copyTextToClipboard('fallback-text')
    expect(ok).toBe(true)
    expect(writeText).toHaveBeenCalledWith('fallback-text')
    expect(execCommand).toHaveBeenCalledWith('copy')
    expect(document.querySelector('textarea')).toBeNull()
  })

  it('所有复制通道均不可用时返回 false', async () => {
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: undefined,
    })
    Object.defineProperty(document, 'execCommand', {
      configurable: true,
      value: vi.fn().mockReturnValue(false),
    })

    const ok = await copyTextToClipboard('cannot-copy')
    expect(ok).toBe(false)
    expect(document.querySelector('textarea')).toBeNull()
  })

  it('局域网 HTTP（isSecureContext=false）下同步走 execCommand("copy") 且不阻塞在异步 Clipboard API', async () => {
    Object.defineProperty(window, 'isSecureContext', {
      configurable: true,
      value: false,
    })
    const writeText = vi.fn().mockRejectedValue(new Error('insecure'))
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText },
    })
    const execCommand = vi.fn().mockReturnValue(true)
    Object.defineProperty(document, 'execCommand', {
      configurable: true,
      value: execCommand,
    })

    const ok = await copyTextToClipboard('lan-http-copy')
    expect(ok).toBe(true)
    expect(execCommand).toHaveBeenCalledWith('copy')
    expect(writeText).not.toHaveBeenCalled()
  })

  it('在打开的 Dialog 弹窗内复制时，临时 textarea 挂载于 dialog 容器内部以避开 Focus Trap，并还原焦点', async () => {
    Object.defineProperty(window, 'isSecureContext', {
      configurable: true,
      value: false,
    })
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: undefined,
    })

    const dialog = document.createElement('div')
    dialog.setAttribute('role', 'dialog')
    dialog.setAttribute('data-state', 'open')
    const btn = document.createElement('button')
    btn.textContent = '复制'
    dialog.appendChild(btn)
    document.body.appendChild(dialog)
    btn.focus()

    let textareaParentRole: string | null = null
    const execCommand = vi.fn().mockImplementation(() => {
      const active = document.activeElement as HTMLTextAreaElement | null
      textareaParentRole = active?.parentElement?.getAttribute('role') ?? null
      return active?.tagName === 'TEXTAREA' && active.value === 'inside-dialog-copy'
    })
    Object.defineProperty(document, 'execCommand', {
      configurable: true,
      value: execCommand,
    })

    const ok = await copyTextToClipboard('inside-dialog-copy')
    expect(ok).toBe(true)
    expect(textareaParentRole).toBe('dialog')
    expect(document.activeElement).toBe(btn)
    expect(dialog.querySelector('textarea')).toBeNull()
  })
})
