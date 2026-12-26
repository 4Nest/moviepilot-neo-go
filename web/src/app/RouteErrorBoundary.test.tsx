import React from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { AppErrorBoundary, sanitizeUrlForReport } from './RouteErrorBoundary'
import * as clipboardModule from '@/lib/clipboard'

describe('RouteErrorBoundary 诊断信息与 URL 脱敏', () => {
  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
    window.history.replaceState({}, '', '/')
  })

  it('sanitizeUrlForReport 剔除 origin、脱敏敏感查询参数并兜底非法输入', () => {
    expect(
      sanitizeUrlForReport(
        'https://demo.example.invalid:3000/settings?tab=directory&token=tok123&api_key=k456&Password=p789&access_token=at0&sig=s1#section',
      ),
    ).toBe('/settings?tab=directory&token=[REDACTED]&api_key=[REDACTED]&Password=[REDACTED]&access_token=[REDACTED]&sig=[REDACTED]#section')

    expect(
      sanitizeUrlForReport('/files?path=%2Fmedia&apikey=abc&secret=xyz&cookie=c1&auth=a1&authorization=b1&code=99&signature=sg&passwd=pw'),
    ).toBe(
      '/files?path=%2Fmedia&apikey=[REDACTED]&secret=[REDACTED]&cookie=[REDACTED]&auth=[REDACTED]&authorization=[REDACTED]&code=[REDACTED]&signature=[REDACTED]&passwd=[REDACTED]',
    )

    // 非法 URL 兜底：不抛错且不含 origin 与敏感明文
    const malformed = sanitizeUrlForReport('http://[::broken/view?token=leak-me&ok=1#top')
    expect(malformed).toBe('/view?token=[REDACTED]&ok=1#top')
    expect(malformed).not.toContain('leak-me')
    expect(malformed).not.toContain('http://')

    expect(sanitizeUrlForReport('')).toBe('/')
  })

  it('子组件抛错后技术详情与复制内容均包含 Component Stack、边界名、上下文与脱敏 Route', async () => {
    window.history.replaceState({}, '', '/settings?tab=directory&token=secret-tok&api_key=secret-key#storage')
    const consoleSpy = vi.spyOn(console, 'error').mockImplementation(() => {})
    const copySpy = vi.spyOn(clipboardModule, 'copyTextToClipboard').mockResolvedValue(true)

    function BrokenFeaturePanel(): React.ReactNode {
      throw new Error('Maximum update depth exceeded')
    }

    try {
      render(
        <AppErrorBoundary resetKey="/settings" boundaryName="RouteErrorBoundary">
          <BrokenFeaturePanel />
        </AppErrorBoundary>,
      )

      expect(screen.getByText('页面渲染出现异常')).toBeInTheDocument()

      // 展开「查看技术详情」并核实 <pre> 诊断报告内容
      fireEvent.click(screen.getByRole('button', { name: '查看技术详情' }))
      const pre = document.querySelector('pre')
      expect(pre).toBeTruthy()
      const detailText = pre?.textContent || ''

      expect(detailText).toContain('[页面渲染出现异常] (RouteErrorBoundary)')
      expect(detailText).toContain('Route: /settings?tab=directory&token=[REDACTED]&api_key=[REDACTED]#storage')
      expect(detailText).not.toContain('http://')
      expect(detailText).not.toContain('secret-tok')
      expect(detailText).not.toContain('secret-key')
      expect(detailText).toContain('Error: Error: Maximum update depth exceeded')
      expect(detailText).toContain('Context: time=')
      expect(detailText).toContain('Component Stack:')
      expect(detailText).toContain('BrokenFeaturePanel')
      expect(detailText).toContain('Stack:')

      // 点击「复制报错信息」确认写入剪贴板的文本与技术详情一致
      fireEvent.click(screen.getByRole('button', { name: '复制报错信息' }))
      await waitFor(() => expect(copySpy).toHaveBeenCalledTimes(1))
      const copiedText = copySpy.mock.calls[0]?.[0] || ''
      expect(copiedText).toBe(detailText)
    } finally {
      consoleSpy.mockRestore()
    }
  })

  it('H10-R29-05: 脱敏 refresh_token / id_token / client_secret / state / api-key 与 hash 片段敏感参数并保留普通锚点', async () => {
    expect(
      sanitizeUrlForReport(
        'https://demo.example.invalid/callback?tab=oauth&access_token=AT_1&refresh_token=RT_1&id_token=ID_1&client_secret=CS_1&api-key=AK_1&code=CD_1&state=ST_1&session_id=SID_1#access_token=HASH_AT&refresh_token=HASH_RT&state=HASH_ST&view=home',
      ),
    ).toBe(
      '/callback?tab=oauth&access_token=[REDACTED]&refresh_token=[REDACTED]&id_token=[REDACTED]&client_secret=[REDACTED]&api-key=[REDACTED]&code=[REDACTED]&state=[REDACTED]&session_id=[REDACTED]#access_token=[REDACTED]&refresh_token=[REDACTED]&state=[REDACTED]&view=home',
    )

    // hash 路由携带 query 参数时清洗敏感键，普通锚点原样保留
    expect(
      sanitizeUrlForReport('/app#/callback?id_token=HASH_ID&client_secret=HASH_CS&page=2'),
    ).toBe('/app#/callback?id_token=[REDACTED]&client_secret=[REDACTED]&page=2')
    expect(sanitizeUrlForReport('/settings#storage')).toBe('/settings#storage')

    // 非法 URL 兜底同样清洗 hash 中的敏感凭据
    const malformed = sanitizeUrlForReport(
      'http://[::broken/oauth?refresh_token=RT_BAD#access_token=HASH_BAD&tab=1',
    )
    expect(malformed).toBe('/oauth?refresh_token=[REDACTED]#access_token=[REDACTED]&tab=1')
    expect(malformed).not.toContain('RT_BAD')
    expect(malformed).not.toContain('HASH_BAD')

    // 复制诊断报告时绝不泄露 query 或 hash 中的令牌明文
    window.history.replaceState(
      {},
      '',
      '/callback?access_token=AT_SECRET&refresh_token=RT_SECRET&id_token=ID_SECRET&client_secret=CS_SECRET#access_token=HASH_SECRET&state=HASH_STATE',
    )
    const consoleSpy = vi.spyOn(console, 'error').mockImplementation(() => {})
    const copySpy = vi.spyOn(clipboardModule, 'copyTextToClipboard').mockResolvedValue(true)

    function CrashPanel(): React.ReactNode {
      throw new Error('oauth callback render crash')
    }

    try {
      render(
        <AppErrorBoundary fullScreen boundaryName="RootErrorBoundary">
          <CrashPanel />
        </AppErrorBoundary>,
      )

      fireEvent.click(await screen.findByRole('button', { name: '复制报错信息' }))
      await waitFor(() => expect(copySpy).toHaveBeenCalledTimes(1))
      const report = copySpy.mock.calls[0]?.[0] || ''

      expect(report).toContain('access_token=[REDACTED]')
      expect(report).toContain('refresh_token=[REDACTED]')
      expect(report).toContain('id_token=[REDACTED]')
      expect(report).toContain('client_secret=[REDACTED]')
      expect(report).toContain('#access_token=[REDACTED]&state=[REDACTED]')
      expect(report).not.toContain('AT_SECRET')
      expect(report).not.toContain('RT_SECRET')
      expect(report).not.toContain('ID_SECRET')
      expect(report).not.toContain('CS_SECRET')
      expect(report).not.toContain('HASH_SECRET')
      expect(report).not.toContain('HASH_STATE')
    } finally {
      consoleSpy.mockRestore()
    }
  })
})
