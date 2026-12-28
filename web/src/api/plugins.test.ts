import { describe, expect, it } from 'vitest'
import { describePermission, isHighRiskPermission } from '@/api/plugins'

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
