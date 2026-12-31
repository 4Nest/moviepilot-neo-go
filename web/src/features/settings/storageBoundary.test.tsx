import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import type { FileItem } from '@/lib/api/types'
import {
  CLOUD_STORAGE_TYPES,
  LOCAL_STORAGE_TYPES,
  SUPPORTED_STORAGE_TYPES,
  createDefaultStorage,
  isCloudStorageType,
  isSupportedStorageType,
  normalizeSupportedStorageType,
} from './settingsTypes'

const apiGetMock = vi.fn()
const apiPostMock = vi.fn()

vi.mock('@/lib/api/client', () => ({
  api: {
    get: (...args: unknown[]) => apiGetMock(...args),
    post: (...args: unknown[]) => apiPostMock(...args),
    delete: vi.fn(),
  },
  apiRequest: vi.fn(),
}))

import { StorageCard } from './SettingCards'
import { StorageModal } from './SettingModals'
import FilesPage from '@/features/files/FilesPage'
import { StoragePathPickerDialog } from '@/features/files/StoragePathPickerDialog'
import { ReorganizeDialog } from '@/features/files/ReorganizeDialog'

function renderWithProviders(ui: React.ReactElement, initialEntries: string[] = ['/']) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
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
            { type: 'openlist', name: '旧版 OpenList' },
            { type: 'smb', name: '旧版 SMB' },
          ],
        },
      }
    }
    if (path === 'system/setting/Directories') return { data: { value: [] } }
    if (path.startsWith('user/config/')) return {}
    if (path.startsWith('storage/usage/')) return { configured: false }
    if (path.startsWith('media/groups/')) return []
    if (path === 'transfer/name') return { success: true, data: { name: '' } }
    return null
  })
  apiPostMock.mockImplementation(async (path: string) => {
    if (path === 'storage/list') {
      return [{ storage: 'local', type: 'dir', name: 'Movies', path: '/Movies' } satisfies FileItem]
    }
    return { success: true }
  })
})

afterEach(() => {
  cleanup()
})

