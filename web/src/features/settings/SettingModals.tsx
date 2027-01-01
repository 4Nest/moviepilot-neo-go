import React, { useCallback, useEffect, useId, useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  AlertTriangle,
  ArrowRight,
  Check,
  CheckCircle2,
  Cloud,
  Copy,
  Cpu,
  Database,
  Download,
  FileText,
  FlaskConical,
  Globe,
  Plus,
  RefreshCw,
  Save,
  Send,
  Share2,
  Shield,
  Sliders,
  Trash2,
  Tv,
  Upload,
  X,
} from 'lucide-react'
import {
  Badge,
  Button,
  Checkbox,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  InlineNote,
  Input,
  Label,
  NumberInput,
  SegmentedControl,
  Select,
  Textarea,
  cn,
  formatBytes,
  toast,
  useUnsavedGuard,
} from '@/design-system'
import { api } from '@/lib/api/client'
import { copyTextToClipboard } from '@/lib/clipboard'
import { resolveCloud115AvatarUrl } from '@/lib/mediaImage'
import type { Cloud115AccountInfo, Cloud139StatusInfo } from '@/lib/api/types'
import { CloudGuangyaAuthPanel } from './CloudGuangyaAuthPanel'
import { CloudGDriveAuthPanel, type CloudGDriveAuthPanelHandle } from './CloudGDriveAuthPanel'
import { useUIStore } from '@/stores/uiStore'
import {
  parsePathMappingLinesDetailed,
  resolveDownloaderPathMappings,
  resolveMediaServerPathMappings,
  unwrapSettingValue,
} from './settingsHydrate'
import type { AdvancedSettingTabId } from './settingsCatalog'
import {
  DOWNLOADER_TYPE_META,
  MEDIASERVER_TYPE_META,
  NOTIFICATION_TYPE_META,
  SCRAPING_SECTIONS,
  STORAGE_TYPE_META,
  adaptDefaultInstanceName,
  isSupportedStorageType,
  normalizeSupportedStorageType,
  type CustomFilterRule,
  type DownloaderConf,
  type L2QualityTier,
  type L3WeightRule,
  type MediaServerConf,
  type NotificationConf,
  type ScrapingPolicyValue,
  type StorageConf,
  type StructuredFilterProfile,
} from './settingsTypes'
export { FilterRuleGroupModal, CustomRuleModal } from './FilterRuleModals'
export { SubscribeCategoryRuleModal } from './SubscribeCategoryRuleModal'
import { SettingSwitchTile } from './SettingCards'
import { CategoryYamlEditor } from './CategoryYamlEditor'
import { FilterPkSimulator } from './FilterPkSimulator'
import { NeoLexSandbox } from './NeoLexSandbox'
import { Cloud115QrPanel } from './Cloud115QrPanel'
import { SecretInput } from './SecretInput'

export { SecretInput }

// ==================== 1. 下载器配置弹窗 ====================

export function DownloaderModal({
  open,
  initial,
  isNew,
  existingNames = [],
  saving,
  onOpenChange,
  onSave,
}: {
  open: boolean
  initial: DownloaderConf | null
  isNew: boolean
  existingNames?: string[]
  saving?: boolean
  onOpenChange: (open: boolean) => void
  onSave: (next: DownloaderConf) => void
}) {
  const idPrefix = useId()
  const [draft, setDraft] = useState<DownloaderConf | null>(null)
  const [mappingText, setMappingText] = useState('')
  const [baselineJson, setBaselineJson] = useState('')

  useEffect(() => {
    if (open && initial) {
      const cloned = structuredClone(initial)
      cloned.config = cloned.config || {}
      const initMapping = resolveDownloaderPathMappings(cloned)
        .map(([remote, local]) => `${remote}:${local}`)
        .join('\n')
      setDraft(cloned)
      setMappingText(initMapping)
      setBaselineJson(JSON.stringify({ draft: cloned, mappingText: initMapping }))
    }
  }, [open, initial])

  const isDirty = Boolean(open && draft && baselineJson && JSON.stringify({ draft, mappingText }) !== baselineJson)
  const { confirmLeave, guardDialog } = useUnsavedGuard(isDirty)

  if (!draft) return guardDialog

  const updateCfg = (key: string, val: any) =>
    setDraft(prev => (prev ? { ...prev, config: { ...(prev.config || {}), [key]: val } } : prev))

  const handleSubmit = () => {
    if (!draft.name.trim()) {
      toast.error('请填写下载器名称')
      return
    }
    const { mappings: parsedMapping, invalidLines } = parsePathMappingLinesDetailed(mappingText)
    if (invalidLines.length > 0) {
      toast.error(`路径映射格式无效：「${invalidLines[0]}」，请使用「容器路径:本地路径」格式`)
      return
    }
    const nextConfig: Record<string, any> = {
      ...draft.config,
      host: (draft.config?.host || '').trim(),
      apikey: (draft.config?.apikey || '').trim(),
    }
    delete nextConfig.path_mapping
    delete nextConfig.path_mappings
    delete nextConfig.force_resume
    delete nextConfig.first_last_piece
    onSave({
      ...draft,
      name: draft.name.trim(),
      bt_save_path: (draft.bt_save_path || '').trim(),
      path_mapping: parsedMapping,
      config: nextConfig,
    })
  }

  return (
    <>
    <Dialog open={open} onOpenChange={next => (next ? onOpenChange(true) : confirmLeave(() => onOpenChange(false)))}>
      <DialogContent size="md">
        <DialogHeader>
          <DialogTitle>{isNew ? '添加下载器' : `编辑下载器 · ${initial?.name}`}</DialogTitle>
        </DialogHeader>
        <DialogBody className="space-y-4">
          <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
            <div>
              <Label htmlFor={`${idPrefix}-type`}>下载器类型</Label>
              <Select
                id={`${idPrefix}-type`}
                value={String(draft.type || 'qbittorrent')}
                onValueChange={v =>
                  setDraft(prev => {
                    if (!prev) return prev
                    const nextName = isNew
                      ? adaptDefaultInstanceName(prev.name || '', v, DOWNLOADER_TYPE_META, existingNames, '下载器')
                      : prev.name
                    return { ...prev, type: v, name: nextName }
                  })
                }
                options={[
                  { value: 'qbittorrent', label: 'qBittorrent' },
                  { value: 'transmission', label: 'Transmission' },
                  { value: 'rtorrent', label: 'rTorrent' },
                ]}
              />
            </div>
            <div>
              <Label htmlFor="dl-modal-name">实例名称</Label>
              <Input
                id="dl-modal-name"
                value={draft.name}
                onChange={e => setDraft(prev => (prev ? { ...prev, name: e.target.value } : prev))}
                placeholder="如：qB-Main"
              />
            </div>
            <div className="sm:col-span-2">
              <Label htmlFor="dl-modal-host">访问地址</Label>
              <Input
                id="dl-modal-host"
                value={draft.config?.host || ''}
                onChange={e => updateCfg('host', e.target.value)}
                placeholder="http://192.168.1.10:8080"
                className="font-mono text-xs mp-privacy"
              />
            </div>
            <div>
              <Label htmlFor="dl-modal-user">用户名</Label>
              <Input
                id="dl-modal-user"
                value={draft.config?.username || ''}
                onChange={e => updateCfg('username', e.target.value)}
                placeholder="admin"
                className="mp-privacy"
              />
            </div>
            <div>
              <Label htmlFor="dl-modal-pass">密码</Label>
              <SecretInput id="dl-modal-pass" value={draft.config?.password || ''} onChange={v => updateCfg('password', v)} />
            </div>
            {String(draft.type || 'qbittorrent') === 'qbittorrent' && (
              <div className="sm:col-span-2">
                <Label htmlFor="dl-modal-apikey">API Key（qBittorrent 5.x 原生令牌，填写后优先于账密）</Label>
                <SecretInput
                  id="dl-modal-apikey"
                  value={draft.config?.apikey || ''}
                  onChange={v => updateCfg('apikey', v)}
                  placeholder="留空则使用上方用户名与密码"
                />
              </div>
            )}
            <div className="sm:col-span-2">
              <Label htmlFor="dl-modal-mapping">路径映射（容器路径:本地路径，每行一条）</Label>
              <Textarea
                id="dl-modal-mapping"
                rows={3}
                spellCheck={false}
                value={mappingText}
                onChange={e => setMappingText(e.target.value)}
                placeholder="/downloads:/media/downloads"
                className="font-mono text-xs mp-privacy"
              />
            </div>
          </div>

          <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
            <SettingSwitchTile
              label="启用下载器"
              checked={draft.enabled !== false}
              onCheckedChange={v => setDraft(prev => (prev ? { ...prev, enabled: v } : prev))}
            />
            <SettingSwitchTile
              label="设为默认下载器"
              checked={Boolean(draft.default)}
              onCheckedChange={v => setDraft(prev => (prev ? { ...prev, default: v } : prev))}
            />
            <SettingSwitchTile
              label="设为公开 BT 默认下载器"
              checked={Boolean(draft.bt_default)}
              onCheckedChange={v => setDraft(prev => (prev ? { ...prev, bt_default: v } : prev))}
            />
            <SettingSwitchTile
              label="自动分类管理"
              checked={draft.config?.category !== false}
              onCheckedChange={v => updateCfg('category', v)}
            />
            <SettingSwitchTile
              label="顺序下载 / 首尾优先"
              checked={Boolean(draft.config?.sequential)}
              onCheckedChange={v => updateCfg('sequential', v)}
            />
          </div>

          {Boolean(draft.bt_default) && (
            <div>
              <Label htmlFor="dl-modal-bt-path">BT 默认保存路径（可选）</Label>
              <Input
                id="dl-modal-bt-path"
                value={draft.bt_save_path || ''}
                onChange={e => setDraft(prev => (prev ? { ...prev, bt_save_path: e.target.value } : prev))}
                placeholder="/media/Raw/AnimeBT"
                className="font-mono text-xs"
              />
            </div>
          )}
        </DialogBody>
        <DialogFooter>
          <Button variant="ghost" size="sm" onClick={() => confirmLeave(() => onOpenChange(false))}>
            取消
          </Button>
          <Button variant="primary" size="sm" loading={saving} onClick={handleSubmit}>
            <Save className="h-3.5 w-3.5" /> 保存下载器
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
    {guardDialog}
    </>
  )
}

// ==================== 2. 媒体服务器配置弹窗 ====================

export type MediaServerSyncDeleteMode = 'confirm' | 'auto_strm' | 'auto_both'

export interface MediaServerSaveExtra {
  syncDelete?: {
    enabled: boolean
    mode: MediaServerSyncDeleteMode
  }
}

interface SyncDeleteConfigSnapshot {
  enabled?: boolean
  mode?: string
}

const SYNC_DELETE_MODE_OPTIONS: Array<{
  value: MediaServerSyncDeleteMode
  title: string
  desc: string
  danger?: boolean
}> = [
  { value: 'confirm', title: 'Telegram 二次确认', desc: '进入待确认列表并推送 TG 审批' },
  { value: 'auto_strm', title: '仅删本地 STRM', desc: '自动删本地 .strm，保留云端源文件' },
  { value: 'auto_both', title: '自动同步删 STRM 与云端', desc: '同时删除本地 .strm 与云端源文件', danger: true },
]

function normalizeSyncDeleteMode(raw?: string): MediaServerSyncDeleteMode {
  if (raw === 'auto_both' || raw === 'auto_strm' || raw === 'confirm') return raw
  return 'confirm'
}

interface MediaServerLibraryOption {
  id: string
  name: string
  type?: string
}

function normalizeFolderToken(raw: string): string {
  return raw.trim().toLowerCase().replace(/-/g, '')
}

function isSyncAllLibraryList(list: string[]): boolean {
  if (!Array.isArray(list) || list.length === 0) return true
  const cleaned = list.map(s => String(s || '').trim()).filter(Boolean)
  if (cleaned.length === 0) return true
  return cleaned.some(s => s.toLowerCase() === 'all' || s === '*')
}

function resolveInitialSyncLibraries(ms: MediaServerConf | null | undefined): string[] {
  const topRaw = Array.isArray(ms?.sync_libraries) ? ms.sync_libraries : []
  const cfgRaw = Array.isArray(ms?.config?.sync_libraries) ? ms.config.sync_libraries : []
  const source = topRaw.length > 0 ? topRaw : cfgRaw
  const seen = new Set<string>()
  const out: string[] = []
  for (const raw of source) {
    const t = String(raw || '').trim()
    if (!t) continue
    const key = t.toLowerCase()
    if (seen.has(key)) continue
    seen.add(key)
    out.push(t)
  }
  return isSyncAllLibraryList(out) ? ['all'] : out
}

function matchesLibraryOption(lib: MediaServerLibraryOption, token: string): boolean {
  const t = token.trim()
  if (!t) return false
  if (lib.name && lib.name.trim().toLowerCase() === t.toLowerCase()) return true
  if (lib.id && (lib.id.trim().toLowerCase() === t.toLowerCase() || normalizeFolderToken(lib.id) === normalizeFolderToken(t))) {
    return true
  }
  return false
}

function pickLibrarySaveToken(lib: MediaServerLibraryOption, allLibs: MediaServerLibraryOption[]): string {
  const name = lib.name.trim()
  if (name) {
    const dupCount = allLibs.filter(it => it.name.trim().toLowerCase() === name.toLowerCase()).length
    if (dupCount <= 1) return name
  }
  return lib.id.trim() || name
}

function normalizeFetchedLibraryOptions(raw: unknown): MediaServerLibraryOption[] {
  if (!Array.isArray(raw)) return []
  const seen = new Set<string>()
  const out: MediaServerLibraryOption[] = []
  for (const item of raw) {
    if (!item || typeof item !== 'object') continue
    const rec = item as Record<string, unknown>
    const id = String(rec.id || '').trim()
    const name = String(rec.name || id || '').trim()
    if (!id && !name) continue
    const key = `${id.toLowerCase()}::${name.toLowerCase()}`
    if (seen.has(key)) continue
    seen.add(key)
    const libType = String(rec.type || '').trim()
    out.push({ id: id || name, name: name || id, type: libType || undefined })
  }
  return out
}

function buildConnectionSignature(ms: MediaServerConf | null | undefined): string {
  if (!ms) return ''
  const cfg = ms.config || {}
  return JSON.stringify({
    type: String(ms.type || '').trim().toLowerCase(),
    host: String(cfg.host || '').trim(),
    username: String(cfg.username || '').trim(),
    apikey: String(cfg.apikey || '').trim(),
    token: String(cfg.token || '').trim(),
    password: String(cfg.password || '').trim(),
    mode: String(cfg.mode || '').trim(),
    scan_mode: String(cfg.scan_mode || '').trim(),
    verify_ssl: cfg.verify_ssl !== false,
  })
}

