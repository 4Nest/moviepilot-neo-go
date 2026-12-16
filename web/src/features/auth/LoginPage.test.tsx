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
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import LoginPage from './LoginPage'
import { api } from '@/lib/api/client'
import {
  base64UrlToUint8Array,
  bufferToBase64Url,
  formatWebAuthnError,
  isIpHostname,
} from '@/lib/webauthn'
import { AUTH_PERSIST_KEY, useAuthStore } from '@/stores/authStore'
import { useUIStore } from '@/stores/uiStore'
import { LOGIN_ENTRANCE_KEY, consumeLoginEntrance, markLoginEntrance } from './loginTransition'

vi.mock('@/lib/api/client', () => ({
  ApiError: class ApiError extends Error {
    status: number
    payload: unknown
    constructor(message: string, status = 401, payload: unknown = {}) {
      super(message)
      this.status = status
      this.payload = payload
    }
  },
  api: {
    get: vi.fn().mockResolvedValue([]),
    post: vi.fn(),
    postForm: vi.fn(),
  },
}))

const origLocation = window.location

function mockWindowEnv({
  hostname = 'mp.example.com',
  isSecureContext = true,
  hasPasskeyApi = true,
}: {
  hostname?: string
  isSecureContext?: boolean
  hasPasskeyApi?: boolean
}) {
  Object.defineProperty(window, 'isSecureContext', {
    configurable: true,
    value: isSecureContext,
  })
  Object.defineProperty(window, 'location', {
    configurable: true,
    value: {
      ...origLocation,
      hostname,
      origin: `${isSecureContext ? 'https' : 'http'}://${hostname}`,
    },
  })
  Object.defineProperty(window, 'PublicKeyCredential', {
    configurable: true,
    writable: true,
    value: hasPasskeyApi ? function MockPublicKeyCredential() {} : undefined,
  })
}

beforeEach(() => {
  localStorage.clear()
  sessionStorage.clear()
  useUIStore.setState({ theme: 'dark', accentColor: '#8B7CF6' })
  useAuthStore.getState().resetSession()
  vi.mocked(api.get).mockResolvedValue([])
  mockWindowEnv({ hostname: 'mp.example.com', isSecureContext: true, hasPasskeyApi: true })
  Object.defineProperty(navigator, 'credentials', {
    configurable: true,
    value: {
      get: vi.fn(),
      create: vi.fn(),
    },
  })
})

afterEach(() => {
  cleanup()
  vi.clearAllMocks()
  Object.defineProperty(window, 'location', { configurable: true, value: origLocation })
})

describe('webauthn 工具函数', () => {
  it('Base64URL 编解码往返无损且支持 IP 检测与中文错误映射', () => {
    const sample = new Uint8Array([0, 255, 16, 32, 64, 128, 251, 254])
    const encoded = bufferToBase64Url(sample)
    expect(encoded).not.toMatch(/[+/=]/)
    const decoded = base64UrlToUint8Array(encoded)
    expect(Array.from(decoded)).toEqual(Array.from(sample))

    expect(isIpHostname('192.168.1.10')).toBe(true)
    expect(isIpHostname('[::1]')).toBe(true)
    expect(isIpHostname('mp.example.com')).toBe(false)
    expect(isIpHostname('localhost')).toBe(false)

    const domErr = new DOMException('The operation either timed out or was not allowed.', 'NotAllowedError')
    const msg = formatWebAuthnError(domErr, 'authenticate')
    expect(msg).toContain('取消')
    expect(msg).not.toContain('DOMException')
    expect(msg).not.toContain('timed out')
  })
})

