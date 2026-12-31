import { afterEach, describe, expect, it, vi } from 'vitest'

vi.hoisted(() => {
  if (typeof globalThis.localStorage?.setItem !== 'function') {
    const memoryStorage = new Map<string, string>()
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
  }
})

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { api } from '@/lib/api/client'
import { ReorganizeDialog } from './ReorganizeDialog'

describe('Google Drive ReorganizeDialog 回归测试（无秒传隐藏 / 禁软硬链 / 同盘整理锁定）', () => {
  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
  })

  it('目标为 gdrive 时隐藏秒传未命中方案、禁用软硬链，且预览与提交透传 target_storage=gdrive', async () => {
    const getCalls: Array<{ url: string; params?: Record<string, unknown> }> = []
    const postCalls: Array<{ url: string; payload: Record<string, unknown> }> = []

    vi.spyOn(api, 'get').mockImplementation((async (url: string, params?: Record<string, unknown>) => {
      getCalls.push({ url, params })
      if (url === 'system/setting/public/Storages') {
        return {
          data: {
            value: [
              { type: 'local', name: '本地存储' },
              { type: 'u115', name: '115 网盘' },
              { type: 'gdrive', name: 'Google Drive' },
            ],
          },
        }
      }
      if (url === 'transfer/name') {
        return {
          success: true,
          data: {
            name: '电影/Dune (2024)/Dune (2024).mkv',
            dest_root: params?.target_storage === 'gdrive' ? '/GDriveMedia/Movies' : '/local/Movies',
            dest_storage: String(params?.target_storage || 'local'),
            parsed: {},
            media: {},
          },
        }
      }
      if (url.startsWith('system/setting/')) return { data: { value: [] } }
      return { data: [] }
    }) as never)

    vi.spyOn(api, 'post').mockImplementation((async (url: string, payload?: Record<string, unknown>) => {
      postCalls.push({ url, payload: payload || {} })
      return { success: true, message: 'ok', data: {} }
    }) as never)

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={client}>
        <ReorganizeDialog
          open
          onOpenChange={() => {}}
          items={[{ storage: 'local', path: '/downloads/Dune.2024.mkv', name: 'Dune.2024.mkv', type: 'file' }]}
        />
      </QueryClientProvider>,
    )

    // 先选 115 验证「秒传未命中方案」可见
    fireEvent.click(screen.getByLabelText('目标存储'))
    fireEvent.click(await screen.findByRole('option', { name: /115 网盘/ }))
    expect(await screen.findByLabelText(/115 秒传未命中方案/)).toBeInTheDocument()

    // 切换目标存储为 Google Drive -> 必须隐藏秒传未命中方案下拉框
    fireEvent.click(screen.getByLabelText('目标存储'))
    fireEvent.click(await screen.findByRole('option', { name: /Google Drive/ }))
    expect(screen.queryByLabelText(/秒传未命中方案/)).toBeNull()

    // 验证硬链接与软链接选项均被禁用
    fireEvent.click(screen.getByLabelText('整理方式'))
    const linkOpt = await screen.findByRole('option', { name: /^硬链接/ })
    const softOpt = await screen.findByRole('option', { name: /^软链接/ })
    expect(linkOpt.getAttribute('aria-disabled')).toBe('true')
    expect(softOpt.getAttribute('aria-disabled')).toBe('true')
    // 关闭下拉框
    fireEvent.keyDown(linkOpt, { key: 'Escape' })

    // 实时预览与提交均透传 target_storage='gdrive' 且不含 non_rapid_strategy
    await waitFor(() =>
      expect(getCalls.some(c => c.url === 'transfer/name' && c.params?.target_storage === 'gdrive')).toBe(true),
    )
    expect(await screen.findByText('/GDriveMedia/Movies')).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: '执行整理' }))
    await waitFor(() => expect(postCalls.filter(p => p.url === 'transfer/manual')).toHaveLength(1))
    expect(postCalls[0].payload.target_storage).toBe('gdrive')
    expect(postCalls[0].payload.non_rapid_strategy).toBeUndefined()
  })

  it('源存储为 gdrive 时锁定仅允许同盘整理，禁用本地与异构云盘目标', async () => {
    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'system/setting/public/Storages') {
        return {
          data: {
            value: [
              { type: 'local', name: '本地存储' },
              { type: 'u115', name: '115 网盘' },
              { type: 'gdrive', name: 'Google Drive' },
            ],
          },
        }
      }
      if (url === 'transfer/name') {
        return { success: true, data: { name: 'Movie (2024)/Movie.mkv', parsed: {}, media: {} } }
      }
      if (url.startsWith('system/setting/')) return { data: { value: [] } }
      return { data: [] }
    }) as never)

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={client}>
        <ReorganizeDialog
          open
          onOpenChange={() => {}}
          items={[{ storage: 'gdrive', path: '/Incoming/Movie.2024.mkv', name: 'Movie.2024.mkv', type: 'file' }]}
        />
      </QueryClientProvider>,
    )

    fireEvent.click(screen.getByLabelText('目标存储'))
    const localOpt = await screen.findByRole('option', { name: /本地存储/ })
    const u115Opt = await screen.findByRole('option', { name: /115 网盘/ })
    const gdOpt = await screen.findByRole('option', { name: /Google Drive/ })
    expect(localOpt.getAttribute('aria-disabled')).toBe('true')
    expect(u115Opt.getAttribute('aria-disabled')).toBe('true')
    expect(gdOpt.getAttribute('aria-disabled')).not.toBe('true')
  })
})
