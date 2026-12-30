import { afterEach, describe, expect, it, vi } from 'vitest'
import { ApiError, api } from '@/lib/api/client'
import {
  PLUGIN_CONFIG_CONFLICT_MESSAGE,
  computeCatalogAddedPermissions,
  describePermission,
  fetchPluginCatalog,
  formatConfigIfMatch,
  getInstalledPlugin,
  isHighRiskPermission,
  isPluginConfigConflictError,
  listInstalledPlugins,
  listPluginDiscoveryDiagnostics,
  savePluginConfig,
} from '@/api/plugins'

afterEach(() => {
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

describe('Issue #485: fetchPluginCatalog 过滤空白条目并保留插件源错误信息', () => {
  it('对象响应中过滤 id 或 version 为空白的无效条目，并完整保留 registries[].error', async () => {
    vi.spyOn(api, 'get').mockResolvedValueOnce({
      success: true,
      data: {
        platform: 'linux/amd64',
        core_version: 'v1.0.16',
        registries: [
          {
            registry_id: 'official',
            registry_name: '官方插件源',
            url: 'https://example.invalid/official/registry.json',
            trust_level: 'official',
            fetched_via_proxy: false,
            verified: true,
            plugin_count: 1,
          },
          {
            registry_id: 'third-party-bad',
            registry_name: '非标准插件源',
            url: 'https://example.invalid/third-party/plugins.json',
            trust_level: 'community',
            fetched_via_proxy: false,
            verified: false,
            plugin_count: 0,
            error: '插件源 third-party-bad 不符合 Neo-Go Registry Schema: 不支持或缺失的 schema_version: 0',
          },
        ],
        plugins: [
          {
            id: 'mock-plugin',
            name: '示例插件',
            version: '1.0.0',
            registry_id: 'official',
            registry_name: '官方插件源',
            trust_level: 'official',
          },
          {
            id: '',
            name: '空白 ID 条目',
            version: '1.0.0',
            registry_id: 'third-party-bad',
          },
          {
            id: '   ',
            name: '纯空格 ID 条目',
            version: '1.0.0',
            registry_id: 'third-party-bad',
          },
          {
            id: 'missing-ver',
            name: '缺失版本条目',
            version: '   ',
            registry_id: 'third-party-bad',
          },
          {
            registry_id: 'third-party-bad',
            compatible: false,
            compat_reason: '不支持的 api_version: 0',
          },
        ],
      },
    })

    const res = await fetchPluginCatalog({ refresh: true })
    expect(res.items).toHaveLength(1)
    expect(res.items[0].id).toBe('mock-plugin')
    expect(res.items[0].version).toBe('1.0.0')

    expect(res.registries).toHaveLength(2)
    expect(res.registries[0].error).toBeUndefined()
    expect(res.registries[1].registry_id).toBe('third-party-bad')
    expect(res.registries[1].plugin_count).toBe(0)
    expect(res.registries[1].error).toContain('Neo-Go Registry Schema')
  })

  it('数组直返响应同样过滤空 id 或空 version 条目', async () => {
    vi.spyOn(api, 'get').mockResolvedValueOnce([
      { id: 'valid-plugin', name: '有效插件', version: '2.1.0' },
      { id: '', version: '' },
      { id: 'no-version', name: '无版本插件', version: '' },
    ])

    const res = await fetchPluginCatalog()
    expect(res.items).toHaveLength(1)
    expect(res.items[0].id).toBe('valid-plugin')
    expect(res.items[0].version).toBe('2.1.0')
  })
})

describe('Issue #457: net:fetch 权限目录与风险分级一致性', () => {
  it('net:fetch 在前端权限目录中定级为 medium 且非高危', () => {
    const desc = describePermission('net:fetch')
    expect(desc.permission).toBe('net:fetch')
    expect(desc.name).toBe('外发公网 HTTP 请求')
    expect(desc.risk).toBe('medium')
    expect(desc.high_risk).toBe(false)
    expect(desc.description).toContain('SSRF')
    expect(desc.description).toContain('Cookie')
    expect(isHighRiskPermission('net:fetch')).toBe(false)
  })

  it('metadata:read 保持 low 风险且与 net:fetch、site:fetch 语义边界分离', () => {
    const metaDesc = describePermission('metadata:read')
    expect(metaDesc.risk).toBe('low')
    expect(metaDesc.high_risk).toBe(false)
    expect(metaDesc.description).not.toContain('net/fetch')
    expect(metaDesc.description).not.toContain('net:fetch')

    const siteFetchDesc = describePermission('site:fetch')
    expect(siteFetchDesc.risk).toBe('high')
    expect(siteFetchDesc.high_risk).toBe(true)
    expect(isHighRiskPermission('site:fetch')).toBe(true)
  })
})

describe('Issue #469: storage:move 独立高危权限目录与边界一致性', () => {
  it('storage:move 在前端权限目录中定级为 high 且标记为高危', () => {
    const desc = describePermission('storage:move')
    expect(desc.permission).toBe('storage:move')
    expect(desc.name).toBe('受控移动本地存储文件与目录')
    expect(desc.risk).toBe('high')
    expect(desc.high_risk).toBe(true)
    expect(desc.description).toContain('dry-run')
    expect(desc.description).toContain('storage:write')
    expect(desc.description).toContain('storage:delete')
    expect(isHighRiskPermission('storage:move')).toBe(true)
  })

  it('storage:write 与 storage:delete 均保持高危且与 storage:move 语义分离', () => {
    const writeDesc = describePermission('storage:write')
    expect(writeDesc.risk).toBe('high')
    expect(writeDesc.high_risk).toBe(true)
    expect(writeDesc.description).not.toContain('storage:move')

    const deleteDesc = describePermission('storage:delete')
    expect(deleteDesc.risk).toBe('high')
    expect(deleteDesc.high_risk).toBe(true)
    expect(isHighRiskPermission('storage:delete')).toBe(true)
    expect(deleteDesc.description).not.toContain('storage:move')
  })
})

describe('Issue #532: public:route 独立高危权限目录与风险分级一致性', () => {
  it('public:route 在前端权限目录中定级为 high 且标记为高危', () => {
    const desc = describePermission('public:route')
    expect(desc.permission).toBe('public:route')
    expect(desc.name).toBe('开放公开回调路由')
    expect(desc.risk).toBe('high')
    expect(desc.high_risk).toBe(true)
    expect(desc.description).toContain('http_proxy.public_routes')
    expect(desc.description).toContain('Webhook')
    expect(isHighRiskPermission('public:route')).toBe(true)
  })
})

describe('Issue #504: listPluginDiscoveryDiagnostics 封装与向后兼容契约', () => {
  it('解析 /api/v1/plugin/diagnostics 标准响应并支持透传 refresh=true', async () => {
    const getSpy = vi.spyOn(api, 'get').mockResolvedValueOnce({
      success: true,
      data: {
        diagnostics: [
          {
            directory: 'legacy-json-plugin',
            code: 'incompatible_manifest',
            expected: 'manifest.yaml (Neo-Go Plugin API v1 binary manifest)',
            detected: ['manifest.json', 'api_version=2', 'python_entrypoint'],
            reason: '检测到不兼容的插件清单 manifest.json，已拒绝加载',
            suggestion: '请移除不兼容插件目录，或安装提供标准 manifest.yaml 的 Neo-Go 插件。',
            detected_at: '2026-12-29T04:00:00Z',
          },
          { directory: '', reason: '' },
        ],
      },
    })

    const res = await listPluginDiscoveryDiagnostics({ refresh: true })
    expect(getSpy).toHaveBeenCalledWith(
      'plugin/diagnostics',
      { refresh: 'true' },
      {
        skipForbiddenToast: true,
        skipAuthRedirect: true,
        cache: 'no-store',
      },
    )
    expect(res).toHaveLength(1)
    expect(res[0]).toEqual({
      directory: 'legacy-json-plugin',
      code: 'incompatible_manifest',
      expected: 'manifest.yaml (Neo-Go Plugin API v1 binary manifest)',
      detected: ['manifest.json', 'api_version=2', 'python_entrypoint'],
      reason: '检测到不兼容的插件清单 manifest.json，已拒绝加载',
      suggestion: '请移除不兼容插件目录，或安装提供标准 manifest.yaml 的 Neo-Go 插件。',
      detected_at: '2026-12-29T04:00:00Z',
    })
  })

  it('遇到 403 或 401 时静默返回空数组且不抛出异常', async () => {
    vi.spyOn(api, 'get')
      .mockRejectedValueOnce(new ApiError('权限不足', 403))
      .mockRejectedValueOnce(new ApiError('未登录', 401))

    await expect(listPluginDiscoveryDiagnostics()).resolves.toEqual([])
    await expect(listPluginDiscoveryDiagnostics()).resolves.toEqual([])
  })

  it('保持 listInstalledPlugins 调用 plugin/installed 的纯数组响应向后兼容', async () => {
    const getSpy = vi.spyOn(api, 'get').mockResolvedValueOnce([
      {
        id: 'healthy-demo',
        name: 'Healthy Demo',
        version: '1.0.0',
        enabled: true,
        state: 'running',
      },
    ])

    const plugins = await listInstalledPlugins()
    expect(getSpy).toHaveBeenCalledWith('plugin/installed')
    expect(plugins).toHaveLength(1)
    expect(plugins[0].id).toBe('healthy-demo')
  })
})

describe('Issue #502: 插件配置 GET/PUT revision 与 If-Match CAS 契约', () => {
  it('formatConfigIfMatch 正确归一化纯数字 revision 与标准 ETag', () => {
    expect(formatConfigIfMatch('3')).toBe('"cfg-rev-3"')
    expect(formatConfigIfMatch('cfg-rev-4')).toBe('"cfg-rev-4"')
    expect(formatConfigIfMatch('"cfg-rev-5"')).toBe('"cfg-rev-5"')
    expect(formatConfigIfMatch('W/"cfg-rev-6"')).toBe('W/"cfg-rev-6"')
    expect(formatConfigIfMatch('   ')).toBeUndefined()
  })

  it('getInstalledPlugin 通过响应头与响应体稳定提取 config_revision 与 config_etag', async () => {
    const mockFetch = vi.fn(async () =>
      new Response(
        JSON.stringify({
          data: {
            id: 'CasPlugin',
            name: 'CAS Plugin',
            version: '1.0.0',
            config_revision: '2',
          },
        }),
        {
          status: 200,
          headers: {
            'Content-Type': 'application/json',
            ETag: '"cfg-rev-2"',
            'X-Config-Revision': '2',
          },
        },
      ),
    )
    vi.stubGlobal('fetch', mockFetch)

    const plugin = await getInstalledPlugin('CasPlugin')
    expect(plugin.id).toBe('CasPlugin')
    expect(plugin.config_revision).toBe('2')
    expect(plugin.config_etag).toBe('"cfg-rev-2"')
  })

  it('savePluginConfig 附带 If-Match 头并在保存成功后返回推进后的 revision；无 revision 时兼容无条件保存', async () => {
    const mockFetch = vi
      .fn()
      .mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            success: true,
            message: '插件配置已保存并热生效',
            data: { config_revision: '3', etag: '"cfg-rev-3"' },
          }),
          {
            status: 200,
            headers: {
              'Content-Type': 'application/json',
              ETag: '"cfg-rev-3"',
              'X-Config-Revision': '3',
            },
          },
        ),
      )
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ success: true, message: '插件配置已保存并热生效' }), {
          status: 200,
          headers: {
            'Content-Type': 'application/json',
            ETag: '"cfg-rev-4"',
            'X-Config-Revision': '4',
          },
        }),
      )
    vi.stubGlobal('fetch', mockFetch)

    const res1 = await savePluginConfig('CasPlugin', { enabled: true }, { revision: '2' })
    expect(res1.success).toBe(true)
    expect(res1.config_revision).toBe('3')
    expect(res1.etag).toBe('"cfg-rev-3"')
    const firstHeaders = new Headers(mockFetch.mock.calls[0][1]?.headers as HeadersInit)
    expect(firstHeaders.get('If-Match')).toBe('"cfg-rev-2"')

    const res2 = await savePluginConfig('CasPlugin', { enabled: false })
    expect(res2.config_revision).toBe('4')
    const secondHeaders = new Headers(mockFetch.mock.calls[1][1]?.headers as HeadersInit)
    expect(secondHeaders.get('If-Match')).toBeNull()
  })

  it('savePluginConfig 遇 HTTP 412 返回清晰中文冲突提示并附带服务端最新 revision 与 etag', async () => {
    const mockFetch = vi.fn(async () =>
      new Response(
        JSON.stringify({
          success: false,
          message: '插件配置版本冲突，请重新读取最新配置后再保存 (current_revision=5)',
          current_revision: '5',
          etag: '"cfg-rev-5"',
        }),
        {
          status: 412,
          headers: {
            'Content-Type': 'application/json',
            ETag: '"cfg-rev-5"',
            'X-Config-Revision': '5',
          },
        },
      ),
    )
    vi.stubGlobal('fetch', mockFetch)

    let caught: unknown
    try {
      await savePluginConfig('CasPlugin', { enabled: true }, { revision: '2' })
    } catch (err) {
      caught = err
    }
    expect(isPluginConfigConflictError(caught)).toBe(true)
    expect(caught).toBeInstanceOf(ApiError)
    const apiErr = caught as ApiError
    expect(apiErr.status).toBe(412)
    expect(apiErr.message).toBe(PLUGIN_CONFIG_CONFLICT_MESSAGE)
    expect(apiErr.configRevision).toBe('5')
    expect(apiErr.etag).toBe('"cfg-rev-5"')
  })
})

