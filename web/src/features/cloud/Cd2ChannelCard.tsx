import { useEffect, useState } from 'react'
import { Badge, Button, Input, Label, Select, Switch, toast } from '@/design-system'
import { api } from '@/lib/api/client'

interface Cd2Form {
  enabled: boolean
  addr: string
  token: string
  root: string
  directLink: 'cookie' | 'cd2'
}

const CD2_DEFAULTS: Cd2Form = {
  enabled: false,
  addr: '127.0.0.1:19798',
  token: '',
  root: '/115open',
  directLink: 'cookie',
}

function parseDirectLink(env: Record<string, any>): 'cookie' | 'cd2' {
  const raw = String(pick(env, 'U115_CD2_DIRECT_LINK') ?? '').trim().toLowerCase()
  return raw === 'cd2' || raw === 'static' || raw === 'cd2_static' || raw === 'http_static' ? 'cd2' : 'cookie'
}

function unwrapEnv(res: unknown): Record<string, any> {
  if (res && typeof res === 'object') {
    const obj = res as Record<string, any>
    if (obj.data && typeof obj.data === 'object' && !Array.isArray(obj.data)) return obj.data as Record<string, any>
  }
  return (res && typeof res === 'object' ? res : {}) as Record<string, any>
}

function pick(env: Record<string, any>, key: string): any {
  return env[key] ?? env[key.toLowerCase()] ?? env[key.toUpperCase()]
}

function parseEnabled(env: Record<string, any>): boolean {
  const raw = pick(env, 'U115_CD2_ENABLED')
  if (raw !== undefined && raw !== null && String(raw).trim() !== '') {
    return ['1', 'true', 'yes', 'on'].includes(String(raw).trim().toLowerCase())
  }
  const addr = String(pick(env, 'U115_CD2_ADDR') ?? '').trim()
  const token = String(pick(env, 'U115_CD2_TOKEN') ?? '').trim()
  return Boolean(addr || token)
}

function hydrateFromEnv(env: Record<string, any>): Cd2Form {
  const addr = String(pick(env, 'U115_CD2_ADDR') ?? '').trim()
  const token = String(pick(env, 'U115_CD2_TOKEN') ?? '')
  const root = String(pick(env, 'U115_CD2_ROOT') ?? '').trim()
  return {
    enabled: parseEnabled(env),
    addr: addr || CD2_DEFAULTS.addr,
    token,
    root: root || CD2_DEFAULTS.root,
    directLink: parseDirectLink(env),
  }
}

function formatGiB(raw: unknown): string {
  const n = Number(raw)
  if (!Number.isFinite(n) || n <= 0) return '-'
  return `${(n / (1024 * 1024 * 1024)).toFixed(1)} GiB`
}

/**
 * CloudDrive2 通道设置卡片：让用户自行填写 CD2 gRPC 地址 / API Token / 云盘根路径，
 * 启用后 115 目录类能力（目录/查项/建档/改名/移动/删除/复制）改走 CD2 gRPC；
 * 上传/秒传与账号容量仍走 115 Cookie；直链默认走 115 Cookie 的 CDN 直链（播放器直连 115 CDN，
 * 不占用家庭上行），可选改走 CD2 HTTP static（流量经 NAS 中转）。
 */
