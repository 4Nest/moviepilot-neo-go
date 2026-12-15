<div align="center">
  <br />
  <img src="web/public/icons/logo.png" width="92" height="92" alt="MoviePilot-Neo-Go" />
  <h1>MoviePilot-Neo-Go</h1>
  <p>安静、轻量的单静态 Go + React 19 自托管影音自动化与多云 302 工作台</p>
  <p>
    <a href="https://github.com/4Nest/moviepilot-neo-go/releases"><img src="https://img.shields.io/github/v/release/4Nest/moviepilot-neo-go?style=flat-square&color=6C5AE0" alt="Release" /></a>
    <a href="https://hub.docker.com/r/4nest/moviepilot-neo-go"><img src="https://img.shields.io/docker/pulls/4nest/moviepilot-neo-go?style=flat-square&color=2B3137&label=Docker%20Hub" alt="Docker Hub" /></a>
    <a href="https://github.com/4Nest/moviepilot-neo-go/pkgs/container/moviepilot-neo-go"><img src="https://img.shields.io/badge/GHCR-amd64%20%7C%20arm64-2B3137?style=flat-square" alt="GHCR" /></a>
    <a href="https://t.me/MoviePilot_NEO"><img src="https://img.shields.io/badge/Telegram-%40MoviePilot__NEO-2B3137?style=flat-square" alt="Telegram" /></a>
    <img src="https://img.shields.io/badge/License-GPL--3.0-2B3137?style=flat-square" alt="GPL-3.0" />
  </p>
</div>

<br />

**MoviePilot-Neo-Go** 将自托管影音库的整条链路——**找片发现、7 天播出日历、订阅与洗版、下载整理、多云 STRM 入库、302 直链播放与日志排障**——收口进一个零 Python 依赖的单静态二进制与统一 Web / PWA 工作台中。单容器秒级启动，桌面端高密度运维与手机端随时追更兼得。

