# MoviePilot-Neo-Go

<p align="center">
  <strong>单静态 Go + React 19 媒体自动化引擎 · 多云原生存取（115 / 中国移动云盘）· STRM &amp; Neo-Warp 302 直链播放 · 开放插件生态 v2</strong>
</p>

<p align="center">
  <a href="https://github.com/4Nest/moviepilot-neo-go/releases"><img src="https://img.shields.io/github/v/release/4Nest/moviepilot-neo-go?style=flat-square" alt="Release"></a>
  <a href="https://github.com/4Nest/moviepilot-neo-go/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/4Nest/moviepilot-neo-go/ci.yml?branch=main&style=flat-square" alt="CI"></a>
  <a href="https://github.com/4Nest/moviepilot-neo-go/pkgs/container/moviepilot-neo-go"><img src="https://img.shields.io/badge/ghcr.io-linux%2Famd64%20%7C%20arm64-blue?style=flat-square" alt="Docker"></a>
  <img src="https://img.shields.io/badge/License-GPL--3.0-green?style=flat-square" alt="License">
</p>

MoviePilot-Neo-Go 是基于 **Go 1.27（`CGO_ENABLED=0` 单静态二进制）+ React 19 + Vite 6 + Tailwind v4** 全栈重构的个人媒体库自动化与多云播放系统。零 Python 运行时依赖，启动秒级就绪、常驻内存约 `60–80 MB`，同时原生集成 **115 网盘 + 中国移动云盘（139）**、**STRM 索引与审计**、**Neo-Warp 302 播放反代**、**Emby / Jellyfin / Plex 媒体服联动**、**可视化工作流**、**MCP 服务** 与 **独立进程隔离的插件生态 v2**。

---

## 核心特性

| 能力域 | 核心实现 |
| --- | --- |
| **极速单二进制架构** | 纯 Go 五层单向依赖 DAG，内嵌 React 19 SPA，零 CGO 静态编译，支持 `linux/amd64` 与 `linux/arm64`；内置 SQLite（WAL）与 PostgreSQL 17 双数据库引擎 |
| **智能识别与订阅洗版** | 自研 NeoLex 词法引擎（单核吞吐 >100k 条/秒），四层元数据聚合（TMDB / 豆瓣 / Bangumi / AniList）；多版本订阅隔离、剧集集数租约、媒体库 Fail-Closed 查重、洗版自动替旧清理 |
| **多云原生存取（115 + 移动云盘）** | **115 网盘**：OpenAPI + Cookie 双通道热切、CloudGuard 分级风控冷却、秒传/延迟秒传/断点分片上传、`/TempStream` 多端并发播放独立直链；<br>**中国移动云盘（`u139`）**：新版/旧版个人云兼容、SHA256 秒传与分片上传、15 天令牌自动续期、回收站安全删除 |
| **STRM 与 Neo-Warp 302 播放** | 清爽可读路径 `/redirect/p/...` 与 `/redirect/s/u139/f/...`（HMAC 验签）、MediaInfo 入库 5ms 预探测免 ffprobe、Neo-Warp Emby/Jellyfin 302 反代（详情页 T-3s / 片尾 T-180s 两级预热、同端口零中断热重启）、Emby/Jellyfin/Plex 精准局部刷新与双向同步删除 |
| **开放插件生态 v2 &amp; MCP** | 独立子进程 + Unix Socket 隔离，细粒度权限审批与 CSP 沙箱 UI；内置官方插件：`RankSubscribe`（多源榜单自动订阅 + 防爆订熔断）、`SeedCleaner`（智能删种 + 多云上云安全锁）、`EmbyUserManager`；内置 `/api/v1/mcp` 个人密钥 MCP 服务端 |
| **生产级安全护栏** | JWT + Passkey（WebAuthn）+ TOTP 二步验证、Webhook Fail-Closed 鉴权、本地存储敏感目录/祖先目录防误删、全链路 SSRF/SVG XSS/IDOR/CORS 防护、全站一键隐私模糊（`mp-privacy`） |

---

## 系统架构

```mermaid
flowchart LR
  UI["React 19 Web UI &amp; Plugin ESM"] --> API["L4 HTTP API / MCP / Webhook"]
  API --> CHAIN["L3 核心业务链 (识别 / 订阅 / 搜索 / 整理 / 工作流)"]
  CHAIN --> C115["L2 115 网盘引擎 (双通道 / 风控 / 多端分身)"]
  CHAIN --> C139["L2 移动云盘引擎 u139 (SHA256 秒传 / 自动续期)"]
  CHAIN --> STRM["L2 STRM 引擎 (/redirect HMAC / 审计 / MediaInfo)"]
  CHAIN --> DL["L2 下载器 (qBittorrent 4&amp;5 / Transmission)"]
  CHAIN --> MS["L2 媒体服联动 (Emby / Jellyfin / Plex 精准刷新)"]
  STRM --> WARP["L2 Neo-Warp 302 反代 (Emby / Jellyfin 播放加速)"]
  CHAIN --> PH["L3 插件宿主 (RankSubscribe / SeedCleaner / EmbyUserManager)"]
  API --> DB["L1 持久化层 (SQLite WAL / PostgreSQL 17)"]
```

---

## 快速开始

### 1. Docker Compose 部署（推荐）

