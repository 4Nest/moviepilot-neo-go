# 快速部署与数据库配置

## Docker Compose 部署

推荐使用仓库根目录的 `docker-compose.yml`：

1. **固定 `SECRET_KEY`**：`SECRET_KEY` 用于 JWT 鉴权、凭据加密，并在未单独设置 `RESOURCE_SECRET_KEY` 时确定性派生 `.strm` 文件的 `/redirect` HMAC 验签密钥。请务必在首次部署时设置为固定随机串，避免重建容器后既有 `.strm` 报 `403`。
2. **设置 `API_TOKEN`**：供 Webhook 同步删除、自动化脚本及外部只读集成使用；留空时 `/api/v1/webhook` 默认 Fail-Closed 返回 `401`。
3. **启动容器**：
   ```bash
   docker compose up -d
   docker compose logs -f moviepilot-neo
   ```

## Docker CLI 单命令部署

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

> 亦可直接替换为 Docker Hub 镜像 `4nest/moviepilot-neo-go:latest`（与 GHCR 同步构建 `linux/amd64` / `linux/arm64` 双架构）。

## 首次登录与初始化

- 启动后访问 `http://<server-ip>:3000`。
- 默认超级管理员为 `admin`；若未配置 `SUPERUSER_PASSWORD`，首次启动会在 `/config/.initial_admin_password` 生成随机强密码（同时打印于启动日志）。
- 登录后按顺序完成基础配置：
  1. **设置 → 系统 / 网络**：配置 `TMDB_API_KEY`（可选代理）与时区；
  2. **设置 → 存储与目录**：配置本地存储、115 网盘或中国移动云盘（`u139`）与整理目录规则；
  3. **设置 → 下载器与媒体服务器**：接入 qBittorrent（兼容 4.x 与 5.x Bearer API Key）/ Transmission 及 Emby / Jellyfin / Plex。

## 数据库选型（SQLite vs PostgreSQL 17）

| 场景 | 推荐后端 | 说明 |
| --- | --- | --- |
| 常规个人媒体库（< 10,000 STRM） | **SQLite（WAL）** | 零外部依赖，开箱即用，持久化于 `/config/user.db` |
| 大体量云盘 STRM 库（10,000+ 文件 / 并发播放） | **PostgreSQL 17** | 高并发读写无锁竞争，推荐同机部署并开启 `pg_isready` 健康检查 |

PostgreSQL 17 环境变量：

```env
DB_TYPE=postgresql
DB_POSTGRESQL_HOST=127.0.0.1
DB_POSTGRESQL_PORT=5432
DB_POSTGRESQL_DATABASE=moviepilot
DB_POSTGRESQL_USERNAME=moviepilot
DB_POSTGRESQL_PASSWORD=your-strong-password
DB_POSTGRESQL_SSLMODE=disable
```

## 版本升级与内置插件同步

- 拉取最新镜像并重建容器即可平滑升级，无需迁移数据库：
  ```bash
  docker compose pull && docker compose up -d
  ```
- 容器入口自动比对内置官方插件版本号，版本变更时自动同步插件二进制与 UI，保留全部插件配置与业务数据。
