<div align="center">
  <img src="web/public/icons/logo.png" width="108" height="108" alt="MoviePilot-Neo-Go" />
  <h1>MoviePilot-Neo-Go</h1>
  <p>
    单静态 Go + React 19 自托管媒体自动化引擎<br />
    多云原生存取（115 网盘 / 中国移动云盘）· STRM &amp; Neo-Warp 302 播放 · 开放插件生态 v2
  </p>
  <p>
    <a href="https://github.com/4Nest/moviepilot-neo-go/releases"><img src="https://img.shields.io/github/v/release/4Nest/moviepilot-neo-go?style=flat-square&color=6C5AE0" alt="Release" /></a>
    <a href="https://github.com/4Nest/moviepilot-neo-go/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/4Nest/moviepilot-neo-go/ci.yml?branch=main&style=flat-square&label=CI" alt="CI" /></a>
    <a href="https://github.com/4Nest/moviepilot-neo-go/pkgs/container/moviepilot-neo-go"><img src="https://img.shields.io/badge/ghcr.io-amd64%20%7C%20arm64-2B3137?style=flat-square" alt="Docker" /></a>
    <img src="https://img.shields.io/badge/Go-1.27-2B3137?style=flat-square" alt="Go 1.27" />
    <img src="https://img.shields.io/badge/License-GPL--3.0-2B3137?style=flat-square" alt="GPL-3.0" />
  </p>
  <p>
    <a href="#快速部署">快速部署</a> &nbsp;·&nbsp;
    <a href="#核心能力">核心能力</a> &nbsp;·&nbsp;
    <a href="#系统架构">系统架构</a> &nbsp;·&nbsp;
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

## 系统架构

```mermaid
flowchart LR
  UI["React 19 Web UI &amp; Plugin ESM"] --> API["L4 HTTP API / MCP / Webhook"]
  API --> CHAIN["L3 核心业务链 (识别 / 订阅 / 搜索 / 整理 / 工作流)"]
  CHAIN --> C115["L2 115 网盘引擎"]
  CHAIN --> C139["L2 移动云盘引擎 (u139)"]
  CHAIN --> STRM["L2 STRM &amp; MediaInfo 引擎"]
  CHAIN --> DL["L2 下载器 (qBittorrent / Transmission)"]
  CHAIN --> MS["L2 媒体服联动 (Emby / Jellyfin / Plex)"]
  STRM --> WARP["L2 Neo-Warp 302 反代 (Emby / Jellyfin)"]
  CHAIN --> PH["L3 插件宿主 (UDS 进程隔离)"]
  API --> DB["L1 持久化层 (SQLite WAL / PostgreSQL 17)"]
```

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

启动后访问 `http://<server-ip>:3000`：
- 默认超级管理员为 `admin`。
- 未设置 `SUPERUSER_PASSWORD` 时，首次启动将生成随机强密码并写入 `/config/.initial_admin_password`（同时打印于首启日志）。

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
