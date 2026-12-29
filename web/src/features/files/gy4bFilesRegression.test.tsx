import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import type { FileItem } from '@/lib/api/types'

const apiGetMock = vi.fn()
const apiPostMock = vi.fn()
const apiDeleteMock = vi.fn()

vi.mock('@/lib/api/client', () => ({
  api: {
    get: (...args: unknown[]) => apiGetMock(...args),
    post: (...args: unknown[]) => apiPostMock(...args),
    delete: (...args: unknown[]) => apiDeleteMock(...args),
  },
  apiRequest: vi.fn(),
}))

vi.mock('@/lib/clipboard', () => ({
  copyTextToClipboard: vi.fn(async () => true),
}))

import FilesPage from './FilesPage'
import { ReorganizeDialog } from './ReorganizeDialog'
import { StoragePathPickerDialog } from './StoragePathPickerDialog'

function renderWithProviders(ui: React.ReactElement, initialEntries: string[] = ['/']) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={initialEntries}>{ui}</MemoryRouter>
    </QueryClientProvider>,
  )
}

beforeEach(() => {
  vi.clearAllMocks()
  apiGetMock.mockImplementation(async (path: string) => {
    if (path === 'system/setting/public/Storages') {
      return {
        data: {
          value: [
            { type: 'local', name: '本地存储' },
            { type: 'u115', name: '115 网盘' },
            { type: 'guangya', name: '光鸭云盘' },
          ],
        },
      }
    }
    if (path === 'system/setting/Directories') return { data: { value: [] } }
    if (path.startsWith('user/config/')) return {}
    if (path.startsWith('storage/usage/')) return { configured: true, total: 1000, available: 500 }
    if (path.startsWith('media/groups/')) return []
    if (path === 'transfer/name') return { success: true, data: { name: 'Demo (2025)/Demo.mkv' } }
    return null
  })
  apiPostMock.mockImplementation(async (path: string) => {
    if (path === 'storage/list') return []
    return { success: true }
  })
})

afterEach(() => {
  cleanup()
})

