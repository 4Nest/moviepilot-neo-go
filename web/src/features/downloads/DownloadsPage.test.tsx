import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { api, attachResponseDownloadErrors } from '@/lib/api/client'
import { useUIStore } from '@/stores/uiStore'
import DownloadsPage from './DownloadsPage'

function renderDownloads() {
  const qc = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
  return render(
    <QueryClientProvider client={qc}>
      <MemoryRouter initialEntries={['/downloads']}>
        <DownloadsPage />
      </MemoryRouter>
    </QueryClientProvider>,
  )
}

describe('DownloadsPage', () => {
  afterEach(() => {
    cleanup()
    useUIStore.setState({ privacyMode: false })
    vi.restoreAllMocks()
  })

  it('拆分待整理计数、仅请求活跃未整理任务、去重相同文件名、支持保存路径复制与下载历史删除二次确认', async () => {
    const writeTextMock = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText: writeTextMock },
      configurable: true,
    })

    const getSpy = vi.spyOn(api, 'get').mockImplementation(async path => {
      if (path === 'download/clients') {
        return [{ name: 'qBittorrent', type: 'qbittorrent' }]
      }
      if (path === 'download/') {
        return [
          {
            hash: 'h-dl',
            title: '沙丘2',
            name: 'Dune.Part.Two.2024.2160p.WEB-DL.mkv',
            progress: 45,
            state: 'downloading',
            size: 10_000,
            save_path: '/downloads/movies/Dune2',
            site_name: 'Audiences',
            downloader: 'qBittorrent',
            dlspeed: 1024,
            upspeed: 128,
          },
          {
            hash: 'h-seed',
            // 未识别出片名：title 与 name 一致，应去重只展示一行（已完成但尚未整理）
            title: 'Seeding.Only.2026.1080p.mkv',
            name: 'Seeding.Only.2026.1080p.mkv',
            progress: 100,
            state: 'uploading',
            size: 20_000,
            save_path: '/downloads/seeding/SeedingOnly',
            dlspeed: 0,
            upspeed: 2048,
          },
          {
            hash: 'h-pause',
            title: '暂停任务',
            name: 'Paused.mkv',
            progress: 20,
            state: 'pausedDL',
            size: 5_000,
          },
        ]
      }
      if (path === 'history/download') {
        return [
          {
            id: 77,
            title: '历史电影',
            torrent_name: 'History.Movie.2025.mkv',
            downloader: 'qBittorrent',
            torrent_site: 'Audiences',
          },
        ]
      }
      return []
    })

    const deleteSpy = vi.spyOn(api, 'delete').mockResolvedValue({ success: true })

    renderDownloads()

    // 1. 顶栏状态 Tab 拆分独立计数：全部 3、下载中 1、待整理 1、已暂停 1
    expect(await screen.findByText('沙丘2')).toBeInTheDocument()
    expect(getSpy).toHaveBeenCalledWith('download/', { name: undefined, status: 'active' })
    const allTab = screen.getByRole('tab', { name: /全部\s*3/ })
    const dlTab = screen.getByRole('tab', { name: /下载中\s*1/ })
    const pendingTab = screen.getByRole('tab', { name: /待整理\s*1/ })
    const pausedTab = screen.getByRole('tab', { name: /已暂停\s*1/ })
    expect(allTab).toBeInTheDocument()
    expect(dlTab).toBeInTheDocument()
    expect(pendingTab).toBeInTheDocument()
    expect(pausedTab).toBeInTheDocument()

    // 进度条 ARIA 与汇总速率条
    const progressBars = screen.getAllByRole('progressbar', { name: '下载进度' })
    expect(progressBars[0]).toHaveAttribute('aria-valuenow', '45')
    expect(screen.getByTestId('downloads-summary-bar')).toBeInTheDocument()

    // 2. 相同任务名去重（Seeding.Only.2026.1080p.mkv 仅渲染一次）
    expect(screen.getAllByText('Seeding.Only.2026.1080p.mkv')).toHaveLength(1)

    // 3. 保存路径 title 可看全 + 复制按钮可用且具备触控热区
    expect(screen.getByTitle(/\/downloads\/movies\/Dune2/)).toBeInTheDocument()
    const copyBtns = screen.getAllByRole('button', { name: '复制保存路径' })
    expect(copyBtns[0].className).toContain('mp-touch-target')
    fireEvent.click(copyBtns[0])
    expect(writeTextMock).toHaveBeenCalledWith('/downloads/movies/Dune2')

    // 4. 切到「待整理」只显示 100% 未整理任务
    fireEvent.click(pendingTab)
    expect(screen.queryByText('沙丘2')).not.toBeInTheDocument()
    expect(screen.getByText('Seeding.Only.2026.1080p.mkv')).toBeInTheDocument()

    // 5. 下载历史删除走 DangerConfirmDialog 二次确认
    fireEvent.click(screen.getByRole('button', { name: /下载历史/ }))
    expect(await screen.findByText('历史电影')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '删除下载历史 历史电影' }))

    expect(await screen.findByText('删除下载历史？')).toBeInTheDocument()
    expect(deleteSpy).not.toHaveBeenCalled()

    fireEvent.click(screen.getByRole('button', { name: '删除记录' }))
    await waitFor(() => {
      expect(deleteSpy).toHaveBeenCalledWith('history/download', { params: { id: 77 } })
    })
  })

  it('隐私模式脱敏卡片与抑制 title、单任务独立忙碌态不锁其他任务、删除弹窗回显上下文', async () => {
    useUIStore.setState({ privacyMode: true })

    let resolveStop!: (val: unknown) => void
    const stopPromise = new Promise(resolve => {
      resolveStop = resolve
    })

    vi.spyOn(api, 'get').mockImplementation(async path => {
      if (path === 'download/clients') {
        return [{ name: 'qB-Main', type: 'qbittorrent' }]
      }
      if (path === 'download/') {
        return [
          {
            hash: 'h-1',
            title: '秘密影片A',
            name: 'Secret.Movie.A.2025.mkv',
            progress: 50,
            state: 'downloading',
            size: 1024 * 1024 * 500,
            save_path: '/secret/path/A',
            site_name: 'PrivateSite',
            downloader: 'qB-Main',
            poster: 'https://example.com/poster-a.jpg',
            dlspeed: 2048,
            upspeed: 512,
          },
          {
            hash: 'h-2',
            title: '影片B',
            name: 'Movie.B.2025.mkv',
            progress: 80,
            state: 'downloading',
            size: 1024 * 1024 * 200,
            downloader: 'qB-Main',
            dlspeed: 1024,
            upspeed: 0,
          },
        ]
      }
      if (path === 'download/stop/h-1') {
        return stopPromise
      }
      return []
    })

    renderDownloads()

    const titleA = await screen.findByText('秘密影片A')
    // 公开影片名与海报清晰可读，站点/下载器/保存路径与原始种子名仍严格保持 mp-privacy
    expect(titleA.className).not.toContain('mp-privacy')
    expect(document.querySelector('img.mp-privacy-media')).toBeNull()
    expect(document.querySelector('.mp-privacy')).toBeTruthy()

    // 暂停任务 A：仅任务 A 按钮忙碌，任务 B 按钮依然可点
    const pauseBtnA = screen.getByRole('button', { name: '暂停 秘密影片A' })
    const pauseBtnB = screen.getByRole('button', { name: '暂停 影片B' })
    fireEvent.click(pauseBtnA)

    await waitFor(() => {
      expect(pauseBtnA).toBeDisabled()
      expect(pauseBtnB).not.toBeDisabled()
    })

    resolveStop({ success: true })
    await waitFor(() => {
      expect(pauseBtnA).not.toBeDisabled()
    })

    // 打开删除弹窗，应回显下载器、体积与保存路径（带 mp-privacy）
    fireEvent.click(screen.getByRole('button', { name: '删除任务 秘密影片A' }))
    expect(await screen.findByText('删除下载任务')).toBeInTheDocument()
    expect(screen.getByText('所属下载器')).toBeInTheDocument()
    expect(screen.getByText('文件体积')).toBeInTheDocument()
    expect(screen.getByText('保存路径')).toBeInTheDocument()
  })

  it('clientsQ 报错显示弱警示条，轮询 tasksQ 报错保留已有任务列表', async () => {
    let taskCall = 0
    vi.spyOn(api, 'get').mockImplementation(async path => {
      if (path === 'download/clients') {
        throw new Error('下载器配置读取失败')
      }
      if (path === 'download/') {
        taskCall += 1
        if (taskCall === 1) {
          return [
            {
              hash: 'h-keep',
              title: '保留显示的任务',
              progress: 30,
              state: 'downloading',
              size: 1000,
              dlspeed: 500,
              upspeed: 100,
            },
          ]
        }
        throw new Error('轮询超时')
      }
      return []
    })

    renderDownloads()

    expect(await screen.findByText('保留显示的任务')).toBeInTheDocument()
    expect(await screen.findByTestId('downloads-clients-error')).toBeInTheDocument()

    // 手动触发第二次拉取报错：已有列表保留，顶部出现降级提示条
    fireEvent.click(screen.getByRole('button', { name: '刷新下载列表' }))
    expect(await screen.findByTestId('downloads-polling-error')).toBeInTheDocument()
    expect(screen.getByText('保留显示的任务')).toBeInTheDocument()
  })

  it('0.01%~1.00% 起步进度严格按后端 0~100 百分数渲染与分桶，不被误放大 100 倍或误判待整理', async () => {
    vi.spyOn(api, 'get').mockImplementation(async path => {
      if (path === 'download/clients') {
        return [{ name: 'qBittorrent', type: 'qbittorrent' }]
      }
      if (path === 'download/') {
        return [
          {
            hash: 'h-035',
            title: '起步任务035',
            name: 'Start.035.mkv',
            progress: 0.35,
            state: 'downloading',
            size: 10_000,
            dlspeed: 512,
            upspeed: 0,
          },
          {
            hash: 'h-05',
            title: '起步任务05',
            name: 'Start.05.mkv',
            progress: 0.5,
            state: 'downloading',
            size: 10_000,
            dlspeed: 1024,
            upspeed: 0,
          },
          {
            hash: 'h-100',
            title: '起步任务100',
            name: 'Start.100.mkv',
            progress: 1,
            state: 'downloading',
            size: 10_000,
            dlspeed: 2048,
            upspeed: 0,
          },
          {
            hash: 'h-101',
            title: '起步任务101',
            name: 'Start.101.mkv',
            progress: 1.01,
            state: 'downloading',
            size: 10_000,
            dlspeed: 3072,
            upspeed: 0,
          },
        ]
      }
      return []
    })

    renderDownloads()

    expect(await screen.findByText('起步任务05')).toBeInTheDocument()
    // 四条均应归入「下载中 4」，不得将 progress=1 误归类为「待整理」（待整理数为 0 时不渲染该 Tab）
    expect(screen.getByRole('tab', { name: /下载中\s*4/ })).toBeInTheDocument()
    expect(screen.queryByRole('tab', { name: /待整理/ })).not.toBeInTheDocument()

    // 默认保留列表顺序：0.35 -> 0.5 -> 1 -> 1.01
    const bars = screen.getAllByRole('progressbar', { name: '下载进度' })
    expect(bars.map(b => b.getAttribute('aria-valuenow'))).toEqual(['0', '1', '1', '1'])
    expect(bars.map(b => (b.firstElementChild as HTMLElement | null)?.style.width)).toEqual([
      '0.35%',
      '0.5%',
      '1%',
      '1.01%',
    ])
    expect(screen.queryByText('35%')).not.toBeInTheDocument()
    expect(screen.queryByText('50%')).not.toBeInTheDocument()
    expect(screen.queryByText('100%')).not.toBeInTheDocument()
  })

  it('支持 / 快捷聚焦筛选、多选模式底部浮动批量操作栏及 DangerConfirmDialog 批量删种', async () => {
    vi.spyOn(api, 'get').mockImplementation(async path => {
      if (path === 'download/clients') {
        return [{ name: 'qBittorrent', type: 'qbittorrent' }]
      }
      if (path === 'download/') {
        return [
          {
            hash: 'h-batch-1',
            title: '批量片A',
            name: 'Batch.A.2025.mkv',
            progress: 40,
            state: 'downloading',
            size: 1024 * 1024 * 100,
            downloader: 'qBittorrent',
            dlspeed: 1024,
            upspeed: 0,
          },
          {
            hash: 'h-batch-2',
            title: '批量片B',
            name: 'Batch.B.2025.mkv',
            progress: 60,
            state: 'pausedDL',
            size: 1024 * 1024 * 200,
            downloader: 'qBittorrent',
            dlspeed: 0,
            upspeed: 0,
          },
        ]
      }
      return []
    })

    const deleteSpy = vi.spyOn(api, 'delete').mockResolvedValue({ success: true })

    renderDownloads()
    expect(await screen.findByText('批量片A')).toBeInTheDocument()

    // 1. 按 / 快捷聚焦搜索筛选框
    const searchInput = screen.getByLabelText('筛选种子名称、站点或路径')
    fireEvent.keyDown(window, { key: '/' })
    expect(document.activeElement).toBe(searchInput)
    searchInput.blur()

    // 2. 开启多选模式，勾选两个任务后显示底部浮动批量操作栏
    fireEvent.click(screen.getByRole('button', { name: '多选' }))
    fireEvent.click(screen.getByRole('checkbox', { name: '选择任务 批量片A' }))
    fireEvent.click(screen.getByRole('checkbox', { name: '选择任务 批量片B' }))

    const batchBar = await screen.findByTestId('downloads-batch-bar')
    expect(batchBar).toHaveTextContent('已选 2 项')
    expect(batchBar).toHaveTextContent('批量暂停')
    expect(batchBar).toHaveTextContent('批量恢复')
    expect(batchBar).toHaveTextContent('批量删除')
    expect(batchBar).toHaveTextContent('取消')

    // 3. 点击「批量删除」走 DangerConfirmDialog 二次确认并并发删除
    fireEvent.click(screen.getByRole('button', { name: '批量删除' }))
    expect(await screen.findByRole('alertdialog')).toHaveTextContent('批量删除 2 个下载任务？')
    expect(deleteSpy).not.toHaveBeenCalled()

    fireEvent.click(screen.getByRole('button', { name: /批量删除并删文件 \(2\)|仅删除任务 \(2\)/ }))
    await waitFor(() => {
      expect(deleteSpy).toHaveBeenCalledTimes(2)
    })
  })

  it('Batch UI 3：空态直接提供内联主按钮且单屏唯一 primary，下载与上传速率具备 tabular-nums', async () => {
    vi.spyOn(api, 'get').mockImplementation(async path => {
      if (path === 'download/clients') return []
      if (path === 'download/') return []
      return []
    })

    const { container, unmount } = renderDownloads()
    expect(await screen.findByText('暂无进行中的下载任务')).toBeInTheDocument()
    expect(screen.queryByText(/点击右上角/)).toBeNull()

    const primaryBtns = Array.from(container.querySelectorAll('button')).filter(btn =>
      btn.className.split(/\s+/).includes('bg-[var(--accent-primary)]'),
    )
    expect(primaryBtns).toHaveLength(1)
    expect(primaryBtns[0]).toHaveTextContent('添加种子')
    unmount()

    vi.spyOn(api, 'get').mockImplementation(async path => {
      if (path === 'download/clients') return [{ name: 'qB', type: 'qbittorrent' }]
      if (path === 'download/') {
        return [
          {
            hash: 'h-speed',
            title: '速度测试片',
            name: 'Speed.Test.2026.mkv',
            progress: 20,
            state: 'downloading',
            size: 1024 * 1024,
            save_path: '/downloads',
            downloader: 'qB',
            dlspeed: '2.5 MB/s',
            upspeed: '512 KB/s',
          },
        ]
      }
      return []
    })

    renderDownloads()
    const dlTexts = await screen.findAllByText('2.5 MB/s')
    const upTexts = screen.getAllByText('512 KB/s')
    expect(dlTexts.length).toBeGreaterThanOrEqual(1)
    expect(upTexts.length).toBeGreaterThanOrEqual(1)
    for (const el of [...dlTexts, ...upTexts]) {
      expect(el.className).toContain('tabular-nums')
    }
  })

  it('Issue #520：单实例失败展示明确错误提示，多实例部分失败保留健康列表并提示缺失实例', async () => {
    // 1. 单实例超限报错：首屏展示清晰错误原因（不再误判为空态）
    vi.spyOn(api, 'get').mockImplementation(async path => {
      if (path === 'download/clients') {
        return [{ name: 'qB-Oversize', type: 'qbittorrent' }]
      }
      if (path === 'download/') {
        throw new Error('下载器「qB-Oversize」返回任务列表超过大小上限：响应超过大小上限 (16777216 bytes)')
      }
      return []
    })

    const { unmount } = renderDownloads()
    expect(await screen.findByText('加载下载任务失败')).toBeInTheDocument()
    expect(screen.getByText(/qB-Oversize/)).toBeInTheDocument()
    expect(screen.getByText(/超过大小上限/)).toBeInTheDocument()
    expect(screen.queryByText('暂无活跃下载任务')).not.toBeInTheDocument()
    unmount()

    // 2. 多实例部分失败：保留健康实例任务卡片，同时顶部展示缺失实例与原因警示条
    vi.restoreAllMocks()
    vi.spyOn(api, 'get').mockImplementation(async path => {
      if (path === 'download/clients') {
        return [
          { name: 'qB-Healthy', type: 'qbittorrent' },
          { name: 'qB-Broken', type: 'qbittorrent' },
        ]
      }
      if (path === 'download/') {
        const list = [
          {
            hash: 'h-healthy',
            title: '健康实例任务',
            name: 'Healthy.Task.2026.mkv',
            progress: 55,
            state: 'downloading',
            size: 1024 * 1024 * 500,
            downloader: 'qB-Healthy',
            dlspeed: 2048,
            upspeed: 512,
          },
        ]
        return attachResponseDownloadErrors(list, [
          {
            downloader: 'qB-Broken',
            code: 'response_too_large',
            message: '下载器「qB-Broken」返回任务列表超过大小上限',
          },
        ])
      }
      return []
    })

    renderDownloads()
    expect(await screen.findByText('健康实例任务')).toBeInTheDocument()
    const partialBanner = await screen.findByTestId('downloads-partial-error')
    expect(partialBanner).toHaveTextContent('部分下载器获取失败')
    expect(partialBanner).toHaveTextContent('qB-Broken')
    expect(partialBanner).toHaveTextContent('超过大小上限')
  })

  it('Issue #520：api.get 自动解析 X-Download-Errors 响应头并透传至下载页', async () => {
    const rawJson = JSON.stringify([
      {
        downloader: 'qB-DecodeErr',
        code: 'decode_failed',
        message: '下载器「qB-DecodeErr」返回任务列表解析失败',
      },
    ])
    // 对齐后端 encodeASCIISafeHeaderJSON：HTTP 头仅含 ASCII 字符（非 ASCII 转义为 \uXXXX）
    const encodedHeader = rawJson.replace(/[\u0080-\uffff]/g, ch =>
      `\\u${ch.charCodeAt(0).toString(16).padStart(4, '0')}`,
    )
    vi.spyOn(globalThis, 'fetch').mockImplementation(async input => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url
      if (url.includes('download/clients')) {
        return new Response(
          JSON.stringify([
            { name: 'qB-OK', type: 'qbittorrent' },
            { name: 'qB-DecodeErr', type: 'qbittorrent' },
          ]),
          { status: 200, headers: { 'Content-Type': 'application/json' } },
        )
      }
      return new Response(
        JSON.stringify([
          {
            hash: 'h-ok-1',
            title: '实时健康任务',
            name: 'Live.Healthy.2026.mkv',
            progress: 33,
            state: 'downloading',
            size: 2048,
            downloader: 'qB-OK',
            dlspeed: 1024,
            upspeed: 0,
          },
        ]),
        {
          status: 200,
          headers: {
            'Content-Type': 'application/json',
            'X-Download-Partial': 'true',
            'X-Download-Errors': encodedHeader,
          },
        },
      )
    })

    renderDownloads()
    expect(await screen.findByText('实时健康任务')).toBeInTheDocument()
    const partialBanner = await screen.findByTestId('downloads-partial-error')
    expect(partialBanner).toHaveTextContent('qB-DecodeErr')
    expect(partialBanner).toHaveTextContent('解析失败')
  })

  it('Issue #520：健康实例连续返回相同空数组时，部分失败告警在 正常 -> 部分失败 -> 恢复正常 间精确同步', async () => {
    const rawJson = JSON.stringify([
      {
        downloader: 'qB-Flaky',
        code: 'response_too_large',
        message: '下载器「qB-Flaky」返回任务列表超过大小上限',
      },
    ])
    const encodedHeader = rawJson.replace(/[\u0080-\uffff]/g, ch =>
      `\\u${ch.charCodeAt(0).toString(16).padStart(4, '0')}`,
    )

    let pollStep = 0
    vi.spyOn(globalThis, 'fetch').mockImplementation(async input => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url
      if (url.includes('download/clients')) {
        return new Response(
          JSON.stringify([
            { name: 'qB-OK', type: 'qbittorrent' },
            { name: 'qB-Flaky', type: 'qbittorrent' },
          ]),
          { status: 200, headers: { 'Content-Type': 'application/json' } },
        )
      }
      pollStep += 1
      const headers: Record<string, string> = { 'Content-Type': 'application/json' }
      // 第 2 轮健康实例仍返回相同空数组 []，但另一实例失败携带 X-Download-Errors；第 1/3 轮全部健康
      if (pollStep === 2) {
        headers['X-Download-Partial'] = 'true'
        headers['X-Download-Errors'] = encodedHeader
      }
      return new Response(JSON.stringify([]), { status: 200, headers })
    })

    renderDownloads()

    // 第 1 轮（正常）：无部分失败告警
    expect(await screen.findByText('暂无进行中的下载任务')).toBeInTheDocument()
    expect(screen.queryByTestId('downloads-partial-error')).not.toBeInTheDocument()

    // 第 2 轮（部分失败，数组内容仍为 []）：structuralSharing 不得复用旧引用吞掉告警
    fireEvent.click(screen.getByRole('button', { name: '刷新下载列表' }))
    const partialBanner = await screen.findByTestId('downloads-partial-error')
    expect(partialBanner).toHaveTextContent('qB-Flaky')
    expect(partialBanner).toHaveTextContent('超过大小上限')

    // 第 3 轮（恢复正常，数组内容仍为 []）：告警必须及时消失，不得卡死残留
    fireEvent.click(screen.getByRole('button', { name: '刷新下载列表' }))
    await waitFor(() => {
      expect(screen.queryByTestId('downloads-partial-error')).not.toBeInTheDocument()
    })
  })

  it('Issue #589：后端轮询返回顺序打乱时，默认状态及进度/速率/体积同值任务均保持确定性稳定顺序', async () => {
    const baseTasks = [
      {
        hash: 'h-dl-new',
        title: '下载最新',
        name: 'DL.New.mkv',
        progress: 50,
        state: 'downloading',
        size: 2000,
        downloader: 'qB-B',
        dlspeed: 1024,
        upspeed: 0,
        added_on: 1700000300,
      },
      {
        hash: 'h-dl-a2',
        title: '下载同刻A2',
        name: 'DL.TieA2.mkv',
        progress: 50,
        state: 'downloading',
        size: 2000,
        downloader: 'qB-A',
        dlspeed: 1024,
        upspeed: 0,
        added_on: 1700000200,
      },
      {
        hash: 'h-dl-a1',
        title: '下载同刻A1',
        name: 'DL.TieA1.mkv',
        progress: 50,
        state: 'downloading',
        size: 2000,
        downloader: 'qB-A',
        dlspeed: 1024,
        upspeed: 0,
        added_on: 1700000200,
      },
      {
        hash: 'h-dl-b1',
        title: '下载同刻B1',
        name: 'DL.TieB1.mkv',
        progress: 50,
        state: 'downloading',
        size: 2000,
        downloader: 'qB-B',
        dlspeed: 1024,
        upspeed: 0,
        added_on: 1700000200,
      },
      {
        hash: 'h-pause-old',
        title: '暂停较早',
        name: 'Pause.Old.mkv',
        progress: 50,
        state: 'pausedDL',
        size: 2000,
        downloader: 'qB-A',
        dlspeed: 1024,
        upspeed: 0,
        added_on: 1700000100,
      },
      {
        hash: 'h-pause-new',
        title: '暂停较新',
        name: 'Pause.New.mkv',
        progress: 50,
        state: 'pausedDL',
        size: 2000,
        downloader: 'qB-A',
        dlspeed: 1024,
        upspeed: 0,
        added_on: 1700000400,
      },
      {
        hash: 'h-pause-missing',
        title: '暂停缺时间戳',
        name: 'Pause.NoTs.mkv',
        progress: 50,
        state: 'pausedDL',
        size: 2000,
        downloader: 'qB-A',
        dlspeed: 1024,
        upspeed: 0,
      },
    ]

    // 每轮刷新返回完全不同的后端数组排列，模拟乱序响应
    const permutations = [
      [baseTasks[6], baseTasks[4], baseTasks[1], baseTasks[3], baseTasks[0], baseTasks[5], baseTasks[2]],
      [baseTasks[2], baseTasks[5], baseTasks[0], baseTasks[6], baseTasks[3], baseTasks[1], baseTasks[4]],
      [baseTasks[3], baseTasks[0], baseTasks[4], baseTasks[2], baseTasks[1], baseTasks[5], baseTasks[6]],
      [baseTasks[5], baseTasks[4], baseTasks[6], baseTasks[3], baseTasks[2], baseTasks[1], baseTasks[0]],
    ]
    let pollIdx = 0

    vi.spyOn(api, 'get').mockImplementation(async path => {
      if (path === 'download/clients') {
        return [
          { name: 'qB-A', type: 'qbittorrent' },
          { name: 'qB-B', type: 'qbittorrent' },
        ]
      }
      if (path === 'download/') {
        const batch = permutations[pollIdx % permutations.length]
        pollIdx += 1
        return batch.map(item => ({ ...item }))
      }
      return []
    })

    // 预期确定性顺序：先按桶（downloading < paused），桶内按 added_on 降序（缺失按 0）-> downloader 升序 -> hash 升序
    const expectedOrder = [
      '下载最新',
      '下载同刻A1',
      '下载同刻A2',
      '下载同刻B1',
      '暂停较新',
      '暂停较早',
      '暂停缺时间戳',
    ]

    const getRenderedTitles = () => screen.getAllByRole('heading', { level: 3 }).map(el => el.textContent)

    renderDownloads()
    expect(await screen.findByText('下载最新')).toBeInTheDocument()
    expect(getRenderedTitles()).toEqual(expectedOrder)

    // 1. 「默认状态」下连续触发刷新并打乱后端顺序，渲染顺序严格不变
    fireEvent.click(screen.getByRole('button', { name: '刷新下载列表' }))
    await waitFor(() => expect(pollIdx).toBeGreaterThanOrEqual(2))
    expect(getRenderedTitles()).toEqual(expectedOrder)

    // 2. 依次切换到「下载进度 / 下载速率 / 文件体积」（所有任务主排序键同值），并再次刷新乱序数据，顺序均保持稳定
    for (const sortLabel of ['下载进度', '下载速率', '文件体积']) {
      const sortBtn = screen.getByRole('button', { name: '排序方式' })
      fireEvent.keyDown(sortBtn, { key: 'Enter' })
      const menuItem = await screen.findByRole('menuitem', { name: sortLabel })
      fireEvent.click(menuItem)
      await waitFor(() => expect(screen.getByRole('button', { name: '排序方式' })).toHaveTextContent(sortLabel))
      expect(getRenderedTitles()).toEqual(expectedOrder)

      const prevPoll = pollIdx
      fireEvent.click(screen.getByRole('button', { name: '刷新下载列表' }))
      await waitFor(() => expect(pollIdx).toBeGreaterThan(prevPoll))
      expect(getRenderedTitles()).toEqual(expectedOrder)
    }
  })
})
