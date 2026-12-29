import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

const memoryStorage = new Map<string, string>()

vi.hoisted(() => {
  const storageStub: Storage = {
    getItem: (k: string) => memoryStorage.get(k) ?? null,
    setItem: (k: string, v: string) => {
      memoryStorage.set(k, String(v))
    },
    removeItem: (k: string) => {
      memoryStorage.delete(k)
    },
    clear: () => {
      memoryStorage.clear()
    },
    key: (index: number) => Array.from(memoryStorage.keys())[index] ?? null,
    get length() {
      return memoryStorage.size
    },
  }
  if (typeof globalThis.localStorage?.getItem !== 'function') {
    Object.defineProperty(globalThis, 'localStorage', { configurable: true, value: storageStub })
  }
  if (typeof window !== 'undefined' && typeof window.localStorage?.getItem !== 'function') {
    Object.defineProperty(window, 'localStorage', { configurable: true, value: storageStub })
  }
})

import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { TooltipProvider } from '@/design-system'
import { api } from '@/lib/api/client'
import { useAuthStore } from '@/stores/authStore'
import { useUIStore } from '@/stores/uiStore'
import CloudWorkbenchPage from './CloudWorkbenchPage'
import { StrmManagementTab } from './StrmManagementTab'

if (typeof Element !== 'undefined' && !Element.prototype.scrollIntoView) {
  Element.prototype.scrollIntoView = vi.fn()
}

function renderCloud(initialEntry: string) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <TooltipProvider delayDuration={0}>
        <MemoryRouter initialEntries={[initialEntry]}>
          <CloudWorkbenchPage />
        </MemoryRouter>
      </TooltipProvider>
    </QueryClientProvider>,
  )
}

