## 变更类型
- [ ] `feat` 新功能
- [ ] `fix` Bug 修复
- [ ] `perf` / `refactor` 性能或重构
- [ ] `plugin` 内置插件改动
- [ ] `docs` / `chore` 文档或工程维护

## 变更说明
<!-- 简述本 PR 解决的问题与核心改动（尽量保持单 PR 单主题） -->

## 影响范围
- 后端模块：
- 前端页面 / 组件：
- 内置插件（如有新增，是否已同步 `Dockerfile` / `Makefile` / `ci.yml` / `registry.json`）：

## 本地自测清单
- [ ] 已执行 `git pull --rebase origin main` 且无无关文件夹带
- [ ] `CGO_ENABLED=0 go vet ./...` 与 `go test -v ./internal -run TestArchitecture` 通过
- [ ] 相关包 `CGO_ENABLED=1 go test -race -count=1 ...` 通过
- [ ] 涉及词法/识别/RSS：`mp-corpus bench --fail-on-gate` 通过（如不涉及可忽略）
- [ ] 涉及前端/插件 UI：`pnpm typecheck && pnpm test && pnpm build` 通过（并核查亮/暗主题与隐私模糊）
- [ ] 确认未提交凭据、数据库、日志或编译产物，未私自改动版本号 / `v*` 发版流程