版本发布与更新通知：[`@MoviePilot_NEO`](https://t.me/MoviePilot_NEO)

## 核心能力

- **一体化单二进制工作台**：Go 1.27（`CGO_ENABLED=0`）内嵌 React 19 + Tailwind v4 前端，提供 `linux/amd64` / `linux/arm64` 镜像；原生支持 SQLite（WAL）与 PostgreSQL 17，配备可自由拖拽/显隐的 12 列 Bento 仪表板与移动端 PWA。
- **可解释的识别、订阅与洗版**：自研 NeoLex 词法解析与四源元数据聚合（TMDB / 豆瓣 / Bangumi / AniList）；支持 `category.yaml` 二级分类、多版本订阅隔离、媒体库查重防重、洗版自动替旧，以及每轮可追溯的**决策记录**。
- **多云原生存取（115 & 移动云盘）**：原生打通 **115 网盘**（OpenAPI + Cookie 双通道、CloudGuard 阶梯冷却、`/TempStream` 多端并发播放、LifeEvent 增量同步）与 **中国移动云盘（`u139`）**（新旧个人云、SHA256 秒传、15 天令牌自动续期、回收站安全删）。
- **清爽 STRM 与 Neo-Warp 302 秒播**：生成零冗余参数的清爽 `.strm` 尾段路径（HMAC-SHA256 验签），本地伴生字幕无损跟随，入库 5ms MediaInfo 预探测，内置 Emby / Jellyfin 302 反代与两级预热，联动 Emby / Jellyfin / Plex 局部刷新与同步删片。
- **工作流、插件隔离与 MCP**：内置拖拽式可视化工作流、独立子进程 + Unix Socket 权限隔离插件生态（开箱内置 `RankSubscribe`、`SeedCleaner`、`EmbyUserManager`），提供个人密钥细粒度授权的 `/api/v1/mcp` 接入，以及 Passkey / TOTP、多作用域实时日志与全站一键隐私模糊。

## 快速开始

双源同步镜像（内容完全一致，按网络环境任选）：

- Docker Hub：`4nest/moviepilot-neo-go:latest`
- GHCR：`ghcr.io/4nest/moviepilot-neo-go:latest`

```bash
mkdir -p moviepilot-neo-go && cd moviepilot-neo-go
curl -fsSLO https://raw.githubusercontent.com/4Nest/moviepilot-neo-go/main/docker-compose.yml
# 按需修改 docker-compose.yml 中的目录挂载、SECRET_KEY 与 API_TOKEN
docker compose up -d
```

启动后访问 `http://<server-ip>:3000`，默认超管为 `admin`；若未配置 `SUPERUSER_PASSWORD`，首次启动会自动生成随机强密码并写入 `/config/.initial_admin_password`。

## AI 迁移助手

从既有 MoviePilot v2 或旧 Python 实例迁移时，21 张核心数据表（SQLite / PostgreSQL 17）与 `app.env` 均保持原生兼容，可随时无损回滚。将下方 Prompt 交给具备终端或文件读写能力的 AI 助手（Claude Code、Codex、Cursor 等），先核对盘点清单再自动执行切换：

<details>
<summary>展开复制 AI 迁移 Prompt</summary>

```markdown
你是一名严谨的自托管运维与容器迁移工程师。请帮我将现有的 MoviePilot（v2 或旧 Python 版）安全、无损迁移到单静态 Go 重写版 **MoviePilot-Neo-Go**（https://github.com/4Nest/moviepilot-neo-go）。

## 一、安全与备份铁律
1. **先只读盘点，确认后再动手**：先收集现有容器配置、挂载路径、数据库类型、环境变量和端口，输出「迁移方案与字段变更对照表」，待我回复确认后再停止或重建容器。
2. **切换前强制备份**：备份原 `docker-compose.yml`（或 `docker inspect`）、`/config`（含 `user.db`、`app.env`、`category.yaml`）；使用 PostgreSQL 时先 `pg_dump` 完整导出。
3. **零破坏与零泄密**：严禁改动下载目录与媒体库文件；输出中对所有密码、Cookie、`SECRET_KEY`、`API_TOKEN` 与云盘凭据脱敏。
4. **保留一键回滚**：旧容器先 stop 或重命名为 `-legacy-backup`，不直接删除。

## 二、MoviePilot-Neo-Go 字段与兼容性规范
1. **镜像与架构**：切换至 `4nest/moviepilot-neo-go:latest` 或 `ghcr.io/4nest/moviepilot-neo-go:latest`（`amd64`/`arm64`）。单二进制已内嵌前端，不再需要独立前端容器或内部 Nginx。
2. **端口收敛**：入口按 `MP_NEO_PORT` > `NGINX_PORT` > `PORT`（默认 `3000`）监听。旧版常同时配置 `NGINX_PORT=3000` 与 `PORT=3001`，请统一收敛为单个 `PORT=<原对外 Web 端口>` 并移除旧 `PORT=3001`/`NGINX_PORT`；启用内置 Neo-Warp 302 时按需放行反代端口（默认 `8091`）。
3. **必须保留的核心引导字段**：
   - `CONFIG_DIR=/config`、`TZ=Asia/Shanghai`、`PUID`、`PGID`、`UMASK`
   - `SECRET_KEY`（务必保留旧值或固定 32+ 字节随机串，防止重启后 JWT 与 `.strm` `/redirect` HMAC 签名失效报 `403`）、`RESOURCE_SECRET_KEY`（旧版有显式配置则保留，否则留空由 `SECRET_KEY` 派生）
   - `API_TOKEN`（务必保留旧值；新版 `/api/v1/webhook` 默认 Fail-Closed，留空返回 `401`）
   - `SUPERUSER`（存量库无需重置密码）；数据库保留 `DB_TYPE=sqlite`（`DB_WAL_ENABLE=true`）或 `DB_TYPE=postgresql` + `DB_POSTGRESQL_{HOST,PORT,DATABASE,USERNAME,PASSWORD,SSLMODE}`（21 张存量核心表原样兼容，无需迁表）
   - 推荐新增：`GOMEMLIMIT=384MiB`；跨域名反代时按需设置 `CORS_ALLOW_ORIGINS`
4. **清理已废弃的旧 Python 字段**：
   - 运行与缓存：`LD_PRELOAD`、`BIG_MEMORY_MODE`、`CACHE_BACKEND_*`
   - 更新与插件：`MOVIEPILOT_AUTO_UPDATE`、`AUTO_UPDATE_RESOURCE`、`PIP_PROXY`、`CUSTOM_PIP_INDICES`、`PLUGIN_MARKET`、`PLUGIN_MIRROR`、`PLUGIN_AUTO_RELOAD`、`PACKAGE_CACHE_ROOT`、`PLUGIN_STATISTIC_SHARE`、`SUBSCRIBE_STATISTIC_SHARE`
   - 历史扩展与桥接：`RUST_ACCEL*`、`DOH_*`、`CLOAKBROWSER_*`、`MP_SERVER_HOST`、`MOVIEPILOT_URL`、`MOVIEPILOT_API_KEY`、`PLEX_PROXY_*`、`AI_AGENT_*`、`LLM_*`
   - 其他已移除项：`ANIME_GENREIDS`、`AUTO_DOWNLOAD_USER`、`DOWNLOAD_SUBTITLE`、`MEDIA_RECOGNIZE_SHARE`、`SCRAP_FOLLOW_TMDB`、`LOG_BACKUP_COUNT`、`SITEDATA_REFRESH_INTERVAL`、`SITE_CIRCUIT_BREAKER_COOLDOWN`、`SITE_SENTINEL_ALERT`
   - 注：原 `/config/app.env` 无需手动改写，首启会自动只读吸收有效业务配置进数据库 `systemconfig` 并忽略废弃项。
5. **挂载与插件**：保留 `/config`、下载与媒体库挂载（保持容器内路径与下载器/媒体服一致），移除旧版 Python 源码绑定；旧 `.py` 插件不再运行（保留不影响启动），镜像内置 `RankSubscribe`、`SeedCleaner`、`EmbyUserManager` 三款官方 Go 插件并自动同步。请列出我原有的 Python 插件并说明替代情况。

## 三、执行与验收
1. **阶段 1（盘点）**：检查我当前的 MoviePilot 容器与配置，输出脱敏摘要、字段变更对照表、新版编排与备份/回滚命令，等待我确认。
2. **阶段 2（切换）**：执行备份 → 停用旧容器 → 启动 `MoviePilot-Neo-Go`。
3. **阶段 3（验收）**：校验 `GET http://127.0.0.1:<PORT>/healthz` 返回 `ok`，检查日志无 `ERROR`/`panic` 且内置插件就绪，并列出 Web 端复核项（站点、下载器、媒体服、网盘授权、STRM 与 Webhook）。

请先从**阶段 1**开始，询问或检测我的当前 MoviePilot 部署路径与容器名进行只读盘点。
```

</details>

## 文档与开发

- **使用手册**：[文档总览](docs/wiki/Home.md) · [部署与数据库](docs/wiki/01-Quick-Start.md) · [115 & 移动云盘](docs/wiki/02-Cloud-Storage-115-and-139.md) · [STRM 与 302 反代](docs/wiki/03-STRM-and-Neo-Warp-302.md) · [订阅与整理](docs/wiki/04-Subscribe-and-Transfer.md) · [插件与 MCP](docs/wiki/05-Plugins-and-MCP.md) · [安全与排障](docs/wiki/06-Security-and-Operations.md)
- **扩展开发**：[插件开发者规范](docs/plugin-sdk/PLUGIN_SDK_SPEC.md) · [设计系统 `DESIGN.md`](DESIGN.md)

<details>
<summary>本地从源码构建与验证命令（Go 1.27+ / Node 22+ / pnpm 10+）</summary>

```bash
cd web && pnpm install --frozen-lockfile && pnpm build
for p in embyusermanager seedcleaner ranksubscribe; do (cd ../plugins/$p/ui && npm run build); done
cd .. && make build-all
CGO_ENABLED=0 go vet ./... && go test -race -count=1 ./...
CGO_ENABLED=0 go run ./cmd/mp-corpus bench --fail-on-gate
```

</details>

---

<div align="center">
  <sub>基于 <a href="https://www.gnu.org/licenses/gpl-3.0.html">GPL-3.0</a> 免费开源 · 仅限个人合法自托管学习与整理使用，请遵守当地法律法规与平台条款</sub>
</div>