export function MediaServerModal({
  open,
  initial,
  isNew,
  existingNames = [],
  saving,
  onOpenChange,
  onSave,
  onNavigateSyncDelete,
}: {
  open: boolean
  initial: MediaServerConf | null
  isNew: boolean
  existingNames?: string[]
  saving?: boolean
  onOpenChange: (open: boolean) => void
  onSave: (next: MediaServerConf, extra?: MediaServerSaveExtra) => void
  onNavigateSyncDelete?: () => void
}) {
  const idPrefix = useId()
  const [draft, setDraft] = useState<MediaServerConf | null>(null)
  const [mappingText, setMappingText] = useState('')
  const [syncLibMode, setSyncLibMode] = useState<'all' | 'custom'>('all')
  const [selectedLibs, setSelectedLibs] = useState<string[]>([])
  const [availableLibs, setAvailableLibs] = useState<MediaServerLibraryOption[]>([])
  const [loadingLibs, setLoadingLibs] = useState(false)
  const [libsFetched, setLibsFetched] = useState(false)
  const [libLoadError, setLibLoadError] = useState<string | null>(null)
  const [baselineJson, setBaselineJson] = useState('')
  const [syncDeleteEnabled, setSyncDeleteEnabled] = useState(true)
  const [syncDeleteMode, setSyncDeleteMode] = useState<MediaServerSyncDeleteMode>('confirm')
  const [syncDeleteHydrated, setSyncDeleteHydrated] = useState(false)
  const [syncDeleteDirty, setSyncDeleteDirty] = useState(false)
  const [autoBothConfirmed, setAutoBothConfirmed] = useState(false)

  const typeKey = String(draft?.type || initial?.type || 'emby').toLowerCase()

  const syncDeleteQ = useQuery({
    queryKey: ['cloud', 'sync-delete', 'config'],
    queryFn: async () => {
      const res = await api.get<{ success?: boolean; message?: string; data?: SyncDeleteConfigSnapshot }>(
        'cloud/sync-delete/config',
      )
      if (res && typeof res === 'object' && res.success === false) {
        throw new Error(res.message || '加载 Emby 同步删除配置失败')
      }
      if (!res?.data || typeof res.data !== 'object') {
        throw new Error('Emby 同步删除配置响应异常')
      }
      return res.data
    },
    enabled: open && typeKey === 'emby',
    staleTime: 10_000,
  })

  const loadAvailableLibraries = async (targetDraft: MediaServerConf, preferLiveProbe = false) => {
    const cfg = targetDraft.config || {}
    const host = String(cfg.host || '').trim()
    const targetType = String(targetDraft.type || 'emby').trim().toLowerCase()
    const savedName = !isNew ? String(initial?.name || '').trim() : ''
    const connChanged = buildConnectionSignature(targetDraft) !== buildConnectionSignature(initial)
    const canUseSavedEndpoint = Boolean(savedName && !connChanged && !preferLiveProbe)

    if (!canUseSavedEndpoint && !host) {
      setLibLoadError('请先填写服务器内网地址后再拉取媒体库')
      return
    }

    setLoadingLibs(true)
    setLibLoadError(null)
    try {
      if (canUseSavedEndpoint) {
        try {
          const raw = await api.get<unknown>('mediaserver/library', {
            server: savedName,
            include_all: 'true',
          })
          const parsed = normalizeFetchedLibraryOptions(raw)
          if (parsed.length > 0) {
            setAvailableLibs(parsed)
            setLibsFetched(true)
            return
          }
        } catch {
          // 已有实例离线或接口未就绪时，若有 host 自动回退实时探测
        }
      }
      if (!host) {
        setAvailableLibs([])
        setLibsFetched(true)
        setLibLoadError('未拉取到媒体库，请确认服务器地址与凭据已正确配置')
        return
      }
      const probeRes = await api.post<{
        success?: boolean
        message?: string
        data?: { library_list?: unknown[] }
      }>('system/setup-wizard/test', {
        kind: 'mediaserver',
        name: String(targetDraft.name || savedName || '').trim(),
        type: targetType,
        host,
        username: String(cfg.username || '').trim(),
        password: String(cfg.password || ''),
        apikey: targetType === 'plex' ? String(cfg.token || cfg.apikey || '') : String(cfg.apikey || ''),
        mode: String(cfg.mode || '').trim(),
        scan_mode: String(cfg.scan_mode || '').trim(),
        verify_ssl: targetType === 'ugreen' ? cfg.verify_ssl !== false : undefined,
      })
      if (probeRes && probeRes.success === false) {
        setLibLoadError(probeRes.message || '拉取媒体库失败，请检查服务器连接信息')
        return
      }
      const parsed = normalizeFetchedLibraryOptions(probeRes?.data?.library_list)
      setAvailableLibs(parsed)
      setLibsFetched(true)
      if (parsed.length === 0) {
        setLibLoadError('当前媒体服务器未返回可用媒体库')
      }
    } catch (err) {
      setLibLoadError(err instanceof Error ? err.message : '拉取媒体库失败')
    } finally {
      setLoadingLibs(false)
    }
  }

  useEffect(() => {
    if (open && initial) {
      const cloned = structuredClone(initial)
      cloned.config = cloned.config || {}
      const initMapping = resolveMediaServerPathMappings(cloned)
        .map(([local, remote]) => `${local}:${remote}`)
        .join('\n')
      const initSyncLibs = resolveInitialSyncLibraries(cloned)
      const initMode: 'all' | 'custom' = isSyncAllLibraryList(initSyncLibs) ? 'all' : 'custom'
      const initSelected = initMode === 'custom' ? initSyncLibs : []
      setDraft(cloned)
      setMappingText(initMapping)
      setSyncLibMode(initMode)
      setSelectedLibs(initSelected)
      setAvailableLibs([])
      setLibsFetched(false)
      setLibLoadError(null)
      setLoadingLibs(false)
      setBaselineJson(
        JSON.stringify({
          draft: cloned,
          mappingText: initMapping,
          syncLibMode: initMode,
          selectedLibs: initSelected,
        }),
      )
      setSyncDeleteHydrated(false)
      setSyncDeleteDirty(false)
      setAutoBothConfirmed(false)
    }
  }, [open, initial])

  useEffect(() => {
    if (!open || typeKey !== 'emby' || syncDeleteHydrated || syncDeleteDirty || !syncDeleteQ.data) return
    if (typeof syncDeleteQ.data.enabled === 'boolean') {
      setSyncDeleteEnabled(syncDeleteQ.data.enabled)
    }
    setSyncDeleteMode(normalizeSyncDeleteMode(syncDeleteQ.data.mode))
    setSyncDeleteHydrated(true)
  }, [open, typeKey, syncDeleteHydrated, syncDeleteDirty, syncDeleteQ.data])

  const isDirty = Boolean(
    open &&
      draft &&
      ((baselineJson &&
        JSON.stringify({ draft, mappingText, syncLibMode, selectedLibs }) !== baselineJson) ||
        syncDeleteDirty),
  )
  const { confirmLeave, guardDialog } = useUnsavedGuard(isDirty)

  if (!draft) return guardDialog

  const updateCfg = (key: string, val: any) =>
    setDraft(prev => (prev ? { ...prev, config: { ...(prev.config || {}), [key]: val } } : prev))

  const toggleLibraryOption = (lib: MediaServerLibraryOption) => {
    setSelectedLibs(prev => {
      const exists = prev.some(tok => matchesLibraryOption(lib, tok))
      if (exists) {
        return prev.filter(tok => !matchesLibraryOption(lib, tok))
      }
      const nextToken = pickLibrarySaveToken(lib, availableLibs)
      return [...prev, nextToken]
    })
  }

  const removeCustomLibraryToken = (token: string) => {
    setSelectedLibs(prev => prev.filter(tok => tok.trim().toLowerCase() !== token.trim().toLowerCase()))
  }

  const unmatchedSavedLibs = selectedLibs.filter(tok => !availableLibs.some(lib => matchesLibraryOption(lib, tok)))
  const allFetchedSelected =
    availableLibs.length > 0 &&
    unmatchedSavedLibs.length === 0 &&
    availableLibs.every(lib => selectedLibs.some(tok => matchesLibraryOption(lib, tok)))

  const syncDeleteReady = !syncDeleteQ.isError && (syncDeleteHydrated || Boolean(syncDeleteQ.data))
  const needsAutoBothConfirm =
    typeKey === 'emby' && syncDeleteReady && syncDeleteDirty && syncDeleteEnabled && syncDeleteMode === 'auto_both'

  const handleSubmit = () => {
    if (!draft.name.trim()) {
      toast.error('请填写媒体服务器名称')
      return
    }
    if (needsAutoBothConfirm && !autoBothConfirmed) {
      toast.warning('请先勾选确认「自动同步删 STRM 与云端」高危风险')
      return
    }
    const { mappings: parsedPairs, invalidLines } = parsePathMappingLinesDetailed(mappingText)
    if (invalidLines.length > 0) {
      toast.error(`路径映射格式无效：「${invalidLines[0]}」，请使用「本地路径:媒体服路径」格式`)
      return
    }
    const parsedMappings = parsedPairs.map(([local_prefix, remote_prefix]) => ({
      local_prefix,
      remote_prefix,
    }))
    const nextConfig: Record<string, any> = {
      ...draft.config,
      host: (draft.config?.host || '').trim(),
      play_host: (draft.config?.play_host || '').trim(),
    }
    delete nextConfig.path_mapping
    delete nextConfig.sync_libraries
    delete nextConfig.partial_refresh
    if (parsedMappings.length > 0) {
      nextConfig.path_mappings = parsedMappings
    } else {
      delete nextConfig.path_mappings
    }
    const cleanedSelected = selectedLibs.map(s => s.trim()).filter(Boolean)
    const nextSyncLibraries =
      syncLibMode === 'all' || cleanedSelected.length === 0 || allFetchedSelected ? ['all'] : cleanedSelected
    const extra: MediaServerSaveExtra = {}
    if (typeKey === 'emby' && syncDeleteDirty && syncDeleteReady) {
      extra.syncDelete = {
        enabled: syncDeleteEnabled,
        mode: syncDeleteMode,
      }
    }
    const nextRoot: MediaServerConf = {
      ...draft,
      name: draft.name.trim(),
      sync_libraries: nextSyncLibraries,
      config: nextConfig,
    }
    delete nextRoot.path_mappings
    delete nextRoot.path_mapping
    delete nextRoot.partial_refresh
    onSave(nextRoot, extra)
  }

  return (
    <>
    <Dialog open={open} onOpenChange={next => (next ? onOpenChange(true) : confirmLeave(() => onOpenChange(false)))}>
      <DialogContent size="md">
        <DialogHeader>
          <DialogTitle>{isNew ? '添加媒体服务器' : `编辑媒体服务器 · ${initial?.name}`}</DialogTitle>
          <DialogDescription>
            {typeKey === 'ugreen'
              ? '绿联影视支持 9999 内部加密接口（自动局部扫描刷新）与 9443 Emby 兼容媒体库服务（可搭配 Neo-Warp 302 加速）。'
              : typeKey === 'plex'
                ? 'Plex 仅支持入库目录局部刷新，不支持 302 播放加速。'
                : '配置媒体服务器连接地址、凭据与路径映射，支持入库后自动局部刷新与同步管理。'}
          </DialogDescription>
        </DialogHeader>
        <DialogBody className="space-y-4">
          <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
            <div>
              <Label htmlFor={`${idPrefix}-type`}>服务器类型</Label>
              <Select
                id={`${idPrefix}-type`}
                value={typeKey}
                onValueChange={v =>
                  setDraft(prev => {
                    if (!prev) return prev
                    const nextCfg = { ...(prev.config || {}) }
                    if (v === 'ugreen') {
                      if (!nextCfg.mode) nextCfg.mode = 'auto'
                      if (!nextCfg.scan_mode) nextCfg.scan_mode = 'supplement_missing'
                      if (typeof nextCfg.verify_ssl !== 'boolean') nextCfg.verify_ssl = true
                    }
                    const nextName = isNew
                      ? adaptDefaultInstanceName(prev.name || '', v, MEDIASERVER_TYPE_META, existingNames, '媒体服务器')
                      : prev.name
                    return { ...prev, type: v, name: nextName, config: nextCfg }
                  })
                }
                options={[
                  { value: 'emby', label: 'Emby' },
                  { value: 'jellyfin', label: 'Jellyfin' },
                  { value: 'plex', label: 'Plex（仅局部刷新）' },
                  { value: 'ugreen', label: '绿联影视（UGOS Pro）' },
                ]}
              />
            </div>
            <div>
              <Label htmlFor="ms-modal-name">实例名称</Label>
              <Input
                id="ms-modal-name"
                value={draft.name}
                onChange={e => setDraft(prev => (prev ? { ...prev, name: e.target.value } : prev))}
                placeholder={typeKey === 'ugreen' ? '如：绿联影视' : '如：Emby 主库'}
              />
            </div>
            <div className="sm:col-span-2">
              <Label htmlFor="ms-modal-host">服务器内网地址</Label>
              <Input
                id="ms-modal-host"
                value={draft.config?.host || ''}
                onChange={e => updateCfg('host', e.target.value)}
                placeholder={typeKey === 'ugreen' ? 'http://192.168.1.10:9999 或 https://192.168.1.10:9443' : 'http://192.168.1.10:8096'}
                className="font-mono text-xs mp-privacy"
              />
            </div>
            <div className="sm:col-span-2">
              <Label htmlFor="ms-modal-play-host">外网播放跳转地址（可选）</Label>
              <Input
                id="ms-modal-play-host"
                value={draft.config?.play_host || ''}
                onChange={e => updateCfg('play_host', e.target.value)}
                placeholder={typeKey === 'ugreen' ? 'https://nas.example.com:9443' : 'https://emby.example.com'}
                className="font-mono text-xs mp-privacy"
              />
            </div>
            {typeKey === 'ugreen' ? (
              <>
                <div>
                  <Label htmlFor="ms-modal-user">绿联账号</Label>
                  <Input
                    id="ms-modal-user"
                    value={draft.config?.username || ''}
                    onChange={e => updateCfg('username', e.target.value)}
                    placeholder="NAS 管理员或媒体库账号"
                    className="mp-privacy"
                  />
                </div>
                <div>
                  <Label htmlFor="ms-modal-key">登录密码</Label>
                  <SecretInput
                    id="ms-modal-key"
                    value={draft.config?.password || ''}
                    onChange={v => updateCfg('password', v)}
                  />
                </div>
              </>
            ) : (
              <>
                <div>
                  <Label htmlFor="ms-modal-key">{typeKey === 'plex' ? 'Plex Token' : 'API Key'}</Label>
                  <SecretInput
                    id="ms-modal-key"
                    value={typeKey === 'plex' ? draft.config?.token || draft.config?.apikey || '' : draft.config?.apikey || ''}
                    onChange={v => updateCfg(typeKey === 'plex' ? 'token' : 'apikey', v)}
                  />
                </div>
                <div>
                  <Label htmlFor="ms-modal-user">管理员用户名（可选）</Label>
                  <Input
                    id="ms-modal-user"
                    value={draft.config?.username || ''}
                    onChange={e => updateCfg('username', e.target.value)}
                    placeholder="admin"
                    className="mp-privacy"
                  />
                </div>
              </>
            )}
            <div className="sm:col-span-2">
              <Label htmlFor="ms-modal-mapping">路径映射（本地路径:媒体服路径，每行一条，可选）</Label>
              <Textarea
                id="ms-modal-mapping"
                rows={2}
                spellCheck={false}
                aria-describedby={`${idPrefix}-mapping-help`}
                value={mappingText}
                onChange={e => setMappingText(e.target.value)}
                placeholder={'/video/media:/media\n/video_4/media:/media_4'}
                className="font-mono text-xs mp-privacy"
              />
              <p id={`${idPrefix}-mapping-help`} className="mt-1 text-xs text-[var(--fg-muted)] leading-4">
                当 MoviePilot 与媒体服务器容器挂载路径不一致时填写，用于入库后的精准局部刷新。
              </p>
            </div>
          </div>

          <SettingSwitchTile
            label="启用该媒体服务器"
            checked={draft.enabled !== false}
            onCheckedChange={v => setDraft(prev => (prev ? { ...prev, enabled: v } : prev))}
          />

          <SettingSwitchTile
            label="仅作为 STRM / 302 目标（不参与下载整理）"
            description="开启后仍可在「STRM 维护」中指定该服务器生成、巡检并刷新媒体库，也可配置到 Neo-Warp 多实例 302；自动整理刷新、订阅库判重、媒体库快照同步和自动删片 Webhook 将跳过它。"
            checked={Boolean(draft.strm_only)}
            onCheckedChange={v => setDraft(prev => (prev ? { ...prev, strm_only: v } : prev))}
          />

          <div className="mp-well p-4 space-y-3">
            <div className="flex items-center justify-between gap-2 flex-wrap">
              <div className="min-w-0">
                <div className="text-[13px] font-semibold text-[var(--fg-primary)]">同步与展示的媒体库</div>
                <p className="mt-0.5 text-xs text-[var(--fg-muted)] leading-4">
                  控制仪表盘媒体库卡片展示与定时同步范围（自动过滤播放列表等虚拟视图）。
                </p>
              </div>
              <SegmentedControl
                size="sm"
                ariaLabel="媒体库同步范围"
                value={syncLibMode}
                onValueChange={nextMode => {
                  setSyncLibMode(nextMode)
                  if (nextMode === 'custom' && !libsFetched && !loadingLibs && draft) {
                    const hasSource = Boolean((!isNew && initial?.name) || draft.config?.host?.trim())
                    if (hasSource) {
                      void loadAvailableLibraries(draft)
                    }
                  }
                }}
                options={[
                  { value: 'all' as const, label: '全部媒体库' },
                  { value: 'custom' as const, label: '指定媒体库' },
                ]}
              />
            </div>

            {syncLibMode === 'custom' && (
              <div className="space-y-3">
                <div className="flex items-center justify-between gap-2 flex-wrap">
                  <span className="text-xs text-[var(--fg-secondary)]">
                    {selectedLibs.length === 0
                      ? '未勾选任何媒体库（保存将自动回退为全部媒体库）'
                      : allFetchedSelected
                        ? `已勾选全部 ${availableLibs.length} 个媒体库（保存将规范化为全部）`
                        : `已选 ${selectedLibs.length} 个媒体库`}
                  </span>
                  <div className="flex items-center gap-1.5">
                    {selectedLibs.length > 0 && (
                      <Button
                        type="button"
                        size="xs"
                        variant="ghost"
                        onClick={() => setSelectedLibs([])}
                      >
                        清空
                      </Button>
                    )}
                    <Button
                      type="button"
                      size="xs"
                      variant="secondary"
                      loading={loadingLibs}
                      onClick={() => void loadAvailableLibraries(draft, libsFetched)}
                    >
                      <RefreshCw className="h-3 w-3" />
                      {libsFetched ? '刷新列表' : '拉取媒体库'}
                    </Button>
                  </div>
                </div>

                {libLoadError && (
                  <InlineNote tone="warn">{libLoadError}</InlineNote>
                )}

                {(availableLibs.length > 0 || unmatchedSavedLibs.length > 0) && (
                  <div className="flex flex-wrap gap-1.5" role="group" aria-label="可选媒体库列表">
                    {availableLibs.map(lib => {
                      const active = selectedLibs.some(tok => matchesLibraryOption(lib, tok))
                      return (
                        <button
                          key={`${lib.id}-${lib.name}`}
                          type="button"
                          aria-pressed={active}
                          onClick={() => toggleLibraryOption(lib)}
                          className={cn(
                            'inline-flex items-center gap-1.5 rounded-lg px-2.5 py-1.5 text-xs font-medium transition-colors cursor-pointer border',
                            active
                              ? 'bg-[var(--accent-soft)] text-[var(--accent-text)] border-[color-mix(in_srgb,var(--accent-primary)_40%,transparent)]'
                              : 'bg-[var(--bg-surface)]/70 text-[var(--fg-secondary)] border-[var(--border-subtle)] hover:bg-[var(--tile-hover-bg)]',
                          )}
                        >
                          <Check className={cn('h-3 w-3 shrink-0 transition-opacity', active ? 'opacity-100' : 'opacity-25')} />
                          <span className="truncate max-w-[180px]">{lib.name}</span>
                          {lib.type && lib.type !== '未知' && (
                            <span className="mp-text-ui opacity-70">{lib.type}</span>
                          )}
                        </button>
                      )
                    })}
                    {unmatchedSavedLibs.map(token => (
                      <button
                        key={`saved-${token}`}
                        type="button"
                        aria-pressed={true}
                        onClick={() => removeCustomLibraryToken(token)}
                        title="点击取消该已保存媒体库"
                        className="inline-flex items-center gap-1.5 rounded-lg px-2.5 py-1.5 text-xs font-medium transition-colors cursor-pointer border bg-[var(--accent-soft)] text-[var(--accent-text)] border-[color-mix(in_srgb,var(--accent-primary)_40%,transparent)]"
                      >
                        <Check className="h-3 w-3 shrink-0" />
                        <span className="truncate max-w-[180px]">{token}</span>
                        <X className="h-3 w-3 shrink-0 opacity-70" />
                      </button>
                    ))}
                  </div>
                )}

                {!loadingLibs && availableLibs.length === 0 && unmatchedSavedLibs.length === 0 && !libLoadError && (
                  <div className="text-xs text-[var(--fg-muted)]">
                    点击「拉取媒体库」获取该服务器实时可用媒体库列表并按需勾选。
                  </div>
                )}
              </div>
            )}
          </div>

          {typeKey === 'emby' && (
            <div className="mp-well p-4 space-y-3">
              <div className="flex items-center justify-between gap-2 flex-wrap">
                <span className="text-[13px] font-semibold text-[var(--fg-primary)]">Emby 同步删除联动</span>
                {onNavigateSyncDelete ? (
                  <button
                    type="button"
                    onClick={onNavigateSyncDelete}
                    className="inline-flex items-center gap-1 mp-text-ui font-medium text-[var(--accent-text)] hover:underline cursor-pointer"
                  >
                    <span>前往 STRM → 同步删除</span>
                    <ArrowRight className="h-3 w-3" />
                  </button>
                ) : (
                  <span className="mp-text-ui text-[var(--fg-muted)]">与「STRM → 同步删除」共用配置</span>
                )}
              </div>

              {syncDeleteQ.isError && (
                <InlineNote tone="err" role="alert">
                  <div className="flex items-center justify-between gap-2 flex-wrap">
                    <span>
                      同步删除配置加载失败，已禁用此处修改以防默认值覆盖后端配置：
                      {syncDeleteQ.error instanceof Error ? syncDeleteQ.error.message : '请重试'}
                    </span>
                    <Button
                      type="button"
                      size="xs"
                      variant="secondary"
                      loading={syncDeleteQ.isFetching}
                      onClick={() => void syncDeleteQ.refetch()}
                    >
                      重试加载
                    </Button>
                  </div>
                </InlineNote>
              )}

              {!syncDeleteQ.isError && !syncDeleteReady && (
                <div className="text-xs text-[var(--fg-muted)]">正在加载 Emby 同步删除配置…</div>
              )}

              <SettingSwitchTile
                label="启用 Emby 同步删除"
                description="Emby 删除影片时联动清理 STRM 与云端文件"
                checked={syncDeleteEnabled}
                disabled={!syncDeleteReady}
                onCheckedChange={v => {
                  if (!syncDeleteReady) return
                  setSyncDeleteEnabled(v)
                  setSyncDeleteDirty(true)
                }}
              />

              <div
                className={cn(
                  'space-y-1.5 transition-opacity',
                  (!syncDeleteReady || !syncDeleteEnabled) && 'opacity-50 pointer-events-none',
                )}
              >
                <div className="block text-xs font-medium text-[var(--fg-secondary)] mb-0">删片处理策略</div>
                <div className="grid grid-cols-1 gap-1.5">
                  {SYNC_DELETE_MODE_OPTIONS.map(opt => {
                    const active = syncDeleteMode === opt.value
                    return (
                      <button
                        key={opt.value}
                        type="button"
                        disabled={!syncDeleteReady || !syncDeleteEnabled}
                        onClick={() => {
                          if (!syncDeleteReady) return
                          setSyncDeleteMode(opt.value)
                          setSyncDeleteDirty(true)
                          if (opt.value !== 'auto_both') setAutoBothConfirmed(false)
                        }}
                        className={cn(
                          'rounded-lg px-3 py-2 text-left transition-colors cursor-pointer border',
                          active
                            ? opt.danger
                              ? 'bg-[var(--status-err-soft)] border-[color-mix(in_srgb,var(--status-err)_40%,transparent)]'
                              : 'bg-[var(--accent-soft)] border-[color-mix(in_srgb,var(--accent-primary)_40%,transparent)]'
                            : 'bg-[var(--bg-surface)]/70 border-transparent hover:bg-[var(--tile-hover-bg)]',
                        )}
                      >
                        <div className="flex items-center justify-between gap-2">
                          <span
                            className={cn(
                              'text-xs font-semibold',
                              active
                                ? opt.danger
                                  ? 'text-[var(--status-err)]'
                                  : 'text-[var(--accent-text)]'
                                : 'text-[var(--fg-primary)]',
                            )}
                          >
                            {opt.title}
                          </span>
                          {opt.danger && <Badge tone={active ? 'err' : 'neutral'}>高危</Badge>}
                        </div>
                        <div className="mt-0.5 text-xs text-[var(--fg-muted)]">{opt.desc}</div>
                      </button>
                    )
                  })}
                </div>
              </div>

              {needsAutoBothConfirm && (
                <InlineNote tone="err" role="alert">
                  <div className="space-y-2">
                    <div className="font-medium">
                      高危操作提示：开启「自动同步删 STRM 与云端」后，Emby 删片将直接删除云端原片且不可撤销。
                    </div>
                    <div className="flex items-start gap-2">
                      <Checkbox
                        id={`${idPrefix}-auto-both-confirm`}
                        checked={autoBothConfirmed}
                        onCheckedChange={v => setAutoBothConfirmed(Boolean(v))}
                        className="mt-0.5"
                      />
                      <Label
                        htmlFor={`${idPrefix}-auto-both-confirm`}
                        className="mb-0 text-xs font-medium text-[var(--status-err)] cursor-pointer leading-4"
                      >
                        我已了解风险，确认允许自动同步删除云端原片
                      </Label>
                    </div>
                  </div>
                </InlineNote>
              )}

              <p className="text-xs text-[var(--fg-muted)] leading-4">
                与「STRM → 同步删除」共用同一份配置；Scripter-X 安装与待确认列表请前往该页面管理。
              </p>
            </div>
          )}

          {typeKey === 'ugreen' && (
            <div className="mp-well p-4 space-y-3">
              <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                <div>
                  <Label htmlFor={`${idPrefix}-ugreen-mode`}>连接协议模式</Label>
                  <Select
                    id={`${idPrefix}-ugreen-mode`}
                    value={String(draft.config?.mode || 'auto')}
                    onValueChange={v => updateCfg('mode', v)}
                    options={[
                      { value: 'auto', label: '自动识别（9443 优先媒体库服务）' },
                      { value: 'internal', label: '绿联内部接口（支持入库刷新）' },
                      { value: 'media_service', label: '9443 媒体库服务（Emby 兼容）' },
                    ]}
                  />
                </div>
                <div>
                  <Label htmlFor={`${idPrefix}-ugreen-scan`}>入库扫描刷新模式</Label>
                  <Select
                    id={`${idPrefix}-ugreen-scan`}
                    value={String(draft.config?.scan_mode || 'supplement_missing')}
                    onValueChange={v => updateCfg('scan_mode', v)}
                    options={[
                      { value: 'supplement_missing', label: '补充缺失（推荐）' },
                      { value: 'new_and_modified', label: '仅扫描新建和修改' },
                      { value: 'full_override', label: '覆盖扫描' },
                    ]}
                  />
                </div>
              </div>
              <SettingSwitchTile
                label="校验 HTTPS 证书"
                description="若使用局域网自签名 HTTPS 证书（如 9443 端口），请关闭此项"
                checked={draft.config?.verify_ssl !== false}
                onCheckedChange={v => updateCfg('verify_ssl', v)}
              />
            </div>
          )}
        </DialogBody>
        <DialogFooter>
          <Button variant="ghost" size="sm" onClick={() => confirmLeave(() => onOpenChange(false))}>
            取消
          </Button>
          <Button
            variant="primary"
            size="sm"
            loading={saving}
            disabled={needsAutoBothConfirm && !autoBothConfirmed}
            onClick={handleSubmit}
          >
            <Save className="h-3.5 w-3.5" /> 保存媒体服务器
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
    {guardDialog}
    </>
  )
}

