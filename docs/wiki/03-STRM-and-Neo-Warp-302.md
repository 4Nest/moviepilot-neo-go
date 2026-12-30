# STRM 与 Neo-Warp 302 播放

## 1. 符合 RFC 3986 的极简 STRM 路径格式

MoviePilot-Neo-Go 为多云生成零冗余查询参数的极简 `.strm` 链接，尾部文件名统一按 RFC 3986 做全量百分号编码（空格编码为 `%20`、`[]{}()` 及中文 UTF-8 均按大写 `%XX` 编码），兼顾路径尾部容器扩展名识别与严格 URL 解析器（Yamby、Emby、Jellyfin、Infuse、curl、FFmpeg 等）100% 稳定兼容：

- **115 网盘（默认）**：
  ```text
  http://<host>:<port>/redirect/p/<pick_code>/<sig16>/<RFC3986编码文件名.mkv>
  ```
- **中国移动云盘（`u139`）**：
  ```text
  http://<host>:<port>/redirect/s/u139/f/<file_id>/<sig16>/<RFC3986编码文件名.mkv>
  ```
- **115 分享直挂**：
  ```text
  http://<host>:<port>/redirect/share/<share_code>/<file_id>/<sig16>/<RFC3986编码文件名.mkv>
  ```

所有路径均带 16 位 HMAC-SHA256 签名（由 `RESOURCE_SECRET_KEY` 或 `SECRET_KEY` 确定性派生），防未授权枚举。在 **云盘与 STRM → 参数设置** 支持自定义模板变量（`{{redirect_base}}`、`{{filename}}`、`{{pick_code}}`、`{{file_id}}`、`{{storage}}`、`{{sig}}` 等）与存量 `.strm` 保 `mtime` 无感重写（不触发 Emby 全库重扫）。

## 2. STRM 扫描与防误删保护

在 **云盘与 STRM → STRM 维护** 可管理自动继承的目录映射与自定义多云映射，支持三种扫描模式：
- **增量生成**：仅补充新增云端文件，跳过已有 `.strm`。
- **覆写重建**：按最新模板重写目录内 `.strm`。
- **同步清孤儿（`sync_clean`）**：对比云端目录清单清理已失效的本地孤儿 `.strm`。
- **目录树同步（`directory_tree`）**：走 115 官方 `files/export_dir` 导出接口（`POST file_ids=<cid>&target=U_1_0` → 轮询 `export_id` → 下载 UTF-16 目录树 → 按路径回填 `pick_code`）一次性取得整棵目录树后批量写 `.strm`，不再逐目录 `ListDir`。受 115 限制：同一时刻只允许一个导出任务、不可中止、空目录不导出。`strm_sync_mode` 可把手动生成的默认模式设为 `directory_tree`；`strm_num_threads`（默认 8）控制目录树模式写入并发。同时补齐 `.3gp`/`.asf`/`.tp`/`.f4v` 等 115 常见视频扩展名。注意：`directory_tree` 依赖 `cloud_file_cache` 已有索引按路径回填 FileID，未命中索引的路径将跳过并计错。
  - **防误删铁闸**：本轮扫描只要出现任意目录列举错误（风控/超时/网络异常）或上下文取消，将立即自动跳过 `sync_clean` 并记录告警；多条映射共享/嵌套同一本地 `strmRoot` 时，汇总全量有效清单后再统一清理，绝不误删健康 `.strm`。
