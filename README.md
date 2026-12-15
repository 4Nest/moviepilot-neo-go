<div align="center">
  <img src="web/public/icons/logo.png" width="108" height="108" alt="MoviePilot-Neo-Go" />
  <h1>MoviePilot-Neo-Go</h1>
  <p>
    单静态 Go + React 19 自托管媒体自动化引擎
  </p>
  <p>
    <a href="https://github.com/4Nest/moviepilot-neo-go/releases"><img src="https://img.shields.io/github/v/release/4Nest/moviepilot-neo-go?style=flat-square&color=6C5AE0" alt="Release" /></a>
    <a href="https://github.com/4Nest/moviepilot-neo-go/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/4Nest/moviepilot-neo-go/ci.yml?branch=main&style=flat-square&label=CI" alt="CI" /></a>
    <a href="https://hub.docker.com/r/4nest/moviepilot-neo-go"><img src="https://img.shields.io/badge/Docker%20Hub-4nest%2Fmoviepilot--neo--go-2B3137?style=flat-square" alt="Docker Hub" /></a>
    <a href="https://github.com/4Nest/moviepilot-neo-go/pkgs/container/moviepilot-neo-go"><img src="https://img.shields.io/badge/GHCR-amd64%20%7C%20arm64-2B3137?style=flat-square" alt="GHCR" /></a>
    <a href="https://t.me/MoviePilot_NEO"><img src="https://img.shields.io/badge/Telegram-%40MoviePilot__NEO-2B3137?style=flat-square" alt="Telegram Channel" /></a>
    <img src="https://img.shields.io/badge/License-GPL--3.0-2B3137?style=flat-square" alt="GPL-3.0" />
  </p>
  <p>
    <a href="#快速部署">快速部署</a> &nbsp;·&nbsp;
    <a href="#ai-迁移教程">AI 迁移教程</a> &nbsp;·&nbsp;
    <a href="#核心能力">核心能力</a> &nbsp;·&nbsp;
    <a href="#环境变量">环境变量</a> &nbsp;·&nbsp;
    <a href="#文档与-wiki">文档与 Wiki</a> &nbsp;·&nbsp;
    <a href="#本地开发">本地开发</a>
  </p>
</div>

---

**MoviePilot-Neo-Go** 是面向个人与自托管影音库的媒体自动化管理与 302 直链播放系统。项目采用 **Go 1.27（`CGO_ENABLED=0` 单静态二进制）** 与 **React 19 + Vite 6 + Tailwind v4** 构建，零 Python 运行时依赖，启动秒级就绪，支持 SQLite（WAL）与 PostgreSQL 17 双数据库后端，将找片、订阅洗版、下载整理、多云 STRM 入库与极速 302 播放收口于同一工作台。

<br />

## 核心能力

| 模块 | 能力说明 |
| --- | --- |
| **轻量单二进制** | 五层单向依赖架构，内嵌 React 19 SPA，提供 `linux/amd64` 与 `linux/arm64` 多架构容器镜像；支持内置 SQLite（WAL）或外部 PostgreSQL 17 |
| **识别、订阅与洗版** | 自研 NeoLex 词法解析与四层元数据聚合（TMDB / 豆瓣 / Bangumi / AniList）；支持 `category.yaml` 二级分类、多版本订阅隔离、媒体库核验防重与洗版自动替旧 |
| **多云原生存取** | **115 网盘（`u115`）**：OpenAPI + Cookie 双通道切换、CloudGuard 分级风控冷却、秒传/断点分片上传、`/TempStream` 多端并发播放独立直链<br />**中国移动云盘（`u139`）**：新版/旧版个人云兼容、SHA256 秒传与分片上传、15 天令牌自动续期、回收站安全删除 |
| **STRM 与 302 播放** | 清爽可读路径 `/redirect/p/...` 与 `/redirect/s/u139/f/...`（HMAC-SHA256 验签）、入库 5ms MediaInfo 预探测、Neo-Warp Emby/Jellyfin 302 反代与两级预热、Emby/Jellyfin/Plex 精准局部刷新与同步删除 |
| **插件生态与 MCP** | 独立子进程 + Unix Socket 隔离，细粒度权限审批与沙箱 UI；内置 `RankSubscribe`、`SeedCleaner`、`EmbyUserManager` 三款官方插件，并提供 `/api/v1/mcp` 个人密钥 MCP 服务 |
| **安全与隐私护栏** | JWT + Passkey（WebAuthn）+ TOTP 二步验证、Webhook Fail-Closed 鉴权、本地敏感目录防误删、全链路 SSRF/SVG XSS/IDOR/CORS 护栏，以及全站一键隐私模糊 |

