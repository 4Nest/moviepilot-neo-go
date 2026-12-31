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
import { MemoryRouter } from 'react-router-dom'
import { TooltipProvider } from '@/design-system'
import { api } from '@/lib/api/client'
import type { FileItem } from '@/lib/api/types'
import { ReorganizeDialog } from './ReorganizeDialog'
import FilesPage from './FilesPage'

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

  it('GD-49 与轻观察：FilesPage 跨存储切换至 gdrive 立即清空旧列表且工具栏胶囊渲染云盘图标', async () => {
    let resolveGDriveList!: (val: FileItem[]) => void
    let resolveGDriveSubdir!: (val: FileItem[]) => void

    vi.spyOn(api, 'get').mockImplementation((async (path: string) => {
      if (path === 'system/setting/public/Storages') {
        return {
          data: {
            value: [
              { type: 'local', name: '本地存储' },
              { type: 'gdrive', name: 'Google Drive' },
            ],
          },
        }
      }
      if (path === 'system/setting/Directories') return { data: { value: [] } }
      if (path.startsWith('user/config/')) return {}
      if (path.startsWith('storage/usage/')) return { configured: true, unlimited: true, total: 0, used: 1024 }
      return null
    }) as never)

    vi.spyOn(api, 'post').mockImplementation(((path: string, payload?: { storage?: string; path?: string }) => {
      if (path === 'storage/list') {
        if (payload?.storage === 'local') {
          return Promise.resolve([
            {
              storage: 'local',
              type: 'file',
              name: 'LocalOnlySecret.mkv',
              path: '/LocalOnlySecret.mkv',
              size: 4096,
            },
          ] as FileItem[])
        }
        if (payload?.storage === 'gdrive') {
          if (payload?.path === '/Movies') {
            return new Promise<FileItem[]>(resolve => {
              resolveGDriveSubdir = resolve
            })
          }
          return new Promise<FileItem[]>(resolve => {
            resolveGDriveList = resolve
          })
        }
      }
      return Promise.resolve({ success: true })
    }) as never)

    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })
    render(
      <QueryClientProvider client={client}>
        <TooltipProvider delayDuration={0}>
          <MemoryRouter initialEntries={['/files?storage=local&path=%2F']}>
            <FilesPage />
          </MemoryRouter>
        </TooltipProvider>
      </QueryClientProvider>,
    )

    expect(await screen.findByRole('button', { name: 'LocalOnlySecret.mkv' })).toBeInTheDocument()

    // 跨存储切换至 Google Drive：挂起期间旧 local 文件与操作按钮必须立即清空
    const storageTrigger = screen.getByRole('button', { name: '本地存储' })
    fireEvent.keyDown(storageTrigger, { key: 'Enter' })
    const gdMenuItem = await screen.findByRole('menuitem', { name: /Google Drive/ })
    expect(gdMenuItem.querySelector('svg.lucide-cloud')).toBeTruthy()
    fireEvent.click(gdMenuItem)

    await waitFor(() => {
      expect(typeof resolveGDriveList).toBe('function')
    })

    // 1. 跨存储切换加载期间旧 local 条目不得泄漏在 Google Drive 视图下
    expect(screen.queryByRole('button', { name: 'LocalOnlySecret.mkv' })).toBeNull()
    expect(screen.queryByRole('button', { name: '手动整理 LocalOnlySecret.mkv' })).toBeNull()

    // 2. 选中 Google Drive 时存储切换胶囊渲染 Cloud 图标而非 HardDrive 图标
    const gdTrigger = screen.getAllByRole('button', { name: /^Google Drive$/ })[0]
    expect(gdTrigger.querySelector('svg.lucide-cloud')).toBeTruthy()
    expect(gdTrigger.querySelector('svg.lucide-hard-drive')).toBeNull()

    // 3. gdrive 根目录加载完成，再同存储切入子目录时保留上一帧且禁用行操作防误点
    resolveGDriveList([
      {
        storage: 'gdrive',
        type: 'dir',
        name: 'Movies',
        path: '/Movies',
        fileid: 'dir-movies',
      },
      {
        storage: 'gdrive',
        type: 'file',
        name: 'GDriveFilm.mkv',
        path: '/GDriveFilm.mkv',
        size: 8192,
      },
    ])

    expect(await screen.findByRole('button', { name: 'GDriveFilm.mkv' })).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Movies' }))
    await waitFor(() => {
      expect(typeof resolveGDriveSubdir).toBe('function')
    })
    expect(screen.getByRole('button', { name: '手动整理 GDriveFilm.mkv' })).toBeDisabled()

    resolveGDriveSubdir([])
    await waitFor(() => {
      expect(screen.queryByRole('button', { name: 'GDriveFilm.mkv' })).toBeNull()
    })
  })
})
