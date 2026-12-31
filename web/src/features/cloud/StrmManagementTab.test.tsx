import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { TooltipProvider, toast } from '@/design-system'
import { api } from '@/lib/api/client'
import { StrmManagementTab } from './StrmManagementTab'

interface CapturedRecordCall {
  params: Record<string, unknown> | undefined
  signal: AbortSignal | undefined
}

function renderStrmTab() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <TooltipProvider delayDuration={0}>
        <MemoryRouter>
          <StrmManagementTab
            onOpenCleanOrphan={vi.fn()}
            onTriggerLifeEvent={vi.fn()}
            lifeEventPending={false}
            onTriggerAudit={vi.fn()}
            auditPending={false}
          />
        </MemoryRouter>
      </TooltipProvider>
    </QueryClientProvider>,
  )
}

function mockBaseOverviewAndAudit(
  recordsHandler: (params: Record<string, unknown> | undefined, opts?: { signal?: AbortSignal }) => Promise<unknown>,
) {
  return vi.spyOn(api, 'get').mockImplementation(((
    endpoint: string,
    params?: Record<string, unknown>,
    opts?: { signal?: AbortSignal },
  ) => {
    if (endpoint === 'cloud/strm/overview') {
      return Promise.resolve({
        data: {
          config: { strm_output_dir: '/media/strm' },
          mappings: [],
          custom_mappings: [],
          total_strm: 1,
          mediainfo_ready: 1,
          mediainfo_pending: 0,
          mediainfo_failed: 0,
          generate_status: {
            running: false,
            mode: 'incremental',
            mappings_total: 0,
            mappings_done: 0,
            scanned_dirs: 0,
            scanned_files: 0,
            created: 0,
            updated: 0,
            unchanged: 0,
            skipped_bdmv: 0,
            skipped_staging: 0,
            cleaned_orphans: 0,
            errors: 0,
          },
        },
      })
    }
    if (endpoint === 'cloud/strm/audit') {
      return Promise.resolve({ libraries: [] })
    }
    if (endpoint === 'cloud/strm/records') {
      return recordsHandler(params, opts)
    }
    return Promise.resolve({})
  }) as any)
}

