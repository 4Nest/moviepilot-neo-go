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
- **Orca Bot / 自动化 PR 代理隔离铁律与精简协同分工（防重复劳动）**：
  - **单总控 + 确定性脚本替代门禁 Bot**：
    - `neo-go-reviewer`：唯一 GitHub 事件总控（`--runs-in new --results-to chat` 每事件独立短会话 + `~/.orca/shared/neo-pr-seen.sh` 同 SHA 首轮短路防重审 → 极简准入 → 派隔离 worktree 修复提 PR → 核验 PR 的 `pr_gate.sh` 摘要与 diff/安全/脱敏 → 按需通过 `--chat new` 分级派发实机验收 → 合并前先删 `watch-pr` 并清分支）；禁止向其他 Bot 发送碎问 `question`，所有派发走单次自包含 `handoff`；
    - **本地路径门禁由脚本单遍承担（`bash scripts/pr_gate.sh origin/main`）**：Fix Worker 开发期仅跑目标单测 `-run TestXxx`，提 PR 前**只运行唯一一次 `bash scripts/pr_gate.sh origin/main`** 并将 `GATE PASS` 摘要贴入 PR 正文；该脚本已完整覆盖 `TestArchitecture`、`go vet`、`go build`、受影响包 `-race` 及前端 `tsc`/定向 `vitest`/`vite build`，**严禁 Worker 在 `pr_gate.sh` 前后再重复拆跑上述任何命令**，亦不再调度已退役的 `neo-go-gatekeeper`；全仓测试交给 GitHub Actions CI；
    - `neo-go-qa-verifier`：按需 PVE `neo-test` 实机验收（绝不重复跑 `go vet`/`go test`/`tsc`/`vitest`/`pr_gate.sh`；按改动面增量构建部署：纯 Go 免编前端、纯前端免编 Go 免重启容器；无 Schema 变更仅跑 `neo-sim-reset` 轻量复位），按分级执行：`Tier 0`（文档/纯测试/轻样式/单测已充分证明的小修）免派 QA、`Tier 1`（常规功能/Bug）定向实机验证 PR AC、`Tier 2`（整理/下载/订阅/STRM/PG 迁移/安全/跨仓插件）执行全链路 + 有限发散 QA；非阻塞旁支瑕疵记建议不整单打回；
    - `neo-go-bug-finder`：仅按需点名激活（疑难/模糊 Bug 根因定位或大模块双模型互盲狩猎，依托 `known-bugs-ledger.md` 免考古去重、`verify_manifests.py` 同包批量 `-race` 校验及 Stage 3 高风险限幅门控）；明确 Bug 直接派修复，不前置重复调研；
    - **派发 Worker 自动跟随当前 Bot 模型（不写死、防偷跑默认模型）**：Orca `worker-start` 不继承调用方 Bot 的模型，省略 `--model` 会静默回落到 provider 默认模型（如 `gemini-4-neon-high`）。除非用户显式指定其他模型或复用 `--terminal`，所有 Bot 调用 `orca orchestration worker-start` 必须动态附带 `$("$HOME/.orca/shared/orca-self-model-flags.sh")`，使派发 Worker 与当前 Bot 会话模型和 effort 保持一致；
    - 除 `neo-go-reviewer` 外，其余 Bot **严禁独立订阅 GitHub PR/Issue 事件抢跑**。
  - **禁止在主工作目录直接切分支**：所有自动修 Issue / 提 PR / 复测任务必须在独立 `git worktree` 或独立克隆目录中基于最新 `origin/main` 或目标 `headRefOid` 执行，避免踩脏主目录未提交改动；
  - **一 Issue 一 PR + 完结即清理**：同一 Issue 重做方案时先关闭旧 PR；PR 合并或复测完成后及时清理自身 worktree 与本地临时分支，不在主仓库遗留已合并僵尸分支；
  - **小步原子 PR**：一个 PR 只聚焦单一主题，禁止把大规模重构、多插件新增与无关格式改动揉在同一个 PR。
- **严禁私自发版与版本红线**：除非仓库管理员明确要求，**任何 Agent / Bot 严禁迭代版本号、打 `v*` Tag、创建 GitHub Release、推送镜像或为 `.github/workflows/ci.yml` 重新加上 `on.push`**；正式发版由管理员发起并按 `CONTRIBUTING.md` 第 7 节「发版 5 步闸门」执行（默认每次仅递增 `0.0.1` patch 位）。
- **提交前实测（优先一键路径门禁，拒绝重复全量空转）**：
  - 常规 PR：`bash scripts/pr_gate.sh origin/main`（自动执行脱敏扫描、架构 DAG、`go vet`、受影响包 `-race`、按路径触发 `mp-corpus`/`pkg/pluginsdk`/`web` 定向单测与构建）；
  - 正式发版前全量门禁：`CGO_ENABLED=0 go vet ./... && CGO_ENABLED=1 go test -race -p 4 -count=1 ./...` + `cd web && pnpm typecheck && pnpm test && pnpm build`。