// ==================== 3. 存储实例配置弹窗（含 115 PKCE/Cookie 双扫码） ====================

/** 键序无关的规范 JSON 序列化，避免面板回填配置字段插入顺序不同导致 baseline 误判为脏 */
function stableStringify(value: unknown): string {
  if (value === null || typeof value !== 'object') {
    return JSON.stringify(value)
  }
  if (Array.isArray(value)) {
    return `[${value.map(item => (item === undefined ? 'null' : stableStringify(item))).join(',')}]`
  }
  const obj = value as Record<string, unknown>
  const keys = Object.keys(obj).sort()
  const parts: string[] = []
  for (const k of keys) {
    const v = obj[k]
    if (v === undefined) continue
    parts.push(`${JSON.stringify(k)}:${stableStringify(v)}`)
  }
  return `{${parts.join(',')}}`
}

export function StorageModal({
  open,
  initial,
  isNew,
  storageScope = 'all',
  existingNames = [],
  saving,
  onOpenChange,
  onSave,
  onCloudAuthorized,
}: {
  open: boolean
  initial: StorageConf | null
  isNew: boolean
  /** 控制可选存储类型：local 仅本地存储，cloud 仅受支持网盘（u115/u139），all 为全部受支持存储 */
  storageScope?: 'all' | 'local' | 'cloud'
  existingNames?: string[]
  saving?: boolean
  onOpenChange: (open: boolean) => void
  onSave: (next: StorageConf) => void
  onCloudAuthorized?: () => void
}) {
  const idPrefix = useId()
  const queryClient = useQueryClient()
  const [draft, setDraft] = useState<StorageConf | null>(null)
  const [baselineJson, setBaselineJson] = useState('')
  const [cloudAuthedHint, setCloudAuthedHint] = useState<string | null>(null)
  const [confirmClearU139, setConfirmClearU139] = useState(false)
  const [gdrivePendingSecrets, setGdrivePendingSecrets] = useState(false)
  const [submittingGDrive, setSubmittingGDrive] = useState(false)
  const gdrivePanelRef = useRef<CloudGDriveAuthPanelHandle | null>(null)

  const rawTypeKey = String(draft?.type || initial?.type || 'local').trim().toLowerCase()
  const typeKey = normalizeSupportedStorageType(rawTypeKey)
  const isLegacyUnsupported = !isNew && !isSupportedStorageType(rawTypeKey)

  const u115InfoQ = useQuery({
    queryKey: ['storage', 'usage', 'u115'],
    queryFn: () => api.get<Cloud115AccountInfo>('storage/usage/u115').catch(() => null),
    enabled: open && typeKey === 'u115',
    staleTime: 15_000,
  })

  const u139InfoQ = useQuery({
    queryKey: ['storage', 'usage', 'u139'],
    queryFn: () => api.get<Cloud139StatusInfo>('storage/usage/u139').catch(() => null),
    enabled: open && typeKey === 'u139',
    staleTime: 15_000,
  })

  const [u139TestedInfo, setU139TestedInfo] = useState<Cloud139StatusInfo | null>(null)
  const test139Mut = useMutation({
    mutationFn: () =>
      api.post<{ success?: boolean; message?: string; data?: Cloud139StatusInfo }>('cloud/139/test', {
        authorization: draft?.config?.authorization || '',
        mode: draft?.config?.mode || 'personal_new',
        root_id: draft?.config?.root_id || '',
      }),
    onSuccess: res => {
      if (res?.success && res.data) {
        setU139TestedInfo(res.data)
        toast.success(`移动云盘连接成功${res.data.phone_masked ? `（${res.data.phone_masked}）` : ''}`)
      } else {
        toast.error(res?.message || '移动云盘连接测试失败')
      }
    },
    onError: err => {
      toast.error(err instanceof Error ? err.message : '移动云盘连接测试失败')
    },
  })

  const clear139Mut = useMutation({
    mutationFn: () => api.delete<{ success?: boolean; message?: string }>('cloud/139/auth'),
    onSuccess: res => {
      if (res && res.success === false) {
        toast.error(res.message || '清除移动云盘凭据失败')
        return
      }
      setConfirmClearU139(false)
      setU139TestedInfo(null)
      setDraft(prev => {
        if (!prev) return prev
        const nextCfg = { ...(prev.config || {}) }
        delete nextCfg.authorization
        delete nextCfg.auth
        delete nextCfg.token
        delete nextCfg.api_host
        return { ...prev, config: nextCfg }
      })
      setBaselineJson(prevBase => {
        if (!prevBase) return prevBase
        try {
          const parsed = JSON.parse(prevBase) as StorageConf
          const nextCfg = { ...(parsed.config || {}) }
          delete nextCfg.authorization
          delete nextCfg.auth
          delete nextCfg.token
          delete nextCfg.api_host
          parsed.config = nextCfg
          return stableStringify(parsed)
        } catch {
          return prevBase
        }
      })
      toast.success(res?.message || '已清除移动云盘凭据')
      void u139InfoQ.refetch()
      void queryClient.invalidateQueries({ queryKey: ['cloud', '139', 'status'] })
      void queryClient.invalidateQueries({ queryKey: ['storage', 'usage', 'u139'] })
      void queryClient.invalidateQueries({ queryKey: ['dashboard', 'storage'] })
      void queryClient.invalidateQueries({ queryKey: ['system', 'settings-hydration'] })
      onCloudAuthorized?.()
    },
    onError: err => {
      toast.error(err instanceof Error ? err.message : '清除移动云盘凭据失败')
    },
  })

  useEffect(() => {
    if (open && initial) {
      const cloned = structuredClone(initial)
      cloned.config = cloned.config || {}
      // 兼容旧前端误写的复数 cookies 键，统一归入 cookie
      if (!cloned.config.cookie && cloned.config.cookies) {
        cloned.config.cookie = cloned.config.cookies
      }
      setDraft(cloned)
      setBaselineJson(stableStringify(cloned))
      setCloudAuthedHint(null)
      setU139TestedInfo(null)
      setConfirmClearU139(false)
      setGdrivePendingSecrets(false)
      setSubmittingGDrive(false)
    }
  }, [open, initial])

  const syncPersistedConfigPatch = useCallback((patch: Record<string, any>) => {
    if (Object.keys(patch).length === 0) return
    setDraft(prev => (prev ? { ...prev, config: { ...(prev.config || {}), ...patch } } : prev))
    setBaselineJson(prevBase => {
      if (!prevBase) return prevBase
      try {
        const parsed = JSON.parse(prevBase) as StorageConf
        parsed.config = { ...(parsed.config || {}), ...patch }
        return stableStringify(parsed)
      } catch {
        return prevBase
      }
    })
  }, [])

  const isDirty = Boolean(
    open &&
      draft &&
      ((baselineJson && stableStringify(draft) !== baselineJson) ||
        (typeKey === 'gdrive' && gdrivePendingSecrets)),
  )
  const { confirmLeave, guardDialog } = useUnsavedGuard(isDirty)

  if (!draft) return guardDialog

  const updateCfg = (key: string, val: any) =>
    setDraft(prev => (prev ? { ...prev, config: { ...(prev.config || {}), [key]: val } } : prev))

  const handleSubmit = () => {
    if (!isSupportedStorageType(draft.type)) {
      toast.error('当前仅原生支持本地存储、115 网盘、中国移动云盘、光鸭云盘与 Google Drive，不支持保存该迁移遗留存储类型')
      return
    }
    if (!draft.name.trim()) {
      toast.error('请填写存储名称')
      return
    }
    const normalizedType = normalizeSupportedStorageType(draft.type)
    const nextConfig = { ...(draft.config || {}) }
    if (normalizedType === 'u115') {
      delete nextConfig.cookies
    }
    if (normalizedType === 'gdrive' && gdrivePendingSecrets && gdrivePanelRef.current) {
      if (submittingGDrive) return
      setSubmittingGDrive(true)
      void gdrivePanelRef.current
        .savePendingConfig()
        .then(savedPatch => {
          if (!savedPatch) return
          onSave({
            ...draft,
            type: normalizedType,
            name: draft.name.trim(),
            config: { ...nextConfig, ...savedPatch },
          })
        })
        .finally(() => {
          setSubmittingGDrive(false)
        })
      return
    }
    onSave({
      ...draft,
      type: normalizedType,
      name: draft.name.trim(),
      config: nextConfig,
    })
  }

  const u115Info = u115InfoQ.data
  const u115Total = u115Info?.total || 0
  const u115Used =
    u115Info?.used !== undefined
      ? u115Info.used
      : u115Total > 0 && u115Info?.available !== undefined
        ? Math.max(0, u115Total - u115Info.available)
        : 0
  const u115Pct = u115Total > 0 ? Math.min(100, Math.round((u115Used / u115Total) * 1000) / 10) : 0
  const u115ExpireDate = (() => {
    const ts = u115Info?.vip_expire
    if (typeof ts !== 'number' || !Number.isFinite(ts) || ts <= 0) return ''
    const d = new Date(ts * 1000)
    return Number.isNaN(d.getTime()) ? '' : d.toLocaleDateString('zh-CN')
  })()

  const u139Info = u139TestedInfo || u139InfoQ.data
  const u139Total = u139Info?.total || 0
  const u139Used =
    u139Info?.used !== undefined
      ? u139Info.used
      : u139Total > 0 && u139Info?.available !== undefined
        ? Math.max(0, u139Total - u139Info.available)
        : 0
  const u139Pct = u139Total > 0 ? Math.min(100, Math.round((u139Used / u139Total) * 1000) / 10) : 0
  const u139ExpireDate = (() => {
    const ts = u139Info?.expires_at
    if (typeof ts !== 'number' || !Number.isFinite(ts) || ts <= 0) return ''
    const d = new Date(ts > 1e12 ? ts : ts * 1000)
    return Number.isNaN(d.getTime()) ? '' : d.toLocaleDateString('zh-CN')
  })()

  const allStorageOptions = [
    { value: 'local', label: '本地存储' },
    { value: 'u115', label: '115 网盘' },
    { value: 'u139', label: '中国移动云盘' },
    { value: 'guangya', label: '光鸭云盘' },
    { value: 'gdrive', label: 'Google Drive' },
  ]
  const storageTypeOptions = isLegacyUnsupported
    ? [{ value: typeKey, label: `${STORAGE_TYPE_META[typeKey]?.label || draft.type}（暂不支持）` }]
    : allStorageOptions.filter(opt => {
        if (storageScope === 'local') return opt.value === 'local'
        if (storageScope === 'cloud') return opt.value === 'u115' || opt.value === 'u139' || opt.value === 'guangya' || opt.value === 'gdrive'
        return true
      })

  return (
    <>
    <Dialog open={open} onOpenChange={next => (next ? onOpenChange(true) : confirmLeave(() => onOpenChange(false)))}>
      <DialogContent size="md">
        <DialogHeader>
          <DialogTitle>
            {isNew
              ? storageScope === 'cloud'
                ? '添加网盘存储'
                : '添加存储实例'
              : `编辑存储 · ${initial?.name}`}
          </DialogTitle>
        </DialogHeader>
        <DialogBody className="space-y-4">
          {isLegacyUnsupported && (
            <InlineNote tone="warn" role="status">
              <div className="space-y-1">
                <div className="font-semibold">暂不支持（迁移遗留）</div>
                <p className="text-xs leading-5">
                  MoviePilot-Neo-Go 当前仅原生支持本地存储（local）、115 网盘（u115）、中国移动云盘（u139）、光鸭云盘（guangya）与 Google Drive（gdrive）。此
                  「{STORAGE_TYPE_META[typeKey]?.label || draft.type}」配置为旧版迁移遗留项，当前仅供只读查看，建议直接在存储列表中删除或改用受支持存储。
                </p>
              </div>
            </InlineNote>
          )}
          <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
            <div>
              <Label htmlFor={`${idPrefix}-type`}>存储类型</Label>
              <Select
                id={`${idPrefix}-type`}
                value={typeKey}
                disabled={isLegacyUnsupported || (!isNew && typeKey === 'local')}
                onValueChange={v => {
                  if (v !== 'gdrive') setGdrivePendingSecrets(false)
                  setDraft(prev => {
                    if (!prev) return prev
                    const nextName = isNew
                      ? adaptDefaultInstanceName(prev.name || '', v, STORAGE_TYPE_META, existingNames, '存储')
                      : prev.name
                    return { ...prev, type: v, name: nextName }
                  })
                }}
                options={storageTypeOptions}
              />
            </div>
            <div>
              <Label htmlFor="storage-modal-name">显示名称</Label>
              <Input
                id="storage-modal-name"
                value={draft.name}
                disabled={isLegacyUnsupported}
                onChange={e => setDraft(prev => (prev ? { ...prev, name: e.target.value } : prev))}
                placeholder={storageScope === 'local' ? '如：本地影音库' : '如：115 影音主盘'}
              />
            </div>

            {typeKey === 'local' && (
              <div className="sm:col-span-2">
                <Label htmlFor="storage-modal-local-path">默认根路径</Label>
                <Input
                  id="storage-modal-local-path"
                  value={draft.config?.path || ''}
                  onChange={e => updateCfg('path', e.target.value)}
                  placeholder="/media"
                  className="font-mono text-xs mp-privacy"
                />
              </div>
            )}

            {typeKey === 'u115' && (
              <div className="sm:col-span-2 space-y-3">
                {u115Info?.configured && (
                  <div className="mp-well p-3 space-y-2">
                    <div className="flex items-center justify-between gap-2 flex-wrap">
                      <div className="flex items-center gap-2 min-w-0">
                        {u115Info.avatar ? (
                          <img
                            src={resolveCloud115AvatarUrl(u115Info.avatar) || u115Info.avatar}
                            alt={u115Info.user_name || '115 账号'}
                            loading="lazy"
                            decoding="async"
                            referrerPolicy="no-referrer"
                            className="h-9 w-9 rounded-full object-cover border border-[var(--border-subtle)] shrink-0 mp-privacy-media"
                          />
                        ) : (
                          <div className="h-9 w-9 rounded-full bg-[var(--accent-soft)] text-[var(--accent-text)] flex items-center justify-center shrink-0">
                            <Cloud className="h-4 w-4" />
                          </div>
                        )}
                        <div className="min-w-0">
                          <div className="flex items-center gap-1.5 flex-wrap">
                            <span className="text-[13px] font-semibold text-[var(--fg-primary)] truncate mp-privacy">
                              {u115Info.user_name || '115 账号已连接'}
                            </span>
                            {u115Info.vip_level && <Badge tone="info">{u115Info.vip_level}</Badge>}
                            <Badge tone="ok">
                              {u115Info.has_openapi && u115Info.has_cookie
                                ? 'OpenAPI + Cookie'
                                : u115Info.has_openapi
                                  ? 'OpenAPI 已连接'
                                  : 'Cookie 已连接'}
                            </Badge>
                          </div>
                          <div className="mp-text-ui text-[var(--fg-muted)] tabular-nums mt-0.5 flex items-center gap-2 flex-wrap">
                            {u115Info.user_id && <span className="mp-privacy">UID: {u115Info.user_id}</span>}
                            {u115ExpireDate && <span>VIP 到期：{u115ExpireDate}</span>}
                          </div>
                        </div>
                      </div>
                      {u115Total > 0 && (
                        <div className="text-right mp-text-ui tabular-nums text-[var(--fg-secondary)]">
                          <div>
                            已用 {u115Info.used_format || formatBytes(u115Used)} /{' '}
                            {u115Info.total_format || formatBytes(u115Total)}
                          </div>
                          <div className="text-[var(--fg-muted)]">
                            剩余 {u115Info.remain_format || formatBytes(u115Info.available || 0)}（{u115Pct}%）
                          </div>
                        </div>
                      )}
                    </div>
                    {u115Total > 0 && (
                      <div className="h-1.5 rounded-full bg-[var(--tile-hover-bg)] overflow-hidden">
                        <div
                          className="h-full bg-[var(--accent-primary)] rounded-full transition-[width] duration-300"
                          style={{ width: `${u115Pct}%` }}
                        />
                      </div>
                    )}
                  </div>
                )}

                <Cloud115QrPanel
                  defaultMode="oauth"
                  compact
                  onAuthorized={({ mode: authedMode, app }) => {
                    const syncPersistedCfgPatch = (patch: Record<string, string>) => {
                      if (Object.keys(patch).length === 0) return
                      setDraft(prev => (prev ? { ...prev, config: { ...(prev.config || {}), ...patch } } : prev))
                      setBaselineJson(prevBase => {
                        if (!prevBase) return prevBase
                        try {
                          const parsed = JSON.parse(prevBase) as StorageConf
                          parsed.config = { ...(parsed.config || {}), ...patch }
                          return stableStringify(parsed)
                        } catch {
                          return prevBase
                        }
                      })
                    }
                    if (authedMode === 'cookie') {
                      if (app) syncPersistedCfgPatch({ cookie_app: app })
                      setCloudAuthedHint(
                        `115 多端 Cookie (${app || 'web'}) 凭证已自动落库并热生效，可直接关闭弹窗；如修改了显示名称等配置，请点击下方「保存存储」。`,
                      )
                    } else {
                      setCloudAuthedHint(
                        authedMode === 'oauth'
                          ? '115 Open 官方令牌已自动落库并热生效，可直接关闭弹窗；如修改了显示名称等配置，请点击下方「保存存储」。'
                          : '115 自建应用（PKCE）令牌已自动落库并热生效，可直接关闭弹窗；如修改了显示名称等配置，请点击下方「保存存储」。',
                      )
                    }
                    void api
                      .get('system/setting/Storages', { reveal: '1' })
                      .then(res => {
                        const list = unwrapSettingValue(res)
                        if (!Array.isArray(list)) return
                        const matched =
                          list.find(
                            (it: any) =>
                              String(it?.type || '').toLowerCase() === 'u115' &&
                              (!draft.name || it?.name === draft.name),
                          ) || list.find((it: any) => String(it?.type || '').toLowerCase() === 'u115')
                        const latestCfg = matched?.config
                        if (latestCfg && typeof latestCfg === 'object') {
                          const patch: Record<string, string> = {}
                          if (latestCfg.cookie) patch.cookie = String(latestCfg.cookie)
                          if (latestCfg.cookie_app) patch.cookie_app = String(latestCfg.cookie_app)
                          if (latestCfg.access_token) patch.access_token = String(latestCfg.access_token)
                          syncPersistedCfgPatch(patch)
                        }
                      })
                      .catch(() => undefined)
                    void u115InfoQ.refetch()
                    onCloudAuthorized?.()
                  }}
                  onCookieDeleted={({ remainingApps }) => {
                    if (remainingApps.length === 0) {
                      setDraft(prev => {
                        if (!prev) return prev
                        const nextCfg = { ...(prev.config || {}) }
                        delete nextCfg.cookie
                        delete nextCfg.cookies
                        delete nextCfg.cookie_app
                        return { ...prev, config: nextCfg }
                      })
                      setBaselineJson(prevBase => {
                        if (!prevBase) return prevBase
                        try {
                          const parsed = JSON.parse(prevBase) as StorageConf
                          const nextCfg = { ...(parsed.config || {}) }
                          delete nextCfg.cookie
                          delete nextCfg.cookies
                          delete nextCfg.cookie_app
                          parsed.config = nextCfg
                          return stableStringify(parsed)
                        } catch {
                          return prevBase
                        }
                      })
                    }
                    setCloudAuthedHint(null)
                    void u115InfoQ.refetch()
                    onCloudAuthorized?.()
                  }}
                />
                {cloudAuthedHint && (
                  <div className="flex items-center gap-2 rounded-lg border border-[color-mix(in_srgb,var(--status-ok)_35%,transparent)] bg-[color-mix(in_srgb,var(--status-ok)_10%,transparent)] px-3 py-2 text-xs text-[var(--status-ok)]">
                    <CheckCircle2 className="h-4 w-4 shrink-0" />
                    <span>{cloudAuthedHint}</span>
                  </div>
                )}
                <div>
                  <Label htmlFor="storage-modal-u115-cookie">
                    {isNew ? '手动填写 Cookie（可选，扫码后无需填写）' : 'Cookie（可选，未改动自动保留原值）'}
                  </Label>
                  <SecretInput
                    id="storage-modal-u115-cookie"
                    value={draft.config?.cookie || ''}
                    onChange={v => updateCfg('cookie', v)}
                    placeholder="UID=...; CID=...; SEID=..."
                  />
                </div>
                <div>
                  <Label htmlFor="storage-modal-u115-token">
                    {isNew
                      ? '开放平台访问令牌（OpenAPI Access Token，扫码授权后自动获取）'
                      : '开放平台访问令牌（OpenAPI Access Token，留空保留原值）'}
                  </Label>
                  <SecretInput
                    id="storage-modal-u115-token"
                    value={draft.config?.access_token || ''}
                    onChange={v => updateCfg('access_token', v)}
                    placeholder="留空或通过上方 115 扫码授权自动获取"
                  />
                </div>
              </div>
            )}

            {typeKey === 'u139' && (
              <div className="sm:col-span-2 space-y-3">
                {u139Info?.configured && (
                  <div className="mp-well p-3 space-y-2">
                    <div className="flex items-center justify-between gap-2 flex-wrap">
                      <div className="flex items-center gap-2 min-w-0">
                        <div className="h-9 w-9 rounded-full bg-[var(--tone-cyan-soft)] text-[var(--tone-cyan)] flex items-center justify-center shrink-0">
                          <Cloud className="h-4 w-4" />
                        </div>
                        <div className="min-w-0">
                          <div className="flex items-center gap-1.5 flex-wrap">
                            <span className="text-[13px] font-semibold text-[var(--fg-primary)] truncate mp-privacy">
                              {u139Info.phone_masked || u139Info.user_name || '移动云盘已连接'}
                            </span>
                            <Badge tone="info">
                              {u139Info.mode === 'personal_old' ? '旧版个人云' : '新版个人云'}
                            </Badge>
                            <Badge tone="ok">已连接</Badge>
                          </div>
                          <div className="mp-text-ui text-[var(--fg-muted)] tabular-nums mt-0.5 flex items-center gap-2 flex-wrap">
                            {u139ExpireDate && (
                              <span>
                                令牌到期：{u139ExpireDate}
                                {typeof u139Info.expires_in_days === 'number' && u139Info.expires_in_days > 0
                                  ? `（剩余 ${u139Info.expires_in_days} 天，15 天内自动续期）`
                                  : ''}
                              </span>
                            )}
                          </div>
                        </div>
                      </div>
                      {u139Total > 0 && (
                        <div className="text-right mp-text-ui tabular-nums text-[var(--fg-secondary)]">
                          <div>
                            已用 {u139Info.used_format || formatBytes(u139Used)} /{' '}
                            {u139Info.total_format || formatBytes(u139Total)}
                          </div>
                          <div className="text-[var(--fg-muted)]">
                            剩余 {u139Info.remain_format || formatBytes(u139Info.available || 0)}（{u139Pct}%）
                          </div>
                        </div>
                      )}
                    </div>
                    {u139Total > 0 && (
                      <div className="h-1.5 rounded-full bg-[var(--tile-hover-bg)] overflow-hidden">
                        <div
                          className="h-full bg-[var(--accent-primary)] rounded-full transition-[width] duration-300"
                          style={{ width: `${u139Pct}%` }}
                        />
                      </div>
                    )}
                  </div>
                )}

                <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                  <div>
                    <Label htmlFor="storage-modal-u139-mode">个人云版本</Label>
                    <Select
                      id="storage-modal-u139-mode"
                      value={draft.config?.mode || 'personal_new'}
                      onValueChange={v => updateCfg('mode', v)}
                      options={[
                        { value: 'personal_new', label: '新版个人云（推荐 · 支持秒传/上传/STRM）' },
                        { value: 'personal_old', label: '旧版个人云（仅浏览/直链/STRM）' },
                      ]}
                    />
                  </div>
                  <div>
                    <Label htmlFor="storage-modal-u139-root">根目录 ID（可选，默认根目录）</Label>
                    <Input
                      id="storage-modal-u139-root"
                      value={draft.config?.root_id || ''}
                      onChange={e => updateCfg('root_id', e.target.value)}
                      placeholder={draft.config?.mode === 'personal_old' ? '00019700101000000001' : '/'}
                      className="font-mono text-xs mp-privacy"
                    />
                  </div>
                </div>

                <div>
                  <div className="flex items-center justify-between gap-2 mb-1">
                    <Label htmlFor="storage-modal-u139-auth" className="mb-0">
                      {isNew ? 'Authorization 凭据' : 'Authorization 凭据（留空保留原值）'}
                    </Label>
                    <div className="flex items-center gap-1.5 shrink-0">
                      {(u139Info?.configured || Boolean(String(draft.config?.authorization || '').trim())) &&
                        !isNew &&
                        (confirmClearU139 ? (
                          <>
                            <Button
                              type="button"
                              variant="danger"
                              size="xs"
                              loading={clear139Mut.isPending}
                              onClick={() => clear139Mut.mutate()}
                            >
                              确认清除
                            </Button>
                            <Button
                              type="button"
                              variant="ghost"
                              size="xs"
                              disabled={clear139Mut.isPending}
                              onClick={() => setConfirmClearU139(false)}
                            >
                              取消
                            </Button>
                          </>
                        ) : (
                          <Button
                            type="button"
                            variant="ghost"
                            size="xs"
                            disabled={clear139Mut.isPending || test139Mut.isPending}
                            className="text-[var(--status-err)] hover:bg-[var(--status-err-soft)] hover:text-[var(--status-err)]"
                            onClick={() => setConfirmClearU139(true)}
                          >
                            <Trash2 className="h-3.5 w-3.5" /> 清除凭据
                          </Button>
                        ))}
                      <Button
                        type="button"
                        variant="secondary"
                        size="xs"
                        loading={test139Mut.isPending}
                        onClick={() => test139Mut.mutate()}
                      >
                        <FlaskConical className="h-3.5 w-3.5" /> 测试连接
                      </Button>
                    </div>
                  </div>
                  <SecretInput
                    id="storage-modal-u139-auth"
                    value={draft.config?.authorization || ''}
                    onChange={v => updateCfg('authorization', v)}
                    placeholder="Basic ... 或直接粘贴 Basic 后的完整 Base64 字符串"
                  />
                  <p className="mt-1 text-xs text-[var(--fg-muted)]">
                    打开 yun.139.com 登录后，在浏览器 F12 → 网络中复制任意接口请求头中的 Authorization 值；剩余不足 15 天时将自动续期并落库。
                  </p>
                </div>
              </div>
            )}

            {typeKey === 'guangya' && (
              <CloudGuangyaAuthPanel
                open={open}
                isNew={isNew}
                config={draft.config || {}}
                onUpdateConfig={updateCfg}
                onAuthorized={() => {
                  setCloudAuthedHint('光鸭云盘已授权')
                  onCloudAuthorized?.()
                }}
                onCleared={() => {
                  setCloudAuthedHint(null)
                  setDraft(prev => {
                    if (!prev) return prev
                    const nextCfg = { ...(prev.config || {}) }
                    delete nextCfg.refresh_token
                    delete nextCfg.access_token
                    delete nextCfg.user_id
                    delete nextCfg.user_name
                    return { ...prev, config: nextCfg }
                  })
                  setBaselineJson(prevBase => {
                    if (!prevBase) return prevBase
                    try {
                      const parsed = JSON.parse(prevBase) as StorageConf
                      const nextCfg = { ...(parsed.config || {}) }
                      delete nextCfg.refresh_token
                      delete nextCfg.access_token
                      delete nextCfg.user_id
                      delete nextCfg.user_name
                      parsed.config = nextCfg
                      return stableStringify(parsed)
                    } catch {
                      return prevBase
                    }
                  })
                  onCloudAuthorized?.()
                }}
              />
            )}

            {typeKey === 'gdrive' && (
              <CloudGDriveAuthPanel
                ref={gdrivePanelRef}
                open={open}
                isNew={isNew}
                config={draft.config || {}}
                onUpdateConfig={updateCfg}
                onHydrateConfig={syncPersistedConfigPatch}
                onConfigSaved={syncPersistedConfigPatch}
                onPendingSecretsChange={setGdrivePendingSecrets}
                onAuthorized={() => {
                  setCloudAuthedHint('Google Drive 已连接')
                  onCloudAuthorized?.()
                }}
                onCleared={() => {
                  setCloudAuthedHint(null)
                  setGdrivePendingSecrets(false)
                  const clearedKeys = [
                    'auth_mode',
                    'client_id',
                    'client_secret',
                    'refresh_token',
                    'access_token',
                    'service_accounts',
                    'drive_id',
                    'drive_name',
                    'root_id',
                    'proxy_mode',
                    'proxy_url',
                    'delivery_mode',
                    'worker_url_template',
                    'worker_sign_secret',
                    'resolve_shortcuts',
                    'user_email',
                    'user_name',
                  ]
                  setDraft(prev => {
                    if (!prev) return prev
                    const nextCfg = { ...(prev.config || {}) }
                    for (const key of clearedKeys) delete nextCfg[key]
                    return { ...prev, config: nextCfg }
                  })
                  setBaselineJson(prevBase => {
                    if (!prevBase) return prevBase
                    try {
                      const parsed = JSON.parse(prevBase) as StorageConf
                      const nextCfg = { ...(parsed.config || {}) }
                      for (const key of clearedKeys) delete nextCfg[key]
                      parsed.config = nextCfg
                      return stableStringify(parsed)
                    } catch {
                      return prevBase
                    }
                  })
                  onCloudAuthorized?.()
                }}
              />
            )}
          </div>
        </DialogBody>
        <DialogFooter>
          <Button variant="ghost" size="sm" onClick={() => confirmLeave(() => onOpenChange(false))}>
            {isLegacyUnsupported ? '关闭' : '取消'}
          </Button>
          <Button
            variant="primary"
            size="sm"
            loading={saving || submittingGDrive}
            disabled={isLegacyUnsupported}
            onClick={handleSubmit}
          >
            <Save className="h-3.5 w-3.5" /> 保存存储
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
    {guardDialog}
    </>
  )
}

