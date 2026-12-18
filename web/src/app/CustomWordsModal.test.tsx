import fs from 'node:fs'
import path from 'node:path'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

const memoryStorage = new Map<string, string>()

vi.hoisted(() => {
  Object.defineProperty(globalThis, 'localStorage', {
    configurable: true,
    value: {
      getItem: (k: string) => memoryStorage.get(k) ?? null,
      setItem: (k: string, v: string) => {
        memoryStorage.set(k, String(v))
      },
      removeItem: (k: string) => {
        memoryStorage.delete(k)
      },
      clear: () => memoryStorage.clear(),
    },
  })
  if (typeof globalThis.PointerEvent === 'undefined') {
    class PointerEventPolyfill extends MouseEvent {
      pointerId: number
      pointerType: string
      constructor(type: string, params: PointerEventInit = {}) {
        super(type, params)
        this.pointerId = params.pointerId ?? 0
        this.pointerType = params.pointerType ?? 'mouse'
      }
    }
    Object.defineProperty(globalThis, 'PointerEvent', {
      configurable: true,
      value: PointerEventPolyfill,
    })
  }
})

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { api } from '@/lib/api/client'
import {
  CustomWordsModal,
  MIN_WORDS_WORKBENCH_HEIGHT,
  WORDS_WORKBENCH_HEIGHT_STORAGE_KEY,
  clampWordsWorkbenchHeight,
} from './ShortcutModals'

function renderCustomWordsModal() {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  return render(
    <QueryClientProvider client={qc}>
      <MemoryRouter>
        <CustomWordsModal open onOpenChange={vi.fn()} />
      </MemoryRouter>
    </QueryClientProvider>,
  )
}

