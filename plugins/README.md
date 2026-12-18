# 官方插件独立仓库迁移说明

MoviePilot-Neo-Go 的全部官方插件源码、CI 与多架构 Release 分发包已彻底拆离至独立仓库：

- **独立插件仓库**：[`4Nest/moviepilot-neo-go-plugins`](https://github.com/4Nest/moviepilot-neo-go-plugins)
- **新版官方插件源索引**：`https://raw.githubusercontent.com/4Nest/moviepilot-neo-go-plugins/main/registry.json`

本目录仅保留 `registry.json` 与 `registry.json.sig` 两个兼容镜像索引文件，用于确保尚未升级的 `v1.0.1 ~ v1.0.4` 老版本主程序依然能够零中断验签并从独立插件仓下载安装/升级插件。