describe('GY-4A CloudWorkbenchPage 与 StrmManagementTab 正向回归测试', () => {
  beforeEach(() => {
    memoryStorage.clear()
    useUIStore.setState({ privacyMode: false })
    useAuthStore.setState({ isSuperuser: true } as any)
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
    vi.useRealTimers()
  })

  it('GY-08: 慢加载未水合期禁用限速/STRM/上传与 Storages 编辑保存，水合后保存完整保留原有配置且未改 public_url 不提交空值', async () => {
    let resolveStrmCfg!: (v: unknown) => void
    const storagesResolvers: Array<(v: unknown) => void> = []
    let resolveUploadPolicy!: (v: unknown) => void

    const serverU115StrmConfig = {
      strm_output_dir: '/data/strm/custom',
      strm_url_template: 'https://strm.example.com/{filename}',
      strm_follow_subtitles: true,
      lifeevent_interval_sec: 300,
      audit_12libs_cron: '0 5 * * *',
      custom_mappings: [
        {
          id: 'custom-gy-1',
          name: '光鸭电影库',
          source: 'custom',
          storage_slug: 'guangya',
          cloud_dir: '/GYMovies',
          strm_dir: '/data/strm/custom/GYMovies',
          enabled: true,
          auto_sync: true,
        },
      ],
      staging_prefixes: ['/staging-gy'],
      channel_priority: 'openapi_first',
      api_qps: 2.5,
      downurl_qps: 1.5,
      cloudguard_cooldown_min: 45,
    }

    const serverStorages = [
      { id: 'st-local', name: '本地库', type: 'local', config: {} },
      { id: 'st-115', name: '115主盘', type: 'u115', config: {} },
    ]

    vi.spyOn(api, 'get').mockImplementation((async (endpoint: string) => {
      if (endpoint === 'system/setting/CloudSuiteEnabled') return { data: { value: true } }
      if (endpoint === 'system/setting/Storages') {
        return new Promise(resolve => {
          storagesResolvers.push(resolve)
        })
      }
      if (endpoint === 'system/setting/U115StrmConfig') {
        return new Promise(resolve => {
          resolveStrmCfg = resolve
        })
      }
      if (endpoint === 'cloud115/upload-policy') {
        return new Promise(resolve => {
          resolveUploadPolicy = resolve
        })
      }
      if (endpoint === 'cloud/strm/overview') {
        return { data: { config: { strm_output_dir: '/data/strm/custom' }, total_strm: 10 } }
      }
      if (endpoint === 'system/env') return { data: {} }
      if (endpoint === 'system/setting/Cloud115Config') return { data: { value: {} } }
      if (endpoint === 'cloud/guard') return { data: { state: 'healthy', has_openapi: true, has_cookie: true } }
      if (endpoint === 'cloud/139/status') return { configured: false }
      if (endpoint === 'cloud/guangya/status') return { configured: false }
      if (endpoint === 'mediaproxy/metrics') return { enabled: false, listen_port: 8097 }
      if (endpoint === 'cloud/emby-delete-confirm' || endpoint === 'cloud/offline/tasks') return { items: [] }
      return { data: {} }
    }) as any)

    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true } as any)
    vi.spyOn(api, 'put').mockResolvedValue({ success: true } as any)

    renderCloud('/cloud?tab=settings')

    // 1. 未水合阶段：限速输入与「添加网盘」按钮均处于禁用状态；即使脚本强制触发 change，保存按钮仍被禁用且零 POST
    const apiQpsInput = (await screen.findByLabelText('目录浏览速率上限')) as HTMLInputElement
    expect(apiQpsInput).toBeDisabled()
    const addStorageBtn = screen.getByRole('button', { name: '添加网盘' })
    expect(addStorageBtn).toBeDisabled()

    fireEvent.change(apiQpsInput, { target: { value: '6' } })
    const preHydrationBar = await screen.findByRole('region', { name: '未保存更改' })
    const preHydrationSaveBtn = within(preHydrationBar).getByRole('button', { name: '保存' })
    expect(preHydrationSaveBtn).toBeDisabled()
    fireEvent.click(preHydrationSaveBtn)
    expect(postSpy).not.toHaveBeenCalled()

    // 2. 完成服务端真实水合：未改动字段（如 channel_priority=openapi_first）必须由真实服务端数据回填，绝不被首次误触阻断
    await act(async () => {
      resolveStrmCfg({ data: { value: serverU115StrmConfig } })
      for (const r of storagesResolvers) r({ data: { value: serverStorages } })
      resolveUploadPolicy({ data: { non_rapid_strategy: 'direct', check_instant_upload: true, max_upload_tasks: 2 } })
      await Promise.resolve()
    })

    await waitFor(() => {
      expect(apiQpsInput).not.toBeDisabled()
      expect(addStorageBtn).not.toBeDisabled()
    })

    // 3. 水合后展开修改 STRM 输出目录（不修改 public_url）-> 合并保存应保留全部无关字段且不携带 public_url
    fireEvent.click(screen.getByRole('button', { name: /STRM 生成与路径模板/ }))
    const strmDirInput = await screen.findByLabelText('STRM 本地输出根目录')
    expect(strmDirInput).not.toBeDisabled()
    fireEvent.change(strmDirInput, { target: { value: '/data/strm/updated' } })

    const saveBar = await screen.findByRole('region', { name: '未保存更改' })
    const saveBtn = within(saveBar).getByRole('button', { name: '保存' })
    expect(saveBtn).not.toBeDisabled()
    fireEvent.click(saveBtn)

    await waitFor(() => {
      const cfgCalls = postSpy.mock.calls.filter(([ep]) => ep === 'system/setting/U115StrmConfig')
      expect(cfgCalls).toHaveLength(1)
      const payload = cfgCalls[0][1] as Record<string, unknown>
      expect(payload.api_qps).toBe(6)
      expect(payload.strm_output_dir).toBe('/data/strm/updated')
      // 完整保留原服务端字段
      expect(payload.channel_priority).toBe('openapi_first')
      expect(payload.custom_mappings).toEqual(serverU115StrmConfig.custom_mappings)
      expect(payload.staging_prefixes).toEqual(['/staging-gy'])
      expect(payload.strm_url_template).toBe('https://strm.example.com/{filename}')
      // 未修改 public_url 时绝不提交空 public_url 覆盖后端 MP_PUBLIC_URL
      expect('public_url' in payload).toBe(false)
    })

    // 4. 水合后添加新网盘：完整保留原有本地库与 115 主盘，而不是空数组覆写
    fireEvent.click(addStorageBtn)
    const nameInput = await screen.findByLabelText('显示名称')
    fireEvent.change(nameInput, { target: { value: '光鸭主盘' } })
    fireEvent.click(screen.getByRole('button', { name: /保存存储/ }))

    await waitFor(() => {
      const storageCalls = postSpy.mock.calls.filter(([ep]) => ep === 'system/setting/Storages')
      expect(storageCalls).toHaveLength(1)
      const list = storageCalls[0][1] as Array<{ name: string }>
      expect(list.map(x => x.name)).toEqual(['本地库', '115主盘', '光鸭主盘'])
    })
  })

  it('GY-27: 光鸭离线队列按后端统一协议渲染 state/status_label/retryable，支持一键重试失败与单条重试', async () => {
    const tasks = [
      { task_id: 't-0', file_name: 'Queued.mkv', total_size: 1024, status: 0, state: 'queued', status_label: '排队中', retryable: false, progress: 0 },
      { task_id: 't-1', file_name: 'Running.mkv', total_size: 2048, status: 1, state: 'running', status_label: '下载中', retryable: false, progress: 45 },
      { task_id: 't-2', file_name: 'Completed.mkv', total_size: 4096, status: 2, state: 'completed', status_label: '已完成', retryable: false, progress: 100 },
      { task_id: 't-3', file_name: 'Failed3.mkv', total_size: 1024, status: 3, state: 'failed', status_label: '失败', retryable: true, progress: 35 },
      { task_id: 't-4', file_name: 'Cancelled4.mkv', total_size: 2048, status: 4, state: 'cancelled', status_label: '已取消', retryable: false, progress: 80 },
      { task_id: 't-5', file_name: 'Partial5.mkv', total_size: 3072, status: 5, state: 'partial', status_label: '部分完成', retryable: true, progress: 60 },
      // 兼容仅有 status/status_text 的旧响应形态（status=-1 -> failed & retryable=true）
      { task_id: 't-neg1', file_name: 'LegacyFailedNeg1.mkv', total_size: 512, status: -1, status_text: '失败', progress: 15 },
    ]

    vi.spyOn(api, 'get').mockImplementation((async (endpoint: string) => {
      switch (endpoint) {
        case 'system/setting/CloudSuiteEnabled':
          return { data: { value: true } }
        case 'system/setting/Storages':
          return { data: { value: [] } }
        case 'cloud/guard':
          return { state: 'unconfigured', tripped: false }
        case 'cloud/139/status':
          return { configured: false }
        case 'cloud/guangya/status':
          return { configured: true, healthy: true, user_name: '光鸭用户' }
        case 'cloud/guangya/offline/tasks':
          return { success: true, configured: true, tasks, total: tasks.length }
        case 'cloud/offline/tasks':
        case 'cloud/emby-delete-confirm':
          return { items: [] }
        case 'mediaproxy/metrics':
          return { enabled: false }
        default:
          return { data: { value: {} } }
      }
    }) as any)

    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true, message: '已重试' } as any)

    renderCloud('/cloud')
    fireEvent.click(await screen.findByRole('radio', { name: '光鸭' }))

    await screen.findByText('Completed.mkv')
    expect(screen.getByText('排队中')).toBeInTheDocument()
    expect(screen.getByText('下载中')).toBeInTheDocument()
    expect(screen.getByText('已完成')).toBeInTheDocument()
    expect(screen.getByText('已取消')).toBeInTheDocument()
    expect(screen.getByText('部分完成')).toBeInTheDocument()

    // 1. status=2 (completed) 渲染绿色 ok 进度条
    const completedBar = Array.from(document.querySelectorAll<HTMLElement>('[style*="width"]')).find(
      el => el.style.width === '100%',
    )
    expect(completedBar?.className).toContain('bg-[var(--status-ok)]')

    // 2. status=3 (failed) 渲染红色 err 进度条
    const failedBar = Array.from(document.querySelectorAll<HTMLElement>('[style*="width"]')).find(
      el => el.style.width === '35%',
    )
    expect(failedBar?.className).toContain('bg-[var(--status-err)]')

    // 3. status=4 (cancelled) 绝不误渲染为绿色 ok 进度条
    const cancelledBar = Array.from(document.querySelectorAll<HTMLElement>('[style*="width"]')).find(
      el => el.style.width === '80%',
    )
    expect(cancelledBar?.className).not.toContain('bg-[var(--status-ok)]')

    // 4. status=5 (partial) 渲染警告色 warn 进度条
    const partialBar = Array.from(document.querySelectorAll<HTMLElement>('[style*="width"]')).find(
      el => el.style.width === '60%',
    )
    expect(partialBar?.className).toContain('bg-[var(--status-warn)]')

    // 5. 顶栏「重试失败」按钮可见，点击发送 {} 一键重试全部可重试任务
    const retryAllBtn = screen.getByRole('button', { name: /重试失败/ })
    fireEvent.click(retryAllBtn)
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith('cloud/guangya/offline/retry', {})
    })

    // 6. 单条重试按钮仅在 retryable 任务（t-3 / t-5 / t-neg1）上显示，cancelled(t-4) 与 completed(t-2) 不显示
    expect(screen.getByRole('button', { name: '重试任务 Failed3.mkv' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '重试任务 Partial5.mkv' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '重试任务 LegacyFailedNeg1.mkv' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '重试任务 Cancelled4.mkv' })).toBeNull()
    expect(screen.queryByRole('button', { name: '重试任务 Completed.mkv' })).toBeNull()

    fireEvent.click(screen.getByRole('button', { name: '重试任务 Failed3.mkv' }))
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith('cloud/guangya/offline/retry', { task_ids: ['t-3'] })
    })
  })

  it('GY-63: 光鸭云添加任务查询返回 success=false 时展示明确错误态与重试按钮，重试后正常恢复', async () => {
    let shouldFail = true

    vi.spyOn(api, 'get').mockImplementation((async (endpoint: string) => {
      if (endpoint === 'system/setting/CloudSuiteEnabled') return { data: { value: true } }
      if (endpoint === 'system/setting/Storages') return { data: { value: [] } }
      if (endpoint === 'cloud/guard') return { data: { state: 'unconfigured' } }
      if (endpoint === 'cloud/139/status') return { configured: false }
      if (endpoint === 'cloud/guangya/status') return { configured: true, healthy: true, user_name: '光鸭用户' }
      if (endpoint === 'cloud/guangya/offline/tasks') {
        if (shouldFail) {
          return {
            success: false,
            configured: true,
            message: '光鸭云添加接口返回错误: token expired',
            tasks: [],
            total: 0,
          }
        }
        return {
          success: true,
          configured: true,
          tasks: [
            { task_id: 'gy-ok-1', file_name: 'Recovered.mkv', total_size: 4096, status: 2, state: 'completed', status_label: '已完成', retryable: false, progress: 100 },
          ],
          total: 1,
        }
      }
      if (endpoint === 'mediaproxy/metrics') return { enabled: false, listen_port: 8097 }
      if (endpoint === 'cloud/offline/tasks' || endpoint === 'cloud/emby-delete-confirm') return { items: [] }
      return { data: {} }
    }) as any)

    renderCloud('/cloud')
    await screen.findByText('光鸭用户')
    fireEvent.click(screen.getByRole('radio', { name: '光鸭' }))

    // 必须渲染错误态与具体错误文案，而不是误报「暂无光鸭云添加任务」
    expect(await screen.findByText('加载光鸭云添加任务失败')).toBeInTheDocument()
    expect(screen.getByText(/token expired/)).toBeInTheDocument()
    expect(screen.queryByText('暂无光鸭云添加任务')).toBeNull()

    // 恢复正常后点击重试，展示任务列表
    shouldFail = false
    fireEvent.click(screen.getByRole('button', { name: /重试|重新加载/ }))
    expect(await screen.findByText('Recovered.mkv')).toBeInTheDocument()
  })

  it('GY-61: StrmManagementTab 删光第 2 页最后一条记录后自动回退到第 1 页并恢复展示第 1 页记录', async () => {
    const page1Items = Array.from({ length: 20 }, (_, idx) => ({
      id: idx + 1,
      media_rel_path: `Movies/Movie-${idx + 1}.strm`,
      cloud_path: `/guangya/Movie-${idx + 1}.mkv`,
      source: 'guangya',
      file_size: 1024 * (idx + 1),
      mediainfo_status: 'ready',
    }))
    let page2Items = [
      {
        id: 21,
        media_rel_path: 'Movies/Guangya-Last-On-Page2.strm',
        cloud_path: '/guangya/Guangya-Last-On-Page2.mkv',
        source: 'guangya',
        file_size: 2048,
        mediainfo_status: 'ready',
      },
    ]

    vi.spyOn(api, 'get').mockImplementation((async (endpoint: string, params?: Record<string, unknown>) => {
      if (endpoint === 'cloud/strm/overview') {
        return {
          data: {
            config: { strm_output_dir: '/media/strm' },
            mappings: [],
            custom_mappings: [],
            total_strm: page1Items.length + page2Items.length,
            mediainfo_ready: page1Items.length + page2Items.length,
            mediainfo_pending: 0,
            mediainfo_failed: 0,
          },
        }
      }
      if (endpoint === 'cloud/strm/audit') return { libraries: [] }
      if (endpoint === 'cloud/strm/records') {
        const offset = Number(params?.offset || 0)
        if (offset === 0) return { items: [...page1Items, ...page2Items].slice(0, 21) }
        if (offset === 20) return { items: page2Items }
        return { items: [] }
      }
      return {}
    }) as any)

    vi.spyOn(api, 'post').mockImplementation((async (endpoint: string, body?: any) => {
      if (endpoint === 'cloud/strm/records/action' && body?.action === 'delete') {
        page2Items = []
        return { success: true, message: '已安全删除 STRM' }
      }
      return { success: true }
    }) as any)

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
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

    expect(await screen.findByText('Movie-1.strm')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '下一页' }))
    expect(await screen.findByText('Guangya-Last-On-Page2.strm')).toBeInTheDocument()

    // 删除第 2 页最后一条记录并确认
    fireEvent.click(screen.getByRole('button', { name: '删除本地 STRM' }))
    fireEvent.click(await screen.findByRole('button', { name: '删除 STRM' }))

    // 自动回退到第 1 页并恢复展示第 1 页数据，绝不死锁空页
    expect(await screen.findByText('Movie-1.strm')).toBeInTheDocument()
    expect(screen.getByText(/第 1 页/)).toBeInTheDocument()
    expect(screen.queryByText('暂无 STRM 记录')).toBeNull()
  })
})