describe('Issue #505: 标准权限中文文案全覆盖与目录新增权限 diff 计算', () => {
  it('全部 28 项标准静态权限及动态 plugin:call 均具备中文名称与用途说明（无裸权限 key 回退）', () => {
    const allStandardPerms = [
      'kv:read',
      'kv:write',
      'config:read',
      'config:write',
      'downloader:read',
      'downloader:write',
      'mediaserver:read',
      'mediaserver:write',
      'transfer:read',
      'transfer:write',
      'notify:read',
      'notify:send',
      'subscribe:read',
      'subscribe:write',
      'user:read',
      'user:write',
      'event:emit',
      'storage:read',
      'storage:write',
      'storage:delete',
      'storage:move',
      'media:recognize',
      'metadata:read',
      'net:fetch',
      'site:read',
      'site:userdata:read',
      'site:userdata:refresh',
      'site:fetch',
      'ui:esm',
    ]

    for (const perm of allStandardPerms) {
      const desc = describePermission(perm)
      expect(desc.name, `${perm} 不应回退为裸权限 key`).not.toBe(perm)
      expect(desc.description, `${perm} 应具备中文说明`).not.toContain(`授予插件访问宿主能力 ${perm}`)
    }

    const siteUserDataRead = describePermission('site:userdata:read')
    expect(siteUserDataRead.name).toBe('读取站点用户统计')
    expect(siteUserDataRead.risk).toBe('low')
    expect(siteUserDataRead.high_risk).toBe(false)
    expect(siteUserDataRead.description).toContain('site:read')
    expect(isHighRiskPermission('site:userdata:read')).toBe(false)

    const siteUserDataRefresh = describePermission('site:userdata:refresh')
    expect(siteUserDataRefresh.name).toBe('触发刷新站点用户统计')
    expect(siteUserDataRefresh.risk).toBe('high')
    expect(siteUserDataRefresh.high_risk).toBe(true)
    expect(siteUserDataRefresh.description).toContain('site:userdata:read')
    expect(isHighRiskPermission('site:userdata:refresh')).toBe(true)

    const transferWrite = describePermission('transfer:write')
    expect(transferWrite.name).toBe('删除整理历史记录')
    expect(transferWrite.risk).toBe('high')
    expect(transferWrite.high_risk).toBe(true)
    expect(isHighRiskPermission('transfer:write')).toBe(true)

    const crossCall = describePermission('plugin:call:SeedCleaner')
    expect(crossCall.name).toContain('SeedCleaner')
    expect(crossCall.high_risk).toBe(true)
  })

  it('fetchPluginCatalog 保留 added_permissions / added_risks / current_granted 且 computeCatalogAddedPermissions 精准计算增量', async () => {
    vi.spyOn(api, 'get').mockResolvedValueOnce({
      success: true,
      data: {
        registries: [],
        plugins: [
          {
            id: 'NetNotifyDemo',
            name: '网络推送演示',
            version: '1.2.0',
            installed: true,
            installed_version: '1.1.0',
            upgradable: true,
            permissions: ['metadata:read', 'net:fetch'],
            added_permissions: ['net:fetch'],
            added_risks: [
              {
                permission: 'net:fetch',
                label: '外发公网 HTTP 请求',
                risk_level: 'medium',
                high_risk: false,
                description: '通过宿主受 SSRF 保护的外网代发网关发起公网请求。',
              },
            ],
            current_granted: ['metadata:read'],
          },
        ],
      },
    })

    const res = await fetchPluginCatalog()
    expect(res.items).toHaveLength(1)
    expect(res.items[0].added_permissions).toEqual(['net:fetch'])
    expect(res.items[0].current_granted).toEqual(['metadata:read'])

    const added = computeCatalogAddedPermissions(res.items[0])
    expect(added).toHaveLength(1)
    expect(added[0].permission).toBe('net:fetch')
    expect(added[0].name).toBe('外发公网 HTTP 请求')
    expect(added[0].is_new).toBe(true)

    // 当服务端未传 added_permissions 时，依据本地已授予权限快照兜底算出增量；完全覆盖时返回空数组
    const fallbackAdded = computeCatalogAddedPermissions(
      {
        installed: true,
        permissions: ['metadata:read', 'storage:move'],
      },
      {
        permissions: ['metadata:read'],
        granted_permissions: ['metadata:read'],
        grant_status: 'granted',
      },
    )
    expect(fallbackAdded.map(p => p.permission)).toEqual(['storage:move'])

    const noAdded = computeCatalogAddedPermissions(
      {
        installed: true,
        permissions: ['metadata:read'],
        current_granted: ['metadata:read', 'kv:read'],
      },
      null,
    )
    expect(noAdded).toEqual([])
  })
})
