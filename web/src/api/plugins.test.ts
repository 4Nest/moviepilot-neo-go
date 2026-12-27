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
