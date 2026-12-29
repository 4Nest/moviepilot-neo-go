import { MemoryRouter } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { api, ApiError } from '@/lib/api/client'
import { toast } from '@/design-system'
import PluginsPage from '@/features/plugins/PluginsPage'
import { useAuthStore } from '@/stores/authStore'

function renderPluginsPage() {
  const qc = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
  return render(
    <QueryClientProvider client={qc}>
      <MemoryRouter>
        <PluginsPage />
      </MemoryRouter>
    </QueryClientProvider>,
  )
}

const SAMPLE_INSTALLED = [
  {
    id: 'healthy-demo',
    name: '示例插件',
    version: '1.0.0',
    author: 'DemoAuthor',
    description: '正常运行的测试插件',
    enabled: true,
    state: 'running',
    trust_level: 'official',
    grant_status: 'granted',
    permissions: [],
    granted_permissions: [],
    pending_permissions: [],
    missing_binaries: [],
    can_rollback: false,
    backup_versions: [],
  },
]

const SAMPLE_DIAGNOSTICS = [
  {
    directory: 'legacy-json-plugin',
    code: 'incompatible_manifest',
    expected: 'manifest.yaml (Neo-Go Plugin API v1 binary manifest)',
    detected: ['manifest.json', 'api_version=2', 'python_entrypoint'],
    reason: '检测到不兼容的插件清单 manifest.json（特征：api_version=2, python_entrypoint）；Neo-Go 仅支持 Plugin API v1 的 manifest.yaml 二进制插件，已拒绝加载',
    suggestion: '请移除不兼容插件目录，或安装提供标准 manifest.yaml（api_version: 1, runtime: binary）的 Neo-Go 插件。',
    detected_at: '2026-12-29T04:00:00Z',
  },
  {
    directory: 'empty-plugin-dir',
    code: 'missing_manifest',
    expected: 'manifest.yaml (Neo-Go Plugin API v1 binary manifest)',
    detected: ['missing_manifest_yaml'],
    reason: '插件目录缺少 manifest.yaml，无法按 Neo-Go Plugin API v1 二进制插件契约加载，已跳过',
    suggestion: '请确认该目录是否为合法的 Neo-Go 插件（根目录需包含 manifest.yaml），或将其移出 plugins 目录。',
    detected_at: '2026-12-29T04:00:00Z',
  },
]

