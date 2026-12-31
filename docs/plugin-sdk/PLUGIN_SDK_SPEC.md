# MoviePilot-Neo-Go Plugin API v1 完整开发规范（AI-Friendly Single-File Spec）

> **适用版本**：MoviePilot-Neo-Go `v1.0.x`（`api_version: 1`）
> **运行形态**：一期统一采用 `runtime: binary`（独立子进程 + Unix Domain Socket 双向 HTTP/JSON 通信；任何语言只要实现本协议均可开发，Go 开发者推荐使用 `github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk`）。
> **架构红线**：插件**严禁**直连宿主 SQLite/PostgreSQL 数据库、**严禁**读取宿主 `app.env` 或站点 Cookie / 115 凭据 / Emby API Key / TMDB Key；全部受权能力必须经由宿主 UDS `/host/v1/*` 能力桥按「`manifest.yaml` 声明 ∩ 用户授权快照」最小权限原则调用。

---

## 1. 信任模型与安全隔离

| 信任等级 | 来源判定 | 包完整性校验 | 自定义前端执行方式 | 安装提示 |
|---|---|---|---|---|
| `official` | 内置官方源，由 `mp-neo` 二进制内置 ed25519 公钥验签 | ed25519 签名 + `sha256` | 同源 Shadow DOM（`mount(el, ctx)`；官方插件额外向下兼容 React 直挂导出） | 普通 |
| `verified` | 出现在官方签名的 `verified_publishers` 中，且作者 `registry.json.sig` 通过对应公钥验签 | ed25519 签名 + `sha256` | 同源 Shadow DOM（`mount(el, ctx)`） | 普通，标注已认证作者 |
| `community` | 任意第三方自添源或本地上传的 `.tar.gz`/`.zip` 包 | 仅 `sha256` | `<iframe sandbox="allow-scripts allow-forms">`（**严禁** `allow-same-origin`）+ `postMessage` 桥 | 红色风险警告，逐项勾选确认高危权限 |

> **安全边界说明**：Shadow DOM 只隔离样式、不隔离脚本。因为主站登录态存在 `localStorage`，`community` 级插件必须运行在无 `allow-same-origin` 的 `sandbox` iframe 中，彻底隔离主站存储与 DOM，所有接口请求通过 `postMessage` 经宿主代发并限定在本插件 `/api/v1/plugin/proxy/<id>/` 前缀内。

---

## 2. 目录结构与 `manifest.yaml`（`api_version: 1`）

安装目录位于 `<CONFIG_DIR>/plugins/<id>/`：

```text
<id>/
├── manifest.yaml         # 必需：插件清单（API v1）
├── <binary>              # 必需：可执行文件（与当前 GOOS/GOARCH 匹配）
├── icon.png              # 可选：插件图标
├── bin/                  # 可选：随包附带的辅助二进制（宿主会优先于系统 PATH 探测）
└── ui/
    ├── index.html        # community(iframe) 模式入口
    └── dist/
        ├── index.mjs     # official/verified(Shadow DOM) ESM 入口
        └── style.css     # 可选：自动注入 ShadowRoot 的样式表
```

### 2.1 `manifest.yaml` 完整字段示例

```yaml
api_version: 1
runtime: binary
id: HyruleSubtitleStarter         # 必需：^[A-Za-z][A-Za-z0-9_-]{1,63}$
storage_namespace: HyruleSubtitleStarter # 可选，默认同 id（用于 plugindata / PluginConfig:<ns> 隔离）
name: 海拉鲁字幕工坊示例
version: 1.0.0                    # 必需：SemVer（如 1.0.0 / 1.2.3-rc.1）
min_core_version: "1.0.16"        # 可选：最低兼容核心版本（遵循标准 SemVer，详见 2.3 节）
max_core_version: "1.9.9"         # 可选：最高兼容核心版本
description: 演示 Multipart 上传、事件与游标补拉、识别/TMDB、Emby 局部刷新、字幕写回、工作流节点与 MCP 工具
author: CommunityDev
author_url: https://github.com/example/hyrule-starter
icon: icon.png
label: 字幕,自动化,参考模板
order: 50
auth_level: 1
binary: hyrule-starter            # 必需：相对插件目录的可执行文件路径（禁止绝对路径与 ..）

# 最小权限声明（安装与升级时由管理员审批写入 PluginGrants:<id> 快照）
permissions:
  - kv:read
  - kv:write
  - config:read
  - config:write
  - storage:read
  - storage:write
  - media:recognize
  - metadata:read
  - transfer:read
  - site:read
  - mediaserver:write
  - notify:send
  - ui:esm
  # 跨插件 RPC 需显式指定目标插件 ID，禁止通配符：
  # - plugin:call:OtherPluginID

# 订阅的异步系统事件白名单（投递至插件 UDS /_internal/event）
events:
  - transfer.complete
  - transfer.failed
  - media.scraped

# 同步拦截与修正 Hook（超管认证无条件豁免；单插件超时自动熔断跳过）
hooks: []
  # 可选：auth.intercept | subscribe.intercept | message.action | transfer.rename | episode.remap |
  #       subscribe.completion_check | subscribe.episodes_refresh | resource.selection |
  #       resource.submit | resource.download | transfer.intercept | plugin.data.reset

# 外部二进制依赖探测（先查 <pluginDir>/bin，再查 PATH；结果经 MP_PLUGIN_BIN_<UPPER_NAME> 注入）
requires:
  binaries:
    - ffmpeg

# 资源护栏（宿主每 15s 采样整棵进程组 RSS，含子进程；连续 2 次超限终止并计入 3 次熔断）
resources:
  max_memory_mb: 512              # 默认 512

# HTTP 透明代理（/api/v1/plugin/proxy/{id}/{rest...} -> 插件 UDS /_proxy/{rest}）
# 与 opt-in 公开 Webhook 回调路由（/api/v1/plugin/public/{id}{path} -> 插件 UDS /_public{path}）
http_proxy:
  enabled: true
  max_body_mb: 64                 # 默认 64，硬上限 256
  max_concurrency: 8              # 默认 8
  routes:
    - prefix: /public/            # 默认全路由要求 admin；可按前缀放宽到 user
      min_role: user              # admin | user
  public_routes:                  # opt-in 默认关闭：必须同时在 permissions 声明并获管理员授予 public:route
    - path: /webhook              # 精确相对路径（禁通配符、尾斜杠、..、保留管理首段）
      methods: [POST]             # 默认仅 POST；允许 POST / GET / HEAD
      max_body_bytes: 65536       # 默认 64 KiB，宿主硬上限 1 MiB（1048576）
      rate_limit:                 # 宿主边缘限流（不可关闭，按插件+路由+客户端 IP）
        requests_per_minute: 60   # 默认 60，硬上限 300
        burst: 10                 # 默认 10，硬上限 60
      allowed_headers:            # 可选：自定义鉴权/签名头白名单（严禁敏感/内部头）
        - X-Webhook-Token
        - X-Signature

# 插件动作路由策略（/api/v1/plugin/{id}/action/{path...} -> 插件 UDS /action/{path...}）
# 1. min_role 未声明或未命中时一律 Fail-Closed 默认要求 admin；禁止以 "/" 或 "/_internal"、"/_proxy" 声明 min_role: user
# 2. timeout_seconds 可选声明长耗时动作超时（1~600 秒，0 表示沿用宿主默认 60s 或内置长动作 10m 兜底；禁止在 "/" 声明）
action_routes:
  - prefix: /status               # 路径段边界匹配：匹配 /status 与 /status/*，绝不匹配 /status-admin
    min_role: user                # admin | user（缺省为 admin）
  - prefix: /items
    min_role: user
  - prefix: /items/delete         # 最长前缀优先覆盖：/items/delete 仍强制要求 admin
    min_role: admin
  - prefix: /cleanup_history      # 仅声明 timeout_seconds 时 min_role 仍默认保持 admin
    timeout_seconds: 600

# 跨插件 RPC 导出白名单（被调方必须显式声明）
exports:
  - sync_subtitle

# 声明式定时任务（单一标准 5 段 Vixie Cron：分 时 日 月 周，支持 jan..dec / sun..sat，不支持 APScheduler 3.x 特有语义）
cron_jobs:
  - id: catchup_transfers
    name: 整理历史游标补拉
    expr: "*/10 * * * *"
    action: /catchup
    description: 按 transfer_id 游标补拉可能错过的整理完成记录

# 工作流节点注册（宿主自动映射为 plugin.<ID>.<ActionID>）
workflow_actions:
  - id: scan_subtitles
    name: 扫描并写入外挂字幕
    description: 识别目标路径并触发媒体服按路径刷新
    inputs:
      - name: fileitems
        label: 文件列表
        kind: list
    outputs:
      - name: subtitle_count
        label: 匹配字幕数
        kind: number

# MCP 工具注册（宿主自动映射为 plugin_<id>_<tool>，仅含 [a-zA-Z0-9_-] 且 ≤ 64 字符）
mcp_tools:
  - name: lookup_subtitles
    description: 按媒体路径或标题查询字幕任务队列状态
    read_only: true               # 仅声明 read_only: true 且获授权后对普通 MCP 用户开放；否则仅限 admin
    input_schema:
      type: object
      properties:
        path:
          type: string
          description: 媒体文件或目录路径
      required:
        - path

# 主站侧边栏导航入口
sidebar_nav:
  - nav_key: main
    title: 海拉鲁字幕
    icon: subtitles
    section: organize             # organize | system | automation | cloud
    permission: admin             # admin | manage | user
    order: 50

# 自定义 UI 声明
ui:
  mode: hybrid                    # json_schema | esm | hybrid
  esm_entry: ui/dist/index.mjs    # Shadow DOM ESM 入口（相对插件目录）
  esm_css: ui/dist/style.css      # 可选：自动注入 ShadowRoot 的样式
  iframe_entry: ui/index.html     # 可选：community 等级 iframe 入口（默认 ui/index.html）
  mount_protocol: mount           # mount | legacy_react | iframe
  # 可选：向宿主主仪表盘注册声明式卡片或自定义 ESM 视图（兼容单数 dashboard_widget 与复数 dashboard_widgets）
  dashboard_widget:
    id: default                   # 可选，缺省归一化为 default
    title: 硬盘守卫
    icon: HardDrive               # 可选 Lucide 图标名
    data_action: /state           # 严格限定为本插件自身动作路径
    refresh_interval_sec: 30      # 宿主施加安全下限 >= 10s
    enabled_config_key: dashboard_widget # 可选：联动插件持久化配置中的布尔开关
    cards:
      - type: metric              # 支持 metric | status | kv | progress | badge | list | table
        label: 等待保种
        data_path: counts.waiting
      - type: status
        label: 真实移动能力
        data_path: capabilities.storage_move.supported
```

### 2.2 全量权限与风险目录

| 权限标识 | 中文名 | 风险级别 | 说明 |
|---|---|---|---|
| `kv:read` | 读取插件存储 | low | 读取本插件专属 `plugindata` 命名空间键值 |
| `kv:write` | 写入插件存储 | low | 写入/删除本插件专属 `plugindata` 命名空间键值 |
| `config:read` | 读取插件配置 | low | 读取 `PluginConfig:<ns>` 配置字典 |
| `config:write` | 修改插件配置 | medium | 修改 `PluginConfig:<ns>` 配置字典 |
| `storage:read` | 读取媒体库文件 | medium | 查看目录映射、列出媒体库文件、流式 Range 读取本地/115 文件 |
| `storage:write` | 写入媒体库文件 | **high** | 向本地媒体库、STRM 目录或 115 云盘写入白名单伴生文件（字幕/封面/NFO），以及调用受控本地刮削写回 NFO 与封面图片 |
| `storage:delete` | 删除已授权存储文件与目录 | **high** | **独立高危权限**：可在宿主已授权下载/媒体/转移根目录内执行受控文件/目录删除，或随整理记录联动删除源/目标/关联 STRM 文件；绝不默认授予，也不由 `storage:write` 隐式包含 |
| `storage:move` | 受控移动本地存储文件与目录 | **high** | **独立高危权限**：可在宿主已配置的下载根目录与整理/监控目录根之间受控移动本地文件或目录（支持 `dry_run`、同盘防覆盖 `rename` 与跨盘校验复制替换）；绝不默认授予，也不由 `storage:write` 或 `storage:delete` 隐式包含 |
| `media:recognize` | 媒体识别 | low | 调用宿主 NeoLex v2 词法与识别引擎 |
| `metadata:read` | 读取元数据 | low | 复用宿主 TMDB 缓存与代理查询影视详情 |
| `net:fetch` | 外发公网 HTTP 请求 | medium | 通过宿主受 SSRF 保护的外网代发网关向公网地址发起 HTTP 请求（支持自定义方法、请求头与请求体，不携带站点 Cookie） |
| `transfer:read` | 读取整理历史 | low | 按游标或过滤条件查询整理历史与上云安全锁 |
| `transfer:write` | 删除整理历史记录 | **high** | 删除整理历史记录；当 `delete_src=true`、`delete_dest=true` 或 `delete_strm=true` 时，必须**同时**具备 `storage:delete` 权限 |
| `site:read` | 读取站点摘要 | low | 读取脱敏站点 ID/名称/域名/脱敏地址/启用态（严禁含 Cookie/UA/Token/URL 凭据与查询参数） |
| `site:userdata:read` | 读取站点用户统计 | low | **独立只读权限**（不由 `site:read` 隐式包含）：读取当前受管站点脱敏后的最新每站点用户统计快照与刷新状态（不含 Cookie/Passkey/Token/API Key/UA/代理/站内信正文/原始错误），也是订阅 `site.userdata.refreshed` 事件的必需权限 |
| `site:userdata:refresh` | 触发刷新站点用户统计 | **high** | **独立高危权限**（绝不默认授予，不由 `site:userdata:read`/`site:read`/`site:fetch` 隐式包含）：受控触发宿主刷新指定或全部已启用非公开站点的用户统计（受冷却限流、并发合并与并发度上限保护，返回严格脱敏摘要） |
| `site:fetch` | 代表站点发起受控请求 | **high** | 允许宿主代为向已配置站点域名或可信站点 API 发起受控 HTTP 请求并自动注入站点凭据与代理（凭据永不出宿主） |
| `downloader:read` | 读取下载器状态 | medium | 获取下载器任务快照与磁盘空间 |
| `downloader:write` | 操作下载器任务 | **high** | 删除下载器种子及可选本地文件 |
| `mediaserver:read` | 读取媒体服务器 | medium | 读取 Emby/Jellyfin 服务器与媒体库目录、库内条目与图片标签摘要、条目图片原始字节（≤8 MiB）及 Emby 用户列表 |
| `mediaserver:write` | 操作媒体服务器 | medium | 刷新媒体库路径/条目/计划任务、管理 Emby 用户，以及受控上传 Emby/Jellyfin 媒体库主封面（≤20 MiB，按宿主约定复用本权限，不新增独立图片写权限位） |
| `subscribe:read` | 读取订阅列表 | low | 查询活跃订阅状态 |
| `subscribe:write` | 修改订阅 | medium | 新增/归档/删除订阅记录 |
| `user:read` | 读取本地用户 | medium | 获取本地用户摘要（不含密码哈希） |
| `user:write` | 修改本地用户 | **high** | 启停、改名或删除本地非超管用户 |
| `notify:send` | 发送通知消息 | medium | 经宿主向 Telegram/微信/Webhook 发信与编辑消息 |
| `event:emit` | 发送系统事件 | medium | 向宿主 EventBus 广播自定义/业务事件 |
| `ui:esm` | 加载自定义前端 | **high** | 加载插件自定义前端界面（`official`/`verified` 走 Shadow DOM，`community` 走 sandbox iframe） |
| `public:route` | 开放公开回调路由 | **high** | **独立高危权限**：允许外部系统免登录访问插件在 `http_proxy.public_routes` 中声明的公开 Webhook 回调路由（须自行校验自定义鉴权头或签名，绝不默认授予） |
| `plugin:call:<TargetID>` | 跨插件调用 | **high** | 调用指定目标插件的已导出 RPC 动作（**严禁通配符 `*`**） |

> **授权快照机制**：宿主将用户批准的权限持久化在 `systemconfig` 的 `PluginGrants:<id>`（含 `version`、`granted[]`、`granted_at`、`granted_by`）。运行期宿主能力桥校验「`manifest.yaml` 声明 ∩ 用户授权快照」。插件升级后若新增未授权权限，对应端点立即返回 `403`，插件列表呈现 `grant_status: "pending_grant"`（待授权），待管理员重新确认后自动生效。

### 2.3 宿主版本与 `min_core_version` 约定

- **正式版本口径**：MoviePilot-Neo-Go 正式版本遵循 `v1.0.x`（当前最新正式版 `v1.0.15`，下一目标正式版 `v1.0.16`）；未通过 `-ldflags` 注入版本号的裸编译与本地开发构建默认上报 `dev`（宿主与 `conformance` 对非 SemVer 的 `dev` 默认放行，便于本地调试）。
- **非 Tag 预发布构建**：`main` / `beta` / `Makefile` 在非正式 Tag 提交上构建时，由 `scripts/resolve_version.sh` 基于最近正式 Tag 自动递增 patch 位，上报下一目标版本的预发布号：
  - `beta` 通道：`v1.0.16-beta.<short_sha>`；
  - `main` / `latest` / `sha-only` / `Makefile` 本地构建：`v1.0.16-dev.<short_sha>`（若 `HEAD` 恰好位于正式版 Tag 且非强制 `beta` 通道，则直接上报该精确正式 Tag）。
- **SemVer 兼容性比较**：宿主按标准 SemVer 判定 `[min_core_version, max_core_version]`（预发布版严格小于同号正式版，即 `v1.0.15 < v1.0.16-0 < v1.0.16-beta.<sha> / v1.0.16-dev.<sha> < v1.0.16`；同时向下兼容历史 `-go` 发行形态后缀）：
  - 仅依赖已有正式版能力的插件，可声明对应正式版（如 `min_core_version: "1.0.15"`）或留空；
  - 依赖未发布新能力（仅在 `main`/`beta` 中可用）的插件，测试阶段可声明预发布下界（如 `min_core_version: "1.0.16-0"`）以放行 `v1.0.16-dev.<sha>` / `v1.0.16-beta.<sha>` 并拒绝旧正式版 `v1.0.15`，待目标正式版发布后正式上架再对齐为正式版号（如 `min_core_version: "1.0.16"`）；
  - 可选增强能力优先通过 `InitRequest.HostFeatures` 或 `GET /host/v1/capabilities` 运行时探测并优雅降级，避免为单个可选特性一刀切抬高 `min_core_version`。

---

## 3. 进程生命周期、环境变量与孤儿进程双保险

### 3.1 宿主注入的环境变量

| 环境变量 | 说明 |
|---|---|
| `MP_PLUGIN_ID` | 插件规范 `manifest.id` |
| `MP_PLUGIN_SOCKET` | 插件必须监听的 Unix Domain Socket 绝对路径（权限 `0600`） |
| `MP_HOST_SOCKET` | 宿主能力桥监听的 Unix Domain Socket 绝对路径 |
| `MP_HOST_TOKEN` | 每次拉起随机生成的 64 字符 Hex Scoped Token（调用宿主与校验入站均必填） |
| `MP_PLUGIN_DIR` | 插件安装目录绝对路径 |
| `MP_PLUGIN_DATA_DIR` | 插件私有持久化数据目录 `<CONFIG_DIR>/plugin_data/<id>`（升级/卸载默认保留） |
| `MP_PLUGIN_TEMP_DIR` | 插件临时目录 `<CONFIG_DIR>/plugin_tmp/<id>`（宿主启动时自动清理 24h 前旧文件） |
| `MP_CORE_VERSION` | 宿主核心版本（如 `v1.0.16`、`v1.0.16-beta.<sha>`、`v1.0.16-dev.<sha>` 或本地裸编译 `dev`） |
| `MP_PARENT_WATCH` | 值为 `stdin` 时，插件必须在 stdin 收到 EOF 时 ≤ 1 秒优雅退出；未设置时不得因 `/dev/null` 自杀 |
| `MP_PLUGIN_BIN_<NAME>` | `requires.binaries` 探测到的外部二进制绝对路径（如 `MP_PLUGIN_BIN_FFMPEG=/usr/bin/ffmpeg`） |

### 3.2 握手、心跳与停机时序

1. **启动与监听**：宿主拉起插件进程后（独占进程组 PGID，Linux 附加 `Pdeathsig=SIGKILL`，并写 `<runDir>/pids/<id>.json`），轮询插件 UDS `GET /_internal/health`（请求头 `X-Plugin-Token: <MP_HOST_TOKEN>`）。
2. **初始化**：健康握手返回 `{"ok": true}` 后，宿主发送 `POST /_internal/init`，载荷含 `plugin_id`、`storage_namespace`、`superuser`、`config`、`host_features` 与可选触发原因 `reason`（详见 4.0 节）。
3. **运行监控**：
   - 健康心跳默认每 `10s` 探测 `/_internal/health`，连续失败 `3` 次强杀重启；
   - 资源看门狗每 `15s` 采样整个进程组（含 ffmpeg 等子进程）RSS 总和，连续 `2` 次超出 `resources.max_memory_mb` 终止并计入崩溃计数；
   - 短时间连续崩溃 `3` 次进入 `circuit_open`（熔断标红），稳定运行 `30s` 后重置计数。
4. **优雅停机**：宿主调用 `POST /_internal/stop`，超时后向进程组发送 `SIGTERM` / `SIGKILL`。
5. **孤儿进程回收**：若宿主异常 `kill -9`，插件监听 `MP_PARENT_WATCH=stdin` 的 EOF 立即退出；宿主下次重启时读取 `<runDir>/pids/<id>.json` 校验存活且可执行文件路径匹配后回收整个残余进程组。
6. **日志接入**：插件 `stdout`/`stderr` 自动按行汇入宿主 NeoLog v2 专属板块 `plugin:<id>`；推荐输出单行 JSON `{"level":"INFO","msg":"...","fields":{...}}`。

### 3.3 配置热更新与 `/_internal/init` 同步调用契约

除进程启动握手外，宿主在运行期也会向插件同步下发 `POST /_internal/init`（例如管理员保存插件配置触发热更新，以及并发写入后的配置收敛同步）：

- **固定 `30s` 同步超时预算**：运行期配置热更新与配置收敛调用 `/_internal/init` 受宿主固定超时预算 `DefaultInternalCallTimeout = 30s` 约束（进程冷启动握手阶段的 `/_internal/init` 为 `5s`），该预算作为防止插件阻塞宿主管理链路的健康护栏保持不变。
- **可能与在途长动作并发到达**：`Init` 可能在插件执行在途长耗时动作期间随时到达（例如手动或定时触发的 `/run` 等包含网络 I/O、媒体扫描或外部接口调用的长任务）。
- **轻量化临界区与锁粒度分离（必备契约）**：
  - 插件必须将 `Init` 临界区保持轻量化，仅执行配置解析、参数校验、内存状态更新及动态调度器/定时器重注册，避免在 `Init` 内执行长耗时阻塞 I/O；
  - **严禁在 `Init` 内等待与在途长动作共享的粗粒度互斥锁**；插件应将「配置状态锁」（短持，仅保护配置快照与运行参数读写）与「长动作执行锁」（保护长任务串行/单飞）分离，让在途长动作基于独立快照运行，同时保证 `Init` 可在短时间内完成热更新切换。
- **超时后果与收敛语义**：若 `Init` 因等待在途长动作锁超过 `30s`，宿主配置保存接口将返回超时错误（视并发写入、回滚或进程恢复路径，配置可能已落盘并在后续收敛同步或插件重启时再次触发 `Init`）。遵循配置锁与长动作执行锁分离，是保障插件配置热更新可用性与运行态一致性的必备契约。

---

## 4. 插件侧 UDS 服务端端点契约

插件监听 `MP_PLUGIN_SOCKET`，所有内部端点必须校验 `X-Plugin-Token`（`/_proxy/*` 校验 `X-MP-Plugin-Token`）：

