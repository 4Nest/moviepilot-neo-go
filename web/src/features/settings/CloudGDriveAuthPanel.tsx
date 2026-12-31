import { forwardRef, useEffect, useImperativeHandle, useRef, useState } from 'react'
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

export interface CloudGDriveAuthPanelHandle {
  /** 存在未落盘的纯敏感凭据时，供父弹窗底部「保存存储」联动提交并热生效；成功返回可回填父级的非脱敏补丁，失败返回 null */
  savePendingConfig: () => Promise<Record<string, any> | null>
}

interface CloudGDriveAuthPanelProps {
  open: boolean
  isNew: boolean
  config: Record<string, any>
  onUpdateConfig: (key: string, value: any) => void
  /** 首次服务端权威状态水合时回调，父弹窗用于同步 draft.config 与 baseline（不标脏） */
  onHydrateConfig?: (patch: Record<string, any>) => void
  /** 面板「保存并热生效」成功后回调，父弹窗用于同步 draft.config 与 baseline（清脏防旧代理回滚） */
  onConfigSaved?: (patch: Record<string, any>) => void
  /** 面板存在未提交纯敏感字段（Client Secret / Refresh Token / SA JSON / Worker HMAC 密钥）状态变化 */
  onPendingSecretsChange?: (hasPending: boolean) => void
  onAuthorized?: () => void
  onCleared?: () => void
}

interface GDriveSharedDriveOption {
  id: string
  name: string
  is_my_drive?: boolean
}

type GDriveMaskedConfig = NonNullable<CloudGDriveStatusInfo['config']>

function isAbortLikeError(err: unknown): boolean {
  return Boolean(err && typeof err === 'object' && 'name' in err && (err as { name?: unknown }).name === 'AbortError')
}

/** 判断代理 URL 是否为后端脱敏掩码占位符，严禁将其覆盖回真实代理密码 */
function isMaskedProxyValue(raw: string, maskedFromServer?: string): boolean {
  const trimmed = raw.trim()
  if (!trimmed) return false
  if (trimmed.includes(':****@') || trimmed.includes('***') || /^\*{4,}$/.test(trimmed)) {
    return true
  }
  const serverMasked = (maskedFromServer || '').trim()
  if (serverMasked && trimmed === serverMasked && serverMasked.includes('*')) {
    return true
  }
  return false
}

