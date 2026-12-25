import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

vi.hoisted(() => {
  const createMemStorage = () => {
    const map = new Map<string, string>()
    return {
      getItem: (k: string) => map.get(k) ?? null,
      setItem: (k: string, v: string) => {
        map.set(k, String(v))
      },
      removeItem: (k: string) => {
        map.delete(k)
      },
      clear: () => map.clear(),
    }
  }
  Object.defineProperty(globalThis, 'localStorage', { configurable: true, value: createMemStorage() })
  Object.defineProperty(globalThis, 'sessionStorage', { configurable: true, value: createMemStorage() })
})

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import ProfilePage from './ProfilePage'
import { queryClient as globalQueryClient } from '@/app/queryClient'
import { api } from '@/lib/api/client'
import { useAuthStore, type CurrentUser } from '@/stores/authStore'

const ADMIN_USER: CurrentUser = {
  id: 1,
  name: 'admin',
  nickname: '超级管理员',
  email: 'admin@example.com',
  is_superuser: true,
  is_otp: false,
  settings: {},
}

const MEMBER_USER: CurrentUser = {
  id: 2,
  name: 'alice',
  nickname: '普通成员',
  email: 'alice@example.com',
  is_superuser: false,
  is_otp: false,
  settings: {},
}

function createProductionStaleQueryClient() {
  return new QueryClient({
    defaultOptions: {
      queries: {
        staleTime: 15_000,
        gcTime: 5 * 60_000,
        retry: false,
      },
      mutations: {
        retry: false,
      },
    },
  })
}

function setupProfileApiMocks() {
  vi.stubGlobal(
    'fetch',
    vi.fn().mockResolvedValue(new Response(JSON.stringify({ success: true }), { status: 200 })),
  )
  const getSpy = vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
    const curName = useAuthStore.getState().user?.name
    if (path === 'user/current') return curName === 'admin' ? ADMIN_USER : MEMBER_USER
    if (path === 'mcp/keys') {
      return curName === 'admin'
        ? [{ key_id: 'k1', name: 'AdminSecretKey', key_prefix: 'mpm_adm', scopes: ['admin'], is_expired: false }]
        : [{ key_id: 'k2', name: 'AliceMemberKey', key_prefix: 'mpm_mem', scopes: ['read'], is_expired: false }]
    }
    if (path === 'mfa/passkey/list') return []
    if (path === 'system/env') return { data: { API_TOKEN: 'prod-admin-api-token-999' } }
    return {}
  })
  return { getSpy }
}