| 方法与路径 | 说明 |
|---|---|
| `GET /_internal/health` | 必需。返回 `{"ok":true,"plugin_id":"...","version":"...","enabled":true,"uptime_sec":12,"sidebar_nav":[...],"cron_jobs":[...]}` |
| `POST /_internal/init` | 必需。接收 `InitRequest`，返回 `InitResponse`（运行期热更新与配置收敛同步调用受 `30s` 预算约束，严禁等待长动作互斥锁，详见 3.3 节） |
| `POST /_internal/stop` | 必需。释放资源并返回 `{"success":true}` 后退出 |
| `GET /_internal/ui-schema` | 可选。返回声明式 JSON UI Schema |
| `POST /_internal/event` | 可选。接收宿主转发的 `PluginEvent`（见第 6 节） |
| `POST /_internal/cron/{job_id}` | 可选。触发声明的 Cron 任务 |
| `POST /_internal/hook/auth` | 可选。同步登录拦截（800ms 硬超时熔断放行） |
| `POST /_internal/hook/subscribe` | 可选。同步订阅拦截（800ms 硬超时熔断放行） |
| `POST /_internal/hook/transfer-rename` | 可选。同步链式整理重命名 Hook（800ms 硬超时熔断跳过，对应 `hooks: [transfer.rename]` 与能力标识 `hook.transfer_rename.v1`） |
| `POST /_internal/hook/episode-remap` | 可选。同步批量季集映射修正 Hook（单批 `max(HookTimeout, 2s)` 超时熔断跳过，详见 4.1 节） |
| `POST /_internal/hook/subscribe-completion-check` | 可选。同步链式订阅完成否决 Hook（默认 `3s` 超时 fail-open，对应 `hooks: [subscribe.completion_check]` 与 `hook.subscribe_completion_check.v1`，详见 4.2 节） |
| `POST /_internal/hook/subscribe-episodes-refresh` | 可选。同步链式订阅总集数刷新 Hook（默认 `3s` 超时 fail-open，对应 `hooks: [subscribe.episodes_refresh]` 与 `hook.subscribe_episodes_refresh.v1`，详见 4.2 节） |
| `POST /_internal/hook/resource-selection` | 可选。同步链式候选资源准入过滤/重排 Hook（默认 `3s` 超时 fail-open，对应 `hooks: [resource.selection]` 与 `hook.resource_pipeline.v1`，详见 4.2 节） |
| `POST /_internal/hook/resource-submit` | 可选。同步链式下载提交前拦截 Hook（默认 `3s` 超时 fail-open，对应 `hooks: [resource.submit]` 与 `hook.resource_pipeline.v1`，详见 4.2 节） |
| `POST /_internal/hook/resource-download` | 可选。同步链式下载触发前回调 Hook（默认 `3s` 超时 fail-open，对应 `hooks: [resource.download]` 与 `hook.resource_pipeline.v1`，详见 4.2 节） |
| `POST /_internal/hook/transfer-intercept` | 可选。同步链式整理前拦截/旧目标清理 Hook（默认 `3s` 超时 fail-open，对应 `hooks: [transfer.intercept]` 与 `hook.transfer_intercept.v1`，详见 4.2 节） |
| `POST /_internal/hook/plugin-data-reset` | 可选。插件数据重置/清除卸载前发往目标插件自身的同步前置 Hook（默认 `5s` 超时 fail-open，对应 `hooks: [plugin.data.reset]` 与 `hook.plugin_data_reset.v1`，详见 4.2 节） |
| `POST /action/workflow/{action_id}` | 声明 `workflow_actions` 时必需（可通过 `workflow_actions[].action` 覆盖路径）。在插件 `HandleAction` 中处理，接收 `{"action_id":"...","params":{...},"context":{...}}`，返回 JSON 对象 |
| `POST /action/mcp/{tool_name}` | 声明 `mcp_tools` 时必需（可通过 `mcp_tools[].action` 覆盖路径）。在插件 `HandleAction` 中处理，接收 MCP 工具 `arguments` JSON 并透传 `X-MP-Actor`/`X-MP-Role`，返回结构化 JSON 结果 |
| `POST /action/{export_action}` | 声明 `exports` 时必需。跨插件 RPC 入口（经 `HandleAction` 路由），请求头含 `X-MP-Caller-Plugin` 与 `X-MP-Call-Depth` |
| `ANY /action/{path...}` | JSON Action 路由（由 `/api/v1/plugin/{id}/action/{path...}` 转发）；默认仅限管理员且常规超时 60s，可通过 `manifest.action_routes` 按路径前缀显式放宽 `min_role: user` 或声明 `timeout_seconds`（1~600s，详见 7.3 节），宿主剥离入站伪造头后注入 `X-MP-Actor`、`X-MP-Role` 与 `X-MP-Is-Superuser` |
| `ANY /_proxy/{rest...}` | `http_proxy.enabled: true` 时的透明流式反代入口（支持 `multipart/form-data`、Range、文件下载等） |
| `POST/GET/HEAD /_public{path}` | `http_proxy.public_routes` 的公开 Webhook 回调入口（与 `/_proxy/*` 和 `/action/*` 彻底路径隔离；Go SDK 实现 `PublicRoutePlugin` 接口即可接入，详见 7.4 节） |

### 4.0 初始化契约与触发原因（`POST /_internal/init`）

宿主在进程启动、配置热更新、配置收敛重发与显式重载等时机向插件发送 `POST /_internal/init`（载荷为 `pluginsdk.InitRequest`）。`InitRequest.reason`（JSON 字段 `reason`，`omitempty`）用于向插件透传本次 `Init` 的触发来源：

| `reason` 值 | Go SDK 常量 | 触发场景 |
|---|---|---|
| `"startup"` | `pluginsdk.InitReasonStartup` | 插件子进程首次拉起、手动启动（`StartPlugin` / `StartAll`）、全新安装后首次启动、看门狗崩溃退避拉起 |
| `"user_save"` | `pluginsdk.InitReasonUserSave` | 管理员通过宿主 API / Web / MCP 保存配置（`PUT /api/v1/plugin/{id}` → `SavePluginConfig*`）触发的热更新 |
| `"config_convergence"` | `pluginsdk.InitReasonConfigConvergence` | 热更新 `Init` 期间（或失败后被并发写超越时）检测到插件通过 `PUT /host/v1/config` 回写了与当轮不同的配置，宿主为使运行态（`enabled`、`sidebar_nav`、`cron_jobs` 等）与最新落盘配置收敛一致而自动补发的 `Init`（最多追赶 3 轮） |
| `"reload"` | `pluginsdk.InitReasonReload` | 管理员显式热重载（`ReloadPlugin`）、数据重置重启（`ResetPlugin`）、热升级替换重启、版本回滚重启或坏配置热更新失败后的回滚恢复重启 |
| `""`（空字符串） | — | 旧版宿主未透传该字段时的兼容缺省值 |

> **幂等与 `onlyonce` 收敛契约（必读）**：
> - 插件在 `Init` 内通过 `PUT /host/v1/config` 回写配置（例如消费一次性开关 `onlyonce=true` 并复位落盘 `onlyonce=false`，或执行配置迁移）后，宿主检测到持久化配置发生变化，会以 `reason="config_convergence"` 再次调用 `Init` 以收敛运行态；若回写内容与当轮配置等价则自动短路，不再重复调用。
> - **插件必须保证 `Init` 幂等**：收到 `reason == pluginsdk.InitReasonConfigConvergence` 时，应应用最新配置并返回准确的 `Enabled`/`SidebarNav`/`CronJobs`，**切勿在该轮误取消同轮 `user_save` 刚刚安排的一次性任务（`onlyonce`）**，也不要重复回写已复位的配置字段。
> - **向后兼容**：无需区分触发原因的插件可直接忽略 `reason`；需兼容旧版宿主（`req.Reason == ""`）时，仅在 `req.Reason == pluginsdk.InitReasonConfigConvergence` 时跳过取消一次性任务，或在空值下保留幂等兜底。

### 4.1 同步 Hook 契约：`episode.remap`（`POST /_internal/hook/episode-remap`）

`episode.remap` 用于在搜索、RSS、订阅与整理链路中，由外挂插件对剧集/番剧的季号与集号进行批量同步修正（如将连续放送番剧的绝对集号重映射到目标季集，或拆分跨季合集包）。

> **声明方式与权限模型**：
> - 插件仅需在 `manifest.yaml` 的 `hooks` 中声明 `episode.remap`（沿用现有 `manifest.hooks` 机制，**无需且不存在**额外 `hook:episode.remap` 权限项）；若插件内部需要调用宿主元数据或下载上下文能力桥，再按最小权限原则单独声明对应只读权限（如 `metadata:read`、`downloader:read`）。
> - 宿主通过 `InitRequest.host_features` 与 `GET /host/v1/capabilities` 宣告能力标识 `hook.episode_remap.v1`（Go SDK 常量 `pluginsdk.HostFeatureEpisodeRemapHook`）。
> - 若同期使用 `transfer.rename`（`POST /_internal/hook/transfer-rename`，能力标识 `hook.transfer_rename.v1`），两者同样遵循 `manifest.hooks` 声明、按 `manifest.order` 升序链式执行与超时熔断跳过原则。

#### 批量请求体：`EpisodeRemapRequest`

```json
{
  "scene": "transfer",
  "items": [
    {
      "index": 0,
      "title": "Sample.Anime.S01E13.1080p.WEB-DL.mkv",
      "subtitle": "第13话",
      "path": "/downloads/Sample.Anime.S01E13.1080p.WEB-DL.mkv",
      "media_type": "电视剧",
      "tmdb_id": 12345,
      "tvdb_id": 67890,
      "imdb_id": "tt1234567",
      "douban_id": "34567890",
      "bangumi_id": "400001",
      "media_title": "示例番剧",
      "year": "2025",
      "subscribe_id": 42,
      "target_season": 2,
      "episode_group": "",
      "publish_time": "2025-04-06T12:00:00Z",
      "begin_season": 1,
      "end_season": 1,
      "season_list": [1],
      "begin_episode": 13,
      "end_episode": 13,
      "episode_list": [13],
      "total_episode": 1
    }
  ]
}
```

| 字段 | 类型 | 说明 |
|---|---|---|
| `scene` | `string` | 触发场景枚举（空值时宿主默认按 `"search"` 处理）：<br>- `"search"`：主动搜索候选解析阶段<br>- `"rss"`：RSS 定时刷新候选解析阶段<br>- `"subscribe"`：订阅搜索、订阅匹配与追更阶段<br>- `"transfer"`：自动整理、手动整理、整理预览、目录监控整理、工作流整理与 MCP 整理阶段<br>- `"recognize"`：独立识别阶段（协议保留枚举） |
| `items` | `EpisodeRemapItem[]` | 待修正候选/文件列表（宿主单批最多发送 `200` 条，超量自动分片串行请求） |
| `items[].index` | `int` | 批次内条目的唯一索引，响应体必须原样回传用于精确回写 |
| `items[].title` | `string` | 原始种子标题或待整理文件名 |
| `items[].subtitle` | `string` | 可选，种子副标题或上下文提示 |
| `items[].path` | `string` | 可选，整理场景下的待整理源路径 |
| `items[].media_type` | `string` | 可选，规范媒体类型（如 `电视剧` / `电影`） |
| `items[].tmdb_id` / `tvdb_id` | `int` | 可选，已识别的 TMDB / TVDB 数值 ID |
| `items[].imdb_id` / `douban_id` / `bangumi_id` | `string` | 可选，已识别的 IMDb / 豆瓣 / Bangumi 标识 |
| `items[].media_title` / `year` | `string` | 可选，已识别标准作品名与首播年份 |
| `items[].subscribe_id` | `int64` | 可选，关联订阅 ID |
| `items[].target_season` | `*int` | 可选，当前订阅或整理请求的目标季号（支持 `0` 表示特别篇） |
| `items[].episode_group` | `string` | 可选，关联剧集组 ID |
| `items[].publish_time` | `string` | 可选，种子或候选发布时间 |
| `items[].begin_season` / `end_season` / `season_list` | `*int` / `int[]` | 可选，宿主当前已解析的起始季、结束季与季列表 |
| `items[].begin_episode` / `end_episode` / `episode_list` | `*int` / `int[]` | 可选，宿主当前已解析的起始集、结束集与集列表 |
| `items[].total_episode` | `int` | 可选，宿主当前统计的总集数 |

#### 批量响应体：`EpisodeRemapResponse`

```json
{
  "results": [
    {
      "index": 0,
      "updated": true,
      "source": "MyEpisodeRemapPlugin",
      "begin_season": 2,
      "end_season": 2,
      "season_list": [2],
      "begin_episode": 1,
      "end_episode": 1,
      "episode_list": [1],
      "total_episode": 1,
      "segments": [
        { "season": 2, "episodes": [1] }
      ],
      "skip": false
    }
  ]
}
```

| 字段 | 类型 | 说明 |
|---|---|---|
| `results` | `EpisodeRemapResult[]` | 仅需返回实际修正的条目；未修正条目可省略或设置 `updated: false` |
| `results[].index` | `int` | 对应请求中的 `items[].index`；未命中或 `updated: false` 时宿主自动忽略 |
| `results[].updated` | `bool` | 是否应用本次修正 |
| `results[].source` | `string` | 可选，修正来源标识（留空时宿主自动补填为插件 `manifest.id`） |
| `results[].begin_season` / `end_season` / `season_list` | `*int` / `int[]` | 修正后的季号范围或季列表（宿主自动双向互推归一化） |
| `results[].begin_episode` / `end_episode` / `episode_list` | `*int` / `int[]` | 修正后的集号范围或集列表（宿主自动双向互推归一化） |
| `results[].total_episode` | `*int` | 可选，修正后的总集数（未显式提供时按归一化 `episode_list` 或 `segments` 总集数自动推导） |
| `results[].segments` | `EpisodeRemapSegment[]` | 可选，跨季结构化片段（每项 `{season, episodes[]}`，如 S01E01-E24 拆分为 S01E01-E12 与 S02E01-E12）；存在有效 `segments` 时优先级高于标量字段，若存在 `target_season` 且命中某片段则收敛到目标季，同时保留完整跨季映射表 |
| `results[].skip` | `bool` | 可选，为 `true` 时表示跳过该候选（如订阅/搜索链路主动排除不匹配的错季候选） |

#### 宿主执行语义、超时熔断、链式叠加与防二次偏移规则

1. **零开销快路径**：无运行中声明 `episode.remap` 的插件时，宿主 O(1) 直接返回空结果，不发起任何 UDS I/O。
2. **分片与超时预算**：宿主按单批上限 `200` 条自动分片调用，单批超时预算为 `max(HookTimeout, 2s)`（宿主默认 `HookTimeout = 800ms`，故默认单批硬超时 `2s`），并始终尊重上游 `ctx` 截止时间。
3. **失败静默回退**：单插件超时、UDS 通信失败、返回非 `2xx`、`404`/`405` 或解析异常时，宿主仅写入 `WARN` 日志并立即熔断跳过该插件（保留上游已完成修正），绝不阻塞搜索/RSS/订阅/整理主流程；Go SDK `pluginsdk.EpisodeRemapPlugin` 返回 `err != nil` 时同样静默返回空 `EpisodeRemapResponse{}`。
4. **数值护栏与归一化（`NormalizeEpisodeRemapResult`）**：季号与集号允许 `0`（S00/E00 特别篇），硬上限 `5000`；负数或越界数值自动清洗丢弃，所有字段均无有效变更时回退为 `updated: false`。
5. **多插件链式执行与部分字段叠加（`MergeEpisodeRemapResult`）**：
   - 多插件按 `manifest.order` 升序、同序按 `manifest.id` 字典序稳定串行执行；
   - 上游插件产生有效修正后，宿主立即将最新季集回写到当前批输入上下文并透传给下游插件；
   - 若下游插件仅修正集维度（或仅修正季维度），宿主通过 `MergeEpisodeRemapResult` 自动继承上游已修正的另一维度，防止下游部分修正覆盖丢失上游成果；若下游返回 `skip: true` 或非空 `segments`，则以下游决策为准并保留非空 `source`。
6. **防 `EpisodeOffset` 二次偏移**：经 `episode.remap` 插件修正的候选/文件会被标记 `EpisodeRemapped = true`；在订阅匹配与自动整理链路中，已修正的条目会自动跳过订阅配置的 `EpisodeOffset` 偏移公式，避免插件修正后再被二次偏移导致集号错位。

Go SDK 服务端接入示例：

```go
func (p *MyPlugin) OnEpisodeRemap(ctx context.Context, req pluginsdk.EpisodeRemapRequest) (pluginsdk.EpisodeRemapResponse, error) {
	var results []pluginsdk.EpisodeRemapResult
	for _, item := range req.Items {
		if item.TMDBID == 12345 && item.BeginEpisode != nil && *item.BeginEpisode > 12 {
			s := 2
			e := *item.BeginEpisode - 12
			results = append(results, pluginsdk.EpisodeRemapResult{
				Index:        item.Index,
				Updated:      true,
				BeginSeason:  &s,
				BeginEpisode: &e,
			})
		}
	}
	return pluginsdk.EpisodeRemapResponse{Results: results}, nil
}
```

### 4.2 核心同步链式钩子契约（Phase 3：订阅、资源管道、整理拦截与数据重置）

以下 7 个同步钩子 100% 沿用 `manifest.hooks` 声明机制，按 `manifest.order` 升序、同序按 `manifest.id` 字典序确定性串行执行（`plugin.data.reset` 仅面向被重置目标插件自身调用），通过 `InitRequest.host_features` 与 `GET /host/v1/capabilities` 宣告能力标识：

| Hook 名称 | 端点 | 宿主特性标识 | Go SDK 可选接口 | 默认单插件超时 |
|---|---|---|---|---|
| `subscribe.completion_check` | `POST /_internal/hook/subscribe-completion-check` | `hook.subscribe_completion_check.v1` | `SubscribeCompletionCheckPlugin` | `3s` |
| `subscribe.episodes_refresh` | `POST /_internal/hook/subscribe-episodes-refresh` | `hook.subscribe_episodes_refresh.v1` | `SubscribeEpisodesRefreshPlugin` | `3s` |
| `resource.selection` | `POST /_internal/hook/resource-selection` | `hook.resource_pipeline.v1` | `ResourceSelectionPlugin` | `3s` |
| `resource.submit` | `POST /_internal/hook/resource-submit` | `hook.resource_pipeline.v1` | `ResourceSubmitPlugin` | `3s` |
| `resource.download` | `POST /_internal/hook/resource-download` | `hook.resource_pipeline.v1` | `ResourceDownloadPlugin` | `3s` |
| `transfer.intercept` | `POST /_internal/hook/transfer-intercept` | `hook.transfer_intercept.v1` | `TransferInterceptPlugin` | `3s` |
| `plugin.data.reset` | `POST /_internal/hook/plugin-data-reset` | `hook.plugin_data_reset.v1` | `PluginDataResetPlugin` | `5s` |

#### 通用执行、超时 fail-open 与防死锁约定

1. **零开销快路径**：无运行中声明对应 Hook 的插件时，宿主 O(1) 返回默认放行结果，零 UDS I/O。
2. **严格锁外调用（防自死锁）**：
   - 宿主绝不在持有 `SubLock`、`PathMutex`/`srcMutex` 或长数据库事务期间发起跨进程插件 HTTP RPC；
   - 订阅归档与总集数刷新均遵循「读取脱敏快照 → 释放锁并锁外调用同步钩子 → 重新持锁二次核验后落盘」两阶段协议，插件可在钩子回调中安全反向调用 `/host/v1/subscribes/*`、`PUT /host/v1/subscribes/{id}` 或 `/host/v1/storage/delete-file` 而绝不发生自死锁；
   - `transfer.intercept` 在获取整理路径互斥锁之前触发，允许插件在返回放行前先经 `HostClient` 清理旧目标文件。
3. **超时与异常 fail-open**：单插件超时、网络错误、`404`/`405`、非 `2xx` 或返回非法 JSON 时，宿主记录 `WARN` 日志并跳过当前插件继续执行后续链条，绝不阻断或拖垮主业务链路。
4. **严格脱敏与防篡改红线**：所有钩子入参均自动剥离 `Enclosure`、`PageURL`、原始 `.torrent` 字节、Cookie、Passkey、站点私有域名与内网 IP；`resource.selection` 宿主**仅接受原候选 `candidate_id` 的过滤与重排**，任何伪造或未知 ID 一律丢弃并记告警。

#### 各钩子协议与业务语义

1. **`subscribe.completion_check`（订阅完成否决）**：
   - **触发点**：订阅在入库回消、媒体库对齐或搜索前库查重中即将标记完成并归档至 `subscribehistory` 之前（锁外调用）。
   - **请求 (`SubscribeCompletionCheckRequest`)**：`subscribe`（`SubscribeLifecycleEventData`）、`mediainfo`（脱敏媒体与连载状态摘要）、`trigger`、`total_episode`/`start_episode`/`lack_episode`/`completed_episodes`/`missing_episodes`/`best_version`/`best_version_satisfied`/`top_tier_reached`/`all_collected`。
   - **响应 (`SubscribeCompletionCheckResponse`)**：`cancel`（bool）、`source`、`reason`、`next_state`（仅白名单允许 `""` / `"P"` / `"S"`，非法值记告警并忽略）。首个返回 `cancel=true` 的插件即短路否决本次归档；若指定了合法且与当前不同的 `next_state`，宿主持锁安全落库并发布 `subscribe.modified`。
2. **`subscribe.episodes_refresh`（总集数刷新）**：
   - **触发点**：订阅总集数定时刷新、进重算、搜索前刷新与完成前刷新路径（锁外调用）。
   - **请求 (`SubscribeEpisodesRefreshRequest`)**：`subscribe`、`trigger`、`total_episode`（多插件串行时可见前序已接受值）、`resolved_total_episode`、`manual_total_episode`、`series_status`、`source`/`reason`。
   - **响应 (`SubscribeEpisodesRefreshResponse`)**：`override`（bool）、`total_episode`（`*int`）、`source`、`reason`、`lease_hours`（可选 `1–168` 小时）。宿主强制校验 `1 <= total_episode <= 5000` 并遵循 `manual_total_episode` 边界；合法覆写统一由宿主落库 `total_episode`、重算缺集并在非受保护 `note` 元数据中记录来源/租约提示。
3. **`resource.selection`（候选资源准入与重排）**：
   - **触发点**：订阅筛选与折叠完成后、最终提交下载前。
   - **请求 (`ResourceSelectionRequest`)**：`subscribe`、`trigger`、`version_id`、`target_episodes`、`candidates[]`（仅含稳定 `candidate_id`、脱敏标题/描述/站点名、纯 `info_hash`、季集、标注总集数、体积、做种数、合集与优先级/版本摘要）。
   - **响应 (`ResourceSelectionResponse`)**：支持 `reject_ids`（`map[string]string`）、`reject_list`（`[{candidate_id, reason}]`）与 `selected_ids`（保留并重排的合法 ID 子集）。多插件串行执行时，后一插件只看到前序过滤重排后的存活候选。
4. **`resource.submit`（下载器提交前拦截）**：
   - **触发点**：下载分发器拿到真实预解析 `info_hash` 之后、向下载器调用 `AddTorrent` 之前。
   - **请求 (`ResourceSubmitRequest`)**：`subscribe_id`、`downloader`、`info_hash`、`title`、`description`、`site_name`、`media_type`、`tmdb_id`、`year`、`season`、`episodes`、`save_path`、`size`、`version_id`、`content_variant`、`best_version`、`is_season_pack`、`encoded_priority`。
   - **响应 (`ResourceSubmitResponse`)**：`cancel`、`source`、`reason`。首个 `cancel=true` 即短路跳过下单，不建在途租约也不计入坏种黑名单。
5. **`resource.download`（下载触发前回调）**：
   - **触发点**：通过 `resource.submit` 之后、正式触发下载提交之前。
   - **请求 (`ResourceDownloadRequest`)**：`has_hash`、`info_hash`、`subscribe_id`、`downloader`、`save_path`、`best_version`、`encoded_priority`、`is_upgrade`、`is_season_pack` 及脱敏媒体摘要。
   - **响应 (`ResourceDownloadResponse`)**：`cancel`、`source`、`reason`、`mark_pending`（bool；`cancel=false` 且关联有效订阅时，宿主在安全锁内将订阅置为 `P` 待定态并广播 `subscribe.modified`）。
6. **`transfer.intercept`（媒体整理转移前拦截）**：
   - **触发点**：本地硬链/复制/移动、云盘上传/秒传/改名移动或 STRM 整理执行实际转移前（锁外调用）。
   - **请求 (`TransferInterceptRequest`)**：`src`、`dest`、`src_storage`、`dest_storage`、`mode`、`media_type`、`tmdb_id`、`title`、`year`、`season`、`episodes`、`download_hash`、`subscribe_id`、`file_size`、`version_id`、`overwrite_mode`。
   - **响应 (`TransferInterceptResponse`)**：`cancel`、`source`、`reason`。返回 `cancel=true` 时中止本次整理且不拉黑种子；返回 `cancel=false` 时继续后续转移。