// ==================== 4. 通知渠道配置弹窗 ====================

export function NotificationChannelModal({
  open,
  initial,
  isNew,
  existingNames = [],
  saving,
  onOpenChange,
  onSave,
  onTest,
}: {
  open: boolean
  initial: NotificationConf | null
  isNew: boolean
  existingNames?: string[]
  saving?: boolean
  onOpenChange: (open: boolean) => void
  onSave: (next: NotificationConf) => void
  onTest: (channel: NotificationConf) => Promise<void>
}) {
  const idPrefix = useId()
  const [draft, setDraft] = useState<NotificationConf | null>(null)
  const [baselineJson, setBaselineJson] = useState('')
  const [testing, setTesting] = useState(false)

  useEffect(() => {
    if (open && initial) {
      const cloned = structuredClone(initial)
      cloned.config = cloned.config || {}
      if (String(cloned.type || 'telegram').toLowerCase() === 'telegram') {
        const resolvedApiUrl =
          cloned.config.TELEGRAM_API_URL ?? cloned.config.API_URL ?? cloned.config.api_url ?? ''
        cloned.config.TELEGRAM_API_URL = typeof resolvedApiUrl === 'string' ? resolvedApiUrl : String(resolvedApiUrl || '')
        cloned.config.TELEGRAM_RICH_MESSAGE = cloned.config.TELEGRAM_RICH_MESSAGE !== false
        delete cloned.config.api_url
        delete cloned.config.api_base_url
        delete cloned.config.API_URL
      }
      setDraft(cloned)
      setBaselineJson(JSON.stringify(cloned))
    }
  }, [open, initial])

  const isDirty = Boolean(open && draft && baselineJson && JSON.stringify(draft) !== baselineJson)
  const { confirmLeave, guardDialog } = useUnsavedGuard(isDirty)

  if (!draft) return guardDialog

  const updateCfg = (key: string, val: any) =>
    setDraft(prev => (prev ? { ...prev, config: { ...(prev.config || {}), [key]: val } } : prev))

  const typeKey = String(draft.type || 'telegram').toLowerCase()

  const buildSanitizedChannel = (src: NotificationConf): NotificationConf => {
    const nextConfig = { ...(src.config || {}) }
    if (String(src.type || 'telegram').toLowerCase() === 'telegram') {
      const apiUrl = String(nextConfig.TELEGRAM_API_URL ?? nextConfig.API_URL ?? nextConfig.api_url ?? '').trim()
      nextConfig.TELEGRAM_API_URL = apiUrl
      nextConfig.TELEGRAM_RICH_MESSAGE = nextConfig.TELEGRAM_RICH_MESSAGE !== false
      delete nextConfig.api_url
      delete nextConfig.api_base_url
      delete nextConfig.API_URL
    }
    return {
      ...src,
      name: src.name.trim(),
      config: nextConfig,
    }
  }

  const handleSubmit = () => {
    if (!draft.name.trim()) {
      toast.error('请填写渠道名称')
      return
    }
    onSave(buildSanitizedChannel(draft))
  }

  return (
    <>
    <Dialog open={open} onOpenChange={next => (next ? onOpenChange(true) : confirmLeave(() => onOpenChange(false)))}>
      <DialogContent size="md">
        <DialogHeader>
          <DialogTitle>{isNew ? '添加通知渠道' : `编辑通知渠道 · ${initial?.name}`}</DialogTitle>
        </DialogHeader>
        <DialogBody className="space-y-4">
          <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
            <div>
              <Label htmlFor={`${idPrefix}-type`}>渠道类型</Label>
              <Select
                id={`${idPrefix}-type`}
                value={typeKey}
                onValueChange={v =>
                  setDraft(prev => {
                    if (!prev) return prev
                    const nextName = isNew
                      ? adaptDefaultInstanceName(prev.name || '', v, NOTIFICATION_TYPE_META, existingNames, '通知渠道')
                      : prev.name
                    return { ...prev, type: v, name: nextName }
                  })
                }
                options={[
                  { value: 'telegram', label: 'Telegram' },
                  { value: 'wechat', label: '企业微信' },
                  { value: 'webhook', label: 'Webhook' },
                  { value: 'apppush', label: 'App 推送' },
                ]}
              />
            </div>
            <div>
              <Label htmlFor="notif-modal-name">渠道名称</Label>
              <Input
                id="notif-modal-name"
                value={draft.name}
                onChange={e => setDraft(prev => (prev ? { ...prev, name: e.target.value } : prev))}
                placeholder="如：主 Telegram 机器人"
              />
            </div>

            {typeKey === 'telegram' && (
              <>
                <div className="sm:col-span-2">
                  <Label htmlFor="notif-modal-tg-token">Bot Token</Label>
                  <SecretInput
                    id="notif-modal-tg-token"
                    value={draft.config?.TELEGRAM_TOKEN || ''}
                    onChange={v => updateCfg('TELEGRAM_TOKEN', v)}
                    placeholder="123456:ABC-DEF..."
                  />
                </div>
                <div>
                  <Label htmlFor="notif-modal-tg-chatid">Chat ID</Label>
                  <Input
                    id="notif-modal-tg-chatid"
                    value={draft.config?.TELEGRAM_CHAT_ID || ''}
                    onChange={e => updateCfg('TELEGRAM_CHAT_ID', e.target.value)}
                    placeholder="10086"
                    className="font-mono text-xs mp-privacy"
                  />
                </div>
                <div>
                  <Label htmlFor="notif-modal-tg-admins">管理员用户 ID（逗号分隔）</Label>
                  <Input
                    id="notif-modal-tg-admins"
                    value={draft.config?.TELEGRAM_ADMINS || ''}
                    onChange={e => updateCfg('TELEGRAM_ADMINS', e.target.value)}
                    placeholder="可选"
                    className="font-mono text-xs mp-privacy"
                  />
                </div>
                <div className="sm:col-span-2">
                  <Label htmlFor="notif-modal-tg-apiurl">API 地址（可选）</Label>
                  <Input
                    id="notif-modal-tg-apiurl"
                    value={draft.config?.TELEGRAM_API_URL ?? draft.config?.API_URL ?? draft.config?.api_url ?? ''}
                    onChange={e => updateCfg('TELEGRAM_API_URL', e.target.value)}
                    placeholder="https://api.telegram.org（留空使用官方地址）"
                    className="font-mono text-xs mp-privacy"
                  />
                </div>
                <div className="sm:col-span-2">
                  <SettingSwitchTile
                    label="启用 Rich HTML 富文本卡片"
                    checked={draft.config?.TELEGRAM_RICH_MESSAGE !== false}
                    onCheckedChange={v => updateCfg('TELEGRAM_RICH_MESSAGE', v)}
                  />
                </div>
              </>
            )}

            {typeKey === 'wechat' && (
              <>
                <div>
                  <Label htmlFor={`${idPrefix}-wechat-corpid`}>企业 ID (CorpID)</Label>
                  <Input
                    id={`${idPrefix}-wechat-corpid`}
                    value={draft.config?.WECHAT_CORPID || ''}
                    onChange={e => updateCfg('WECHAT_CORPID', e.target.value)}
                    className="font-mono text-xs mp-privacy"
                  />
                </div>
                <div>
                  <Label htmlFor={`${idPrefix}-wechat-appid`}>应用 AgentID</Label>
                  <Input
                    id={`${idPrefix}-wechat-appid`}
                    value={draft.config?.WECHAT_APP_ID || ''}
                    onChange={e => updateCfg('WECHAT_APP_ID', e.target.value)}
                    className="font-mono text-xs mp-privacy"
                  />
                </div>
                <div className="sm:col-span-2">
                  <Label htmlFor={`${idPrefix}-wechat-secret`}>应用 Secret</Label>
                  <SecretInput
                    id={`${idPrefix}-wechat-secret`}
                    value={draft.config?.WECHAT_APP_SECRET || ''}
                    onChange={v => updateCfg('WECHAT_APP_SECRET', v)}
                  />
                </div>
                <div className="sm:col-span-2">
                  <Label htmlFor={`${idPrefix}-wechat-proxy`}>反代地址（可选）</Label>
                  <Input
                    id={`${idPrefix}-wechat-proxy`}
                    value={draft.config?.WECHAT_PROXY || ''}
                    onChange={e => updateCfg('WECHAT_PROXY', e.target.value)}
                    placeholder="https://qyapi.weixin.qq.com"
                    className="font-mono text-xs mp-privacy"
                  />
                </div>
              </>
            )}

            {typeKey === 'webhook' && (
              <>
                <div className="sm:col-span-2">
                  <Label htmlFor={`${idPrefix}-webhook-url`}>Webhook URL</Label>
                  <Input
                    id={`${idPrefix}-webhook-url`}
                    value={draft.config?.WEBHOOK_URL || ''}
                    onChange={e => updateCfg('WEBHOOK_URL', e.target.value)}
                    placeholder="https://hooks.example.com/notify"
                    className="font-mono text-xs mp-privacy"
                  />
                </div>
                <div className="sm:col-span-2">
                  <Label htmlFor={`${idPrefix}-webhook-method`}>请求方法</Label>
                  <Select
                    id={`${idPrefix}-webhook-method`}
                    value={draft.config?.WEBHOOK_METHOD || 'POST'}
                    onValueChange={v => updateCfg('WEBHOOK_METHOD', v)}
                    options={[
                      { value: 'POST', label: 'POST (JSON)' },
                      { value: 'GET', label: 'GET' },
                    ]}
                  />
                </div>
                <div className="sm:col-span-2">
                  <Label htmlFor={`${idPrefix}-webhook-headers`}>自定义 Header（可选，每行一条）</Label>
                  <SecretInput
                    id={`${idPrefix}-webhook-headers`}
                    multiline
                    rows={3}
                    value={draft.config?.WEBHOOK_HEADERS || ''}
                    onChange={v => updateCfg('WEBHOOK_HEADERS', v)}
                    placeholder="Authorization: Bearer ..."
                  />
                </div>
              </>
            )}

            {typeKey === 'apppush' && (
              <>
                <div className="sm:col-span-2">
                  <Label htmlFor={`${idPrefix}-push-relay-url`}>中继推送地址</Label>
                  <Input
                    id={`${idPrefix}-push-relay-url`}
                    value={draft.config?.PUSH_RELAY_URL || ''}
                    onChange={e => updateCfg('PUSH_RELAY_URL', e.target.value)}
                    className="font-mono text-xs mp-privacy"
                  />
                </div>
                <div className="sm:col-span-2">
                  <Label htmlFor={`${idPrefix}-push-relay-key`}>推送密钥</Label>
                  <SecretInput
                    id={`${idPrefix}-push-relay-key`}
                    value={draft.config?.PUSH_RELAY_KEY || ''}
                    onChange={v => updateCfg('PUSH_RELAY_KEY', v)}
                  />
                </div>
              </>
            )}
          </div>

          <SettingSwitchTile
            label="启用该通知渠道"
            checked={draft.enabled !== false}
            onCheckedChange={v => setDraft(prev => (prev ? { ...prev, enabled: v } : prev))}
          />
          <p className="text-xs leading-relaxed text-[var(--fg-muted)]">
            「发送测试」仅验证当前原生通知渠道连通性，不触发插件转发（notice.message）；验证插件转发请使用对应插件自带的测试功能。
          </p>
        </DialogBody>
        <DialogFooter className="justify-between">
          <Button
            variant="secondary"
            size="sm"
            loading={testing}
            onClick={async () => {
              setTesting(true)
              try {
                await onTest(buildSanitizedChannel(draft))
              } finally {
                setTesting(false)
              }
            }}
          >
            <Send className="h-3.5 w-3.5" /> 发送测试
          </Button>
          <div className="flex items-center gap-2">
            <Button variant="ghost" size="sm" onClick={() => confirmLeave(() => onOpenChange(false))}>
              取消
            </Button>
            <Button variant="primary" size="sm" loading={saving} onClick={handleSubmit}>
              <Save className="h-3.5 w-3.5" /> 保存渠道
            </Button>
          </div>
        </DialogFooter>
      </DialogContent>
    </Dialog>
    {guardDialog}
    </>
  )
}

