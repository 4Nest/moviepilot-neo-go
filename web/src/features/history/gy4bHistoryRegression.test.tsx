import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import HistoryPage from './HistoryPage'
import { api } from '@/lib/api/client'

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
})

beforeEach(() => {
  vi.restoreAllMocks()
})

describe('GY-4B HistoryPage 筛选与翻页选区清理正向回归', () => {
  it('GY-40: 切换状态筛选后立即清空 selectedIds，批量删除仅删除当前可见失败记录而不误删光鸭成功记录', async () => {
    const allRecords = [
      {
        id: 501,
        title: '光鸭成功入库片',
        type: '电影',
        src: '/downloads/GuangyaSuccess.mkv',
        src_storage: 'local',
        dest: '/Movies/GuangyaSuccess (2025)/GuangyaSuccess.mkv',
        dest_storage: 'guangya',
        cloud_path: '/Movies/GuangyaSuccess (2025)/GuangyaSuccess.mkv',
        mode: 'upload_guangya',
        status: true,
        date: '2026-12-28 12:00:00',
      },
      {
        id: 502,
        title: '失败待删片',
        type: '电影',
        src: '/downloads/FailedItem.mkv',
        src_storage: 'local',
        dest: '/Movies/FailedItem.mkv',
        dest_storage: 'guangya',
        mode: 'upload_guangya',
        status: false,
        errmsg: '测试失败',
        date: '2026-12-28 11:00:00',
      },
    ]

    vi.spyOn(api, 'get').mockImplementation((url: string, params?: Record<string, unknown>) => {
      if (url === 'transfer/queue') return Promise.resolve([]) as never
      if (url === 'history/transfer') {
        const st = params?.status
        const list =
          st === 'true'
            ? allRecords.filter(r => r.status)
            : st === 'false'
              ? allRecords.filter(r => !r.status)
              : allRecords
        return Promise.resolve({ data: { list, total: list.length } }) as never
      }
      return Promise.resolve([]) as never
    })
    const deleteSpy = vi.spyOn(api, 'delete').mockResolvedValue({ success: true } as never)

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <HistoryPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    // 1. 勾选成功入库光鸭的记录 #501
    const successCheckbox = await screen.findByRole('checkbox', { name: /选择 光鸭成功入库片/ })
    fireEvent.click(successCheckbox)
    const batchBar = await screen.findByTestId('history-floating-batch-bar')
    expect(within(batchBar).getByText('已选 1 项')).toBeInTheDocument()

    // 2. 切换状态筛选为「失败」后，选区立即清空（浮动批量栏消失）
    const statusFilterGroup = screen.getByRole('radiogroup', { name: '按状态筛选' })
    fireEvent.click(within(statusFilterGroup).getByRole('radio', { name: '失败' }))
    await waitFor(() => {
      expect(screen.queryByText('光鸭成功入库片')).toBeNull()
      expect(screen.queryByTestId('history-floating-batch-bar')).toBeNull()
    })

    // 3. 勾选当前可见的失败记录 #502 并确认删除（勾选同时删除媒体库文件）
    const failCheckbox = await screen.findByRole('checkbox', { name: /选择 失败待删片/ })
    fireEvent.click(failCheckbox)
    const batchBarAfter = await screen.findByTestId('history-floating-batch-bar')
    expect(within(batchBarAfter).getByText('已选 1 项')).toBeInTheDocument()

    fireEvent.click(within(batchBarAfter).getByRole('button', { name: /删除/ }))
    const deleteDialog = await screen.findByRole('dialog')
    fireEvent.click(within(deleteDialog).getByRole('switch', { name: '同时删除媒体库文件' }))
    fireEvent.click(within(deleteDialog).getByRole('button', { name: /删除记录与媒体库文件/ }))

    await waitFor(() => {
      expect(deleteSpy).toHaveBeenCalledTimes(1)
    })
    expect(deleteSpy).toHaveBeenCalledWith(
      'history/transfer',
      expect.objectContaining({
        params: expect.objectContaining({ id: 502, deletedest: true }),
      }),
    )
    expect(deleteSpy).not.toHaveBeenCalledWith(
      'history/transfer',
      expect.objectContaining({
        params: expect.objectContaining({ id: 501 }),
      }),
    )
  })
})
