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
import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { TooltipProvider } from '@/design-system'
import { api } from '@/lib/api/client'
import { useUIStore } from '@/stores/uiStore'
import { Cloud115Widget, OpsStatusStrip, RecentImportsWidget } from '@/features/dashboard/DashboardWidgets'
import { getStageBadgeMeta } from '@/features/history/transferQueueUtils'
import { resolveLogTroubleshootingHint } from '@/features/logs/logTroubleshooting'
import { StrmManagementTab } from './StrmManagementTab'

function wrap(ui: React.ReactNode, qc?: QueryClient) {
  const client = qc ?? new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return (
    <QueryClientProvider client={client}>
      <TooltipProvider delayDuration={0}>
        <MemoryRouter>{ui}</MemoryRouter>
      </TooltipProvider>
    </QueryClientProvider>
  )
}

describe('Google Drive 仪表盘无限容量、STRM 管理、队列状态与日志排障回归测试', () => {
  beforeEach(() => {
    memoryStorage.clear()
    useUIStore.setState({ privacyMode: false })
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
  })

  it('DashboardWidgets 对 Shared Drive total=0, unlimited=true 安全渲染无限制且零 NaN%', () => {
    const view1 = render(
      wrap(
        <>
          <OpsStatusStrip
            activeSubCount={2}
            totalSubCount={5}
            activeDownloadCount={1}
            failedSiteCount={0}
            storage={{ total_storage: 1000, used_storage: 250 } as any}
            cloudGDrive={{
              configured: true,
              healthy: true,
              unlimited: true,
              total: 0,
              used: 5368709120,
              used_format: '5.00 GB',
              drive_id: '0AA_SHARED_DRIVE',
            }}
          />
          <Cloud115Widget
            loading={false}
            account={{ configured: false }}
            guard={{ state: 'unconfigured' }}
            cloudGDrive={{
              configured: true,
              healthy: true,
              auth_mode: 'service_account',
              delivery_mode: 'proxy_stream',
              user_name: 'Media Team SA',
              unlimited: true,
              total: 0,
              used: 5368709120,
              used_format: '5.00 GB',
              drive_id: '0AA_SHARED_DRIVE',
              sa_pool_status: { total: 4, available: 3, cooling: 1 },
            }}
          />
        </>,
      ),
    )

    expect(screen.getByRole('heading', { name: 'Google Drive' })).toBeInTheDocument()
    expect(screen.getByText('Media Team SA')).toBeInTheDocument()
    expect(screen.getByText('流式代理')).toBeInTheDocument()
    expect(screen.getByText(/SA 池 \(3\/4\)/)).toBeInTheDocument()
    expect(screen.getAllByText(/无限制/).length).toBeGreaterThanOrEqual(2)
    expect(document.body.textContent).not.toContain('NaN')
    expect(document.body.textContent).not.toContain('Infinity')
    view1.unmount()

    // 异常健康态下渲染告警条
    render(
      wrap(
        <Cloud115Widget
          loading={false}
          account={{ configured: false }}
          guard={{ state: 'unconfigured' }}
          cloudGDrive={{
            configured: true,
            healthy: false,
            error: '代理配置非法：Fail-Closed 已阻止直连',
            user_name: 'Broken GD',
            total: 1000,
            used: 100,
          }}
        />,
      ),
    )
    expect(screen.getByRole('alert')).toHaveTextContent('代理配置非法：Fail-Closed 已阻止直连')
  })

  it('StrmManagementTab 正确展示 gdrive 同步映射并支持在添加目录弹窗选择 Google Drive', async () => {
    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'cloud/strm/overview') {
        return {
          data: {
            config: { strm_output_dir: '/media/strm', emby_servers: [] },
            mappings: [
              {
                id: 'gd-map-1',
                name: 'GD 4K 电影库',
                source: 'custom',
                storage_slug: 'gdrive',
                cloud_dir: '/Movies',
                strm_dir: '/media/strm/Movies',
                enabled: true,
                auto_sync: true,
              },
            ],
            custom_mappings: [],
            total_strm: 12,
            mediainfo_ready: 12,
          },
        }
      }
      if (url === 'cloud/strm/audit') return { libraries: [] }
      if (url === 'cloud/strm/records') return { items: [] }
      return {}
    }) as any)

    render(
      wrap(
        <StrmManagementTab
          onOpenCleanOrphan={vi.fn()}
          onTriggerLifeEvent={vi.fn()}
          lifeEventPending={false}
          onTriggerAudit={vi.fn()}
          auditPending={false}
        />,
      ),
    )

    expect(await screen.findByText('GD 4K 电影库')).toBeInTheDocument()
    expect(screen.getByText('Google Drive')).toBeInTheDocument()

    // 打开添加同步目录弹窗并确认可选 Google Drive
    fireEvent.click(screen.getByRole('button', { name: /添加目录/ }))
    const storageSelect = await screen.findByLabelText('所属云盘')
    fireEvent.click(storageSelect)
    expect(await screen.findByRole('option', { name: 'Google Drive' })).toBeInTheDocument()
  })

  it('上传队列阶段文案与日志排障引导正确识别 Google Drive', () => {
    expect(getStageBadgeMeta({ key: '1', dest_storage: 'gdrive', state: 'uploading' }).label).toBe('Google Drive 上传中')
    expect(getStageBadgeMeta({ key: '2', dest_storage: 'gdrive', state: 'hashing' }).label).toBe('准备断点续传校验')

    const hint = resolveLogTroubleshootingHint({
      scope: 'cloudgdrive',
      msg: 'oauth2.googleapis.com request failed',
    } as any)
    expect(hint?.actionLabel).toBe('检查 Google Drive')
    expect(hint?.to).toBe('/cloud')
  })

  it('GD-50: RecentImportsWidget 将 dest_storage 为 gdrive 及其别名的云上传记录正确标为 Google Drive，而非 115', () => {
    render(
      wrap(
        <RecentImportsWidget
          loading={false}
          items={[
            {
              id: 101,
              title: 'GD主标识电影',
              type: '电影',
              dest_storage: 'gdrive',
              cloud_uploaded: true,
              status: true,
              date: '2026-12-31 12:00:00',
              date_ts: 1798737600,
            },
            {
              id: 102,
              title: 'GD别名电影',
              type: '电影',
              dest_storage: 'google_drive',
              cloud_uploaded: true,
              status: true,
              date: '2026-12-31 12:01:00',
              date_ts: 1798737660,
            },
            {
              id: 103,
              title: 'GD短别名电影',
              type: '电影',
              dest_storage: 'gd',
              cloud_uploaded: true,
              status: true,
              date: '2026-12-31 12:02:00',
              date_ts: 1798737720,
            },
            {
              id: 104,
              title: '115对照电影',
              type: '电影',
              dest_storage: 'u115',
              cloud_uploaded: true,
              status: true,
              date: '2026-12-31 12:03:00',
              date_ts: 1798737780,
            },
          ]}
        />,
      ),
    )

    for (const title of ['GD主标识电影', 'GD别名电影', 'GD短别名电影']) {
      const rowContainer = screen.getByText(title).closest('.grid')
      expect(rowContainer?.textContent).toContain('Google Drive')
      expect(rowContainer?.textContent).not.toContain('· 115')
    }
    const row115 = screen.getByText('115对照电影').closest('.grid')
    expect(row115?.textContent).toContain('115')
  })
})