// FilterRuleGroupModal 与 CustomRuleModal 已独立迁至 FilterRuleModals.tsx 并由上方统一重导出
// SubscribeCategoryRuleModal 已独立迁至 SubscribeCategoryRuleModal.tsx 并由上方统一重导出

// ==================== 8. 高级设置双栏弹窗（Antigravity IDE 范式 1:1 复刻） ====================

const NETWORK_PRIVATE_RANGE_PRESETS: Array<{ label: string; cidr: string }> = [
  { label: 'Clash / Mihomo IPv4 FakeIP (198.18.0.0/15)', cidr: '198.18.0.0/15' },
  { label: 'Clash / Mihomo IPv6 FakeIP (fc00::/18)', cidr: 'fc00::/18' },
  { label: 'Tailscale / CGNAT (100.64.0.0/10)', cidr: '100.64.0.0/10' },
  { label: '局域网 192.168.0.0/16', cidr: '192.168.0.0/16' },
  { label: '局域网 10.0.0.0/8', cidr: '10.0.0.0/8' },
]

const NO_PROXY_LAN_PRESET = ['localhost', '127.0.0.1', '192.168.0.0/16', '10.0.0.0/8', '.local']

function parseCommaListTokens(raw: unknown): string[] {
  const seen = new Set<string>()
  const out: string[] = []
  const pushToken = (val: string) => {
    const trimmed = val.trim()
    if (!trimmed) return
    const key = trimmed.toLowerCase()
    if (seen.has(key)) return
    seen.add(key)
    out.push(trimmed)
  }
  const collect = (input: unknown) => {
    if (input == null) return
    if (Array.isArray(input)) {
      for (const item of input) {
        collect(item)
      }
      return
    }
    const text = String(input).trim()
    if (!text) return
    // 兼容后端环境变量 / 历史 DB 中以 JSON 数组字符串保存的列表（如 '["198.18.0.0/15"]'）
    if (text.startsWith('[') && text.endsWith(']')) {
      try {
        const parsed = JSON.parse(text)
        if (Array.isArray(parsed)) {
          for (const item of parsed) {
            if (typeof item === 'string' || typeof item === 'number') {
              collect(item)
            }
          }
          return
        }
      } catch {
        // 非合法 JSON 数组时回退普通文本切分，交由下游格式校验精确报错
      }
    }
    for (const part of text.split(/[,;\n\r\t\s]+/)) {
      pushToken(part)
    }
  }
  collect(raw)
  return out
}