describe('ProfilePage 登出、改密自动退出与跨账号查询缓存隔离', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
    localStorage.clear()
    sessionStorage.clear()
    globalQueryClient.clear()
    useAuthStore.getState().resetSession()
  })

  afterEach(() => {
    cleanup()
    globalQueryClient.clear()
    useAuthStore.getState().resetSession()
    vi.unstubAllGlobals()
  })

  it('管理员在 ProfilePage 退出登录后 15s 内切换普通成员登录，清空缓存、不泄露管理员密钥且不提权', async () => {
    const sharedQc = createProductionStaleQueryClient()
    const { getSpy } = setupProfileApiMocks()

    useAuthStore.getState().setSession('tok-admin', ADMIN_USER, false)

    const { unmount } = render(
      <QueryClientProvider client={sharedQc}>
        <MemoryRouter initialEntries={['/profile']}>
          <Routes>
            <Route path="/profile" element={<ProfilePage />} />
            <Route path="/login" element={<div>Login View</div>} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('AdminSecretKey')).toBeInTheDocument()
    expect(await screen.findByText('prod-admin-api-token-999')).toBeInTheDocument()

    // 点击退出登录并确认
    fireEvent.click(screen.getByRole('button', { name: /退出登录/ }))
    const confirmBtns = await screen.findAllByRole('button', { name: '退出登录' })
    fireEvent.click(confirmBtns[confirmBtns.length - 1])

    await waitFor(() => {
      expect(screen.getByText('Login View')).toBeInTheDocument()
    })
    expect(useAuthStore.getState().user).toBeNull()
    expect(sharedQc.getQueryCache().getAll()).toHaveLength(0)
    unmount()

    // 15s staleTime 内切普通成员登录进入 /profile
    getSpy.mockClear()
    useAuthStore.getState().setSession('tok-alice', MEMBER_USER, false)

    render(
      <QueryClientProvider client={sharedQc}>
        <MemoryRouter initialEntries={['/profile']}>
          <Routes>
            <Route path="/profile" element={<ProfilePage />} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('AliceMemberKey')).toBeInTheDocument()
    expect(screen.queryByText('AdminSecretKey')).not.toBeInTheDocument()
    expect(screen.queryByText('prod-admin-api-token-999')).not.toBeInTheDocument()
    expect(useAuthStore.getState().user?.name).toBe('alice')
    expect(useAuthStore.getState().user?.is_superuser).toBe(false)
    expect(getSpy).not.toHaveBeenCalledWith('system/env', expect.anything())
  })

  it('管理员修改密码触发自动退出后 15s 内切换普通成员登录，清空缓存、不泄露管理员密钥且不提权', async () => {
    const sharedQc = createProductionStaleQueryClient()
    const { getSpy } = setupProfileApiMocks()
    vi.spyOn(api, 'put').mockResolvedValueOnce({ success: true, message: 'ok' })

    useAuthStore.getState().setSession('tok-admin', ADMIN_USER, false)

    const { unmount } = render(
      <QueryClientProvider client={sharedQc}>
        <MemoryRouter initialEntries={['/profile']}>
          <Routes>
            <Route path="/profile" element={<ProfilePage />} />
            <Route path="/login" element={<div>Login View</div>} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('AdminSecretKey')).toBeInTheDocument()
    expect(await screen.findByText('prod-admin-api-token-999')).toBeInTheDocument()

    // 填写改密表单并提交
    fireEvent.change(screen.getByLabelText('当前密码'), { target: { value: 'OldPass123!' } })
    fireEvent.change(screen.getByLabelText('新密码'), { target: { value: 'NewPass123!' } })
    fireEvent.change(screen.getByLabelText('确认新密码'), { target: { value: 'NewPass123!' } })
    fireEvent.click(screen.getByRole('button', { name: /更新密码/ }))

    await waitFor(() => {
      expect(screen.getByText('Login View')).toBeInTheDocument()
    })
    expect(useAuthStore.getState().user).toBeNull()
    expect(sharedQc.getQueryCache().getAll()).toHaveLength(0)
    unmount()

    // 立即切换普通成员进入 /profile
    getSpy.mockClear()
    useAuthStore.getState().setSession('tok-alice', MEMBER_USER, false)

    render(
      <QueryClientProvider client={sharedQc}>
        <MemoryRouter initialEntries={['/profile']}>
          <Routes>
            <Route path="/profile" element={<ProfilePage />} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('AliceMemberKey')).toBeInTheDocument()
    expect(screen.queryByText('AdminSecretKey')).not.toBeInTheDocument()
    expect(screen.queryByText('prod-admin-api-token-999')).not.toBeInTheDocument()
    expect(useAuthStore.getState().user?.name).toBe('alice')
    expect(useAuthStore.getState().user?.is_superuser).toBe(false)
    expect(getSpy).not.toHaveBeenCalledWith('system/env', expect.anything())
  })

  it('authStore.resetSession() 与 setSession() 切号会自动清空全局 queryClient，且个人查询键按用户 ID 严格隔离', async () => {
    const sharedQc = createProductionStaleQueryClient()
    setupProfileApiMocks()

    // 1. 验证全局单例 queryClient 已通过 registerAuthSessionCleanup 与 authStore 联动
    useAuthStore.getState().setSession('tok-admin', ADMIN_USER, false)
    globalQueryClient.setQueryData(['user', 'current', 'uid:1'], ADMIN_USER)
    globalQueryClient.setQueryData(['mcp', 'keys', 'uid:1'], [{ key_id: 'k1', name: 'AdminSecretKey' }])
    expect(globalQueryClient.getQueryCache().getAll().length).toBeGreaterThan(0)

    // 模拟 401/SSE 调用 resetSession()
    useAuthStore.getState().resetSession()
    expect(globalQueryClient.getQueryCache().getAll()).toHaveLength(0)

    // 模拟未经过 resetSession 直接切号 setSession()
    useAuthStore.getState().setSession('tok-admin', ADMIN_USER, false)
    globalQueryClient.setQueryData(['user', 'current', 'uid:1'], ADMIN_USER)
    useAuthStore.getState().setSession('tok-alice', MEMBER_USER, false)
    expect(globalQueryClient.getQueryCache().getAll()).toHaveLength(0)

    // 2. 双保险验证：即便外部独立 QueryClient 中仍残留 uid:1 的缓存条目，uid:2 普通成员也绝不命中
    sharedQc.setQueryData(['user', 'current', 'uid:1'], ADMIN_USER)
    sharedQc.setQueryData(['mcp', 'keys', 'uid:1'], [
      { key_id: 'k1', name: 'AdminSecretKey', key_prefix: 'mpm_adm', scopes: ['admin'], is_expired: false },
    ])
    sharedQc.setQueryData(['system', 'env', 'api-token', 'uid:1'], { API_TOKEN: 'prod-admin-api-token-999' })

    render(
      <QueryClientProvider client={sharedQc}>
        <MemoryRouter initialEntries={['/profile']}>
          <ProfilePage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('AliceMemberKey')).toBeInTheDocument()
    expect(screen.queryByText('AdminSecretKey')).not.toBeInTheDocument()
    expect(screen.queryByText('prod-admin-api-token-999')).not.toBeInTheDocument()
    expect(useAuthStore.getState().user?.name).toBe('alice')
    expect(useAuthStore.getState().user?.is_superuser).toBe(false)
  })
})
