import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { DirectoryCard } from './SettingCards'
import type { StorageConf, TransferDirectoryConf } from './settingsTypes'

vi.mock('@/lib/api/client', () => ({
  api: {
    get: vi.fn().mockResolvedValue(null),
    post: vi.fn().mockResolvedValue([]),
    delete: vi.fn(),
  },
  apiRequest: vi.fn(),
}))

const STORAGES: StorageConf[] = [
  { id: 'st-local', name: '本地存储', type: 'local', config: {} },
  { id: 'st-gdrive', name: 'Google Drive', type: 'gdrive', config: {} },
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

describe('云盘目录规则「联动生成 STRM」开关', () => {
  it('Google Drive 目标存储支持关闭联动生成 STRM、收起 STRM 输出目录并保存 generate_strm=false', async () => {
    const onSave = vi.fn().mockResolvedValue(true)
    const dir: TransferDirectoryConf = {
      name: 'GD 番剧备份',
      storage: 'local',
      download_path: '/downloads/anime',
      monitor_type: 'downloader',
      transfer_type: 'copy',
      library_storage: 'gdrive',
      library_path: '/Aniup',
      strm_output_dir: '/media/strm',
      renaming: true,
      scraping: true,
    }

    renderWithProviders(
      <DirectoryCard
        directory={dir}
        index={0}
        storages={STORAGES}
        defaultExpanded
        onSave={onSave}
        onDelete={vi.fn()}
      />,
    )

    // 默认开启联动生成 STRM 且展示 STRM 输出目录输入
    const strmSwitch = screen.getByRole('switch', { name: '联动生成 STRM' })
    expect(strmSwitch).toHaveAttribute('aria-checked', 'true')
    expect(screen.getByLabelText('联动 STRM 输出目录')).toBeInTheDocument()

    // 关闭后收起输出目录输入框并在概览行展示「不生成 STRM」标签
    fireEvent.click(strmSwitch)
    expect(strmSwitch).toHaveAttribute('aria-checked', 'false')
    expect(screen.queryByLabelText('联动 STRM 输出目录')).not.toBeInTheDocument()
    expect(screen.getByText('不生成 STRM')).toBeInTheDocument()

    // 保存时提交 generate_strm: false
    fireEvent.click(screen.getByRole('button', { name: '保存目录' }))
    await waitFor(() => {
      expect(onSave).toHaveBeenCalledTimes(1)
    })
    expect(onSave.mock.calls[0][0]).toMatchObject({
      library_storage: 'gdrive',
      generate_strm: false,
    })
  })

  it('本地目标存储不展示「联动生成 STRM」开关', () => {
    const dir: TransferDirectoryConf = {
      name: '本地媒体库',
      storage: 'local',
      download_path: '/downloads',
      monitor_type: 'downloader',
      transfer_type: 'link',
      library_storage: 'local',
      library_path: '/media',
    }

    renderWithProviders(
      <DirectoryCard
        directory={dir}
        index={0}
        storages={STORAGES}
        defaultExpanded
        onSave={vi.fn().mockResolvedValue(true)}
        onDelete={vi.fn()}
      />,
    )

    expect(screen.queryByRole('switch', { name: '联动生成 STRM' })).not.toBeInTheDocument()
  })
})