function formatListSettingForInput(raw: unknown): string {
  return parseCommaListTokens(raw).join(', ')
}

function appendCommaTokens(current: string, additions: string[]): string {
  const existing = parseCommaListTokens(current)
  const seen = new Set(existing.map(x => x.toLowerCase()))
  for (const item of additions) {
    const trimmed = item.trim()
    if (!trimmed) continue
    const key = trimmed.toLowerCase()
    if (!seen.has(key)) {
      seen.add(key)
      existing.push(trimmed)
    }
  }
  return existing.join(', ')
}

function isValidIPv4Literal(host: string): boolean {
  const parts = host.split('.')
  if (parts.length !== 4) return false
  return parts.every(p => /^\d{1,3}$/.test(p) && Number(p) >= 0 && Number(p) <= 255)
}

function isValidIPv6Literal(host: string): boolean {
  if (!host.includes(':')) return false
  if (!/^[0-9a-fA-F:.]+$/.test(host)) return false
  if (host.split('::').length > 2) return false
  return true
}

function analyzePrivateRangeTokens(raw: string): {
  invalid: string[]
  wildcard: string[]
  loopback: string[]
} {
  const invalid: string[] = []
  const wildcard: string[] = []
  const loopback: string[] = []
  for (const tok of parseCommaListTokens(raw)) {
    const slashIdx = tok.indexOf('/')
    const ipPart = slashIdx >= 0 ? tok.slice(0, slashIdx) : tok
    const prefixPart = slashIdx >= 0 ? tok.slice(slashIdx + 1) : ''
    const isV4 = isValidIPv4Literal(ipPart)
    const isV6 = !isV4 && isValidIPv6Literal(ipPart)
    if (!isV4 && !isV6) {
      invalid.push(tok)
      continue
    }
    if (slashIdx >= 0) {
      if (!/^\d{1,3}$/.test(prefixPart)) {
        invalid.push(tok)
        continue
      }
      const bits = Number(prefixPart)
      const maxBits = isV4 ? 32 : 128
      if (!Number.isInteger(bits) || bits < 0 || bits > maxBits) {
        invalid.push(tok)
        continue
      }
      if (bits === 0) {
        wildcard.push(tok)
        continue
      }
    }
    const lowIP = ipPart.toLowerCase()
    if ((isV4 && lowIP.startsWith('127.')) || lowIP === '::1' || lowIP === '0:0:0:0:0:0:0:1') {
      loopback.push(tok)
    }
  }
  return { invalid, wildcard, loopback }
}

const ADVANCED_NAV_ITEMS: Array<{ id: AdvancedSettingTabId; label: string; desc: string; icon: React.ReactNode }> = [
  { id: 'system', label: '系统', desc: '高阶模式与基础运行选项', icon: <Sliders className="h-4 w-4" /> },
  { id: 'media', label: '媒体', desc: 'TMDB、刮削语言、识别源与三态刮削', icon: <Tv className="h-4 w-4" /> },
  { id: 'network', label: '网络', desc: '全局代理、NO_PROXY 与 SSRF 白名单', icon: <Globe className="h-4 w-4" /> },
  { id: 'data', label: '数据', desc: '历史记录自动清理周期', icon: <Database className="h-4 w-4" /> },
  { id: 'log', label: '日志', desc: '单文件日志滚动上限', icon: <FileText className="h-4 w-4" /> },
  { id: 'lab', label: '实验室', desc: '信息密度与并发整理协程', icon: <FlaskConical className="h-4 w-4" /> },
]