describe('Issue #285 存储边界收口与 V2 迁移遗留兜底', () => {
  it('settingsTypes 单一真源仅放行 local / u115 / u139 / guangya / gdrive（云盘仅 u115 / u139 / guangya / gdrive，本地仅 local）', () => {
    expect(Array.from(SUPPORTED_STORAGE_TYPES).sort()).toEqual(['gdrive', 'guangya', 'local', 'u115', 'u139'])
    expect(Array.from(CLOUD_STORAGE_TYPES).sort()).toEqual(['gdrive', 'guangya', 'u115', 'u139'])
    expect(Array.from(LOCAL_STORAGE_TYPES)).toEqual(['local'])

    expect(isSupportedStorageType('local')).toBe(true)
    expect(isSupportedStorageType('u115')).toBe(true)
    expect(isSupportedStorageType('115')).toBe(true)
    expect(isSupportedStorageType('u139')).toBe(true)
    expect(isSupportedStorageType('139yun')).toBe(true)
    expect(isSupportedStorageType('guangya')).toBe(true)
    expect(isSupportedStorageType('guangyapan')).toBe(true)
    expect(isSupportedStorageType('gdrive')).toBe(true)
    expect(isSupportedStorageType('googledrive')).toBe(true)
    expect(normalizeSupportedStorageType('139')).toBe('u139')
    expect(normalizeSupportedStorageType('guangyapan')).toBe('guangya')
    expect(normalizeSupportedStorageType('googledrive')).toBe('gdrive')

    for (const legacy of ['openlist', 'alist', 'alipan', 'rclone', 'smb']) {
      expect(isSupportedStorageType(legacy)).toBe(false)
      expect(isCloudStorageType(legacy)).toBe(false)
    }
    expect(isCloudStorageType('u115')).toBe(true)
    expect(isCloudStorageType('u139')).toBe(true)
    expect(isCloudStorageType('guangya')).toBe(true)
    expect(isCloudStorageType('gdrive')).toBe(true)
    expect(isCloudStorageType('local')).toBe(false)
  })

  it('StorageModal 新建云盘与本地弹窗仅暴露受支持存储选项，不含 openlist / alist / alipan / rclone / smb', async () => {
    const onSave = vi.fn()
    renderWithProviders(
      <StorageModal
        open={true}
        isNew={true}
        storageScope="cloud"
        initial={createDefaultStorage('u115', 1)}
        onOpenChange={vi.fn()}
        onSave={onSave}
      />,
    )

    const typeTrigger = await screen.findByRole('combobox', { name: '存储类型' })
    fireEvent.click(typeTrigger)
    const cloudListId = typeTrigger.getAttribute('aria-controls') || ''
    const listbox = await waitFor(() => {
      const el = document.getElementById(cloudListId)
      if (!el) throw new Error('cloud listbox not mounted')
      return el
    })
    expect(within(listbox).getByRole('option', { name: '115 网盘' })).toBeInTheDocument()
    expect(within(listbox).getByRole('option', { name: '中国移动云盘' })).toBeInTheDocument()
    expect(within(listbox).getByRole('option', { name: '光鸭云盘' })).toBeInTheDocument()
    expect(within(listbox).getByRole('option', { name: 'Google Drive' })).toBeInTheDocument()
    for (const removed of ['OpenList', 'Alist / WebDAV', '阿里云盘', 'Rclone', 'SMB / NAS', '本地存储']) {
      expect(within(listbox).queryByRole('option', { name: removed })).toBeNull()
    }

    cleanup()
    renderWithProviders(
      <StorageModal
        open={true}
        isNew={true}
        storageScope="local"
        initial={createDefaultStorage('local', 1)}
        onOpenChange={vi.fn()}
        onSave={onSave}
      />,
    )
    const localTrigger = await screen.findByRole('combobox', { name: '存储类型' })
    fireEvent.click(localTrigger)
    const localListId = localTrigger.getAttribute('aria-controls') || ''
    const localListbox = await waitFor(() => {
      const el = document.getElementById(localListId)
      if (!el) throw new Error('local listbox not mounted')
      return el
    })
    expect(within(localListbox).getByRole('option', { name: '本地存储' })).toBeInTheDocument()
    expect(within(localListbox).queryByRole('option', { name: 'SMB / NAS' })).toBeNull()
  })

  it('StorageCard 与 StorageModal 对 V2 迁移遗留 openlist 展示标记、保留删除入口并只读禁用保存', async () => {
    const onDelete = vi.fn()
    const onSave = vi.fn()
    const legacyItem = {
      id: 'legacy_ol',
      name: '旧版 OpenList',
      type: 'openlist' as const,
      config: { host: 'http://example.invalid:5244' },
    }

    renderWithProviders(<StorageCard storage={legacyItem} onEdit={vi.fn()} onDelete={onDelete} />)
    expect(screen.getByText('暂不支持（迁移遗留）')).toBeInTheDocument()
    const delBtn = screen.getByRole('button', { name: '删除存储' })
    fireEvent.click(delBtn)
    expect(onDelete).toHaveBeenCalledTimes(1)

    cleanup()
    renderWithProviders(
      <StorageModal
        open={true}
        isNew={false}
        storageScope="local"
        initial={legacyItem}
        onOpenChange={vi.fn()}
        onSave={onSave}
      />,
    )

    expect(await screen.findByText('暂不支持（迁移遗留）')).toBeInTheDocument()
    const saveBtn = screen.getByRole('button', { name: /保存存储/ })
    expect(saveBtn).toBeDisabled()
    fireEvent.click(saveBtn)
    expect(onSave).not.toHaveBeenCalled()
  })

  it('FilesPage 切换到或直达遗留 openlist 存储时前端短路拦截，零 POST storage/list 请求并展示清理引导', async () => {
    renderWithProviders(<FilesPage />, ['/files?storage=openlist'])

    expect(await screen.findByText('该存储类型暂不支持（迁移遗留）')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /前往设置清理/ })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '切回本地存储' })).toBeInTheDocument()

    const openlistCalls = apiPostMock.mock.calls.filter(
      ([endpoint, payload]) => endpoint === 'storage/list' && (payload as { storage?: string })?.storage === 'openlist',
    )
    expect(openlistCalls).toHaveLength(0)

    // 一键切回本地存储后应恢复正常拉取 local 目录
    fireEvent.click(screen.getByRole('button', { name: '切回本地存储' }))
    await waitFor(() => {
      expect(
        apiPostMock.mock.calls.some(
          ([endpoint, payload]) => endpoint === 'storage/list' && (payload as { storage?: string })?.storage === 'local',
        ),
      ).toBe(true)
    })
  })

  it('StoragePathPickerDialog 面对初始 openlist 遗留存储零请求短路提示，且可选下拉过滤遗留项', async () => {
    const onSelect = vi.fn()
    renderWithProviders(
      <StoragePathPickerDialog
        open={true}
        onOpenChange={vi.fn()}
        storage="openlist"
        storageOptions={[
          { value: 'local', label: '本地存储' },
          { value: 'u115', label: '115 网盘' },
          { value: 'openlist', label: '旧版 OpenList' },
          { value: 'smb', label: '旧版 SMB' },
        ]}
        onSelect={onSelect}
      />,
    )

    expect(await screen.findByText('该存储暂不支持目录浏览（迁移遗留）')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /选择此目录/ })).toBeDisabled()
    expect(apiPostMock.mock.calls.filter(([ep]) => ep === 'storage/list')).toHaveLength(0)

    // 一键切换至受支持存储后恢复请求 local
    fireEvent.click(screen.getByRole('button', { name: /切换到本地存储/ }))
    await waitFor(() => {
      expect(
        apiPostMock.mock.calls.some(
          ([ep, payload]) => ep === 'storage/list' && (payload as { storage?: string })?.storage === 'local',
        ),
      ).toBe(true)
    })
  })

  it('ReorganizeDialog 传输方式移除 rclone_copy / rclone_move 且目标存储过滤遗留项', async () => {
    renderWithProviders(
      <ReorganizeDialog
        open={true}
        onOpenChange={vi.fn()}
        items={[{ storage: 'local', path: '/downloads/Demo.2024.mkv', name: 'Demo.2024.mkv', type: 'file' }]}
      />,
    )

    const dialog = await screen.findByRole('dialog')
    const transferSelect = within(dialog).getByRole('combobox', { name: '整理方式' })
    fireEvent.click(transferSelect)
    const modeListId = transferSelect.getAttribute('aria-controls') || ''
    const modeListbox = await waitFor(() => {
      const el = document.getElementById(modeListId)
      if (!el) throw new Error('mode listbox not mounted')
      return el
    })
    expect(within(modeListbox).getByRole('option', { name: '硬链接' })).toBeInTheDocument()
    expect(within(modeListbox).queryByRole('option', { name: 'Rclone 复制' })).toBeNull()
    expect(within(modeListbox).queryByRole('option', { name: 'Rclone 移动' })).toBeNull()
    fireEvent.click(transferSelect)

    const storageSelect = within(dialog).getByRole('combobox', { name: '目标存储' })
    fireEvent.click(storageSelect)
    const storageListId = storageSelect.getAttribute('aria-controls') || ''
    const storageListbox = await waitFor(() => {
      const el = document.getElementById(storageListId)
      if (!el) throw new Error('storage listbox not mounted')
      return el
    })
    expect(within(storageListbox).getByRole('option', { name: '本地存储' })).toBeInTheDocument()
    expect(within(storageListbox).getByRole('option', { name: '115 网盘' })).toBeInTheDocument()
    expect(within(storageListbox).queryByRole('option', { name: '旧版 OpenList' })).toBeNull()
    expect(within(storageListbox).queryByRole('option', { name: '旧版 SMB' })).toBeNull()
  })
})
