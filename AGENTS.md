# AGENTS.md — MoviePilot-Neo-Go 仓库协作与工程规则

本文件供所有 AI 编码代理（Codex、Claude Code、Antigravity、Cursor 等）与协作者在修改 `4Nest/moviepilot-neo-go` 时直接遵循。完整协作规范见 `CONTRIBUTING.md`。

## 核心架构红线
1. **五层单向 DAG（强制门禁 `internal/arch_test.go`）**：
   - `L0` (`domain` / `pkg/pluginsdk` / `web`) 零 DB/HTTP 基础设施依赖；
   - `L1` (`config` / `db` / `cache` / `eventbus` / `logging` / `keylock`) 仅导 L0；
   - `L2`（能力引擎与外部网关）仅导 L0/L1 及自身子包，**严禁 L2 兄弟包互导**；
   - `L3` (`chain` / `workflow` / `scheduler`) 仅导 L0~L2；
   - `L4` (`api` / `mcp` / `cmd/*`) 可导 L0~L3。
2. **纯 Go 无 CGO**：主程序与内置插件必须保持 `CGO_ENABLED=0` 可静态构建。
3. **插件完全隔离**：`pkg/pluginsdk/` 与 `plugins/*/` **严禁导入 `internal/*`**，严禁直连宿主数据库或读取 `app.env`/站点 Cookie/网盘凭据；一律经 UDS `/host/v1/*` 能力桥通信（规范见 `docs/plugin-sdk/PLUGIN_SDK_SPEC.md`）。
4. **安全护栏**：路径操作遵循 `internal/domain/pathguard.go`；外部拉取校验 SSRF；敏感字段在前端接入 `.mp-privacy` / `.mp-privacy-media`；严禁提交任何密钥、Cookie、`.db`、`.env` 或构建产物。

## 关键构建与 UI 陷阱
- **Dockerfile Tailwind 扫描顺序红线**：`web/src/design-system/tokens.css` 依赖 `@source "../../../plugins"`，新增或修改内置插件 UI 时，`Dockerfile` Stage 1 必须在 `pnpm build` **之前** `COPY plugins/<id>/ui`，并同步更新 `Makefile` 与 `.github/workflows/ci.yml`。
- **前端设计一致性**：严格遵循 `DESIGN.md` 与 `web/src/design-system/` 原语，不硬编码裸色值；包管理仅用 `pnpm`（`web/pnpm-lock.yaml`）。
- **词法与识别门禁**：涉及 `internal/metainfo`、`internal/indexer` 或识别逻辑，必须运行 `CGO_ENABLED=0 go run ./cmd/mp-corpus bench --fail-on-gate` 且保持 0 退化。

## Git、PR 与发版纪律
- **小步原子 PR**：一个 PR 只聚焦单一主题，禁止把大规模重构、多插件新增与无关格式改动揉在同一个 PR。
- **禁止私自发版**：除非仓库管理员明确要求，**严禁迭代版本号、打 `v*` Tag、创建 GitHub Release 或为 `.github/workflows/ci.yml` 重新加上 `on.push`**。
- **提交前必须实测**：
  - Go：`CGO_ENABLED=0 go vet ./... && CGO_ENABLED=0 go test -v ./internal -run TestArchitecture && CGO_ENABLED=1 go test -race -p 4 -count=1 ./...`
  - Web：`cd web && pnpm typecheck && pnpm test && pnpm build`