export function AdvancedSettingsModal({
  open,
  initialTab = 'system',
  envData,
  saving,
  onOpenChange,
  onSave,
}: {
  open: boolean
  initialTab?: AdvancedSettingTabId
  envData: Record<string, any>
  saving?: boolean
  onOpenChange: (open: boolean) => void
  onSave: (envPatch: Record<string, any>, scrapingPolicies?: Record<string, ScrapingPolicyValue> | null) => void
}) {
  const idPrefix = useId()
  const density = useUIStore(s => s.density)
  const setDensity = useUIStore(s => s.setDensity)

  const [tab, setTab] = useState<AdvancedSettingTabId>(initialTab)
  const [form, setForm] = useState<Record<string, any>>({})
  const [baselineFormJson, setBaselineFormJson] = useState('')
  const [scraping, setScraping] = useState<Record<string, ScrapingPolicyValue>>({})
  const [baselineScrapingJson, setBaselineScrapingJson] = useState('')

  // 拉取已保存的 ScrapingSwitchs 刮削三态策略，失败必须显式报错并阻断保存，防止以默认值覆盖生产配置
  const scrapingSwitchsQ = useQuery({
    queryKey: ['system', 'setting', 'ScrapingSwitchs'],
    queryFn: async () => {
      const res = await api.get('system/setting/ScrapingSwitchs')
      if (res && typeof res === 'object' && 'success' in res && (res as { success?: unknown }).success === false) {
        const msg =
          'message' in res && typeof (res as { message?: unknown }).message === 'string' && (res as { message: string }).message.trim()
            ? (res as { message: string }).message.trim()
            : '刮削策略加载失败'
        throw new Error(msg)
      }
      const val = unwrapSettingValue(res)
      return val && typeof val === 'object' ? (val as Record<string, unknown>) : null
    },
    enabled: open,
  })

  const scrapingHydrated = scrapingSwitchsQ.isSuccess && !scrapingSwitchsQ.isError
  const scrapingBlocked = scrapingSwitchsQ.isPending || scrapingSwitchsQ.isError || !scrapingHydrated
  const scrapingLoadError = scrapingSwitchsQ.isError
    ? scrapingSwitchsQ.error instanceof Error && scrapingSwitchsQ.error.message
      ? scrapingSwitchsQ.error.message
      : '刮削策略加载失败'
    : ''

  useEffect(() => {
    if (open) {
      setTab(initialTab)
      const e = envData || {}
      const nextForm = {
        ADVANCED_MODE: Boolean(e.ADVANCED_MODE),
        DB_WAL_ENABLE: e.DB_WAL_ENABLE !== false,
        RECOGNIZE_SOURCE: e.RECOGNIZE_SOURCE || 'themoviedb',
        TMDB_API_DOMAIN: e.TMDB_API_DOMAIN || 'api.themoviedb.org',
        TMDB_IMAGE_DOMAIN: e.TMDB_IMAGE_DOMAIN || 'image.tmdb.org',
        TMDB_API_KEY: e.TMDB_API_KEY || '',
        TMDB_LOCALE: e.TMDB_LOCALE || 'zh-CN',
        PROXY_HOST: e.PROXY_HOST || '',
        NO_PROXY: formatListSettingForInput(e.NO_PROXY),
        GITHUB_PROXY: e.GITHUB_PROXY || '',
        IMAGE_PROXY_ALLOWED_PRIVATE_RANGES: formatListSettingForInput(e.IMAGE_PROXY_ALLOWED_PRIVATE_RANGES),
        SECURITY_IMAGE_DOMAINS: formatListSettingForInput(e.SECURITY_IMAGE_DOMAINS),
        DATA_CLEANUP_ENABLE: Boolean(e.DATA_CLEANUP_ENABLE),
        DATA_CLEANUP_MESSAGE_DAYS: Number(e.DATA_CLEANUP_MESSAGE_DAYS || 90),
        DATA_CLEANUP_DOWNLOAD_HISTORY_DAYS: Number(e.DATA_CLEANUP_DOWNLOAD_HISTORY_DAYS || 180),
        DATA_CLEANUP_TRANSFER_HISTORY_DAYS: Number(e.DATA_CLEANUP_TRANSFER_HISTORY_DAYS || 1095),
        LOG_MAX_FILE_SIZE: Number(e.LOG_MAX_FILE_SIZE || 10),
        TRANSFER_THREADS: Number(e.TRANSFER_THREADS || 2),
      }
      setForm(nextForm)
      setBaselineFormJson(JSON.stringify(nextForm))
    }
  }, [open, initialTab, envData])

  useEffect(() => {
    if (!open) {
      setScraping({})
      setBaselineScrapingJson('')
      return
    }
    if (!scrapingHydrated) {
      setScraping({})
      setBaselineScrapingJson('')
      return
    }
    const saved = scrapingSwitchsQ.data || {}
    const merged: Record<string, ScrapingPolicyValue> = {}
    for (const sec of SCRAPING_SECTIONS) {
      for (const it of sec.items) {
        const rawVal = saved[it.key]
        merged[it.key] =
          rawVal === 'skip' || rawVal === 'missingOnly' || rawVal === 'overwrite' ? rawVal : 'missingOnly'
      }
    }
    setScraping(merged)
    setBaselineScrapingJson(JSON.stringify(merged))
  }, [open, scrapingHydrated, scrapingSwitchsQ.data])

  const isDirty = Boolean(
    open &&
      ((baselineFormJson && JSON.stringify(form) !== baselineFormJson) ||
        (baselineScrapingJson && JSON.stringify(scraping) !== baselineScrapingJson)),
  )
  const { confirmLeave, guardDialog } = useUnsavedGuard(isDirty)

  const setField = (k: string, v: any) => setForm(prev => ({ ...prev, [k]: v }))
  const activeMeta = ADVANCED_NAV_ITEMS.find(i => i.id === tab) || ADVANCED_NAV_ITEMS[0]
  const privateRangeCheck = analyzePrivateRangeTokens(String(form.IMAGE_PROXY_ALLOWED_PRIVATE_RANGES || ''))
  const privateRangeBlocked = privateRangeCheck.invalid.length > 0 || privateRangeCheck.wildcard.length > 0
  const networkValidationError = privateRangeCheck.wildcard.length > 0
    ? `SSRF 放行网段禁止全通网段：${privateRangeCheck.wildcard.join(', ')}`
    : privateRangeCheck.invalid.length > 0
      ? `SSRF 放行网段格式无效：${privateRangeCheck.invalid.join(', ')}`
      : ''

  return (
    <>
    <Dialog open={open} onOpenChange={next => (next ? onOpenChange(true) : confirmLeave(() => onOpenChange(false)))}>
      <DialogContent size="xl" className="max-w-[58rem] h-[min(82vh,660px)] p-0 overflow-hidden">
        <div className="flex flex-col md:flex-row h-full min-h-0">
          {/* 左侧 176px 导航栏（移动端切为顶部横向分段条） */}
          <aside className="md:w-[176px] shrink-0 bg-[var(--surface-recessed)] border-b md:border-b-0 md:border-r border-[var(--mp-hairline)] flex flex-col">
            <div className="px-4 py-3.5 border-b border-[var(--mp-hairline)] hidden md:flex items-center gap-2">
              <Cpu className="h-4 w-4 text-[var(--accent-text)]" />
              <span className="text-sm font-semibold text-[var(--fg-primary)]">高级设置</span>
            </div>
            <nav className="p-2 max-md:pr-12 flex md:flex-col gap-1 overflow-x-auto mp-no-scrollbar">
              {ADVANCED_NAV_ITEMS.map(item => {
                const active = item.id === tab
                const hasTabError = item.id === 'network' && privateRangeBlocked
                return (
                  <button
                    key={item.id}
                    type="button"
                    onClick={() => setTab(item.id)}
                    title={hasTabError ? networkValidationError : undefined}
                    className={cn(
                      'flex items-center gap-2 px-3 py-2 rounded-lg text-[13px] whitespace-nowrap transition-colors cursor-pointer text-left',
                      active
                        ? 'bg-[var(--mp-nav-pill-active-bg)] text-[var(--fg-primary)] font-semibold border border-[var(--mp-nav-pill-active-border)]'
                        : 'text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] border border-transparent',
                    )}
                  >
                    <span className={active ? 'text-[var(--accent-text)]' : 'text-[var(--fg-muted)]'}>{item.icon}</span>
                    <span className="flex-1 truncate">{item.label}</span>
                    {hasTabError && (
                      <span
                        aria-label={`${item.label}分页存在配置错误`}
                        className="h-2 w-2 rounded-full bg-[var(--status-err)] shrink-0"
                      />
                    )}
                  </button>
                )
              })}
            </nav>
          </aside>

          {/* 右侧固定头 + 滚动表单 + 固定底栏 */}
          <div className="flex-1 flex flex-col min-w-0 min-h-0">
            <div className="px-5 py-3.5 pr-12 border-b border-[var(--mp-hairline)] shrink-0">
              <DialogTitle>{activeMeta.label}参数</DialogTitle>
              <DialogDescription>{activeMeta.desc}</DialogDescription>
            </div>

            <div key={`adv-setting-tab-${tab}`} className="flex-1 overflow-y-auto px-5 py-4 space-y-4 mp-anim-tab-in">
              {scrapingSwitchsQ.isError && (
                <InlineNote tone="err" role="alert">
                  <div className="flex items-center justify-between gap-2 flex-wrap">
                    <span>
                      刮削策略加载失败（{scrapingLoadError}），为防以默认值覆盖生产配置已暂停保存，请重试加载。
                    </span>
                    <Button
                      type="button"
                      size="xs"
                      variant="secondary"
                      loading={scrapingSwitchsQ.isFetching}
                      onClick={() => void scrapingSwitchsQ.refetch()}
                    >
                      {!scrapingSwitchsQ.isFetching && <RefreshCw className="h-3 w-3" />}
                      重试加载
                    </Button>
                  </div>
                </InlineNote>
              )}

              {tab === 'system' && (
                <>
                  <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                    <SettingSwitchTile
                      label="高阶专业模式"
                      checked={Boolean(form.ADVANCED_MODE)}
                      onCheckedChange={v => setField('ADVANCED_MODE', v)}
                    />
                  </div>
                </>
              )}

              {tab === 'media' && (
                <>
                  <div className="mp-well p-4 grid grid-cols-1 sm:grid-cols-2 gap-4">
                    <div>
                      <Label htmlFor={`${idPrefix}-recognize-source`}>主识别数据源</Label>
                      <Select
                        id={`${idPrefix}-recognize-source`}
                        value={form.RECOGNIZE_SOURCE || 'themoviedb'}
                        onValueChange={v => setField('RECOGNIZE_SOURCE', v)}
                        options={[
                          { value: 'themoviedb', label: 'TheMovieDb' },
                          { value: 'douban', label: '豆瓣' },
                        ]}
                      />
                    </div>
                    <div>
                      <Label htmlFor={`${idPrefix}-tmdb-locale`}>刮削语言</Label>
                      <Select
                        id={`${idPrefix}-tmdb-locale`}
                        value={form.TMDB_LOCALE || 'zh-CN'}
                        onValueChange={v => setField('TMDB_LOCALE', v)}
                        options={[
                          { value: 'zh-CN', label: '简体中文 (zh-CN)' },
                          { value: 'zh-TW', label: '繁体中文 (zh-TW)' },
                          { value: 'en-US', label: 'English (en-US)' },
                        ]}
                      />
                    </div>
                    <div>
                      <Label htmlFor={`${idPrefix}-tmdb-api-domain`}>TMDB API 域名</Label>
                      <Input
                        id={`${idPrefix}-tmdb-api-domain`}
                        value={form.TMDB_API_DOMAIN || ''}
                        onChange={e => setField('TMDB_API_DOMAIN', e.target.value)}
                        className="font-mono text-xs"
                      />
                    </div>
                    <div>
                      <Label htmlFor={`${idPrefix}-tmdb-image-domain`}>TMDB 图片域名</Label>
                      <Input
                        id={`${idPrefix}-tmdb-image-domain`}
                        value={form.TMDB_IMAGE_DOMAIN || ''}
                        onChange={e => setField('TMDB_IMAGE_DOMAIN', e.target.value)}
                        className="font-mono text-xs"
                      />
                    </div>
                    <div className="sm:col-span-2">
                      <Label htmlFor={`${idPrefix}-tmdb-api-key`}>TMDB API Key（可选覆写）</Label>
                      <SecretInput
                        id={`${idPrefix}-tmdb-api-key`}
                        value={form.TMDB_API_KEY || ''}
                        onChange={v => setField('TMDB_API_KEY', v)}
                      />
                    </div>
                  </div>

                  {/* 刮削三态策略（跳过 / 仅缺失 / 覆盖） */}
                  {scrapingSwitchsQ.isPending && !scrapingSwitchsQ.isError && (
                    <div className="text-xs text-[var(--fg-muted)]">正在加载刮削策略配置…</div>
                  )}
                  <div className={cn('space-y-3', scrapingBlocked && 'opacity-50 pointer-events-none')}>
                    {SCRAPING_SECTIONS.map(sec => (
                      <div key={sec.section} className="mp-well p-4 space-y-3">
                        <div className="text-xs font-semibold text-[var(--fg-primary)]">{sec.label}策略</div>
                        <div className="grid grid-cols-1 sm:grid-cols-2 gap-2">
                          {sec.items.map(it => (
                            <div key={it.key} className="flex items-center justify-between gap-2 px-2.5 py-1.5 rounded-lg bg-[var(--bg-surface)]/70">
                              <span className="text-xs text-[var(--fg-secondary)]">{it.label}</span>
                              <SegmentedControl
                                size="sm"
                                ariaLabel={`${it.label}刮削策略`}
                                value={scraping[it.key] || 'missingOnly'}
                                onValueChange={v => {
                                  if (scrapingBlocked) return
                                  setScraping(prev => ({ ...prev, [it.key]: v }))
                                }}
                                options={[
                                  { value: 'skip' as const, label: '跳过' },
                                  { value: 'missingOnly' as const, label: '仅缺失' },
                                  { value: 'overwrite' as const, label: '覆盖' },
                                ]}
                              />
                            </div>
                          ))}
                        </div>
                      </div>
                    ))}
                  </div>
                </>
              )}

              {tab === 'network' && (
                <div className="space-y-4">
                  <div className="mp-well p-4 space-y-4">
                    <div className="flex items-center gap-2 border-b border-[var(--mp-hairline)] pb-2.5">
                      <Globe className="h-4 w-4 text-[var(--accent-primary)] shrink-0" />
                      <div>
                        <div className="text-[13px] font-semibold text-[var(--fg-primary)]">出站代理与路由</div>
                        <div className="text-xs text-[var(--fg-muted)]">
                          配置全局代理后，插件下载、图片代理、Telegram、刮削与站点请求统一由代理端解析域名，可规避本地 DNS 污染与 ::1 拦截。
                        </div>
                      </div>
                    </div>

                    <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
                      <div className="sm:col-span-2">
                        <Label htmlFor={`${idPrefix}-proxy-host`} className="flex items-center gap-1.5">
                          <span>全局网络代理</span>
                          <span className="font-mono text-xs text-[var(--fg-muted)] font-normal">PROXY_HOST</span>
                        </Label>
                        <Input
                          id={`${idPrefix}-proxy-host`}
                          value={form.PROXY_HOST || ''}
                          onChange={e => setField('PROXY_HOST', e.target.value)}
                          placeholder="http://127.0.0.1:7890 或 socks5h://127.0.0.1:1080"
                          className="font-mono text-xs mp-privacy"
                        />
                      </div>

                      <div className="sm:col-span-2 space-y-1.5">
                        <div className="flex flex-wrap items-center justify-between gap-2">
                          <Label htmlFor={`${idPrefix}-no-proxy`} className="mb-0">
                            代理跳过列表（NO_PROXY，逗号分隔域名后缀 / 主机名 / CIDR）
                          </Label>
                          <button
                            type="button"
                            onClick={() => setField('NO_PROXY', appendCommaTokens(String(form.NO_PROXY || ''), NO_PROXY_LAN_PRESET))}
                            className="inline-flex items-center gap-1 rounded-md border border-[var(--border-subtle)] bg-[var(--surface-base)] px-2 py-0.5 text-xs text-[var(--fg-secondary)] hover:text-[var(--fg-primary)] hover:border-[var(--border-default)] transition-colors cursor-pointer"
                          >
                            <Plus className="h-3 w-3" /> 填入局域网常用
                          </button>
                        </div>
                        <Input
                          id={`${idPrefix}-no-proxy`}
                          value={form.NO_PROXY || ''}
                          onChange={e => setField('NO_PROXY', e.target.value)}
                          placeholder="localhost, 127.0.0.1, 192.168.0.0/16, .local"
                          className="font-mono text-xs"
                        />
                      </div>

                      <div className="sm:col-span-2">
                        <Label htmlFor={`${idPrefix}-github-proxy`}>
                          GitHub 加速前缀（留空不启用；插件页未单独配置时自动沿用）
                        </Label>
                        <Input
                          id={`${idPrefix}-github-proxy`}
                          value={form.GITHUB_PROXY || ''}
                          onChange={e => setField('GITHUB_PROXY', e.target.value)}
                          placeholder="https://ghproxy.net/"
                          className="font-mono text-xs"
                        />
                      </div>
                    </div>
                  </div>

                  <div className="mp-well p-4 space-y-4">
                    <div className="flex items-center gap-2 border-b border-[var(--mp-hairline)] pb-2.5">
                      <Shield className="h-4 w-4 text-[var(--tone-emerald)] shrink-0" />
                      <div>
                        <div className="text-[13px] font-semibold text-[var(--fg-primary)]">SSRF 安全策略与白名单</div>
                        <div className="text-xs text-[var(--fg-muted)]">
                          透明代理 / 旁路由 FakeIP 或内网自建服务可在此按 CIDR 精确放行，保存后全站即时热生效并刷新图片缓存。
                        </div>
                      </div>
                    </div>

                    <div className="space-y-2">
                      <Label htmlFor={`${idPrefix}-allowed-private-ranges`}>
                        SSRF 内网 / FakeIP 放行网段（IMAGE_PROXY_ALLOWED_PRIVATE_RANGES，逗号分隔 CIDR）
                      </Label>
                      <Input
                        id={`${idPrefix}-allowed-private-ranges`}
                        value={form.IMAGE_PROXY_ALLOWED_PRIVATE_RANGES || ''}
                        onChange={e => setField('IMAGE_PROXY_ALLOWED_PRIVATE_RANGES', e.target.value)}
                        placeholder="198.18.0.0/15, 100.64.0.0/10"
                        className="font-mono text-xs"
                      />
                      <div className="flex flex-wrap gap-1.5 pt-0.5">
                        {NETWORK_PRIVATE_RANGE_PRESETS.map(preset => (
                          <button
                            key={preset.cidr}
                            type="button"
                            onClick={() =>
                              setField(
                                'IMAGE_PROXY_ALLOWED_PRIVATE_RANGES',
                                appendCommaTokens(String(form.IMAGE_PROXY_ALLOWED_PRIVATE_RANGES || ''), [preset.cidr]),
                              )
                            }
                            className="inline-flex items-center gap-1 rounded-md border border-[var(--border-subtle)] bg-[var(--surface-base)] px-2 py-1 text-xs text-[var(--fg-secondary)] hover:text-[var(--fg-primary)] hover:border-[var(--border-default)] transition-colors cursor-pointer"
                          >
                            <Plus className="h-3 w-3 shrink-0" />
                            <span>{preset.label}</span>
                          </button>
                        ))}
                      </div>

                      {privateRangeCheck.wildcard.length > 0 && (
                        <InlineNote tone="err">
                          禁止配置全通网段（{privateRangeCheck.wildcard.join(', ')}），以免 SSRF 防护完全失效。
                        </InlineNote>
                      )}
                      {privateRangeCheck.invalid.length > 0 && (
                        <InlineNote tone="err">
                          包含无效的 IP 或 CIDR 格式：{privateRangeCheck.invalid.join(', ')}（示例：198.18.0.0/15）。
                        </InlineNote>
                      )}
                      {privateRangeCheck.loopback.length > 0 && (
                        <InlineNote tone="warn">
                          <span className="inline-flex items-center gap-1">
                            <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
                            <span>
                              检测到本机回环地址（{privateRangeCheck.loopback.join(', ')}）：不建议放行回环以免扩大 SSRF 风险；若因本地 DNS 返回 ::1 导致下载被拦，请优先配置上方全局代理或修正上游 DNS。
                            </span>
                          </span>
                        </InlineNote>
                      )}
                    </div>

                    <div>
                      <Label htmlFor={`${idPrefix}-security-image-domains`}>
                        安全图片白名单域名（SECURITY_IMAGE_DOMAINS，逗号分隔，留空不限域名）
                      </Label>
                      <Input
                        id={`${idPrefix}-security-image-domains`}
                        value={form.SECURITY_IMAGE_DOMAINS || ''}
                        onChange={e => setField('SECURITY_IMAGE_DOMAINS', e.target.value)}
                        placeholder="image.tmdb.org, img1.doubanio.com"
                        className="font-mono text-xs"
                      />
                    </div>
                  </div>
                </div>
              )}

              {tab === 'data' && (
                <div className="space-y-4">
                  <SettingSwitchTile
                    label="启用定时数据自动清理"
                    checked={Boolean(form.DATA_CLEANUP_ENABLE)}
                    onCheckedChange={v => setField('DATA_CLEANUP_ENABLE', v)}
                  />
                  <div className="mp-well p-4 grid grid-cols-1 sm:grid-cols-3 gap-4">
                    <div>
                      <Label htmlFor={`${idPrefix}-cleanup-msg-days`}>消息记录保留</Label>
                      <NumberInput
                        id={`${idPrefix}-cleanup-msg-days`}
                        min={1}
                        unit="天"
                        value={form.DATA_CLEANUP_MESSAGE_DAYS ?? 90}
                        onValueChange={v => setField('DATA_CLEANUP_MESSAGE_DAYS', v)}
                      />
                    </div>
                    <div>
                      <Label htmlFor={`${idPrefix}-cleanup-dl-days`}>下载历史保留</Label>
                      <NumberInput
                        id={`${idPrefix}-cleanup-dl-days`}
                        min={1}
                        unit="天"
                        value={form.DATA_CLEANUP_DOWNLOAD_HISTORY_DAYS ?? 180}
                        onValueChange={v => setField('DATA_CLEANUP_DOWNLOAD_HISTORY_DAYS', v)}
                      />
                    </div>
                    <div>
                      <Label htmlFor={`${idPrefix}-cleanup-tf-days`}>整理历史保留</Label>
                      <NumberInput
                        id={`${idPrefix}-cleanup-tf-days`}
                        min={1}
                        unit="天"
                        value={form.DATA_CLEANUP_TRANSFER_HISTORY_DAYS ?? 1095}
                        onValueChange={v => setField('DATA_CLEANUP_TRANSFER_HISTORY_DAYS', v)}
                      />
                    </div>
                  </div>
                </div>
              )}

              {tab === 'log' && (
                <div className="space-y-4">
                  <div className="mp-well p-4 grid grid-cols-1 sm:grid-cols-2 gap-4">
                    <div>
                      <Label htmlFor={`${idPrefix}-log-max-size`}>单文件滚动上限</Label>
                      <NumberInput
                        id={`${idPrefix}-log-max-size`}
                        min={1}
                        max={200}
                        unit="MB"
                        value={form.LOG_MAX_FILE_SIZE ?? 10}
                        onValueChange={v => setField('LOG_MAX_FILE_SIZE', v)}
                      />
                    </div>
                  </div>
                </div>
              )}

              {tab === 'lab' && (
                <div className="space-y-4">
                  <div className="mp-switch-card flex items-center justify-between gap-3 px-3.5 py-2.5">
                    <span className="text-[13px] font-medium text-[var(--fg-primary)]">信息密度</span>
                    <SegmentedControl
                      size="sm"
                      ariaLabel="界面信息密度"
                      value={density}
                      onValueChange={setDensity}
                      options={[
                        { value: 'default' as const, label: '标准' },
                        { value: 'compact' as const, label: '紧凑' },
                      ]}
                    />
                  </div>

                  <div className="mp-well p-4 grid grid-cols-1 sm:grid-cols-2 gap-4 items-end">
                    <div>
                      <Label htmlFor={`${idPrefix}-transfer-threads`}>并发整理协程数</Label>
                      <NumberInput
                        id={`${idPrefix}-transfer-threads`}
                        min={1}
                        max={16}
                        value={form.TRANSFER_THREADS ?? 2}
                        onValueChange={v => setField('TRANSFER_THREADS', v)}
                      />
                    </div>
                  </div>
                </div>
              )}
            </div>

            <div className="px-5 py-3 border-t border-[var(--mp-hairline)] flex items-center justify-between gap-3 shrink-0">
              <div className="min-w-0 flex-1">
                {privateRangeBlocked && (
                  tab !== 'network' ? (
                    <button
                      type="button"
                      onClick={() => setTab('network')}
                      className="inline-flex items-center gap-1.5 text-xs text-[var(--status-err)] hover:underline cursor-pointer text-left"
                    >
                      <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
                      <span className="truncate">「网络」分页存在格式错误，点击前往修正</span>
                    </button>
                  ) : (
                    <div role="alert" className="inline-flex items-center gap-1.5 text-xs text-[var(--status-err)]">
                      <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
                      <span className="truncate">{networkValidationError}</span>
                    </div>
                  )
                )}
              </div>
              <div className="flex items-center justify-end gap-2 shrink-0">
                <Button variant="ghost" size="sm" onClick={() => confirmLeave(() => onOpenChange(false))}>
                  <X className="h-3.5 w-3.5" /> 取消
                </Button>
                <Button
                  variant="primary"
                  size="sm"
                  loading={saving}
                  disabled={Boolean(saving) || scrapingBlocked || privateRangeBlocked}
                  onClick={() => {
                    if (scrapingBlocked || privateRangeBlocked) return
                    const envPayload = {
                      ...form,
                      NO_PROXY: parseCommaListTokens(String(form.NO_PROXY || '')).join(','),
                      IMAGE_PROXY_ALLOWED_PRIVATE_RANGES: parseCommaListTokens(
                        String(form.IMAGE_PROXY_ALLOWED_PRIVATE_RANGES || ''),
                      ),
                      SECURITY_IMAGE_DOMAINS: parseCommaListTokens(String(form.SECURITY_IMAGE_DOMAINS || '')),
                    }
                    onSave(envPayload, scraping)
                  }}
                >
                  <Save className="h-3.5 w-3.5" /> 保存并热生效
                </Button>
              </div>
            </div>
          </div>
        </div>
      </DialogContent>
    </Dialog>
    {guardDialog}
    </>
  )
}