export function Cd2ChannelCard() {
  const [form, setForm] = useState<Cd2Form>(CD2_DEFAULTS)
  const [baseline, setBaseline] = useState<Cd2Form>(CD2_DEFAULTS)
  const [loaded, setLoaded] = useState(false)
  const [loadError, setLoadError] = useState('')
  const [saving, setSaving] = useState(false)
  const [testing, setTesting] = useState(false)
  const [probe, setProbe] = useState<{ ok: boolean; text: string } | null>(null)

  const loadEnv = async () => {
    const res = await api.get<Record<string, any>>('system/env')
    const next = hydrateFromEnv(unwrapEnv(res))
    setForm(next)
    setBaseline(next)
    return next
  }

  useEffect(() => {
    let alive = true
    api
      .get<Record<string, any>>('system/env')
      .then(res => {
        if (!alive) return
        const next = hydrateFromEnv(unwrapEnv(res))
        setForm(next)
        setBaseline(next)
        setLoaded(true)
      })
      .catch(() => {
        if (!alive) return
        setLoadError('无法读取系统环境变量（需要交互式管理员权限）')
        setLoaded(true)
      })
    return () => {
      alive = false
    }
  }, [])

  const dirty =
    form.enabled !== baseline.enabled ||
    form.addr.trim() !== baseline.addr.trim() ||
    form.token !== baseline.token ||
    form.root.trim() !== baseline.root.trim() ||
    form.directLink !== baseline.directLink

  const save = async () => {
    if (saving) return
    setSaving(true)
    try {
      const payload: Record<string, string> = {
        U115_CD2_ENABLED: form.enabled ? 'true' : 'false',
        U115_CD2_ADDR: form.addr.trim(),
        U115_CD2_TOKEN: form.token,
        U115_CD2_ROOT: form.root.trim(),
        U115_CD2_DIRECT_LINK: form.directLink,
      }
      await api.post('system/env', payload)
      try {
        await loadEnv()
      } catch {
        /* 重新读取失败时保留当前表单 */
      }
      toast.success('CD2 通道配置已保存并热更新')
    } catch (err) {
      toast.error(err instanceof Error ? err.message : '保存 CD2 配置失败')
    } finally {
      setSaving(false)
    }
  }

  const test = async () => {
    if (testing) return
    setTesting(true)
    setProbe(null)
    try {
      const res: any = await api.post('cloud/115/cd2/test', {
        addr: form.addr.trim(),
        token: form.token,
        root: form.root.trim(),
      })
      if (res && res.success === false) {
        const msg = String(res.message || 'CD2 连接失败')
        setProbe({ ok: false, text: msg })
        toast.error(msg)
        return
      }
      const d = res?.data || {}
      const space = d.total_space ? ` · 空间 ${formatGiB(d.total_space)}（已用 ${formatGiB(d.used_space)}）` : ''
      const text = `连接成功：${d.cloud_user_name || d.system_user || '-'}${d.member_level ? ' · ' + d.member_level : ''}${space}`
      setProbe({ ok: true, text })
      toast.success('CD2 连接成功')
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'CD2 连接失败'
      setProbe({ ok: false, text: msg })
      toast.error(msg)
    } finally {
      setTesting(false)
    }
  }

  return (
    <section className="mp-setting-card overflow-hidden">
      <header className="flex items-center justify-between gap-2 px-4 sm:px-[18px] py-3">
        <div className="flex items-start gap-2 min-w-0">
          <Badge tone="neutral" className="mt-0.5">
            CD2
          </Badge>
          <div className="min-w-0">
            <div className="flex items-center gap-2 flex-wrap">
              <h2 className="text-sm font-semibold tracking-[-0.01em] text-[var(--fg-primary)] leading-5">
                CloudDrive2 通道
              </h2>
              <Badge tone={form.enabled ? 'ok' : 'neutral'}>{form.enabled ? '已启用' : '未启用'}</Badge>
              {dirty && <Badge tone="warn">未保存</Badge>}
            </div>
            <p className="mt-1 text-xs text-[var(--fg-muted)] leading-4">
              目录浏览、查项、建档、改名、移动、删除、复制走 CD2 gRPC；上传/秒传与账号容量仍走 115 Cookie；
              STRM 直链默认走 115 Cookie 的 115 CDN 直链（播放器直连 CDN、不占家庭上行），可选 CD2 HTTP static（经 NAS 中转）。
              需要本机运行 CloudDrive2 并开放 gRPC 端口（默认 19798）。
            </p>
          </div>
        </div>
      </header>
      <div className="px-4 sm:px-[18px] pb-4 space-y-4 border-t border-[var(--mp-hairline)] pt-4">
        {loadError && <div className="text-xs text-[var(--status-err)]">{loadError}</div>}
        <div className="flex items-center justify-between gap-3">
          <div className="min-w-0">
            <div className="text-[13px] font-medium text-[var(--fg-primary)]">启用 CD2 通道</div>
            <p className="mt-0.5 text-xs text-[var(--fg-muted)] leading-4">
              关闭时 115 继续使用原有 OpenAPI/Cookie 双通道；启用后由 CD2 执行原 OpenAPI 能力。
            </p>
          </div>
          <Switch
            disabled={!loaded}
            checked={form.enabled}
            onCheckedChange={checked => setForm(prev => ({ ...prev, enabled: checked }))}
            aria-label="启用 CD2 通道"
          />
        </div>

        <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
          <div>
            <Label htmlFor="cd2-channel-addr">CD2 gRPC 地址</Label>
            <Input
              id="cd2-channel-addr"
              disabled={!loaded}
              value={form.addr}
              placeholder="127.0.0.1:19798"
              className="font-mono text-xs"
              onChange={e => setForm(prev => ({ ...prev, addr: e.target.value }))}
            />
            <p className="mt-1 text-xs text-[var(--fg-muted)] leading-4">格式 host:port，宿主机 host 网络默认 127.0.0.1:19798</p>
          </div>
          <div>
            <Label htmlFor="cd2-channel-root">云盘根路径</Label>
            <Input
              id="cd2-channel-root"
              disabled={!loaded}
              value={form.root}
              placeholder="/115open"
              className="font-mono text-xs"
              onChange={e => setForm(prev => ({ ...prev, root: e.target.value }))}
            />
            <p className="mt-1 text-xs text-[var(--fg-muted)] leading-4">
              CloudDrive2 中 115 账号的根目录，默认 /115open
            </p>
          </div>
          <div className="sm:col-span-2">
            <Label htmlFor="cd2-channel-direct-link">STRM / 302 直链模式</Label>
            <Select
              id="cd2-channel-direct-link"
              disabled={!loaded}
              value={form.directLink}
              onValueChange={v => setForm(prev => ({ ...prev, directLink: v === 'cd2' ? 'cd2' : 'cookie' }))}
              options={[
                { value: 'cookie', label: '115 CDN 直链（默认，播放器直连 115 CDN，不经 NAS 上行）' },
                { value: 'cd2', label: 'CD2 HTTP static（流量经 NAS 中转，省 115 取链调用）' },
              ]}
            />
            <p className="mt-1 text-xs text-[var(--fg-muted)] leading-4">
              外网播放必须选 115 CDN 直链（家庭上行只有几 MB/s 时，经 NAS 中转看不了大码率片源）；CD2 HTTP static 仅建议内网或想降 115 取链频率时使用。
            </p>
          </div>
        </div>

        <div>
          <Label htmlFor="cd2-channel-token">API Token</Label>
          <Input
            id="cd2-channel-token"
            type="password"
            disabled={!loaded}
            value={form.token}
            placeholder="CloudDrive2 api_tokens.json 中的令牌"
            autoComplete="new-password"
            className="font-mono text-xs"
            onChange={e => setForm(prev => ({ ...prev, token: e.target.value }))}
          />
          <p className="mt-1 text-xs text-[var(--fg-muted)] leading-4">
            CloudDrive2 数据目录 api_tokens.json 的 key（36 位 UUID）。已保存的令牌只会显示掩码，不改动即保留原值；清空后保存可清除令牌。
          </p>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <Button size="sm" variant="secondary" loading={testing} disabled={!loaded || !form.addr.trim()} onClick={test}>
            测试连接
          </Button>
          <Button size="sm" variant="primary" loading={saving} disabled={!loaded || !dirty} onClick={save}>
            保存 CD2 配置
          </Button>
          {probe && (
            <span
              className={
                probe.ok
                  ? 'text-xs text-[var(--status-ok)]'
                  : 'text-xs text-[var(--status-err)]'
              }
            >
              {probe.text}
            </span>
          )}
        </div>
      </div>
    </section>
  )
}
