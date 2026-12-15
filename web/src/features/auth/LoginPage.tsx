import { useEffect, useMemo, useRef, useState } from 'react'
import { useNavigate } from 'react-router-dom'
import {
  ArrowLeft,
  Check,
  Eye,
  EyeOff,
  KeyRound,
  Lock,
  Moon,
  ShieldCheck,
  Sun,
  User,
} from 'lucide-react'
import { Button, Checkbox, InlineNote, NeoLogoMark, PageTitle, cn, toast } from '@/design-system'
import { ApiError, api } from '@/lib/api/client'
import {
  checkWebAuthnSupport,
  formatWebAuthnError,
  prepareAuthenticationOptions,
  serializeAuthenticationCredential,
} from '@/lib/webauthn'
import { LOGIN_REMEMBER_KEY, useAuthStore, type CurrentUser } from '@/stores/authStore'
import { useUIStore } from '@/stores/uiStore'
import { markLoginEntrance, shouldSkipLoginTransition } from './loginTransition'

const LOGIN_USERNAME_KEY = 'mp-neo-login-username'

function readInitialRemember(): boolean {
  try {
    const raw = localStorage.getItem(LOGIN_REMEMBER_KEY)
    return raw !== '0' && raw !== 'false'
  } catch {
    return true
  }
}

function readSavedUsername(shouldRemember: boolean): string {
  if (!shouldRemember) return ''
  try {
    return localStorage.getItem(LOGIN_USERNAME_KEY) || ''
  } catch {
    return ''
  }
}

interface AuthProviderItem {
  id: string
  type: 'system' | 'plugin'
  method?: string
  name: string
  enabled?: boolean
}

type ErrorField = 'username' | 'password' | 'otp' | null
type TransitionPhase = 'idle' | 'confirmed' | 'exiting'

const FIELD_SHELL_CLASS =
  'group relative flex items-center h-[42px] rounded-[10px] border border-[var(--border-hairline)] bg-[var(--field-bg)] [box-shadow:var(--field-inset-shadow)] hover:border-[var(--border-strong)] hover:bg-[var(--field-hover-bg)] focus-within:border-[var(--accent-primary)] focus-within:bg-[var(--bg-surface)] focus-within:ring-[3px] focus-within:ring-[var(--accent-primary)]/22 transition-[background-color,border-color,box-shadow] duration-200'

const FIELD_SHELL_ERROR_CLASS =
  'border-[var(--status-err)] focus-within:border-[var(--status-err)] focus-within:ring-[var(--status-err)]/22'

/**
 * The Quiet Workbench · 丝绒暗房聚焦登录页（Velvet Sanctuary）+ 幕启舒展（Curtain Aperture）转场：
 * 顶部克制冷鸢尾漫射柔光、哑光炭黑/素纸单层居中精装卡片、自动两步验证切入、HTTPS 门控 Passkey 与无缝三层错峰进场。
 */
