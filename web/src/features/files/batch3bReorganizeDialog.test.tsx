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

describe('Batch 3B ReorganizeDialog 契约回归（from_history / 非 TMDB 源 / scrape / min_filesize / episode_format）', () => {
  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
  })

  it('切换「从历史记录读取」开关会触发带 from_history=true 的实时预览并透传至 transfer/manual', async () => {
    const getCalls: Array<{ url: string; params?: Record<string, unknown> }> = []
    const postCalls: Array<{ url: string; payload: Record<string, unknown> }> = []

    vi.spyOn(api, 'get').mockImplementation((async (url: string, params?: Record<string, unknown>) => {
      getCalls.push({ url, params })
      if (url === 'transfer/name') {
        const fromHist = params?.from_history === 'true'
        return {
          success: true,
          data: {
            name: fromHist
              ? 'History Show (2024)/Season 03/History Show - S03E05.mkv'
              : 'Demo (2024)/Demo (2024).mkv',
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
          items={[{ storage: 'local', path: '/downloads/Demo.2024.mkv', name: 'Demo.2024.mkv', type: 'file' }]}
        />
      </QueryClientProvider>,
    )

    // 初始预览不应携带 from_history=true
    await waitFor(() =>
      expect(getCalls.some(c => c.url === 'transfer/name' && c.params?.from_history === undefined)).toBe(true),
    )

    // 开启「从历史记录读取」开关后，防抖触发 transfer/name 并透传 from_history='true'
    const labelNode = screen.getByText('从历史记录读取')
    const switchEl = labelNode.parentElement?.querySelector('[role="switch"]') as HTMLElement | null
    expect(switchEl).toBeTruthy()
    fireEvent.click(switchEl!)

    await waitFor(() =>
      expect(getCalls.some(c => c.url === 'transfer/name' && c.params?.from_history === 'true')).toBe(true),
    )
    expect(await screen.findByText('History Show - S03E05.mkv')).toBeInTheDocument()

    // 点击「执行整理」应发送 from_history: true
    const submitBtn = await screen.findByRole('button', { name: '执行整理' })
    fireEvent.click(submitBtn)
    await waitFor(() => expect(postCalls.filter(p => p.url === 'transfer/manual')).toHaveLength(1))
    expect(postCalls[0].payload.from_history).toBe(true)
  })

  it('非 TMDB 数据源（豆瓣）与高级参数（scrape/min_filesize/episode_format）在预览与提交中完整透传', async () => {
    const getCalls: Array<{ url: string; params?: Record<string, unknown> }> = []
    const postCalls: Array<{ url: string; payload: Record<string, unknown> }> = []

    vi.spyOn(api, 'get').mockImplementation((async (url: string, params?: Record<string, unknown>) => {
      getCalls.push({ url, params })
      if (url === 'transfer/name') {
        return { success: true, data: { name: '豆瓣片名 (2023)/Season 01/豆瓣片名 - S01E07.mkv', parsed: {}, media: {} } }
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
          items={[{ storage: 'local', path: '/downloads/Anime.[07].mkv', name: 'Anime.[07].mkv', type: 'file' }]}
        />
      </QueryClientProvider>,
    )

    // 切换识别数据源为豆瓣
    const sourceSelect = screen.getByLabelText('识别数据源')
    fireEvent.click(sourceSelect)
    const doubanOpt = await screen.findByRole('option', { name: /豆瓣/ })
    fireEvent.click(doubanOpt)

    // 输入豆瓣 ID
    const idInput = screen.getByPlaceholderText(/豆瓣/)
    fireEvent.change(idInput, { target: { value: '36210581' } })

    // 关闭「整理后自动刮削」
    const scrapeLabel = screen.getByText('整理后自动刮削')
    const scrapeSwitch = scrapeLabel.parentElement?.querySelector('[role="switch"]') as HTMLElement | null
    expect(scrapeSwitch).toBeTruthy()
    fireEvent.click(scrapeSwitch!)

    // 展开高级参数并填入 episode_format 和 min_filesize
    fireEvent.click(screen.getByRole('button', { name: /高级参数/ }))
    const epFmtInput = screen.getByLabelText('集数格式')
    fireEvent.change(epFmtInput, { target: { value: '[{ep}]' } })
    const minSizeInput = screen.getByLabelText('最小文件体积 (MB)')
    fireEvent.change(minSizeInput, { target: { value: '50' } })

    // 实时预览应透传 media_source=douban, media_id=36210581, episode_format=[{ep}]
    await waitFor(() =>
      expect(
        getCalls.some(
          c =>
            c.url === 'transfer/name' &&
            c.params?.media_source === 'douban' &&
            c.params?.media_id === '36210581' &&
            c.params?.episode_format === '[{ep}]',
        ),
      ).toBe(true),
    )

    // 提交执行应同时携带 media_source/media_id/doubanid、scrape=false、min_filesize=50、episode_format='[{ep}]' 且不含 tmdbid
    fireEvent.click(screen.getByRole('button', { name: '执行整理' }))
    await waitFor(() => expect(postCalls.filter(p => p.url === 'transfer/manual')).toHaveLength(1))
    const payload = postCalls[0].payload
    expect(payload.media_source).toBe('douban')
    expect(payload.media_id).toBe('36210581')
    expect(payload.doubanid).toBe('36210581')
    expect(payload.tmdbid).toBeUndefined()
    expect(payload.scrape).toBe(false)
    expect(payload.min_filesize).toBe(50)
    expect(payload.episode_format).toBe('[{ep}]')
  })

  it('切换目标存储为光鸭云盘时，实时预览 transfer/name 同步透传 target_storage=guangya 并与 transfer/manual 保持一致', async () => {
    const getCalls: Array<{ url: string; params?: Record<string, unknown> }> = []
    const postCalls: Array<{ url: string; payload: Record<string, unknown> }> = []

    vi.spyOn(api, 'get').mockImplementation((async (url: string, params?: Record<string, unknown>) => {
      getCalls.push({ url, params })
      if (url === 'system/setting/public/Storages') {
        return {
          data: {
            value: [
              { type: 'local', name: '本地存储' },
              { type: 'guangya', name: '光鸭云盘' },
            ],
          },
        }
      }
      if (url === 'transfer/name') {
        const isGuangya = params?.target_storage === 'guangya'
        return {
          success: true,
          data: {
            name: '日韩剧/孤单又灿烂的神：鬼怪 (2016)/Season 01/孤单又灿烂的神：鬼怪 - S01E15.mkv',
            dest_root: isGuangya ? '/media/Tv' : '/local/Tv',
            dest_storage: isGuangya ? 'guangya' : 'local',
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
          items={[{ storage: 'local', path: '/downloads/Goblin.S01E15.mkv', name: 'Goblin.S01E15.mkv', type: 'file' }]}
        />
      </QueryClientProvider>,
    )

    // 切换目标存储为「光鸭云盘」
    const storageSelect = screen.getByLabelText('目标存储')
    fireEvent.click(storageSelect)
    const guangyaOpt = await screen.findByRole('option', { name: /光鸭云盘/ })
    fireEvent.click(guangyaOpt)

    // 实时预览必须携带 target_storage='guangya' 并显示光鸭目标根目录 /media/Tv
    await waitFor(() =>
      expect(getCalls.some(c => c.url === 'transfer/name' && c.params?.target_storage === 'guangya')).toBe(true),
    )
    expect(await screen.findByText('/media/Tv')).toBeInTheDocument()

    // 提交执行同样携带 target_storage='guangya' 且 dest_root 留空
    fireEvent.click(screen.getByRole('button', { name: '执行整理' }))
    await waitFor(() => expect(postCalls.filter(p => p.url === 'transfer/manual')).toHaveLength(1))
    expect(postCalls[0].payload.target_storage).toBe('guangya')
    expect(postCalls[0].payload.dest_root).toBeUndefined()
  })
})