下载仓库根目录的 [`docker-compose.yml`](docker-compose.yml) 并按需修改挂载路径与 `SECRET_KEY` / `API_TOKEN`：

```bash
mkdir -p moviepilot-neo && cd moviepilot-neo
curl -fsSLO https://raw.githubusercontent.com/4Nest/moviepilot-neo-go/main/docker-compose.yml
# 编辑 docker-compose.yml，填入固定 SECRET_KEY、API_TOKEN 及本地媒体/下载目录
docker compose up -d
```

启动后访问 `http://<服务器IP>:3000`：
- 默认管理员账号：`admin`
- 未设置 `SUPERUSER_PASSWORD` 时，首次启动会在 `/config/.initial_admin_password` 生成随机初始密码（亦可在容器启动日志查看）。

### 2. Unraid 部署

- 镜像地址：`ghcr.io/4nest/moviepilot-neo-go:latest`（或锁定版本 `ghcr.io/4nest/moviepilot-neo-go:v1.0.0`）
- 网络模式：推荐 `host`
- 端口兼容：入口脚本自动识别 `MP_NEO_PORT` / `NGINX_PORT` / `PORT`（默认 `3000`）
- 卷映射：`/config`（配置、数据库与插件目录）、`/media`（媒体库与 STRM 输出目录）、`/downloads`（下载目录）
- 从旧版平滑切换：直接保留原 `/config`、PostgreSQL 17 与 `/media` 挂载，仅替换镜像地址即可无缝升级（内置官方插件将按版本自动同步二进制与 UI，不覆盖插件数据）。

---

## 核心环境变量

| 变量名 | 默认值 | 说明 |
| --- | --- | --- |
| `PORT` / `NGINX_PORT` | `3000` | Web UI 与 API 监听端口 |
| `CONFIG_DIR` | `/config` | 配置目录（含 `app.env`、`category.yaml`、`plugins/`、`logs/`） |
| `SECRET_KEY` | 随机生成 | **生产必配固定值**：用于 JWT 签发、凭据加密及默认派生 STRM `/redirect` HMAC 密钥 |
| `API_TOKEN` | 空 | 外部脚本、Webhook 同步删除与插件调用鉴权密钥（为空时 Webhook 默认返回 `401`） |
| `SUPERUSER` | `admin` | 初始超级管理员用户名 |
| `SUPERUSER_PASSWORD` | 随机生成 | 初始超管密码（留空则写入 `/config/.initial_admin_password`） |
| `DB_TYPE` | `sqlite` | 数据库后端：`sqlite` 或 `postgresql` |
| `DB_POSTGRESQL_*` | `localhost:5432` | PostgreSQL 17 连接参数（`HOST` / `PORT` / `DATABASE` / `USERNAME` / `PASSWORD` / `SSLMODE`） |
| `CORS_ALLOW_ORIGINS` | 空（仅同源） | 允许跨域的 Origin 白名单（逗号分隔） |
| `PUID` / `PGID` / `UMASK` | `0` / `0` / `022` | 容器运行用户权限（Unraid 常用 `99` / `100`） |
| `GOMEMLIMIT` | `384MiB` | Go 运行时内存软上限 |

---

## 文档与 Wiki 导航

完整使用手册、架构说明与排障指南请查阅 [`docs/wiki/`](docs/wiki/Home.md)（同步兼容 GitHub Wiki 结构）：

- [文档首页（Home）](docs/wiki/Home.md)
- [01 · 快速安装、Unraid 迁移与 PostgreSQL 17 配置](docs/wiki/01-Quick-Start.md)
- [02 · 多云存储指南：115 网盘与中国移动云盘（`u139`）](docs/wiki/02-Cloud-Storage-115-and-139.md)
- [03 · STRM 管理、Neo-Warp 302 播放与媒体服联动](docs/wiki/03-STRM-and-Neo-Warp-302.md)
- [04 · 订阅、二级分类、洗版替旧与自动整理](docs/wiki/04-Subscribe-and-Transfer.md)
- [05 · 内置插件、插件开发 SDK 与 MCP 接入](docs/wiki/05-Plugins-and-MCP.md)
- [06 · 安全护栏、备份与日常运维排障](docs/wiki/06-Security-and-Operations.md)
- [插件开发者规范（PLUGIN_SDK_SPEC）](docs/plugin-sdk/PLUGIN_SDK_SPEC.md)

---

## 本地开发与构建

前置环境：Go `1.27+`、Node.js `22+`、pnpm `10+`。

```bash
# 1. 构建前端与 3 个官方内置插件 UI
cd web && pnpm install --frozen-lockfile && pnpm build
cd ../plugins/embyusermanager/ui && npm run build
cd ../../seedcleaner/ui && npm run build
cd ../../ranksubscribe/ui && npm run build

# 2. 编译单二进制与内置插件
cd ../../..
make build-all

# 3. 运行全栈质量门禁
CGO_ENABLED=0 go vet ./...
go test -race -count=1 ./...
CGO_ENABLED=0 go run ./cmd/mp-corpus bench --fail-on-gate
```

---

## 开源协议

本项目基于 [GNU General Public License v3.0 (GPL-3.0)](https://www.gnu.org/licenses/gpl-3.0.html) 开源发布，仅用于个人学习与合法自托管媒体库管理，请遵守所在地区法律法规及网盘/媒体服务商使用条款。
