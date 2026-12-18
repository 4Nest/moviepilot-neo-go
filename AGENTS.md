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
3. **插件完全隔离与独立仓库**：官方插件源码与多架构分发包已拆离至独立仓库 `4Nest/moviepilot-neo-go-plugins`（本仓 `plugins/` 仅保留兼容镜像 `registry.json(.sig)`）；`pkg/pluginsdk/` 与外部插件 **严禁导入 `internal/*`**，严禁直连宿主数据库或读取 `app.env`/站点 Cookie/网盘凭据；一律经 UDS `/host/v1/*` 能力桥通信（规范见 `docs/plugin-sdk/PLUGIN_SDK_SPEC.md`）。
4. **安全护栏**：路径操作遵循 `internal/domain/pathguard.go`；外部拉取校验 SSRF；敏感字段在前端接入 `.mp-privacy` / `.mp-privacy-media`；严禁提交任何密钥、Cookie、`.db`、`.env` 或构建产物。

## 关键构建与 UI 陷阱
- **外部插件共享 Tailwind 安全白名单**：主站 `web/src/design-system/tokens.css` 通过 `@source inline(...)` 显式保留官方/社区 ESM 插件共享的栅格与语义样式类（如 `lg:col-span-3/9`、`min-w-[540px]`），主仓 `Dockerfile` / CI 零依赖插件源码。
- **前端与插件 UI 统一规范**：严格遵循 `DESIGN.md`、`docs/UI_SPEC.md` 与 `web/src/design-system/` 原语（`Surface`、`Well`、`SectionHeader`、`MetricTile`、`SettingRow`、`ChoiceChip`、`SegmentedControl`、`DataTable`、`UnsavedChangesBar`），严禁硬编码色值、`<11px` 微字、废弃变量 `--accent`/`--accent-subtle` 或卡片套娃；包管理仅用 `pnpm`（`web/pnpm-lock.yaml`）。
- **词法与识别门禁**：涉及 `internal/metainfo`、`internal/indexer` 或识别逻辑，必须运行 `CGO_ENABLED=0 go run ./cmd/mp-corpus bench --fail-on-gate` 且保持 0 退化。

## Git、多 Agent（含 Orca Bot）协作与发版纪律
- **唯一真相源与开工必同步**：一律以 `origin/main` 为准；开始改代码、本地全测、热推 Unraid 或提交推送前，必须先 `git fetch origin --prune` 并对齐 `origin/main`（干净工作区用 `git pull --ff-only origin main`，有未提交改动用 `git pull --rebase --autostash origin main`）；推送若遇远端并发合入，自动 `rebase origin/main` 后重推，禁止脏 merge commit。
- **Orca Bot / 自动化 PR 代理隔离铁律与 4-Bot 协同分工**：
  - **单总控防冲突分工**：
    - `neo-go-reviewer`：唯一 GitHub 事件总控（Issue 合理性准入 → 派隔离 worktree 修复提 PR → 静态审查/脱敏/供应链审计/Issue 评论复核 → 并行调度 `neo-go-gatekeeper` 与 `neo-go-qa-verifier` → 全部通过后放行合并与分支清理）；
    - `neo-go-gatekeeper`：只读代码门禁专员（五层架构 DAG、`go vet`、`pkg/pluginsdk`、`-race`、NeoLex 语料门禁、前端构建、`DESIGN.md` 与工作区卫生）；
    - `neo-go-qa-verifier`：只读 Issue 实盘复测官（对照 Issue 原文与全量评论在临时 worktree 中执行黑盒/端到端/UI 渲染验收，输出 `PASS` / `PARTIAL` / `FAIL` 阻塞闸门，兼支持管理员按需点名复测任意 Issue/PR；SOP 见 `docs/qa/ISSUE_QA_VERIFICATION.md`）；
    - `neo-go-bug-finder`：按需复杂缺陷前置复现与根因定位；
    - 除 `neo-go-reviewer` 外，其余专职 Bot **严禁独立订阅 GitHub PR/Issue 事件抢跑**，全部通过总控同步派发或由管理员在对应 Chat 点名触发。
  - **禁止在主工作目录直接切分支**：所有自动修 Issue / 提 PR / 复测任务必须在独立 `git worktree` 或独立克隆目录中基于最新 `origin/main` 或目标 `headRefOid` 执行，避免踩脏主目录未提交改动；
  - **一 Issue 一 PR + 完结即清理**：同一 Issue 重做方案时先关闭旧 PR；PR 合并或复测完成后及时清理自身 worktree 与本地临时分支，不在主仓库遗留已合并僵尸分支；
  - **小步原子 PR**：一个 PR 只聚焦单一主题，禁止把大规模重构、多插件新增与无关格式改动揉在同一个 PR。
- **严禁私自发版与版本红线**：除非仓库管理员明确要求，**任何 Agent / Bot 严禁迭代版本号、打 `v*` Tag、创建 GitHub Release、推送镜像或为 `.github/workflows/ci.yml` 重新加上 `on.push`**；正式发版由管理员发起并按 `CONTRIBUTING.md` 第 7 节「发版 5 步闸门」执行（默认每次仅递增 `0.0.1` patch 位）。
- **提交前必须实测**：
  - Go：`CGO_ENABLED=0 go vet ./... && CGO_ENABLED=0 go test -v ./internal -run TestArchitecture && CGO_ENABLED=1 go test -race -p 4 -count=1 ./...`
  - Web：`cd web && pnpm typecheck && pnpm test && pnpm build`（修改过的文件同步 `eslint` 0 errors）