7. **`plugin.data.reset`（插件数据重置前置回调）**：
   - **触发点**：管理员调用 `POST /api/v1/plugin/{id}/reset` 或执行带数据清理的卸载（`purge_data=true`）清空插件配置与 KV 数据之前。
   - **请求 (`PluginDataResetRequest`)**：`plugin_id`、`storage_namespace`、`reset_scope`（`reset` \| `uninstall_purge`）、`reason`。仅向声明该 Hook 且处于运行态的**目标插件自身**发送，默认严格 `5s` 超时。
   - **响应 (`PluginDataResetResponse`)**：`ok`、`message`、`restored_count`。无论插件返回成功、错误还是超时，宿主均记录日志并继续完成数据清空与后续步骤，绝不阻断管理员操作。

### 4.3 声明式与动态定时任务（Cron）语义与校验契约

宿主内置的插件定时调度器（覆盖 `manifest.yaml` 中的静态 `cron_jobs` 与 `/_internal/init`、`/_internal/health` 上报的动态 `cron_jobs`）**仅支持单一标准 5 段 Vixie Cron 语义**（`min hour dom mon dow`）：

| 字段 | 范围 | 支持的英文缩写（大小写不敏感） | 步长上限 | 说明 |
|---|---|---|---|---|
| 第 1 段：分钟 (`min`) | `0..59` | 无 | `1..59` | 拒绝 `*/0`、`*/60` 等非法步长 |
| 第 2 段：小时 (`hour`) | `0..23` | 无 | `1..23` | 拒绝 `*/24` |
| 第 3 段：日期 (`dom`) | `1..31` | 无 | `1..30` | 拒绝 `last`、`L`、`W`、`?` |
| 第 4 段：月份 (`mon`) | `1..12` | `jan`..`dec` | `1..11` | 支持单值、逗号列表、范围（如 `jan-mar`）与步长（如 `jan-dec/3`），禁止混用名称与数字（如 `jan-3`） |
| 第 5 段：星期 (`dow`) | `0..7` | `sun`..`sat` | `1..6` | **`0` 与 `7` 均代表周日**，`1`=周一…`6`=周六；支持 `mon-fri`、`sat-sun`、`fri-sun` 等英文范围（右端 `sun` 折算为 `7`），禁止混用名称与数字（如 `mon-5`） |

- **DOM / DOW 组合语义**：当第 3 段（`dom`）与第 5 段（`dow`）均为非通配（非 `*`）时，严格遵循标准 Vixie Cron **逻辑或（OR）**语义（满足任一条件即触发）。
- **不支持 APScheduler 3.x 特有语义**：宿主**不提供** APScheduler 3.x 兼容模式，不支持 `0=周一`、`DOM/DOW AND` 与日期关键字 `last`；从 MoviePilot V3 移植插件时，需在插件侧自行转换为标准 5 段 Vixie 表达式（可调用 `pluginsdk.ValidateCronExpr` 预校验）。
- **注册/更新严格报错与三态约定**：
  - `InitResponse.CronJobs` / `HealthResponse.CronJobs` 遵循三态语义：`nil` 保留现有调度；`[]CronJobSpec{}` 显式清空动态调度；非空切片覆盖调度。
  - `manifest.yaml` 静态清单加载/重载，以及 `/_internal/init`（启动与配置热更新）动态注册/更新 `CronJobs` 时，若包含空表达式、空/重复 `id` 或非法 5 段表达式，宿主**立即返回包含 `job_id` 与具体错误原因的错误**（配置热更新自动回滚旧配置），不静默吞错入表。
  - `/_internal/health` 周期/即时心跳上报非法非空表达式时，宿主拒绝覆盖既有调度表并记录去重告警；调度扫描兜底路径遇解析失败亦会记录去重/限频告警日志（不再静默跳过）。

---

## 5. 宿主侧能力桥端点总表（`/host/v1/*`）

通过 `MP_HOST_SOCKET`（Unix Domain Socket）访问，所有请求必须携带 `X-Plugin-Token: <MP_HOST_TOKEN>`。旧版 `/host/*` 已完全移除。

### 5.0 宿主运行时能力探测（推荐用于向下兼容优雅降级）

| 端点 | Go SDK 方法 | 所需权限 | 说明 |
|---|---|---|---|
| `GET /host/v1/capabilities` | `HostClient.GetHostCapabilities` / `HasHostFeature` | 无（仅需合法 `X-Plugin-Token`） | 返回当前宿主 `core_version`、`api_version`、已装配的 `features` 特性标识清单（如 `downloader.control.v1`、`downloader.delete_guard.v1`、`downloader.trackers.v1`、`downloader.file_selection.v1`、`downloader.transfer.warning_code.v1`、`downloader.tag_inventory.v1`、`downloader.sync_changes.v1`、`downloader.files.v1`、`downloader.add.skip_system_tags.v1`、`hook.episode_remap.v1`、`hook.transfer_rename.v1`、`hook.subscribe_completion_check.v1`、`hook.subscribe_episodes_refresh.v1`、`hook.resource_pipeline.v1`、`hook.transfer_intercept.v1`、`hook.plugin_data_reset.v1`、`media.recognize.v1`、`media.recognize.identity.v1`、`media.scrape.local.v1`、`metadata.tmdb_episodes.v1`、`metadata.tmdb_episode_group.v1`、`metadata.release_date.v1`、`metadata.search.imdb.v1`、`download.context.v1`、`net.fetch.v1`、`net.fetch.put.v1`、`net.fetch.no_redirect.v1`、`net.fetch.response_headers.v1`、`net.fetch.cookies.v1`、`net.fetch.redirect_location.v1`、`site.fetch.api.v1`、`site.summary_url.v1`、`site.userdata.v1`、`site.userdata_status.v1`、`site.userdata_refresh.v1`、`subscribe.skip_notify.v1`、`subscribe.mutation.v1`、`subscribe.rollback_episodes.v1`、`subscribe.resolve_missing.v1`、`subscribe.crud.v1`、`subscribe.candidate_evidence.v1`、`storage.delete.v1`、`storage.move.v1`、`transfer.history_delete.v1`、`transfer.history_delete_guard.v1`、`transfer.history_context.v1`、`transfer.history_filter_identity.v1`、`history.read.v1`、`history.media_identity.v1`、`event.download_added.context.v1`、`event.media_scraped.details.v1`、`event.transfer_complete.context.v1`、`library.lite.v1`、`mediaserver.refresh.v1`、`mediaserver.exists.libraries.v1`、`mediaserver.library_media.v1`、`mediaserver.library_artwork.write.v1`、`ui.esm_css.v1`、`ui.directory_picker.v1`、`plugin.action_min_role.v1`、`plugin.action_timeout.v1`、`plugin.public_routes.v1`、`plugin.commands.v1`、`notify.structured.v1`、`notify.plugin_types.v1`）、本插件当前已获授权的 `granted_permissions` 以及公开回调路径前缀 `public_route_prefix`（`"/api/v1/plugin/public/"`）。宿主同时会在 `POST /_internal/init` 的 `InitRequest.host_features` 中预先下发同一清单。对不支持该端点的老版本宿主，`GetHostCapabilities` 返回包装 `ErrUnsupportedCapability` 的错误，`HasHostFeature` 自动降级返回 `false`，使插件可在不抬高 `min_core_version` 的前提下优雅降级可选能力。 |

> **旧宿主不支持端点判定契约（`ErrUnsupportedCapability`）**：`HostClient` 中所有受控能力型方法（包括 `/host/v1/subscribes/*` 动作/CRUD/查询端点、`/host/v1/downloaders/{control,tags,add,transfer}`、`/host/v1/download/*`、`/host/v1/storage/delete-*`、`/host/v1/storage/move`、`/host/v1/transfer/*`、`/host/v1/sites/fetch*`、`/host/v1/library/*` 等）在遇到旧宿主不支持该能力端点（HTTP `405 Method Not Allowed`、`501 Not Implemented`、非宿主标准 JSON `APIResponse` 的路由级 `404`，或旧前缀兜底路由返回的未匹配路径 `404`）时，统一返回包装了 `pluginsdk.ErrUnsupportedCapability` 的错误链；调用方应直接使用 `errors.Is(err, pluginsdk.ErrUnsupportedCapability)`（或 `pluginsdk.IsUnsupportedCapability(err)`）判定并优雅降级（无需字符串匹配），亦可配合 `pluginsdk.IsHostStatus(err, ...)` 区分具体 HTTP 状态码。相反，宿主业务实体不存在返回的 JSON `404`（例如 `{"success":false,"message":"订阅不存在"}`）绝不会被误包装为 `ErrUnsupportedCapability`。

### 5.1 存储、KV 与配置

| 端点 | 所需权限 | 说明与约束 |
|---|---|---|
| `GET /host/v1/kv/{key}` | `kv:read` | 读取本插件命名空间 KV，返回 `{"key":"...","found":true,"value":...}` |
| `PUT /host/v1/kv/{key}` | `kv:write` | 写入 `{"value": ...}`（最大 8 MB） |
| `DELETE /host/v1/kv/{key}` | `kv:write` | 删除键 |
| `GET /host/v1/config` | `config:read` | 读取 `PluginConfig:<ns>` 字典 |
| `PUT /host/v1/config` | `config:write` | 保存插件配置字典（最大 4 MB；支持 `If-Match` / `X-Config-Revision` CAS；在 `Init` 内回写不同配置会触发宿主以 `reason="config_convergence"` 补发 `Init` 收敛运行态，详见 4.0 节） |

### 5.2 目录映射与文件存储（海拉鲁级能力）

| 端点 | 所需权限 | 参数 / 响应与安全约束 |
|---|---|---|
| `GET /host/v1/directories` | `storage:read` | 返回插件视角受控目录映射（仅路径与存储类型，无任何网盘凭据）：包含 `Directories` 中已启用的下载目录、本地/云端媒体库目录与 STRM 映射，并自动剔除 `/` 与宿主机系统/配置/数据库/插件等非法本地敏感根；同时将经过同等安全过滤且尚未被 `Directories` 覆盖的**已启用下载器本地 `save_path` 根路径**作为去重后的只读下载目录项补充暴露（`storage: "local"` + `download_path`，不伪造 `library_path`/`strm_path`/`monitor_type`），供插件目录选择器直接发现与 `storage/list`、`storage/read`、`storage/move` 对齐的可读本地根 |
| `GET /host/v1/storage/list?storage=local&path=...` | `storage:read` | 列出目录条目（`storage` 默认 `local`，云端仅支持已配置授权根目录的云盘如 `u115`/`u139`；**不支持 `storage=strm`**，传入 `storage=strm` 返回 `400`，本地 STRM 目录已统一纳入 `storage=local` 范围，未授权/未配置的云盘存储返回 `403`）。**本地白名单与安全硬约束（与 `storage/move` 对齐）**：`storage=local` 允许范围覆盖 `Directories` 中已启用的本地下载/媒体库/STRM 目录以及已启用下载器的本地保存根，在白名单构造阶段即自动剔除 `/`、系统敏感目录（`/etc`、`/proc`、`/sys`、`/var` 等）、宿主配置/数据库/插件目录及符号链接逃逸根（无有效根时 fail-closed 拒绝），同时阻断目标与子项中的敏感文件/目录及符号链接逃逸。**错误码语义**：无效/空/非绝对路径或目标非目录 → `400`；不在白名单/敏感路径/路径穿越 `..`/符号链接逃逸 → `403`（`ErrPolicyBlocked`，先于存在性判断以防 404 探测）；合法白名单内目录不存在 → `404` |
| `GET /host/v1/storage/read?storage=local&path=...` | `storage:read` | 流式读取文件内容，**完整支持 `Range` 请求头**（如音频抽轨调轴）。`storage=local` 复用与 `storage/list` 及 `storage/move` 一致的本地可读根目录白名单（覆盖已配置的本地下载/媒体库/STRM 目录与已启用下载器本地保存根，自动排除 `/` 与系统/配置/数据库/插件敏感目录，防符号链接逃逸）；**不支持 `storage=strm`**（返回 `400`，STRM 目录文件请使用 `storage=local`）。错误码语义同 `storage/list`：无效/空/非绝对路径或目标非普通文件 → `400`；不在白名单/敏感路径/路径穿越 `..`/符号链接逃逸 → `403`（`ErrPolicyBlocked`）；合法白名单内文件不存在 → `404`。当 `storage=u115` 时，宿主校验云盘授权根目录后返回/转发 5 分钟短时签名 Range 流（经 Neo-Warp / 宿主代理），**永不暴露 115 Cookie 或长期直链** |
| `POST /host/v1/storage/write` | `storage:write` | 写入字幕、封面、NFO 等伴生文件。支持 `multipart/form-data` 或 JSON（含 base64 `content`）指定 `target`（`library_local` \| `strm_dir` \| `cloud`）与 `path`。**安全护栏**：仅允许白名单扩展名（`.srt .ass .ssa .vtt .sup .sub .idx .jpg .png .webp .nfo`）、单文件 ≤ `20 MB`、拒绝 `..`、必须在已配置媒体库/STRM 根内；`target=cloud` 自动走宿主 115 限速上传队列 |
| `POST /host/v1/storage/delete-file` | `storage:delete` | 受控删除已授权根目录内的单个文件（能力标识 `storage.delete.v1`，`HostClient.DeleteStorageFile`）。**安全护栏**：严格独立校验 `storage:delete`（`storage:write` 不隐式包含）；拒绝空路径、NUL、`..`、根路径 `/`、系统敏感目录（`/etc`、`/proc`、`/sys`、`/usr` 等）及宿主配置/数据库/插件目录；本地存储根目录白名单与 `storage/list`、`storage/read`、`storage/move` 对齐（覆盖 `Directories` 本地下载/媒体库/STRM 目录与已启用下载器本地保存根，并在构造阶段过滤 `/` 及系统/配置/数据库/插件敏感根），强制校验目标为已授权根目录的**严格子路径**（禁止删除任一允许根本身），并通过 `Lstat` + `EvalSymlinks` 拦截符号链接与父目录逃逸；云端存储（`u115`/`u139`）校验已授权云盘严格子路径；全链路记录 `plugin_id`/`storage`/`path`/`result` 审计日志 |
| `POST /host/v1/storage/delete-dir` | `storage:delete` | 受控删除已授权根目录内的目录（能力标识 `storage.delete.v1`，`HostClient.DeleteStorageDirectory`）。除执行与 `delete-file` 相同的路径与符号链接逃逸防线外，**删除非空目录必须显式传 `recursive: true` 且提供匹配的 `confirm_token`**（由 `pluginsdk.BuildStorageDeleteConfirmToken(storage, path)` 生成），未传或令牌不匹配一律返回 `400` 并记审计日志 |
| `POST /host/v1/storage/move` | `storage:move` | 受控移动宿主已配置下载根目录与整理/监控目录根内的本地文件或目录（能力标识 `storage.move.v1`，`HostClient.MoveStorage`）。入参 `StorageMoveRequest`：`storage`（首版仅支持空或 `local`，其余拒绝）、`items[]`（`path` 与可选单级安全文件名 `name`）、`target_path`、可选 `source_root`、`dry_run`、`on_conflict`（默认 `error` \| `skip`）、可选 `cleanup_empty_parents`（`bool`，默认 `false`，关闭时不回收空父目录）与可选 `preserve_dirs`（`string[]`，必须为合法绝对路径且禁止空串/NUL/`..`，非法输入 fail-closed 返回 `400`）。响应 `StorageMoveResponse` / `StorageMoveItemResult` 额外返回 `cleaned_empty_dirs`（逐项与汇总已回收空源父目录数）与 `cleanup_warnings`（清理阶段的脱敏告警列表）。**安全护栏**：严格独立校验高危权限 `storage:move`（绝不由 `storage:write` 或 `storage:delete` 隐式授予）；白名单根目录覆盖宿主已配置下载根目录 + 整理与监控目录根（无有效根目录时 fail-closed 拒绝）；拒绝空路径、NUL、`..`、相对路径、系统敏感目录、宿主配置/数据库/插件目录、符号链接逃逸（含目录内逃逸符号链接）、源目标相同或互为包含关系、非法 `item.name` 及同批次目标路径碰撞；同名冲突一律 fail-closed 绝不覆盖（`error` 拒返 `409`，`skip` 跳过）；`dry_run: true` 仅校验规划不写盘且绝不删除任何空父目录（`cleaned_empty_dirs` 恒为 `0`）；同盘防覆盖原子移动，跨盘（`EXDEV`）在目标父目录受控隐藏临时路径（`.neo-move-tmp-*`）流式复制并执行大小 + SHA-256 校验与 `Sync` 后原子落位再删源，任一前置失败清理临时产物保源，删源失败保留已落位目标并返回 `status: "source_remaining"`、`source_remaining: true` 与脱敏错误；**空源父目录受控回收语义**：仅在 `cleanup_empty_parents: true`、`dry_run: false` 且条目最终状态为 `moved`（非 `source_remaining`/`skipped`/`conflict`/`error`）时，从本次源路径的直接父目录起向上逐级执行 `Lstat` + `EvalSymlinks` 校验后直接调用原子级 `os.Remove` 仅删严格为空的真实目录（严禁 `RemoveAll`），硬性止步于命中的 `source_root` / 任一白名单根目录、`preserve_dirs`（按 clean 与真实路径双向比对，含其自身与祖先）、系统/配置/数据库/插件目录及符号链接；遇目录非空或已不存在静默停止，遇权限等错误记录脱敏 `cleanup_warnings` 并停止向上遍历，绝不改变已成功的 `moved` 状态；全链路写入脱敏审计日志（含 `cleanup_empty_parents` 与 `cleaned_empty_dirs`） |

### 5.3 媒体识别、元数据、整理历史、站点与媒体服务器

