import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { api } from '@/lib/api/client'
import type { FileItem } from '@/lib/api/types'
import { StoragePathPickerDialog } from './StoragePathPickerDialog'

function makeDirs(parentPath: string, count: number, prefix = 'dir'): FileItem[] {
  const base = parentPath === '/' ? '' : parentPath
  const items: FileItem[] = []
  for (let i = 1; i <= count; i++) {
    const label = `${prefix}-${String(i).padStart(4, '0')}`
    items.push({
      storage: 'local',
      type: 'dir',
      name: label,
      path: `${base}/${label}`,
      fileid: `${base}/${label}`,
    })
  }
  return items
}

function renderPicker(props?: Partial<React.ComponentProps<typeof StoragePathPickerDialog>>) {
  const qc = new QueryClient({
    defaultOptions: {
      queries: { retry: false, gcTime: 0 },
    },
  })
  const onSelect = props?.onSelect ?? vi.fn()
  const onOpenChange = props?.onOpenChange ?? vi.fn()
  const view = render(
    <QueryClientProvider client={qc}>
      <StoragePathPickerDialog
        open={true}
        onOpenChange={onOpenChange}
        storage="local"
        initialPath="/"
        storageOptions={[
          { value: 'local', label: '本地存储' },
          { value: 'u115', label: '115 网盘' },
        ]}
        onSelect={onSelect}
        {...props}
      />
    </QueryClientProvider>,
  )
  return { ...view, qc, onSelect, onOpenChange }
}