<br />

## 快速部署

### Docker Compose（推荐）

下载仓库根目录的 [`docker-compose.yml`](docker-compose.yml)，替换其中的挂载路径、`SECRET_KEY` 与 `API_TOKEN` 后启动：

```bash
mkdir -p moviepilot-neo-go && cd moviepilot-neo-go
curl -fsSLO https://raw.githubusercontent.com/4Nest/moviepilot-neo-go/main/docker-compose.yml
# 按需编辑 docker-compose.yml 中的挂载目录与密钥
docker compose up -d
```

### Docker CLI

```bash
docker run -d \
  --name moviepilot-neo \
  --restart unless-stopped \
  -p 3000:3000 \
  -p 8091:8091 \
  -v /path/to/config:/config \
  -v /path/to/downloads:/downloads \
  -v /path/to/media:/media \
  -e TZ=Asia/Shanghai \
  -e PUID=1000 \
  -e PGID=1000 \
  -e SECRET_KEY="replace-with-a-long-random-secret-key" \
  -e API_TOKEN="replace-with-a-random-api-token" \
  ghcr.io/4nest/moviepilot-neo-go:latest
```

> 双镜像源同步构建（`linux/amd64` / `linux/arm64`）：`ghcr.io/4nest/moviepilot-neo-go:latest` 与 Docker Hub `4nest/moviepilot-neo-go:latest` 完全一致，可按网络环境任选其一；版本发布公告同步推送至 Telegram 频道 [`@MoviePilot_NEO`](https://t.me/MoviePilot_NEO)。

启动后访问 `http://<server-ip>:3000`：
- 默认超级管理员为 `admin`。
- 未设置 `SUPERUSER_PASSWORD` 时，首次启动将生成随机强密码并写入 `/config/.initial_admin_password`（同时打印于首启日志）。

<br />

## AI 迁移教程

如果你当前正在使用 **MoviePilot v2** 或 **旧版 Python MoviePilot-Neo**，可直接将下方的迁移 Prompt 发给任意具备终端或文件读写能力的 AI 助手（如 Claude Code、Codex、Cursor、Antigravity 等），由 AI 自动完成备份、字段清洗、编排转换、启动验收与回滚预案准备。

> 架构兼容性说明：MoviePilot-Neo-Go 原生兼容存量 21 张核心业务表（SQLite `user.db` 与 PostgreSQL 17 均不破坏原列定义），首次启动会以**只读方式**吸收旧 `app.env` 中的有效业务配置进数据库 `systemconfig`（不改写原 `app.env`），支持随时无损回滚。

| 迁移项 | 处理要点 |
| --- | --- |
| **容器镜像** | 切换为 `ghcr.io/4nest/moviepilot-neo-go:latest` 或 `4nest/moviepilot-neo-go:latest` |
| **端口收敛** | 单二进制内嵌前端，统一使用 `PORT`（默认 `3000`，同时兼容 `MP_NEO_PORT` / `NGINX_PORT`），避免与旧版内部后端端口 `3001` 冲突；按需暴露 Neo-Warp 302 端口（默认 `8091`） |
| **关键密钥** | 保留原 `SECRET_KEY`（与 `RESOURCE_SECRET_KEY`，确保 JWT 登录态与既有 `.strm` `/redirect` HMAC 签名不失效）与 `API_TOKEN`（Webhook 默认 Fail-Closed，留空返回 `401`） |
| **废弃字段清理** | 移除 `LD_PRELOAD`、`MOVIEPILOT_AUTO_UPDATE`、`AUTO_UPDATE_RESOURCE`、`PIP_PROXY`、`PLUGIN_MARKET`/`MIRROR`、`RUST_ACCEL*`、`BIG_MEMORY_MODE`、`CACHE_BACKEND_*`、`DOH_*`、`CLOAKBROWSER_*`、`PLEX_PROXY_*`、`AI_AGENT_*`、`LLM_*` 等 Python 历史变量 |
| **挂载与插件** | 保留 `/config`、下载目录与媒体库挂载，移除旧版 Python 代码/插件源码绑定；旧 `.py` 插件不再生效，镜像内置 `RankSubscribe` / `SeedCleaner` / `EmbyUserManager` 三款官方 Go 插件 |

**使用步骤**：
1. 展开下方折叠区，复制完整 Prompt；
2. 将 Prompt 粘贴给你的 AI 助手（若是纯聊天式 AI，把现有 `docker-compose.yml` 或 `docker inspect` 脱敏输出一并贴给它）；
3. 先核对 AI 输出的**盘点与字段变更对照表**，确认无误后再放行执行切换。

<details>
<summary>点击展开并复制完整 AI 迁移 Prompt</summary>

```markdown
你是一名严谨的自托管运维与容器迁移工程师。请帮我将现有的 MoviePilot（v2 或旧 Python 版）安全、无损迁移到全新单静态 Go 重写版 **MoviePilot-Neo-Go**（仓库：https://github.com/4Nest/moviepilot-neo-go）。

## 一、必须遵守的安全与备份铁律
1. **先只读盘点，后经我确认再动手**：第一步只收集现有容器配置、挂载路径、数据库类型、环境变量和端口，输出清晰的「迁移方案与字段变更表」，在我回复确认前不要停止或重建生产容器。
2. **强制先备份再切换**：执行切换前必须完整备份：
   - 原 `docker-compose.yml`（或 `docker inspect` 导出配置）；
   - 原 `/config` 配置目录（尤其是 `user.db`、`app.env`、`category.yaml`）；
   - 若使用外部 PostgreSQL，必须先执行 `pg_dump` 导出完整逻辑备份。
3. **零破坏与零泄密**：严禁修改或删除任何下载目录与媒体库文件；严禁在输出中打印明文密码、Cookie、`SECRET_KEY`、`API_TOKEN`、数据库密码或云盘凭据（一律脱敏展示）。
4. **保留一键回滚能力**：旧容器先 stop（或重命名为 `-legacy-backup`）而非直接删除，确保 1 分钟内可切回。

## 二、MoviePilot-Neo-Go 迁移字段与兼容性规范
请严格按照以下规范转换我的容器编排（Docker Compose / Docker CLI）与环境变量：

### 1. 镜像与运行架构
- **目标镜像**（`linux/amd64` / `linux/arm64` 双架构，二选一）：
  - GHCR：`ghcr.io/4nest/moviepilot-neo-go:latest`
  - Docker Hub：`4nest/moviepilot-neo-go:latest`
- Go 版为单二进制内嵌 React 19 Web UI，**不再需要**独立前端容器或外部 Nginx 转发内部前后端端口。

### 2. 端口字段处理
- 入口脚本按 `MP_NEO_PORT` > `NGINX_PORT` > `PORT`（默认 `3000`）解析主服务监听端口。
- **重点避坑**：旧版通常同时配置 `NGINX_PORT=3000` 与 `PORT=3001`（旧内部后端端口）。迁移时请统一收敛为单个 `PORT=<原对外 Web 端口>`，删除冗余的 `NGINX_PORT` 或旧 `PORT=3001`，并确保宿主机映射/反代指向该端口。
- 若使用内置 Neo-Warp（Emby/Jellyfin 302 播放反代），请按需放行反代端口（默认 `8091`，可在 Web 界面修改）；若使用 `network_mode: host` 则无需额外端口映射。

### 3. 必须保留的核心引导字段
- `CONFIG_DIR=/config`、`TZ=Asia/Shanghai`、`PUID`、`PGID`、`UMASK`（沿用原容器属主权限）。
- `SECRET_KEY`：**务必保留旧值**（若旧版未固定，请提醒我生成 32+ 字节固定随机串并持久化），用于 JWT 签发、凭据加密及派生 `.strm` `/redirect` HMAC 签名，避免重启后已有 `.strm` 失效报 `403`。
- `RESOURCE_SECRET_KEY`：若旧版显式配置过，必须原样保留；未配置则可留空（由 `SECRET_KEY` 自动确定性派生）。
- `API_TOKEN`：**务必保留旧值**；新版 `/api/v1/webhook` 采用 Fail-Closed 鉴权，留空将返回 `401`。
- `SUPERUSER`（默认 `admin`）；`SUPERUSER_PASSWORD` 若已有存量数据库用户则无需重置（新库留空会自动生成并写入 `/config/.initial_admin_password`）。
- **数据库配置（原样兼容 21 张存量核心表，无需手动迁表）**：
  - SQLite：`DB_TYPE=sqlite`、`DB_WAL_ENABLE=true`（自动复用 `/config/user.db`）；
  - PostgreSQL 17：`DB_TYPE=postgresql` 与 `DB_POSTGRESQL_HOST`、`DB_POSTGRESQL_PORT`、`DB_POSTGRESQL_DATABASE`、`DB_POSTGRESQL_USERNAME`、`DB_POSTGRESQL_PASSWORD`、`DB_POSTGRESQL_SSLMODE`。
- 推荐补充：`GOMEMLIMIT=384MiB`（可按机器内存调整）；若通过独立域名跨域访问 API，按需配置 `CORS_ALLOW_ORIGINS`。

### 4. 必须清理/移除的旧版废弃字段
以下旧 Python/外置桥接变量在新版中已废弃或由内置能力替代，请从新版 Compose / 环境变量中移除，并在对照表中标明原因：
- 内存与运行态：`LD_PRELOAD`（如 `libjemalloc.so`）、`BIG_MEMORY_MODE`、`CACHE_BACKEND_TYPE`、`CACHE_BACKEND_URL`、`CACHE_BACKEND_*`
- Python 更新与插件市场：`MOVIEPILOT_AUTO_UPDATE`、`AUTO_UPDATE_RESOURCE`、`PIP_PROXY`、`CUSTOM_PIP_INDICES`、`PLUGIN_MARKET`、`PLUGIN_MIRROR`、`PLUGIN_AUTO_RELOAD`、`PACKAGE_CACHE_ROOT`、`PLUGIN_STATISTIC_SHARE`、`SUBSCRIBE_STATISTIC_SHARE`
- 旧加速/抓取/网络项：`RUST_ACCEL`、`RUST_ACCEL_ENABLED`、`DOH_ENABLE`、`DOH_RESOLVERS`、`CLOAKBROWSER_*`
- 旧联动与代理项：`MP_SERVER_HOST`、`MOVIEPILOT_URL`、`MOVIEPILOT_API_KEY`、`PLEX_PROXY_*`、`AI_AGENT_*`、`LLM_*` 及其他历史第三方桥接变量
- 其他已移除项：`ANIME_GENREIDS`、`AUTO_DOWNLOAD_USER`、`DOWNLOAD_SUBTITLE`、`MEDIA_RECOGNIZE_SHARE`、`SCRAP_FOLLOW_TMDB`、`LOG_BACKUP_COUNT`、`SITEDATA_REFRESH_INTERVAL`、`SITE_CIRCUIT_BREAKER_COOLDOWN`、`SITE_SENTINEL_ALERT`
- 说明：原 `/config/app.env` 无需手动删除或改写，MoviePilot-Neo-Go 首次启动会自动只读吸收其中有效的业务配置进数据库 `systemconfig`，并忽略上述废弃键。

### 5. 挂载卷与插件注意事项
- 保留原 `/config`、下载目录、媒体库/STRM 目录挂载（容器内路径保持与下载器、媒体服务器完全一致）。
- 移除指向旧 Python 源码路径（如 `/moviepilot/...`、`/app/app/...`）的卷挂载。
- 旧版 Python `.py` 插件无法在 Go 版中运行（保留文件不影响启动）；Go 版已内置三款官方插件（`RankSubscribe`、`SeedCleaner`、`EmbyUserManager`），首启会自动同步至 `/config/plugins/`。请在迁移报告中列出我原有的 Python 插件清单，并提示哪些已由内置功能/官方插件替代。

## 三、执行流程与上线验收
1. **阶段 1（盘点与方案）**：读取我当前的 MoviePilot 容器部署方式（Compose 文件、容器 inspect、`/config` 目录结构与 `app.env` 键名），输出：
   - 现有环境摘要（脱敏）
   - 环境变量变更对照表（保留 / 合并修正 / 清理废弃 / 新增）
   - 完整的新版 `docker-compose.yml`（或运行命令）与备份/回滚命令
   - 等待我回复确认后再进入阶段 2。
2. **阶段 2（备份与切换）**：执行备份 → 停止旧容器（保留备份名）→ 启动 `MoviePilot-Neo-Go`。
3. **阶段 3（上线验收）**：
   - 检查 `GET http://127.0.0.1:<PORT>/healthz` 返回 `status: ok`；
   - 检查容器启动日志无 `ERROR` / `panic`，且确认数据库、站点认证与内置插件子进程均就绪；
   - 给出需要我在 Web 界面复核的清单（站点 Cookie/连通性、下载器、媒体服务器、115/移动云盘授权、STRM 路径与 Webhook `API_TOKEN`）。

现在请开始**阶段 1**：先询问或检测我的当前 MoviePilot 部署路径与容器名，进行只读盘点。
```

</details>

<br />

## 环境变量

| 变量名 | 默认值 | 说明 |
| --- | --- | --- |
| `PORT` | `3000` | Web UI 与 API 监听端口（同时兼容 `MP_NEO_PORT` / `NGINX_PORT`） |
| `CONFIG_DIR` | `/config` | 配置目录（持久化 `app.env`、`category.yaml`、`plugins/`、`logs/`） |
| `SECRET_KEY` | 随机生成 | **建议固定为 32+ 字节随机串**：用于 JWT 签发、凭据加密及派生 STRM `/redirect` HMAC 密钥 |
| `API_TOKEN` | 空 | 外部脚本、Webhook 同步删除与 API 自动化鉴权密钥（留空时 Webhook 默认返回 `401`） |
| `SUPERUSER` | `admin` | 初始超级管理员用户名 |
| `SUPERUSER_PASSWORD` | 随机生成 | 初始超管密码（留空则自动生成并落盘至 `/config/.initial_admin_password`） |
| `DB_TYPE` | `sqlite` | 数据库引擎：`sqlite` 或 `postgresql` |
| `DB_POSTGRESQL_*` | `localhost:5432` | PostgreSQL 17 连接参数（`HOST` / `PORT` / `DATABASE` / `USERNAME` / `PASSWORD` / `SSLMODE`） |
| `CORS_ALLOW_ORIGINS` | 空（仅同源） | 允许跨域请求的 Origin 白名单（逗号分隔） |
| `PUID` / `PGID` / `UMASK` | `0` / `0` / `022` | 容器运行用户权限（按宿主机挂载目录属主调整） |
| `GOMEMLIMIT` | `384MiB` | Go 运行时内存软上限 |

<br />

## 文档与 Wiki

完整配置指南、多云说明与运维排障文档位于 [`docs/wiki/`](docs/wiki/Home.md)：

| 文档 | 内容概览 |
| --- | --- |
| [Wiki 首页](docs/wiki/Home.md) | 架构总览与完整文档索引 |
| [快速部署与数据库配置](docs/wiki/01-Quick-Start.md) | Docker Compose、Docker CLI、SQLite 与 PostgreSQL 17 选型与升级 |
| [多云存储指南](docs/wiki/02-Cloud-Storage-115-and-139.md) | 115 双通道、`/TempStream` 多端并发播放、移动云盘 `u139` 新旧版与 15 天自动续期 |
| [STRM 与 Neo-Warp 302 播放](docs/wiki/03-STRM-and-Neo-Warp-302.md) | `/redirect` HMAC 验签、防误删 `sync_clean`、5ms MediaInfo、302 反代与媒体服联动 |
| [订阅、分类与自动整理](docs/wiki/04-Subscribe-and-Transfer.md) | `category.yaml` 二级分类、多版本洗版替旧、自动弹编辑开关、BDMV 与伴生字幕 |
| [插件生态与 MCP 接入](docs/wiki/05-Plugins-and-MCP.md) | 三款内置官方插件、插件隔离权限模型、`/api/v1/mcp` 接入 |
| [安全护栏与运维排障](docs/wiki/06-Security-and-Operations.md) | 生产安全清单、日志作用域、PostgreSQL 维护与常见问题排查 |
| [插件开发者规范](docs/plugin-sdk/PLUGIN_SDK_SPEC.md) | 第三方二进制/脚本插件开发协议、Manifest 与一致性校验 |

<br />

## 本地开发

前置环境：Go `1.27+`、Node.js `22+`、pnpm `10+`。

```bash
# 构建前端与官方内置插件 UI
cd web && pnpm install --frozen-lockfile && pnpm build
cd ../plugins/embyusermanager/ui && npm run build
cd ../../seedcleaner/ui && npm run build
cd ../../ranksubscribe/ui && npm run build

# 编译单二进制与内置插件
cd ../../..
make build-all

# 运行静态检查、竞态测试与词法性能门禁
CGO_ENABLED=0 go vet ./...
go test -race -count=1 ./...
CGO_ENABLED=0 go run ./cmd/mp-corpus bench --fail-on-gate
```

<br />

## 开源协议

本项目基于 [GNU General Public License v3.0 (GPL-3.0)](https://www.gnu.org/licenses/gpl-3.0.html) 发布，仅用于个人学习与合法自托管媒体库管理，请遵守当地法律法规及相关服务条款。
