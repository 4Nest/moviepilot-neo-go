import { useEffect, useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  CheckCircle2,
  Cloud,
  ExternalLink,
  FlaskConical,
  FolderTree,
  Globe,
  HardDrive,
  KeyRound,
  RefreshCw,
  Shield,
  Trash2,
  Upload,
} from 'lucide-react'
import {
  Badge,
  Button,
  Input,
  Label,
  SegmentedControl,
  Select,
  Switch,
  formatBytes,
  toast,
} from '@/design-system'
import { api } from '@/lib/api/client'
import type { CloudGDriveStatusInfo } from '@/lib/api/types'

interface CloudGDriveAuthPanelProps {
  open: boolean
  isNew: boolean
  config: Record<string, any>
  onUpdateConfig: (key: string, value: any) => void
  onAuthorized?: () => void
  onCleared?: () => void
}

interface GDriveSharedDriveOption {
  id: string
  name: string
  is_my_drive?: boolean
}

function isAbortLikeError(err: unknown): boolean {
  return Boolean(err && typeof err === 'object' && 'name' in err && (err as { name?: unknown }).name === 'AbortError')
}

export function CloudGDriveAuthPanel({
  open,
  config,
  onUpdateConfig,
  onAuthorized,
  onCleared,
}: CloudGDriveAuthPanelProps) {
  const queryClient = useQueryClient()
  const [authMode, setAuthMode] = useState<'oauth2' | 'service_account'>('oauth2')
  const [clientId, setClientId] = useState('')
  const [clientSecret, setClientSecret] = useState('')
  const [refreshToken, setRefreshToken] = useState('')
  const [oauthCodeOrUrl, setOauthCodeOrUrl] = useState('')
  const [oauthState, setOauthState] = useState('')
  const [oauthRedirectUri, setOauthRedirectUri] = useState('')
  const [saJsonText, setSaJsonText] = useState('')
  const [driveId, setDriveId] = useState('')
  const [driveName, setDriveName] = useState('')
  const [rootId, setRootId] = useState('')
  const [proxyMode, setProxyMode] = useState<'inherit' | 'custom' | 'direct'>('inherit')
  const [proxyUrl, setProxyUrl] = useState('')
  const [deliveryMode, setDeliveryMode] = useState<'proxy_stream' | 'worker_302'>('proxy_stream')
  const [workerUrlTemplate, setWorkerUrlTemplate] = useState('')
  const [workerSignSecret, setWorkerSignSecret] = useState('')
  const [resolveShortcuts, setResolveShortcuts] = useState(true)
  const [drives, setDrives] = useState<GDriveSharedDriveOption[]>([])
  const [testedInfo, setTestedInfo] = useState<CloudGDriveStatusInfo | null>(null)
  const [confirmClear, setConfirmClear] = useState(false)

  const hydratedRef = useRef(false)
  const mountedRef = useRef(true)
  const openRef = useRef(open)
  const testAbortRef = useRef<AbortController | null>(null)
  const testRunIdRef = useRef(0)
  const fileInputRef = useRef<HTMLInputElement | null>(null)

  openRef.current = open

  const statusQ = useQuery({
    queryKey: ['cloud', 'gdrive', 'status'],
    queryFn: () => api.get<CloudGDriveStatusInfo>('cloud/gdrive/status').catch(() => null),
    enabled: open,
    staleTime: 10_000,
  })

  const invalidateAllGDriveQueries = () => {
    void statusQ.refetch()
    void queryClient.invalidateQueries({ queryKey: ['cloud', 'gdrive', 'status'] })
    void queryClient.invalidateQueries({ queryKey: ['storage', 'usage', 'gdrive'] })
    void queryClient.invalidateQueries({ queryKey: ['dashboard', 'storage'] })
    void queryClient.invalidateQueries({ queryKey: ['system', 'settings-hydration'] })
  }

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
      testRunIdRef.current += 1
      testAbortRef.current?.abort()
      testAbortRef.current = null
    }
  }, [])

  useEffect(() => {
    if (!open) {
      hydratedRef.current = false
      testRunIdRef.current += 1
      testAbortRef.current?.abort()
      testAbortRef.current = null
      setTestedInfo(null)
      setConfirmClear(false)
      setOauthCodeOrUrl('')
      setSaJsonText('')
      return
    }
  }, [open])

  // 从后端脱敏状态水合表单：首次打开先用父级 config 兜底，待 statusQ.data.config 返回后再权威水合一次
  const hydratedStatusRef = useRef(false)
  useEffect(() => {
    if (!open) {
      hydratedStatusRef.current = false
      return
    }
    const cfg = statusQ.data?.config
    if (cfg && !hydratedStatusRef.current) {
      hydratedStatusRef.current = true
      hydratedRef.current = true
      const nextAuth = (cfg.auth_mode || 'oauth2') === 'service_account' ? 'service_account' : 'oauth2'
      setAuthMode(nextAuth)
      setClientId(String(cfg.client_id || ''))
      setClientSecret('')
      setRefreshToken('')
      setDriveId(String(cfg.drive_id ?? ''))
      setDriveName(String(cfg.drive_name ?? ''))
      setRootId(String(cfg.root_id ?? ''))
      const pm = String(cfg.proxy_mode || 'inherit')
      setProxyMode(pm === 'custom' || pm === 'direct' ? pm : 'inherit')
      setProxyUrl(String(cfg.proxy_url_masked || ''))
      const dm = String(cfg.delivery_mode || 'proxy_stream')
      setDeliveryMode(dm === 'worker_302' ? 'worker_302' : 'proxy_stream')
      setWorkerUrlTemplate(String(cfg.worker_url_template ?? ''))
      setWorkerSignSecret('')
      setResolveShortcuts(cfg.resolve_shortcuts ?? true)
      return
    }
    if (!hydratedRef.current && config && Object.keys(config).length > 0) {
      hydratedRef.current = true
      const nextAuth = (config.auth_mode || 'oauth2') === 'service_account' ? 'service_account' : 'oauth2'
      setAuthMode(nextAuth)
      setClientId(String(config.client_id || ''))
      setDriveId(String(config.drive_id ?? ''))
      setDriveName(String(config.drive_name ?? ''))
      setRootId(String(config.root_id ?? ''))
      const pm = String(config.proxy_mode || 'inherit')
      setProxyMode(pm === 'custom' || pm === 'direct' ? pm : 'inherit')
      const dm = String(config.delivery_mode || 'proxy_stream')
      setDeliveryMode(dm === 'worker_302' ? 'worker_302' : 'proxy_stream')
      setWorkerUrlTemplate(String(config.worker_url_template ?? ''))
      setResolveShortcuts(config.resolve_shortcuts ?? true)
    }
  }, [open, statusQ.data, config])

  // 监听 OAuth2 弹窗回调 postMessage 自动刷新
  useEffect(() => {
    if (!open) return
    const onMsg = (ev: MessageEvent) => {
      if (ev?.data && typeof ev.data === 'object' && ev.data.type === 'mp-gdrive-oauth-done') {
        if (ev.data.ok) {
          toast.success('Google Drive OAuth2 授权成功')
          invalidateAllGDriveQueries()
          onAuthorized?.()
        } else {
          toast.error('Google Drive OAuth2 授权未完成')
        }
      }
    }
    window.addEventListener('message', onMsg)
    return () => window.removeEventListener('message', onMsg)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open])

  const syncFormToParentConfig = (patch: Record<string, any>) => {
    for (const [k, v] of Object.entries(patch)) {
      onUpdateConfig(k, v)
    }
  }

  const buildPayload = () => {
    const trimmedProxy = proxyUrl.trim()
    const maskedProxy = String(statusQ.data?.config?.proxy_url_masked || '').trim()
    const sendProxyUrl =
      trimmedProxy && trimmedProxy === maskedProxy && trimmedProxy.includes('***') ? undefined : trimmedProxy
    return {
      auth_mode: authMode,
      client_id: clientId.trim(),
      client_secret: clientSecret.trim() || undefined,
      refresh_token: refreshToken.trim() || undefined,
      service_accounts_json: saJsonText.trim() || undefined,
      drive_id: driveId.trim(),
      drive_name: driveName.trim(),
      root_id: rootId.trim(),
      proxy_mode: proxyMode,
      proxy_url: sendProxyUrl,
      delivery_mode: deliveryMode,
      worker_url_template: workerUrlTemplate.trim(),
      worker_sign_secret: workerSignSecret.trim() || undefined,
      resolve_shortcuts: resolveShortcuts,
    }
  }

  const saveConfigMut = useMutation({
    mutationFn: async () => {
      const res = await api.post<{ success?: boolean; message?: string; data?: any }>('cloud/gdrive/config', buildPayload())
      if (!res?.success) {
        throw new Error(res?.message || '保存 Google Drive 配置失败')
      }
      return res
    },
    onSuccess: res => {
      toast.success(res.message || 'Google Drive 配置已保存并热生效')
      setClientSecret('')
      setRefreshToken('')
      setSaJsonText('')
      setWorkerSignSecret('')
      syncFormToParentConfig({
        auth_mode: authMode,
        client_id: clientId.trim(),
        drive_id: driveId.trim(),
        drive_name: driveName.trim(),
        root_id: rootId.trim(),
        proxy_mode: proxyMode,
        delivery_mode: deliveryMode,
        worker_url_template: workerUrlTemplate.trim(),
        resolve_shortcuts: resolveShortcuts,
      })
      invalidateAllGDriveQueries()
      onAuthorized?.()
    },
    onError: (err: any) => toast.error(err?.message || '保存 Google Drive 配置失败'),
  })

  const openOAuthMut = useMutation({
    mutationFn: async () => {
      const res = await api.post<{
        success?: boolean
        message?: string
        data?: { auth_url?: string; state?: string; redirect_uri?: string }
      }>('cloud/gdrive/oauth/url', {
        client_id: clientId.trim(),
        client_secret: clientSecret.trim() || undefined,
        proxy_mode: proxyMode,
        proxy_url: proxyUrl.trim(),
      })
      if (!res?.success || !res?.data?.auth_url) {
        throw new Error(res?.message || '生成 Google OAuth2 授权链接失败')
      }
      return res.data
    },
    onSuccess: data => {
      setOauthState(data.state || '')
      setOauthRedirectUri(data.redirect_uri || '')
      window.open(data.auth_url, '_blank', 'noopener,noreferrer')
      toast.info('已打开 Google 授权页；如内网环境无法自动回调，可复制回调地址粘贴到下方完成换取')
    },
    onError: (err: any) => toast.error(err?.message || '发起 Google OAuth2 授权失败'),
  })

  const exchangeOAuthMut = useMutation({
    mutationFn: async () => {
      const raw = oauthCodeOrUrl.trim()
      const isUrl = /^https?:\/\//i.test(raw)
      const res = await api.post<{ success?: boolean; message?: string }>('cloud/gdrive/oauth/exchange', {
        code: isUrl ? undefined : raw || undefined,
        callback_url: isUrl ? raw : undefined,
        state: oauthState || undefined,
        redirect_uri: oauthRedirectUri || undefined,
        client_id: clientId.trim(),
        client_secret: clientSecret.trim() || undefined,
        refresh_token: refreshToken.trim() || undefined,
        proxy_mode: proxyMode,
        proxy_url: proxyUrl.trim(),
      })
      if (!res?.success) {
        throw new Error(res?.message || '换取 Google Drive Token 失败')
      }
      return res
    },
    onSuccess: res => {
      toast.success(res.message || 'Google Drive 授权已完成')
      setOauthCodeOrUrl('')
      setRefreshToken('')
      invalidateAllGDriveQueries()
      onAuthorized?.()
    },
    onError: (err: any) => toast.error(err?.message || '换取 Google Drive Token 失败'),
  })

  const listDrivesMut = useMutation({
    mutationFn: async () => {
      const res = await api.get<{ success?: boolean; message?: string; data?: GDriveSharedDriveOption[] }>('cloud/gdrive/drives')
      if (!res?.success || !Array.isArray(res.data)) {
        throw new Error(res?.message || '获取共享云端硬盘列表失败')
      }
      return res.data
    },
    onSuccess: list => {
      setDrives(list)
      toast.success(`已加载 ${list.length} 个云端硬盘位置`)
    },
    onError: (err: any) => toast.error(err?.message || '获取共享云端硬盘列表失败'),
  })

  const testMut = useMutation({
    mutationFn: async () => {
      testAbortRef.current?.abort()
      const runId = ++testRunIdRef.current
      const controller = new AbortController()
      testAbortRef.current = controller
      try {
        const res = await api.post<{ success?: boolean; message?: string; data?: CloudGDriveStatusInfo }>(
          'cloud/gdrive/test',
          buildPayload(),
          { signal: controller.signal },
        )
        if (!mountedRef.current || !openRef.current || testRunIdRef.current !== runId || controller.signal.aborted) {
          return { stale: true as const }
        }
        if (!res?.success) {
          throw new Error(res?.message || 'Google Drive 连接测试失败')
        }
        return { stale: false as const, message: res.message, data: res.data }
      } finally {
        if (testAbortRef.current === controller) {
          testAbortRef.current = null
        }
      }
    },
    onSuccess: res => {
      if (res.stale) return
      if (res.data) setTestedInfo(res.data)
      toast.success(res.message || 'Google Drive 连接正常')
    },
    onError: (err: any) => {
      if (isAbortLikeError(err)) return
      toast.error(err?.message || 'Google Drive 连接测试失败')
    },
  })

  const disconnectMut = useMutation({
    mutationFn: async () => {
      testRunIdRef.current += 1
      testAbortRef.current?.abort()
      testAbortRef.current = null
      const res = await api.post<{ success?: boolean; message?: string }>('cloud/gdrive/disconnect', {})
      if (!res?.success) {
        throw new Error(res?.message || '断开 Google Drive 失败')
      }
      return res
    },
    onSuccess: res => {
      setConfirmClear(false)
      setTestedInfo(null)
      setClientSecret('')
      setRefreshToken('')
      setSaJsonText('')
      setWorkerSignSecret('')
      toast.success(res.message || '已断开 Google Drive')
      invalidateAllGDriveQueries()
      onCleared?.()
    },
    onError: (err: any) => toast.error(err?.message || '断开 Google Drive 失败'),
  })

  const handleSelectSAFiles = async (files: FileList | null) => {
    if (!files || files.length === 0) return
    try {
      const parsedItems: unknown[] = []
      for (const f of Array.from(files)) {
        const text = await f.text()
        const obj = JSON.parse(text)
        if (Array.isArray(obj)) {
          parsedItems.push(...obj)
        } else {
          parsedItems.push(obj)
        }
      }
      setSaJsonText(JSON.stringify(parsedItems, null, 2))
      toast.success(`已读取 ${parsedItems.length} 份 Service Account 密钥，请点击「保存并热生效」`)
    } catch (err: any) {
      toast.error(`读取 SA JSON 文件失败：${err?.message || 'JSON 格式错误'}`)
    }
  }

  const liveInfo = testedInfo || statusQ.data
  const configured = Boolean(liveInfo?.configured)
  const maskedCfg = statusQ.data?.config
  const saPool = statusQ.data?.sa_pool_status

  const quotaSummary = (() => {
    if (!liveInfo) return ''
    const usedText = liveInfo.used_format || formatBytes(Number(liveInfo.used || 0))
    if (liveInfo.unlimited || !liveInfo.total || liveInfo.total <= 0) {
      return `已用 ${usedText} / 无限制`
    }
    const totalText = liveInfo.total_format || formatBytes(Number(liveInfo.total))
    const remainText = liveInfo.remain_format || formatBytes(Number(liveInfo.available || 0))
    return `剩余 ${remainText} / 总计 ${totalText}`
  })()

  return (
    <div className="space-y-4 rounded-xl border border-[var(--border-subtle)] bg-[var(--surface-elevated)]/60 p-4">
      {/* 顶部连接状态横幅 */}
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-[var(--border-subtle)] pb-3">
        <div className="flex items-center gap-2">
          <Cloud className="h-4 w-4 text-[var(--tone-emerald)]" />
          <span className="text-sm font-medium text-[var(--fg-primary)]">Google Drive 原生直连与代理流</span>
          <Badge tone={configured ? (liveInfo?.healthy === false ? 'warn' : 'ok') : 'neutral'}>
            {configured ? (liveInfo?.healthy === false ? '凭据异常' : '已连接') : '未授权'}
          </Badge>
          {authMode === 'service_account' && (saPool?.total || maskedCfg?.service_account_count || 0) > 0 && (
            <Badge tone="info">
              SA 池 {saPool?.available ?? maskedCfg?.service_account_count}/{saPool?.total ?? maskedCfg?.service_account_count} 可用
            </Badge>
          )}
        </div>
        {configured && (
          <div className="flex flex-wrap items-center gap-2 text-xs text-[var(--fg-secondary)]">
            {liveInfo?.user_email_masked && <span className="mp-privacy">{liveInfo.user_email_masked}</span>}
            {quotaSummary && <span>· {quotaSummary}</span>}
          </div>
        )}
      </div>

      {/* 1. 认证模式 */}
      <div className="space-y-3">
        <div className="flex items-center justify-between gap-2">
          <Label className="flex items-center gap-1.5 text-xs font-medium">
            <KeyRound className="h-3.5 w-3.5" />
            认证模式
          </Label>
          <SegmentedControl
            size="sm"
            value={authMode}
            onValueChange={v => setAuthMode(v === 'service_account' ? 'service_account' : 'oauth2')}
            options={[
              { value: 'oauth2', label: 'OAuth 2.0 授权' },
              { value: 'service_account', label: 'Service Account 池' },
            ]}
          />
        </div>

        {authMode === 'oauth2' ? (
          <div className="space-y-3 rounded-lg border border-[var(--border-subtle)] bg-[var(--surface-base)]/60 p-3">
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <div className="space-y-1">
                <Label className="text-xs">Client ID</Label>
                <Input
                  value={clientId}
                  onChange={e => setClientId(e.target.value)}
                  placeholder="xxxxx.apps.googleusercontent.com"
                />
              </div>
              <div className="space-y-1">
                <Label className="text-xs">
                  Client Secret {maskedCfg?.has_client_secret ? '（已保存，留空保留）' : ''}
                </Label>
                <Input
                  type="password"
                  value={clientSecret}
                  onChange={e => setClientSecret(e.target.value)}
                  placeholder={maskedCfg?.has_client_secret ? '******（留空沿用已保存密钥）' : 'GOCSPX-...'}
                />
              </div>
            </div>

            <div className="flex flex-wrap items-center gap-2 pt-1">
              <Button
                type="button"
                size="sm"
                variant="primary"
                loading={openOAuthMut.isPending}
                onClick={() => openOAuthMut.mutate()}
              >
                <ExternalLink className="mr-1.5 h-3.5 w-3.5" />
                生成并打开 Google 授权页
              </Button>
              {maskedCfg?.has_refresh_token && (
                <span className="flex items-center gap-1 text-xs text-[var(--tone-emerald)]">
                  <CheckCircle2 className="h-3.5 w-3.5" />
                  已持有 Refresh Token
                </span>
              )}
            </div>

            <div className="grid grid-cols-1 gap-3 border-t border-[var(--border-subtle)] pt-2.5 sm:grid-cols-2">
              <div className="space-y-1">
                <Label className="text-xs">离线粘贴授权码（code）或完整回调 URL</Label>
                <div className="flex gap-1.5">
                  <Input
                    value={oauthCodeOrUrl}
                    onChange={e => setOauthCodeOrUrl(e.target.value)}
                    placeholder="4/0A... 或 http://.../callback?code=..."
                  />
                  <Button
                    type="button"
                    size="sm"
                    variant="secondary"
                    loading={exchangeOAuthMut.isPending}
                    disabled={!oauthCodeOrUrl.trim() && !refreshToken.trim()}
                    onClick={() => exchangeOAuthMut.mutate()}
                  >
                    换取
                  </Button>
                </div>
              </div>
              <div className="space-y-1">
                <Label className="text-xs">或直接填写 Refresh Token</Label>
                <Input
                  type="password"
                  value={refreshToken}
                  onChange={e => setRefreshToken(e.target.value)}
                  placeholder={maskedCfg?.has_refresh_token ? '******（留空保留）' : '1//0g...'}
                />
              </div>
            </div>
          </div>
        ) : (
          <div className="space-y-3 rounded-lg border border-[var(--border-subtle)] bg-[var(--surface-base)]/60 p-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <span className="text-xs text-[var(--fg-secondary)]">
                支持导入 1~N 个 Service Account JSON 密钥；单账号触达每日 750GB 配额或 403 限流时自动冷却并无感轮换。
              </span>
              <div>
                <input
                  ref={fileInputRef}
                  type="file"
                  accept=".json,application/json"
                  multiple
                  className="hidden"
                  onChange={e => void handleSelectSAFiles(e.target.files)}
                />
                <Button
                  type="button"
                  size="sm"
                  variant="secondary"
                  onClick={() => fileInputRef.current?.click()}
                >
                  <Upload className="mr-1.5 h-3.5 w-3.5" />
                  导入 SA JSON 文件（可多选）
                </Button>
              </div>
            </div>

            {maskedCfg?.service_accounts_summary && maskedCfg.service_accounts_summary.length > 0 && (
              <div className="flex flex-wrap gap-1.5">
                {maskedCfg.service_accounts_summary.map((sa, idx) => (
                  <Badge key={`${sa.client_email_masked || idx}-${idx}`} tone="neutral">
                    {sa.client_email_masked || `SA #${idx + 1}`}
                  </Badge>
                ))}
              </div>
            )}

            <textarea
              rows={4}
              value={saJsonText}
              onChange={e => setSaJsonText(e.target.value)}
              placeholder={
                maskedCfg?.service_account_count
                  ? `已保存 ${maskedCfg.service_account_count} 份 Service Account 密钥（留空保留；粘贴新 JSON 将替换整个池）`
                  : '粘贴单个 SA JSON 对象或 JSON 数组 [...]，私密字段将在服务端安全脱敏保管'
              }
              className="w-full rounded-lg border border-[var(--border-default)] bg-[var(--surface-base)] px-3 py-2 font-mono text-xs text-[var(--fg-primary)] focus:border-[var(--accent)] focus:outline-none"
            />
          </div>
        )}
      </div>

      {/* 2. 云端范围（My Drive / Shared Drives + RootID + 快捷方式） */}
      <div className="space-y-3 rounded-lg border border-[var(--border-subtle)] bg-[var(--surface-base)]/60 p-3">
        <div className="flex items-center justify-between gap-2">
          <Label className="flex items-center gap-1.5 text-xs font-medium">
            <HardDrive className="h-3.5 w-3.5" />
            云端硬盘与目录范围
          </Label>
          <Button
            type="button"
            size="sm"
            variant="ghost"
            loading={listDrivesMut.isPending}
            onClick={() => listDrivesMut.mutate()}
          >
            <RefreshCw className="mr-1 h-3 w-3" />
            拉取共享云端硬盘
          </Button>
        </div>

        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
          <div className="space-y-1">
            <Label className="text-xs">目标云端硬盘（My Drive / Shared Drive）</Label>
            {drives.length > 0 ? (
              <Select
                value={driveId}
                onValueChange={v => {
                  setDriveId(v)
                  const found = drives.find(d => d.id === v)
                  setDriveName(found ? found.name : '')
                }}
                options={drives.map(d => ({ value: d.id, label: d.name }))}
              />
            ) : (
              <Input
                value={driveId}
                onChange={e => setDriveId(e.target.value)}
                placeholder="留空为个人盘 (My Drive)，或填入 Shared Drive ID"
              />
            )}
          </div>
          <div className="space-y-1">
            <Label className="flex items-center gap-1 text-xs">
              <FolderTree className="h-3 w-3" />
              隔离根目录 ID（Root ID，可选）
            </Label>
            <Input
              value={rootId}
              onChange={e => setRootId(e.target.value)}
              placeholder="留空表示整盘根；填入文件夹 ID 可限定扫描与整理范围"
            />
          </div>
        </div>

        <div className="flex items-center justify-between pt-1">
          <div className="text-xs text-[var(--fg-secondary)]">透明解析视频快捷方式（Google Drive Shortcut）</div>
          <Switch checked={resolveShortcuts} onCheckedChange={setResolveShortcuts} />
        </div>
      </div>

      {/* 3. 网络代理策略（Fail-Closed） */}
      <div className="space-y-3 rounded-lg border border-[var(--border-subtle)] bg-[var(--surface-base)]/60 p-3">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <Label className="flex items-center gap-1.5 text-xs font-medium">
            <Globe className="h-3.5 w-3.5" />
            网络代理策略（非空非法代理严格 Fail-Closed）
          </Label>
          <SegmentedControl
            size="sm"
            value={proxyMode}
            onValueChange={v => setProxyMode(v === 'custom' || v === 'direct' ? v : 'inherit')}
            options={[
              { value: 'inherit', label: '跟随系统代理' },
              { value: 'custom', label: '专属自定义代理' },
              { value: 'direct', label: '强制直连' },
            ]}
          />
        </div>
        {proxyMode === 'custom' && (
          <div className="space-y-1">
            <Label className="text-xs">Google Drive 专属代理 URL</Label>
            <Input
              value={proxyUrl}
              onChange={e => setProxyUrl(e.target.value)}
              placeholder="http://127.0.0.1:7890 或 socks5h://user:pass@127.0.0.1:1080"
            />
          </div>
        )}
      </div>

      {/* 4. 播放交付模式 */}
      <div className="space-y-3 rounded-lg border border-[var(--border-subtle)] bg-[var(--surface-base)]/60 p-3">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <Label className="flex items-center gap-1.5 text-xs font-medium">
            <Shield className="h-3.5 w-3.5" />
            播放交付模式
          </Label>
          <SegmentedControl
            size="sm"
            value={deliveryMode}
            onValueChange={v => setDeliveryMode(v === 'worker_302' ? 'worker_302' : 'proxy_stream')}
            options={[
              { value: 'proxy_stream', label: '服务端零缓冲代理流（推荐）' },
              { value: 'worker_302', label: '外部 Worker 302 网关' },
            ]}
          />
        </div>
        {deliveryMode === 'proxy_stream' ? (
          <p className="text-xs text-[var(--fg-tertiary)]">
            由服务端直接代持 OAuth Token 与代理通道透传 Range 视频流，播放器与 STRM 链接零 Token 暴露，内网设备无需代理即可直播。
          </p>
        ) : (
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div className="space-y-1">
              <Label className="text-xs">Worker HTTPS 模板（支持 {'{file_id}'} / {'{name}'} / {'{exp}'} / {'{sig}'}）</Label>
              <Input
                value={workerUrlTemplate}
                onChange={e => setWorkerUrlTemplate(e.target.value)}
                placeholder="https://gd.example.com/dl/{file_id}?exp={exp}&sig={sig}"
              />
            </div>
            <div className="space-y-1">
              <Label className="text-xs">
                Worker HMAC 签名密钥 {maskedCfg?.has_worker_sign_secret ? '（已保存，留空保留）' : '（可选）'}
              </Label>
              <Input
                type="password"
                value={workerSignSecret}
                onChange={e => setWorkerSignSecret(e.target.value)}
                placeholder={maskedCfg?.has_worker_sign_secret ? '******（留空保留）' : '与 Worker 端约定的共享密钥'}
              />
            </div>
          </div>
        )}
      </div>

      {/* 5. 底部操作按钮 */}
      <div className="flex flex-wrap items-center justify-between gap-2 pt-1">
        <div className="flex flex-wrap items-center gap-2">
          <Button
            type="button"
            size="sm"
            variant="primary"
            loading={saveConfigMut.isPending}
            onClick={() => saveConfigMut.mutate()}
          >
            保存并热生效
          </Button>
          <Button
            type="button"
            size="sm"
            variant="secondary"
            loading={testMut.isPending}
            onClick={() => testMut.mutate()}
          >
            <FlaskConical className="mr-1.5 h-3.5 w-3.5" />
            测试连接
          </Button>
        </div>

        {configured && (
          <div className="flex items-center gap-1.5">
            {confirmClear ? (
              <>
                <Button
                  type="button"
                  size="sm"
                  variant="danger"
                  loading={disconnectMut.isPending}
                  onClick={() => disconnectMut.mutate()}
                >
                  确认断开并清除凭据
                </Button>
                <Button type="button" size="sm" variant="ghost" onClick={() => setConfirmClear(false)}>
                  取消
                </Button>
              </>
            ) : (
              <Button type="button" size="sm" variant="ghost" onClick={() => setConfirmClear(true)}>
                <Trash2 className="mr-1 h-3.5 w-3.5" />
                断开连接
              </Button>
            )}
          </div>
        )}
      </div>
    </div>
  )
}