describe('authStore 动态持久化（remember 切换）', () => {
  it('remember=false 写入 sessionStorage 并清除 localStorage，后续 setUser/setToken 绝不回写 localStorage', () => {
    useAuthStore.getState().setSession('tok-persist', { id: 1, name: 'admin', is_superuser: true }, true)
    expect(localStorage.getItem(AUTH_PERSIST_KEY)).toContain('tok-persist')
    expect(sessionStorage.getItem(AUTH_PERSIST_KEY)).toBeNull()

    // 切换为非持久登录
    useAuthStore.getState().setSession('tok-temp', { id: 1, name: 'admin', is_superuser: true }, false)
    expect(localStorage.getItem(AUTH_PERSIST_KEY)).toBeNull()
    expect(sessionStorage.getItem(AUTH_PERSIST_KEY)).toContain('tok-temp')

    // 模拟登录后 ProfilePage / AppShell 调用 setUser 与 setToken
    useAuthStore.getState().setUser({ id: 1, name: 'admin', nickname: '新昵称', is_superuser: true })
    useAuthStore.getState().setToken('tok-refreshed')
    expect(localStorage.getItem(AUTH_PERSIST_KEY)).toBeNull()
    expect(sessionStorage.getItem(AUTH_PERSIST_KEY)).toContain('tok-refreshed')
    expect(sessionStorage.getItem(AUTH_PERSIST_KEY)).toContain('新昵称')
  })
})

