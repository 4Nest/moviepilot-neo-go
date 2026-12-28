package pluginhost_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

var dockerSafeTagRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func locateResolveVersionScript(t *testing.T) string {
	t.Helper()
	scriptPath, err := filepath.Abs(filepath.Join("..", "..", "scripts", "resolve_version.sh"))
	if err != nil {
		t.Fatalf("定位 scripts/resolve_version.sh 失败: %v", err)
	}
	if _, err := os.Stat(scriptPath); err != nil {
		t.Fatalf("scripts/resolve_version.sh 不存在: %v", err)
	}
	return scriptPath
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.invalid",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.invalid",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v 失败: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func initTestRepo(t *testing.T, branch string) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-b", branch)
	return dir
}

func commitFile(t *testing.T, dir, name, content, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("写入测试文件失败: %v", err)
	}
	runGit(t, dir, "add", name)
	runGit(t, dir, "commit", "-m", msg)
	return runGit(t, dir, "rev-parse", "--short", "HEAD")
}

func runResolveVersion(t *testing.T, scriptPath, repoDir string, extraEnv []string, extraArgs ...string) string {
	t.Helper()
	args := append([]string{scriptPath, "--repo-dir", repoDir}, extraArgs...)
	cmd := exec.Command("bash", args...)
	// 隔离宿主机 CI 环境变量，避免污染分支推导断言
	baseEnv := make([]string, 0, len(os.Environ())+len(extraEnv))
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GITHUB_") || strings.HasPrefix(kv, "INPUT_") || strings.HasPrefix(kv, "RESOLVE_VERSION_") {
			continue
		}
		baseEnv = append(baseEnv, kv)
	}
	cmd.Env = append(baseEnv, extraEnv...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("执行 resolve_version.sh 失败: %v\n%s", err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func normalizeExpectedPreSHA(sha string) string {
	allDigits := len(sha) > 1 && sha[0] == '0'
	for i := 0; i < len(sha) && allDigits; i++ {
		if sha[i] < '0' || sha[i] > '9' {
			allDigits = false
		}
	}
	if allDigits {
		return "g" + sha
	}
	return sha
}

func TestResolveVersionScript_AllBranches(t *testing.T) {
	scriptPath := locateResolveVersionScript(t)

	// 1. 仓库无 commit / 非 git 目录回退 dev
	nonGitDir := t.TempDir()
	if got := runResolveVersion(t, scriptPath, nonGitDir, nil); got != "dev" {
		t.Fatalf("非 git 目录期望回退 dev，实际 %q", got)
	}
	emptyRepo := initTestRepo(t, "main")
	if got := runResolveVersion(t, scriptPath, emptyRepo, nil); got != "dev" {
		t.Fatalf("无 commit 空仓期望回退 dev，实际 %q", got)
	}

	// 2. 无任何 v* tag 的仓库（如浅克隆或全新仓）回退 v0.0.0-{dev,beta}.<sha>
	noTagRepo := initTestRepo(t, "main")
	noTagSHA := normalizeExpectedPreSHA(commitFile(t, noTagRepo, "a.txt", "init", "init"))
	if got := runResolveVersion(t, scriptPath, noTagRepo, nil); got != "v0.0.0-dev."+noTagSHA {
		t.Fatalf("无 tag 仓库默认通道期望 v0.0.0-dev.%s，实际 %q", noTagSHA, got)
	}
	if got := runResolveVersion(t, scriptPath, noTagRepo, []string{
		"GITHUB_EVENT_NAME=workflow_dispatch",
		"INPUT_PUBLISH_CHANNEL=beta",
	}); got != "v0.0.0-beta."+noTagSHA {
		t.Fatalf("无 tag 仓库 beta 通道期望 v0.0.0-beta.%s，实际 %q", noTagSHA, got)
	}

	// 3. 正式 tag v1.0.15 上的精确匹配与强制 beta 通道
	repo := initTestRepo(t, "main")
	tagSHA := normalizeExpectedPreSHA(commitFile(t, repo, "a.txt", "v1.0.15", "release v1.0.15"))
	runGit(t, repo, "tag", "v1.0.15")

	// Tag ref 构建直接返回 tag
	if got := runResolveVersion(t, scriptPath, repo, []string{"GITHUB_REF=refs/tags/v1.0.16"}); got != "v1.0.16" {
		t.Fatalf("tag ref 期望 v1.0.16，实际 %q", got)
	}
	// workflow_dispatch 手动指定 release_tag 直接返回 release_tag
	if got := runResolveVersion(t, scriptPath, repo, []string{
		"GITHUB_EVENT_NAME=workflow_dispatch",
		"INPUT_PUBLISH_CHANNEL=beta",
		"INPUT_RELEASE_TAG=v1.0.15",
	}); got != "v1.0.15" {
		t.Fatalf("显式 release_tag 期望 v1.0.15，实际 %q", got)
	}
	// HEAD 恰好在 v1.0.15 上且非强制 beta 通道（如补编 latest/sha-only/本地 Makefile）返回精确正式 tag
	for _, tc := range []struct {
		name string
		env  []string
	}{
		{"local-make", nil},
		{"dispatch-latest", []string{"GITHUB_EVENT_NAME=workflow_dispatch", "INPUT_PUBLISH_CHANNEL=latest"}},
		{"dispatch-sha-only", []string{"GITHUB_EVENT_NAME=workflow_dispatch", "INPUT_PUBLISH_CHANNEL=sha-only"}},
	} {
		if got := runResolveVersion(t, scriptPath, repo, tc.env); got != "v1.0.15" {
			t.Fatalf("exact tag [%s] 期望 v1.0.15，实际 %q", tc.name, got)
		}
	}
	// HEAD 在 v1.0.15 上但强制 beta 通道推进到 v1.0.16-beta.<sha>
	if got := runResolveVersion(t, scriptPath, repo, []string{
		"GITHUB_EVENT_NAME=workflow_dispatch",
		"INPUT_PUBLISH_CHANNEL=beta",
	}); got != "v1.0.16-beta."+tagSHA {
		t.Fatalf("exact tag 强制 beta 期望 v1.0.16-beta.%s，实际 %q", tagSHA, got)
	}

	// 4. HEAD 领先于 v1.0.15（且即便中间出现预发布 tag v1.0.16-beta.1 也只按正式 tag 递增）
	_ = commitFile(t, repo, "b.txt", "feat 1", "feat 1")
	runGit(t, repo, "tag", "v1.0.16-beta.1")
	aheadSHA := normalizeExpectedPreSHA(commitFile(t, repo, "c.txt", "feat 2", "feat 2"))

	wantBeta := "v1.0.16-beta." + aheadSHA
	wantDev := "v1.0.16-dev." + aheadSHA

	if got := runResolveVersion(t, scriptPath, repo, []string{"GITHUB_REF=refs/heads/beta"}); got != wantBeta {
		t.Fatalf("beta 分支期望 %q，实际 %q", wantBeta, got)
	}
	if got := runResolveVersion(t, scriptPath, repo, []string{
		"GITHUB_EVENT_NAME=workflow_dispatch",
		"INPUT_PUBLISH_CHANNEL=beta",
	}); got != wantBeta {
		t.Fatalf("workflow_dispatch beta 期望 %q，实际 %q", wantBeta, got)
	}
	for _, tc := range []struct {
		name string
		env  []string
	}{
		{"main-ref", []string{"GITHUB_REF=refs/heads/main"}},
		{"dispatch-latest", []string{"GITHUB_EVENT_NAME=workflow_dispatch", "INPUT_PUBLISH_CHANNEL=latest"}},
		{"dispatch-sha-only", []string{"GITHUB_EVENT_NAME=workflow_dispatch", "INPUT_PUBLISH_CHANNEL=sha-only"}},
		{"local-make", nil},
	} {
		if got := runResolveVersion(t, scriptPath, repo, tc.env); got != wantDev {
			t.Fatalf("ahead of v1.0.15 [%s] 期望 %q，实际 %q", tc.name, wantDev, got)
		}
	}

	// 5. 高位数 patch（v1.0.99 -> v1.0.100-*）
	highPatchRepo := initTestRepo(t, "main")
	_ = commitFile(t, highPatchRepo, "a.txt", "v1.0.99", "release v1.0.99")
	runGit(t, highPatchRepo, "tag", "v1.0.99")
	highSHA := normalizeExpectedPreSHA(commitFile(t, highPatchRepo, "b.txt", "next", "next"))
	if got := runResolveVersion(t, scriptPath, highPatchRepo, []string{"GITHUB_REF=refs/heads/beta"}); got != "v1.0.100-beta."+highSHA {
		t.Fatalf("v1.0.99 beta 期望 v1.0.100-beta.%s，实际 %q", highSHA, got)
	}
	if got := runResolveVersion(t, scriptPath, highPatchRepo, nil); got != "v1.0.100-dev."+highSHA {
		t.Fatalf("v1.0.99 dev 期望 v1.0.100-dev.%s，实际 %q", highSHA, got)
	}

	// 6. 校验脚本产出格式同时满足 Docker tag/label 字符集与 pluginsdk.ParseSemver + 全序关系
	for _, v := range []string{"v1.0.15", wantBeta, wantDev, "v1.0.16"} {
		if !dockerSafeTagRe.MatchString(v) {
			t.Fatalf("版本号 %q 不符合 Docker tag/label 安全字符集", v)
		}
		if _, err := pluginsdk.ParseSemver(v); err != nil {
			t.Fatalf("版本号 %q 无法被 pluginsdk.ParseSemver 解析: %v", v, err)
		}
	}
	for _, pair := range [][2]string{
		{"v1.0.15", wantBeta},
		{"v1.0.15", wantDev},
		{wantBeta, "v1.0.16"},
		{wantDev, "v1.0.16"},
	} {
		cmp, err := pluginsdk.CompareSemver(pair[0], pair[1])
		if err != nil || cmp != -1 {
			t.Fatalf("期望 %q < %q，实际 cmp=%d err=%v", pair[0], pair[1], cmp, err)
		}
	}
}

func TestCoreVersionConsistency_EndToEndCompatibility(t *testing.T) {
	// 1. 裸编译默认版本号与 pluginhost 默认口径统一为 "dev" 且放行本地开发调试
	if config.AppVersion != "dev" {
		t.Fatalf("期望裸编译默认 config.AppVersion 为 dev，实际 %q", config.AppVersion)
	}
	if ok, reason := pluginsdk.IsCoreVersionCompatible(config.AppVersion, "1.0.16", ""); !ok {
		t.Fatalf("默认 dev 版本应放行本地开发调试，实际拒绝: %s", reason)
	}
	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir: filepath.Join(t.TempDir(), "plugins"),
		ConfigDir:  t.TempDir(),
	}, pluginhost.Capabilities{})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	defer mgr.Shutdown(t.Context())

	// 2. 端到端兼容性矩阵断言（对齐 Issue #481 场景）
	cases := []struct {
		coreVersion string
		minVersion  string
		wantOK      bool
	}{
		// 正式版 v1.0.15 必须拒绝依赖未发布能力（1.0.16-0 / 1.0.16）的插件
		{"v1.0.15", "1.0.16-0", false},
		{"v1.0.15", "1.0.16", false},
		// 非 tag beta/dev 预发布构建通过 1.0.16-0、拒绝正式版下界 1.0.16
		{"v1.0.16-beta.abc1234", "1.0.16-0", true},
		{"v1.0.16-dev.abc1234", "1.0.16-0", true},
		{"v1.0.16-beta.abc1234", "1.0.16", false},
		{"v1.0.16-dev.abc1234", "1.0.16", false},
		// 下一正式版 v1.0.16 同时通过 1.0.16-0 与 1.0.16
		{"v1.0.16", "1.0.16-0", true},
		{"v1.0.16", "1.0.16", true},
		// 裸编译默认值 dev 放行本地调试
		{"dev", "1.0.16-0", true},
		{"dev", "1.0.16", true},
	}
	for _, tc := range cases {
		got, reason := pluginsdk.IsCoreVersionCompatible(tc.coreVersion, tc.minVersion, "")
		if got != tc.wantOK {
			t.Errorf("IsCoreVersionCompatible(%q, %q, \"\") = %v (%s), want %v",
				tc.coreVersion, tc.minVersion, got, reason, tc.wantOK)
		}
	}
}