describe('StrmManagementTab 搜索防抖、IME 组合态与 AbortSignal 回归校验', () => {
  afterEach(() => {
    vi.useRealTimers()
    cleanup()
    vi.restoreAllMocks()
  })

  it('以 20ms 间隔连续输入 zzzzz 时防抖期内不逐键查询，结束后仅对 zzzzz 发出 1 次查询', async () => {
    vi.useFakeTimers()
    const recordCalls: CapturedRecordCall[] = []

    mockBaseOverviewAndAudit((params, opts) => {
      recordCalls.push({ params, signal: opts?.signal })
      return Promise.resolve({ items: [] })
    })

    renderStrmTab()
    await act(async () => {
      await Promise.resolve()
    })

    expect(recordCalls).toHaveLength(1)
    expect(recordCalls[0]?.params?.q).toBeUndefined()
    expect(recordCalls[0]?.signal).toBeInstanceOf(AbortSignal)

    const input = screen.getByLabelText('搜索 STRM 记录')
    const sequence = ['z', 'zz', 'zzz', 'zzzz', 'zzzzz']
    for (let i = 0; i < sequence.length; i += 1) {
      fireEvent.change(input, { target: { value: sequence[i] } })
      if (i < sequence.length - 1) {
        await act(async () => {
          await vi.advanceTimersByTimeAsync(20)
        })
      }
    }

    // 防抖窗口结束前不发出新请求
    await act(async () => {
      await vi.advanceTimersByTimeAsync(200)
    })
    expect(recordCalls).toHaveLength(1)

    // 防抖结束后仅针对最终词 zzzzz 发出 1 次请求
    await act(async () => {
      await vi.advanceTimersByTimeAsync(100)
    })
    expect(recordCalls).toHaveLength(2)
    expect(recordCalls[1]?.params?.q).toBe('zzzzz')
    expect(recordCalls[1]?.signal).toBeInstanceOf(AbortSignal)
  })

  it('IME 组合输入期间不提前触发查询，compositionEnd 后按防抖生效值触发 1 次查询', async () => {
    vi.useFakeTimers()
    const recordCalls: CapturedRecordCall[] = []

    mockBaseOverviewAndAudit((params, opts) => {
      recordCalls.push({ params, signal: opts?.signal })
      return Promise.resolve({ items: [] })
    })

    renderStrmTab()
    await act(async () => {
      await Promise.resolve()
    })
    expect(recordCalls).toHaveLength(1)

    const input = screen.getByLabelText('搜索 STRM 记录')
    fireEvent.compositionStart(input)
    fireEvent.change(input, { target: { value: 'h' } })
    fireEvent.change(input, { target: { value: 'he' } })
    fireEvent.change(input, { target: { value: 'hecheng' } })

    // 组合输入期间即使超过防抖时长也不触发请求
    await act(async () => {
      await vi.advanceTimersByTimeAsync(500)
    })
    expect(recordCalls).toHaveLength(1)

    // 结束组合输入后，经防抖触发 1 次最终查询
    fireEvent.compositionEnd(input, { target: { value: '合成剧集' } })
    await act(async () => {
      await vi.advanceTimersByTimeAsync(200)
    })
    expect(recordCalls).toHaveLength(1)

    await act(async () => {
      await vi.advanceTimersByTimeAsync(100)
    })
    expect(recordCalls).toHaveLength(2)
    expect(recordCalls[1]?.params?.q).toBe('合成剧集')
  })

  it('新查询开始与组件卸载时 abort 前序在途请求，且优雅忽略 AbortError 不误报错误或回写旧结果', async () => {
    vi.useFakeTimers()
    const toastErrSpy = vi.spyOn(toast, 'error').mockImplementation(() => '')
    const recordCalls: CapturedRecordCall[] = []
    const slowFirstDeferred: {
      resolve?: (v: unknown) => void
      reject?: (err: unknown) => void
    } = {}

    mockBaseOverviewAndAudit((params, opts) => {
      recordCalls.push({ params, signal: opts?.signal })
      if (recordCalls.length === 1) {
        return Promise.resolve({ items: [] })
      }
      if (recordCalls.length === 2) {
        return new Promise((resolve, reject) => {
          slowFirstDeferred.resolve = resolve
          slowFirstDeferred.reject = reject
          opts?.signal?.addEventListener('abort', () => {
            const abortErr = new Error('Aborted')
            abortErr.name = 'AbortError'
            reject(abortErr)
          })
        })
      }
      if (recordCalls.length === 3) {
        return Promise.resolve({
          items: [
            {
              id: 202,
              media_rel_path: '/media/strm/new-result.strm',
              cloud_path: '/cloud/new-result.mkv',
              source: 'u115',
              pick_code: 'pc-new',
              file_size: 1024,
              mediainfo_status: 'ready',
            },
          ],
        })
      }
      // 第 4 次保持挂起，用于验证组件卸载时自动 abort
      return new Promise(() => {})
    })

    const view = renderStrmTab()
    await act(async () => {
      await Promise.resolve()
    })
    expect(recordCalls).toHaveLength(1)

    // 触发第 2 次查询（慢请求，保持在途）
    const input = screen.getByLabelText('搜索 STRM 记录')
    fireEvent.change(input, { target: { value: 'alpha' } })
    await act(async () => {
      await vi.advanceTimersByTimeAsync(300)
    })
    expect(recordCalls).toHaveLength(2)
    const slowSignal = recordCalls[1]?.signal
    expect(slowSignal).toBeInstanceOf(AbortSignal)
    expect(slowSignal?.aborted).toBe(false)

    // 在第 2 次请求未完成时切换筛选条件，立即发起第 3 次查询并 abort 第 2 次
    fireEvent.click(screen.getByRole('radio', { name: '就绪' }))
    await act(async () => {
      await Promise.resolve()
    })

    expect(recordCalls).toHaveLength(3)
    expect(slowSignal?.aborted).toBe(true)

    // 模拟极端情况下旧回调仍尝试 resolve/reject，均不应覆盖新结果或触发错误
    slowFirstDeferred.resolve?.({
      items: [
        {
          id: 101,
          media_rel_path: '/media/strm/stale-result.strm',
          cloud_path: '/cloud/stale-result.mkv',
          source: 'u115',
          pick_code: 'pc-stale',
          file_size: 512,
          mediainfo_status: 'ready',
        },
      ],
    })
    slowFirstDeferred.reject?.(Object.assign(new Error('Aborted'), { name: 'AbortError' }))
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0)
    })

    expect(screen.getByText('new-result.strm')).toBeTruthy()
    expect(screen.queryByText('stale-result.strm')).toBeNull()
    expect(screen.queryByText('加载 STRM 索引失败')).toBeNull()
    expect(toastErrSpy).not.toHaveBeenCalled()

    // 发起第 4 次挂起请求并卸载组件，验证卸载时 abort 在途请求
    fireEvent.click(screen.getByRole('radio', { name: '待探测' }))
    await act(async () => {
      await Promise.resolve()
    })
    expect(recordCalls).toHaveLength(4)
    const unmountSignal = recordCalls[3]?.signal
    expect(unmountSignal?.aborted).toBe(false)

    view.unmount()
    expect(unmountSignal?.aborted).toBe(true)
    expect(toastErrSpy).not.toHaveBeenCalled()
  })

  it('点击清空搜索按钮时立即触发清空查询而不等待防抖', async () => {
    vi.useFakeTimers()
    const recordCalls: CapturedRecordCall[] = []

    mockBaseOverviewAndAudit((params, opts) => {
      recordCalls.push({ params, signal: opts?.signal })
      return Promise.resolve({ items: [] })
    })

    renderStrmTab()
    await act(async () => {
      await Promise.resolve()
    })

    const input = screen.getByLabelText('搜索 STRM 记录')
    fireEvent.change(input, { target: { value: 'demo' } })
    await act(async () => {
      await vi.advanceTimersByTimeAsync(300)
    })
    expect(recordCalls).toHaveLength(2)
    expect(recordCalls[1]?.params?.q).toBe('demo')

    fireEvent.click(screen.getByRole('button', { name: '清空搜索' }))
    await act(async () => {
      await Promise.resolve()
    })
    expect(recordCalls).toHaveLength(3)
    expect(recordCalls[2]?.params?.q).toBeUndefined()
  })

  it('Batch UI 2: 添加云盘同步目录弹窗描述精简为单行明确指引', async () => {
    mockBaseOverviewAndAudit(() => Promise.resolve({ items: [] }))

    renderStrmTab()
    const addBtn = await screen.findByRole('button', { name: /添加目录/ })
    fireEvent.click(addBtn)

    expect(
      await screen.findByText('仅补充未在整理目录中的存量云盘路径（115 / 移动云盘 / 光鸭云盘 / Google Drive）'),
    ).toBeTruthy()
  })

  it('Issue 283: 失败记录完整展示诊断错误、概览支持显式重试失败且 heal 异常使用警告提示', async () => {
    const diagError =
      '远端文件首段全为零字节（疑似未下载完整、稀疏预分配或源文件头部损坏） [HTTP 206, content_range=bytes 0-4095/104857600, bytes_read=4096, head_hex=00000000000000000000000000000000]'

    vi.spyOn(api, 'get').mockImplementation(((endpoint: string) => {
      if (endpoint === 'cloud/strm/overview') {
        return Promise.resolve({
          data: {
            config: { strm_output_dir: '/media/strm' },
            mappings: [],
            custom_mappings: [],
            total_strm: 2,
            mediainfo_ready: 1,
            mediainfo_pending: 0,
            mediainfo_failed: 1,
            generate_status: {
              running: false,
              mode: 'incremental',
              mappings_total: 0,
              mappings_done: 0,
              scanned_dirs: 0,
              scanned_files: 0,
              created: 0,
              updated: 0,
              unchanged: 0,
              skipped_bdmv: 0,
              skipped_staging: 0,
              cleaned_orphans: 0,
              errors: 0,
            },
          },
        })
      }
      if (endpoint === 'cloud/strm/audit') {
        return Promise.resolve({ libraries: [] })
      }
      if (endpoint === 'cloud/strm/records') {
        return Promise.resolve({
          items: [
            {
              id: 301,
              media_rel_path: 'Movies/Sample/BrokenHeader.mkv',
              cloud_path: '/media/Movies/Sample/BrokenHeader.mkv',
              source: 'u115',
              pick_code: 'pc_broken_301',
              file_size: 104857600,
              mediainfo_status: 'failed',
              mediainfo_error: diagError,
            },
          ],
        })
      }
      return Promise.resolve({})
    }) as any)

    const postSpy = vi.spyOn(api, 'post').mockImplementation(((endpoint: string, body?: unknown) => {
      if (endpoint === 'cloud/strm/mediainfo/backfill') {
        return Promise.resolve({
          success: true,
          message: 'P2 MediaInfo 补全（含重试失败）完成：成功 1 条，失败 0 条',
          data: body,
        })
      }
      if (endpoint === 'cloud/strm/records/action') {
        return Promise.resolve({
          success: true,
          message: '云端文件入口存在，但 MediaInfo 内容头部校验失败（远端文件首段全为零字节），请核查源文件是否损坏或重新探测',
          data: {
            action: 'healthy',
            mediainfo_status: 'failed',
            mediainfo_error: diagError,
          },
        })
      }
      return Promise.resolve({ success: true })
    }) as any)
    const warnSpy = vi.spyOn(toast, 'warning').mockImplementation(() => '')
    const successSpy = vi.spyOn(toast, 'success').mockImplementation(() => '')

    renderStrmTab()

    // 1. 失败记录完整展示诊断错误文本且不使用 truncate 截断核心原因
    const errText = await screen.findByText(diagError)
    expect(errText).toBeTruthy()
    expect(errText.className).not.toContain('truncate')

    // 2. 点击概览区“探测异常 1 · 重试失败”显式发送 include_failed: true
    const retryFailedBtn = await screen.findByRole('button', { name: /探测异常 1.*重试失败/ })
    fireEvent.click(retryFailedBtn)
    await act(async () => {
      await Promise.resolve()
    })
    expect(postSpy).toHaveBeenCalledWith('cloud/strm/mediainfo/backfill', {
      limit: 20,
      include_failed: true,
    })
    expect(successSpy).toHaveBeenCalledWith('P2 MediaInfo 补全（含重试失败）完成：成功 1 条，失败 0 条')

    // 3. 点击单条 heal 当后端返回 mediainfo_status=failed 时弹 warning 提示而非误导性绿色成功提示
    const healBtn = screen.getByRole('button', { name: '重建本地 STRM' })
    fireEvent.click(healBtn)
    await act(async () => {
      await Promise.resolve()
    })
    expect(postSpy).toHaveBeenCalledWith('cloud/strm/records/action', {
      id: 301,
      action: 'heal',
    })
    expect(warnSpy).toHaveBeenCalledWith(
      '云端文件入口存在，但 MediaInfo 内容头部校验失败（远端文件首段全为零字节），请核查源文件是否损坏或重新探测',
    )
  })

  it('STRM 目标 Emby 服务器选择器：切换后 overview / audit / records 请求均带 server 参数', async () => {
    const calls: Array<{ endpoint: string; params?: Record<string, unknown> }> = []
    vi.spyOn(api, 'get').mockImplementation(((endpoint: string, params?: Record<string, unknown>) => {
      calls.push({ endpoint, params })
      if (endpoint === 'cloud/strm/overview') {
        return Promise.resolve({
          data: {
            config: {
              strm_output_dir: '/media/strm',
              default_emby_server: 'Emby',
              emby_servers: [
                { name: 'Emby', type: 'emby', enabled: true },
                { name: 'Emby2', type: 'emby', enabled: true, strm_only: true },
              ],
            },
            mappings: [],
            custom_mappings: [],
            total_strm: 0,
            mediainfo_ready: 0,
            mediainfo_pending: 0,
            mediainfo_failed: 0,
            generate_status: {
              running: false,
              mode: 'incremental',
              mappings_total: 0,
              mappings_done: 0,
              scanned_dirs: 0,
              scanned_files: 0,
              created: 0,
              updated: 0,
              unchanged: 0,
              skipped_bdmv: 0,
              skipped_staging: 0,
              cleaned_orphans: 0,
              errors: 0,
            },
          },
        })
      }
      if (endpoint === 'cloud/strm/audit') return Promise.resolve({ libraries: [] })
      if (endpoint === 'cloud/strm/records') return Promise.resolve({ items: [] })
      return Promise.resolve({})
    }) as any)

    renderStrmTab()
    const serverSelect = await screen.findByRole('combobox', { name: 'STRM 目标 Emby 服务器' })
    fireEvent.click(serverSelect)
    fireEvent.click(await screen.findByRole('option', { name: 'Emby2（仅 STRM）' }))

    await waitFor(() => {
      for (const endpoint of ['cloud/strm/overview', 'cloud/strm/audit', 'cloud/strm/records']) {
        const hit = [...calls].reverse().find(call => call.endpoint === endpoint)
        expect(hit?.params?.server).toBe('Emby2')
      }
    })
  })
})