describe('GY-4B 文件浏览 / 目录选择 / 手动整理正向回归', () => {
  it('GY-38: StoragePathPickerDialog 跨存储切换至 guangya 时立即清空旧存储目录并禁用提交，加载后可正常选择', async () => {
    let resolveGuangya!: (val: FileItem[]) => void
    apiPostMock.mockImplementation((path: string, payload?: { storage?: string }) => {
      if (path === 'storage/list') {
        if (payload?.storage === 'u115') {
          return Promise.resolve([
            { storage: 'u115', type: 'dir', name: '115动漫库', path: '/115动漫库', fileid: 'cid-u115-999' },
          ])
        }
        if (payload?.storage === 'guangya') {
          return new Promise<FileItem[]>(resolve => {
            resolveGuangya = resolve
          })
        }
      }
      return Promise.resolve({ success: true })
    })

    const onSelect = vi.fn()
    renderWithProviders(
      <StoragePathPickerDialog
        open
        onOpenChange={vi.fn()}
        storage="u115"
        storageOptions={[
          { value: 'local', label: '本地存储' },
          { value: 'u115', label: '115 网盘' },
          { value: 'guangya', label: '光鸭云盘' },
        ]}
        onSelect={onSelect}
      />,
    )

    expect(await screen.findByRole('button', { name: '选择目录 115动漫库' })).toBeInTheDocument()

    // 切至光鸭云盘且列表请求尚未返回
    const dialog = screen.getByRole('dialog')
    const storageSelect = within(dialog).getByRole('combobox')
    fireEvent.click(storageSelect)
    const listbox = await waitFor(() => {
      const el = document.getElementById(storageSelect.getAttribute('aria-controls') || '')
      if (!el) throw new Error('storage listbox not mounted')
      return el
    })
    fireEvent.click(within(listbox).getByRole('option', { name: '光鸭云盘' }))

    // 旧 u115 目录必须立刻从 DOM 移除，且加载期间禁用「选择此目录」
    expect(screen.queryByRole('button', { name: '选择目录 115动漫库' })).toBeNull()
    const submitBtn = screen.getByRole('button', { name: /选择此目录/ })
    expect(submitBtn).toBeDisabled()
    fireEvent.click(submitBtn)
    expect(onSelect).not.toHaveBeenCalled()

    // 光鸭目录返回后，可正常选中并提交
    resolveGuangya([
      { storage: 'guangya', type: 'dir', name: '光鸭电影库', path: '/光鸭电影库', fileid: 'gy-dir-01' },
    ])
    const gyDirBtn = await screen.findByRole('button', { name: '选择目录 光鸭电影库' })
    fireEvent.click(gyDirBtn)
    await waitFor(() => expect(submitBtn).toBeEnabled())
    fireEvent.click(submitBtn)

    expect(onSelect).toHaveBeenCalledWith({
      storage: 'guangya',
      path: '/光鸭电影库',
      fileid: 'gy-dir-01',
    })
  })

  it('GY-39 & GY-67: ReorganizeDialog 移除 strm、对 guangya 禁用软硬链，切回 local 清空残留 dest_root 与 non_rapid_strategy', async () => {
    renderWithProviders(
      <ReorganizeDialog
        open
        onOpenChange={vi.fn()}
        items={[{ storage: 'local', path: '/downloads/Movie.2025.mkv', name: 'Movie.2025.mkv', type: 'file' }]}
      />,
    )

    const dialog = await screen.findByRole('dialog')

    // 切目标存储至光鸭云盘
    const targetStorageBox = within(dialog).getByRole('combobox', { name: '目标存储' })
    fireEvent.click(targetStorageBox)
    const stListbox = await waitFor(() => {
      const el = document.getElementById(targetStorageBox.getAttribute('aria-controls') || '')
      if (!el) throw new Error('target storage listbox not mounted')
      return el
    })
    fireEvent.click(within(stListbox).getByRole('option', { name: '光鸭云盘' }))

    // 设置秒传未命中策略与光鸭目标目录
    const nonRapidBox = await within(dialog).findByRole('combobox', { name: '光鸭云盘秒传未命中方案' })
    fireEvent.click(nonRapidBox)
    const nrListbox = await waitFor(() => {
      const el = document.getElementById(nonRapidBox.getAttribute('aria-controls') || '')
      if (!el) throw new Error('non-rapid listbox not mounted')
      return el
    })
    fireEvent.click(within(nrListbox).getByRole('option', { name: /仅允许秒传/ }))

    const targetPathInput = within(dialog).getByRole('combobox', { name: '目标目录' })
    fireEvent.change(targetPathInput, { target: { value: '/Guangya/Movies' } })

    // 打开整理方式下拉：不存在「生成 STRM」，且硬链接/软链接被禁用
    const transferModeBox = within(dialog).getByRole('combobox', { name: '整理方式' })
    fireEvent.click(transferModeBox)
    const modeListbox = await waitFor(() => {
      const el = document.getElementById(transferModeBox.getAttribute('aria-controls') || '')
      if (!el) throw new Error('transfer mode listbox not mounted')
      return el
    })
    expect(within(modeListbox).queryByRole('option', { name: '生成 STRM' })).toBeNull()
    expect(within(modeListbox).getByRole('option', { name: /^硬链接/ })).toHaveAttribute('aria-disabled', 'true')
    expect(within(modeListbox).getByRole('option', { name: /^软链接/ })).toHaveAttribute('aria-disabled', 'true')
    fireEvent.click(within(modeListbox).getByRole('option', { name: '复制' }))

    // 切回本地存储：dest_root 应自动清空，秒传策略隐藏且不透传到后端
    fireEvent.click(targetStorageBox)
    const stListbox2 = await waitFor(() => {
      const el = document.getElementById(targetStorageBox.getAttribute('aria-controls') || '')
      if (!el) throw new Error('target storage listbox2 not mounted')
      return el
    })
    fireEvent.click(within(stListbox2).getByRole('option', { name: '本地存储' }))

    expect(within(dialog).queryByRole('combobox', { name: /秒传未命中方案/ })).toBeNull()
    expect(targetPathInput).toHaveValue('')

    fireEvent.click(within(dialog).getByRole('button', { name: '执行整理' }))
    await waitFor(() => {
      expect(apiPostMock).toHaveBeenCalledWith('transfer/manual', expect.any(Object))
    })
    const manualCall = apiPostMock.mock.calls.find(([url]) => url === 'transfer/manual')
    const payload = manualCall?.[1] as Record<string, unknown>
    expect(payload.target_storage).toBe('local')
    expect(payload.dest_root).toBeUndefined()
    expect(payload.non_rapid_strategy).toBeUndefined()
    expect(payload.transfer_type).toBe('copy')
  })

  it('GY-39: ReorganizeDialog 光鸭源文件仅允许同盘整理，禁用本地与其他云盘目标及软硬链', async () => {
    renderWithProviders(
      <ReorganizeDialog
        open
        onOpenChange={vi.fn()}
        items={[{ storage: 'guangya', path: '/incoming/Show.S01E01.mkv', name: 'Show.S01E01.mkv', type: 'file' }]}
      />,
    )

    const dialog = await screen.findByRole('dialog')
    const targetStorageBox = within(dialog).getByRole('combobox', { name: '目标存储' })
    fireEvent.click(targetStorageBox)
    const stListbox = await waitFor(() => {
      const el = document.getElementById(targetStorageBox.getAttribute('aria-controls') || '')
      if (!el) throw new Error('storage listbox not mounted')
      return el
    })
    expect(within(stListbox).getByRole('option', { name: /本地存储/ })).toHaveAttribute('aria-disabled', 'true')
    expect(within(stListbox).getByRole('option', { name: /115 网盘/ })).toHaveAttribute('aria-disabled', 'true')
    expect(within(stListbox).getByRole('option', { name: '光鸭云盘' })).not.toHaveAttribute('aria-disabled', 'true')
  })

  it('GY-40: FilesPage 变更过滤条件后立即剪枝 selectedPaths，批量删除不误伤隐藏的光鸭文件', async () => {
    const guangyaItems: FileItem[] = [
      { storage: 'guangya', type: 'file', name: 'MovieA.mkv', path: '/MovieA.mkv', fileid: 'gy-a', size: 1024 },
      { storage: 'guangya', type: 'file', name: 'HiddenSecretB.mkv', path: '/HiddenSecretB.mkv', fileid: 'gy-b', size: 2048 },
    ]
    apiPostMock.mockImplementation(async (path: string, payload?: { storage?: string }) => {
      if (path === 'storage/list') {
        return payload?.storage === 'guangya' ? guangyaItems : []
      }
      return { success: true }
    })

    renderWithProviders(<FilesPage />, ['/files?storage=guangya&path=%2F'])

    await screen.findByRole('button', { name: 'MovieA.mkv' })
    await screen.findByRole('button', { name: 'HiddenSecretB.mkv' })

    fireEvent.click(screen.getByRole('button', { name: /多选/ }))
    fireEvent.click(screen.getByRole('button', { name: '全选' }))
    expect(screen.getAllByText('已选 2 项').length).toBeGreaterThanOrEqual(1)

    // 过滤仅保留 MovieA.mkv，HiddenSecretB.mkv 被隐藏并自动移出选区
    const filterInput = screen.getByRole('textbox', { name: /按名称过滤/ })
    fireEvent.change(filterInput, { target: { value: 'MovieA' } })

    expect(screen.queryByRole('button', { name: 'HiddenSecretB.mkv' })).toBeNull()
    await waitFor(() => {
      expect(screen.getAllByText('已选 1 项').length).toBeGreaterThanOrEqual(1)
    })

    fireEvent.click(screen.getAllByRole('button', { name: /删除/ })[0])
    const confirmBtn = await screen.findByRole('button', { name: '移入回收站' })
    fireEvent.click(confirmBtn)

    await waitFor(() => {
      expect(apiPostMock).toHaveBeenCalledWith(
        'storage/delete',
        expect.objectContaining({ storage: 'guangya', path: '/MovieA.mkv', fileid: 'gy-a' }),
        expect.anything(),
      )
    })
    const deletedPaths = apiPostMock.mock.calls
      .filter(([url]) => url === 'storage/delete')
      .map(([, payload]) => (payload as { path?: string })?.path)
    expect(deletedPaths).toEqual(['/MovieA.mkv'])
  })

  it('GY-68: FilesPage 仅对 local 暴露原地刮削与批量刮削，光鸭文件隐藏全部刮削入口', async () => {
    const gyFile: FileItem = {
      storage: 'guangya',
      type: 'file',
      name: 'GY.Movie.2025.mkv',
      path: '/GY.Movie.2025.mkv',
      fileid: 'gy-1',
      extension: 'mkv',
      size: 1024,
    }
    const localFile: FileItem = {
      storage: 'local',
      type: 'file',
      name: 'Local.Movie.2025.mkv',
      path: '/Local.Movie.2025.mkv',
      extension: 'mkv',
      size: 1024,
    }
    apiPostMock.mockImplementation(async (path: string, payload?: { storage?: string }) => {
      if (path === 'storage/list') {
        return payload?.storage === 'guangya' ? [gyFile] : [localFile]
      }
      return { success: true }
    })

    // 1. 光鸭视图：右键与批量栏均不展示刮削
    const gyView = renderWithProviders(<FilesPage />, ['/files?storage=guangya&path=%2F'])
    await waitFor(() => {
      expect(gyView.container.querySelector('[data-file-path="/GY.Movie.2025.mkv"]')).not.toBeNull()
    })
    const gyRow = gyView.container.querySelector('[data-file-path="/GY.Movie.2025.mkv"]') as HTMLElement
    fireEvent.contextMenu(gyRow, { clientX: 120, clientY: 160 })
    expect(await screen.findByRole('menuitem', { name: '手动整理' })).toBeInTheDocument()
    expect(screen.queryByRole('menuitem', { name: '原地刮削' })).toBeNull()

    fireEvent.click(screen.getByRole('button', { name: /多选/ }))
    fireEvent.click(screen.getByRole('button', { name: '全选' }))
    expect(screen.queryByRole('button', { name: /批量刮削/ })).toBeNull()
    expect(screen.queryByRole('button', { name: /^刮削$/ })).toBeNull()

    gyView.unmount()

    // 2. 本地视图：右键与批量栏正常提供刮削入口
    const localView = renderWithProviders(<FilesPage />, ['/files?storage=local&path=%2F'])
    await waitFor(() => {
      expect(localView.container.querySelector('[data-file-path="/Local.Movie.2025.mkv"]')).not.toBeNull()
    })
    const localRow = localView.container.querySelector('[data-file-path="/Local.Movie.2025.mkv"]') as HTMLElement
    fireEvent.contextMenu(localRow, { clientX: 120, clientY: 160 })
    expect(await screen.findByRole('menuitem', { name: '原地刮削' })).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: /多选/ }))
    fireEvent.click(screen.getByRole('button', { name: '全选' }))
    expect(screen.getByRole('button', { name: /批量刮削/ })).toBeInTheDocument()
  })
})