| 端点 | 所需权限 | 说明与安全约束 |
|---|---|---|
| `POST /host/v1/media/recognize` | `media:recognize` | 调用宿主 NeoLex v2 识别文件名/路径/标题，返回结构化解析结果与匹配媒体信息（基础能力 `media.recognize.v1`，身份与降级语义能力 `media.recognize.identity.v1`；支持规范化 `release_date` `YYYY-MM-DD` 投影，能力标识 `metadata.release_date.v1`）。响应保持 `200 OK` 与全部本地解析/元数据字段向后兼容，并通过 `recognized`（显式 `true`/`false`）、规范化 `media_source`/`media_id`（如 `tmdb`/`douban`/`bangumi`/`imdb`/`tvdb`/`anilist`）与 `degraded`/`error_code`（脱敏枚举 `timeout`/`canceled`/`rate_limited`/`upstream_error`/`unavailable`，绝不透出上游 URL/IP/凭据）严格区分三类结果：① 命中有效元数据身份（`recognized: true`、`degraded: false`）；② 仅本地解析且确认无匹配（`recognized: false`、`degraded: false`，允许插件安全负缓存）；③ 未命中元数据且元数据查询瞬时异常或不可用（`recognized: false`、`degraded: true` + `error_code`，便于插件跳过负缓存并重试）。请求参数回显（如仅传入 `tmdb_id`/`douban_id` 但未查到有效元数据）绝不误标为 `recognized: true` |
| `POST /host/v1/media/scrape/local` | `storage:write` | 对已配置本地媒体库或 STRM 目录内的单个文件或目录执行受控本地刮削写回 NFO 与封面图片（能力标识 `media.scrape.local.v1`，Go SDK `HostClient.ScrapeLocalMedia`），无需在插件配置中保存宿主 `API_TOKEN` 或公网地址。**权限复用**：直接复用既有高危权限 `storage:write`（不新增独立权限名）。**请求字段（`LocalMediaScrapeRequest`）**：`path`（必填绝对路径）、可选 `type` / `type_name`（电影/电视剧提示，`type_name` 优先）、`media_source` / `media_id`、`tmdbid` / `doubanid` / `bangumiid`、`episode_group`、`title`、`year`、`season` / `episode`（指针整数，支持 `0` 表示 Specials/E00）与请求级覆盖模式 `mode`（`""` 缺省沿用宿主系统 `ScrapingSwitchs`；`"missing_only"` 仅补齐缺失 NFO/图片并保留已有文件；`"force_all"` 强制覆盖已有 NFO/图片且仍尊重管理员显式关闭的 `skip` 项；仅作用于当次请求，绝不修改全局持久化系统设置；未知非法值返回 `400`）。**电视剧目录递归与资产去重（零新增开关）**：当电视剧目标路径为目录（剧集根目录如 `Show/` 或季目录如 `Show/Season 01/`，非蓝光 BDMV 原盘）时，宿主在受控根白名单、敏感目录拦截与符号链接防逃逸/防目录循环护栏内自动递归枚举目录中的视频与 STRM 文件（忽略隐藏文件、非视频伴生文件与系统/缩略图目录），结合文件名与所在季目录自动解析每集季号及单集/多集列表（支持 `S01E01`、`S01E01-E02`、`S01E01E02` 等），为每个视频文件写出 `<stem>.nfo`（多集文件写出完整多集 `<episodedetails>` NFO）与 `<stem>-thumb.jpg`；**单次目录请求内剧集根资产（`tvshow.nfo` / `poster.jpg` / `fanart.jpg` / `clearlogo.png`）仅写/下载 1 次，各涉及季的季级资产（`season.nfo` / 季海报）各自也仅写/下载 1 次**，即使在 `mode=force_all` 下也绝不随集数放大剧集/季级资产写入与上游下载次数。**插件推荐调用方式**：对电视剧优先按**季目录**（或剧集根目录）发起一次目录刮削而非逐集轮询；需套用特定剧集组时，按季目录调用并传入对应 `season` 与 `episode_group`，该季季级资产与季内全部单集/多集文件会自动统一套用该 `season` 与 `episode_group`；单集文件目标与电影目标保持完全向后兼容。**响应字段（`LocalMediaScrapeResponse`）**：`success`、`message`、`path`、`mode`、`nfo_path`、`nfo_files`、`written_files`、`skipped_files`、`warnings`、`errors`、`poster_path`、`poster_downloaded`、`poster_error`、`media_server_refreshed`、`refreshed_paths` 与精简脱敏 `media` 摘要。**安全护栏**：复用宿主受控本地媒体库与 STRM 根目录白名单（无有效根时 fail-closed，不包含只读下载器保存根），严格先校验路径语法、敏感系统/配置/数据库/插件目录、受控根目录边界与符号链接逃逸，后校验磁盘存在性（防 404 探测）；目录递归扫描时逐项复检符号链接边界、防循环目录并拦截越界符号链接视频文件（严禁越界写 NFO 或图片），同时将受控根并入 `ProtectedRoots` 防止向上越界写 `tvshow.nfo`。错误码：`400`（非法 JSON、空/相对路径、非法 `mode`、负季/集号或非法外部 ID）、`403`（未授权 `storage:write` 或路径越界/敏感目录/符号链接逃逸策略拒绝）、`404`（受控根目录内路径不存在）、`503`（本地刮削网关未配置）；老宿主未实现该端点返回 `404`/`405`/`501` 时 Go SDK 自动包装为 `pluginsdk.ErrUnsupportedCapability` |
| `GET /host/v1/metadata/tmdb/{type}/{id}` | `metadata:read` | `type` 取 `movie` 或 `tv`，复用宿主 TMDB 缓存与代理，返回脱敏公开元数据（投影规范化 `release_date` `YYYY-MM-DD`，能力标识 `metadata.release_date.v1`；额外投影 `status`（如 `Returning Series` / `Ended` / `Canceled` / `Released`），TV 条目按需投影 `next_episode_to_air` 与 `last_episode_to_air` 结构化单集摘要 `*TMDBEpisodeItem`，并在 `seasons[]` 每项中增量投影可选逐季开播日期 `air_date`（规范化 `YYYY-MM-DD`，`omitempty`，未提供或无效时省略且绝不回退整剧首播日期），均向后兼容且严禁包含 TMDB API Key 或上游代理凭据） |
| `GET /host/v1/metadata/tmdb/tv/{id}/episodes` | `metadata:read` | 逐集 TMDB TV 只读查询（能力标识 `metadata.tmdb_episodes.v1`；剧集组扩展能力标识 `metadata.tmdb_episode_group.v1`）。支持可选 `?season=<n>`（非负整数，支持 `season=0` 特别篇；省略时返回全剧各季，最多 50 季、并发上限 4 且单季错误隔离记入 `partial_errors`）、可选 `?language=<lang>` 与可选 `?episode_group=<group_id>`（空串沿用默认分组；非空限 1..64 位 `[A-Za-z0-9_-]` 且以字母/数字开头，Go SDK `GetTMDBTVEpisodesWithOptions` 在非空 `episode_group` 时自动探测 `metadata.tmdb_episode_group.v1` 避免旧宿主静默忽略）。复用宿主 TMDB 缓存与代理，返回脱敏公开元数据（`tmdb_id`、`name`、`original_name`、`season`、`episode_group`、`total_seasons`、`truncated`、`seasons[]`、`episodes[]` 含 `id`/`season_number`/`episode_number`/`name`/`air_date`/`overview`/`runtime`/`still_path`/`vote_average`/`episode_type`，其中 `episode_type` 如 `standard`/`mid_season`/`finale` 在默认分季与剧集组路径统一填充且 `omitempty` 向后兼容），严禁暴露 TMDB API Key 或上游代理凭据。错误码：`400`（非法 `id`/`season`/`episode_group`）、`403`（未授权 `metadata:read`）、`404`（查无剧集、分组、跨剧分组或指定季）、`501`（宿主未装配剧集组网关）、`503`（未配置 TMDB 提供者或凭证） |
| `POST /host/v1/net/fetch` | `net:fetch` | 通过宿主受 SSRF 保护的外网代发网关发起公网 HTTP `GET`/`POST`/`PUT` 请求（能力标识 `net.fetch.v1`、`net.fetch.put.v1`、`net.fetch.no_redirect.v1`、`net.fetch.response_headers.v1`、`net.fetch.cookies.v1`、`net.fetch.redirect_location.v1`，`HostClient.NetFetch`；支持自定义请求头、请求体、请求级 `follow_redirects: false` 禁用重定向跟随、显式 opt-in `include_response_cookies: true` 获取上游响应 `Set-Cookie` 与可选复用宿主全局代理，代理凭据永不出宿主，不携带站点 Cookie）。严格校验独立中危权限 `net:fetch`（不再接受 `metadata:read`）；默认跟随最多 5 次重定向并对初始地址及每跳重定向执行宿主 SSRF 守卫校验（私网/回环/云元数据地址返回策略拦截 `403`），传入 `follow_redirects: false` 时不跟随跳转并直接返回原始 `3xx` 状态码、响应体、白名单响应头及经清洗的独立字段 `location`（仅在 `follow_redirects: false` 且 `300 <= status_code <= 399` 时返回；去首尾空白、拦截控制字符/CRLF、限制上限 `4 KiB`、仅放行相对路径或 `http(s)` URL 且强制剥离 `userinfo` 凭据；默认跟随重定向模式或非 `3xx` 响应恒不返回 `location`；宿主不自动跟随，插件后续若据此发起新请求仍强制经过宿主既有 SSRF 校验）。超时保持单次默认 `18s`、上限 `30s`。默认 `headers` 响应头白名单严格不变，仅返回 `Content-Type`、`ETag`、`Last-Modified`、`Retry-After`、`X-Request-Id`、`X-Trace-Id`、`CF-Ray`（严禁将 `Set-Cookie`/`Authorization`/`Proxy-Authorization`/`Location` 放入 `headers` 或放开全量响应头）。仅当显式传入 `include_response_cookies: true`（默认 `false`）时，通过独立切片字段 `set_cookies`（`[]string`）按条保留上游 `Set-Cookie`（避免 `Expires` 含逗号拼接歧义），并施加安全护栏（拦截含控制字符/CRLF 值、单条上限 `4 KiB`、总条数上限 `64` 条，绝不回传请求 `Cookie` 或任何 `Authorization` 头）。单次上游响应体上限为 `8 MiB`（`pluginsdk.MaxNetFetchResponseBytes`）；当上游 `Content-Length` 或实际流式响应体超过 `8 MiB` 时，宿主立即停止读取并关闭上游连接，返回 HTTP `502` 与结构化错误码 `code: "response_too_large"`（严禁静默截断返回 `200`），Go SDK 统一包装为 `pluginsdk.ErrResponseTooLarge`（可通过 `errors.Is(err, pluginsdk.ErrResponseTooLarge)` / `pluginsdk.IsResponseTooLarge(err)` 与 `pluginsdk.IsHostStatus(err, http.StatusBadGateway)` 稳定区分） |
| `GET /host/v1/transfer/history` | `transfer:read` | 支持两种模式（基础能力 `history.read.v1`，媒体身份与剧集组上下文能力 `transfer.history_context.v1`，按媒体身份过滤能力 `transfer.history_filter_identity.v1`）：① 默认增量游标模式（`?since_id=0&limit=50`，`HostClient.ListTransferHistorySince`）；② 过滤分页模式（`?subscribe_id=&download_hash=&status=true\|false&title=&media_source=&media_id=&tmdbid=&type=movie\|tv&page=1&count=50`，`HostClient.ListTransferHistory`），兼容 SQLite 与 PostgreSQL 17。传入任一过滤参数即进入过滤模式，缺省新参数时 100% 保持既有行为。**身份过滤与参数校验契约（`transfer.history_filter_identity.v1`）**：① `media_source` 与 `media_id` 必须成对提供（单传其一返回 `400`）；`media_source` 支持内置来源（`themoviedb` 归一化为 `tmdb`，以及 `douban`/`bangumi`/`anilist`/`imdb`/`tvdb`）与合法动态插件来源（`^[a-z][a-z0-9._-]{0,63}$` 且不含 `..`），自动小写归一化；`media_id` 拒绝控制字符、空白、URL、路径/查询字符、`..` 与超过 `128` 字符，支持同源 `source:id` 前缀并拒绝前缀冲突；② `tmdbid` 必须为正整数（`> 0`），否则返回 `400`；③ `type` 仅允许 `movie` / `tv`（去空白与小写归一化，其余非法值返回 `400`），数据库查询自动兼容中英文及大小写存储值（如 `电影`/`movie`、`电视剧`/`tv`/`series`/`show`）；④ `media_source` + `media_id` 严格按宿主 `ResolvePluginMediaIdentity` 投影后的规范主身份精确匹配（历史旧记录缺 `media_source`/`media_id` 时按 `tmdbid` → `doubanid` → `bangumiid` → `anilistid` → `imdbid` 回退命中；非 TMDB 主身份如 `bangumi` 同时带辅助 `tmdbid` 时，按其规范身份命中，按 `media_source=tmdb&media_id=<tmdbid>` 绝不误命中）；⑤ `tmdbid` 按宿主 `tmdbid` 列及 TMDB 规范投影匹配，可命中主身份为 TMDB 以及非 TMDB 主身份但携带辅助 `tmdbid` 的记录；⑥ 可与 `subscribe_id`/`download_hash`/`status`/`title`/`since_id`/`page`/`count` 自由组合，分页 `total`/`has_more` 严格准确，空结果返回 HTTP `200` 与空数组 `[]`。`TransferHistoryEntry` 在两条模式下一致暴露脱敏只读公开字段 `media_source`、`media_id` 与 `episode_group`（空值省略）：`media_source`/`media_id` 经宿主 `ResolvePluginMediaIdentity` 确定性投影，优先保留显式持久化的主身份（如 `douban`/`bangumi`/`anilist` 等非 TMDB 主身份，不被辅助 `tmdbid` 覆盖），缺省时按 `tmdbid` → `doubanid` → `bangumiid` → `anilistid` → `imdbid` 优先级推导；`episode_group` 经去空白与路径/凭据安全清洗，仅返回公开标识 |
| `POST /host/v1/transfer/history/delete` | `transfer:write`（联动删源/目标/STRM 额外要求 `storage:delete`） | 受控删除整理历史记录（基础能力 `transfer.history_delete.v1`，安全守卫能力 `transfer.history_delete_guard.v1`，`HostClient.DeleteTransferHistory`）。入参 `{"id":123,"delete_src":false,"delete_dest":false,"delete_strm":false}`；当 `delete_src=true`、`delete_dest=true` 或 `delete_strm=true` 时，必须**同时**声明并获授权 `transfer:write` 与 `storage:delete`（缺任一返回 `403`）。**安全删除守卫契约（`transfer.history_delete_guard.v1`）**：① **`delete_src=true` 仅删除源文件本身，严禁隐式联动删除下载器种子**（无论下载器中是否存在同 hash 或同路径辅种；Web 端既有联动删种行为不变），插件如需删种必须显式申请 `downloader:write` 并调用带 `added_on` 代际护栏的 `POST /host/v1/downloaders/delete`（`HostClient.DeleteTorrent`）；② **`delete_strm` 显式独立控制关联 STRM 清理**：`delete_strm=false`（默认）不隐式删除关联 `.strm` 文件，按既有事务仅解绑 `strm_record.transfer_id`（保留 `strm_record` 本体及 `.strm` 文件）；`delete_strm=true` 仅基于宿主权威 `strm_record` 关联（严禁凭目标路径拼接猜测）并经受控根目录、PathGuard 与符号链接逃逸校验后安全删除 `.strm` 文件及对应 `strm_record`（越界或符号链接 fail-closed 拒绝），并在响应 `strm_deleted` 与脱敏审计日志（含 `delete_src`/`delete_dest`/`delete_strm`/`skip_linked_torrents`）中明确区分；③ **旧宿主 fail-closed 保护**：旧宿主会在 `delete_src=true` 时隐式删种或静默忽略 `delete_strm=true`，Go SDK 的 `HostClient.DeleteTransferHistory` 在 `delete_src \|\| delete_strm` 为真时会先探测并缓存宿主是否宣告 `transfer.history_delete_guard.v1`，宿主未宣告或探测失败时直接返回包装 `ErrUnsupportedCapability`（或探测失败原因）的错误且绝不发出删除请求；`delete_src=false && delete_strm=false` 时不探测该能力位以保持与旧宿主向后兼容；宿主网关未实现守卫接口时对 `delete_src \|\| delete_strm` 返回 HTTP `501` fail-closed |
| `GET /host/v1/transfer/safety-index` | `transfer:read` | 单次 SQL 获取已整理且已上 115 云端的安全记录 |
| `POST /host/v1/media/exists` | `mediaserver:read` | 查询媒体库（Emby/Jellyfin/Plex 实时 + 本地快照 + 近期整理）存在状态，并支持向后兼容的 Emby/Jellyfin 脱敏媒体库定位（能力标识 `mediaserver.exists.libraries.v1`，Go SDK `HostClient.CheckMediaExists`）。请求保留既有字段（`type`/`title`/`year`/`tmdb_id`/`imdb_id`/`season`/`raise_on_query_failure`），并兼容可选传入 `media_type`（`type` 为空时回退）、`media_source` 与 `media_id`（支持 `tmdb`/`imdb` 及 `source:id` 前缀）。响应保留全部既有字段（`movie_exists`/`season_episodes`/`queried_live`/`query_failed`/`query_error`），并向后兼容追加 `exists`（布尔值）与仅针对已启用 Emby / Jellyfin 服务器的脱敏库定位字段：`locations`（`[{"server_id":"...","library_ids":["..."]}]`，按 `server_id` 升序；`server_id` 与 `GET /host/v1/mediaserver/servers` 返回的 `id` 严格同源，`library_ids` 为合法顶层媒体库 ID 升序去重列表）、顶层便捷字段 `server_id`（取 `locations[0].server_id`，未命中省略）与 `library_ids`（与顶层 `server_id` 严格配对，未命中为空数组 `[]`）。**安全与容错约束**：严禁泄露宿主机本地路径、媒体服务器 URL、内网 IP、API Key 或凭据；未命中条目返回 `exists: false`、`library_ids: []`、`locations: []` 且不报错；某台媒体服务器临时离线时不拖垮其他健康服务器定位；当 `raise_on_query_failure=true` 且查询失败时返回 HTTP `502` |
| `GET /host/v1/sites` | `site:read` | 返回脱敏站点列表（`id`、`name`、`domain`、脱敏 `url`、`enabled`、`public`、`rss`、`schema`、`supports_api`、`api_url_host`、`has_api_key`、`has_cookie`、流控参数；能力位 `site.summary_url.v1`）。其中 `url` 经严格脱敏规范化：仅允许 `http`/`https`，强制剥离 `userinfo`、`query`（可能含 passkey/token）与 `fragment`，仅保留 `scheme://host[:port][path]`，非法或空值省略；**严禁包含 Cookie、UA、Token、Passkey、代理或 RSS 原始地址** |
| `GET /host/v1/sites/user-data` | `site:userdata:read` | 返回当前受管站点按站去重后的脱敏最新用户统计快照与刷新状态（基础能力 `site.userdata.v1`，刷新状态与失败投影能力 `site.userdata_status.v1`，`HostClient.ListSiteUserData`）。**权限隔离**：必须显式声明并获授独立只读权限 `site:userdata:read`，仅持 `site:read` 或 `site:fetch` 一律返回 `403`。**查询与去重语义**：复用宿主 `SiteUserData` 存储（兼容 SQLite 与 PostgreSQL 17），自动过滤已删除/非受管站点历史残留，按 `site_id` 去重并按 `site_id` 升序稳定排序。**空态约定**：尚未采集到任何受管站点用户统计或尝试记录时返回 HTTP `200 OK`、`{"ready": false, "items": []}`（`items` 恒为 JSON 数组 `[]` 绝非 `null`）。**严格脱敏白名单字段**：`site_id`、`name`、`domain`、`site_user_id`、`username`、`user_level`、`join_at`、`bonus`、`upload`、`download`、`ratio`、`seeding`、`seeding_size`（字节）、`seeding_size_known`（可选 `*bool`：`true` 表示 `seeding_size` 为真实值含 0 做种，`false` 表示无法获取/分页截断/尚无成功快照，此时 JSON 省略 `seeding_size` 不伪造 `0`）、`leeching`、`leeching_size`、`message_unread`、`updated_day`、`updated_time`、`updated_at`（最新成功快照时间，从未成功时省略）、`last_refresh_ok`（`*bool`，最新尝试是否成功）、`last_refresh_at`（最新尝试时间）、`last_error_code`（仅最近尝试失败时输出，固定脱敏枚举：`auth_failed` \| `timeout` \| `network_error` \| `rate_limited` \| `parse_error` \| `site_disabled` \| `unsupported` \| `unknown`，**严禁输出原始 `err_msg`**）。历史成功但最近失败时保留最新成功快照数值并叠加失败状态；从未成功仅失败时输出仅含站点身份与失败状态的最小脱敏投影行。老宿主未实现该端点返回 `404`/`405`/`501` 时，Go SDK 统一包装为 `pluginsdk.ErrUnsupportedCapability` |
| `POST /host/v1/sites/user-data/refresh` | `site:userdata:refresh` | 受控触发宿主刷新指定或全部已启用非公开站点的用户统计（能力标识 `site.userdata_refresh.v1`，`HostClient.RefreshSiteUserData`）。**独立高危权限（Fail-Closed）**：必须显式声明并获用户授予 `site:userdata:refresh`，未授权或仅持 `site:userdata:read`/`site:read`/`site:fetch` 一律返回 `403`。**入参**：`{"site_ids": [1, 2]}`（空数组或省略表示全部已启用非公开站点；非空时最多 50 个正整数，自动去重并校验存在性、启用状态与非公开性，非法返回 `400`）。**护栏**：全局全量刷新冷却窗默认 `5m`、单站冷却窗默认 `60s`，冷却期内返回 HTTP `429` + `Retry-After` + `{"code":"rate_limited","retry_after":N}`（SDK 包装为 `*pluginsdk.HostRateLimitError`）；同目标并发请求通过 singleflight 自动合并共享结果（合并方响应 `coalesced: true`）；并发度上限受控（≤3）并施加超时保护。**脱敏返回**：仅含 `scope`（`all`/`site`/`sites`）、`requested_count`、`succeeded_count`、`failed_count`、`skipped_count`、`coalesced`、`refreshed_at`（RFC3339）及 `results[]`（每项仅 `site_id`、`ok`、`error_code` 固定枚举），绝不返回 Cookie/Passkey/URL/HTML/原始报错。老宿主未实现返回 `404`/`405`/`501` 时 Go SDK 统一包装为 `pluginsdk.ErrUnsupportedCapability` |
| `POST /host/v1/mediaserver/refresh` | `mediaserver:write` | 请求体 `{"server":"","mode":"by_path\|item\|library\|scheduled_task","path":"...","item_id":"...","library_id":"...","task_name":"ScanExternalTrackTask"}`；API Key 留在宿主 |
| `GET /host/v1/mediaserver/servers` | `mediaserver:read` | 列出宿主配置的 Emby / Jellyfin 媒体服务器脱敏摘要（能力标识 `mediaserver.library_media.v1`，Go SDK `HostClient.ListMediaServers`）：响应 `{"servers":[{"id":"...","name":"...","type":"emby\|jellyfin","enabled":true}]}`；与既有仅 Emby 的 `/host/v1/mediaserver/emby/servers` 共存且绝不修改旧 DTO，严禁泄露服务器地址、API Key、Cookie 或凭据。老宿主返回 `404`/`405`/`501` 时 Go SDK 包装为 `pluginsdk.ErrUnsupportedCapability` |
| `GET /host/v1/mediaserver/servers/{server}/libraries` | `mediaserver:read` | 列出指定已启用 Emby / Jellyfin 服务器的脱敏媒体库列表（能力标识 `mediaserver.library_media.v1`，Go SDK `HostClient.ListMediaServerLibraries`）：响应 `{"items":[{"id":"...","name":"...","collection_type":"...","type":"..."}]}`；校验 `{server}` 存在、为 `emby`/`jellyfin` 且已启用（Fail-Closed），复用内部 `GetLibraries`，`collection_type` 归一为 `movies\|tvshows\|boxsets\|music\|musicvideos\|homevideos\|playlists\|mixed`（未识别归为 `mixed`），`type` 保留上游原始类型字段，严禁返回物理路径（`Locations`/`Path`） |
| `GET /host/v1/mediaserver/servers/{server}/libraries/{library}/items` | `mediaserver:read` | 分页查询指定媒体库内脱敏条目与图片标签摘要（能力标识 `mediaserver.library_media.v1`，Go SDK `HostClient.ListMediaServerLibraryItems`）：查询参数 `start`（`>= 0`，默认 `0`）、`limit`（`1..200`，默认 `50`）、`include_types`（逗号分隔白名单 `Movie,Series,BoxSet,MusicAlbum,MusicVideo,Video,Playlist`，缺省 `Movie,Series`，未知类型返回 `400`）、`sort_by`（白名单 `Random\|DateCreated\|PremiereDate`，不支持值显式忽略并在响应 `sort_by` 标注实际采用的排序 `""`）；响应 `{"library_id":"...","total":0,"sort_by":"...","items":[{"id":"...","name":"...","has_primary":true,"primary_tag":"...","backdrop_count":1,"backdrop_tag":"..."}]}`。校验 `{server}` 存在/受支持/已启用且 `{library}` 确属该服务器的合法媒体库（Fail-Closed），严禁返回物理路径或凭据 |
| `GET /host/v1/mediaserver/servers/{server}/items/{item}/image` | `mediaserver:read` | 代理读取指定 Emby / Jellyfin 条目的原始安全位图图片字节（能力标识 `mediaserver.library_media.v1`，Go SDK `HostClient.GetMediaServerItemImage`）：查询参数 `type`（白名单 `Primary\|Backdrop\|Thumb`，默认 `Primary`）、`tag`（安全字符校验）、`max_width`（`0` 不缩放，正数 `<= 4096`）。校验 `{server}` 存在/受支持/已启用，严格拦截 `{item}` 路径穿越与注入（含 `/`、`..`、控制字符、编码 `%2F`/`%2E%2E`）；单图硬上限 **`8 MiB`**（`io.LimitReader(body, 8<<20+1)` 超限立即终止并返回 HTTP `502` + `code: "response_too_large"`，Go SDK 包装为 `pluginsdk.ErrResponseTooLarge`）；结合真实文件头魔数与上游 `Content-Type` 双重白名单仅放行 `image/jpeg\|image/png\|image/webp\|image/gif`（严禁 `image/svg+xml`/`text/html`/`application/xml`），响应附带规范 `Content-Type` 与 `X-Content-Type-Options: nosniff`；上游失败统一返回脱敏错误（不泄露地址/API Key/上游原文） |
| `POST /host/v1/mediaserver/servers/{server}/libraries/{library}/primary-image` | `mediaserver:write` | 受控上传并设置指定 Emby / Jellyfin 媒体库的主封面（能力标识 `mediaserver.library_artwork.write.v1`，Go SDK `HostClient.SetMediaServerLibraryPrimaryImage`）。**权限复用**：复用现有 `mediaserver:write` 权限（不新增 `mediaserver:write_images` 权限位）。支持 Raw body（`Content-Type: image/jpeg\|image/png\|image/webp\|image/gif`）与 `multipart/form-data`（`file` 或 `image` 字段）；单图硬上限 **`20 MiB`**（超限返回 `413`，空内容返回 `400`）；严格校验真实字节魔数（JPEG/PNG/WebP/GIF，含动态 GIF）、声明 `Content-Type` 与文件名扩展名一致性，拒绝 SVG/HTML/文本及伪造 MIME/扩展名；强校验 `{server}` 存在/受支持/已启用，并实时查询该服务器媒体库列表核实 `{library}` 精确匹配合法媒体库 ID（严禁拿普通电影/剧集 Item ID 冒充库 ID 覆盖影片封面）；上游按 Emby/Jellyfin 协议向 `POST /Items/{libraryId}/Images/Primary` 发送 Base64 编码请求体、规范图片 `Content-Type` 与宿主管理员 API Key 鉴权头；无论成功、拒绝或失败均记录脱敏结构化审计日志（`plugin_id`/`server`/`library`/`content_type`/`size_bytes`/`result`，绝不记录图片字节或凭据），老宿主未实现时 Go SDK 包装为 `pluginsdk.ErrUnsupportedCapability` |
| `GET /host/v1/mediaserver/emby/servers` | `mediaserver:read` | 查询 Emby 服务器、用户与媒体库目录 |
| `GET /host/v1/mediaserver/emby/user` | `mediaserver:read` | 查询单个 Emby 用户 |
| `POST /host/v1/mediaserver/emby/user/{create\|update\|delete}` | `mediaserver:write` | Emby 用户管理 CRUD |

### 5.4 下载器、订阅、本地用户、通知、事件与跨插件 RPC

