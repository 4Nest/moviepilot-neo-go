import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { DirectoryCard } from './SettingCards'
import {
  DIRECTORY_MONITOR_SUPPORTED_STORAGES,
  isDirectoryMonitorTrigger,
  supportsDirectoryMonitor,
  type StorageConf,
  type TransferDirectoryConf,
} from './settingsTypes'

vi.mock('@/lib/api/client', () => ({
  api: {
    get: vi.fn().mockResolvedValue(null),
    post: vi.fn().mockResolvedValue([]),
    delete: vi.fn(),
  },
  apiRequest: vi.fn(),
}))

const TEST_STORAGES: StorageConf[] = [
  { id: 'st-local', name: '本地存储', type: 'local', config: {} },
  { id: 'st-u115', name: '115 网盘', type: 'u115', config: {} },
  { id: 'st-u139', name: '中国移动云盘', type: 'u139', config: {} },
]

function renderWithProviders(ui: React.ReactElement) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter>{ui}</MemoryRouter>
    </QueryClientProvider>,
  )
}

beforeEach(() => {
  vi.clearAllMocks()
})

afterEach(() => {
  cleanup()
})

describe('Issue #296 115 云盘目录监控放行与其余网盘限制', () => {
  it('supportsDirectoryMonitor 单一真源仅放行 local 与 u115，拒绝 u139 及其他存储', () => {
    expect(Array.from(DIRECTORY_MONITOR_SUPPORTED_STORAGES).sort()).toEqual(['local', 'u115'])
    expect(supportsDirectoryMonitor('local')).toBe(true)
    expect(supportsDirectoryMonitor('u115')).toBe(true)
    expect(supportsDirectoryMonitor('115')).toBe(true)
    expect(supportsDirectoryMonitor('u139')).toBe(false)
    expect(supportsDirectoryMonitor('139yun')).toBe(false)
    expect(supportsDirectoryMonitor('openlist')).toBe(false)

    expect(isDirectoryMonitorTrigger('monitor')).toBe(true)
    expect(isDirectoryMonitorTrigger('all')).toBe(true)
    expect(isDirectoryMonitorTrigger('downloader')).toBe(false)
    expect(isDirectoryMonitorTrigger('manual')).toBe(false)
    expect(isDirectoryMonitorTrigger('')).toBe(false)
  })

  it('u115 源存储放行目录实时监控、展示增量事件辅助提示且可正常保存', async () => {
    const onSave = vi.fn().mockResolvedValue(true)
    const dir: TransferDirectoryConf = {
      name: '115 自动整理',
      storage: 'u115',
      download_path: '/待整理',
      monitor_type: 'manual',
      transfer_type: 'move',
      library_storage: 'u115',
      library_path: '/媒体库',
      strm_output_dir: '/media',
      renaming: true,
      scraping: true,
      notify: true,
    }

    renderWithProviders(
      <DirectoryCard
        directory={dir}
        index={0}
        storages={TEST_STORAGES}
        defaultExpanded
        onSave={onSave}
        onDelete={vi.fn()}
      />,
    )

    const triggerSelect = screen.getByRole('combobox', { name: '自动整理触发' })
    fireEvent.click(triggerSelect)
    const listId = triggerSelect.getAttribute('aria-controls') || ''
    const listbox = await waitFor(() => {
      const el = document.getElementById(listId)
      if (!el) throw new Error('monitor listbox not mounted')
      return el
    })
    const monitorOption = within(listbox).getByRole('option', { name: /目录实时监控/ })
    expect(monitorOption).not.toHaveAttribute('aria-disabled', 'true')
    fireEvent.click(monitorOption)

    expect(screen.getByText(/复用 115 增量事件（LifeEvent）自动触发云端整理/)).toBeInTheDocument()

    const saveBtn = screen.getByRole('button', { name: /保存目录/ })
    expect(saveBtn).not.toBeDisabled()
    fireEvent.click(saveBtn)

    await waitFor(() => {
      expect(onSave).toHaveBeenCalledTimes(1)
    })
    expect(onSave.mock.calls[0][0]).toMatchObject({
      storage: 'u115',
      monitor_type: 'monitor',
    })
  })

  it('u139 源存储明确禁用目录实时监控选项并展示支持范围说明', async () => {
    const dir: TransferDirectoryConf = {
      name: '139 目录',
      storage: 'u139',
      download_path: '/待整理',
      monitor_type: 'manual',
      transfer_type: 'move',
      library_storage: 'u139',
      library_path: '/媒体库',
    }

    renderWithProviders(
      <DirectoryCard
        directory={dir}
        index={0}
        storages={TEST_STORAGES}
        defaultExpanded
        onSave={vi.fn().mockResolvedValue(true)}
        onDelete={vi.fn()}
      />,
    )

    expect(screen.getByText(/仅本地存储与 115 云盘支持目录监控/)).toBeInTheDocument()

    const triggerSelect = screen.getByRole('combobox', { name: '自动整理触发' })
    fireEvent.click(triggerSelect)
    const listId = triggerSelect.getAttribute('aria-controls') || ''
    const listbox = await waitFor(() => {
      const el = document.getElementById(listId)
      if (!el) throw new Error('u139 listbox not mounted')
      return el
    })

    const monitorOption = within(listbox).getByRole('option', { name: /目录实时监控/ })
    expect(monitorOption).toHaveAttribute('aria-disabled', 'true')
    expect(within(listbox).getByText('仅本地存储与 115 云盘支持目录监控')).toBeInTheDocument()
  })

  it('历史保存的 u139 + monitor 配置展示明确告警、拦截保存并支持一键收口为仅手动整理', async () => {
    const onSave = vi.fn().mockResolvedValue(true)
    const legacyInvalidDir: TransferDirectoryConf = {
      name: '历史 139 监控规则',
      storage: 'u139',
      download_path: '/待整理',
      monitor_type: 'monitor',
      transfer_type: 'move',
      library_storage: 'u139',
      library_path: '/媒体库',
    }

    renderWithProviders(
      <DirectoryCard
        directory={legacyInvalidDir}
        index={0}
        storages={TEST_STORAGES}
        defaultExpanded
        onSave={onSave}
        onDelete={vi.fn()}
      />,
    )

    // 折叠区徽标与展开警告横幅同时给出清晰提示
    expect(screen.getByText('目录监控暂不支持')).toBeInTheDocument()
    const alert = screen.getByRole('alert')
    expect(alert).toHaveTextContent(/仅本地存储与 115 云盘支持目录监控/)

    // 历史非法组合未收口前禁止保存
    const saveBtn = screen.getByRole('button', { name: /保存目录/ })
    expect(saveBtn).toBeDisabled()
    fireEvent.click(saveBtn)
    expect(onSave).not.toHaveBeenCalled()

    // 一键改选「仅手动整理」后恢复可保存并正常落盘
    fireEvent.click(screen.getByRole('button', { name: '改为仅手动整理' }))
    expect(saveBtn).not.toBeDisabled()
    fireEvent.click(saveBtn)

    await waitFor(() => {
      expect(onSave).toHaveBeenCalledTimes(1)
    })
    expect(onSave.mock.calls[0][0]).toMatchObject({
      storage: 'u139',
      monitor_type: 'manual',
    })
  })
})
