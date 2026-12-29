import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

vi.mock('qrcode', () => ({
  default: {
    toDataURL: vi.fn().mockResolvedValue('data:image/png;base64,Z29uZ3lh'),
  },
}))

import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { TooltipProvider, toast } from '@/design-system'
import { api } from '@/lib/api/client'
import { CloudGuangyaAuthPanel } from './CloudGuangyaAuthPanel'

describe('GY-4A CloudGuangyaAuthPanel 正向回归测试（GY-37 / GY-17 / GY-60）', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
    vi.useRealTimers()
  })

  it('GY-37: qr/poll 传入 AbortSignal，卸载时中止请求并调用 qr/cancel，切 Tab 后迟到 qr/start 被取消且绝不偷跑轮询', async () => {
    vi.useFakeTimers()

    let resolveSlowQrStart!: (v: unknown) => void
    const pollCalls: Array<{ url: string; signal?: AbortSignal }> = []
    const cancelCalls: Array<{ url: string; body: unknown }> = []

    vi.spyOn(api, 'get').mockImplementation((async (url: string, _params?: unknown, opts?: { signal?: AbortSignal }) => {
      if (url === 'storage/usage/guangya') return { configured: false }
      if (url.startsWith('cloud/guangya/qr/poll')) {
        pollCalls.push({ url, signal: opts?.signal })
        return new Promise(() => {})
      }
      return {}
    }) as any)

    let startCallIndex = 0
    vi.spyOn(api, 'post').mockImplementation((async (url: string, body?: unknown) => {
      if (url === 'cloud/guangya/qr/start') {
        startCallIndex += 1
        if (startCallIndex === 1) {
          return {
            success: true,
            data: {
              login_id: 'qr-unmount-1',
              qr_content: 'https://guangya.example/qr/1',
              expires_in: 120,
              interval: 2,
            },
          }
        }
        return new Promise(resolve => {
          resolveSlowQrStart = resolve
        })
      }
      if (url === 'cloud/guangya/qr/cancel') {
        cancelCalls.push({ url, body })
        return { success: true }
      }
      return { success: true }
    }) as any)

    // 场景 1：组件直接卸载（模拟 StorageModal 条件关闭）
    const qc1 = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const view1 = render(
      <QueryClientProvider client={qc1}>
        <TooltipProvider delayDuration={0}>
          <CloudGuangyaAuthPanel open isNew={false} config={{}} onUpdateConfig={vi.fn()} />
        </TooltipProvider>
      </QueryClientProvider>,
    )

    fireEvent.click(screen.getByRole('button', { name: /生成扫码二维码/ }))
    await act(async () => {
      await Promise.resolve()
      await Promise.resolve()
    })

    await act(async () => {
      await vi.advanceTimersByTimeAsync(2100)
    })
    expect(pollCalls).toHaveLength(1)
    expect(pollCalls[0].signal).toBeInstanceOf(AbortSignal)
    expect(pollCalls[0].signal?.aborted).toBe(false)

    // 直接卸载：立即中止在途 poll 并调用 qr/cancel 释放服务端会话
    view1.unmount()
    await act(async () => {
      await Promise.resolve()
    })
    expect(pollCalls[0].signal?.aborted).toBe(true)
    expect(cancelCalls).toContainEqual({
      url: 'cloud/guangya/qr/cancel',
      body: { login_id: 'qr-unmount-1' },
    })

    // 场景 2：qr/start 慢响应在途时切到「Token / 高级设置」Tab -> 迟到响应必须被忽略并释放孤儿会话，绝不启动轮询
    const qc2 = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc2}>
        <TooltipProvider delayDuration={0}>
          <CloudGuangyaAuthPanel open isNew={false} config={{}} onUpdateConfig={vi.fn()} />
        </TooltipProvider>
      </QueryClientProvider>,
    )

    fireEvent.click(screen.getByRole('button', { name: /生成扫码二维码/ }))
    await act(async () => {
      await Promise.resolve()
    })
    fireEvent.click(screen.getByRole('radio', { name: 'Token / 高级设置' }))
    expect(screen.getByLabelText(/Refresh Token/)).toBeInTheDocument()

    await act(async () => {
      resolveSlowQrStart({
        success: true,
        data: {
          login_id: 'qr-stale-tab-2',
          qr_content: 'https://guangya.example/qr/2',
          expires_in: 120,
          interval: 2,
        },
      })
      await Promise.resolve()
      await Promise.resolve()
    })

    // 迟到的孤儿会话被主动释放
    expect(cancelCalls).toContainEqual({
      url: 'cloud/guangya/qr/cancel',
      body: { login_id: 'qr-stale-tab-2' },
    })

    // 推进定时器，绝不偷跑 qr-stale-tab-2 轮询
    await act(async () => {
      await vi.advanceTimersByTimeAsync(5000)
    })
    expect(pollCalls.some(c => c.url.includes('qr-stale-tab-2'))).toBe(false)
  })

  it('GY-37 + GY-60: testMut 慢响应在 clearMut 清空凭据后绝不回写 testedInfo，且清空/授权同步清理与失效离线队列缓存', async () => {
    let resolveSlowTest!: (v: unknown) => void
    let configured = true

    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'storage/usage/guangya') {
        return configured ? { configured: true, user_name: '旧光鸭账号', total: 1000, used: 100 } : { configured: false }
      }
      return {}
    }) as any)

    vi.spyOn(api, 'post').mockImplementation((async (url: string) => {
      if (url === 'cloud/guangya/test') {
        return new Promise(resolve => {
          resolveSlowTest = resolve
        })
      }
      return { success: true }
    }) as any)

    vi.spyOn(api, 'delete').mockImplementation((async (url: string) => {
      if (url === 'cloud/guangya/auth') {
        configured = false
        return { success: true, message: '已清除光鸭云盘凭据' }
      }
      return { success: true }
    }) as any)

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: 60_000 } } })
    qc.setQueryData(['cloud', 'guangya', 'offline'], [{ task_id: 'old-acct-task', file_name: 'Old.mkv', status: 2, progress: 100 }])
    const removeSpy = vi.spyOn(qc, 'removeQueries')
    const invalidateSpy = vi.spyOn(qc, 'invalidateQueries')

    render(
      <QueryClientProvider client={qc}>
        <TooltipProvider delayDuration={0}>
          <CloudGuangyaAuthPanel open isNew={false} config={{}} onUpdateConfig={vi.fn()} />
        </TooltipProvider>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('旧光鸭账号')).toBeInTheDocument()

    // 1. 先点「清除凭据」展开确认态，再点「测试连接」挂起慢请求，再点「确认清除」
    fireEvent.click(screen.getByRole('button', { name: /清除凭据/ }))
    fireEvent.click(screen.getByRole('button', { name: /测试连接/ }))
    await waitFor(() => {
      expect(typeof resolveSlowTest).toBe('function')
    })
    fireEvent.click(screen.getByRole('button', { name: '确认清除' }))

    await waitFor(() => {
      expect(removeSpy).toHaveBeenCalledWith({ queryKey: ['cloud', 'guangya', 'offline'] })
      expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['cloud', 'guangya', 'offline'] })
    })
    expect(qc.getQueryData(['cloud', 'guangya', 'offline'])).toBeUndefined()

    // 2. 迟到的旧 testMut 响应到达，绝不能把「旧光鸭账号」回写到页面
    await act(async () => {
      resolveSlowTest({
        success: true,
        message: '连接正常',
        data: { configured: true, user_name: '幽灵旧账号', total: 2000, used: 500 },
      })
      await Promise.resolve()
    })
    expect(screen.queryByText('幽灵旧账号')).toBeNull()
  })

  it('GY-17: 脱敏掩码 token 下点击测试连接不回传掩码，透传草稿 client_id/root_id 并准确展示后端测试结果', async () => {
    const toastOkSpy = vi.spyOn(toast, 'success').mockImplementation(() => undefined as any)
    const toastErrSpy = vi.spyOn(toast, 'error').mockImplementation(() => undefined as any)

    vi.spyOn(api, 'get').mockImplementation((async (endpoint: string) => {
      if (endpoint === 'storage/usage/guangya') {
        return { configured: true, healthy: true, user_name: '光鸭原账号', total: 100000, used: 20000 }
      }
      return {}
    }) as any)

    const postSpy = vi.spyOn(api, 'post').mockImplementation((async (endpoint: string, body: any) => {
      if (endpoint === 'cloud/guangya/test') {
        // 断言绝不向后端发送脱敏掩码 token
        expect(body?.refresh_token).toBeUndefined()
        expect(body?.access_token).toBeUndefined()
        expect(body?.client_id).toBe('custom-cid-001')
        expect(body?.root_id).toBe('root-dir-99')
        return {
          success: true,
          message: '光鸭云盘连接正常（剩余 78.12 KB / 总计 97.66 KB）',
          data: {
            configured: true,
            user_name: '光鸭验证通过账号',
            total: 100000,
            used: 20000,
            available: 80000,
            total_format: '97.66 KB',
            used_format: '19.53 KB',
            remain_format: '78.12 KB',
            client_id: 'custom-cid-001',
            root_id: 'root-dir-99',
          },
        }
      }
      return { success: true }
    }) as any)

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <TooltipProvider delayDuration={0}>
          <CloudGuangyaAuthPanel
            open
            isNew={false}
            config={{
              client_id: 'custom-cid-001',
              root_id: 'root-dir-99',
              refresh_token: '******',
              access_token: 'ab******yz',
            }}
            onUpdateConfig={vi.fn()}
          />
        </TooltipProvider>
      </QueryClientProvider>,
    )

    fireEvent.click(await screen.findByRole('button', { name: /测试连接/ }))

    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith(
        'cloud/guangya/test',
        { client_id: 'custom-cid-001', root_id: 'root-dir-99' },
        expect.objectContaining({ signal: expect.any(AbortSignal) }),
      )
      expect(toastOkSpy).toHaveBeenCalledWith('光鸭云盘连接正常（剩余 78.12 KB / 总计 97.66 KB）')
    })
    expect(toastErrSpy).not.toHaveBeenCalled()
    expect(await screen.findByText('光鸭验证通过账号')).toBeInTheDocument()
  })

  it('GY-60: 扫码确认授权成功后同步失效 cloud/guangya/offline 队列缓存', async () => {
    vi.useFakeTimers()

    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'storage/usage/guangya') return { configured: false }
      if (url.startsWith('cloud/guangya/qr/poll')) {
        return {
          success: true,
          data: { status: 'confirmed', user_name: '新扫码账号' },
        }
      }
      return {}
    }) as any)

    vi.spyOn(api, 'post').mockImplementation((async (url: string) => {
      if (url === 'cloud/guangya/qr/start') {
        return {
          success: true,
          data: { login_id: 'qr-confirm-1', qr_content: 'https://guangya.example/qr/ok', expires_in: 120, interval: 2 },
        }
      }
      return { success: true }
    }) as any)

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const invalidateSpy = vi.spyOn(qc, 'invalidateQueries')

    render(
      <QueryClientProvider client={qc}>
        <TooltipProvider delayDuration={0}>
          <CloudGuangyaAuthPanel open isNew={false} config={{}} onUpdateConfig={vi.fn()} />
        </TooltipProvider>
      </QueryClientProvider>,
    )

    fireEvent.click(screen.getByRole('button', { name: /生成扫码二维码/ }))
    await act(async () => {
      await Promise.resolve()
      await Promise.resolve()
    })

    await act(async () => {
      await vi.advanceTimersByTimeAsync(2100)
      await Promise.resolve()
    })

    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['cloud', 'guangya', 'offline'] })
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['cloud', 'guangya', 'status'] })
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['storage', 'usage', 'guangya'] })
  })
})