describe('LoginPage', () => {
  it('包含语义 h1、关联 label、密码 aria-pressed，无冗余底部提示与裸露动态验证码死胡同入口', async () => {
    render(
      <MemoryRouter>
        <LoginPage />
      </MemoryRouter>,
    )
    await waitFor(() => expect(api.get).toHaveBeenCalled())
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('登录')
    expect(screen.getByLabelText('账号')).toBeInTheDocument()
    expect(screen.getByLabelText('密码')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '登录' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '动态验证码' })).not.toBeInTheDocument()
    expect(screen.queryByText(/首次部署初始密码可在容器日志中查看/)).not.toBeInTheDocument()

    const pwdToggle = screen.getByRole('button', { name: '显示密码' })
    expect(pwdToggle).toHaveAttribute('aria-pressed', 'false')
    fireEvent.click(pwdToggle)
    expect(screen.getByRole('button', { name: '隐藏密码' })).toHaveAttribute('aria-pressed', 'true')
  })

  it('服务端启用 Passkey 且 HTTPS 域名时，执行 Base64URL 编解码认证提交', async () => {
    vi.mocked(api.get).mockResolvedValue([
      { id: 'passkey', type: 'system', method: 'passkey', name: 'Passkey', enabled: true },
    ])
    const challengeB64 = bufferToBase64Url(new Uint8Array([1, 2, 3, 4]))
    const credIdB64 = bufferToBase64Url(new Uint8Array([9, 8, 7, 6]))

    vi.mocked(api.post)
      .mockResolvedValueOnce({
        success: true,
        data: {
          transaction_token: 'tx-123',
          options: {
            challenge: challengeB64,
            rpId: 'mp.example.com',
            allowCredentials: [{ id: credIdB64, type: 'public-key' }],
          },
        },
      })
      .mockResolvedValueOnce({
        access_token: 'pk-token',
        user_id: 1,
        user_name: 'admin',
        super_user: true,
      })

    const getCredMock = vi.mocked(navigator.credentials.get).mockResolvedValue({
      id: credIdB64,
      rawId: new Uint8Array([9, 8, 7, 6]).buffer,
      type: 'public-key',
      response: {
        clientDataJSON: new Uint8Array([11, 22]).buffer,
        authenticatorData: new Uint8Array([33, 44]).buffer,
        signature: new Uint8Array([55, 66]).buffer,
        userHandle: null,
      },
    } as unknown as PublicKeyCredential)

    render(
      <MemoryRouter initialEntries={['/login']}>
        <Routes>
          <Route path="/login" element={<LoginPage />} />
          <Route path="/" element={<div>首页</div>} />
        </Routes>
      </MemoryRouter>,
    )

    const btn = await screen.findByRole('button', { name: /使用通行密钥登录/ })
    expect(btn.className).not.toContain('status-ok')
    expect(btn.className).toContain('bg-[var(--tile-bg)]')

    fireEvent.click(btn)

    await waitFor(() => {
      expect(getCredMock).toHaveBeenCalledTimes(1)
    })
    const passedOptions = getCredMock.mock.calls[0]?.[0]?.publicKey as PublicKeyCredentialRequestOptions
    expect(passedOptions.challenge).toBeInstanceOf(Uint8Array)
    expect(Array.from(passedOptions.challenge as Uint8Array)).toEqual([1, 2, 3, 4])
    expect(passedOptions.allowCredentials?.[0]?.id).toBeInstanceOf(Uint8Array)

    await waitFor(() => {
      expect(api.post).toHaveBeenCalledWith(
        'mfa/passkey/authenticate/finish',
        expect.objectContaining({
          transaction_token: 'tx-123',
          credential: expect.objectContaining({
            id: credIdB64,
            rawId: credIdB64,
            response: expect.objectContaining({
              clientDataJSON: bufferToBase64Url(new Uint8Array([11, 22])),
              authenticatorData: bufferToBase64Url(new Uint8Array([33, 44])),
              signature: bufferToBase64Url(new Uint8Array([55, 66])),
            }),
          }),
        }),
        { skipAuthRedirect: true },
      )
    })
    expect(await screen.findByText('首页')).toBeInTheDocument()
  })

  it('裸 IP 或非 HTTPS 环境下不渲染可点击 Passkey 按钮，仅展示低噪中性提示', async () => {
    mockWindowEnv({ hostname: '192.168.1.8', isSecureContext: false, hasPasskeyApi: true })
    vi.mocked(api.get).mockResolvedValue([
      { id: 'passkey', type: 'system', method: 'passkey', name: 'Passkey', enabled: true },
    ])
    render(
      <MemoryRouter>
        <LoginPage />
      </MemoryRouter>,
    )
    expect(await screen.findByText(/通行密钥需通过 HTTPS 域名访问/)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /使用通行密钥登录/ })).not.toBeInTheDocument()
  })

  it('账密登录返回 need_otp 自动进入两步验证，回显账号且粘贴 123 456 清洗并自动提交', async () => {
    vi.mocked(api.postForm)
      .mockResolvedValueOnce({ need_otp: true })
      .mockResolvedValueOnce({ access_token: 'mfa-tok', user_id: 1, user_name: 'nest', super_user: true })

    render(
      <MemoryRouter initialEntries={['/login']}>
        <Routes>
          <Route path="/login" element={<LoginPage />} />
          <Route path="/" element={<div>登录成功首页</div>} />
        </Routes>
      </MemoryRouter>,
    )

    fireEvent.change(screen.getByLabelText('账号'), { target: { value: 'nest' } })
    fireEvent.change(screen.getByLabelText('密码'), { target: { value: 'secret123' } })
    fireEvent.click(screen.getByRole('button', { name: '登录' }))

    expect(await screen.findByText('两步验证')).toBeInTheDocument()
    expect(screen.getByText('nest')).toBeInTheDocument()

    // 粘贴带空格的 6 位验证码应完整清洗为 123456 并自动触发提交
    fireEvent.change(screen.getByLabelText('动态验证码'), { target: { value: '123 456' } })

    await waitFor(() => {
      expect(api.postForm).toHaveBeenLastCalledWith(
        'login/access-token',
        { username: 'nest', password: 'secret123', otp_password: '123456' },
        { skipAuthRedirect: true },
      )
    })
    expect(await screen.findByText('登录成功首页')).toBeInTheDocument()
  })

  it('报错条位于主提交按钮上方并归位焦点与 aria-invalid，主题按钮含 mp-touch-target', async () => {
    render(
      <MemoryRouter>
        <LoginPage />
      </MemoryRouter>,
    )
    await waitFor(() => expect(api.get).toHaveBeenCalled())
    const toggle = screen.getByRole('button', { name: /切换.*模式/ })
    expect(toggle.className).toContain('mp-touch-target')
    expect(toggle).toHaveAttribute('aria-label', '切换亮色模式')
    fireEvent.click(toggle)
    expect(useUIStore.getState().theme).toBe('light')

    const submitBtn = screen.getByRole('button', { name: '登录' })
    fireEvent.click(submitBtn)
    const alert = screen.getByRole('alert')
    expect(alert).toHaveTextContent('请输入账号')
    // 报错元素位于提交按钮之前
    expect(alert.compareDocumentPosition(submitBtn) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    expect(screen.getByLabelText('账号')).toHaveAttribute('aria-invalid', 'true')
  })

  it('使用标准 username / current-password 自动填充语义，无事件原生注入在重渲染后不被清空，且密码不写入 HTML value 属性', async () => {
    const deferred: {
      resolve?: (v: Array<{ id: string; type: 'system'; method: string; name: string; enabled: boolean }>) => void
    } = {}
    vi.mocked(api.get).mockImplementationOnce(
      () =>
        new Promise(resolve => {
          deferred.resolve = resolve
        }),
    )
    vi.mocked(api.postForm).mockResolvedValueOnce({
      access_token: 'autofill-tok',
      user_id: 1,
      user_name: 'admin',
      super_user: true,
    })

    render(
      <MemoryRouter initialEntries={['/login']}>
        <Routes>
          <Route path="/login" element={<LoginPage />} />
          <Route path="/" element={<div>自动填充登录成功</div>} />
        </Routes>
      </MemoryRouter>,
    )

    const userInput = screen.getByLabelText('账号') as HTMLInputElement
    const pwdInput = screen.getByLabelText('密码') as HTMLInputElement
    const form = userInput.closest('form')
    // 绝不附加未配合 conditional mediation 的 webauthn token，也不向 JSON 端点暴露原生 action
    expect(userInput).toHaveAttribute('autocomplete', 'username')
    expect(pwdInput).toHaveAttribute('autocomplete', 'current-password')
    expect(form).not.toHaveAttribute('action')

    // 模拟密码管理器直接写入 DOM value 且不派发 React onChange 事件
    const nativeSetter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, 'value')?.set
    nativeSetter?.call(userInput, 'admin')
    nativeSetter?.call(pwdInput, '1pass-secret')

    // 触发异步 providers 返回、切换显示密码与切换主题等多轮重渲染，非受控输入绝不能被 React 覆写回空
    deferred.resolve?.([{ id: 'passkey', type: 'system', method: 'passkey', name: 'Passkey', enabled: true }])
    await screen.findByRole('button', { name: /使用通行密钥登录/ })
    fireEvent.click(screen.getByRole('button', { name: '显示密码' }))
    fireEvent.click(screen.getByRole('button', { name: /切换.*模式/ }))

    expect(userInput.value).toBe('admin')
    expect(pwdInput.value).toBe('1pass-secret')
    expect(pwdInput.getAttribute('value')).toBeNull()

    fireEvent.click(screen.getByRole('button', { name: '登录' }))

    await waitFor(() => {
      expect(api.postForm).toHaveBeenCalledWith(
        'login/access-token',
        { username: 'admin', password: '1pass-secret' },
        { skipAuthRedirect: true },
      )
    })
    expect(await screen.findByText('自动填充登录成功')).toBeInTheDocument()
  })

  it('账号框空密码按回车跳至密码框，mp-autofill-start 精准清理对应字段错误，MFA 返回复位密码显隐且不泄漏 HTML value', async () => {
    vi.mocked(api.postForm).mockResolvedValueOnce({ need_otp: true })

    render(
      <MemoryRouter>
        <LoginPage />
      </MemoryRouter>,
    )
    await waitFor(() => expect(api.get).toHaveBeenCalled())

    const userInput = screen.getByLabelText('账号') as HTMLInputElement
    const pwdInput = screen.getByLabelText('密码') as HTMLInputElement

    // 空提交报错后，通过 mp-autofill-start（模拟 Safari 自动填充）清理账号错误
    fireEvent.click(screen.getByRole('button', { name: '登录' }))
    expect(screen.getByRole('alert')).toHaveTextContent('请输入账号')
    const nativeSetter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, 'value')?.set
    nativeSetter?.call(userInput, 'nest')
    const animEvt = new Event('animationstart', { bubbles: true })
    Object.defineProperty(animEvt, 'animationName', { value: 'mp-autofill-start' })
    fireEvent(userInput, animEvt)
    await waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument())

    // 密码框为空时在账号框按 Enter（对应 iOS enterKeyHint="next"）应聚焦密码框而非报错提交
    fireEvent.keyDown(userInput, { key: 'Enter' })
    expect(document.activeElement).toBe(pwdInput)
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    expect(api.postForm).not.toHaveBeenCalled()

    // 打开显示密码后进入 MFA，再点击返回应复位为隐藏态、恢复密码且不写入 HTML value 属性
    fireEvent.change(pwdInput, { target: { value: 'secret-mfa' } })
    fireEvent.click(screen.getByRole('button', { name: '显示密码' }))
    expect(pwdInput.type).toBe('text')
    fireEvent.click(screen.getByRole('button', { name: '登录' }))

    expect(await screen.findByText('两步验证')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '返回账号密码登录' }))

    const restoredPwd = (await screen.findByLabelText('密码')) as HTMLInputElement
    expect(restoredPwd.type).toBe('password')
    expect(restoredPwd.value).toBe('secret-mfa')
    expect(restoredPwd.getAttribute('value')).toBeNull()
  })

  it('移动端触控指针挂载与异步失败均不抢焦点，桌面精细指针按记忆账号正常自动聚焦', async () => {
    const origMatchMedia = window.matchMedia
    const mockFinePointer = (isFineDesktop: boolean) => {
      Object.defineProperty(window, 'matchMedia', {
        configurable: true,
        value: vi.fn((query: string) => ({
          matches: query === '(hover: hover) and (pointer: fine)' ? isFineDesktop : false,
          media: query,
          onchange: null,
          addListener: vi.fn(),
          removeListener: vi.fn(),
          addEventListener: vi.fn(),
          removeEventListener: vi.fn(),
          dispatchEvent: vi.fn(),
        })),
      })
    }

    try {
      // 1. 移动端（非精细可悬停指针）：挂载不抢焦，异步 401 失败亦不强行聚焦密码框
      mockFinePointer(false)
      vi.mocked(api.postForm).mockResolvedValueOnce({ message: '密码错误' })
      render(
        <MemoryRouter>
          <LoginPage />
        </MemoryRouter>,
      )
      await waitFor(() => expect(api.get).toHaveBeenCalledTimes(1))
      expect(document.activeElement).not.toBe(screen.getByLabelText('账号'))
      expect(document.activeElement).not.toBe(screen.getByLabelText('密码'))

      fireEvent.change(screen.getByLabelText('账号'), { target: { value: 'admin' } })
      fireEvent.change(screen.getByLabelText('密码'), { target: { value: 'bad' } })
      fireEvent.click(screen.getByRole('button', { name: '登录' }))
      expect(await screen.findByRole('alert')).toHaveTextContent('密码错误')
      expect(document.activeElement).not.toBe(screen.getByLabelText('密码'))

      cleanup()
      vi.mocked(api.get).mockClear()

      // 2. 桌面端无记忆账号：自动聚焦账号框
      mockFinePointer(true)
      render(
        <MemoryRouter>
          <LoginPage />
        </MemoryRouter>,
      )
      await waitFor(() => expect(api.get).toHaveBeenCalledTimes(1))
      expect(document.activeElement).toBe(screen.getByLabelText('账号'))

      cleanup()
      vi.mocked(api.get).mockClear()

      // 3. 桌面端已有记忆账号：自动聚焦密码框
      localStorage.setItem('mp-neo-login-username', 'admin')
      render(
        <MemoryRouter>
          <LoginPage />
        </MemoryRouter>,
      )
      await waitFor(() => expect(api.get).toHaveBeenCalledTimes(1))
      expect(document.activeElement).toBe(screen.getByLabelText('密码'))
    } finally {
      Object.defineProperty(window, 'matchMedia', { configurable: true, value: origMatchMedia })
    }
  })

  it('登录进场标记仅消费一次且超过 TTL 自动失效', () => {
    expect(consumeLoginEntrance()).toBe(false)
    markLoginEntrance()
    expect(sessionStorage.getItem(LOGIN_ENTRANCE_KEY)).toBeTruthy()
    expect(consumeLoginEntrance()).toBe(true)
    // 二次消费必须为 false，防止日常切页/刷新重复播进场动画
    expect(consumeLoginEntrance()).toBe(false)

    // 写入超时时间戳应视为失效
    sessionStorage.setItem(LOGIN_ENTRANCE_KEY, String(Date.now() - 10_000))
    expect(consumeLoginEntrance()).toBe(false)
  })
})
