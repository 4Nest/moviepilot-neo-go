import { afterEach, describe, expect, it, vi } from 'vitest'
import { api } from '@/lib/api/client'
import { describePermission, fetchPluginCatalog, isHighRiskPermission } from '@/api/plugins'

afterEach(() => {
  vi.restoreAllMocks()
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
