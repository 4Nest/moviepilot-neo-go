# MoviePilot-Neo-Go Wiki

欢迎使用 **MoviePilot-Neo-Go** 官方文档。本项目是以 Go 单静态二进制 + React 19 打造的轻量高性能媒体自动化与多云播放引擎。

## 文档目录

| 章节 | 涵盖主题 |
| --- | --- |
| [01 · 快速部署与迁移](01-Quick-Start.md) | Docker Compose、Unraid 模板配置、SQLite 与 PostgreSQL 17 选型、初始密码获取 |
| [02 · 多云存储（115 &amp; 移动云盘）](02-Cloud-Storage-115-and-139.md) | 115 OpenAPI/Cookie 双通道、CloudGuard 防风控、`/TempStream` 多端并发播放、移动云盘 `u139` 新旧版配置与 15 天自动续期 |
| [03 · STRM 与 Neo-Warp 302 播放](03-STRM-and-Neo-Warp-302.md) | 清爽 `/redirect` URL 与 HMAC 签名、MediaInfo 预探测、Neo-Warp Emby/Jellyfin 302 反代、Emby/Plex 精准局部刷新与同步删除 |
| [04 · 订阅、分类与自动整理](04-Subscribe-and-Transfer.md) | `category.yaml` 二级分类、多版本订阅、洗版替旧、添加订阅后自动弹编辑开关、BDMV 原盘与伴生字幕处理 |
| [05 · 插件生态与 MCP 接入](05-Plugins-and-MCP.md) | `RankSubscribe`、`SeedCleaner`、`EmbyUserManager` 使用说明、插件安全模型与 `/api/v1/mcp` 个人密钥接入 |
| [06 · 安全护栏与运维排障](06-Security-and-Operations.md) | Webhook Fail-Closed、SSRF/CORS/本地目录保护、日志作用域、PostgreSQL 维护与常见问题排查 |

## 镜像与版本信息

- **代码仓库**：`https://github.com/4Nest/moviepilot-neo-go`
- **正式版镜像**：`ghcr.io/4nest/moviepilot-neo-go:latest` / `ghcr.io/4nest/moviepilot-neo-go:v1.0.0`
- **架构支持**：`linux/amd64`、`linux/arm64`
