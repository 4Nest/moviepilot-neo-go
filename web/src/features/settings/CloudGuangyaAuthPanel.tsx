import { useEffect, useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import QRCode from 'qrcode'
import {
  CheckCircle2,
  Cloud,
  FlaskConical,
  KeyRound,
  QrCode,
  RefreshCw,
  Trash2,
  X,
} from 'lucide-react'
import {
  Badge,
  Button,
  Input,
  Label,
  SegmentedControl,
  formatBytes,
  toast,
} from '@/design-system'
import { api } from '@/lib/api/client'
import type { CloudGuangyaStatusInfo } from '@/lib/api/types'

interface CloudGuangyaAuthPanelProps {
  open: boolean
  isNew: boolean
  config: Record<string, any>
  onUpdateConfig: (key: string, value: any) => void
  onAuthorized?: () => void
  onCleared?: () => void
}

/** 判断表单中的 token 字符串是否为后端脱敏掩码（如 "******" 或 "XX******YY"） */
function isMaskedSecretValue(raw: unknown): boolean {
  const val = String(raw || '').trim()
  if (!val) return false
  return val.includes('******') || /^\*{4,}$/.test(val)
}

function isAbortLikeError(err: unknown): boolean {
  return Boolean(err && typeof err === 'object' && 'name' in err && (err as { name?: unknown }).name === 'AbortError')
}

export function CloudGuangyaAuthPanel({
  open,
  isNew,
  config,
  onUpdateConfig,
  onAuthorized,
  onCleared,
}: CloudGuangyaAuthPanelProps) {
  const queryClient = useQueryClient()
  const [authTab, setAuthTab] = useState<'qr' | 'manual'>('qr')
  const [qrLoginId, setQrLoginId] = useState('')
  const [qrImageUrl, setQrImageUrl] = useState('')
  const [qrStatus, setQrStatus] = useState<'idle' | 'waiting' | 'confirmed' | 'expired' | 'failed'>('idle')
  const [qrHint, setQrHint] = useState('')
  const [qrCountdown, setQrCountdown] = useState(0)
  const [qrIntervalSec, setQrIntervalSec] = useState(3)
  const [testedInfo, setTestedInfo] = useState<CloudGuangyaStatusInfo | null>(null)
  const [confirmClear, setConfirmClear] = useState(false)
  const pollTimerRef = useRef<number | null>(null)
  const activeLoginRef = useRef('')
  const mountedRef = useRef(true)
  const openRef = useRef(open)
  const authTabRef = useRef<'qr' | 'manual'>(authTab)
  const activeRunIdRef = useRef(0)
  const startAbortRef = useRef<AbortController | null>(null)
  const pollAbortRef = useRef<AbortController | null>(null)
  const testAbortRef = useRef<AbortController | null>(null)
  const testRunIdRef = useRef(0)

  openRef.current = open
  authTabRef.current = authTab

  const statusQ = useQuery({
    queryKey: ['storage', 'usage', 'guangya'],
    queryFn: () => api.get<CloudGuangyaStatusInfo>('storage/usage/guangya').catch(() => null),
    enabled: open,
    staleTime: 15_000,
  })

  const clearPollTimer = () => {
    if (pollTimerRef.current !== null) {
      window.clearTimeout(pollTimerRef.current)
      pollTimerRef.current = null
    }
  }

  const abortInFlightQRRequests = () => {
    startAbortRef.current?.abort()
    startAbortRef.current = null
    pollAbortRef.current?.abort()
    pollAbortRef.current = null
  }

  const abortInFlightTestRequest = () => {
    testRunIdRef.current += 1
    testAbortRef.current?.abort()
    testAbortRef.current = null
  }

  const cancelActiveQR = async (silent = true, skipStateUpdate = false) => {
    activeRunIdRef.current += 1
    clearPollTimer()
    abortInFlightQRRequests()
    const currentId = activeLoginRef.current
    activeLoginRef.current = ''
    if (!skipStateUpdate && mountedRef.current) {
      setQrLoginId('')
      setQrImageUrl('')
      setQrCountdown(0)
      if (!silent) {
        setQrStatus('idle')
        setQrHint('')
      }
    }
    if (currentId) {
      await api.post('cloud/guangya/qr/cancel', { login_id: currentId }).catch(() => null)
    }
  }

  // 组件卸载时彻底清理定时器、中止在途请求并释放服务端扫码会话
  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
      abortInFlightTestRequest()
      void cancelActiveQR(true, true)
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  useEffect(() => {
    if (!open) {
      abortInFlightTestRequest()
      void cancelActiveQR(true)
      setTestedInfo(null)
      setConfirmClear(false)
      setQrStatus('idle')
      setQrHint('')
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open])

  // 倒计时
  useEffect(() => {
    if (qrStatus !== 'waiting' || qrCountdown <= 0) return
    const t = window.setInterval(() => {
      setQrCountdown(prev => {
        if (prev <= 1) {
          setQrStatus('expired')
          setQrHint('二维码已过期，请重新生成')
          clearPollTimer()
          pollAbortRef.current?.abort()
          pollAbortRef.current = null
          return 0
        }
        return prev - 1
      })
    }, 1000)
    return () => window.clearInterval(t)
  }, [qrStatus, qrCountdown])

  // 自动轮询扫码结果（严格绑定 open、qr Tab、runId 与 AbortController）
  useEffect(() => {
    if (!open || authTab !== 'qr' || qrStatus !== 'waiting' || !qrLoginId) return
    let disposed = false
    const runId = activeRunIdRef.current
    const isStillCurrent = () =>
      !disposed &&
      mountedRef.current &&
      openRef.current &&
      authTabRef.current === 'qr' &&
      activeRunIdRef.current === runId &&
      activeLoginRef.current === qrLoginId

    const poll = async () => {
      if (!isStillCurrent()) return
      pollAbortRef.current?.abort()
      const controller = new AbortController()
      pollAbortRef.current = controller
      try {
        const res = await api.get<{
          success?: boolean
          message?: string
          data?: {
            status?: string
            message?: string
            user_name?: string
            user_id_masked?: string
            interval?: number
          }
        }>(`cloud/guangya/qr/poll?login_id=${encodeURIComponent(qrLoginId)}`, undefined, {
          signal: controller.signal,
        })
        if (controller.signal.aborted || !isStillCurrent()) return
        const st = res?.data?.status || ''
        if (st === 'confirmed') {
          clearPollTimer()
          activeLoginRef.current = ''
          setQrStatus('confirmed')
          setQrHint(`授权成功${res?.data?.user_name ? ` · ${res.data.user_name}` : ''}`)
          setQrCountdown(0)
          toast.success('光鸭云盘扫码授权成功')
          void statusQ.refetch()
          void queryClient.invalidateQueries({ queryKey: ['cloud', 'guangya', 'status'] })
          void queryClient.invalidateQueries({ queryKey: ['cloud', 'guangya', 'offline'] })
          void queryClient.invalidateQueries({ queryKey: ['storage', 'usage', 'guangya'] })
          void queryClient.invalidateQueries({ queryKey: ['dashboard', 'storage'] })
          void queryClient.invalidateQueries({ queryKey: ['system', 'settings-hydration'] })
          onAuthorized?.()
          return
        }
        if (st === 'expired' || st === 'cancelled' || st === 'failed') {
          clearPollTimer()
          activeLoginRef.current = ''
          setQrStatus(st === 'expired' ? 'expired' : 'failed')
          setQrHint(res?.data?.message || res?.message || '扫码授权未完成，请重新生成二维码')
          setQrCountdown(0)
          return
        }
        const nextWait = Math.max(2, Number(res?.data?.interval) || qrIntervalSec) * 1000
        if (isStillCurrent()) {
          pollTimerRef.current = window.setTimeout(poll, nextWait)
        }
      } catch (err) {
        if (controller.signal.aborted || isAbortLikeError(err)) return
        if (isStillCurrent()) {
          pollTimerRef.current = window.setTimeout(poll, Math.max(3, qrIntervalSec) * 1000)
        }
      } finally {
        if (pollAbortRef.current === controller) {
          pollAbortRef.current = null
        }
      }
    }
    pollTimerRef.current = window.setTimeout(poll, Math.max(2, qrIntervalSec) * 1000)
    return () => {
      disposed = true
      clearPollTimer()
      pollAbortRef.current?.abort()
      pollAbortRef.current = null
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, authTab, qrStatus, qrLoginId, qrIntervalSec])

  const startQRMut = useMutation({
    mutationFn: async () => {
      await cancelActiveQR(true)
      const runId = ++activeRunIdRef.current
      const controller = new AbortController()
      startAbortRef.current = controller
      const isRunStale = () =>
        !mountedRef.current ||
        !openRef.current ||
        authTabRef.current !== 'qr' ||
        activeRunIdRef.current !== runId ||
        controller.signal.aborted

      try {
        const res = await api.post<{
          success?: boolean
          message?: string
          data?: {
            login_id?: string
            qr_content?: string
            verification_url?: string
            expires_in?: number
            interval?: number
          }
        }>(
          'cloud/guangya/qr/start',
          {
            client_id: String(config?.client_id || '').trim(),
          },
          { signal: controller.signal },
        )
        const loginId = String(res?.data?.login_id || '').trim()
        if (isRunStale()) {
          // 切 Tab / 关闭弹窗 / 并发重生成后迟到的扫码会话必须主动释放，防止孤儿会话与偷跑轮询
          if (loginId) {
            void api.post('cloud/guangya/qr/cancel', { login_id: loginId }).catch(() => null)
          }
          return { stale: true as const, runId }
        }
        if (!res?.success || !loginId) {
          throw new Error(res?.message || '发起光鸭扫码授权失败')
        }
        const qrText = String(res.data?.qr_content || res.data?.verification_url || '').trim()
        if (!qrText) {
          void api.post('cloud/guangya/qr/cancel', { login_id: loginId }).catch(() => null)
          throw new Error('后端未返回有效的二维码链接')
        }
        const dataUrl = await QRCode.toDataURL(qrText, {
          width: 184,
          margin: 1,
          color: { dark: '#111827', light: '#ffffff' },
        })
        if (isRunStale()) {
          void api.post('cloud/guangya/qr/cancel', { login_id: loginId }).catch(() => null)
          return { stale: true as const, runId }
        }
        return {
          stale: false as const,
          runId,
          loginId,
          dataUrl,
          expiresIn: Number(res.data?.expires_in) || 120,
          interval: Number(res.data?.interval) || 3,
        }
      } finally {
        if (startAbortRef.current === controller) {
          startAbortRef.current = null
        }
      }
    },
    onSuccess: data => {
      if (
        data.stale ||
        !mountedRef.current ||
        !openRef.current ||
        authTabRef.current !== 'qr' ||
        activeRunIdRef.current !== data.runId
      ) {
        if (!data.stale && data.loginId) {
          void api.post('cloud/guangya/qr/cancel', { login_id: data.loginId }).catch(() => null)
        }
        return
      }
      activeLoginRef.current = data.loginId
      setQrLoginId(data.loginId)
      setQrImageUrl(data.dataUrl)
      setQrCountdown(data.expiresIn)
      setQrIntervalSec(data.interval)
      setQrStatus('waiting')
      setQrHint('请打开光鸭云盘 App 扫一扫确认登录')
    },
    onError: err => {
      if (isAbortLikeError(err) || !mountedRef.current || !openRef.current || authTabRef.current !== 'qr') {
        return
      }
      setQrStatus('failed')
      const msg = err instanceof Error ? err.message : '发起光鸭扫码失败'
      setQrHint(msg)
      toast.error(msg)
    },
  })

  const testMut = useMutation({
    mutationFn: async () => {
      abortInFlightTestRequest()
      const runId = testRunIdRef.current
      const controller = new AbortController()
      testAbortRef.current = controller
      const rawRT = String(config?.refresh_token || '').trim()
      const rawAT = String(config?.access_token || '').trim()
      const clientId = String(config?.client_id || '').trim()
      const rootId = String(config?.root_id || '').trim()
      // 脱敏掩码（****** 或 XX******YY）不作为明文 token 回传，交由后端继承已存凭据并叠加草稿 client_id / root_id 合并测试
      const payload: Record<string, string> = {
        client_id: clientId,
        root_id: rootId,
      }
      if (rawRT && !isMaskedSecretValue(rawRT)) {
        payload.refresh_token = rawRT
      }
      if (rawAT && !isMaskedSecretValue(rawAT)) {
        payload.access_token = rawAT
      }
      try {
        const res = await api.post<{ success?: boolean; message?: string; data?: CloudGuangyaStatusInfo }>(
          'cloud/guangya/test',
          payload,
          { signal: controller.signal },
        )
        return { res, runId }
      } finally {
        if (testAbortRef.current === controller) {
          testAbortRef.current = null
        }
      }
    },
    onSuccess: ({ res, runId }) => {
      if (!mountedRef.current || !openRef.current || testRunIdRef.current !== runId) {
        return
      }
      if (res?.success) {
        if (res.data) {
          setTestedInfo({ configured: true, healthy: true, ...res.data })
        }
        toast.success(res.message || '光鸭云盘连接正常')
      } else {
        toast.error(res?.message || '光鸭云盘连接测试失败')
      }
    },
    onError: err => {
      if (isAbortLikeError(err) || !mountedRef.current || !openRef.current) {
        return
      }
      toast.error(err instanceof Error ? err.message : '光鸭云盘连接测试失败')
    },
  })

  const clearMut = useMutation({
    mutationFn: () => api.delete<{ success?: boolean; message?: string }>('cloud/guangya/auth'),
    onMutate: () => {
      // 清除凭据前立即中止在途测试连接，杜绝慢响应在清除后回写旧账号 testedInfo
      abortInFlightTestRequest()
    },
    onSuccess: res => {
      if (res && res.success === false) {
        toast.error(res.message || '清除光鸭云盘凭据失败')
        return
      }
      abortInFlightTestRequest()
      setConfirmClear(false)
      setTestedInfo(null)
      setQrStatus('idle')
      setQrHint('')
      toast.success(res?.message || '已清除光鸭云盘凭据')
      queryClient.removeQueries({ queryKey: ['cloud', 'guangya', 'offline'] })
      void statusQ.refetch()
      void queryClient.invalidateQueries({ queryKey: ['cloud', 'guangya', 'status'] })
      void queryClient.invalidateQueries({ queryKey: ['cloud', 'guangya', 'offline'] })
      void queryClient.invalidateQueries({ queryKey: ['storage', 'usage', 'guangya'] })
      void queryClient.invalidateQueries({ queryKey: ['dashboard', 'storage'] })
      void queryClient.invalidateQueries({ queryKey: ['system', 'settings-hydration'] })
      onCleared?.()
    },
    onError: err => {
      toast.error(err instanceof Error ? err.message : '清除光鸭云盘凭据失败')
    },
  })

  const info = testedInfo || statusQ.data
  const total = info?.total || 0
  const used =
    info?.used !== undefined
      ? info.used
      : total > 0 && info?.available !== undefined
        ? Math.max(0, total - info.available)
        : 0
  const pct = total > 0 ? Math.min(100, Math.round((used / total) * 1000) / 10) : 0
  const hasAnyAuth = Boolean(
    info?.configured ||
      String(config?.refresh_token || '').trim() ||
      String(config?.access_token || '').trim(),
  )

  return (
    <div className="sm:col-span-2 space-y-4">
      {info?.configured && (
        <div className="mp-well p-3 space-y-2">
          <div className="flex items-center justify-between gap-2 flex-wrap">
            <div className="flex items-center gap-2 min-w-0">
              <div className="h-9 w-9 rounded-full bg-[var(--tone-amber-soft)] text-[var(--tone-amber)] flex items-center justify-center shrink-0">
                <Cloud className="h-4 w-4" />
              </div>
              <div className="min-w-0">
                <div className="flex items-center gap-2 flex-wrap">
                  <span className="text-[13px] font-semibold text-[var(--fg-primary)] truncate mp-privacy">
                    {info.user_name || info.user_id_masked || '光鸭云盘已授权'}
                  </span>
                  <Badge tone="ok">已授权</Badge>
                </div>
                {info.user_id_masked && info.user_name && (
                  <div className="mp-text-ui text-[var(--fg-muted)] font-mono mt-1 mp-privacy">
                    UID: {info.user_id_masked}
                  </div>
                )}
              </div>
            </div>
            {total > 0 && (
              <div className="text-right mp-text-ui tabular-nums text-[var(--fg-secondary)]">
                <div>
                  已用 {info.used_format || formatBytes(used)} / {info.total_format || formatBytes(total)}
                </div>
                <div className="text-[var(--fg-muted)]">
                  剩余 {info.remain_format || formatBytes(info.available || 0)}（{pct}%）
                </div>
              </div>
            )}
          </div>
          {total > 0 && (
            <div className="h-1.5 rounded-full bg-[var(--tile-hover-bg)] overflow-hidden">
              <div
                className="h-full bg-[var(--accent-primary)] rounded-full transition-[width] duration-300"
                style={{ width: `${pct}%` }}
              />
            </div>
          )}
        </div>
      )}

      <div className="flex items-center justify-between gap-2 flex-wrap">
        <SegmentedControl<'qr' | 'manual'>
          size="xs"
          value={authTab}
          onValueChange={v => {
            authTabRef.current = v
            setAuthTab(v)
            if (v !== 'qr') void cancelActiveQR(true)
          }}
          options={[
            { value: 'qr', label: 'App 扫码授权' },
            { value: 'manual', label: 'Token / 高级设置' },
          ]}
        />
        <div className="flex items-center gap-2 shrink-0">
          {hasAnyAuth &&
            !isNew &&
            (confirmClear ? (
              <>
                <Button
                  type="button"
                  variant="danger"
                  size="xs"
                  loading={clearMut.isPending}
                  onClick={() => clearMut.mutate()}
                >
                  确认清除
                </Button>
                <Button
                  type="button"
                  variant="ghost"
                  size="xs"
                  disabled={clearMut.isPending}
                  onClick={() => setConfirmClear(false)}
                >
                  取消
                </Button>
              </>
            ) : (
              <Button
                type="button"
                variant="ghost"
                size="xs"
                disabled={clearMut.isPending || testMut.isPending}
                className="text-[var(--status-err)] hover:bg-[var(--status-err-soft)] hover:text-[var(--status-err)]"
                onClick={() => setConfirmClear(true)}
              >
                <Trash2 className="h-3.5 w-3.5" /> 清除凭据
              </Button>
            ))}
          <Button
            type="button"
            variant="secondary"
            size="xs"
            loading={testMut.isPending}
            onClick={() => testMut.mutate()}
          >
            <FlaskConical className="h-3.5 w-3.5" /> 测试连接
          </Button>
        </div>
      </div>

      {authTab === 'qr' ? (
        <div className="mp-well p-4 flex flex-col sm:flex-row items-center gap-4">
          <div className="w-[184px] h-[184px] rounded-[var(--radius-md)] border border-[var(--border-subtle)] bg-white flex items-center justify-center shrink-0 overflow-hidden">
            {qrStatus === 'confirmed' ? (
              <div className="flex flex-col items-center gap-2 text-[var(--status-ok)] p-4 text-center">
                <CheckCircle2 className="h-8 w-8" />
                <span className="text-xs font-semibold">扫码授权完成</span>
              </div>
            ) : qrImageUrl && qrStatus === 'waiting' ? (
              <img src={qrImageUrl} alt="光鸭云盘登录二维码" className="w-full h-full object-contain" />
            ) : (
              <div className="flex flex-col items-center gap-2 text-[var(--fg-muted)] p-4 text-center">
                <QrCode className="h-8 w-8 opacity-60" />
                <span className="text-xs">点击右侧按钮生成二维码</span>
              </div>
            )}
          </div>
          <div className="flex-1 min-w-0 space-y-3 text-center sm:text-left">
            <div>
              <div className="text-sm font-semibold text-[var(--fg-primary)]">使用光鸭云盘 App 扫码登录</div>
              <p className="mt-1 text-xs text-[var(--fg-muted)] leading-5">
                内置官方 Web 端默认 ClientID，开箱即可扫码；扫码后系统会自动加密保存 Refresh Token 并在令牌过期前无感续期。
              </p>
            </div>
            {qrHint && (
              <div className="text-xs text-[var(--fg-secondary)] flex items-center justify-center sm:justify-start gap-2 flex-wrap">
                <span>{qrHint}</span>
                {qrStatus === 'waiting' && qrCountdown > 0 && (
                  <Badge tone="info" className="tabular-nums">
                    {qrCountdown}s
                  </Badge>
                )}
              </div>
            )}
            <div className="flex items-center justify-center sm:justify-start gap-2 flex-wrap">
              <Button
                type="button"
                variant="primary"
                size="sm"
                loading={startQRMut.isPending}
                onClick={() => startQRMut.mutate()}
              >
                <RefreshCw className="h-3.5 w-3.5" />
                {qrStatus === 'waiting' ? '刷新二维码' : '生成扫码二维码'}
              </Button>
              {qrStatus === 'waiting' && (
                <Button type="button" variant="ghost" size="sm" onClick={() => void cancelActiveQR(false)}>
                  <X className="h-3.5 w-3.5" /> 取消
                </Button>
              )}
            </div>
          </div>
        </div>
      ) : (
        <div className="space-y-3">
          <div>
            <Label htmlFor="storage-modal-guangya-rt">
              {isNew ? 'Refresh Token（可选，扫码后自动写入）' : 'Refresh Token（留空保留原值）'}
            </Label>
            <Input
              id="storage-modal-guangya-rt"
              type="password"
              autoComplete="off"
              value={config?.refresh_token || ''}
              onChange={e => onUpdateConfig('refresh_token', e.target.value)}
              placeholder="粘贴光鸭云盘 refresh_token，系统自动换取 access_token 并持续续期"
              className="font-mono text-xs mp-privacy"
            />
          </div>
          <div>
            <Label htmlFor="storage-modal-guangya-at">Access Token（可选，通常留空自动刷新）</Label>
            <Input
              id="storage-modal-guangya-at"
              type="password"
              autoComplete="off"
              value={config?.access_token || ''}
              onChange={e => onUpdateConfig('access_token', e.target.value)}
              placeholder="可选：直接填写短期 access_token"
              className="font-mono text-xs mp-privacy"
            />
          </div>
          <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
            <div>
              <Label htmlFor="storage-modal-guangya-client-id" className="inline-flex items-center gap-1">
                <KeyRound className="h-3.5 w-3.5 text-[var(--fg-muted)]" /> 自定义 Client ID（高级可选）
              </Label>
              <Input
                id="storage-modal-guangya-client-id"
                value={config?.client_id || ''}
                onChange={e => onUpdateConfig('client_id', e.target.value)}
                placeholder="留空使用内置 Web 默认 ClientID"
                className="font-mono text-xs mp-privacy"
              />
            </div>
            <div>
              <Label htmlFor="storage-modal-guangya-root">根目录 ID（可选，默认根目录）</Label>
              <Input
                id="storage-modal-guangya-root"
                value={config?.root_id || ''}
                onChange={e => onUpdateConfig('root_id', e.target.value)}
                placeholder="默认根目录（留空或填 0）"
                className="font-mono text-xs mp-privacy"
              />
            </div>
          </div>
        </div>
      )}
    </div>
  )
}