| 端点 | 所需权限 | 说明 |
|---|---|---|
| `GET /host/v1/downloaders` | `downloader:read` | 下载器任务与空间快照（全量脱敏 tracker 能力标识 `downloader.trackers.v1`，文件选择与整包完整度能力标识 `downloader.file_selection.v1`）；每条 torrent 保持原有 `hash`（下载器主索引，qBittorrent 5.x 对 BEP-52 Hybrid 种子仍返回 40 位 v2 截断 hash）、`size`、归一化 `state`（qB `stalledUP` 仍折叠为 `stalled`）、`completed`（下载器当前任务完成/做种布尔值，部分勾选完成 `stalledUP` 仍为 `true`）与脱敏 `tracker` 100% 向后兼容，同时提供可选脱敏 `trackers`（仅保留 `scheme://host[:port]`、过滤内置伪条目、去重保序，全量快照严格零 N+1：Transmission、rTorrent 及 qBittorrent ≥ 5.1 / Web API ≥ 2.11.4 通过 `/api/v2/torrents/info?includeTrackers=true` 返回全量脱敏 `trackers`，旧版 qB 快照平稳回退单条 `info.tracker`）、可选 BEP-52 完整身份字段 `infohash_v1`（40 位小写 hex，空值省略）与 `infohash_v2`（64 位小写 SHA-256 hex，空值省略）、非敏感运行态字段 `raw_state` / `queue_waiting`，以及稳态零额外 RPC 文件选择字段（`downloader.file_selection.v1`，未知时省略绝不伪造 `false`/`true`）：`total_size`（有效非填充整包总字节数，`>0` 时输出）、`selected_size`（已勾选文件总字节数，保留全不选 `0`）、`has_unwanted_files`（是否存在未勾选的非零字节真实文件）与 `all_files_complete`（整包全部真实文件是否均已完整下载）。**qBittorrent 含 `.pad` 填充文件（BEP-52 Hybrid / BEP-47）处理策略与降级边界**：qB 的 `size`（`wantedSize`）不含 `.pad` 填充字节而 `total_size` 包含；当 `size >= total_size` 或 `size == 0` 时严格零额外 RPC 直接推导；当 `0 < size < total_size` 时，宿主在冷启动首次按需以有界并发及单轮预算调用 `/api/v2/torrents/files` 计算剔除 `.pad` 与 `_____padding_file_` 填充文件后的不可变有效总大小并写入进程内缓存（`total_size` 归一为有效非 pad 总字节数，稳态零额外 RPC，种子移除后自动裁剪缓存）；若文件列表拉取失败、返回空列表或超出单轮冷启动补齐预算，宿主遵循 **Fail-Safe（宁缺勿误报）** 省略 `has_unwanted_files`（若 `amount_left == 0 && progress >= 1.0` 亦省略 `all_files_complete` 待下轮补齐，下载中则明确输出 `all_files_complete: false`），同时保留 `selected_size` 与原始 `total_size`，绝不将 `.pad` 字节差误报为 `has_unwanted_files: true`。**其它边界限制**：① metadata 未就绪（如 `metaDL`、`total_size <= 0` 或 `size < 0`）时省略全部文件选择字段；② 稳态仅排除 0 字节文件时字节差不可感知（`selected_size == total_size`）；③ Transmission 的 `sizeWhenDone` 包含已下载后再取消勾选的字节（反映磁盘是否已拥有该部分数据）；④ rTorrent 零新增 RPC，整包完成（`d.complete == 1`）时确定输出，停速完成分支已读取文件清单时精确填充，其余下载中状态 `has_unwanted_files`/`selected_size` 省略而 `all_files_complete` 为 `false`。跨下载器 BEP-52 Hybrid 对账可使用 `pluginsdk.DownloaderTorrent`（`HashCandidates`/`MatchesHash`/`MatchesTorrent`）或 `TorrentMapHashCandidates`/`TorrentMapMatchesHash`，兼容旧宿主时插件可在缺少上述可选字段时退化至 `hash` 与 `state`/`progress`/`completion_on` 兜底 |
| `GET /host/v1/download/context?hash=<download_hash>` | `downloader:read` | 按 `hash` 精确查询单条脱敏下载上下文（能力标识 `download.context.v1` / `downloader.trackers.v1`，禁止无 `hash` 全表导出）。`hash` 必填且限 `1~128` 位 `[A-Za-z0-9_-]`，复用宿主 `downloadhistory`（兼容 SQLite 与 PostgreSQL 17）。仅白名单返回 `download_hash`、`title`、`year`、`type`、`tmdbid`、`media_source`、`media_id`、`seasons`、`episodes`、`torrent_name`、`torrent_description`、`date`、`created_at`、`media_category` 与 `trackers`（仅对命中下载历史行的任务按需补查全量脱敏 `trackers`，仅保留 `scheme://host[:port]`；无下载历史行的辅种返回 `404`，请直接读取 `GET /host/v1/downloaders` 快照中的 `trackers`）；自动对标题/描述中夹带的 `passkey=`/`authkey=`/`token=`/`sign=`/`cookie=` 等凭据与私有下载链接做掩码脱敏；**严禁返回**宿主机本地路径（`path`/`src`/`dest`）、下载器名称/地址/密码、私有站点域名/URL、种子下载链接及任何凭据明文。错误码：`400`（缺失或非法 `hash`）、`403`（未授权 `downloader:read`）、`404`（查无记录）、`503`（下载上下文网关未配置） |
| `GET /host/v1/download/history` | `downloader:read` | 分页/条件过滤查询脱敏下载历史列表（能力标识 `history.read.v1`，`HostClient.ListDownloadHistory`）：支持 `page`、`count`（≤200）、`subscribe_id`、`download_hash`、`type`。`DownloadHistoryItem` 除基础媒体、种子与订阅关联字段（`id`、`type`、`title`、`year`、`tmdbid`、`seasons`、`episodes`、`downloader`、`download_hash`、`torrent_name`、`torrent_description`、`torrent_site`、`username`、`channel`、`date`、`subscribe_id`、`version_rule_id`）外，还返回脱敏后的 `episode_group`（数据库列优先；列为空且脱敏后 `note.episode_group` 合法时安全回填）与严格白名单脱敏后的 `note`（仅放行非敏感字符串键 `source`、`episode_group`，空值或脱敏后无有效键时省略不输出 `{}`；Adapter 与 Host Bridge 双重守卫剥离 `cookie`/`passkey`/`token`/`authorization`/`enclosure`/`url`/`secret`、内网 IP 与本机绝对路径） |
| `POST /host/v1/downloaders/delete` | `downloader:write` | 删除指定种子：请求含 `downloader`、`hash`、`delete_files` 及可选 `added_on`。`delete_files=false` 仅移除下载器任务，不删除任何磁盘文件（含已移动到其他目录的文件）。**代际校验**（能力标识 `downloader.delete_guard.v1`）：传入快照中的 `added_on`（Unix 秒，必须 > 0）后，宿主删除前会重新读取当前任务并精确比对，不匹配或下载器未提供该值时拒绝删除，返回 `deleted=false` 与原因；省略或为 `null` 时沿用仅按 hash 删除。**旧宿主会静默忽略 `added_on`**：Go SDK 的 `HostClient.DeleteTorrent` 会自动探测能力，不支持时返回 `ErrUnsupportedCapability` 且不发出删除；直接调用 HTTP 的插件必须自行先探测。快照缺失 `added_on` 或其值为 0 时应放弃自动删除，勿退化为 hash-only。**rTorrent 的 `added_on` 取自 `d.load_date`，即任务载入当前进程的时间，rTorrent 重启后会变化**：重启前取得的值会被拒绝，插件应重新获取快照并重新确认任务后再删除，勿持久化旧值反复重试。校验与删除为两次下载器调用，仅收敛而不能完全消除竞态窗口 |
| `POST /host/v1/downloaders/control` | `downloader:write` | 批量控制种子状态（能力标识 `downloader.control.v1`）：请求含 `downloader`、`hashes`（非空、40/64 位 hex 去重、上限 200）、`action`（白名单 `start` / `stop` / `recheck` / `reannounce`）；对不支持对应操作的驱动返回结构化 `501` 错误 |
| `POST /host/v1/downloaders/tags` | `downloader:write` | 批量维护种子标签与分类（能力标识 `downloader.control.v1`）：请求含 `downloader`、`hashes`（≤200）、可选 `tags`+`mode`（`set` / `append` / `remove`）及指针语义 `category`（`null` 表示不修改，空串/非空串表示清空/修改分类），需至少提供标签或分类之一 |
| `GET /host/v1/downloaders/tags/list` | `downloader:read` | 获取下载器全部标签定义清册（能力标识 `downloader.tag_inventory.v1`，`HostClient.ListDownloaderTags`）：查询参数 `downloader` 必填、可选 `limit`（1~2000，默认 2000）；返回去重并按字典序排序的 `tags`、`total` 与 `truncated`。仅 qBittorrent 支持，Transmission/rTorrent 返回 `501`（SDK 包装为 `ErrUnsupportedCapability`） |
| `POST /host/v1/downloaders/tags/delete` | `downloader:write` | 删除下载器全局标签定义（能力标识 `downloader.tag_inventory.v1`，`HostClient.DeleteDownloaderTags`）：请求含 `downloader`、`tags`（非空、≤500 条、单标签 ≤128 字符、严禁空串/逗号/控制字符）及可选保护标志 `unused_only`（为 `true` 时宿主先核验当前种子占用集合、跳过仍在用标签并分别返回 `deleted` 与 `skipped`）。仅 qBittorrent 支持，Transmission/rTorrent 返回 `501`（SDK 包装为 `ErrUnsupportedCapability`） |
| `GET /host/v1/downloaders/changes` | `downloader:read` | 受控增量游标拉取下载器删种与变更摘要（能力标识 `downloader.sync_changes.v1`，`HostClient.SyncDownloaderChanges`）：查询参数 `downloader` 必填、`cursor`（非负整数，默认 0）、可选 `limit`（1~2000，默认 500）。封装宿主单会话 qB `/api/v2/sync/maindata` 与有界内存变更账本，零后台常驻轮询且多插件游标彼此隔离；响应经严格白名单投影，仅返回 `next_cursor`、`full_update`、`removed_hashes`、`updated_hashes`（规范化小写 hex）与 `truncated`，**严禁**透传 `server_state`、`preferences`、路径、tracker 或任何凭据。仅 qBittorrent 支持，Transmission/rTorrent 返回 `501`（SDK 包装为 `ErrUnsupportedCapability`） |
| `POST /host/v1/downloaders/add` | `downloader:write` | 安全添加种子（能力标识 `downloader.control.v1`，跳过系统标签能力 `downloader.add.skip_system_tags.v1`）：`torrent_base64`（解码上限 10 MB）/ `magnet`（校验 `magnet:?` 前缀）/ `url`（经宿主 SSRF 护栏校验与受控 HTTP Client 限体 10 MB 代拉，严禁回环/私网/云元数据与 `file://`）三者互斥必填其一；`save_path` 强制拒绝 NUL、`..` 路径穿越及系统/配置敏感路径。`skip_system_tags=true` 时宿主不追加系统必需标签 `TORRENT_TAG`（供刷流/保种等不应被自动整理与死种巡检接管的插件任务使用）；旧宿主会静默忽略该字段，Go SDK 的 `HostClient.AddTorrent` 在 `SkipSystemTags=true` 时会先探测 `downloader.add.skip_system_tags.v1`，缺失则 Fail-Closed 返回 `ErrUnsupportedCapability` 且不发送请求 |
| `POST /host/v1/downloaders/files` | `downloader:read` | 读取指定种子的文件清单（能力标识 `downloader.files.v1`，`HostClient.ListDownloaderFiles`）：请求含 `downloader` 与 `hash`（均必填，缺失或空值返回 `400` 并包装 `ErrDownloaderBadRequest`）；响应返回 `downloader`、规范化小写 `hash` 与 `files[]`（`index`、`name`、`size`）。**三个内置驱动（qBittorrent / Transmission / rTorrent）均通过下载器接口的 `GetTorrentFiles` 通用实现支持**（分别调用 `/api/v2/torrents/files`、`torrent-get` 与 `f.multicall`）；驱动不存在返回 `404`，不支持文件清单的未来驱动返回 `501`（SDK 包装为 `ErrUnsupportedCapability`） |
| `POST /host/v1/downloaders/transfer` | `downloader:write` | 宿主内部跨下载器安全转种（能力标识 `downloader.control.v1` / 文件选择继承 `downloader.file_selection.v1` / 结构化告警码 `downloader.transfer.warning_code.v1`）：传入 `source_downloader`、`target_downloader`、`hash` 及可选 `save_path`、`paused`、`skip_checking`、`tags`、`category`、`auto_tmm`、`recheck`、`stop_source`。**默认继承源端文件勾选**：宿主在 `stop_source` 之前读取源端文件清单（读取失败直接 Fail-Closed 中止转种，不误停源种）；当源端存在未勾选文件（`!wanted \|\| priority==0`）时，纯 v1 且无 `.pad` 填充文件的 Transmission 目标通过 `torrent-add` 的 `files-unwanted` 原子排除，qBittorrent / rTorrent / 含 `.pad` 填充文件的 BEP-52 Hybrid 目标则先以临时暂停态入种、轮询目标文件清单并优先按归一化相对路径对齐映射后应用 `SetWantedFiles`，最后再按需 `recheck` 与恢复启动（若目标种子已存在则保留其原有勾选并在 `message` 提示；若轮询超时、路径映射或设置优先级失败，**严格保持目标种子暂停且绝不自动启动**，返回含 `hash` 与脱敏告警的结构化部分成功响应，防止重复 leech）。**结构化告警码（`downloader.transfer.warning_code.v1`）**：响应 `TransferTorrentResponse` 新增可选字段 `warning_code`（`json:"warning_code,omitempty"`），普通成功（含源端全选的 `already_exists`）或仅存在下载器通用提示时省略；发生以下 4 类部分成功/护栏告警时返回稳定枚举值并保留原有中文 `message` 兼容文案：① `selection_guard_failed`（非原子排除路径文件清单轮询、路径映射或应用未勾选任一环节失败，目标保持暂停、未 `recheck` 且未自动启动，最高优先级并与 `recheck`/`start` 互斥）；② `already_exists_selection_kept`（目标种子已存在且源端含未勾选文件，保留目标原有文件勾选未覆盖）；③ `start_failed`（非原子排除路径已完成入种与文件勾选继承，但恢复启动失败）；④ `recheck_failed`（显式请求 `recheck=true` 时目标驱动不支持或触发 `recheck` 失败）。多告警并发时按固定安全优先级收敛：`selection_guard_failed` > `already_exists_selection_kept` > `start_failed` > `recheck_failed`。**插件向后兼容策略**：探测到宿主具备 `downloader.transfer.warning_code.v1` 时优先按 `warning_code` 分支判定；老宿主缺失该能力位时回退原有中文 `message` 文本匹配兜底。**安全红线**：宿主严禁暴露 `/host/v1/downloaders/export` 返回原始 `.torrent` 字节；转种过程原始 `.torrent` 仅在宿主内存中流转且绝不写入日志或响应体（不泄露私有站 `passkey`/`announce`），若源下载器（如 Transmission/rTorrent）不支持远端导出则返回结构化 `501` 错误 |
| `GET /host/v1/subscribes` / `POST /host/v1/subscribes` | `subscribe:read` / `subscribe:write` | `GET` 默认仅查询活跃订阅（`N`/`R`/`H`，`HostClient.ListSubscribes`）；传入可选布尔查询参数 `include_inactive=true`（支持 `true`/`false`/`1`/`0`，非法值返回 `400`）时返回全部未归档订阅（`N`/`R`/`H`/`S`/`P`，`HostClient.ListAllSubscribes`），均含 `completed_episodes`、`best_version_satisfied*` 及只读运行态优先级 `current_priority`、`episode_priority`、多版本 `version_progress` 摘要；`POST` 受控创建/克隆订阅（能力标识 `subscribe.crud.v1`，`HostClient.CreateSubscribe`），持 `SubLock` 落盘并发布 `subscribe.added` |
| `GET /host/v1/subscribes/{id}` / `PUT /host/v1/subscribes/{id}` | `subscribe:read` / `subscribe:write` | `GET` 返回单条订阅完整只读摘要（`HostClient.GetSubscribe`，含只读 `current_priority`、`episode_priority` 与多版本 `version_progress` 摘要）；`PUT` 受控更新白名单配置字段（`HostClient.UpdateSubscribe`），持 `SubLock` 落盘并发布 `subscribe.modified`，**携带 `username` 或运行态受保护字段直接返回 `422` + `rejected_fields`** |
| `POST /host/v1/subscribes/{id}/force-search` | `subscribe:write` | 触发单条订阅强制搜索（能力标识 `subscribe.crud.v1`，`HostClient.ForceSearchSubscribe`），优先入队后台搜索池并返回执行状态与审计日志 |
| `GET /host/v1/subscribes/{id}/decisions` | `subscribe:read` | 返回该订阅同源脱敏决策追踪摘要（`HostClient.GetSubscribeDecisions`，复用 `/api/v1/subscribe/{id}/decisions` 同源清洗并剔除下载链/站点私密域名） |
| `GET /host/v1/subscribes/{id}/candidate-evidence` | `subscribe:read` | 查询与该订阅相关的站点候选证据只读摘要（能力标识 `subscribe.candidate_evidence.v1`，`HostClient.ListSubscribeCandidateEvidence`）：聚合内存 RSS/搜索匹配上下文与决策缓存，返回资源标题、描述、站点名、集数列表、季范围、标注总集数、合集/完结提示、`match_source`、`resource_source`、体积与发布时间；**严禁暴露内部 Context、cookie、passkey、enclosure/download 鉴权链或内网地址** |
| `POST /host/v1/subscribes/resolve-missing` | `subscribe:read` | 主程序同源缺集口径只读查询（能力标识 `subscribe.resolve_missing.v1`，`HostClient.ResolveSubscribeMissing`）：支持 `subscribe_id` 或显式媒体/季参数，支持 `best_version_accept_downloaded`、`manual_total_episode`、`totals_are_episode_numbers`、`raise_on_query_failure`，复用 `EvaluateBestVersionStatus` 与媒体库/下载历史合并口径；**严格区分「媒体库查询失败」与「未找到/缺集」**（返回 `query_failed`/`query_error`，`raise_on_query_failure=true` 时返回 HTTP `502`） |
| `GET /host/v1/subscribes/default-tv-config` | `subscribe:read` | 读取宿主 `DefaultTvSubscribeConfig` 只读脱敏配置（`HostClient.GetDefaultTVSubscribeConfig`） |
| `GET /host/v1/search/last` | `subscribe:read` | 读取严格脱敏的最近搜索结果摘要（`HostClient.GetLastSearchResults`），剔除任何 passkey/cookie/私有站点下载链与内网地址 |
| `GET /host/v1/subscribes/history` | `subscribe:read` | 查询订阅完成历史脱敏列表：兼容旧 `?limit=`（`HostClient.ListSubscribeHistory`）与按媒体类型/分页查询 `?type=&page=&count=`（`HostClient.ListSubscribeHistoryPage`） |
| `POST /host/v1/subscribes/{exists\|add\|history\|delete\|state\|remove}` | `subscribe:read` / `subscribe:write` | 订阅查重、提交、归档、按用户删除、启停与按 ID 取消 |
| `POST /host/v1/subscribes/refresh-progress` | `subscribe:write` | 高层受控订阅进度重算（能力标识 `subscribe.mutation.v1`）：传入 `{"subscribe_id": 123}`，由宿主复用媒体库核验、元数据季集数与整理历史重算 `completed_episodes` / `missing_episodes` / `lack_episode` 并记录 `plugin_id` 审计日志 |
| `POST /host/v1/subscribes/backfill-episodes` | `subscribe:write` | 高层受控已入库集数回填（能力标识 `subscribe.mutation.v1`）：传入 `subscribe_id`、`episodes`（电视剧正整数集号，电影留空或 `[0]`）、可选 `version_id` 与 `mark_best_satisfied`；宿主校验集数边界并统一重算进度与可选顶档优先级 |
| `POST /host/v1/subscribes/rollback-episodes` | `subscribe:write` | 高层受控已完成集数回退（能力标识 `subscribe.rollback_episodes.v1`，`HostClient.RollbackSubscribeEpisodes`）：传入 `subscribe_id`、`episodes`（电视剧非空正整数集号列表，电影留空或 `[0]`）与可选 `version_id`；持 `SubLock` 从 `completed_episodes`（及目标 `version_id` 的 `version_progress.completed_episodes`）移除指定集号，同步清理受影响集 `episode_priority`/`current_priority`/`best_version_satisfied*` 并在不再满足 Hold 条件时切回 Running，重算 `missing_episodes`/`lack_episode`、失效 RSS seen 并广播 `subscribe.modified`。电影启用多版本规则并指定 `version_id` 时，仅清理该版本的 `version_progress` 与洗版态（隔离其他版本），并严格按 `version_mode` 重算顶层聚合完成态：`all` 模式（默认）下任一启用版本回退后顶层 `completed_episodes` 清空且 `lack_episode = 1`；`any` 模式下若仍有其他启用版本已完成则顶层保持 `[0]` 与 `lack_episode = 0`，全部启用版本均未完成时清空顶层 `completed_episodes` 且 `lack_episode = 1`。重复回退不在已完成列表中的集号时幂等返回 `changed: false`；`PUT /host/v1/subscribes/{id}` 与 `PUT /api/v1/subscribe/{id}` 对 `completed_episodes` 的 `422` 保护保持不变 |
| `POST /host/v1/subscribes/best-version` | `subscribe:write` | 高层受控洗版达标与优先级回滚（能力标识 `subscribe.mutation.v1`）：传入 `subscribe_id`、`action`（`mark_satisfied` \| `rollback`）、可选 `episodes`、`version_id` 与 `archive_if_complete`；由宿主内部通过 Neo `EncodePriority` 编码维护顶档/清零与状态机一致性，绝不暴露裸写 `username` 或任意运行态覆盖 |
| `GET /host/v1/users` / `POST /host/v1/users/{status\|rename\|delete}` | `user:read` / `user:write` | 本地非超管用户管理 |
| `POST /host/v1/notify/{send\|edit\|tg-approvers}` | `notify:send` | 发送/编辑通知与校验 TG 审批人 |
| `POST /host/v1/events/emit` | `event:emit` | 向宿主 EventBus 广播事件 |
| `POST /host/v1/plugins/{target}/call/{action}` | `plugin:call:<target>` | 跨插件 RPC；校验被调方 `exports` 白名单；宿主注入 `X-MP-Caller-Plugin`；调用深度上限 `4`；单次超时 `30s` |

#### 5.4.1 Go SDK 只读上下文调用示例（TMDB 逐集与脱敏下载上下文）

```go
// 1. 查询 TMDB TV 逐集（需 manifest.permissions 声明并获授权 metadata:read）
season := 1
epResp, err := host.GetTMDBTVEpisodes(ctx, 12345, &season) // 传入 nil 获取全剧各季逐集
if err == nil {
	for _, ep := range epResp.Episodes {
		_ = fmt.Sprintf("S%02dE%02d %s (%s)", ep.SeasonNumber, ep.EpisodeNumber, ep.Name, ep.AirDate)
	}
}

// 2. 按 download_hash 查询脱敏下载上下文（需 manifest.permissions 声明并获授权 downloader:read）
dlCtx, err := host.GetDownloadContext(ctx, "0123456789abcdef0123456789abcdef01234567")
if err == nil {
	_ = fmt.Sprintf("%s | %s (%s)", dlCtx.TorrentName, dlCtx.TorrentDescription, dlCtx.Date)
}
```

`GET /host/v1/metadata/tmdb/tv/{id}/episodes` 响应示例：

```json
{
  "tmdb_id": 12345,
  "name": "示例番剧",
  "original_name": "Sample Anime",
  "total_seasons": 2,
  "seasons": [
    {
      "season_number": 1,
      "name": "第 1 季",
      "air_date": "2025-01-05",
      "episode_count": 12,
      "episodes": [
        {
          "id": 9001,
          "season_number": 1,
          "episode_number": 1,
          "name": "第 1 话",
          "air_date": "2025-01-05",
          "overview": "首播简介",
          "runtime": 24,
          "episode_type": "standard"
        }
      ]
    }
  ],
  "episodes": [
    {
      "id": 9001,
      "season_number": 1,
      "episode_number": 1,
      "name": "第 1 话",
      "air_date": "2025-01-05",
      "overview": "首播简介",
      "runtime": 24,
      "episode_type": "standard"
    }
  ]
}
```

> **TMDB 完结守卫、逐季开播日期只读字段与向后兼容约定**：
> - `TMDBMetadataResponse` 暴露 `status`（`string`）、`next_episode_to_air`（`*TMDBEpisodeItem`）与 `last_episode_to_air`（`*TMDBEpisodeItem`）；`TMDBEpisodeItem` 暴露 `episode_type`（`string`，常见值 `standard`、`mid_season`、`finale`）。
> - `TMDBMetadataResponse.seasons[]`（兼容 `[]map[string]any`，并配套提供可选强类型视图 `TMDBSeasonSummary`）每项包含 `season_number`、`episodes`、`episode_count` 及可选 `air_date`（规范化 `YYYY-MM-DD`，`omitempty`；覆盖 S00/S01/S02+ 及尚未录入分集的预播季）。TMDB 未提供或日期无效时必须省略 `air_date` 键，**宿主绝不回退填入整剧 `release_date`/`first_air_date`**，由插件按需自行回退。
> - 所有新增字段均带 `omitempty`：老宿主未返回、上游为 `null` 或电影条目无单集/季摘要时字段自动省略（Go SDK 侧对应零值 `""` / `nil`），插件应按空值容错优雅降级，且字段均为严格白名单脱敏只读投影，绝不含 API Key 或代理凭据。

`GET /host/v1/download/context?hash=...` 响应示例：

```json
{
  "download_hash": "0123456789abcdef0123456789abcdef01234567",
  "title": "示例番剧",
  "year": "2025",
  "type": "电视剧",
  "tmdbid": 12345,
  "seasons": "S01",
  "episodes": "E13",
  "torrent_name": "[SubGroup] Sample Anime - 13 [1080p].mkv",
  "torrent_description": "第13话 简繁日内封字幕",
  "date": "2025-04-06 20:00:00",
  "created_at": "2025-04-06 20:00:00"
}
```