describe('CustomWordsModal 可拖拽调节高度与窄屏布局', () => {
  const originalInnerHeight = window.innerHeight

  beforeEach(() => {
    memoryStorage.clear()
    Object.defineProperty(window, 'innerHeight', { configurable: true, value: 900 })
    vi.spyOn(api, 'get').mockResolvedValue({ data: { value: [] } } as never)
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
    Object.defineProperty(window, 'innerHeight', { configurable: true, value: originalInnerHeight })
  })

  it('默认渲染回退 CSS 自适应高度，DialogBody 允许纵向滚动且把手具备无障碍语义', async () => {
    renderCustomWordsModal()

    const host = await screen.findByTestId('words-section-host')
    expect(host.style.getPropertyValue('--words-workbench-h')).toBe('')

    const dialog = screen.getByRole('dialog')
    const bodyEl = dialog.querySelector('.overflow-y-auto')
    expect(bodyEl).not.toBeNull()
    expect(bodyEl?.className).not.toContain('overflow-hidden')

    const handle = screen.getByTestId('words-resize-handle')
    expect(handle).toHaveAttribute('role', 'separator')
    expect(handle).toHaveAttribute('aria-orientation', 'horizontal')
    expect(handle).toHaveAttribute('aria-label', '调节词表工作区高度')
    expect(handle).toHaveAttribute('tabindex', '0')
    expect(handle).toHaveAttribute('aria-valuemin', String(MIN_WORDS_WORKBENCH_HEIGHT))
  })

  it('支持指针拖拽更新 --words-workbench-h、区间 clamp 并持久化到 localStorage', async () => {
    renderCustomWordsModal()

    const host = await screen.findByTestId('words-section-host')
    vi.spyOn(host, 'getBoundingClientRect').mockReturnValue({
      height: 500,
      width: 800,
      top: 0,
      left: 0,
      right: 800,
      bottom: 500,
      x: 0,
      y: 0,
      toJSON: () => ({}),
    })

    const handle = screen.getByTestId('words-resize-handle')
    fireEvent.pointerDown(handle, { pointerId: 1, clientY: 500, button: 0, pointerType: 'mouse' })
    fireEvent.pointerMove(window, { pointerId: 1, clientY: 640 })

    expect(host.style.getPropertyValue('--words-workbench-h')).toBe('640px')
    fireEvent.pointerUp(window, { pointerId: 1, clientY: 640 })
    expect(memoryStorage.get(WORDS_WORKBENCH_HEIGHT_STORAGE_KEY)).toBe('640')

    // 拖拽超限触发上下界 clamp
    fireEvent.pointerDown(handle, { pointerId: 2, clientY: 640, button: 0, pointerType: 'mouse' })
    fireEvent.pointerMove(window, { pointerId: 2, clientY: 50 })
    expect(host.style.getPropertyValue('--words-workbench-h')).toBe(`${MIN_WORDS_WORKBENCH_HEIGHT}px`)

    const maxAllowed = clampWordsWorkbenchHeight(99999)
    fireEvent.pointerMove(window, { pointerId: 2, clientY: 5000 })
    expect(host.style.getPropertyValue('--words-workbench-h')).toBe(`${maxAllowed}px`)
    fireEvent.pointerUp(window, { pointerId: 2, clientY: 5000 })
    expect(memoryStorage.get(WORDS_WORKBENCH_HEIGHT_STORAGE_KEY)).toBe(String(maxAllowed))
  })

  it('初始化从 localStorage 恢复有效高度，并对非法值及存储异常保持容错', async () => {
    memoryStorage.set(WORDS_WORKBENCH_HEIGHT_STORAGE_KEY, '620')
    renderCustomWordsModal()

    const host = await screen.findByTestId('words-section-host')
    expect(host.style.getPropertyValue('--words-workbench-h')).toBe('620px')
    cleanup()

    // 非法值应回退默认自适应
    memoryStorage.set(WORDS_WORKBENCH_HEIGHT_STORAGE_KEY, 'not-a-number')
    renderCustomWordsModal()
    const hostInvalid = await screen.findByTestId('words-section-host')
    expect(hostInvalid.style.getPropertyValue('--words-workbench-h')).toBe('')
    cleanup()

    // localStorage 抛异常时不崩溃
    const getItemSpy = vi.spyOn(window.localStorage, 'getItem').mockImplementation(() => {
      throw new Error('SecurityError')
    })
    renderCustomWordsModal()
    const hostBlocked = await screen.findByTestId('words-section-host')
    expect(hostBlocked.style.getPropertyValue('--words-workbench-h')).toBe('')
    getItemSpy.mockRestore()
  })

  it('支持双击把手、Home 键复位高度，以及 ArrowUp/ArrowDown 键盘微调', async () => {
    memoryStorage.set(WORDS_WORKBENCH_HEIGHT_STORAGE_KEY, '500')
    renderCustomWordsModal()

    const host = await screen.findByTestId('words-section-host')
    const handle = screen.getByTestId('words-resize-handle')
    expect(host.style.getPropertyValue('--words-workbench-h')).toBe('500px')

    // ArrowDown 增高 16px，Shift+ArrowUp 降低 40px
    fireEvent.keyDown(handle, { key: 'ArrowDown' })
    expect(host.style.getPropertyValue('--words-workbench-h')).toBe('516px')
    expect(memoryStorage.get(WORDS_WORKBENCH_HEIGHT_STORAGE_KEY)).toBe('516')

    fireEvent.keyDown(handle, { key: 'ArrowUp', shiftKey: true })
    expect(host.style.getPropertyValue('--words-workbench-h')).toBe('476px')
    expect(memoryStorage.get(WORDS_WORKBENCH_HEIGHT_STORAGE_KEY)).toBe('476')

    // Home 键复位并清除存储
    fireEvent.keyDown(handle, { key: 'Home' })
    await waitFor(() => {
      expect(host.style.getPropertyValue('--words-workbench-h')).toBe('')
    })
    expect(memoryStorage.has(WORDS_WORKBENCH_HEIGHT_STORAGE_KEY)).toBe(false)

    // 再调高后双击把手复位
    fireEvent.keyDown(handle, { key: 'ArrowDown' })
    expect(host.style.getPropertyValue('--words-workbench-h')).not.toBe('')
    fireEvent.doubleClick(handle)
    expect(host.style.getPropertyValue('--words-workbench-h')).toBe('')
    expect(memoryStorage.has(WORDS_WORKBENCH_HEIGHT_STORAGE_KEY)).toBe(false)
  })

  it('CustomWordsEditor.css 窄屏保留把手 touch-action: none、优先使用 --words-workbench-h 且无过小字号', () => {
    const cssPath = path.resolve(__dirname, 'CustomWordsEditor.css')
    const css = fs.readFileSync(cssPath, 'utf8')

    expect(css).toContain('.words-resize-handle')
    expect(css).toContain('touch-action: none')
    expect(css).toContain('height: var(--words-workbench-h, min(560px, 66vh))')
    expect(css).toContain('@media (max-width: 820px)')
    expect(css).toContain('height: var(--words-workbench-h, clamp(260px, calc(100dvh - 260px), 780px))')
    expect(css).not.toMatch(/font-size:\s*(0|10px)\b/)
  })
})
