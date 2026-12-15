<div align="center">
  <img src="web/public/icons/logo.png" width="88" height="88" alt="MoviePilot-Neo-Go" />
  <h1>MoviePilot-Neo-Go</h1>
  <p>单静态 Go + React 19 自托管媒体库自动化与多云 302 播放引擎</p>
  <p>
    <a href="https://github.com/4Nest/moviepilot-neo-go/releases"><img src="https://img.shields.io/github/v/release/4Nest/moviepilot-neo-go?style=flat-square&color=6C5AE0" alt="Release" /></a>
    <a href="https://hub.docker.com/r/4nest/moviepilot-neo-go"><img src="https://img.shields.io/docker/pulls/4nest/moviepilot-neo-go?style=flat-square&color=2B3137&label=Docker%20Hub" alt="Docker Hub" /></a>
    <a href="https://github.com/4Nest/moviepilot-neo-go/pkgs/container/moviepilot-neo-go"><img src="https://img.shields.io/badge/GHCR-amd64%20%7C%20arm64-2B3137?style=flat-square" alt="GHCR" /></a>
    <a href="https://t.me/MoviePilot_NEO"><img src="https://img.shields.io/badge/Telegram-%40MoviePilot__NEO-2B3137?style=flat-square" alt="Telegram" /></a>
    <img src="https://img.shields.io/badge/License-GPL--3.0-2B3137?style=flat-square" alt="GPL-3.0" />
  </p>
</div>

---

**MoviePilot-Neo-Go** 是一个以 **Go 1.27** 与 **React 19** 从零实现的轻量级媒体自动化工作台。整个应用打包为单一静态可执行文件，无外部运行时依赖，低内存秒级启动，将订阅洗版、下载整理、多云存储管理、STRM 生成与 302 直链播放统一收口。

更新与版本公告频道：[`@MoviePilot_NEO`](https://t.me/MoviePilot_NEO)

## 核心特点

- **轻量单二进制**：内嵌 Web 控制台，提供 `linux/amd64` 与 `linux/arm64` 双架构容器镜像，支持内置 SQLite（WAL）与外部 PostgreSQL 17。
- **精准识别与洗版**：自研 NeoLex 词法解析与多源元数据聚合，支持 `category.yaml` 二级分类、多版本订阅隔离、媒体库查重与自动洗版替旧。
- **多云原生与 302 秒播**：原生集成 **115 网盘**（OpenAPI + Cookie 双通道、`/TempStream` 多端并发直链）与 **中国移动云盘（`u139`）**，配合清爽可读 STRM、5ms MediaInfo 预探测与内置 Neo-Warp 302 反代。
- **隔离插件与 MCP 服务**：基于独立子进程与 Unix Socket 实现插件权限隔离，内置 `RankSubscribe`、`SeedCleaner`、`EmbyUserManager` 三款官方插件，并原生开放 `/api/v1/mcp` 供外部 AI 客户端调用。

## 快速上手

提供 Docker Hub 与 GHCR 双源同步镜像：

- `4nest/moviepilot-neo-go:latest`
- `ghcr.io/4nest/moviepilot-neo-go:latest`

使用根目录 [`docker-compose.yml`](docker-compose.yml) 启动：

```bash
mkdir -p moviepilot-neo-go && cd moviepilot-neo-go
curl -fsSLO https://raw.githubusercontent.com/4Nest/moviepilot-neo-go/main/docker-compose.yml
docker compose up -d
```

服务就绪后访问 `http://<server-ip>:3000`，初始超管为 `admin`（未预设 `SUPERUSER_PASSWORD` 时自动生成随机密码并记录于 `/config/.initial_admin_password`）。

## 使用文档

- [文档总览](docs/wiki/Home.md) · [部署与数据库选型](docs/wiki/01-Quick-Start.md) · [115 与移动云盘指南](docs/wiki/02-Cloud-Storage-115-and-139.md)
- [STRM 与 Neo-Warp 302](docs/wiki/03-STRM-and-Neo-Warp-302.md) · [订阅、分类与整理](docs/wiki/04-Subscribe-and-Transfer.md) · [插件与 MCP 接入](docs/wiki/05-Plugins-and-MCP.md)
- [安全与运维排障](docs/wiki/06-Security-and-Operations.md) · [插件开发者规范](docs/plugin-sdk/PLUGIN_SDK_SPEC.md)

## AI 迁移助手

如果你希望从既有 MoviePilot v2 或旧 Python 实例无损切换至 Go 版（21 张核心数据表与 `app.env` 均保持兼容），可将下方 Prompt 交给支持终端或文件操作的 AI 助手（Claude Code、Codex、Cursor 等），先盘点确认再自动执行备份与迁移：

<details>
<summary>展开复制迁移 Prompt</summary>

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

## 本地构建

依赖 Go `1.27+`、Node.js `22+` 与 pnpm `10+`：

```bash
cd web && pnpm install --frozen-lockfile && pnpm build
for p in embyusermanager seedcleaner ranksubscribe; do (cd ../plugins/$p/ui && npm run build); done
cd .. && make build-all
CGO_ENABLED=0 go vet ./... && go test -race -count=1 ./...
```

## 开源协议与说明

本项目以 [GNU General Public License v3.0](https://www.gnu.org/licenses/gpl-3.0.html) 协议免费开源，面向个人技术研究与合规自托管影音库整理使用，不提供任何收费服务。请严格遵守当地法律法规与第三方平台服务条款，低调使用，勿作商业或不当传播。