#### 5.4.2 订阅优先级编码、洗版达标契约与受控 Mutation 说明

- **Neo 内部优先级编码与上游差异**：MoviePilot-Neo-Go 内部使用三层过滤编码公式 `EncodedPriority = (TierCount - TierIdx) * 2000 + clamp(L3Score + 500, 0, 1999)`（见 `internal/domain/filter.go`），**不存在**上游 V3 的 `priority == 100` 固定标度约定。
- **通用 REST `PUT /api/v1/subscribe/{id}` 严格校验**：通用 REST 更新仅允许修改用户可编辑配置字段；携带受保护运行态字段（如 `episode_priority`、`current_priority`、`completed_episodes`、`missing_episodes`、`existing_rel_paths`、`version_progress`、`decision_summary`、`last_update`、`best_version_satisfied`）、`username` 或 `note` 运行态子键时，宿主直接返回 **HTTP 422 Unprocessable Entity** 并在响应中列出 `rejected_fields`（不再静默 200 忽略）。
- **只读洗版达标与运行态优先级契约**：插件应通过 `SubscribeItem.best_version_satisfied`（整部是否已集齐且达到洗版顶档）与 `SubscribeItem.best_version_satisfied_episodes`（电视剧已达洗版顶档的升序集号列表）判定洗版完成状态，严禁硬编码比较 `priority == 100`；同时 `SubscribeItem` 通过只读字段 `current_priority`、`episode_priority` 与多版本 `version_progress`（对齐 REST `GET /api/v1/subscribe` 字段结构，**严禁透出 `existing_rel_paths` 等本机路径或凭据**）暴露运行态优先级基线供精确比较与继承。上述字段均为**严格只读**，任何写入仍必须走受控 mutation 接口（`/host/v1/subscribes/backfill-episodes`、`rollback-episodes`、`best-version`、`refresh-progress`），`PUT /api/v1/subscribe/{id}` 与 `PUT /host/v1/subscribes/{id}` 维持 `422` 拒绝保护不变。
- **`SubscribeItem`（`HostClient.ListSubscribes` / `HostClient.ListAllSubscribes` / `HostClient.GetSubscribe`）核心字段**：除 `id`、`name`、`year`、`type`、`tmdbid`/`imdbid`/`doubanid`/`bangumiid`、`season`、`episode_group`、`state`、集数/进度、洗版标志外，还统一返回规范媒体身份、只读运行态优先级与多版本进度摘要及完整脱敏检索/过滤/入库配置字段：

| 分类 | 字段（JSON 名） | 类型 | 说明 |
|---|---|---|---|
| 规范媒体身份 | `media_source`、`media_id`、`season` | `string` / `*int` | `media_source`/`media_id` 与 `SubscribeRecord` 一致；`season` 为与宿主 `subscribeSeasonKey` 对齐的有效季号：电影恒为 `nil`（JSON 省略），电视剧显式 S00 为 `0`、默认季（非显式 0）归一化为 `1`、常规季为正整数 |
| 检索约束 | `keyword`、`include`、`exclude`、`quality`、`resolution`、`effect`、`custom_words`、`search_imdbid` | `string` / `bool` | 经脱敏护栏过滤凭据、内网 IP 与本机绝对路径 |
| 过滤与站点 | `filter`、`filter_groups`、`sites` | `string` / `[]string` / `[]int64` | `filter` 为单规则过滤字段（显式配置优先，空且单规则组时回填首项）；`sites` 仅保留正整数站点 ID，严禁暴露站点域名/Cookie/Passkey |
| 入库与集数 | `save_path`、`downloader`、`target_storage`、`release_group`、`episode_offset`、`poster`、`backdrop`、`description` | `string` | `poster`/`backdrop` 共用 URL 安全脱敏（仅放行公网无凭据 `http(s)` URL 或安全相对图片路径）；`description` 经安全文本脱敏并限长（拦截凭据、嵌入 URL、内网 IP 与本机绝对路径） |
| 洗版与多版本 | `best_version_timeout_days`、`upgrade_min_delta`、`skip_library_check`、`media_category`、`include_variants`、`include_variant_types`、`version_mode` | `*int` / `int` / `bool` / `string` / `[]string` | 与受控创建 `AddSubscribeRequest`（`CreateSubscribeRequest` 别名）及受控更新 `UpdateSubscribeRequest` 保持字段、校验与归一化一致（`best_version_timeout_days` 可空三态：`nil`/省略沿用对应媒体类型全局默认、`0` 本订阅不限、`>0` 自定义天数；`upgrade_min_delta >= 0`、`version_mode` 为 `""`\|`all`\|`any`、`include_variant_types` 经白名单归一化去重）；严禁放开任何运行态只读字段（含洗版超时计时锚点与 `archive_reason`） |
| 只读运行态优先级与多版本进度 | `current_priority`、`episode_priority`、`version_progress` | `int` / `map[string]int` / `map[string]SubscribeVersionProgress` | **严格只读**（沿用 `subscribe:read` 权限，空值 `omitempty` 省略，写入须经受控 mutation 接口）：`current_priority` 为整部/当前版本优先级数值；`episode_priority` 为集号字符串到正整数优先级的映射（如 `"1": 100`、`"2": 200`）；`version_progress` 按版本 ID 映射 `SubscribeVersionProgress` 只读摘要（仅含 `current_priority`、`episode_priority`、`completed_episodes`、`missing_episodes`、`lack_episode`、`completed`、`state`、`best_version_satisfied`、`best_version_satisfied_episodes`，**绝不透出 `existing_rel_paths` 等本机路径或任何凭据**） |
- **高层受控 Mutation（能力标识 `subscribe.mutation.v1`，需 `subscribe:write` 权限）**：

```go
// 1. 触发宿主基于媒体库与整理历史重算订阅进度
refreshed, err := host.RefreshSubscribeProgress(ctx, subID)

// 2. 受控回填已入库集数（可选同步标记为洗版达标）
backfilled, err := host.BackfillSubscribeEpisodes(ctx, pluginsdk.BackfillSubscribeEpisodesRequest{
	SubscribeID:       subID,
	Episodes:          []int{1, 2, 3},
	MarkBestSatisfied: true,
})

// 3. 标记指定分集（或整部）洗版达标（可选整部完成时由宿主自动归档）
marked, err := host.MutateSubscribeBestVersion(ctx, pluginsdk.MutateSubscribeBestVersionRequest{
	SubscribeID:       subID,
	Action:            pluginsdk.SubscribeBestVersionActionMarkSatisfied,
	Episodes:          []int{1, 2},
	ArchiveIfComplete: false,
})

// 4. 回滚指定分集（或整部）洗版优先级以恢复重洗
rolled, err := host.MutateSubscribeBestVersion(ctx, pluginsdk.MutateSubscribeBestVersionRequest{
	SubscribeID: subID,
	Action:      pluginsdk.SubscribeBestVersionActionRollback,
	Episodes:    []int{2},
})

// 5. 受控回退已完成集数并同步清理洗版态（能力标识 subscribe.rollback_episodes.v1，需 subscribe:write 权限）
// 电视剧传正整数集号，电影传 nil 或 []int{0}；多版本可传 version_id 仅回退指定版本
rolledBack, err := host.RollbackSubscribeEpisodes(ctx, pluginsdk.RollbackSubscribeEpisodesRequest{
	SubscribeID: subID,
	Episodes:    []int{2},
	VersionID:   "", // 可选：多版本订阅目标版本 ID
})
```

### 5.5 轻量只读媒体库聚合、文件目标与沙箱安全封面

> **当前范围说明（轻量只读最小集）**：本组接口直接复用宿主现有成功整理记录（`transferhistory` / `strm_record`）与既有 `mediaserveritem` 元数据/封面补全（纯数据库与内存聚合，普通请求绝不触发磁盘递归扫盘或逐作品远程刮削）。**不包含**全盘递归扫盘索引引擎、异步刷新任务队列、快照版本锁、`/host/v1/library/changes` 增量游标、媒体库变更事件总线或跨 iframe 前端查询缓存协议。

| 端点 | Go SDK 方法 | 所需权限（Grant） | 参数 / 响应与安全边界 |
|---|---|---|---|
| `GET /host/v1/library/media` | `HostClient.ListLibraryMedia` | `metadata:read` | 参数：`type`（`movie`\|`tv`\|`""`）、`query`（标题/年份）、`page`（默认 `1`）、`page_size`（默认 `30`，上限 `100`）。按作品聚合稳定分页返回 `media_id`（有 TMDB ID 时优先 `tmdb:<type>:<id>`，无 TMDB ID 时按类型+规范化标题+年份确定性生成 `work:<type>:<hash>`，不伪造元数据）、`title`、`year`、`tmdb_id`、`imdb_id`、`poster_url`、`backdrop_url`、`artwork_ref`、`file_count`、`season_count`、`seasons`、`updated_at` 及 `source`。**安全红线**：列表响应严禁泄露任何物理文件路径，并实时按当前授权目录边界过滤。 |
| `GET /host/v1/library/media/{id}/targets` | `HostClient.ListLibraryTargets` | `storage:read` | 参数：`season`（可选按季筛选）、`page`（默认 `1`）、`page_size`（默认 `100`，上限 `200`）。返回作品在当前授权目录内的文件目标（`file_id`、`storage`、`path`、`pick_code`、`file_name`、`size`、`season`、`episode`、`transfer_id`、`is_strm`、`updated_at`），支持多季/多集/同集多版本及本地、云盘（如 `u115`）、STRM 目标表达；返回字段可直接传给 `HostClient.ReadStorageStream`。**安全红线**：`pick_code` 仅含纯云盘句柄，绝不含 Cookie/Token/长期直链；目录或权限撤销后立刻不可见，绝不越权返回缓存路径。 |
| `POST /host/v1/library/artwork/resolve` | `HostClient.ResolveLibraryArtwork` | `metadata:read` | 请求体 `{"artwork_ref":"...","poster_url":"...","kind":"poster\|backdrop","width":500}`，返回 `{"url":"/api/v1/plugin/artwork?token=...","expires_at":...}`。将合法 TMDB 图片路径或宿主 `mediaserveritem` 已存在的受控媒体服图片引用解析为短时（默认 20 分钟）HMAC-SHA256 签名只读代理 URL，供无 `allow-same-origin`、无 Cookie 的社区沙箱 iframe 直接 `<img src>` 加载。**安全红线**：无图或无匹配媒体服条目时安全返回空 URL；严禁暴露 TMDB Key、媒体服 Key、Cookie 或内网地址；拒绝任意外部非法 URL、SSRF 目标与路径穿越（返回 `403`）；代理端点仅放行安全 `image/*`（拒绝 SVG/HTML）并强制附带 `X-Content-Type-Options: nosniff`、`Cross-Origin-Resource-Policy: cross-origin` 与 `Cache-Control: private, max-age=...`。 |

---

## 6. 异步事件模型（至多一次 + 游标补偿）

### 6.1 标准事件 DTO

宿主订阅 L1 `eventbus`，按 `manifest.events` 白名单经每插件独立有界队列（容量 `64`，单次投递超时 `2s`）异步推送到插件 UDS `POST /_internal/event`：

```json
{
  "seq": 42,
  "id": "evt-01abc",
  "type": "transfer.complete",
  "source": "transfer",
  "trace_id": "tr-98f1a2",
  "timestamp": "2026-12-11T12:00:00Z",
  "payload": {
    "transfer_id": 108,
    "title": "星际穿越",
    "year": "2014",
    "media_type": "电影",
    "tmdb_id": 157336,
    "media_source": "tmdb",
    "media_id": "157336",
    "src_path": "/downloads/Interstellar.mkv",
    "dest_path": "/media/外语电影/星际穿越 (2014)/星际穿越.mkv",
    "dest_storage": "u115",
    "cloud_path": "/media/外语电影/星际穿越 (2014)/星际穿越.mkv",
    "strm_path": "/strm/外语电影/星际穿越 (2014)/星际穿越.strm",
    "success": true
  }
}
```

支持的公共事件类型：`transfer.complete`、`transfer.failed`、`subscribe.added`、`subscribe.matched`、`subscribe.modified`、`subscribe.complete`、`subscribe.deleted`、`download.added`、`download.file_deleted`、`media.scraped`、`message.action`、`plugin.action`、`notice.message`、`site.userdata.refreshed`。

- **站点用户数据刷新完成事件（`site.userdata.refreshed` / `pluginsdk.SiteUserDataRefreshedEventData`，需 `site:userdata:read` 权限，能力位 `site.userdata_status.v1`）**：
  - 宿主在定时刷新（`scheduler`）、管理端手动刷新（`manual`）或插件受控触发刷新（`plugin`）完成后统一发布**单条汇总事件**（全量 `scope="all"`，单站 `scope="site"`，多站子集 `scope="sites"`），杜绝批量刷新逐站事件风暴；
  - **权限 Fail-Closed**：插件必须在 `manifest.events` 声明 `site.userdata.refreshed` 且同时声明并获用户授予 `site:userdata:read` 权限方可接收；属宿主保留事件，严禁通过 `/host/v1/events/emit` 伪造；
  - **严格脱敏白名单字段**：`scope`（`all` \| `site` \| `sites`）、`site_id`（单站时正整数 ID）、`site_ids`（全量/多站时升序去重正整数 ID 列表）、`succeeded_count`、`failed_count`、`trigger`（`scheduler` \| `manual` \| `plugin`）、`refreshed_at`（RFC3339），绝不包含站点域名、URL、Cookie、Passkey 或原始错误文本。

- **整理完成与刮削事件语义约定（不新增泛化批事件）**：
  - 整理完成明确沿用逐条 `transfer.complete` 事件（建议插件侧按短时间窗防抖聚合），**不新增** `organizer.completed`、`sync.completed`、`metadata.scrape.completed` 或 `mediaserver.refresh` 进插件事件白名单；
  - `media.scraped`（`pluginsdk.MediaScrapedEventData`，详情扩展能力标识 `event.media_scraped.details.v1`）保持既有字段（`target_path`/`title`/`year`/`media_type`/`tmdb_id`/`season`/`episode`）100% 向后兼容，并向后兼容追加严格脱敏的可选字段（`omitempty`）：
    - `media_source` / `media_id`：复用 `ResolvePluginMediaIdentity` 确定性投影的规范媒体身份；
    - `generated_files`（`[]string`）：本次刮削生成文件的纯 basename 摘要（如 `["tvshow.nfo","poster.jpg"]`），强制剥离目录路径与敏感文件名，**严禁包含任何宿主机绝对路径、目录前缀、URL 或凭据**；
    - `items`（`[]pluginsdk.MediaScrapedItem`）：受影响媒体脱敏身份摘要数组 `[{"media_source":"...","media_id":"...","tmdb_id":123,"title":"...","year":"2024","media_type":"电影"}]`（单条刮削亦按一致语义填充单元素数组，零本地路径、零凭据）。插件可通过 `/host/v1/capabilities` 探测 `event.media_scraped.details.v1` 并在旧宿主缺省字段时平滑降级。

#### `transfer.complete` 与 `transfer.failed` 语义边界及 DTO 规范

- **语义边界（100% 向后兼容）**：
  - `transfer.complete`（`pluginsdk.TransferCompleteEventData`，媒体身份与剧集组透传能力标识 `event.transfer_complete.context.v1`）维持「整理入库完成（成功）」契约不变；**仅订阅 `transfer.complete` 的插件绝不会收到失败事件**。在零额外 DB 查询或网络请求前提下，增量透传公开可选字段 `media_source`、`media_id` 与 `episode_group`（空值省略）：身份投影复用与 `GET /host/v1/transfer/history` 一致的 `ResolvePluginMediaIdentity`（优先保留显式主身份如 `douban`/`bangumi`/`anilist` 不被辅助 `tmdb_id` 覆盖，缺省按 `tmdb_id` → `douban_id` → `bangumi_id` → `anilist_id` → `imdb_id` 确定性推导），`episode_group` 经去空白与凭据/路径安全清洗，确保事件实时路径与历史游标补拉路径口径一致。
  - `transfer.failed`（`pluginsdk.TransferFailedEventData`）为独立标准只读事件，由宿主整理失败路径（含伴生文件整理失败、前置护栏拦截等）广播，仅投递给在 `manifest.events` 中显式订阅 `transfer.failed` 的运行中插件。
  - 两者均属宿主保留核心事件，无特权插件严禁通过 `/host/v1/events/emit` 伪造（返回 `403 Forbidden`）。
- **`transfer.failed`（`pluginsdk.TransferFailedEventData`）脱敏白名单字段**：

| 字段（JSON 名） | 类型 | 说明 |
|---|---|---|
| `transfer_id` | `int64` | 整理历史记录 ID（前置校验失败未落库时省略） |
| `subscribe_id` | `int64` | 关联订阅 ID（可选） |
| `download_hash` | `string` | 关联下载任务小写 InfoHash（可选） |
| `mode` | `string` | 整理模式（如 `copy`/`move`/`link`/`u115_rapid`，可选） |
| `src_path` / `dest_path` / `dest_storage` / `cloud_path` / `strm_path` | `string` | 与 `transfer.complete` 同源的路径与存储标识（经 `sanitizePluginSavePath` 清洗，拦截 URL 凭据、UNC 内网路径与系统敏感路径） |
| `title` / `year` / `media_type` / `tmdb_id` | `string` / `int` | 脱敏媒体标识摘要（可选） |
| `season` / `episode` / `episodes` | `*int` / `[]int` | 季号（保留 `0` 表示 S00 特别篇）、单集集号与集数列表（可选） |
| `success` | `bool` | **恒为 `false`**（宿主强制覆盖，始终显式序列化输出） |
| `reason` | `string` | 脱敏后的失败原因摘要（可选） |

- **`reason` 脱敏与长度守卫**：
  - 自动剥离原始调用栈与 panic trace（截断 `goroutine ... [running]:`、`created by ...`、`*.go:<line>` 等堆栈帧），折叠控制字符为单行摘要；
  - 统一抹除 URL（含 query/userinfo/tracker/私有站点链接）为 `[redacted-url]`，掩码 `Authorization`（Bearer/Basic/Token）、`Cookie`/`Set-Cookie`（含多段分号键值对）、`passkey`/`authkey`/`token`/`apikey`/`secret`/`password` 等敏感凭据，掩码内网/回环 IP 为 `[redacted-ip]` 及宿主机敏感文件路径（如 `/.ssh`、`app.env`、`/etc/passwd`）为 `[redacted-path]`；
  - 强制截断至 **512 runes**（超长末尾追加 `…`），确保不泄露敏感凭据或原始长堆栈。
  - `PrimaryKey` 优先取 `transfer_id`，缺失时依次回退至 `dest_path` → `src_path` → `download_hash` → `title`（受 128 runes 上限守卫）。

其中 `plugin.action`（`pluginsdk.PluginActionEventData`）由宿主在完成聊天入口鉴权后，仅**精准单播投递**给在 `manifest.commands` 中注册了对应斜杠命令的目标运行中插件（绝不广播给无关插件，绝不泄露 Bot Token / Secret）。载荷字段包括：`plugin_id`、`command`、`action`、`args`、`raw_text`、`channel`、`userid`、`username`、`chat_id`、`data`。

### 6.1.1 Phase 4：插件命令注册、结构化通知内容与自定义通知类型契约

- **宿主运行时特性标识**：
  - `plugin.commands.v1`（`pluginsdk.HostFeaturePluginCommands`）：支持 `manifest.commands` 注册、Telegram `setMyCommands` 融合同步与 `plugin.action` 精准路由；
  - `notify.structured.v1`（`pluginsdk.HostFeatureStructuredNotify`）：支持 `NotifyMessageRequest.content`（`NotificationContent`）多渠道富渲染与无损纯文本回退；
  - `notify.plugin_types.v1`（`pluginsdk.HostFeaturePluginNoticeTypes`）：支持 `manifest.notice_types` 声明、`NotifyMessageRequest.notice_type` + `template_vars` 白名单清洗、用户自定义通知模板渲染及宿主模板编辑器预览集成。
- **插件远程命令声明（`manifest.commands`）**：
  - 字段：`cmd`（规范化为 `/<lowercase>`，仅允许 `^/[a-z0-9][a-z0-9_:-]{0,47}$`）、`action`、`title`、`desc`、`data`、`category`。
  - 冲突与安全红线：禁止覆盖宿主核心保留命令（`/start`、`/help`、`/subscribe`、`/subscribes`、`/search`、`/transfer`、`/downloading`、`/sites`、`/cookiecloud`、`/mediaserver_sync`、`/clear_cache`、`/version` 等）；跨插件重名按 `manifest.order` 升序与 `manifest.id` 字典序确定性优先并记告警；命令触发严格遵循入站聊天鉴权边界。
- **结构化通知内容（`NotifyMessageRequest.content` / `NotificationContent`）**：
  - 支持 `title`、`subtitle`、`summary`、`fields`（`label`/`value`/`short`/`inline`）、`blocks`（`title`/`text`/`lines`/`collapsed`/`max_lines`/`max_chars`）、`links`（`label`/`url`，严格仅允许 `http://` 与 `https://`，拒绝 `javascript:`/`data:`/`file:`）、`footer`、`image_policy`（`auto` | `omit` | `prefer`）。
  - 宿主强制截断硬上限并按目标渠道渲染：Telegram Rich HTML 自动排版双栏表格与 `<details>` 折叠诊断块（降级时安全转纯文本/经典 HTML），Markdown 渠道安全转义并缩进分段，Webhook 附加结构化 `content` JSON 对象，纯文本渠道无损回退。保留现有 `title`/`text`/`image`/`link`/`buttons` 100% 向后兼容。
- **通知事件广播（`notice.message` / `pluginsdk.NoticeMessageEventData`，需 `notify:read` 权限）**：
  - 保留原有 8 个平铺兼容字段（`channel`、`mtype`、`title`、`text`、`image`、`link`、`userid`、`username`），同时按白名单可选透传 `notice_type`、`content`（`*NotificationContent`，经受控长度/数量截断与 `http(s)` URL 白名单清洗）与安全只读 `buttons`（`[][]NoticeMessageButton`，仅含 `text`、合法 `http(s)` `url` 与白名单 `style`，绝不透传 `callback_data` 等内部交互凭据）；上述新增字段均在清洗后为空时省略，保持 100% 向后兼容。
  - **测试通知与 Fail-Closed 广播边界**：宿主「系统设置 → 通知渠道」测试通知（`POST /api/v1/system/notification/test`）与通知模板测试（`POST /api/v1/system/notification/template/test`）固定设置 `SkipDispatchHook: true`，仅用于验证原生通知渠道，不触发 `OnDispatch` 与 `notice.message` 插件转发广播；同时场景开关为 `admin` 或 `off` 的分类按 Fail-Closed 策略不对外广播 `notice.message`。验证插件转发链路请使用对应插件自带的测试入口。
- **插件自定义通知类型与模板变量（`manifest.notice_types` + `notice_type` + `template_vars`）**：
  - `manifest.notice_types` 声明 `type`、`name`、`description`、`variables`（`name`/`description`/`example`）、`sample`（`title`/`text`/`content`）。宿主统一使用唯一命名空间键 `plugin:<plugin_id>:<type>`，兼容调用方传短名 `<type>` 自动补全当前插件归属，绝不允许跨插件冒充或覆盖内置系统通知类型。
  - `template_vars` 由宿主经 `SanitizeTemplateVars` 严格白名单清洗：过滤 `__proto__`/`constructor`/`prototype`/`__class__`/`__globals__`/`__builtins__`/`_...`/`config`/`secret`/`token`/`cookie`/`passkey`/`password` 等保留字与凭据键；最大嵌套深度 `4`、单层最多 `64` 键；仅允许基础 JSON 类型，明确拒绝 `NaN`/`±Inf` 与非法类型。
  - 命中用户在宿主配置表 `NotificationTemplates` 中配置的自定义模板时自动在安全 Jinja2 沙箱渲染；未配置时优雅回退到 `content` 或 `title`/`text`。宿主 `GET /api/v1/system/notification/templates` 与模板编辑/预览页自动聚合已启用插件通知类型并支持变量速查与示例实时预览。

