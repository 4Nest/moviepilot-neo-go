# 01 · 快速部署与迁移

## 1. Docker Compose 部署

推荐使用仓库根目录的 `docker-compose.yml`：

1. **务必设置固定 `SECRET_KEY`**：`SECRET_KEY` 不仅用于登录态 JWT，还会在未单独配置 `RESOURCE_SECRET_KEY` 时确定性派生本地 `.strm` 文件的 `/redirect` HMAC 验签密钥。若不固定，重建容器后已生成的 `.strm` 会全部报 `403`。
2. **设置 `API_TOKEN`**：供 Emby Webhook 同步删除、自动化脚本及外部只读集成使用。若留空，`/api/v1/webhook` 默认 Fail-Closed 返回 `401`。
3. **启动服务**：
   ```bash
   docker compose up -d
   docker compose logs -f moviepilot-neo
   ```

## 2. 首次登录与初始化向导

- 访问 `http://<IP>:3000`（Unraid 用户按模板端口访问，如 `:4500`）。
- 初始账号默认为 `admin`；若未配置 `SUPERUSER_PASSWORD`，请在宿主机查看 `/config/.initial_admin_password` 或容器首启日志。
- 登录后建议先完成：
  1. **设置 → 系统 / 网络**：配置 `TMDB_API_KEY`（可选代理）与时区；
  2. **设置 → 存储与目录**：配置本地存储、115 网盘或中国移动云盘（`u139`）及媒体整理目录规则；
  3. **设置 → 下载器与媒体服务器**：接入 qBittorrent（原生支持 qB 4.x 与 qB 5.x Bearer API Key）/ Transmission 及 Emby / Jellyfin / Plex。

## 3. 数据库选型（SQLite vs PostgreSQL 17）

| 场景 | 推荐引擎 | 说明 |
| --- | --- | --- |
| 常规个人媒体库（< 10,000 STRM） | **SQLite（WAL）** | 零外部依赖，开箱即用，数据文件位于 `/config/user.db` |
| 大型云盘 STRM 库（10,000+ 文件 / 高频并发播放） | **PostgreSQL 17** | 高并发读写无锁竞争，推荐与容器同机部署并开启 `pg_isready` 健康检查 |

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

## 4. Unraid 部署与旧版迁移

- **镜像地址**：`ghcr.io/4nest/moviepilot-neo-go:latest`
- **端口自动兼容**：容器入口 `/entrypoint.sh` 按优先级 `MP_NEO_PORT > NGINX_PORT > PORT`（默认 `3000`）监听端口，直接兼容原有 Unraid 模板的 `NGINX_PORT=4500` 等配置。
- **插件自动同步**：容器启动时自动比对 `/app/plugins-builtin/*/.builtin-rev`，仅在版本变化时更新内置官方插件二进制与 UI，绝不覆盖插件持久化配置与数据库。
- **从旧版 `ghcr.io/4nest/moviepilot-neo:beta` 升级**：保留原 `/config`、`/media`、`/Seed` 与 PostgreSQL 环境变量，仅替换镜像为 `ghcr.io/4nest/moviepilot-neo-go:latest` 重建容器即可。
