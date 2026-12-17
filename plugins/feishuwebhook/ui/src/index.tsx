import { useEffect, useMemo, useState } from 'react'

interface PluginPanelProps {
  pluginId: string
  sdk: any
}

interface BotConfig {
  id: string
  name: string
  enabled: boolean
  webhook_url: string
  secret?: string
  has_secret?: boolean
  clear_secret?: boolean
  msg_format: 'interactive' | 'post' | 'text'
  card_template: string
  switches: string[]
  event_types: string[]
  include_regex?: string
  exclude_regex?: string
  at_all: boolean
  at_user_ids?: string
  keyword_hint?: string
  show_link_btn: boolean
  remark?: string
}

interface PluginConfig {
  enabled: boolean
  web_base_url: string
  time_range: string
  intercept_web_subscribe: boolean
  dedup_window_sec: number
  timeout_sec: number
  max_retries: number
  bots: BotConfig[]
}

interface DeliveryRecord {
  id: string
  time: string
  bot_id: string
  bot_name: string
  event_type: string
  mtype?: string
  msg_format: string
  title: string
  text?: string
  kind: string
  success: boolean
  err_msg?: string
  latency_ms: number
}

interface MediaRequestRecord {
  id: string
  status: 'pending' | 'approved' | 'rejected'
  title: string
  year?: string
  media_type: string
  season?: number
  requester_name: string
  created_at: string
  reviewed_by?: string
  subscribe_id?: number
}

interface SimulationMatch {
  bot_id: string
  bot_name: string
  matched: boolean
  reason: string
  msg_format: string
  template: string
}

interface SimulationResult {
  event_type: string
  mtype?: string
  in_time_range: boolean
  matched_count: number
  results: SimulationMatch[]
}

const ALL_SWITCHES = [
  '全部',
  '资源下载',
  '整理入库',
  '订阅',
  '站点',
  '115风控',
  '媒体服务器',
  '系统',
  '求片审批',
]

const FORMAT_OPTIONS = [
  { value: 'interactive', label: '飞书交互卡片（推荐）' },
  { value: 'post', label: '富文本消息 (post)' },
  { value: 'text', label: '纯文本消息 (text)' },
]

const TEMPLATE_OPTIONS = [
  { value: 'auto', label: '按场景自动配色' },
  { value: 'blue', label: '蓝色 (blue)' },
  { value: 'green', label: '绿色 (green)' },
  { value: 'purple', label: '紫色 (purple)' },
  { value: 'indigo', label: '靛青 (indigo)' },
  { value: 'wathet', label: '浅蓝 (wathet)' },
  { value: 'orange', label: '橙色 (orange)' },
  { value: 'red', label: '红色 (red)' },
]

const DEFAULT_CONFIG: PluginConfig = {
  enabled: true,
  web_base_url: '',
  time_range: '',
  intercept_web_subscribe: false,
  dedup_window_sec: 8,
  timeout_sec: 10,
  max_retries: 2,
  bots: [],
}

function maskWebhook(u: string): string {
  const s = String(u || '').trim()
  if (s.length <= 44) return s
  return `${s.slice(0, 36)}...${s.slice(-6)}`
}

function emptyBot(idx: number): BotConfig {
  return {
    id: `feishu-bot-${idx}`,
    name: idx === 1 ? '飞书影视通知群' : `飞书通知群 #${idx}`,
    enabled: true,
    webhook_url: '',
    secret: '',
    has_secret: false,
    clear_secret: false,
    msg_format: 'interactive',
    card_template: 'auto',
    switches: ['全部'],
    event_types: ['notice.message'],
    include_regex: '',
    exclude_regex: '',
    at_all: false,
    at_user_ids: '',
    keyword_hint: '',
    show_link_btn: true,
    remark: '',
  }
}