- **按 Emby 服务器作用域**：**STRM 维护**页的「STRM 目标 Emby 服务器」选择器会把概览、记录、生成与死链巡检/清理限定在所选服务器对应的映射根目录；映射可显式配置 `emby_server`（未配置的归属首台启用的非 `strm_only` 媒体服务器）。在 **设置 → 媒体服务器** 勾选「仅作为 STRM / 302 目标（不参与下载整理）」（`strm_only: true`）后，该服务器仍可被 STRM 与 Neo-Warp 显式指向，但自动整理刷新、订阅库判重、媒体库快照同步与自动删片 Webhook 都会跳过它。
- **STRM 同步过滤参数**：STRM 设置支持 `strm_filter.exclude_words`（文件名/路径子串屏蔽词，不区分大小写）、`strm_filter.blacklist` / `strm_filter.whitelist`（正则，白名单非空时只保留命中项）、`strm_filter.min_size_mb` / `strm_filter.max_size_mb`（文件体积上下限，0=不限）。命中过滤的云端文件不生成 `.strm`，生成进度中以 `skipped_filtered` 计数。
- **STRM 删除熔断**：`U115StrmConfig.strm_delete_fuse` 支持 `delete_fuse_enabled`、`delete_fuse_max_count`（默认 50）、`delete_fuse_max_percent`（默认 5.0）、`delete_fuse_mode`（`both`/`count`/`percent`/`off`，默认 both）。`sync_clean` 与死链清理先收集待删候选再按阈值判断：单轮待删文件数超 50 **且** 占比超 5% 时本轮不删任何文件，生成状态 `delete_fuse_tripped=true` 并写 `last_error`，需人工确认后再重跑。

## 3. MediaInfo 5ms 预探测（0 次 ffprobe 秒开）

- **本地整理入库阶段**：上传至 115 / 移动云盘前，先在本地 5ms 读取文件头提取完整视频/音频/内封字幕流元数据写入 `strm_mediainfo_cache`。
- **存量补全**：后台低优先级巡检可为存量 115 与 `u139` `.strm` 自动补全 MediaInfo。
- **Neo-Warp 播放注入**：Emby / Jellyfin 请求 `PlaybackInfo` 时直接注入缓存的 `MediaStreams` 与 `DirectPlay` 策略，彻底跳过慢速云端 `ffprobe` 实现秒开起播。

## 4. Neo-Warp 302 播放反代（Emby / Jellyfin）

> 架构红线：Neo-Warp 仅反代 **Emby / Jellyfin**，严禁反代 Plex（Plex 仅做精准局部刷新与库查重，如需 Plex 播放 `.strm` 请配合专用第三方 STRM 代理）。

在 **云盘与 STRM → 302 反代** 配置上游 Emby/Jellyfin 地址与反代端口（默认 `:8097`）：
- **多实例反代**：`NeoWarpConfig.instances[]` 支持配置多台 Emby/Jellyfin/绿联实例，每台各自设置 `id`、`listen_addr`、`server_name`、`server_type`、`upstream_url`，共享秒开/预热/缓存/过滤策略并各自独立监听、独立 302。多个启用实例必须填写唯一的 `server_name`；未配置 `instances` 时旧的单实例 `listen_addr` / `upstream_url` 字段继续兼容。
- **两级预热**：支持详情页 T-3s 预热当前片源直链、播放尾声 T-180s 预热下一集直链；同时兼容 115 多端分身模式按设备分桶命中缓存，避免重复请求。
- **提前续期折叠**：缓存进入临期 120s 窗口时通过 `singleflight` 折叠并发 Range 后台静默续期，杜绝风控风暴。
- **同端口零报错热重启**：修改参数后先校验配置、显式关闭旧 listener 再重新监听，同端口热重载秒级完成。

## 5. 媒体服务器刷新与双向同步删除

- **精准局部刷新（3 秒防抖）**：入库或删除文件时仅向 Emby / Jellyfin 发送变更路径通知（`Created` / `Modified` / `Deleted` 自动合并收敛）并自动校验路径是否命中已配置媒体库根目录；向 Plex 仅刷新最长前缀匹配分区。
- **Emby 双向同步删除**：通过 **云盘与 STRM → 同步删除** 配置 Webhook（支持 `Emby` 原生删除事件或 Scripter-X），可选「仅删本地 STRM」「待确认审批队列」「自动同时删云端源文件」三种模式，完整支持 115 与移动云盘（且严格保护 `.srt`/`.ass`/`.nfo` 伴生文件不被绕过删除）。
