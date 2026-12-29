import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { TooltipProvider } from '@/design-system'
import { api } from '@/lib/api/client'
import { useAuthStore } from '@/stores/authStore'
import { DirectoryCard } from './SettingCards'
import { StorageModal } from './SettingModals'
import SettingsPage from './SettingsPage'
import type { StorageConf, TransferDirectoryConf } from './settingsTypes'

const TEST_STORAGES: StorageConf[] = [
  { id: 'st-local', name: '本地存储', type: 'local', config: {} },
  { id: 'st-guangya', name: '光鸭云盘', type: 'guangya', config: { refresh_token: 'rt-1' } },
]

function mockSettingsPageGet(overrides?: Partial<Record<string, unknown>>) {
  return vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
    if (path === 'system/env') {
      return { data: { APP_DOMAIN: '', API_TOKEN: '', GITHUB_TOKEN: '' } } as never
    }
    if (path === 'system/settings/batch') {
      return {
        success: true,
        data: {
          values: {
            Downloaders: [],
            MediaServers: [],
            Storages: TEST_STORAGES,
            U115StrmConfig: {},
            Cloud115Config: {},
            ExtModelConfig: {},
            Notifications: [],
            Directories: [
              {
                name: '光鸭媒体目录',
                storage: 'local',
                download_path: '/downloads/gy',
                monitor_type: 'manual',
                transfer_type: 'copy',
                library_storage: 'guangya',
                library_path: '/GuangyaOld',
                strm_output_dir: '/media/strm',
              },
            ],
            CustomIdentifiers: '',
            CustomReleaseGroups: '',
            WordsSyncSources: '',
            TransferExcludeTags: [],
            TransferExcludeWords: '',
            StructuredFilterProfiles: [],
            CustomFilterRules: [],
            IndexerSites: [],
            RssSites: [],
            NotificationSwitchs: [],
            SubscribeCategoryRules: [],
            SubscribeDownloadBackfill: [],
            SiteNetwork: {},
            TransferMediaInfoProbe: true,
            FilterSubscribeStrategy: {},
            SearchFilterRuleGroups: [],
            SubscribeFilterRuleGroups: [],
            BestVersionFilterRuleGroups: [],
            NotificationTemplates: {},
            CloudSuiteEnabled: true,
            ...overrides,
          },
        },
      } as never
    }
    if (path === 'mediaproxy/config') return { data: {} } as never
    if (path === 'media/category/config') return { data: { movie_order: [], tv_order: [] } } as never
    if (path === 'dashboard/storage') return null as never
    return null as never
  })
}