其中 `download.added`（`pluginsdk.DownloadAddedEventData`，能力位 `event.download_added.context.v1` / `event.download_added.title_fallback.v1`）按白名单透传脱敏任务与媒体字段：`download_hash`、`downloader`、`site_name`（仅脱敏展示名，含 `://`、`download.php`、`.torrent` 或凭据键时 Fail-Closed 拦截）、`title`、`title_is_fallback`、`title_year`、`media_type`、`genre_ids`、`media_source`、`media_id`、`torrent_title`、`season_episode`、`download_episodes`、`tmdbid`、`save_path`、`size`、`subscribe_id`；严格过滤并**禁止暴露**页面链接（`page_url`）、种子描述（`description`）、用户名（`username`）、封面图（`image`）及任何凭据（`cookie`/`passkey`/`enclosure`）。

- **`title` 清洗与 `title_is_fallback` 语义**（能力位 `event.download_added.title_fallback.v1`，`pluginsdk.HostFeatureEventDownloadAddedTitleFallback`，零 DB 迁移）：
  - `title` 为真实元数据标题（显式提供 `MediaIn.Title`、或携带媒体身份命中宿主元数据回填、或订阅名）时，`title_is_fallback` 为 `false`（`omitempty` 省略）；
  - `title` 非真实元数据标题（未识别或元数据标题为空时，Web 与 MCP 写入下载历史 `Title` 与发射事件 `title` 统一优先取宿主 `metainfo` 解析器干净片名，解析为空时才回退为原始种子名 `torrent_title`；或事件桥接在载荷缺失 `title` 时兜底回退到 `torrent_title`）时，`title_is_fallback` 为 `true`，同时 `torrent_title` 始终保留原始种子名不变；
  - 仅复用下载流程已有元数据查询与词法解析结果，不在事件发射或 `pluginhost` 投影阶段新增额外阻塞网络或重型 DB 查询。

- **`genre_ids` 三态语义**（Go SDK 字段保持 `GenreIDs []int`，通过自定义 `MarshalJSON` 零破坏实现，无额外布尔标志字段）：
  - **字段缺失**（Go `GenreIDs == nil`）：题材未知或上游未提供（含上游未返回题材元数据、或传入非数组/全非法元素脏值被 Fail-Closed 丢弃）；JSON 省略 `"genre_ids"` 键，SDK 反序列化后 `GenreIDs == nil`，消费插件可按需执行 TMDB/识别兜底。
  - **空数组 `[]`**（Go `GenreIDs != nil && len(GenreIDs) == 0`）：上游已明确判定该媒体无题材列表；JSON 显式输出 `"genre_ids":[]`，SDK 反序列化后 `GenreIDs != nil && len(GenreIDs) == 0`。
  - **非空正整数数组 `[16, ...]`**：上游已知具体题材 ID（桥接去重保序，上限 32 项）。
- **各下载路径实际行为（均严禁在事件触发点新增同步外部网络请求）**：
  - **Web 手动下载（`POST /api/v1/download/add`）**：透传 `media_in.genre_ids`（区分缺失、`[]` 与正整数列表）；若本请求已触发目录补全或封面刮削并拿到媒体详情，则无额外 IO 复用其 `genre_ids`。
  - **MCP 下载（`download_add`）**：若流程内已通过 `MediaChain.GetDetail` 获取到媒体详情且包含 `genre_ids`（含已知空列表 `[]`），原样透传；否则省略该字段。
  - **订阅自动下载（定时/手动搜索与 RSS 自动命中）**：无阻塞复用本轮 `resolveSubscribeSearchMediaContext`（`MediaChain.GetDetail`/`RecognizeMedia`，走本地缓存）已取得的 `MediaInfo.GenreIDs` 并按三态透传；当未装配 `MediaChain`、详情拉取失败或纯非 TMDB 来源未关联到题材 ID 时，保持 `"genre_ids"` 字段缺失。

其中 `subscribe.added`、`subscribe.modified`、`subscribe.complete`、`subscribe.deleted` 统一使用标准脱敏白名单 DTO `pluginsdk.SubscribeLifecycleEventData`（宿主输入端兼容顶层 `SubscribeRecord`、嵌套 `subscribe_info`/`subscribe`、`note` 配置子键以及旧键名 `mediaid`，输出端统一序列化为规范字段名 `media_id`；删除前无法读取源记录时降级保留 `subscribe_id`）：

| 分类 | 字段（JSON 名） | 类型 | 说明 |
|---|---|---|---|
| 主标识与媒体身份 | `subscribe_id`、`name`、`year`、`type`、`tmdbid`、`doubanid`、`bangumiid`、`imdbid`、`media_source`、`media_id`、`season`、`episode_group` | `int64`/`int`/`*int`/`string` | `media_id` 与 `SubscribeRecord`/`SubscribeItem` 命名一致（输入兼容旧键 `mediaid`，`media_id` 优先）；`season` 与 `SubscribeItem.season` 保持一致的有效季号语义（电影或最小无类型载荷为 `nil`，剧集显式 S00 为 `0`、默认季为 `1`、常规季为正整数） |
| 状态与集数进度 | `state`、`total_episode`、`start_episode`、`lack_episode`、`manual_total_episode` | `string`/`*int`/`bool` | 指针集数字段精确区分 `0`（如 S00/缺 0 集）与未设置 |
| 检索约束 | `keyword`、`include`、`exclude`、`quality`、`resolution`、`effect`、`custom_words`、`search_imdbid` | `string`/`bool` | 经安全清理拦截凭据参数、内网 IP 与本机绝对路径 |
| 过滤与站点 | `filter`、`filter_groups`、`sites` | `string`/`[]string`/`[]int64` | `sites` 仅透传正整数站点 ID（与 `SubscribeItem.sites` 对齐），绝不暴露站点域名/URL/Cookie/Passkey |
| 入库与洗版 | `save_path`、`downloader`、`target_storage`、`release_group`、`episode_offset`、`poster`、`upgrade_min_delta`、`skip_library_check`、`best_version`、`best_version_full`、`hold_for_best_version`、`replace_old_on_upgrade` | `string`/`int`/`bool` | `release_group`/`episode_offset`/`upgrade_min_delta` 兼容从宿主 `note` 字典提取；`poster` 仅放行无凭据公网 `http(s)` URL 或安全相对路径 |
| 归属、多版本与时间戳 | `media_category`、`include_variants`、`include_variant_types`、`version_mode`、`username`、`source`、`date`、`last_update` | `string`/`bool`/`[]string` | 严格白名单（`version_mode` 仅放行 `all`/`any`，`include_variant_types` 经安全清洗与去重），**绝不透传**原始 `note`、`decision_summary`、`existing_rel_paths`、`version_progress`、`episode_priority`、`current_priority` 或任何凭据 |

### 6.2 可靠消费模式（必读）

> **投递语义为「至多一次」（Best-Effort）**：当插件正在重启、崩溃熔断或有界队列（64）满时，实时推送的事件可能丢失。
> **推荐做法**（海拉鲁自动字幕队列范式）：
> 1. 收到 `transfer.complete` 后完成处理，并将 `last_transfer_id` 持久化到 `/host/v1/kv/last_transfer_id`；
> 2. 在插件启动完成 `Init` 后及 Cron 定时任务中，调用 `GET /host/v1/transfer/history?since_id=<last_transfer_id>&limit=50` 补拉所有遗漏的整理记录，幂等处理并推进游标。

---

## 7. HTTP 透明代理与短时签名 URL

### 7.1 透明代理契约

- 外部入口：`ANY /api/v1/plugin/proxy/{id}/{rest...}`
- 转发目标：插件 UDS `/_proxy/{rest}`（流式 `httputil.ReverseProxy`，天然支持大体积 `multipart/form-data` 上传、SSE 与二进制文件流）
- 鉴权：默认要求管理员；若 `manifest.http_proxy.routes` 中有匹配 `/{rest}` 的前缀规则且 `min_role: user`，则放宽至普通登录用户；亦支持通过 `?sig=` 携带短时签名令牌免 Bearer 头访问。
- 体积与并发限制：`http.MaxBytesReader` 限制请求体（默认 `64 MB`，上限 `256 MB`，超限返回 `413`）；每插件并发上限默认 `8`（超限返回 `429`）。
- **入站头清洗**：宿主转发前**强制剥离** `Authorization`、`Cookie` 及全部客户端伪造的 `X-MP-*` 头，然后由宿主重新注入：
  - `X-MP-Plugin-Token`: 当前插件 Scoped Token
  - `X-MP-Actor`: 当前操作用户名
  - `X-MP-Role`: `admin` 或 `user`
  - `X-MP-Trace-ID`: 链路追踪 ID
- **响应头加固**：宿主对代理响应强制附加 `X-Content-Type-Options: nosniff`、`Content-Security-Policy: sandbox`；若 `Content-Type` 包含 `text/html`，强制改写 `Content-Disposition: attachment` 防止存储型 XSS。

### 7.2 短时签名令牌（供 `<img>`、`<audio>`、浏览器直接下载）

浏览器原生标签无法附带 `Authorization: Bearer` 头。前端可调用：

- `POST /api/v1/plugin/proxy-sign`
  - 请求体：`{"plugin_id": "HyruleSubtitleStarter", "path": "/preview/123.srt"}`
  - 响应：`{"success": true, "data": {"sig": "...", "url": "/api/v1/plugin/proxy/HyruleSubtitleStarter/preview/123.srt?sig=...", "expires_at": 1765454460}}`
- 令牌默认有效期 **60 秒**，强绑定 `plugin_id + path + actor + role + expires_at`，过期或篡改返回 `401/403`。

### 7.3 插件动作路由权限白名单与超时声明（`action_routes`）

为支持面向普通成员可见的插件前端（`member-view`，如 `sidebar_nav[].permission: user` + `ui:esm`）安全调用只读/成员级动作，以及允许长耗时动作声明自定义超时上限，宿主在 `manifest.yaml` 中提供 `action_routes` 路由规则，并通过 `HostFeatures` 分别宣告能力标识 `plugin.action_min_role.v1`（Go SDK 常量 `pluginsdk.HostFeatureActionMinRole`）与 `plugin.action_timeout.v1`（Go SDK 常量 `pluginsdk.HostFeatureActionTimeout`）：

```yaml
action_routes:
  - prefix: /status
    min_role: user
  - prefix: /items
    min_role: user
  - prefix: /items/delete
    min_role: admin
  - prefix: /cleanup_history
    timeout_seconds: 600          # 省略 min_role 时默认仍为 admin；上限 600s（10 分钟）
```

- **Fail-Closed 默认安全语义**：旧插件未声明 `action_routes`、路径未命中任何规则、或插件不存在 / 未启用 / 未运行时，宿主一律 Fail-Closed 要求 `admin`（普通成员返回 `403`，未登录返回 `401`）；仅声明 `timeout_seconds` 而省略 `min_role` 的规则，其 `min_role` 依然默认归一为 `admin`，绝不放宽为 `user`。
- **路径、权限与超时严格校验**：
  - `min_role` 仅允许空（默认 `admin`）、`admin` 或 `user`，其它值拒绝加载；
  - `timeout_seconds` 为可选整数：`0`（或省略）表示沿用宿主默认/内置兜底超时规则，显式值仅允许 `1..600`（上限 `pluginsdk.MaxActionRouteTimeoutSeconds = 600`，与宿主 `LongActionTimeout = 10m` 一致），负数或超过 `600` 一律拒绝加载；
  - `prefix` 必须以 `/` 开头，拒绝空路径、控制字符、反斜杠、`?`/`#`、`.`/`..` 及百分号编码穿越（`%2e`/`%2f`/`%5c` 等）；
  - **保留路径限制**：禁止以根路径 `/` 声明 `min_role: user` 或 `timeout_seconds > 0`（防止误放开全部管理动作或全局拉长超时），并禁止任何规则指向内部保留前缀 `/_internal` 或 `/_proxy`。
- **段边界与最长前缀裁决**：
  - 匹配严格遵循路径段边界（例如 `/status` 仅匹配 `/status` 与 `/status/detail`，绝不误匹配 `/status-admin`；`/cleanup` 仅匹配 `/cleanup` 与 `/cleanup/...`，绝不误匹配 `/cleanup-other`）；
  - **权限裁决**：多条规则同时命中时按规范化前缀**最长优先**（如 `/items` 为 `user`、`/items/delete` 为 `admin`，则 `/items/delete` 仍要求 `admin`）；同等前缀长度冲突时取更严角色 `admin`；
  - **超时裁决**：优先匹配 `timeout_seconds > 0` 的具名规则（最长前缀优先；同长度冲突取更保守较小值；运行时施加 `<= LongActionTimeout` 二次上限钳制）；仅声明 `min_role` 而 `timeout_seconds == 0` 的规则**不会**遮蔽父前缀声明的 `timeout_seconds` 或宿主内置长动作兜底；未命中任何显式 `timeout_seconds > 0` 规则时回退宿主内置兜底白名单（`/run`、`/dry-run`、`/workflow/*`、`/scan`、`/sync`、`/backfill`、`/refresh`、`/execute`、`/test`、`/cleanup`、`/cleanup_history` 及其段边界子路径走 `10m`，其余走 `60s`）。
- **认证与入站头清洗 / 权威身份注入**：
  - 命中 `min_role: user` 的动作路径允许已认证普通成员、管理员及合法 `API_TOKEN` 访问（与透明代理 `min_role: user` 对齐），未登录返回 `401`；
  - 宿主在转发至插件 UDS `/action/{path...}` 前**强制剥离**客户端入站 `Authorization`、`Cookie`、`Proxy-Authorization`、`X-Plugin-Token` 与全部伪造 `X-MP-*` 请求头，并由宿主基于真实鉴权结果重新注入：
    - `X-MP-Actor`：当前操作用户名（Go SDK 映射到 `ActionRequest.Actor`）
    - `X-MP-Role`：`admin` 或 `user`（Go SDK 映射到 `ActionRequest.Role`）
    - `X-MP-Is-Superuser`：`true` 或 `false`（Go SDK 映射到 `ActionRequest.IsSuperuser`）
    - `X-MP-Trace-ID`：链路追踪 ID（Go SDK 映射到 `ActionRequest.TraceID`）
  - 插件后端在 `HandleAction` 中可直接依据 `req.Role` / `req.Actor` / `req.IsSuperuser` 区分普通成员与管理员，杜绝客户端提权伪造。

### 7.4 公开 Webhook 回调路由（`http_proxy.public_routes`，Opt-In 默认关闭）

面向需要接收外部系统异步通知回连（如第三方论坛通知、外部 Webhook 回调等无法持有 MoviePilot 登录会话）的社区插件，宿主提供 **opt-in（默认关闭）** 的公开回调路由能力，通过 `InitRequest.HostFeatures` 与 `GET /host/v1/capabilities` 宣告能力位 `plugin.public_routes.v1`（Go SDK 常量 `pluginsdk.HostFeaturePublicRoutes`）及公开路径前缀 `public_route_prefix: "/api/v1/plugin/public/"`（`pluginsdk.PublicRoutePathPrefix`）。

#### 1. Manifest 契约与默认关闭门控

```yaml
permissions:
  - public:route                  # 独立高危权限，安装或升级时须经管理员显式勾选授权（绝不默认授予）

http_proxy:
  # 可独立于 http_proxy.enabled 声明，无需为公开回调而被迫开放受保护代理命名空间
  public_routes:
    - path: /webhook              # 精确静态相对路径（1~6 段，仅允许 [A-Za-z0-9._-]）
      methods: [POST]             # 可选，默认 ["POST"]；白名单仅允许 POST / GET / HEAD
      max_body_bytes: 65536       # 可选，默认 65536 (64 KiB)，宿主硬上限 1048576 (1 MiB)
      rate_limit:                 # 可选，不可关闭；按「插件 + 路由 + 客户端 IP」维度强制执行
        requests_per_minute: 120  # 默认 60，宿主硬上限 300
        burst: 20                 # 默认 10，宿主硬上限 60
      allowed_headers:            # 可选，最多 16 项：允许透传的自定义鉴权/签名头白名单
        - X-Webhook-Token
        - X-Signature
```

- **默认关闭与多重 Fail-Closed 守卫**：
  - 既有插件未声明 `public_routes` 时 100% 向后兼容且不开放任何公开入口；
  - 仅当插件**同时满足**「已安装且未卸载 + `manifest.permissions` 声明 `public:route` + 管理员在 `PluginGrants:<id>` 显式授予 `public:route` + 插件已启用 + 进程运行就绪 + 精确命中已声明 `path` 与 `methods`」时宿主才放行转发；任一条件不满足即按 `403`/`404`/`405`/`503` Fail-Closed 拦截，绝不降级放行至管理员或登录用户路由；管理员随时撤销 `public:route` 权限立即生效。
- **路径与字段严格校验**：
  - `path` 必须以 `/` 开头、非根路径 `/`、无尾斜杠 `/`、无重复斜杠 `//`、无控制字符/空白/百分号编码/`..`/通配符（`*`/`?`/`{}`/`:`），且禁止与宿主保留或管理首段混淆（`_internal`、`_proxy`、`_public`、`action`、`assets`、`assets-signed`、`proxy`、`proxy-sign`、`public`、`admin`、`config`、`grants`、`install`、`rollback`、`start`、`stop`、`reset`、`reload`）；单插件最多 16 条公开路由，禁止重复路径；
  - `methods` 严格白名单（仅 `POST` / `GET` / `HEAD`），精确匹配，不隐式放宽；
  - `max_body_bytes` 与 `rate_limit` 超出宿主硬上限或为负数时 Manifest 校验直接拒绝加载，且不允许关闭限流。

#### 2. 公开 URL 约定与运行时探测

- 外部公开回调路径格式：`https://<MoviePilot 公网地址>/api/v1/plugin/public/{plugin_id}{route.path}`（可由 `manifest.PublicRouteURLPath(routePath)` 或拼接 `capabilities.public_route_prefix + pluginID + routePath` 生成）。
- 插件可在启动后调用 `GET /host/v1/capabilities` 检查 `caps.HasFeature(pluginsdk.HostFeaturePublicRoutes)` 与 `caps.HasGrantedPermission(pluginsdk.PermPublicRoute)`，若宿主不支持或管理员尚未授权则自动降级提示。

#### 3. Header 白名单隔离、宿主边缘护栏与 UDS 转发

- **UDS 隔离路径**：宿主将校验通过的请求转发至插件 UDS `POST/GET/HEAD /_public{route.path}`（完整保留并转发查询参数如 `?instance=...`），与 `/_proxy/*` 和 `/action/*` 彻底路径隔离；Go SDK 插件只需实现可选接口 `pluginsdk.PublicRoutePlugin`（`ServePublicHTTP(w http.ResponseWriter, r *http.Request)`）即可接收剥离 `/_public` 前缀后的请求。
- **严格白名单入站头重建**：
  - 宿主转发前**彻底清空**客户端原始请求头，严禁透传 `Authorization`、`Cookie`、`Set-Cookie`、`Proxy-Authorization`、`X-Api-Key`、`X-Auth-*`、`X-User-*`、`X-Plugin-*`、`X-MP-*`、`Host`、`X-Forwarded-*`、`X-Real-IP`、`Proxy-*`、`Sec-*` 及逐跳头（Manifest `allowed_headers` 若试图声明上述任一敏感或内部头将在校验阶段直接拒绝）；
  - 仅透传必要基础头（`Content-Type`、`Content-Length`、`User-Agent`、`Accept`、`X-Request-Id`）以及该路由 `allowed_headers` 显式允许的自定义鉴权/签名头；
  - 宿主强制覆盖写入内部令牌与来源元信息头：`X-Plugin-Token`、`X-MP-Plugin-Token`、`X-MP-Public-Route: true`、`X-MP-Client-IP`（经 `TRUSTED_PROXIES` 可信代理剥离解析的真实来源 IP）、`X-MP-Plugin-ID` 与 `X-MP-Trace-ID`；SDK 提供 `pluginsdk.IsPublicRouteRequest(r)` 与 `pluginsdk.PublicRouteClientIP(r)` 辅助读取。
- **宿主边缘防滥用与响应加固**：
  - 请求体大小由 `Content-Length` 预检 + `http.MaxBytesReader` 双重强制限制，超限直接返回 `413 Request Entity Too Large` 且绝不向 UDS 注入超长负载；
  - 宿主边缘令牌桶限流器按「插件 + 路由 + 客户端 IP」并发安全执行（自动清理过期桶防止内存泄漏），超限直接返回 `429 Too Many Requests` 与 `Retry-After` 秒数头；
  - 单次转发强制 15s 超时（超时返回 `504`）；响应头剥离 `Set-Cookie` 与内部令牌头，并附加 `X-Content-Type-Options: nosniff`、`Content-Security-Policy: sandbox`（`text/html` 转附件下载），同时如实透传插件返回的 `2xx`/`400`/`401`/`403`/`429` 等业务鉴权结果；
  - 宿主仅记录精简脱敏审计日志（`plugin_id`、规范化 `route`、`method`、`client_ip`、`status`、`duration_ms`、`outcome`），严禁记录任何鉴权 Header、查询参数或请求体内容。

#### 4. 插件侧安全建议

- 公开路由暴露在公网边缘，插件在 `ServePublicHTTP` 中**必须**独立完成强鉴权：推荐使用 HMAC-SHA256 签名或高熵随机令牌，并使用 `crypto/subtle.ConstantTimeCompare` 常时间比对；
- 对携带时间戳与事件 ID 的回调，建议在插件私有 KV 中做时间窗防重放与事件 ID 幂等去重；
- 鉴权失败返回 `401 Unauthorized` 或 `403 Forbidden`，切勿在错误响应中回显预期密钥、内部路径或堆栈信息。

---

## 8. 前端自定义 UI 两种挂载方式

主站自动为插件静态资产附加版本参数 `?v=<version>-<sha8>` 防 HTTP 缓存命中旧版；`resolvePluginEsmUrl` 严格拒绝 `http://`/`https://` 远程脚本，仅允许 `/api/v1/plugin/assets/<id>/...`。

### 8.1 `official` / `verified`：同源 Shadow DOM（`mount(container, ctx)`）

ESM 模块需导出 `mount(container: HTMLElement, ctx: PluginMountContext): void | (() => void)`（或返回带 `unmount()` 的句柄）：

```ts
export interface PluginMountContext {
  pluginId: string
  trustLevel: 'official' | 'verified' | 'community'
  proxyBaseUrl: string           // 如 "/api/v1/plugin/proxy/HyruleSubtitleStarter"
  portalRoot: HTMLElement        // ShadowRoot 内部的弹层挂载容器（供 Vue <Teleport> / React Portal）
  theme: 'dark' | 'light'
  onThemeChange: (cb: (theme: 'dark' | 'light') => void) => () => void
  fetch: (subPath: string, init?: RequestInit) => Promise<Response> // 仅限 proxyBaseUrl 前缀内
  callAction: <T = unknown>(actionPath: string, init?: { method?: string; body?: unknown; query?: Record<string, string | number | boolean | undefined> }) => Promise<T> // 仅限本插件 /api/v1/plugin/<id>/action/*，普通成员仅可调用 manifest.action_routes 显式声明 min_role: user 的动作
  signUrl: (subPath: string) => Promise<string>                     // 返回带 ?sig= 的 60s 短链
  toast: { success(m: string): void; error(m: string): void; info(m: string): void }
  navigate: (to: string) => void
}
```

> **Shadow DOM 已知限制（插件前端必读）**：
> 1. **`@font-face`**：浏览器规范不允许在 ShadowRoot 内声明有效全局 `@font-face`，自定义字体必须依赖宿主声明或系统字体栈。
> 2. **Tailwind CSS v4 / CSS 变量**：将样式中的 `:root` 替换或映射为 `:host`，否则变量无法命中 ShadowRoot 内部元素。
> 3. **弹窗 / Dropdown / Tooltip 传送门**：Vue `<Teleport :to="ctx.portalRoot">` 或 React `createPortal(node, ctx.portalRoot)` 必须显式指定 `ctx.portalRoot`；若默认传送到 `document.body`，将会丢失 ShadowRoot 内的样式。

### 8.2 `community`：隔离 `sandbox` iframe + `postMessage` 桥

宿主渲染：

```html
<iframe
  sandbox="allow-scripts allow-forms"
  src="/api/v1/plugin/assets/<id>/ui/index.html?v=<version>-<sha8>"
/>
```