export default function LoginPage() {
  const navigate = useNavigate()
  const setSession = useAuthStore(s => s.setSession)
  const theme = useUIStore(s => s.theme)
  const toggleTheme = useUIStore(s => s.toggleTheme)

  const [initialRemember] = useState<boolean>(readInitialRemember)
  const [initialUsername] = useState<string>(() => readSavedUsername(initialRemember))

  const [remember, setRemember] = useState<boolean>(initialRemember)
  const [username, setUsername] = useState<string>(initialUsername)
  const [password, setPassword] = useState('')
  const [passwordVisible, setPasswordVisible] = useState(false)
  const [otpCode, setOtpCode] = useState('')
  const [mfaStep, setMfaStep] = useState(false)
  const [submitting, setSubmitting] = useState(false)
  const [passkeyBusy, setPasskeyBusy] = useState(false)
  const [transitionPhase, setTransitionPhase] = useState<TransitionPhase>('idle')
  const [errorMessage, setErrorMessage] = useState('')
  const [errorField, setErrorField] = useState<ErrorField>(null)
  const [hasPasskeyProvider, setHasPasskeyProvider] = useState(false)

  const usernameRef = useRef<HTMLInputElement | null>(null)
  const passwordRef = useRef<HTMLInputElement | null>(null)
  const otpRef = useRef<HTMLInputElement | null>(null)
  const timersRef = useRef<number[]>([])

  const webAuthnSupport = useMemo(() => checkWebAuthnSupport('authenticate'), [])

  useEffect(() => {
    return () => {
      timersRef.current.forEach(id => window.clearTimeout(id))
      timersRef.current = []
    }
  }, [])

  // 智能初始焦点：已记住用户名时直接聚焦密码框，否则聚焦账号框
  useEffect(() => {
    if (mfaStep) {
      otpRef.current?.focus()
      return
    }
    if (initialUsername) {
      passwordRef.current?.focus()
    } else {
      usernameRef.current?.focus()
    }
  }, [mfaStep, initialUsername])

  useEffect(() => {
    let active = true
    api
      .get<AuthProviderItem[]>('auth/providers', undefined, { skipAuthRedirect: true })
      .then(list => {
        if (!active || !Array.isArray(list)) return
        setHasPasskeyProvider(
          list.some(p => p.type === 'system' && p.method === 'passkey' && p.enabled !== false),
        )
      })
      .catch(() => {
        // 忽略登录方式探测异常，保留账密登录可用
      })
    return () => {
      active = false
    }
  }, [])

  const focusField = (field: ErrorField) => {
    setErrorField(field)
    if (field === 'username') {
      usernameRef.current?.focus()
    } else if (field === 'password') {
      passwordRef.current?.focus()
    } else if (field === 'otp') {
      otpRef.current?.focus()
    }
  }

  const completeLogin = (res: {
    access_token?: string
    super_user?: boolean
    user_id?: number
    user_name?: string
    avatar?: string
    wizard?: boolean
  }) => {
    if (!res.access_token) return
    const user: CurrentUser = {
      id: res.user_id || 1,
      name: res.user_name || username.trim() || 'admin',
      is_superuser: Boolean(res.super_user),
      avatar: res.avatar,
    }
    setSession(res.access_token, user, remember)
    try {
      localStorage.setItem(LOGIN_REMEMBER_KEY, remember ? '1' : '0')
      if (remember) {
        localStorage.setItem(LOGIN_USERNAME_KEY, user.name)
      } else {
        localStorage.removeItem(LOGIN_USERNAME_KEY)
      }
    } catch {
      // 忽略浏览器存储访问受限场景
    }

    const targetPath = res.wizard && user.is_superuser ? '/setup' : '/'
    markLoginEntrance()

    // 减少动态效果或测试环境直接即时跳转，零额外延迟
    if (shouldSkipLoginTransition()) {
      toast.success(`欢迎回来，${user.name}`)
      navigate(targetPath, { replace: true })
      return
    }

    // 退场期间预热目标页面分包，确保切入工作台零白屏/骨架屏闪烁
    if (targetPath === '/') {
      void import('@/features/dashboard/DashboardPage')
    } else {
      void import('@/features/setup/SetupWizardPage')
    }

    // 阶段 1（0-180ms）：按钮原地演变为确认态 -> 阶段 2（180-430ms）：登录卡微缩柔焦退场 -> 阶段 3：切入工作台三层错峰幕启
    setTransitionPhase('confirmed')
    const exitTimer = window.setTimeout(() => {
      setTransitionPhase('exiting')
    }, 180)
    const navTimer = window.setTimeout(() => {
      toast.success(`欢迎回来，${user.name}`)
      navigate(targetPath, { replace: true })
    }, 430)
    timersRef.current.push(exitTimer, navTimer)
  }

  const submitCredentials = async (withOtp: boolean, otpOverride?: string) => {
    if (submitting || transitionPhase !== 'idle') return
    setErrorMessage('')
    setErrorField(null)

    const trimmedUser = username.trim()
    if (!trimmedUser) {
      setErrorMessage('请输入账号')
      focusField('username')
      return
    }
    if (!password) {
      setErrorMessage('请输入密码')
      focusField('password')
      return
    }

    const cleanOtp = (otpOverride ?? otpCode).replace(/\D/g, '').slice(0, 6)
    if (withOtp && cleanOtp.length < 6) {
      setErrorMessage('请输入完整的 6 位动态验证码')
      focusField('otp')
      return
    }

    setSubmitting(true)
    try {
      const formPayload: Record<string, string> = {
        username: trimmedUser,
        password,
      }
      if (withOtp && cleanOtp) {
        formPayload.otp_password = cleanOtp
      }

      const res = await api.postForm<{
        access_token?: string
        super_user?: boolean
        user_id?: number
        user_name?: string
        avatar?: string
        wizard?: boolean
        need_otp?: boolean
        message?: string
      }>('login/access-token', formPayload, { skipAuthRedirect: true })

      if (res.need_otp) {
        setMfaStep(true)
        setOtpCode('')
        setErrorMessage('')
        setErrorField(null)
        return
      }
      if (!res.access_token) {
        setErrorMessage(res.message || '账号或密码不正确')
        focusField(withOtp ? 'otp' : 'password')
        if (withOtp) setOtpCode('')
        return
      }
      completeLogin(res)
    } catch (err) {
      if (err instanceof ApiError && err.status === 401 && err.payload && typeof err.payload === 'object') {
        const payload = err.payload as { mfa_methods?: unknown; data?: { mfa_methods?: unknown } }
        const methods = payload.mfa_methods || payload.data?.mfa_methods
        if (Array.isArray(methods) && methods.length > 0 && !mfaStep) {
          setMfaStep(true)
          setOtpCode('')
          setErrorMessage('')
          setErrorField(null)
          return
        }
      }
      const msg = err instanceof Error && err.message ? err.message : '登录失败，请检查网络或凭据'
      setErrorMessage(msg)
      if (withOtp) {
        setOtpCode('')
        focusField('otp')
      } else {
        focusField('password')
      }
    } finally {
      setSubmitting(false)
    }
  }

  const handlePasskeyLogin = async () => {
    if (passkeyBusy || submitting || transitionPhase !== 'idle') return
    setErrorMessage('')
    setErrorField(null)
    if (!webAuthnSupport.supported) {
      setErrorMessage(webAuthnSupport.message || '通行密钥需通过 HTTPS 域名访问')
      return
    }
    setPasskeyBusy(true)
    try {
      const startRes = await api.post<{
        success?: boolean
        message?: string
        challenge_id?: string
        transaction_token?: string
        options?: unknown
        data?: { options?: unknown; transaction_token?: string }
      }>(
        'mfa/passkey/authenticate/start',
        { username: username.trim() || undefined },
        { skipAuthRedirect: true },
      )
      if (startRes?.success === false) {
        setErrorMessage(startRes.message || '尚未绑定通行密钥，请先用账号密码登录后在「个人中心」完成绑定。')
        return
      }
      const rawOptions = startRes?.options || startRes?.data?.options
      if (!rawOptions) {
        setErrorMessage('尚未绑定通行密钥，请先用账号密码登录后在「个人中心」完成绑定。')
        return
      }
      const publicKey = prepareAuthenticationOptions(rawOptions)
      const credential = (await navigator.credentials.get({ publicKey })) as PublicKeyCredential | null
      if (!credential) {
        setErrorMessage('已取消通行密钥验证')
        return
      }
      const finishRes = await api.post<{
        access_token?: string
        user_id?: number
        user_name?: string
        super_user?: boolean
        avatar?: string
        wizard?: boolean
      }>(
        'mfa/passkey/authenticate/finish',
        {
          challenge_id: startRes.challenge_id,
          transaction_token: startRes.data?.transaction_token || startRes.transaction_token,
          credential: serializeAuthenticationCredential(credential),
        },
        { skipAuthRedirect: true },
      )
      if (finishRes?.access_token) {
        completeLogin(finishRes)
      } else {
        setErrorMessage('通行密钥认证未返回有效令牌')
      }
    } catch (err) {
      setErrorMessage(formatWebAuthnError(err, 'authenticate'))
    } finally {
      setPasskeyBusy(false)
    }
  }

  const isDark = theme === 'dark'
  const isConfirmed = transitionPhase !== 'idle'
  const isExiting = transitionPhase === 'exiting'

  return (
    <div
      data-login-visual-profile={theme}
      data-login-phase={transitionPhase}
      className="relative min-h-dvh flex flex-col items-center justify-between bg-[var(--bg-canvas)] text-[var(--fg-primary)] overflow-hidden pt-[calc(var(--safe-top)+var(--pwa-top-buffer,0px)+20px)] pb-[calc(var(--safe-bottom)+22px)] pl-[calc(var(--safe-left)+16px)] pr-[calc(var(--safe-right)+16px)]"
    >
      {/* 丝绒暗房顶部克制冷鸢尾穹顶柔光（随主题与强调色自动联动，零霓虹外溢） */}
      <div
        aria-hidden="true"
        className="pointer-events-none fixed inset-0 transition-opacity duration-300"
        style={{
          backgroundImage: 'var(--login-dome-glow)',
          opacity: isExiting ? 0 : 1,
        }}
      />

      {/* 右上低调主题切换钮 */}
      <button
        type="button"
        onClick={toggleTheme}
        aria-label={isDark ? '切换亮色模式' : '切换暗色模式'}
        title={isDark ? '切换亮色模式' : '切换暗色模式'}
        className="mp-touch-target fixed top-[calc(var(--safe-top)+var(--pwa-top-buffer,0px)+14px)] right-[calc(var(--safe-right)+16px)] z-10 h-10 w-10 sm:h-9 sm:w-9 rounded-[9px] flex items-center justify-center text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] transition-colors cursor-pointer"
      >
        {isDark ? <Sun className="h-[17px] w-[17px]" /> : <Moon className="h-[17px] w-[17px]" />}
      </button>

      {/* 上方视觉平衡占位，使卡片在桌面端略高于几何中心、重心更舒展 */}
      <div aria-hidden="true" className="h-6 sm:h-8 shrink-0" />

      {/* 居中 404px 丝绒暗房聚焦登录卡片 */}
      <main
        className={cn(
          'relative z-10 w-full max-w-[404px] my-auto',
          isExiting ? 'mp-login-exit' : 'mp-login-enter',
        )}
      >
        <div className="group/card rounded-[16px] p-[28px_22px_24px] sm:p-[36px_32px_28px] overflow-hidden border border-[var(--border-hairline)] bg-[var(--login-card-bg)] [box-shadow:var(--card-shadow)]">
          {/* 温润品牌区：无框凹槽 Logo + 唯一语义 h1 + 简洁副标 */}
          <div className="flex flex-col items-center text-center mb-7">
            <span
              aria-hidden="true"
              className="h-[54px] w-[54px] rounded-[15px] inline-flex items-center justify-center bg-[var(--surface-recessed)] mb-3.5 transition-transform duration-300 motion-safe:group-hover/card:-translate-y-px"
            >
              <NeoLogoMark className="h-[34px] w-[34px]" />
            </span>

            <PageTitle visible className="text-[19px] sm:text-[20px] font-semibold tracking-[-0.02em] leading-[1.35]">
              <span className="sr-only">登录 · </span>
              {mfaStep ? '两步验证' : 'MoviePilot Neo'}
            </PageTitle>
            <p className="mt-1.5 text-[12.5px] leading-[1.5] text-[var(--fg-muted)]">
              {mfaStep ? (
                <>
                  正在验证账号{' '}
                  <span className="font-mono font-medium text-[var(--fg-secondary)]">{username.trim()}</span>
                </>
              ) : (
                '登录私有影音自动化工作台'
              )}
            </p>
          </div>

          {mfaStep ? (
            /* 原地切换二次验证步骤（仅在账密校验后由后端要求触发） */
            <form
              onSubmit={e => {
                e.preventDefault()
                void submitCredentials(true)
              }}
              className="flex flex-col gap-4 mp-anim-tab-in"
            >
              <div className="rounded-[10px] bg-[var(--surface-recessed)] px-3.5 py-2.5 flex items-center gap-2.5 text-[12px] leading-[1.5] text-[var(--fg-secondary)]">
                <ShieldCheck className="h-4 w-4 shrink-0 text-[var(--accent-text)]" />
                <span>请输入身份验证器中的 6 位动态验证码，输满后自动提交</span>
              </div>

              <div className="flex flex-col gap-1.5">
                <label htmlFor="login-otp" className="text-[12px] font-medium text-[var(--fg-secondary)] pl-0.5">
                  动态验证码
                </label>
                <div className={cn(FIELD_SHELL_CLASS, errorField === 'otp' && FIELD_SHELL_ERROR_CLASS)}>
                  <span className="pointer-events-none absolute left-3 inset-y-0 w-5 inline-flex items-center justify-center text-[var(--fg-muted)] group-focus-within:text-[var(--accent-text)] transition-colors">
                    <ShieldCheck className="h-[17px] w-[17px]" />
                  </span>
                  <input
                    ref={otpRef}
                    id="login-otp"
                    type="text"
                    inputMode="numeric"
                    autoComplete="one-time-code"
                    value={otpCode}
                    disabled={isConfirmed}
                    aria-invalid={errorField === 'otp' || undefined}
                    onChange={e => {
                      const clean = e.target.value.replace(/\D/g, '').slice(0, 6)
                      setOtpCode(clean)
                      if (errorField === 'otp') {
                        setErrorField(null)
                        setErrorMessage('')
                      }
                      if (clean.length === 6 && !submitting && transitionPhase === 'idle') {
                        void submitCredentials(true, clean)
                      }
                    }}
                    placeholder="000000"
                    required
                    className="h-full w-full bg-transparent border-0 outline-none pl-[40px] pr-3.5 font-mono tabular-nums text-[16px] font-medium tracking-[0.3em] text-[var(--fg-primary)] placeholder:text-[var(--fg-muted)]"
                  />
                </div>
              </div>

              {errorMessage && (
                <InlineNote tone="err" role="alert">
                  {errorMessage}
                </InlineNote>
              )}

              <Button
                type="submit"
                variant="primary"
                loading={submitting && !isConfirmed}
                disabled={isConfirmed}
                className={cn(
                  'h-[42px] w-full rounded-[10px] text-[13.5px] font-semibold tracking-[0.01em] transition-[background-color,box-shadow,transform] duration-200',
                  isConfirmed && '!bg-[var(--status-ok)] !text-white !opacity-100',
                )}
              >
                {isConfirmed ? (
                  <span className="inline-flex items-center gap-1.5 mp-anim-check-in">
                    <Check className="h-4 w-4 stroke-[2.5]" />
                    <span>验证通过</span>
                  </span>
                ) : (
                  '验证并登录'
                )}
              </Button>

              <button
                type="button"
                disabled={isConfirmed}
                onClick={() => {
                  setMfaStep(false)
                  setOtpCode('')
                  setErrorMessage('')
                  setErrorField(null)
                }}
                className="h-9 w-full rounded-[8px] text-[12.5px] font-medium text-[var(--fg-secondary)] hover:text-[var(--fg-primary)] hover:bg-[var(--tile-bg)] inline-flex items-center justify-center gap-1.5 transition-colors cursor-pointer disabled:opacity-50"
              >
                <ArrowLeft className="h-3.5 w-3.5" />
                <span>返回账号密码登录</span>
              </button>
            </form>
          ) : (
            /* 账号密码主表单 */
            <form
              method="post"
              action="/login/access-token"
              autoComplete="on"
              noValidate
              onSubmit={e => {
                e.preventDefault()
                void submitCredentials(false)
              }}
              className="flex flex-col"
            >
              <div className="flex flex-col gap-4">
                {/* 账号 */}
                <div className="flex flex-col gap-1.5">
                  <label htmlFor="username" className="text-[12px] font-medium text-[var(--fg-secondary)] pl-0.5">
                    账号
                  </label>
                  <div className={cn(FIELD_SHELL_CLASS, errorField === 'username' && FIELD_SHELL_ERROR_CLASS)}>
                    <span className="pointer-events-none absolute left-3 inset-y-0 w-5 inline-flex items-center justify-center text-[var(--fg-muted)] group-focus-within:text-[var(--accent-text)] transition-colors">
                      <User className="h-[16px] w-[16px]" />
                    </span>
                    <input
                      ref={usernameRef}
                      id="username"
                      name="username"
                      type="text"
                      autoComplete="username webauthn"
                      autoCapitalize="none"
                      spellCheck={false}
                      value={username}
                      disabled={isConfirmed}
                      aria-invalid={errorField === 'username' || undefined}
                      onChange={e => {
                        setUsername(e.target.value)
                        if (errorField === 'username') {
                          setErrorField(null)
                          setErrorMessage('')
                        }
                      }}
                      placeholder="用户名或媒体服务器账号"
                      required
                      className="h-full w-full bg-transparent border-0 outline-none pl-[38px] pr-3.5 text-[13.5px] text-[var(--fg-primary)] placeholder:text-[var(--fg-muted)]"
                    />
                  </div>
                </div>

                {/* 密码 */}
                <div className="flex flex-col gap-1.5">
                  <label htmlFor="password" className="text-[12px] font-medium text-[var(--fg-secondary)] pl-0.5">
                    密码
                  </label>
                  <div className={cn(FIELD_SHELL_CLASS, errorField === 'password' && FIELD_SHELL_ERROR_CLASS)}>
                    <span className="pointer-events-none absolute left-3 inset-y-0 w-5 inline-flex items-center justify-center text-[var(--fg-muted)] group-focus-within:text-[var(--accent-text)] transition-colors">
                      <Lock className="h-[16px] w-[16px]" />
                    </span>
                    <input
                      ref={passwordRef}
                      id="password"
                      name="password"
                      type={passwordVisible ? 'text' : 'password'}
                      autoComplete="current-password"
                      value={password}
                      disabled={isConfirmed}
                      aria-invalid={errorField === 'password' || undefined}
                      onChange={e => {
                        setPassword(e.target.value)
                        if (errorField === 'password') {
                          setErrorField(null)
                          setErrorMessage('')
                        }
                      }}
                      placeholder="输入登录密码"
                      required
                      className="h-full w-full bg-transparent border-0 outline-none pl-[38px] pr-[42px] text-[13.5px] text-[var(--fg-primary)] placeholder:text-[var(--fg-muted)]"
                    />
                    <button
                      type="button"
                      disabled={isConfirmed}
                      onClick={() => setPasswordVisible(v => !v)}
                      aria-label={passwordVisible ? '隐藏密码' : '显示密码'}
                      aria-pressed={passwordVisible}
                      className="mp-touch-target absolute right-[5px] top-[5px] h-[30px] w-[30px] rounded-[7px] inline-flex items-center justify-center text-[var(--fg-muted)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] transition-colors cursor-pointer disabled:opacity-50"
                    >
                      {passwordVisible ? <EyeOff className="h-[16px] w-[16px]" /> : <Eye className="h-[16px] w-[16px]" />}
                    </button>
                  </div>
                </div>
              </div>

              {/* 选项行：保持登录 */}
              <div className="flex items-center justify-between mt-3 mb-4">
                <label
                  htmlFor="login-remember"
                  className="inline-flex items-center gap-2 min-h-[30px] text-[var(--fg-secondary)] hover:text-[var(--fg-primary)] transition-colors cursor-pointer select-none"
                >
                  <Checkbox
                    id="login-remember"
                    name="remember"
                    aria-label="保持登录"
                    checked={remember}
                    disabled={isConfirmed}
                    onCheckedChange={checked => {
                      const next = checked === true
                      setRemember(next)
                      try {
                        localStorage.setItem(LOGIN_REMEMBER_KEY, next ? '1' : '0')
                        if (!next) localStorage.removeItem(LOGIN_USERNAME_KEY)
                      } catch {
                        // ignore
                      }
                    }}
                  />
                  <span className="text-[12.5px] font-medium">保持登录</span>
                </label>
              </div>

              {/* 报错提示置于提交按钮紧上方，避免移动端软键盘遮挡 */}
              {errorMessage && (
                <InlineNote tone="err" role="alert" className="mb-3.5">
                  {errorMessage}
                </InlineNote>
              )}

              {/* 全宽 42px 主色实心登录按钮（验证通过原地平滑演变为确认态） */}
              <Button
                type="submit"
                variant="primary"
                loading={submitting && !isConfirmed}
                disabled={isConfirmed}
                className={cn(
                  'h-[42px] w-full rounded-[10px] text-[13.5px] font-semibold tracking-[0.02em] transition-[background-color,box-shadow,transform] duration-200',
                  isConfirmed && '!bg-[var(--status-ok)] !text-white !opacity-100',
                )}
              >
                {isConfirmed ? (
                  <span className="inline-flex items-center gap-1.5 mp-anim-check-in">
                    <Check className="h-4 w-4 stroke-[2.5]" />
                    <span>验证通过</span>
                  </span>
                ) : (
                  '登录'
                )}
              </Button>

              {/* Passkey 通行密钥登录：轻盈极细发丝分隔 + 柔和中性瓦片按钮，消除笨重长分割线 */}
              {hasPasskeyProvider && webAuthnSupport.supported && (
                <div className="mt-5 pt-5 border-t border-[var(--border-subtle)]">
                  <Button
                    type="button"
                    variant="secondary"
                    loading={passkeyBusy}
                    disabled={submitting || isConfirmed}
                    onClick={() => void handlePasskeyLogin()}
                    className="h-[40px] w-full rounded-[10px] text-[13px] font-medium text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]"
                  >
                    {!passkeyBusy && <KeyRound className="h-[15px] w-[15px] text-[var(--accent-text)]" />}
                    <span>使用通行密钥登录</span>
                  </Button>
                </div>
              )}

              {hasPasskeyProvider && !webAuthnSupport.supported && (
                <InlineNote tone="neutral" className="mt-4">
                  {webAuthnSupport.message || '通行密钥需通过 HTTPS 域名访问'}
                </InlineNote>
              )}
            </form>
          )}
        </div>
      </main>

      {/* 底部安静部署提示，随退场动画轻缓淡出 */}
      <p
        className={cn(
          'relative z-10 mt-6 text-center text-[12px] text-[var(--fg-muted)] transition-opacity duration-200',
          isExiting && 'opacity-0',
        )}
      >
        首次部署初始密码可在容器日志中查看
      </p>
    </div>
  )
}