export const CloudGDriveAuthPanel = forwardRef<CloudGDriveAuthPanelHandle, CloudGDriveAuthPanelProps>(
  function CloudGDriveAuthPanel(
    {
      open,
      config,
      onUpdateConfig,
      onHydrateConfig,
      onConfigSaved,
      onPendingSecretsChange,
      onAuthorized,
      onCleared,
    },
    ref,
  ) {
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
    const hydratedStatusRef = useRef(false)
    const dirtyFieldsRef = useRef<Set<string>>(new Set())
    const mountedRef = useRef(true)
    const openRef = useRef(open)
    const opGenRef = useRef(0)
    const inFlightControllersRef = useRef<Set<AbortController>>(new Set())
    const testAbortRef = useRef<AbortController | null>(null)
    const testRunIdRef = useRef(0)
    const oauthPopupRef = useRef<Window | null>(null)
    const oauthPopupGenRef = useRef(0)
    const fileInputRef = useRef<HTMLInputElement | null>(null)

    const onUpdateConfigRef = useRef(onUpdateConfig)
    const onHydrateConfigRef = useRef(onHydrateConfig)
    const onConfigSavedRef = useRef(onConfigSaved)
    const onPendingSecretsChangeRef = useRef(onPendingSecretsChange)
    const onAuthorizedRef = useRef(onAuthorized)
    const onClearedRef = useRef(onCleared)

    openRef.current = open
    onUpdateConfigRef.current = onUpdateConfig
    onHydrateConfigRef.current = onHydrateConfig
    onConfigSavedRef.current = onConfigSaved
    onPendingSecretsChangeRef.current = onPendingSecretsChange
    onAuthorizedRef.current = onAuthorized
    onClearedRef.current = onCleared

    const abortAllInFlight = () => {
      opGenRef.current += 1
      testRunIdRef.current += 1
      testAbortRef.current = null
      for (const ctrl of inFlightControllersRef.current) {
        ctrl.abort()
      }
      inFlightControllersRef.current.clear()
    }

    const beginGuardedOp = () => {
      const gen = opGenRef.current
      const controller = new AbortController()
      inFlightControllersRef.current.add(controller)
      const isStale = () =>
        !mountedRef.current || !openRef.current || opGenRef.current !== gen || controller.signal.aborted
      const finish = () => {
        inFlightControllersRef.current.delete(controller)
      }
      return { gen, controller, isStale, finish }
    }

    const statusQ = useQuery({
      queryKey: ['cloud', 'gdrive', 'status'],
      queryFn: () => api.get<CloudGDriveStatusInfo>('cloud/gdrive/status'),
      enabled: open,
      staleTime: 10_000,
      retry: false,
    })

    const statusError = statusQ.isError
    const statusReady = statusQ.isSuccess && !statusQ.isError && statusQ.data != null

    const invalidateAllGDriveQueries = () => {
      void statusQ.refetch()
      void queryClient.invalidateQueries({ queryKey: ['cloud', 'gdrive', 'status'] })
      void queryClient.invalidateQueries({ queryKey: ['storage', 'usage', 'gdrive'] })
      void queryClient.invalidateQueries({ queryKey: ['dashboard', 'storage'] })
      void queryClient.invalidateQueries({ queryKey: ['system', 'settings-hydration'] })
    }

    const hasPendingSecrets = Boolean(
      clientSecret.trim() || refreshToken.trim() || saJsonText.trim() || workerSignSecret.trim(),
    )

    useEffect(() => {
      onPendingSecretsChangeRef.current?.(open ? hasPendingSecrets : false)
    }, [open, hasPendingSecrets])

    useEffect(() => {
      mountedRef.current = true
      return () => {
        mountedRef.current = false
        abortAllInFlight()
        oauthPopupRef.current = null
        oauthPopupGenRef.current = 0
      }
    }, [])

    useEffect(() => {
      if (!open) {
        abortAllInFlight()
        oauthPopupRef.current = null
        oauthPopupGenRef.current = 0
        hydratedRef.current = false
        hydratedStatusRef.current = false
        dirtyFieldsRef.current.clear()
        setTestedInfo(null)
        setConfirmClear(false)
        setDrives([])
        setOauthCodeOrUrl('')
        setOauthState('')
        setOauthRedirectUri('')
        setClientSecret('')
        setRefreshToken('')
        setSaJsonText('')
        setWorkerSignSecret('')
        return
      }
    }, [open])

    // 从后端脱敏状态水合表单：首次打开先用父级 config 兜底，待 statusQ.data.config 返回后再权威水合一次
    // 严格遵守字段级脏追踪：只要用户已修改某个字段，迟到的 statusQ 响应绝不覆写用户在途编辑
    useEffect(() => {
      if (!open) {
        hydratedStatusRef.current = false
        return
      }
      const dirty = dirtyFieldsRef.current
      if (statusQ.isSuccess && !statusQ.isError && statusQ.data && !hydratedStatusRef.current) {
        hydratedStatusRef.current = true
        hydratedRef.current = true
        const cfg = statusQ.data.config
        if (!cfg) return
        const nextAuth = (cfg.auth_mode || 'oauth2') === 'service_account' ? 'service_account' : 'oauth2'
        const nextClientId = String(cfg.client_id || '')
        const nextDriveId = String(cfg.drive_id ?? '')
        const nextDriveName = String(cfg.drive_name ?? '')
        const nextRootId = String(cfg.root_id ?? '')
        const pm = String(cfg.proxy_mode || 'inherit')
        const nextProxyMode: 'inherit' | 'custom' | 'direct' =
          pm === 'custom' || pm === 'direct' ? pm : 'inherit'
        const nextProxyUrlMasked = String(cfg.proxy_url_masked || '')
        const dm = String(cfg.delivery_mode || 'proxy_stream')
        const nextDeliveryMode: 'proxy_stream' | 'worker_302' =
          dm === 'worker_302' ? 'worker_302' : 'proxy_stream'
        const nextWorkerTpl = String(cfg.worker_url_template ?? '')
        const nextResolveShortcuts = cfg.resolve_shortcuts ?? true

        const hydratedPatch: Record<string, any> = {}
        if (!dirty.has('auth_mode')) {
          setAuthMode(nextAuth)
          hydratedPatch.auth_mode = nextAuth
        }
        if (!dirty.has('client_id')) {
          setClientId(nextClientId)
          hydratedPatch.client_id = nextClientId
        }
        if (!dirty.has('client_secret')) setClientSecret('')
        if (!dirty.has('refresh_token')) setRefreshToken('')
        if (!dirty.has('drive_id')) {
          setDriveId(nextDriveId)
          hydratedPatch.drive_id = nextDriveId
        }
        if (!dirty.has('drive_name')) {
          setDriveName(nextDriveName)
          hydratedPatch.drive_name = nextDriveName
        }
        if (!dirty.has('root_id')) {
          setRootId(nextRootId)
          hydratedPatch.root_id = nextRootId
        }
        if (!dirty.has('proxy_mode')) {
          setProxyMode(nextProxyMode)
          hydratedPatch.proxy_mode = nextProxyMode
        }
        if (!dirty.has('proxy_url')) {
          setProxyUrl(nextProxyUrlMasked)
          if (nextProxyUrlMasked && !isMaskedProxyValue(nextProxyUrlMasked, nextProxyUrlMasked)) {
            hydratedPatch.proxy_url = nextProxyUrlMasked
          }
        }
        if (!dirty.has('delivery_mode')) {
          setDeliveryMode(nextDeliveryMode)
          hydratedPatch.delivery_mode = nextDeliveryMode
        }
        if (!dirty.has('worker_url_template')) {
          setWorkerUrlTemplate(nextWorkerTpl)
          hydratedPatch.worker_url_template = nextWorkerTpl
        }
        if (!dirty.has('worker_sign_secret')) setWorkerSignSecret('')
        if (!dirty.has('resolve_shortcuts')) {
          setResolveShortcuts(nextResolveShortcuts)
          hydratedPatch.resolve_shortcuts = nextResolveShortcuts
        }
        if (Object.keys(hydratedPatch).length > 0) {
          onHydrateConfigRef.current?.(hydratedPatch)
        }
        return
      }
      if (!hydratedRef.current && !hydratedStatusRef.current && config && Object.keys(config).length > 0) {
        hydratedRef.current = true
        const nextAuth = (config.auth_mode || 'oauth2') === 'service_account' ? 'service_account' : 'oauth2'
        if (!dirty.has('auth_mode')) setAuthMode(nextAuth)
        if (!dirty.has('client_id')) setClientId(String(config.client_id || ''))
        if (!dirty.has('drive_id')) setDriveId(String(config.drive_id ?? ''))
        if (!dirty.has('drive_name')) setDriveName(String(config.drive_name ?? ''))
        if (!dirty.has('root_id')) setRootId(String(config.root_id ?? ''))
        const pm = String(config.proxy_mode || 'inherit')
        if (!dirty.has('proxy_mode')) setProxyMode(pm === 'custom' || pm === 'direct' ? pm : 'inherit')
        if (!dirty.has('proxy_url') && config.proxy_url !== undefined) setProxyUrl(String(config.proxy_url ?? ''))
        const dm = String(config.delivery_mode || 'proxy_stream')
        if (!dirty.has('delivery_mode')) setDeliveryMode(dm === 'worker_302' ? 'worker_302' : 'proxy_stream')
        if (!dirty.has('worker_url_template')) setWorkerUrlTemplate(String(config.worker_url_template ?? ''))
        if (!dirty.has('resolve_shortcuts')) setResolveShortcuts(config.resolve_shortcuts ?? true)
      }
    }, [open, statusQ.isSuccess, statusQ.isError, statusQ.data, config])

    // 监听 OAuth2 弹窗回调 postMessage 自动刷新：严格同源校验 + 弹窗来源与代际校验
    useEffect(() => {
      if (!open) return
      const onMsg = (ev: MessageEvent) => {
        if (!mountedRef.current || !openRef.current) return
        if (ev.origin !== window.location.origin) return
        const popup = oauthPopupRef.current
        if (popup && !popup.closed && ev.source && ev.source !== popup) return
        if (oauthPopupGenRef.current > 0 && oauthPopupGenRef.current !== opGenRef.current) return
        if (ev?.data && typeof ev.data === 'object' && ev.data.type === 'mp-gdrive-oauth-done') {
          oauthPopupRef.current = null
          oauthPopupGenRef.current = 0
          if (ev.data.ok) {
            toast.success('Google Drive OAuth2 授权成功')
            invalidateAllGDriveQueries()
            onAuthorizedRef.current?.()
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
        onUpdateConfigRef.current(k, v)
      }
    }

    const handleAuthModeChange = (next: 'oauth2' | 'service_account') => {
      dirtyFieldsRef.current.add('auth_mode')
      setAuthMode(next)
      onUpdateConfigRef.current('auth_mode', next)
    }

    const handleClientIdChange = (val: string) => {
      dirtyFieldsRef.current.add('client_id')
      setClientId(val)
      onUpdateConfigRef.current('client_id', val)
    }

    const handleClientSecretChange = (val: string) => {
      dirtyFieldsRef.current.add('client_secret')
      setClientSecret(val)
    }

    const handleRefreshTokenChange = (val: string) => {
      dirtyFieldsRef.current.add('refresh_token')
      setRefreshToken(val)
    }

    const handleSaJsonChange = (val: string) => {
      dirtyFieldsRef.current.add('service_accounts_json')
      setSaJsonText(val)
    }

    const handleDriveIdChange = (val: string) => {
      dirtyFieldsRef.current.add('drive_id')
      setDriveId(val)
      onUpdateConfigRef.current('drive_id', val)
    }

    const handleSelectDrive = (val: string) => {
      const found = drives.find(d => d.id === val)
      const nextName = found ? found.name : ''
      dirtyFieldsRef.current.add('drive_id')
      dirtyFieldsRef.current.add('drive_name')
      setDriveId(val)
      setDriveName(nextName)
      onUpdateConfigRef.current('drive_id', val)
      onUpdateConfigRef.current('drive_name', nextName)
    }

    const handleRootIdChange = (val: string) => {
      dirtyFieldsRef.current.add('root_id')
      setRootId(val)
      onUpdateConfigRef.current('root_id', val)
    }

    const handleProxyModeChange = (next: 'inherit' | 'custom' | 'direct') => {
      dirtyFieldsRef.current.add('proxy_mode')
      setProxyMode(next)
      onUpdateConfigRef.current('proxy_mode', next)
    }

    const handleProxyUrlChange = (val: string) => {
      dirtyFieldsRef.current.add('proxy_url')
      setProxyUrl(val)
      if (!isMaskedProxyValue(val, statusQ.data?.config?.proxy_url_masked)) {
        onUpdateConfigRef.current('proxy_url', val)
      }
    }

    const handleDeliveryModeChange = (next: 'proxy_stream' | 'worker_302') => {
      dirtyFieldsRef.current.add('delivery_mode')
      setDeliveryMode(next)
      onUpdateConfigRef.current('delivery_mode', next)
    }

    const handleWorkerUrlTemplateChange = (val: string) => {
      dirtyFieldsRef.current.add('worker_url_template')
      setWorkerUrlTemplate(val)
      onUpdateConfigRef.current('worker_url_template', val)
    }

    const handleWorkerSignSecretChange = (val: string) => {
      dirtyFieldsRef.current.add('worker_sign_secret')
      setWorkerSignSecret(val)
    }

    const handleResolveShortcutsChange = (next: boolean) => {
      dirtyFieldsRef.current.add('resolve_shortcuts')
      setResolveShortcuts(next)
      onUpdateConfigRef.current('resolve_shortcuts', next)
    }

    const buildPayload = () => {
      const trimmedProxy = proxyUrl.trim()
      const maskedProxy = String(statusQ.data?.config?.proxy_url_masked || '').trim()
      const sendProxyUrl = isMaskedProxyValue(trimmedProxy, maskedProxy) ? undefined : trimmedProxy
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
        if (!statusReady) {
          throw new Error('Google Drive 配置尚未加载完成，请稍候或点击重试后再保存')
        }
        const { gen, controller, isStale, finish } = beginGuardedOp()
        const trimmedProxy = proxyUrl.trim()
        const maskedProxy = String(statusQ.data?.config?.proxy_url_masked || '').trim()
        const submittedProxyWasMasked = isMaskedProxyValue(trimmedProxy, maskedProxy)
        const snapshotPatch: Record<string, any> = {
          auth_mode: authMode,
          client_id: clientId.trim(),
          drive_id: driveId.trim(),
          drive_name: driveName.trim(),
          root_id: rootId.trim(),
          proxy_mode: proxyMode,
          delivery_mode: deliveryMode,
          worker_url_template: workerUrlTemplate.trim(),
          resolve_shortcuts: resolveShortcuts,
        }
        try {
          const res = await api.post<{ success?: boolean; message?: string; data?: GDriveMaskedConfig }>(
            'cloud/gdrive/config',
            buildPayload(),
            { signal: controller.signal },
          )
          if (isStale()) {
            return { stale: true as const }
          }
          if (!res?.success) {
            throw new Error(res?.message || '保存 Google Drive 配置失败')
          }
          return {
            stale: false as const,
            gen,
            message: res.message,
            data: res.data,
            snapshotPatch,
            submittedProxy: trimmedProxy,
            submittedProxyWasMasked,
          }
        } catch (err) {
          if (isStale() || isAbortLikeError(err)) {
            return { stale: true as const }
          }
          throw err
        } finally {
          finish()
        }
      },
      onSuccess: res => {
        if (res.stale || !mountedRef.current || !openRef.current || opGenRef.current !== res.gen) return
        toast.success(res.message || 'Google Drive 配置已保存并热生效')
        setClientSecret('')
        setRefreshToken('')
        setSaJsonText('')
        setWorkerSignSecret('')
        dirtyFieldsRef.current.clear()
        const savedPatch: Record<string, any> = { ...res.snapshotPatch }
        if (!res.submittedProxyWasMasked) {
          const nextProxy =
            res.data?.proxy_url_masked !== undefined ? String(res.data.proxy_url_masked) : res.submittedProxy
          savedPatch.proxy_url = nextProxy
          if (res.data?.proxy_url_masked !== undefined) {
            setProxyUrl(nextProxy)
          }
        }
        if (onConfigSavedRef.current) {
          onConfigSavedRef.current(savedPatch)
        } else {
          syncFormToParentConfig(savedPatch)
        }
        invalidateAllGDriveQueries()
        onAuthorizedRef.current?.()
      },
      onError: (err: any) => {
        if (isAbortLikeError(err) || !mountedRef.current || !openRef.current) return
        toast.error(err?.message || '保存 Google Drive 配置失败')
      },
    })

    useImperativeHandle(
      ref,
      () => ({
        savePendingConfig: async () => {
          try {
            const res = await saveConfigMut.mutateAsync()
            if (res.stale) return null
            const savedPatch: Record<string, any> = { ...res.snapshotPatch }
            if (!res.submittedProxyWasMasked) {
              savedPatch.proxy_url =
                res.data?.proxy_url_masked !== undefined ? String(res.data.proxy_url_masked) : res.submittedProxy
            }
            return savedPatch
          } catch {
            return null
          }
        },
      }),
      [saveConfigMut],
    )

    const openOAuthMut = useMutation({
      mutationFn: async () => {
        const { gen, controller, isStale, finish } = beginGuardedOp()
        const trimmedProxy = proxyUrl.trim()
        const maskedProxy = String(statusQ.data?.config?.proxy_url_masked || '').trim()
        const sendProxyUrl = isMaskedProxyValue(trimmedProxy, maskedProxy) ? undefined : trimmedProxy
        try {
          const res = await api.post<{
            success?: boolean
            message?: string
            data?: { auth_url?: string; state?: string; redirect_uri?: string }
          }>(
            'cloud/gdrive/oauth/url',
            {
              client_id: clientId.trim(),
              client_secret: clientSecret.trim() || undefined,
              proxy_mode: proxyMode,
              proxy_url: sendProxyUrl,
            },
            { signal: controller.signal },
          )
          if (isStale()) {
            return { stale: true as const }
          }
          if (!res?.success || !res?.data?.auth_url) {
            throw new Error(res?.message || '生成 Google OAuth2 授权链接失败')
          }
          return { stale: false as const, gen, data: res.data }
        } catch (err) {
          if (isStale() || isAbortLikeError(err)) {
            return { stale: true as const }
          }
          throw err
        } finally {
          finish()
        }
      },
      onSuccess: res => {
        if (res.stale || !mountedRef.current || !openRef.current || opGenRef.current !== res.gen) return
        setOauthState(res.data.state || '')
        setOauthRedirectUri(res.data.redirect_uri || '')
        // 不得传 noopener/noreferrer，否则切断 window.opener 导致回调页 postMessage 无法送达
        oauthPopupGenRef.current = res.gen
        oauthPopupRef.current = window.open(
          res.data.auth_url,
          '_blank',
          'width=620,height=720,resizable=yes,scrollbars=yes',
        )
        toast.info('已打开 Google 授权页；如内网环境无法自动回调，可复制回调地址粘贴到下方完成换取')
      },
      onError: (err: any) => {
        if (isAbortLikeError(err) || !mountedRef.current || !openRef.current) return
        toast.error(err?.message || '发起 Google OAuth2 授权失败')
      },
    })

    const exchangeOAuthMut = useMutation({
      mutationFn: async () => {
        const { gen, controller, isStale, finish } = beginGuardedOp()
        const raw = oauthCodeOrUrl.trim()
        const isUrl = /^https?:\/\//i.test(raw)
        const trimmedProxy = proxyUrl.trim()
        const maskedProxy = String(statusQ.data?.config?.proxy_url_masked || '').trim()
        const sendProxyUrl = isMaskedProxyValue(trimmedProxy, maskedProxy) ? undefined : trimmedProxy
        try {
          const res = await api.post<{ success?: boolean; message?: string }>(
            'cloud/gdrive/oauth/exchange',
            {
              code: isUrl ? undefined : raw || undefined,
              callback_url: isUrl ? raw : undefined,
              state: oauthState || undefined,
              redirect_uri: oauthRedirectUri || undefined,
              client_id: clientId.trim(),
              client_secret: clientSecret.trim() || undefined,
              refresh_token: refreshToken.trim() || undefined,
              proxy_mode: proxyMode,
              proxy_url: sendProxyUrl,
            },
            { signal: controller.signal },
          )
          if (isStale()) {
            return { stale: true as const }
          }
          if (!res?.success) {
            throw new Error(res?.message || '换取 Google Drive Token 失败')
          }
          return { stale: false as const, gen, message: res.message }
        } catch (err) {
          if (isStale() || isAbortLikeError(err)) {
            return { stale: true as const }
          }
          throw err
        } finally {
          finish()
        }
      },
      onSuccess: res => {
        if (res.stale || !mountedRef.current || !openRef.current || opGenRef.current !== res.gen) return
        toast.success(res.message || 'Google Drive 授权已完成')
        setOauthCodeOrUrl('')
        setRefreshToken('')
        invalidateAllGDriveQueries()
        onAuthorizedRef.current?.()
      },
      onError: (err: any) => {
        if (isAbortLikeError(err) || !mountedRef.current || !openRef.current) return
        toast.error(err?.message || '换取 Google Drive Token 失败')
      },
    })

    const listDrivesMut = useMutation({
      mutationFn: async () => {
        const { gen, controller, isStale, finish } = beginGuardedOp()
        try {
          const res = await api.get<{
            success?: boolean
            message?: string
            data?: GDriveSharedDriveOption[]
          }>('cloud/gdrive/drives', undefined, { signal: controller.signal })
          if (isStale()) {
            return { stale: true as const }
          }
          if (!res?.success || !Array.isArray(res.data)) {
            throw new Error(res?.message || '获取共享云端硬盘列表失败')
          }
          return { stale: false as const, gen, list: res.data }
        } catch (err) {
          if (isStale() || isAbortLikeError(err)) {
            return { stale: true as const }
          }
          throw err
        } finally {
          finish()
        }
      },
      onSuccess: res => {
        if (res.stale || !mountedRef.current || !openRef.current || opGenRef.current !== res.gen) return
        setDrives(res.list)
        toast.success(`已加载 ${res.list.length} 个云端硬盘位置`)
      },
      onError: (err: any) => {
        if (isAbortLikeError(err) || !mountedRef.current || !openRef.current) return
        toast.error(err?.message || '获取共享云端硬盘列表失败')
      },
    })

    const testMut = useMutation({
      mutationFn: async () => {
        testAbortRef.current?.abort()
        const runId = ++testRunIdRef.current
        const { gen, controller, isStale, finish } = beginGuardedOp()
        testAbortRef.current = controller
        try {
          const res = await api.post<{ success?: boolean; message?: string; data?: CloudGDriveStatusInfo }>(
            'cloud/gdrive/test',
            buildPayload(),
            { signal: controller.signal },
          )
          if (isStale() || testRunIdRef.current !== runId) {
            return { stale: true as const }
          }
          if (!res?.success) {
            throw new Error(res?.message || 'Google Drive 连接测试失败')
          }
          return { stale: false as const, gen, runId, message: res.message, data: res.data }
        } catch (err) {
          if (isStale() || testRunIdRef.current !== runId || isAbortLikeError(err)) {
            return { stale: true as const }
          }
          throw err
        } finally {
          if (testAbortRef.current === controller) {
            testAbortRef.current = null
          }
          finish()
        }
      },
      onSuccess: res => {
        if (
          res.stale ||
          !mountedRef.current ||
          !openRef.current ||
          opGenRef.current !== res.gen ||
          testRunIdRef.current !== res.runId
        ) {
          return
        }
        if (res.data) setTestedInfo(res.data)
        toast.success(res.message || 'Google Drive 连接正常')
      },
      onError: (err: any) => {
        if (isAbortLikeError(err) || !mountedRef.current || !openRef.current) return
        toast.error(err?.message || 'Google Drive 连接测试失败')
      },
    })

    const disconnectMut = useMutation({
      mutationFn: async () => {
        // 发起断开前立即推进全局操作代际并中止全部在途请求，确保迟到响应绝不回写旧账号状态
        abortAllInFlight()
        oauthPopupRef.current = null
        const disconnectGen = opGenRef.current
        const res = await api.post<{ success?: boolean; message?: string }>('cloud/gdrive/disconnect', {})
        if (!mountedRef.current || !openRef.current || opGenRef.current !== disconnectGen) {
          return { stale: true as const }
        }
        if (!res?.success) {
          throw new Error(res?.message || '断开 Google Drive 失败')
        }
        return { stale: false as const, gen: disconnectGen, message: res.message }
      },
      onSuccess: res => {
        if (res.stale || !mountedRef.current || !openRef.current || opGenRef.current !== res.gen) return
        setConfirmClear(false)
        setTestedInfo(null)
        setAuthMode('oauth2')
        setClientId('')
        setClientSecret('')
        setRefreshToken('')
        setOauthCodeOrUrl('')
        setOauthState('')
        setOauthRedirectUri('')
        setSaJsonText('')
        setDriveId('')
        setDriveName('')
        setRootId('')
        setProxyMode('inherit')
        setProxyUrl('')
        setDeliveryMode('proxy_stream')
        setWorkerUrlTemplate('')
        setWorkerSignSecret('')
        setResolveShortcuts(true)
        setDrives([])
        dirtyFieldsRef.current.clear()
        hydratedRef.current = true
        hydratedStatusRef.current = false
        onPendingSecretsChangeRef.current?.(false)
        queryClient.setQueryData<CloudGDriveStatusInfo>(['cloud', 'gdrive', 'status'], {
          configured: false,
          healthy: false,
          config: {
            auth_mode: 'oauth2',
            client_id: '',
            drive_id: '',
            drive_name: '',
            root_id: '',
            proxy_mode: 'inherit',
            proxy_url_masked: '',
            delivery_mode: 'proxy_stream',
            worker_url_template: '',
            resolve_shortcuts: true,
          },
        })
        toast.success(res.message || '已断开 Google Drive')
        invalidateAllGDriveQueries()
        onClearedRef.current?.()
      },
      onError: (err: any) => {
        if (!mountedRef.current || !openRef.current) return
        toast.error(err?.message || '断开 Google Drive 失败')
      },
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
        handleSaJsonChange(JSON.stringify(parsedItems, null, 2))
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
      <div className="sm:col-span-2 min-w-0 space-y-4 rounded-xl border border-[var(--border-subtle)] bg-[var(--surface-elevated)]/60 p-4">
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

        {statusError && (
          <div
            role="alert"
            className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-[color-mix(in_srgb,var(--status-warn)_35%,transparent)] bg-[color-mix(in_srgb,var(--status-warn)_10%,transparent)] px-3 py-2 text-xs text-[var(--status-warn)]"
          >
            <span>加载 Google Drive 当前配置失败，为避免空默认值覆盖已有凭据与代理配置，已暂停保存。</span>
            <Button
              type="button"
              size="xs"
              variant="secondary"
              loading={statusQ.isFetching}
              onClick={() => void statusQ.refetch()}
            >
              <RefreshCw className="h-3 w-3" />
              重试加载
            </Button>
          </div>
        )}

        {/* 1. 认证模式 */}
        <div className="space-y-3">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <Label className="flex items-center gap-1.5 text-xs font-medium shrink-0">
              <KeyRound className="h-3.5 w-3.5" />
              认证模式
            </Label>
            <SegmentedControl
              size="sm"
              value={authMode}
              onValueChange={v => handleAuthModeChange(v === 'service_account' ? 'service_account' : 'oauth2')}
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
                    onChange={e => handleClientIdChange(e.target.value)}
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
                    onChange={e => handleClientSecretChange(e.target.value)}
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

              <div className="grid grid-cols-1 gap-3 border-t border-[var(--border-subtle)] pt-3 sm:grid-cols-2">
                <div className="space-y-1 min-w-0">
                  <Label className="text-xs">离线粘贴授权码（code）或完整回调 URL</Label>
                  <div className="flex items-center gap-1.5">
                    <Input
                      className="min-w-0 flex-1"
                      value={oauthCodeOrUrl}
                      onChange={e => setOauthCodeOrUrl(e.target.value)}
                      placeholder="4/0A... 或 http://.../callback?code=..."
                    />
                    <Button
                      type="button"
                      size="sm"
                      variant="secondary"
                      className="shrink-0 whitespace-nowrap"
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
                    onChange={e => handleRefreshTokenChange(e.target.value)}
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
                onChange={e => handleSaJsonChange(e.target.value)}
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
          <div className="flex flex-wrap items-center justify-between gap-2">
            <Label className="flex items-center gap-1.5 text-xs font-medium shrink-0">
              <HardDrive className="h-3.5 w-3.5" />
              云端硬盘与目录范围
            </Label>
            <Button
              type="button"
              size="sm"
              variant="ghost"
              className="shrink-0 whitespace-nowrap"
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
                  onValueChange={handleSelectDrive}
                  options={drives.map(d => ({ value: d.id, label: d.name }))}
                />
              ) : (
                <Input
                  value={driveId}
                  onChange={e => handleDriveIdChange(e.target.value)}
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
                onChange={e => handleRootIdChange(e.target.value)}
                placeholder="留空表示整盘根；填入文件夹 ID 可限定扫描与整理范围"
              />
            </div>
          </div>

          <div className="flex items-center justify-between pt-1">
            <div className="text-xs text-[var(--fg-secondary)]">透明解析视频快捷方式（Google Drive Shortcut）</div>
            <Switch checked={resolveShortcuts} onCheckedChange={handleResolveShortcutsChange} />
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
              onValueChange={v => handleProxyModeChange(v === 'custom' || v === 'direct' ? v : 'inherit')}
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
                onChange={e => handleProxyUrlChange(e.target.value)}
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
              onValueChange={v => handleDeliveryModeChange(v === 'worker_302' ? 'worker_302' : 'proxy_stream')}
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
                  onChange={e => handleWorkerUrlTemplateChange(e.target.value)}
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
                  onChange={e => handleWorkerSignSecretChange(e.target.value)}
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
              disabled={!statusReady || saveConfigMut.isPending || disconnectMut.isPending}
              title={!statusReady ? (statusError ? '配置加载失败，请先重试加载' : '正在加载当前配置…') : undefined}
              onClick={() => saveConfigMut.mutate()}
            >
              保存并热生效
            </Button>
            <Button
              type="button"
              size="sm"
              variant="secondary"
              loading={testMut.isPending}
              disabled={disconnectMut.isPending}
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
  },
)
