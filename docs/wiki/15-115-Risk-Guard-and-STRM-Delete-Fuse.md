# 115 风控保护与 STRM 删除熔断

## 115 风控状态与告警

- 115 API 返回 `errno=911`（也见 `captcha_911`、`验证账号弹窗被拦截`）代表账号级 911 风控验证，不是普通限流：
  `is115Risk911Code` 识别后调用 `note115Risk911` → `CloudGuardState.Risk911=true` + `TripGuard911` 冻结 P1/P2（24h 强制态，人工 `ResetGuard` 解除）。
- 首次触发发送 `MType=115风控` 卡片通知：`🚨 115 触发 911 风控 · 115` / `📌 状态：触发 911 风控验证` / `💡 建议：请打开 115 App 点击任意文件夹人工解除风控，或重新扫码登录`。
- `/api/v1/cloud/guard` 暴露 `state=risk_911`、`risk_911`、`risk_911_at`、`risk_911_hint`；`CloudGuardState` 同步带 `Risk911/Risk911At/Risk911Hint`。
- `RecordCookieAuthExpired` 首次转态调用 `notify115CookieAuthExpired`，发 `115风控` 分类通知。`IsGlobalGuardActive` 同时尊重 `guardRisk911`。
- 识别点统一铺在 115 Cookie/OpenAPI 错误分类处（`isCookieAuthExpiredCode` / `isCookieRateLimitCode` 之前）以及 OpenAPI JSON error code 分支。

## STRM 删除熔断

- `U115StrmConfig.strm_delete_fuse`：`delete_fuse_enabled`、`delete_fuse_max_count`（默认 50）、`delete_fuse_max_percent`（默认 5.0）、`delete_fuse_mode`（`both` / `count` / `percent` / `off`，默认 both）。
- `sync_clean` 与死链清理先收集待删候选，再按阈值判断：单轮待删文件数超 50 且 占比超 5% 时本轮不删任何文件，生成状态 `delete_fuse_tripped=true` 并写 `last_error`，需人工确认后再重跑。
- 触发阈值判断后跳过整轮删除，避免网盘异常/掉盘导致误清本地媒体库。