describe('StoragePathPickerDialog 虚拟化目录列表与交互回归', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
  })

  it('1,500 个子目录仅挂载可见窗口与缓冲行，滚动后动态切换渲染窗口', async () => {
    const rootDirs = makeDirs('/', 1500)
    vi.spyOn(api, 'post').mockResolvedValue(rootDirs as never)

    renderPicker()

    const list = await screen.findByRole('list', { name: '子文件夹列表' })
    const initialRows = within(list).getAllByRole('listitem')
    // 1,500 项下仅挂载视口 + overscan 缓冲，远小于总数
    expect(initialRows.length).toBeGreaterThan(5)
    expect(initialRows.length).toBeLessThan(40)
    expect(screen.getByText('1500 个文件夹')).toBeInTheDocument()
    // 总滚动高度：1500 * 36 + 1499 * 2 = 56998px
    expect(list.style.height).toBe('56998px')
    expect(screen.getByRole('button', { name: '选择目录 dir-0001' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '选择目录 dir-0501' })).not.toBeInTheDocument()

    // 滚动到第 500 项附近（约 500 * 38 = 19000px）
    const viewport = list.closest('.ui-sac__viewport') as HTMLElement
    expect(viewport).toBeTruthy()
    viewport.scrollTop = 19000
    fireEvent.scroll(viewport)

    await waitFor(() => {
      expect(screen.getByRole('button', { name: '选择目录 dir-0501' })).toBeInTheDocument()
    })
    expect(screen.queryByRole('button', { name: '选择目录 dir-0001' })).not.toBeInTheDocument()
    expect(within(list).getAllByRole('listitem').length).toBeLessThan(40)
  })

  it('本地搜索筛选重置滚动位置且避免留白，单击选中正确高亮', async () => {
    const rootDirs = makeDirs('/', 1200)
    vi.spyOn(api, 'post').mockResolvedValue(rootDirs as never)

    renderPicker()

    const list = await screen.findByRole('list', { name: '子文件夹列表' })
    const viewport = list.closest('.ui-sac__viewport') as HTMLElement
    viewport.scrollTop = 15200
    fireEvent.scroll(viewport)

    await waitFor(() => {
      expect(screen.getByRole('button', { name: '选择目录 dir-0401' })).toBeInTheDocument()
    })

    // 筛选仅匹配少量结果时重置 scrollTop，结果立即可见
    const searchInput = screen.getByPlaceholderText('筛选当前目录子文件夹...')
    fireEvent.change(searchInput, { target: { value: 'dir-1188' } })

    await waitFor(() => {
      expect(within(list).getAllByRole('listitem')).toHaveLength(1)
    })
    expect(viewport.scrollTop).toBe(0)
    const matchedBtn = screen.getByRole('button', { name: '选择目录 dir-1188' })
    expect(matchedBtn).toBeInTheDocument()

    // 单击选中行高亮并更新目标路径
    fireEvent.click(matchedBtn)
    expect(matchedBtn).toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByText('/dir-1188')).toBeInTheDocument()
  })

  it('双击进入子目录重置滚动位置，返回上一级自动恢复原滚动位置', async () => {
    const rootDirs = makeDirs('/', 1000)
    const childDirs = makeDirs('/dir-0301', 120, 'sub')

    vi.spyOn(api, 'post').mockImplementation(async (_url, payload) => {
      const req = payload as { path?: string }
      if (req?.path === '/dir-0301') return childDirs as never
      return rootDirs as never
    })

    renderPicker()

    const list = await screen.findByRole('list', { name: '子文件夹列表' })
    const viewport = list.closest('.ui-sac__viewport') as HTMLElement

    // 滚动到第 300 项附近（300 * 38 = 11400）
    viewport.scrollTop = 11400
    fireEvent.scroll(viewport)

    const targetRowBtn = await screen.findByRole('button', { name: '选择目录 dir-0301' })
    fireEvent.doubleClick(targetRowBtn)

    // 进入子目录后展示子目录项且滚动位置重置为 0
    await waitFor(() => {
      expect(screen.getByRole('button', { name: '选择目录 sub-0001' })).toBeInTheDocument()
    })
    expect(viewport.scrollTop).toBe(0)

    // 返回上一级目录，恢复进入前保存的滚动位置 11400 并挂载原视口项
    fireEvent.click(screen.getByRole('button', { name: '返回上一级' }))
    await waitFor(() => {
      expect(screen.getByRole('button', { name: '选择目录 dir-0301' })).toBeInTheDocument()
    })
    expect(viewport.scrollTop).toBe(11400)
  })

  it('键盘方向键/Home/End 跨虚拟窗口导航并保持焦点行不被虚拟化卸载丢失', async () => {
    const rootDirs = makeDirs('/', 1000)
    vi.spyOn(api, 'post').mockResolvedValue(rootDirs as never)

    renderPicker()

    const list = await screen.findByRole('list', { name: '子文件夹列表' })
    const viewport = list.closest('.ui-sac__viewport') as HTMLElement

    const firstBtn = await screen.findByRole('button', { name: '选择目录 dir-0001' })
    act(() => {
      firstBtn.focus()
    })
    expect(document.activeElement).toBe(firstBtn)

    // ArrowDown 移至第二项
    fireEvent.keyDown(firstBtn, { key: 'ArrowDown' })
    await waitFor(() => {
      expect(document.activeElement).toBe(screen.getByRole('button', { name: '选择目录 dir-0002' }))
    })

    // End 跨窗口直接滚动并聚焦最后一项 dir-1000
    fireEvent.keyDown(document.activeElement as HTMLElement, { key: 'End' })
    await waitFor(() => {
      expect(document.activeElement).toBe(screen.getByRole('button', { name: '选择目录 dir-1000' }))
    })
    expect(viewport.scrollTop).toBeGreaterThan(30000)

    // 焦点仍在 dir-1000 时，滚回顶部，焦点项应被保留在 DOM 中且不丢焦点
    const focusedLastBtn = document.activeElement as HTMLElement
    viewport.scrollTop = 0
    fireEvent.scroll(viewport)
    await waitFor(() => {
      expect(screen.getByRole('button', { name: '选择目录 dir-0001' })).toBeInTheDocument()
    })
    expect(document.activeElement).toBe(focusedLastBtn)
    expect(focusedLastBtn.isConnected).toBe(true)
  })
})