- **不含 `allow-same-origin`**：iframe 处于独立 opaque origin，无法访问主站 `localStorage`、Cookie 或父页面 DOM，亦不会跨文档继承宿主 `<html>` 上的 CSS 自定义属性。
- **同插件静态子资源自动签名通行**：宿主在加载 `.html` 入口时透明签发插件作用域短时资产令牌，重定向至 `/api/v1/plugin/assets-signed/{token}/{id}/...` 并附带 `Access-Control-Allow-Origin: *` 与 `Cross-Origin-Resource-Policy: cross-origin`（不含 `Access-Control-Allow-Credentials`）。HTML 内相对引用的 `./assets/*.mjs`、`./style.css`、字体与图片均自动继承 `{token}`，无需修改构建产物源码。
- **官方 Bridge 客户端 SDK 与设计令牌自动同步**：宿主在 `/api/v1/plugin/bridge.js` 提供零构建依赖的客户端脚本（同源源码与 TS 类型定义见 `docs/plugin-sdk/bridge.js` 与 `docs/plugin-sdk/bridge.d.ts`）。引入后会自动发送 `ready`、挂载 `ResizeObserver` 持续上报 `resize`（消除加载超时遮罩），并暴露 `window.mpPluginBridge`（`fetch` / `callAction` / `signUrl` / `toast` / `navigate` / `getTheme` / `getTokens` / `openLogModal` / `pickDirectory` / `onThemeChange`）。
  - 宿主在握手初始化与每次明暗主题/强调色切换时，会自动通过 `postMessage` 将主站 `web/src/design-system/tokens.css` 当前生效的全部 CSS 自定义属性（`--bg-*`、`--fg-*`、`--border-*`、`--accent-*`、`--status-*`、`--tone-*` 等）推送至沙箱 iframe。
  - 客户端 `bridge.js` 对变量名（仅限 `--[a-z0-9-]+`）与样式值执行严格白名单校验后，直接通过 `document.documentElement.style.setProperty(...)` 写入根节点并同步更新 `document.documentElement.dataset.theme` 与 `document.documentElement.style.colorScheme`（严禁注入 `<style>` HTML 或放宽 `sandbox`），社区插件**零改动**即可直接使用 `var(--bg-surface)`、`var(--fg-primary)`、`var(--border-hairline)` 等主站语义令牌；Canvas/图表类插件亦可调用 `bridge.getTokens()` 同步获取当前生效令牌的浅拷贝。
  - **面板可用高度**：宿主通过同一通道下发 `--mp-panel-available-height`（像素值），表示从 iframe 顶部到页面内容区底部的剩余高度，随窗口和布局变化更新。需要铺满内容区的插件可在内容根节点使用 `min-block-size: var(--mp-panel-available-height, 0px)`，允许详情按内容继续展开。若需从长详情缩回列表，使用 `ResizeObserver` 观察内容根节点并通过 `bridge.reportHeight` 上报实测高度，避免把 iframe 自身高度作为内容下限。
  - **兼容旧版宿主建议**：若插件需向下兼容尚未下发 `tokens` 或未暴露 `getTheme` / `getTokens` 的旧版宿主，建议对方法做特性探测（`typeof bridge?.getTheme === 'function'`、`typeof bridge?.getTokens === 'function'`）并为异步调用附加 `.catch(...)` 兜底，同时在插件 CSS 中保留基础回退色值（如 `color: var(--fg-primary, #181a22)`）。
- **`postMessage` 协议（Bridge v2）**：双向 `mp-plugin-bridge` **v2**（`version: 2`）通道，强制绑定 per-document `nonce`、单调文档代际与 `MessageChannel` 专属端口物理隔离：
  - **文档握手凭据与专属端口**：宿主在渲染受信任沙箱 iframe 时通过 URL fragment `#mp_bridge_nonce=<nonce>` 下发不可预测的 128-bit 随机凭据（不经 HTTP 发送、不进入 Referer、302 跳转自动保留，跨文档导航至外部页面后失效）。官方 `/api/v1/plugin/bridge.js` 会自动探测 `#mp_bridge_nonce`：检测到非空 `nonce` 时进入 **Bridge v2 模式**，在首次 `ready` 握手时发送 `version: 2` + `nonce` 并通过 `MessageChannel` 将 `port2` 转移给宿主；此后全部 `request`/`response`/`theme`/`refresh`/`resize`/`unload` 均经由该文档专属 `MessagePort` 物理隔离通信，宿主**绝不在出站消息中回传入站认证 `nonce`**。
  - **导航/卸载自动吊销与宿主演示诊断**：宿主仅接受 `version: 2` 且 `nonce` 常量时间比对通过的消息（绝不降级接受无 `nonce` 的 v1 请求）。一旦收到 `version: 1`、缺失/无效 `nonce`、或 `iframe` 加载完成但超过握手超时未收到有效 v2 `ready`，宿主会输出限频控制台告警（绝不打印 `nonce` 原值）并在插件界面展示非阻塞中文诊断横幅；当文档触发二次 `load`（非授权导航）或 `pagehide`/`unload` 时，宿主立即递增代际、关闭专属端口并永久作废旧会话、丢弃在途 pending 响应，同时在宿主 UI 展示安全断开告警并提供「重新加载」恢复入口。
  - iframe -> 宿主请求：`{ channel: 'mp-plugin-bridge', version: 2, type: 'request', id, nonce, method: 'fetch' | 'callAction' | 'signUrl' | 'toast' | 'navigate' | 'getTheme' | 'getTokens' | 'openLogModal' | 'pickDirectory', payload }`（其中 `callAction` 严格限定至本插件 `/api/v1/plugin/<id>/action/*`，member-view 普通成员场景遵循 `manifest.action_routes` `min_role: user` 白名单；`pickDirectory` 仅允许 `scope: 'configured_roots'` 且需插件获授 `storage:read`）
  - 宿主 -> iframe 响应：`{ channel: 'mp-plugin-bridge', version: 2, type: 'response', id, ok: true, data }` 或 `{ ..., ok: false, error }`（不含 `nonce`）
  - iframe -> 宿主就绪/高度/卸载：`{ channel: 'mp-plugin-bridge', version: 2, type: 'ready', nonce }`（附带转移 `MessagePort`）、`{ channel: 'mp-plugin-bridge', version: 2, type: 'resize', height, nonce }`、`{ channel: 'mp-plugin-bridge', version: 2, type: 'unload', nonce }`
  - 宿主 -> iframe 主题与设计令牌推送：`{ channel: 'mp-plugin-bridge', version: 2, type: 'theme', theme: 'dark' | 'light', colorScheme: 'dark' | 'light', tokens: Record<string, string> }`（不含 `nonce`）
  - 文件上传：`fetch` payload 支持 `headers: { 'Content-Type': 'multipart/form-data; boundary=...' }` + `body: '<base64>'` + `bodyEncoding: 'base64'`，由宿主还原二进制 `ArrayBuffer` 代发至 `/api/v1/plugin/proxy/<id>/...`，返回 `{ status, statusText, ok, headers, body, bodyEncoding: 'text' | 'base64' }`。
  - **受限白名单目录选择器（`pickDirectory`，能力位 `ui.directory_picker.v1`）**：
    - 宿主在 Bridge v2 下向社区插件暴露宿主渲染的只读目录选择器（复用 `StoragePathPickerDialog`，无新建/删除目录能力，零 JWT 或管理员 API 暴露给 iframe），并通过 `InitRequest.HostFeatures` 与 `GET /host/v1/capabilities` 宣告 `ui.directory_picker.v1`（Go SDK 常量 `pluginsdk.HostFeatureUIDirectoryPicker`）。
    - **权限与作用域硬边界**：调用方插件必须在 `manifest.yaml` 声明并获用户授予 `storage:read` 权限，否则宿主直接拒绝报错且不弹窗、不列目录；`scope` **仅支持 `"configured_roots"`**（默认值为 `"configured_roots"`），传入 `"host_local"` 或其他未支持作用域时宿主直接拒绝报错。本地目录白名单与 `GET /host/v1/storage/list` 完全一致（宿主已启用 `Directories` 本地根 + 已启用下载器本地保存根，自动拒绝 `/`、敏感系统/配置/数据库/插件目录、符号链接逃逸与白名单外路径）；云盘存储（`u115` / `u139` / `guangya`）同样严格受限于对应已配置云盘根白名单。
    - **请求契约**：`bridge.pickDirectory({ storage: 'local', initialPath: '/', scope: 'configured_roots', title: 'Select directory' })`（或直接发 `{ method: 'pickDirectory', payload: { storage, initialPath, scope, title } }`）。
    - **响应契约**：
      - 用户确认选择并经宿主后端白名单裁决与脱敏审计日志（`plugin_id` / `storage` / `path` / `scope`）记录通过后返回：`{ cancelled: false, storage: 'local', path: '/media/movies' }`；
      - 用户取消、关闭弹窗或按 ESC 返回：`{ cancelled: true }`。
    - **老宿主优雅降级**：插件可通过后端 `InitRequest.HasHostFeature(pluginsdk.HostFeatureUIDirectoryPicker)` / `GET /host/v1/capabilities` 探测，或在前端调用 `pickDirectory` 捕获“不支持的插件桥方法”错误后，自动降级回基于 `/host/v1/directories` + `/host/v1/storage/list` 的插件侧只读白名单目录选择器，无需抬高 `min_core_version`。

#### 8.2.1 Breaking Change 与迁移指南（Bridge v1 → v2）

> **Breaking Change**：MoviePilot-Neo-Go `v1.0.16` 宿主使用 **Bridge v1**（无 `#mp_bridge_nonce`、忽略 `event.ports`、经 `window.postMessage` 回复 `version: 1`）。自下一正式版（`v1.0.17`）起，宿主强制启用 **Bridge v2**，**绝不降级接受无 `nonce` 的 v1 请求**；未升级的旧版 inline iframe 插件在新宿主上将被拒绝并在宿主界面提示协议不兼容，请按下方顺序平滑迁移。

1. **推荐零中断迁移顺序（先升插件，再升宿主）**：
   - **第一步（升级插件）**：将社区 / 混合模式插件的客户端脚本更新至新版官方 `bridge.js`（直接引用宿主 `/api/v1/plugin/bridge.js` 或随包同步新版 `docs/plugin-sdk/bridge.js`）。新版 `bridge.js` 启动时自动探测 `window.location.hash` 中的 `#mp_bridge_nonce`：
     - 在 `v1.0.16` 等旧版宿主（无 `#mp_bridge_nonce`）下，自动进入 **v1 兼容模式**：所有出站消息发送 `version: 1` 且不附带 `nonce`，**不创建也不转移 `MessagePort`**，持续经 `window.postMessage` 完成握手与全部收发；
     - 在 `v1.0.17+` 新宿主（带非空 `#mp_bridge_nonce`）下，自动启用 **v2 模式**：发送 `version: 2` + `nonce` 并在 `ready` 时经 `MessageChannel` 转移 `port2` 进入专属端口物理隔离。
   - **第二步（升级宿主）**：确认插件已完成更新后升级主程序至 `v1.0.17+`，全程零中断切换至 Bridge v2。
2. **自研 inline iframe 插件迁移要求**（未使用官方 `bridge.js`，自行编写 `postMessage` 的插件）：
   - 在文档初始化阶段解析 `window.location.hash` 中的 `#mp_bridge_nonce=<nonce>`，仅保存在闭包变量中（严禁挂载到 `window` 全局对象或打印到日志）；
   - 按是否提取到非空 `nonce` 自动协商协议：
     - **v2 模式（存在非空 `nonce`）**：所有出站消息使用 `version: 2` 并附带 `nonce`；在支持 `MessageChannel` 时创建通道并在 `ready` 中经 `parent.postMessage(..., '*', [port2])` 转移端口，后续仅经专属端口收发；
     - **v1 兼容模式（无 `nonce`）**：所有出站消息使用 `version: 1`、不附带 `nonce`、不转移 `MessagePort`，持续经 `window.postMessage` 通信；
   - 严格先发 `ready` 握手再发 `resize` / `request`，不假设宿主出站消息中包含 `nonce`；
   - 监听 `window` 的 `pagehide` 事件：v2 模式下发送 `{ channel: 'mp-plugin-bridge', version: 2, type: 'unload', nonce }` 并立即关闭 `MessagePort`。
3. **`min_core_version` 版本声明建议**：
   - 采用新版官方 `bridge.js` 或已实现 v1/v2 自动协商的插件，可同时兼容 `v1.0.16` 与 `v1.0.17+`，**无需**为 Bridge v2 抬高 `min_core_version`；
   - 若插件仅支持 Bridge v2（不提供 v1 兼容模式），沿用标准 SemVer 规则：预发布测试期（对应 `v1.0.17-dev.<sha>` / `v1.0.17-beta.<sha>` 构建）可声明 `min_core_version: "1.0.17-0"`，待正式版发布后再对齐为 `min_core_version: "1.0.17"`。

最小可用社区插件 `ui/panel.html` 示例（约 35 行，直接复用宿主自动注入的设计令牌并兼容旧版宿主）：

```html
<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <script src="/api/v1/plugin/bridge.js"></script>
  <style>
    body {
      margin: 0;
      padding: 16px;
      font-family: var(--font-sans, system-ui, sans-serif);
      background: var(--bg-surface, #181a20);
      color: var(--fg-primary, #f4f4f6);
    }
    .card {
      padding: 12px;
      border-radius: 10px;
      background: var(--bg-canvas, #121418);
      border: 1px solid var(--border-hairline, rgba(255, 255, 255, 0.085));
    }
  </style>
</head>
<body>
  <div class="card">
    <h3 style="margin:0 0 8px">社区插件沙箱面板</h3>
    <pre id="out">加载中...</pre>
    <button id="ping">测试代理请求</button>
  </div>
  <script>
    const bridge = window.mpPluginBridge
    if (typeof bridge?.getTheme === 'function') {
      bridge.getTheme().catch(() => 'dark')
    }
    bridge?.onThemeChange?.((theme) => {
      const tokens = typeof bridge.getTokens === 'function' ? bridge.getTokens() : {}
      console.debug('theme synced:', theme, tokens['--accent-primary'])
    })
    async function loadStatus() {
      const res = await bridge.fetch('/status')
      document.getElementById('out').textContent = await res.text()
    }
    document.getElementById('ping').onclick = async () => {
      await loadStatus()
      await bridge.toast.success('已刷新插件状态')
    }
    loadStatus().catch((e) => {
      document.getElementById('out').textContent = String(e)
    })
  </script>
</body>
</html>
```

### 8.3 主仪表盘组件与自定义视图注册（`ui.dashboard_widget` / `ui.dashboard_widgets`）

宿主通过 `HostFeatures` 宣告 `ui.dashboard_widgets.v1`（可通过 `InitRequest.HasHostFeature(pluginsdk.HostFeatureDashboardWidgets)` 或 `GET /host/v1/capabilities` 探测），并通过 `GET /api/v1/plugin/dashboard/widgets` 仅向管理员聚合返回**已安装、已启动且已启用**插件的仪表盘组件。

- **单/复数兼容**：同时支持单数 `ui.dashboard_widget` 与复数 `ui.dashboard_widgets`（单插件最多 8 个），后端统一归一化为有序列表，未声明该字段的旧插件 100% 向后兼容。
- **两种渲染模式**：
  1. **声明式卡片视图（`mode: json_schema`，默认）**：通过 `data_action`（严格限定当前插件自身动作路径，拒绝 `..`、编码穿越、绝对 URL、`/api/*` 与 `/_internal`/`/_proxy`）拉取插件主动返回的脱敏快照，使用防原型链污染的 `data_path`（拒绝 `__proto__`/`prototype`/`constructor`）渲染 `metric`、`status`、`kv`、`progress`、`badge`、`list`、`table` 卡片块。宿主对 `refresh_interval_sec` 强制施加下限 `>= 10s`，并在页面隐藏、卡片隐藏或插件禁用时自动暂停轮询。
  2. **自定义前端视图（`mode: esm` / `custom`）**：支持 `entry`/`esm_entry`、`esm_css`、`iframe_entry`、`export_name`/`component` 与 `mount_protocol`。受高危权限 `ui:esm` Fail-Closed 门禁与插件目录内真实文件校验（防目录穿越与 symlink 逃逸）保护：`official`/`verified` 走 Shadow DOM `mount(container, ctx)`，`community` 强制走无 `allow-same-origin` 的 `sandbox` iframe + `postMessage` 桥；宿主向 `ctx` 注入 `surface: 'dashboard'`、`widgetId`、同插件受限 `callAction(actionPath, init)` 与 `onRefresh(listener)` 刷新信号，外包独立 React `ErrorBoundary` 实现故障隔离。
- **配置开关与默认显隐语义**：
  - 声明 `enabled_config_key`（如 `"dashboard_widget"`）时，宿主读取插件持久化配置中的对应布尔键：存在时严格按其布尔值决定是否暴露；未配置时仅当 `default_enabled: true` 才暴露，否则静默不暴露（不触发轮询）。
  - 未声明 `enabled_config_key` 时，默认 `default_enabled: true` 自动纳入主仪表盘 12 列 Bento 栅格；显式 `default_enabled: false` 时归入仪表盘编辑态「添加卡片」按需开启。用户可在仪表盘自定义显隐、排序、跨宽与高度并持久化。

---

## 9. 工作流节点与 MCP 工具挂点

### 9.1 工作流节点

- `manifest.yaml` 中的 `workflow_actions` 自动注册为节点类型 `plugin.<ID>.<ActionID>`，并实时合并到 `GET /api/v1/workflow/actions`。
- **失效保护**：若画布引用了未安装、已停用、崩溃熔断或权限缺失的插件节点，正式执行与 `/api/v1/workflow/simulate` 模拟推演均返回明确错误 `插件 <ID> 未启用`（或未安装），前端画布标红提示。

### 9.2 MCP 工具

- `manifest.yaml` 中的 `mcp_tools` 自动挂载为 `plugin_<id>_<tool>`（宿主自动将非法字符规范为 `_` 并截断/校验 ≤ 64 字符，满足 `^[a-zA-Z0-9_-]{1,64}$`）。
- MCP `initialize` 返回 `capabilities.tools.listChanged = true`；每当插件启停、重载、安装或卸载时，宿主实时刷新工具表并向活跃客户端发送 `notifications/tools/list_changed`。
- **权限裁剪**：插件 MCP 工具默认 `adminOnly = true`；仅当 `read_only: true` 且管理员在授权快照中显式开放后，普通个人 MCP 令牌（`mpm_`）才可见并调用。

---

## 10. 去中心化分发（`registry.json`）与开发者 CLI

### 10.1 `registry.json` 规范

```json
{
  "schema_version": 1,
  "name": "MoviePilot Community Plugin Registry",
  "updated_at": "2026-12-11T12:00:00Z",
  "verified_publishers": [
    {
      "id": "hyrule-team",
      "name": "Hyrule Team",
      "registry_url": "https://raw.githubusercontent.com/example/mp-plugins/main/registry.json",
      "public_key": "<64-char-hex-ed25519-pub>"
    }
  ],
  "plugins": [
    {
      "id": "HyruleSubtitleStarter",
      "name": "海拉鲁字幕工坊示例",
      "version": "1.0.0",
      "api_version": 1,
      "min_core_version": "1.0.15",
      "description": "...",
      "author": "CommunityDev",
      "permissions": ["kv:read", "storage:read", "storage:write"],
      "artifacts": {
        "linux/amd64": {
          "url": "https://github.com/.../HyruleSubtitleStarter-1.0.0-linux-amd64.tar.gz",
          "sha256": "<64-hex>",
          "size": 12345678
        },
        "linux/arm64": { "url": "...", "sha256": "...", "size": 12000000 },
        "linux/arm/v7": { "url": "...", "sha256": "...", "size": 11500000 },
        "darwin/arm64": { "url": "...", "sha256": "...", "size": 12100000 }
      }
    }
  ]
}
```

- 签名文件：`registry.json.sig` 为对 `registry.json` 原始字节流的 Base64 编码 ed25519 签名。
- 拉取安全策略：宿主拉取 `registry.json` **默认直连**，仅在直连失败时回退加速代理并在 UI 标注「索引经代理获取」；安装包本身可走加速代理，下载后强制校验 `sha256` 与二进制 ELF/Mach-O 架构头。

### 10.2 开发者 CLI 工具链（`mp-plugin-pack` / `mp-neo plugin`）

推荐使用零前端/零数据库依赖的轻量独立二进制 `CGO_ENABLED=0 go build ./cmd/mp-plugin-pack`（与 `mp-neo plugin <subcmd>` 共用同一实现 `internal/pluginhost/pluginctl`）：

- `mp-plugin-pack validate [--build] <dir>`：
  1. 校验 `manifest.yaml`（`api_version`、ID、权限合法性、路径安全、MCP 工具名长度等）；
  2. 打印权限风险分级报告（高/中/低危项）；
  3. 调用 `pkg/pluginsdk/conformance` 真实拉起插件进程，验收 `/_internal/health`、init、HTTP 透明代理回显、事件投递及 `MP_PARENT_WATCH=stdin` EOF 优雅退出（未预先编译二进制时附带 `--build`）。
- `mp-plugin-pack pack <dir>`：
  - 支持交叉编译 `linux/amd64`、`linux/arm64`、`linux/arm/v7`、`darwin/arm64`，打包 `.tar.gz`（自动打入 `ui/dist/index.mjs` 与自包含样式 `ui/dist/style.css`）、计算 `sha256`、生成/更新 `registry.json`，并支持 `--sign-key <ed25519-priv-hex-or-base64-or-file>` 生成 `registry.json.sig` 及 `--verify-official-key` 签名前官方公钥一致性校验。
- `mp-plugin-pack keygen [--out-priv <file>] [--out-pub <file>]`：
  - 生成用于去中心化插件源签名的 Ed25519 密钥对。
- `mp-plugin-pack verify-key --sign-key <key>`：
  - 校验 Ed25519 私钥派生公钥是否命中宿主内置官方信任公钥集合，避免发布流水线出现密钥漂移。
- `mp-plugin-pack dev <dir>`：
  - 开发热重启模式：监听源码与 `manifest.yaml` 变更，自动重新编译并触发本地运行中宿主热重载（或本地拉起验证）。
- Reusable GitHub Action：仓库 `.github/workflows/plugin-pack.yml` 封装轻量 `mp-plugin-pack`，第三方仓库可通过 `uses:` 直接构建多架构压缩包与已签名 `registry.json` 并上传为 Workflow Artifacts（再交由各自 Release 步骤发布）。
- 离线验签缓存：宿主拉取官方插件源验签通过后会原子持久化缓存至 `<CONFIG_DIR>/plugin_registry_cache/official.cache.json`；当远端不可达时优先回退最新本地已验签缓存，再回退二进制内嵌兜底快照。
- 第三方 `go test` 集成：在插件测试中引入 `github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk/conformance` 即可在 CI 自动运行官方一致性测试套件。
- 独立子模块发布说明：`pkg/pluginsdk` 为独立 Go 子模块（`github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk`），对外正式发布时需在公开主仓库打 `pkg/pluginsdk/v1.x.y` 前缀 Tag，第三方插件即可在 `go.mod` 中直接 `require github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk v1.x.y`。

---

## 11. 常见错误码与排障速查

| HTTP 状态码 | 场景 | 排查要点 |
|---|---|---|
| `401 Unauthorized` | 缺少或无效 `X-Plugin-Token` / `?sig=` 过期 | 检查插件是否正确透传 `MP_HOST_TOKEN`，或前端签名短链是否超过 60s |
| `403 Forbidden` | 权限未声明、未授权（待授权）、路径越界或扩展名不在白名单 | 检查 `manifest.yaml` `permissions` 与管理员授权快照 `PluginGrants:<id>`；确认目标路径在已配置媒体库根内 |
| `413 Payload Too Large` | 代理请求体超 `http_proxy.max_body_mb` 或 `storage/write` 超 20 MB | 调整 `http_proxy.max_body_mb`（上限 256）或拆分文件 |
| `429 Too Many Requests` | 超过插件 `http_proxy.max_concurrency` 或 115 写入限速保护 | 降低前端并发或等待退避重试 |
| `502 Bad Gateway` | 插件未运行、熔断（`circuit_open`）或 UDS 通信失败 | 查看 `plugin:<id>` 日志板块，确认未触发内存超限或连续崩溃熔断 |
| `504 Gateway Timeout` | 插件动作超默认 60s（或声明式 `timeout_seconds` / 长动作 10m 上限）、跨插件 RPC 超 30s、事件投递超 2s 或同步 Hook 超 800ms | 对合法长耗时动作在 `manifest.action_routes` 声明 `timeout_seconds`（上限 600s），超长任务请改用定时任务或异步处理 |