describe('Issue #504: 插件管理页发现诊断告警集成', () => {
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
    useAuthStore.setState({ token: null, user: null, hydrated: false })
  })

  it('管理员存在异常目录诊断时展示目录名、原因、期望清单、检测特征与修复建议，并支持折叠/展开', async () => {
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'plugin/installed') return SAMPLE_INSTALLED
      if (path === 'plugin/diagnostics') {
        return { success: true, data: { diagnostics: SAMPLE_DIAGNOSTICS } }
      }
      return []
    })

    renderPluginsPage()

    expect(await screen.findByText('示例插件')).toBeInTheDocument()
    const region = await screen.findByRole('region', { name: '插件目录发现诊断' })
    expect(region).toBeInTheDocument()
    expect(screen.getByText('2 项告警')).toBeInTheDocument()
    expect(screen.getByText('legacy-json-plugin')).toBeInTheDocument()
    expect(screen.getByText('empty-plugin-dir')).toBeInTheDocument()
    expect(screen.getByText('清单不兼容')).toBeInTheDocument()
    expect(screen.getByText('缺少清单')).toBeInTheDocument()
    expect(screen.getByText('manifest.json')).toBeInTheDocument()
    expect(screen.getByText('python_entrypoint')).toBeInTheDocument()
    expect(screen.getByText(/检测到不兼容的插件清单 manifest\.json/)).toBeInTheDocument()
    expect(screen.getByText(/请移除不兼容插件目录/)).toBeInTheDocument()
    expect(screen.getByText(/请确认该目录是否为合法的 Neo-Go 插件/)).toBeInTheDocument()

    // 收起后再展开
    fireEvent.click(screen.getByRole('button', { name: '收起' }))
    expect(screen.queryByRole('list', { name: '异常插件目录列表' })).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '展开详情' }))
    expect(screen.getByRole('list', { name: '异常插件目录列表' })).toBeInTheDocument()
  })

  it('诊断列表为空时完全不渲染告警面板（零占位）', async () => {
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'plugin/installed') return SAMPLE_INSTALLED
      if (path === 'plugin/diagnostics') {
        return { success: true, data: { diagnostics: [] } }
      }
      return []
    })

    renderPluginsPage()

    expect(await screen.findByText('示例插件')).toBeInTheDocument()
    expect(screen.queryByRole('region', { name: '插件目录发现诊断' })).not.toBeInTheDocument()
  })

  it('非管理员不请求诊断接口且不渲染告警面板', async () => {
    useAuthStore.setState({
      token: 'tok-member',
      user: { id: 2, name: 'member', is_superuser: false },
      hydrated: true,
    })

    const getSpy = vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'plugin/installed') return SAMPLE_INSTALLED
      return []
    })

    renderPluginsPage()

    expect(await screen.findByText('示例插件')).toBeInTheDocument()
    expect(screen.queryByRole('region', { name: '插件目录发现诊断' })).not.toBeInTheDocument()

    // 点击顶栏刷新按钮时同样不请求诊断接口
    fireEvent.click(screen.getByRole('button', { name: '刷新插件列表' }))
    await waitFor(() => {
      expect(getSpy.mock.calls.filter(([p]) => p === 'plugin/installed').length).toBeGreaterThanOrEqual(2)
    })
    expect(getSpy.mock.calls.some(([p]) => p === 'plugin/diagnostics')).toBe(false)
  })

  it('诊断接口返回 403 时静默忽略、不弹错误 toast 且不阻塞已安装插件列表渲染', async () => {
    const errToastSpy = vi.spyOn(toast, 'error')
    const warnToastSpy = vi.spyOn(toast, 'warning')

    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'plugin/installed') return SAMPLE_INSTALLED
      if (path === 'plugin/diagnostics') {
        throw new ApiError('权限不足，无法执行该操作', 403)
      }
      return []
    })

    renderPluginsPage()

    expect(await screen.findByText('示例插件')).toBeInTheDocument()
    await waitFor(() => {
      expect(screen.queryByRole('region', { name: '插件目录发现诊断' })).not.toBeInTheDocument()
    })
    expect(errToastSpy).not.toHaveBeenCalled()
    expect(warnToastSpy).not.toHaveBeenCalled()
  })

  it('点击重新扫描或顶栏刷新会透传 refresh=true 重载诊断并同步更新告警区与插件列表', async () => {
    let diagnosticsState = [...SAMPLE_DIAGNOSTICS]

    const getSpy = vi.spyOn(api, 'get').mockImplementation(async (path: string, params?: Record<string, unknown>) => {
      if (path === 'plugin/installed') return SAMPLE_INSTALLED
      if (path === 'plugin/diagnostics') {
        if (params?.refresh === 'true') {
          diagnosticsState = []
        }
        return { success: true, data: { diagnostics: diagnosticsState } }
      }
      return []
    })

    renderPluginsPage()

    expect(await screen.findByRole('region', { name: '插件目录发现诊断' })).toBeInTheDocument()
    expect(screen.getByText('legacy-json-plugin')).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: '重新扫描插件目录' }))

    await waitFor(() => {
      expect(getSpy).toHaveBeenCalledWith(
        'plugin/diagnostics',
        { refresh: 'true' },
        expect.objectContaining({
          skipForbiddenToast: true,
          skipAuthRedirect: true,
          cache: 'no-store',
        }),
      )
    })

    await waitFor(() => {
      expect(screen.queryByRole('region', { name: '插件目录发现诊断' })).not.toBeInTheDocument()
    })
    expect(getSpy.mock.calls.filter(([p]) => p === 'plugin/installed').length).toBeGreaterThanOrEqual(2)
  })
})
