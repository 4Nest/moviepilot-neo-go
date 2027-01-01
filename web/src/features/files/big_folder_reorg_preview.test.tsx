import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { ReorganizeDialog } from './ReorganizeDialog'
import { api } from '@/lib/api/client'

vi.mock('@/lib/api/client', () => ({
  api: {
    get: vi.fn(),
    post: vi.fn(),
    delete: vi.fn(),
  },
  apiRequest: vi.fn(),
}))

function renderDialog(ui: React.ReactElement) {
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

describe('ReorganizeDialog 大文件夹实时预览抽样与防开关错覆写', () => {
  it('选中普通文件夹时请求 transfer/name 透传 expand_dir=true，并在展开首个样本后展示样本路径与同步目录开关', async () => {
    const getCalls: Array<{ url: string; params?: Record<string, unknown> }> = []
    vi.mocked(api.get).mockImplementation(async (url: string, params?: Record<string, unknown>) => {
      getCalls.push({ url, params })
      if (url === 'system/public/Storages') {
        return {
          success: true,
          data: {
            value: [
              { id: 's1', name: '本地存储', type: 'local', config: {} },
              { id: 's2', name: '115 网盘', type: 'u115', config: {} },
            ],
          },
        }
      }
      if (url === 'system/setting/Directories') {
        return { success: true, data: { value: [] } }
      }
      if (url === 'transfer/name') {
        return {
          success: true,
          data: {
            filename: '/volume4/PT-4/Link/Tv/国产剧/淬火年代 (2025)/Season 1/淬火年代 - S01E17.mkv',
            name: '电视剧/国产剧/淬火年代 (2025)/Season 01/淬火年代 - S01E17.mkv',
            category: '国产剧',
            dest_root: '/Link/NeoMedia',
            dest_storage: 'u115',
            library_type_folder: true,
            library_category_folder: true,
            generate_strm: false,
            is_dir: false,
            expanded_from_dir: true,
            sample_source: '/volume4/PT-4/Link/Tv/国产剧/淬火年代 (2025)/Season 1/淬火年代 - S01E17.mkv',
            media: { title: '淬火年代', year: '2025', type: '电视剧', category: '国产剧' },
            parsed: { title: '淬火年代', season_episode: 'S01E17' },
          },
        }
      }
      return { success: true, data: {} }
    })

    renderDialog(
      <ReorganizeDialog
        open
        onOpenChange={vi.fn()}
        items={[
          {
            storage: 'local',
            path: '/volume4/PT-4/Link/Tv/国产剧',
            name: '国产剧',
            type: 'dir',
          },
        ]}
      />,
    )

    await waitFor(() => {
      expect(getCalls.some(c => c.url === 'transfer/name' && c.params?.expand_dir === true)).toBe(true)
    })

    expect(await screen.findByText('源文件（目录首个样本）')).toBeInTheDocument()
    expect(screen.getAllByText('淬火年代 - S01E17.mkv').length).toBe(2)
    expect(screen.getByTestId('reorganize-target-filename')).toHaveTextContent('淬火年代 - S01E17.mkv')
  })
})