export default function FeishuWebhookPanel({ pluginId = 'FeishuWebhook', sdk }: PluginPanelProps) {
  const { ui, api, toast, lucide, openLogModal } = sdk
  const {
    Surface,
    Button,
    Badge,
    StatusDot,
    Input,
    NumberInput,
    Select,
    Textarea,
    Label,
    Switch,
    InlineNote,
    ConfirmDialog,
    Tabs,
    TabsList,
    TabsTrigger,
    TabsContent,
    EmptyState,
  } = ui
  const {
    Activity,
    CheckCircle2,
    Edit3,
    FlaskConical,
    Play,
    Plus,
    RefreshCw,
    Save,
    ScrollText,
    Send,
    Trash2,
    X,
    XCircle,
  } = lucide

  const base = `plugin/${encodeURIComponent(pluginId)}/action`

  const [loading, setLoading] = useState(true)
  const [saving, setSaving] = useState(false)
  const [testingId, setTestingId] = useState<string | null>(null)
  const [secretSentinel, setSecretSentinel] = useState('******')
  const [config, setConfig] = useState<PluginConfig>(DEFAULT_CONFIG)
  const [history, setHistory] = useState<DeliveryRecord[]>([])
  const [requests, setRequests] = useState<MediaRequestRecord[]>([])
  const [activeTab, setActiveTab] = useState('bots')

  // Bot editor state
  const [editingIdx, setEditingIdx] = useState<number | null>(null)
  const [draftBot, setDraftBot] = useState<BotConfig | null>(null)
  const [clearHistOpen, setClearHistOpen] = useState(false)

  // Simulator state
  const [simEvent, setSimEvent] = useState('notice.message')
  const [simMType, setSimMType] = useState('整理入库')
  const [simTitle, setSimTitle] = useState('入库完成：沙丘 (2021)')
  const [simText, setSimText] = useState('类型：电影 · 4K HDR 已整理至媒体库')
  const [simResult, setSimResult] = useState<SimulationResult | null>(null)
  const [simRunning, setSimRunning] = useState(false)

  const loadOverview = async () => {
    setLoading(true)
    try {
      const res: any = await api.get(`${base}/overview`)
      const d = res?.data ?? res ?? {}
      if (d.config) {
        setConfig({
          ...DEFAULT_CONFIG,
          ...d.config,
          bots: Array.isArray(d.config.bots) ? d.config.bots : [],
        })
      }
      if (d.secret_sentinel) setSecretSentinel(String(d.secret_sentinel))
      setHistory(Array.isArray(d.history) ? d.history : [])
      setRequests(Array.isArray(d.requests) ? d.requests : [])
    } catch (e: any) {
      toast.error(e?.message || '加载飞书插件状态失败')
    } finally {
      setLoading(false)
    }
  }

  useEffect(() => {
    void loadOverview()
  }, [pluginId])

  const stats = useMemo(() => {
    const activeBots = config.bots.filter((b) => b.enabled).length
    const sent = history.filter((h) => h.success).length
    const failed = history.filter((h) => !h.success).length
    const pendingReqs = requests.filter((r) => r.status === 'pending').length
    return { totalBots: config.bots.length, activeBots, sent, failed, pendingReqs }
  }, [config.bots, history, requests])

  const persistConfig = async (nextCfg: PluginConfig) => {
    setSaving(true)
    try {
      const payload: PluginConfig = {
        ...nextCfg,
        bots: nextCfg.bots.map((b) => ({
          ...b,
          secret: b.clear_secret ? '' : b.secret ? b.secret : b.has_secret ? secretSentinel : '',
          clear_secret: Boolean(b.clear_secret),
        })),
      }
      const res: any = await api.post(`${base}/config`, payload)
      if (res && res.success === false) {
        toast.error(res.message || '保存配置失败')
        return false
      }
      toast.success(res?.message || '配置已保存')
      await loadOverview()
      return true
    } catch (e: any) {
      toast.error(e?.message || '保存配置失败')
      return false
    } finally {
      setSaving(false)
    }
  }

  const openNewBot = () => {
    setEditingIdx(-1)
    setDraftBot(emptyBot(config.bots.length + 1))
  }

  const openEditBot = (idx: number) => {
    const b = config.bots[idx]
    setEditingIdx(idx)
    setDraftBot({
      ...b,
      secret: '',
      clear_secret: false,
      switches: Array.isArray(b.switches) && b.switches.length ? [...b.switches] : ['全部'],
      event_types: Array.isArray(b.event_types) && b.event_types.length ? [...b.event_types] : ['notice.message'],
    })
  }

  const toggleDraftSwitch = (sw: string) => {
    if (!draftBot) return
    if (sw === '全部') {
      setDraftBot({ ...draftBot, switches: ['全部'] })
      return
    }
    const cur = (draftBot.switches || []).filter((x) => x !== '全部')
    const next = cur.includes(sw) ? cur.filter((x) => x !== sw) : [...cur, sw]
    setDraftBot({ ...draftBot, switches: next.length ? next : ['全部'] })
  }

  const commitDraftBot = async () => {
    if (!draftBot) return
    const existing = editingIdx !== null && editingIdx >= 0 ? config.bots[editingIdx] : null
    const wantClear = Boolean(draftBot.clear_secret) && !draftBot.secret
    const keepOldSecret = !wantClear && !draftBot.secret && Boolean(existing?.has_secret)
    const botToSave: BotConfig = {
      ...draftBot,
      secret: wantClear ? '' : keepOldSecret ? secretSentinel : draftBot.secret || '',
      has_secret: wantClear ? false : Boolean(draftBot.secret || keepOldSecret),
      clear_secret: wantClear,
    }
    const nextBots = [...config.bots]
    if (editingIdx !== null && editingIdx >= 0) nextBots[editingIdx] = botToSave
    else nextBots.push(botToSave)
    if (await persistConfig({ ...config, bots: nextBots })) {
      setEditingIdx(null)
      setDraftBot(null)
    }
  }

  const deleteBot = async (idx: number) => {
    const nextBots = config.bots.filter((_, i) => i !== idx)
    await persistConfig({ ...config, bots: nextBots })
  }

  const sendTest = async (opts: { bot_id?: string; bot?: BotConfig }) => {
    const key = opts.bot_id || '__draft__'
    setTestingId(key)
    try {
      const res: any = await api.post(`${base}/test`, opts)
      if (res && res.success === false) {
        toast.error(res.message || '发送测试失败')
      } else {
        toast.success(res?.message || '测试消息已发送')
      }
      await loadOverview()
    } catch (e: any) {
      toast.error(e?.message || '发送测试失败')
    } finally {
      setTestingId(null)
    }
  }

  const runSimulate = async () => {
    setSimRunning(true)
    try {
      const res: any = await api.post(`${base}/simulate`, {
        event_type: simEvent,
        mtype: simMType,
        title: simTitle,
        text: simText,
      })
      if (res?.success === false) {
        toast.error(res.message || '推演失败')
      } else {
        setSimResult(res?.data ?? null)
      }
    } catch (e: any) {
      toast.error(e?.message || '推演失败')
    } finally {
      setSimRunning(false)
    }
  }

  const reviewRequest = async (reqId: string, action: 'approve' | 'reject') => {
    try {
      const res: any = await api.post(`${base}/requests/review`, {
        request_id: reqId,
        action,
      })
      if (res?.success === false) {
        toast.error(res.message || '审批失败')
      } else {
        toast.success(res?.message || '审批已处理')
      }
      await loadOverview()
    } catch (e: any) {
      toast.error(e?.message || '审批失败')
    }
  }

  const clearHistory = async () => {
    try {
      await api.post(`${base}/history/clear`, {})
      toast.success('推送历史已清空')
      setClearHistOpen(false)
      await loadOverview()
    } catch (e: any) {
      toast.error(e?.message || '清空失败')
    }
  }

  return (
    <div className="space-y-4">
      {/* Header & KPI Strip */}
      <Surface padding="md" className="space-y-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="space-y-1">
            <div className="flex items-center gap-2">
              <h2 className="text-base font-semibold text-[var(--fg-primary)]">飞书 Webhook 机器人</h2>
              <Badge tone={config.enabled ? 'ok' : 'neutral'}>{config.enabled ? '运行中' : '已停用'}</Badge>
              <Badge tone="info">场景开关对齐</Badge>
            </div>
            <p className="text-xs text-[var(--fg-muted)]">
              纯飞书群自定义 Webhook（无需 App ID）· 7 大通知场景开关 · 免打扰时段 · 多群分流 · Web 求片审批提醒
            </p>
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <div className="flex items-center gap-2 rounded-lg border border-[var(--border-hairline)] px-2.5 py-1.5">
              <span className="text-xs text-[var(--fg-secondary)]">启用转发</span>
              <Switch
                checked={config.enabled}
                onCheckedChange={(v: boolean) => setConfig((c) => ({ ...c, enabled: v }))}
              />
            </div>
            <Button
              size="sm"
              variant="secondary"
              onClick={() => openLogModal?.({ scope: `plugin:${pluginId}` })}
            >
              <ScrollText className="h-3.5 w-3.5" />
              插件日志
            </Button>
            <Button
              size="sm"
              variant="secondary"
              disabled={testingId !== null || config.bots.length === 0}
              onClick={() => void sendTest({})}
            >
              <Send className="h-3.5 w-3.5" />
              发送测试
            </Button>
            <Button
              size="sm"
              variant="primary"
              disabled={saving}
              onClick={() => void persistConfig(config)}
            >
              <Save className="h-3.5 w-3.5" />
              {saving ? '保存中...' : '保存配置'}
            </Button>
          </div>
        </div>

        <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
          <div className="rounded-lg border border-[var(--border-hairline)] bg-[var(--bg-subtle)] p-3">
            <div className="text-[11px] text-[var(--fg-muted)]">已配置 Webhook</div>
            <div className="mt-1 font-mono text-xl font-semibold text-[var(--fg-primary)]">{stats.totalBots}</div>
          </div>
          <div className="rounded-lg border border-[var(--border-hairline)] bg-[var(--bg-subtle)] p-3">
            <div className="text-[11px] text-[var(--fg-muted)]">启用中</div>
            <div className="mt-1 font-mono text-xl font-semibold text-[var(--status-ok)]">{stats.activeBots}</div>
          </div>
          <div className="rounded-lg border border-[var(--border-hairline)] bg-[var(--bg-subtle)] p-3">
            <div className="text-[11px] text-[var(--fg-muted)]">待审批求片</div>
            <div className="mt-1 font-mono text-xl font-semibold text-[var(--status-warn)]">{stats.pendingReqs}</div>
          </div>
          <div className="rounded-lg border border-[var(--border-hairline)] bg-[var(--bg-subtle)] p-3">
            <div className="text-[11px] text-[var(--fg-muted)]">推送成功 / 失败</div>
            <div className="mt-1 font-mono text-xl font-semibold text-[var(--fg-primary)]">
              <span className="text-[var(--status-ok)]">{stats.sent}</span>
              <span className="mx-1 text-[var(--fg-muted)]">/</span>
              <span className="text-[var(--status-err)]">{stats.failed}</span>
            </div>
          </div>
        </div>
      </Surface>

      {/* Main Tabs */}
      <Tabs value={activeTab} onValueChange={setActiveTab}>
        <TabsList>
          <TabsTrigger value="bots">飞书群 Webhook ({stats.totalBots})</TabsTrigger>
          <TabsTrigger value="global">全局设置与求片拦截</TabsTrigger>
          <TabsTrigger value="requests">求片审批队列 ({stats.pendingReqs})</TabsTrigger>
          <TabsTrigger value="simulate">规则推演</TabsTrigger>
          <TabsTrigger value="history">推送历史 ({history.length})</TabsTrigger>
        </TabsList>

        {/* Tab 1: Multi-Bot Webhook Manager */}
        <TabsContent value="bots" className="mt-3 space-y-3">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <InlineNote tone="info">
              在飞书群 → 设置 → 群机器人 → 添加「自定义机器人」即可获取 Webhook 地址（推荐开启签名校验）。支持多个群按不同场景开关独立分流。
            </InlineNote>
            <Button size="sm" variant="primary" onClick={openNewBot}>
              <Plus className="h-3.5 w-3.5" />
              新增飞书 Webhook
            </Button>
          </div>

          {draftBot && (
            <Surface padding="md" className="space-y-4 border-[var(--accent)]/50">
              <div className="flex items-center justify-between">
                <h3 className="text-sm font-semibold text-[var(--fg-primary)]">
                  {editingIdx === -1 ? '新增飞书群 Webhook 机器人' : `编辑机器人：${draftBot.name}`}
                </h3>
                <Button size="xs" variant="ghost" onClick={() => { setEditingIdx(null); setDraftBot(null) }}>
                  <X className="h-3.5 w-3.5" />
                </Button>
              </div>

              <div className="grid grid-cols-1 gap-3 md:grid-cols-2">
                <div className="space-y-1">
                  <Label>机器人名称 *</Label>
                  <Input
                    value={draftBot.name}
                    placeholder="例如：公司影视入库群"
                    onChange={(e: any) => setDraftBot({ ...draftBot, name: e.target.value })}
                  />
                </div>
                <div className="space-y-1">
                  <Label>唯一 ID（供工作流/MCP指定）</Label>
                  <Input
                    value={draftBot.id}
                    placeholder="例如：feishu-main"
                    onChange={(e: any) => setDraftBot({ ...draftBot, id: e.target.value })}
                  />
                </div>
                <div className="space-y-1 md:col-span-2">
                  <Label>飞书 Webhook URL *</Label>
                  <Input
                    value={draftBot.webhook_url}
                    placeholder="https://open.feishu.cn/open-apis/bot/v2/hook/xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx"
                    onChange={(e: any) => setDraftBot({ ...draftBot, webhook_url: e.target.value })}
                  />
                </div>
                <div className="space-y-1">
                  <div className="flex items-center justify-between gap-2">
                    <Label>签名校验密钥 Secret（可选）</Label>
                    {editingIdx !== null && editingIdx >= 0 && config.bots[editingIdx]?.has_secret && !draftBot.secret && (
                      <button
                        type="button"
                        onClick={() =>
                          setDraftBot({
                            ...draftBot,
                            clear_secret: !draftBot.clear_secret,
                            has_secret: draftBot.clear_secret ? true : false,
                          })
                        }
                        className="text-xs text-[var(--accent)] hover:underline"
                      >
                        {draftBot.clear_secret ? '取消清空' : '清空已存密钥'}
                      </button>
                    )}
                  </div>
                  <Input
                    type="password"
                    value={draftBot.secret || ''}
                    placeholder={
                      draftBot.clear_secret
                        ? '保存后将清空已存密钥（切回无验签模式）'
                        : draftBot.has_secret
                          ? '已保存密钥（留空保持不变，可点右上清空）'
                          : '飞书安全设置中的签名校验密钥'
                    }
                    onChange={(e: any) =>
                      setDraftBot({
                        ...draftBot,
                        secret: e.target.value,
                        clear_secret: e.target.value ? false : draftBot.clear_secret,
                      })
                    }
                  />
                </div>
                <div className="space-y-1">
                  <Label>自定义关键词兜底（可选）</Label>
                  <Input
                    value={draftBot.keyword_hint || ''}
                    placeholder="若飞书启用关键词验证，未命中时自动附加"
                    onChange={(e: any) => setDraftBot({ ...draftBot, keyword_hint: e.target.value })}
                  />
                </div>
                <div className="space-y-1">
                  <Label>消息格式</Label>
                  <Select
                    value={draftBot.msg_format}
                    options={FORMAT_OPTIONS}
                    onChange={(v: any) => setDraftBot({ ...draftBot, msg_format: typeof v === 'string' ? v : v.target.value })}
                  />
                </div>
                <div className="space-y-1">
                  <Label>交互卡片顶栏配色</Label>
                  <Select
                    value={draftBot.card_template}
                    options={TEMPLATE_OPTIONS}
                    onChange={(v: any) => setDraftBot({ ...draftBot, card_template: typeof v === 'string' ? v : v.target.value })}
                  />
                </div>
                <div className="space-y-1.5 md:col-span-2">
                  <Label>通知场景开关（对齐内置通知矩阵）</Label>
                  <div className="flex flex-wrap gap-1.5">
                    {ALL_SWITCHES.map((sw) => {
                      const active = (draftBot.switches || []).includes(sw)
                      return (
                        <button
                          key={sw}
                          type="button"
                          onClick={() => toggleDraftSwitch(sw)}
                          className={`rounded-md border px-2.5 py-1 text-xs transition ${
                            active
                              ? 'border-[var(--accent)] bg-[var(--accent-soft)] font-medium text-[var(--accent)]'
                              : 'border-[var(--border-hairline)] bg-[var(--bg-subtle)] text-[var(--fg-secondary)]'
                          }`}
                        >
                          {sw}
                        </button>
                      )
                    })}
                  </div>
                </div>
                <div className="space-y-1">
                  <Label>包含正则（可选，命中才发）</Label>
                  <Input
                    value={draftBot.include_regex || ''}
                    placeholder="例如：入库|订阅|电影"
                    onChange={(e: any) => setDraftBot({ ...draftBot, include_regex: e.target.value })}
                  />
                </div>
                <div className="space-y-1">
                  <Label>排除正则（可选，命中忽略）</Label>
                  <Input
                    value={draftBot.exclude_regex || ''}
                    placeholder="例如：心跳|签到"
                    onChange={(e: any) => setDraftBot({ ...draftBot, exclude_regex: e.target.value })}
                  />
                </div>
                <div className="space-y-1">
                  <Label>@指定成员 open_id / user_id（逗号分隔）</Label>
                  <Input
                    value={draftBot.at_user_ids || ''}
                    placeholder="ou_xxxxx, ou_yyyyy"
                    onChange={(e: any) => setDraftBot({ ...draftBot, at_user_ids: e.target.value })}
                  />
                </div>
                <div className="space-y-1">
                  <Label>备注</Label>
                  <Input
                    value={draftBot.remark || ''}
                    placeholder="用途说明"
                    onChange={(e: any) => setDraftBot({ ...draftBot, remark: e.target.value })}
                  />
                </div>
              </div>

              <div className="flex flex-wrap items-center gap-5 pt-1">
                <label className="flex items-center gap-2 text-xs text-[var(--fg-secondary)]">
                  <Switch checked={draftBot.enabled} onCheckedChange={(v: boolean) => setDraftBot({ ...draftBot, enabled: v })} />
                  启用该机器人
                </label>
                <label className="flex items-center gap-2 text-xs text-[var(--fg-secondary)]">
                  <Switch checked={draftBot.show_link_btn} onCheckedChange={(v: boolean) => setDraftBot({ ...draftBot, show_link_btn: v })} />
                  卡片显示跳转按钮
                </label>
                <label className="flex items-center gap-2 text-xs text-[var(--fg-secondary)]">
                  <Switch checked={draftBot.at_all} onCheckedChange={(v: boolean) => setDraftBot({ ...draftBot, at_all: v })} />
                  @所有人
                </label>
              </div>

              <div className="flex flex-wrap items-center justify-between gap-2 border-t border-[var(--border-hairline)] pt-3">
                <Button
                  size="sm"
                  variant="secondary"
                  disabled={testingId !== null}
                  onClick={() => void sendTest({ bot: draftBot })}
                >
                  <Send className="h-3.5 w-3.5" />
                  {testingId === '__draft__' ? '发送中...' : '发送测试卡片'}
                </Button>
                <div className="flex items-center gap-2">
                  <Button size="sm" variant="ghost" onClick={() => { setEditingIdx(null); setDraftBot(null) }}>
                    取消
                  </Button>
                  <Button size="sm" variant="primary" disabled={saving} onClick={() => void commitDraftBot()}>
                    <Save className="h-3.5 w-3.5" />
                    确定并保存
                  </Button>
                </div>
              </div>
            </Surface>
          )}

          {loading ? (
            <Surface padding="md" className="text-xs text-[var(--fg-muted)]">加载中...</Surface>
          ) : config.bots.length === 0 ? (
            <Surface padding="lg">
              <EmptyState
                title="尚未配置飞书群 Webhook 机器人"
                description="点击右上角「新增飞书 Webhook」，粘贴飞书群自定义机器人的 Webhook 地址即可启用。"
              />
            </Surface>
          ) : (
            <div className="space-y-2.5">
              {config.bots.map((b, idx) => (
                <Surface key={b.id} padding="md" className="space-y-2">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="flex flex-wrap items-center gap-2">
                      <StatusDot tone={b.enabled ? 'ok' : 'idle'} />
                      <span className="text-sm font-semibold text-[var(--fg-primary)]">{b.name}</span>
                      <Badge tone="neutral">{b.id}</Badge>
                      <Badge tone="info">{b.msg_format}</Badge>
                      <Badge tone={b.has_secret ? 'ok' : 'neutral'}>{b.has_secret ? '已加签' : '未加签'}</Badge>
                    </div>
                    <div className="flex items-center gap-1.5">
                      <Button
                        size="xs"
                        variant="secondary"
                        disabled={testingId !== null}
                        onClick={() => void sendTest({ bot_id: b.id })}
                      >
                        <Send className="h-3 w-3" />
                        测试
                      </Button>
                      <Button size="xs" variant="ghost" onClick={() => openEditBot(idx)}>
                        <Edit3 className="h-3 w-3" />
                        编辑
                      </Button>
                      <Button size="xs" variant="danger" onClick={() => void deleteBot(idx)}>
                        <Trash2 className="h-3 w-3" />
                      </Button>
                    </div>
                  </div>
                  <div className="mp-privacy font-mono text-xs text-[var(--fg-muted)]">
                    {maskWebhook(b.webhook_url)}
                  </div>
                  <div className="flex flex-wrap items-center gap-2 text-xs text-[var(--fg-secondary)]">
                    <span>场景：{(b.switches || ['全部']).join(' / ')}</span>
                    {b.include_regex && <span className="font-mono">· 包含: {b.include_regex}</span>}
                    {b.exclude_regex && <span className="font-mono">· 排除: {b.exclude_regex}</span>}
                  </div>
                </Surface>
              ))}
            </div>
          )}
        </TabsContent>

        {/* Tab 2: Global Settings */}
        <TabsContent value="global" className="mt-3">
          <Surface padding="md" className="space-y-4">
            <div className="grid grid-cols-1 gap-3 md:grid-cols-2">
              <div className="space-y-1">
                <Label>MoviePilot 访问地址（卡片底部跳转链接）</Label>
                <Input
                  value={config.web_base_url}
                  placeholder="例如：https://mp.example.com"
                  onChange={(e: any) => setConfig((c) => ({ ...c, web_base_url: e.target.value }))}
                />
              </div>
              <div className="space-y-1">
                <Label>允许发送时段（免打扰窗口，留空全天）</Label>
                <Input
                  value={config.time_range}
                  placeholder="例如：08:00-23:00"
                  onChange={(e: any) => setConfig((c) => ({ ...c, time_range: e.target.value }))}
                />
              </div>
              <div className="space-y-1">
                <Label>同内容防重窗口（秒）</Label>
                <NumberInput
                  value={config.dedup_window_sec}
                  min={0}
                  max={300}
                  onChange={(v: any) => setConfig((c) => ({ ...c, dedup_window_sec: Number(v) || 0 }))}
                />
              </div>
              <div className="space-y-1">
                <Label>HTTP 超时（秒）</Label>
                <NumberInput
                  value={config.timeout_sec}
                  min={2}
                  max={30}
                  onChange={(v: any) => setConfig((c) => ({ ...c, timeout_sec: Number(v) || 10 }))}
                />
              </div>
              <div className="space-y-1">
                <Label>5xx / 频控自动重试次数</Label>
                <NumberInput
                  value={config.max_retries}
                  min={0}
                  max={5}
                  onChange={(v: any) => setConfig((c) => ({ ...c, max_retries: Number(v) || 0 }))}
                />
              </div>
              <div className="flex items-center justify-between rounded-lg border border-[var(--border-hairline)] p-3">
                <div>
                  <div className="text-xs font-medium text-[var(--fg-primary)]">开启 Web 端普通用户求片审批</div>
                  <div className="text-[11px] text-[var(--fg-muted)]">拦截非管理员订阅请求并推飞书 Webhook 审批卡片</div>
                </div>
                <Switch
                  checked={config.intercept_web_subscribe}
                  onCheckedChange={(v: boolean) => setConfig((c) => ({ ...c, intercept_web_subscribe: v }))}
                />
              </div>
            </div>
            <InlineNote tone="info">
              工作流节点：<span className="font-mono">plugin.FeishuWebhook.send_message</span> · MCP 工具：<span className="font-mono">plugin_FeishuWebhook_send_message</span>
            </InlineNote>
            <div>
              <Button size="sm" variant="primary" disabled={saving} onClick={() => void persistConfig(config)}>
                <Save className="h-3.5 w-3.5" />
                保存全局设置
              </Button>
            </div>
          </Surface>
        </TabsContent>

        {/* Tab 3: Media Request Approvals */}
        <TabsContent value="requests" className="mt-3">
          <Surface padding="md" className="space-y-3">
            <div className="flex items-center justify-between">
              <div className="text-xs text-[var(--fg-muted)]">
                普通用户通过 Web 提交订阅被拦截后进入此队列；批准后自动调用宿主创建订阅并推送飞书结果卡片。
              </div>
              <Button size="xs" variant="secondary" onClick={() => void loadOverview()}>
                <RefreshCw className="h-3 w-3" />
                刷新
              </Button>
            </div>
            {requests.length === 0 ? (
              <EmptyState title="暂无求片审批记录" description="在「全局设置」开启求片审批后，同事提交的媒体需求会出现在这里。" />
            ) : (
              <div className="space-y-2">
                {requests.map((r) => (
                  <div
                    key={r.id}
                    className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-[var(--border-hairline)] bg-[var(--bg-subtle)] p-3"
                  >
                    <div className="space-y-0.5">
                      <div className="flex flex-wrap items-center gap-2">
                        <span className="text-sm font-medium text-[var(--fg-primary)]">
                          {r.title} {r.year}
                        </span>
                        <Badge tone="neutral">
                          {r.media_type}
                          {r.media_type === '电视剧' && r.season && r.season > 0 ? ` · 第 ${r.season} 季` : ''}
                        </Badge>
                        <Badge tone={r.status === 'approved' ? 'ok' : r.status === 'rejected' ? 'err' : 'warn'}>
                          {r.status === 'approved' ? '已批准' : r.status === 'rejected' ? '已拒绝' : '待审批'}
                        </Badge>
                      </div>
                      <div className="text-xs text-[var(--fg-muted)]">
                        单号 <span className="font-mono">{r.id}</span> · 提交人{' '}
                        <span className="mp-privacy">{r.requester_name}</span> · {r.created_at}
                        {r.subscribe_id ? ` · 订阅 #${r.subscribe_id}` : ''}
                      </div>
                    </div>
                    {r.status === 'pending' && (
                      <div className="flex items-center gap-1.5">
                        <Button size="xs" variant="primary" onClick={() => void reviewRequest(r.id, 'approve')}>
                          <CheckCircle2 className="h-3 w-3" />
                          批准并建订
                        </Button>
                        <Button size="xs" variant="danger" onClick={() => void reviewRequest(r.id, 'reject')}>
                          <XCircle className="h-3 w-3" />
                          拒绝
                        </Button>
                      </div>
                    )}
                  </div>
                ))}
              </div>
            )}
          </Surface>
        </TabsContent>

        {/* Tab 4: Rule Simulator */}
        <TabsContent value="simulate" className="mt-3">
          <Surface padding="md" className="space-y-3">
            <div className="grid grid-cols-1 gap-3 md:grid-cols-2">
              <div className="space-y-1">
                <Label>通知场景分类</Label>
                <Select
                  value={simMType}
                  options={ALL_SWITCHES.filter((s) => s !== '全部').map((s) => ({ value: s, label: s }))}
                  onChange={(v: any) => setSimMType(typeof v === 'string' ? v : v.target.value)}
                />
              </div>
              <div className="space-y-1">
                <Label>事件类型</Label>
                <Select
                  value={simEvent}
                  options={[
                    { value: 'notice.message', label: 'notice.message（系统通知）' },
                    { value: 'transfer.complete', label: 'transfer.complete（整理入库）' },
                    { value: 'download.added', label: 'download.added（新增下载）' },
                    { value: 'subscribe.matched', label: 'subscribe.matched（订阅命中）' },
                  ]}
                  onChange={(v: any) => setSimEvent(typeof v === 'string' ? v : v.target.value)}
                />
              </div>
              <div className="space-y-1 md:col-span-2">
                <Label>模拟标题</Label>
                <Input value={simTitle} onChange={(e: any) => setSimTitle(e.target.value)} />
              </div>
              <div className="space-y-1 md:col-span-2">
                <Label>模拟正文</Label>
                <Textarea value={simText} onChange={(e: any) => setSimText(e.target.value)} />
              </div>
            </div>
            <Button size="sm" variant="primary" disabled={simRunning} onClick={() => void runSimulate()}>
              <Play className="h-3.5 w-3.5" />
              运行规则推演（不实际发送）
            </Button>

            {simResult && (
              <div className="space-y-2 pt-2">
                <div className="flex items-center gap-2 text-xs text-[var(--fg-secondary)]">
                  <FlaskConical className="h-3.5 w-3.5" />
                  <span>
                    场景：{simResult.mtype} · 时段内：{simResult.in_time_range ? '是' : '否（免打扰）'} · 命中{' '}
                    {simResult.matched_count} / {simResult.results.length} 个机器人
                  </span>
                </div>
                {simResult.results.map((r) => (
                  <div
                    key={r.bot_id}
                    className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-[var(--border-hairline)] bg-[var(--bg-subtle)] px-3 py-2 text-xs"
                  >
                    <div className="flex items-center gap-2">
                      <span className="font-medium text-[var(--fg-primary)]">{r.bot_name}</span>
                      <Badge tone={r.matched ? 'ok' : 'neutral'}>{r.matched ? '将发送' : '跳过'}</Badge>
                      <Badge tone="info">
                        {r.msg_format} / {r.template}
                      </Badge>
                    </div>
                    <span className="text-[var(--fg-muted)]">{r.reason}</span>
                  </div>
                ))}
              </div>
            )}
          </Surface>
        </TabsContent>

        {/* Tab 5: History */}
        <TabsContent value="history" className="mt-3">
          <Surface padding="md" className="space-y-3">
            <div className="flex items-center justify-between">
              <div className="flex items-center gap-1.5 text-xs text-[var(--fg-muted)]">
                <Activity className="h-3.5 w-3.5" />
                <span>最近 100 条飞书 Webhook 推送与诊断记录</span>
              </div>
              <div className="flex items-center gap-2">
                <Button size="xs" variant="secondary" onClick={() => void loadOverview()}>
                  <RefreshCw className="h-3 w-3" />
                  刷新
                </Button>
                <Button size="xs" variant="danger" onClick={() => setClearHistOpen(true)}>
                  <Trash2 className="h-3 w-3" />
                  清空
                </Button>
              </div>
            </div>
            {history.length === 0 ? (
              <EmptyState title="暂无推送历史" description="配置 Webhook 并点击「发送测试」后，投递明细会记录在此。" />
            ) : (
              <div className="overflow-x-auto">
                <table className="w-full min-w-[540px] border-collapse text-left text-xs">
                  <thead>
                    <tr className="border-b border-[var(--border-hairline)] text-[var(--fg-muted)]">
                      <th className="py-2 pr-3 font-medium">时间</th>
                      <th className="py-2 pr-3 font-medium">机器人</th>
                      <th className="py-2 pr-3 font-medium">场景</th>
                      <th className="py-2 pr-3 font-medium">标题 / 诊断</th>
                      <th className="py-2 font-medium">状态</th>
                    </tr>
                  </thead>
                  <tbody>
                    {history.map((h) => (
                      <tr key={h.id} className="border-b border-[var(--border-hairline)]/60">
                        <td className="whitespace-nowrap py-2 pr-3 font-mono text-[var(--fg-muted)]">{h.time}</td>
                        <td className="py-2 pr-3 text-[var(--fg-primary)]">{h.bot_name}</td>
                        <td className="py-2 pr-3">
                          <Badge tone="neutral">{h.mtype || h.event_type}</Badge>
                        </td>
                        <td className="py-2 pr-3">
                          <div className="font-medium text-[var(--fg-primary)]">{h.title}</div>
                          {h.err_msg && <div className="mt-0.5 text-[var(--status-err)]">{h.err_msg}</div>}
                        </td>
                        <td className="whitespace-nowrap py-2">
                          <Badge tone={h.success ? 'ok' : 'err'}>{h.success ? '成功' : '失败'}</Badge>
                          <span className="ml-1.5 font-mono text-[var(--fg-muted)]">{h.latency_ms}ms</span>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </Surface>
        </TabsContent>
      </Tabs>

      <ConfirmDialog
        open={clearHistOpen}
        onOpenChange={setClearHistOpen}
        title="清空推送历史"
        description="确认清空全部飞书 Webhook 推送历史记录？"
        confirmText="确认清空"
        variant="danger"
        onConfirm={() => void clearHistory()}
      />
    </div>
  )
}