// ==================== 9. 工具弹窗（二级分类 / Filter PK / NeoLex 沙盒） ====================

export function CategoryYamlModal({ open, onOpenChange }: { open: boolean; onOpenChange: (open: boolean) => void }) {
  const [yamlDirty, setYamlDirty] = useState(false)
  const { confirmLeave, guardDialog } = useUnsavedGuard(open && yamlDirty)

  return (
    <>
    <Dialog open={open} onOpenChange={next => (next ? onOpenChange(true) : confirmLeave(() => onOpenChange(false)))}>
      <DialogContent size="xl">
        <DialogHeader>
          <DialogTitle>二级分类策略</DialogTitle>
          <DialogDescription>内置于数据库并实时热生效，支持多级 `/` 目录路径、可视化条件编排及 V2 YAML 导入导出</DialogDescription>
        </DialogHeader>
        <DialogBody>
          <CategoryYamlEditor onDirtyChange={setYamlDirty} />
        </DialogBody>
      </DialogContent>
    </Dialog>
    {guardDialog}
    </>
  )
}

export function FilterPkModal({
  open,
  ruleGroups,
  onOpenChange,
}: {
  open: boolean
  ruleGroups?: string[]
  onOpenChange: (open: boolean) => void
}) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="lg">
        <DialogHeader>
          <DialogTitle>规则对比模拟器（Filter PK）</DialogTitle>
        </DialogHeader>
        <DialogBody>
          <FilterPkSimulator ruleGroups={ruleGroups} />
        </DialogBody>
      </DialogContent>
    </Dialog>
  )
}

export function NeoLexSandboxModal({ open, onOpenChange }: { open: boolean; onOpenChange: (open: boolean) => void }) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="lg">
        <DialogHeader>
          <DialogTitle>词法识别对比沙盒（NeoLex v2）</DialogTitle>
        </DialogHeader>
        <DialogBody>
          <NeoLexSandbox />
        </DialogBody>
      </DialogContent>
    </Dialog>
  )
}

// ==================== 10. 过滤规则组分享码（Base64 / JSON）导入与导出弹窗 ====================

export function encodeRuleShareBase64(payload: unknown): string {
  const json = JSON.stringify(payload)
  const bytes = new TextEncoder().encode(json)
  let binary = ''
  for (let i = 0; i < bytes.length; i += 1) {
    binary += String.fromCharCode(bytes[i])
  }
  return btoa(binary)
}

export function decodeRuleSharePayload(raw: string): {
  profiles: StructuredFilterProfile[]
  customRules: CustomFilterRule[]
  error?: string
} {
  const trimmed = raw.trim()
  if (!trimmed) return { profiles: [], customRules: [], error: '请输入分享码或 JSON 内容' }

  const tryParseJson = (text: string): unknown => {
    return JSON.parse(text)
  }

  let parsed: unknown = null
  try {
    parsed = tryParseJson(trimmed)
  } catch {
    // 按 Base64（兼容带 MP-RULE: 前缀或 URL-safe 字符）解码
    try {
      const cleaned = trimmed
        .replace(/^mp[-_]?rule:/i, '')
        .replace(/\s+/g, '')
        .replace(/-/g, '+')
        .replace(/_/g, '/')
      const padded = cleaned + '='.repeat((4 - (cleaned.length % 4)) % 4)
      const binary = atob(padded)
      const bytes = new Uint8Array(binary.length)
      for (let i = 0; i < binary.length; i += 1) {
        bytes[i] = binary.charCodeAt(i)
      }
      const decoded = new TextDecoder('utf-8').decode(bytes)
      parsed = tryParseJson(decoded)
    } catch {
      return { profiles: [], customRules: [], error: '无法解析分享码，请确认内容为有效的 Base64 分享码或 JSON' }
    }
  }

  const profiles: StructuredFilterProfile[] = []
  const customRules: CustomFilterRule[] = []

  const absorbItem = (entry: unknown) => {
    if (!entry || typeof entry !== 'object') return
    const rec = entry as Record<string, unknown>
    if (
      typeof rec.name === 'string' &&
      rec.name.trim() &&
      (rec.l1 !== undefined || Array.isArray(rec.l2_tiers) || Array.isArray(rec.l3_weights))
    ) {
      profiles.push({
        name: rec.name.trim(),
        description: typeof rec.description === 'string' ? rec.description : '',
        enabled: rec.enabled !== false,
        media_type: typeof rec.media_type === 'string' ? rec.media_type : '',
        category: typeof rec.category === 'string' ? rec.category : '',
        l1: rec.l1 && typeof rec.l1 === 'object' ? (rec.l1 as StructuredFilterProfile['l1']) : {},
        l2_tiers: Array.isArray(rec.l2_tiers) ? (rec.l2_tiers as L2QualityTier[]) : [],
        l3_weights: Array.isArray(rec.l3_weights) ? (rec.l3_weights as L3WeightRule[]) : [],
        upgrade_min_delta: Number.isFinite(Number(rec.upgrade_min_delta)) ? Number(rec.upgrade_min_delta) : 25,
      })
      return
    }
    if (typeof rec.id === 'string' && rec.id.trim() && typeof rec.name === 'string' && rec.name.trim()) {
      customRules.push({
        id: rec.id.trim(),
        name: rec.name.trim(),
        include: typeof rec.include === 'string' ? rec.include : '',
        exclude: typeof rec.exclude === 'string' ? rec.exclude : '',
        size_range: typeof rec.size_range === 'string' ? rec.size_range : '',
        seeders: typeof rec.seeders === 'string' ? rec.seeders : '',
        publish_time: typeof rec.publish_time === 'string' ? rec.publish_time : '',
        description: typeof rec.description === 'string' ? rec.description : '',
      })
    }
  }

  if (Array.isArray(parsed)) {
    parsed.forEach(absorbItem)
  } else if (parsed && typeof parsed === 'object') {
    const obj = parsed as Record<string, unknown>
    if (Array.isArray(obj.profiles)) obj.profiles.forEach(absorbItem)
    if (Array.isArray(obj.rule_groups)) obj.rule_groups.forEach(absorbItem)
    if (Array.isArray(obj.custom_rules)) obj.custom_rules.forEach(absorbItem)
    if (Array.isArray(obj.rules)) obj.rules.forEach(absorbItem)
    if (profiles.length === 0 && customRules.length === 0) {
      absorbItem(obj)
    }
  }

  if (profiles.length === 0 && customRules.length === 0) {
    return { profiles: [], customRules: [], error: '未在内容中识别到有效的过滤规则组或自定义规则' }
  }
  return { profiles, customRules }
}

export function RuleShareModal({
  open,
  mode,
  profiles,
  customRules,
  saving = false,
  onOpenChange,
  onImport,
}: {
  open: boolean
  mode: 'export' | 'import'
  profiles: StructuredFilterProfile[]
  customRules: CustomFilterRule[]
  saving?: boolean
  onOpenChange: (open: boolean) => void
  onImport: (imported: { profiles: StructuredFilterProfile[]; customRules: CustomFilterRule[] }) => void
}) {
  const [activeMode, setActiveMode] = useState<'export' | 'import'>(mode)
  const [exportFormat, setExportFormat] = useState<'base64' | 'json'>('base64')
  const [includeCustomRules, setIncludeCustomRules] = useState(true)
  const [inputText, setInputText] = useState('')

  useEffect(() => {
    if (open) {
      setActiveMode(mode)
      setInputText('')
    }
  }, [open, mode])

  const exportPayload = includeCustomRules
    ? {
        version: 'mp-neo-rules-v1',
        profiles,
        custom_rules: customRules,
      }
    : {
        version: 'mp-neo-rules-v1',
        profiles,
      }

  const exportText =
    exportFormat === 'base64'
      ? `MP-RULE:${encodeRuleShareBase64(exportPayload)}`
      : JSON.stringify(exportPayload, null, 2)

  const parsedImport = inputText.trim() ? decodeRuleSharePayload(inputText) : null
  const isDirty = open && activeMode === 'import' && inputText.trim().length > 0
  const { confirmLeave, guardDialog } = useUnsavedGuard(isDirty)

  return (
    <>
    <Dialog open={open} onOpenChange={next => (next ? onOpenChange(true) : confirmLeave(() => onOpenChange(false)))}>
      <DialogContent size="lg">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <Share2 className="h-4 w-4 text-[var(--accent-text)]" />
            过滤规则分享码（导入 / 导出）
          </DialogTitle>
          <DialogDescription>支持 Base64 分享码与 JSON 导入导出</DialogDescription>
        </DialogHeader>

        <DialogBody className="space-y-4">
          <div className="flex items-center justify-between gap-2 flex-wrap">
            <SegmentedControl
              size="sm"
              roleMode="tab"
              ariaLabel="分享码模式"
              value={activeMode}
              onValueChange={setActiveMode}
              options={[
                { value: 'export' as const, label: '导出分享码' },
                { value: 'import' as const, label: '导入分享码' },
              ]}
            />

            {activeMode === 'export' && (
              <div className="flex items-center gap-2">
                <button
                  type="button"
                  onClick={() => setExportFormat(f => (f === 'base64' ? 'json' : 'base64'))}
                  className="text-xs px-2.5 h-7 rounded-md border border-[var(--border-hairline)] bg-[var(--surface-recessed)] text-[var(--fg-secondary)] hover:text-[var(--fg-primary)] cursor-pointer"
                >
                  当前格式：{exportFormat === 'base64' ? 'Base64 分享码' : 'JSON 原文'}（点此切换）
                </button>
                {customRules.length > 0 && (
                  <label className="inline-flex items-center gap-1.5 text-xs text-[var(--fg-secondary)] cursor-pointer select-none">
                    <Checkbox
                      checked={includeCustomRules}
                      onCheckedChange={checked => setIncludeCustomRules(Boolean(checked))}
                    />
                    <span>附带旧自定义规则 ({customRules.length})</span>
                  </label>
                )}
              </div>
            )}
          </div>

          {activeMode === 'export' ? (
            <div className="space-y-3">
              <div className="text-xs text-[var(--fg-muted)]">
                将导出 <span className="font-semibold text-[var(--fg-primary)]">{profiles.length}</span> 个三层过滤规则组（L1-L3）
                {includeCustomRules && customRules.length > 0 ? ` 与 ${customRules.length} 条自定义规则` : ''}。
              </div>
              <Textarea
                aria-label="导出的过滤规则分享码或 JSON"
                rows={10}
                readOnly
                value={exportText}
                className="font-mono text-xs break-all"
              />
            </div>
          ) : (
            <div className="space-y-3">
              <Label htmlFor="rule-share-import-text">粘贴 Base64 分享码（支持 MP-RULE:... 前缀）或原始 JSON</Label>
              <Textarea
                id="rule-share-import-text"
                rows={10}
                value={inputText}
                onChange={e => setInputText(e.target.value)}
                placeholder="粘贴 MP-RULE:eyJ... 分享码或 JSON 文本..."
                className="font-mono text-xs"
              />
              {parsedImport?.error ? (
                <div className="text-xs text-[var(--status-err)]">{parsedImport.error}</div>
              ) : parsedImport ? (
                <div className="mp-well px-3 py-2 text-xs text-[var(--fg-secondary)] flex items-center gap-2 flex-wrap">
                  <span>解析成功：</span>
                  {parsedImport.profiles.length > 0 && (
                    <Badge tone="accent">{parsedImport.profiles.length} 个三层过滤规则组（L1-L3）</Badge>
                  )}
                  {parsedImport.customRules.length > 0 && (
                    <Badge tone="ok">{parsedImport.customRules.length} 条自定义规则</Badge>
                  )}
                  <span className="mp-text-ui text-[var(--fg-muted)]">（同名规则组/同 ID 规则将覆盖更新，其余追加）</span>
                </div>
              ) : null}
            </div>
          )}
        </DialogBody>

        <DialogFooter>
          <Button variant="ghost" size="sm" onClick={() => confirmLeave(() => onOpenChange(false))}>
            关闭
          </Button>
          {activeMode === 'export' ? (
            <>
              <Button
                variant="secondary"
                size="sm"
                onClick={() => {
                  const blob = new Blob([exportText], { type: 'text/plain;charset=utf-8' })
                  const url = URL.createObjectURL(blob)
                  const a = document.createElement('a')
                  a.href = url
                  a.download = exportFormat === 'base64' ? 'moviepilot-rules-share.txt' : 'moviepilot-rules.json'
                  a.click()
                  URL.revokeObjectURL(url)
                  toast.success('已导出规则文件')
                }}
              >
                <Download className="h-3.5 w-3.5" />
                下载文件
              </Button>
              <Button
                variant="primary"
                size="sm"
                onClick={async () => {
                  const ok = await copyTextToClipboard(exportText)
                  if (ok) {
                    toast.success(exportFormat === 'base64' ? 'Base64 分享码已复制' : '规则 JSON 已复制')
                  } else {
                    toast.error('复制失败，请手动选中复制或下载文件')
                  }
                }}
              >
                <Copy className="h-3.5 w-3.5" />
                复制{exportFormat === 'base64' ? '分享码' : ' JSON'}
              </Button>
            </>
          ) : (
            <Button
              variant="primary"
              size="sm"
              loading={saving}
              disabled={!parsedImport || Boolean(parsedImport.error)}
              onClick={() => {
                if (!parsedImport || parsedImport.error) return
                onImport({
                  profiles: parsedImport.profiles,
                  customRules: parsedImport.customRules,
                })
              }}
            >
              <Upload className="h-3.5 w-3.5" />
              确认导入
            </Button>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
    {guardDialog}
    </>
  )
}