describe('GY-4B 设置中心光鸭目录边界 / 切 Tab 保稿 / 清除凭据 / 缓存失效正向回归', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
    useAuthStore.setState({
      token: 'tok-admin',
      user: { id: 1, name: 'admin', is_superuser: true },
      hydrated: true,
    })
  })

  afterEach(() => {
    cleanup()
    useAuthStore.getState().resetSession()
  })

  it('GY-64: DirectoryCard 严格拦截光鸭使用硬链/软链并提供一键改为复制，且切入光鸭时自动纠正默认 link', async () => {
    const onSave = vi.fn().mockResolvedValue(true)
    const dir: TransferDirectoryConf = {
      name: '光鸭同盘整理',
      storage: 'guangya',
      download_path: '/待整理',
      monitor_type: 'manual',
      transfer_type: 'link',
      library_storage: 'guangya',
      library_path: '/媒体库',
      strm_output_dir: '/media/strm',
    }

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <DirectoryCard
            directory={dir}
            index={0}
            storages={TEST_STORAGES}
            defaultExpanded
            onSave={onSave}
            onDelete={vi.fn()}
          />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    // 必须渲染告警且禁用保存目录
    const alert = screen.getByRole('alert')
    expect(alert.textContent).toContain('不支持硬链接或软链接')
    const saveBtn = screen.getByRole('button', { name: /保存目录/ })
    expect(saveBtn).toBeDisabled()
    fireEvent.click(saveBtn)
    expect(onSave).not.toHaveBeenCalled()

    // 点击「改为复制」后告警解除、可正常保存
    fireEvent.click(screen.getByRole('button', { name: '改为复制' }))
    expect(saveBtn).toBeEnabled()
    fireEvent.click(saveBtn)
    await waitFor(() => expect(onSave).toHaveBeenCalledTimes(1))
    expect(onSave.mock.calls[0][0]).toMatchObject({
      storage: 'guangya',
      library_storage: 'guangya',
      transfer_type: 'copy',
    })
  })

  it('GY-65: SettingsPage 切换 Tab 后保留未保存的 DirectoryCard 光鸭目录规则草稿', async () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    mockSettingsPageGet()

    render(
      <QueryClientProvider client={qc}>
        <TooltipProvider>
          <MemoryRouter initialEntries={['/settings?tab=directory']}>
            <SettingsPage />
          </MemoryRouter>
        </TooltipProvider>
      </QueryClientProvider>,
    )

    // 展开目录卡片并修改光鸭目标路径为 /GuangyaEdited（未保存）
    const expandBtn = await screen.findByRole('button', { name: '展开目录配置' })
    fireEvent.click(expandBtn)
    const destInput = await screen.findByDisplayValue('/GuangyaOld')
    fireEvent.change(destInput, { target: { value: '/GuangyaEdited' } })

    expect(await screen.findByRole('button', { name: '全部保存' })).toBeInTheDocument()

    // 切换到「系统」Tab 再切回「存储 & 目录」Tab
    const tablist = screen.getByRole('tablist')
    fireEvent.click(within(tablist).getByRole('tab', { name: /系统/ }))
    await screen.findByText('基础设置')
    // 切到其他 Tab 时未保存底栏仍应保持感知
    expect(screen.getByRole('button', { name: '全部保存' })).toBeInTheDocument()

    fireEvent.click(within(tablist).getByRole('tab', { name: /存储 & 目录/ }))
    expect(await screen.findByRole('button', { name: '全部保存' })).toBeInTheDocument()

    const expandBtnAfter = await screen.findByRole('button', { name: '展开目录配置' })
    fireEvent.click(expandBtnAfter)
    expect(await screen.findByDisplayValue('/GuangyaEdited')).toBeInTheDocument()
  })

  it('GY-66: StorageModal 清除 guangya 凭据后同步更新 baselineJson，点击取消直接关闭不误报未保存拦截', async () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'storage/usage/guangya') {
        return { configured: true, user_name: '光鸭测试号', user_id_masked: 'gy***01' } as never
      }
      return null as never
    })
    const deleteSpy = vi.spyOn(api, 'delete').mockResolvedValue({ success: true, message: '已清除光鸭云盘凭据' } as never)

    const onOpenChange = vi.fn()
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <StorageModal
            open
            isNew={false}
            storageScope="cloud"
            initial={{
              id: 'st-gy',
              name: '光鸭云盘',
              type: 'guangya',
              config: { refresh_token: 'rt-secret', access_token: 'at-secret', user_name: '光鸭测试号' },
            }}
            onOpenChange={onOpenChange}
            onSave={vi.fn()}
          />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    fireEvent.click(await screen.findByRole('button', { name: /清除凭据/ }))
    fireEvent.click(await screen.findByRole('button', { name: '确认清除' }))

    await waitFor(() => {
      expect(deleteSpy).toHaveBeenCalledWith('cloud/guangya/auth')
    })

    // 点击取消应直接关闭弹窗，不弹出「放弃未保存的更改？」确认框
    fireEvent.click(screen.getByRole('button', { name: '取消' }))
    expect(onOpenChange).toHaveBeenCalledWith(false)
    expect(screen.queryByRole('heading', { name: '放弃未保存的更改？' })).toBeNull()
  })

  it('GY-60: SettingsPage 保存存储配置后同步失效 storage/usage 与 guangya status/offline 缓存', async () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const invalidateSpy = vi.spyOn(qc, 'invalidateQueries')
    mockSettingsPageGet()
    vi.spyOn(api, 'post').mockResolvedValue({ success: true } as never)

    render(
      <QueryClientProvider client={qc}>
        <TooltipProvider>
          <MemoryRouter initialEntries={['/settings?tab=directory']}>
            <SettingsPage />
          </MemoryRouter>
        </TooltipProvider>
      </QueryClientProvider>,
    )

    const editStorageBtn = await screen.findByRole('button', { name: /编辑存储|本地存储/ })
    fireEvent.click(editStorageBtn)
    const dialog = await screen.findByRole('dialog')
    const nameInput = within(dialog).getByLabelText(/显示名称/)
    fireEvent.change(nameInput, { target: { value: '本地主盘' } })
    fireEvent.click(within(dialog).getByRole('button', { name: /保存存储/ }))

    await waitFor(() => {
      const keys = invalidateSpy.mock.calls.map(c => (c[0] as { queryKey?: unknown[] })?.queryKey)
      expect(keys).toContainEqual(['storage', 'usage'])
      expect(keys).toContainEqual(['cloud', 'guangya', 'status'])
      expect(keys).toContainEqual(['cloud', 'guangya', 'offline'])
    })
  })
})
