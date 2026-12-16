package pluginhost_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
)

// TestSmartRenameRealSubprocessHookE2E 编译真实的 SmartRename 子进程插件，
// 验证宿主 Discover/Start -> 保存配置启用 -> InvokeTransferRename 跨 UDS 同步 Hook 改写 -> metainfo.ApplyTransferRenameHook 全链路。
func TestSmartRenameRealSubprocessHookE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("定位仓库根目录失败: %v", err)
	}
	tmpDir := t.TempDir()
	pluginDir := filepath.Join(tmpDir, "plugins", "SmartRename")
	if err := os.MkdirAll(filepath.Join(pluginDir, "ui", "dist"), 0o755); err != nil {
		t.Fatal(err)
	}

	binOut := filepath.Join(pluginDir, "smartrename")
	cmd := exec.Command("go", "build", "-o", binOut, "./plugins/smartrename")
	cmd.Dir = repoRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("编译 SmartRename 二进制失败: %v\n%s", err, string(out))
	}
	for _, fname := range []string{"manifest.yaml", "icon.png"} {
		data, err := os.ReadFile(filepath.Join(repoRoot, "plugins", "smartrename", fname))
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", fname, err)
		}
		if err := os.WriteFile(filepath.Join(pluginDir, fname), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "ui", "dist", "index.mjs"), []byte("export default function(){return null}"), 0o644); err != nil {
		t.Fatal(err)
	}

	store := newMemKVConfigStore()
	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:   filepath.Join(tmpDir, "plugins"),
		ConfigDir:    tmpDir,
		StartTimeout: 10 * time.Second,
		HookTimeout:  2 * time.Second,
	}, pluginhost.Capabilities{
		KV:     store,
		Config: store,
	})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	defer func() { _ = mgr.Shutdown(context.Background()) }()

	if err := mgr.StartAll(ctx); err != nil {
		t.Fatalf("StartAll 失败: %v", err)
	}

	// 1. 启用 SmartRename 并配置默认分隔符、替换词与日番分类模板
	cfgPayload, _ := json.Marshal(map[string]any{
		"enabled":          true,
		"separator":        ".",
		"separator_types":  []string{"edition", "effect", "videoCodec", "audioCodec"},
		"custom_separator": "@",
		"word_replacements": `(?i)(?<=[\W_])BluRay.REMUX(?=[\W_]) => REMUX
(?i)(?<=[\W_])HDR.DV(?=[\W_]) => DoVi.HDR
(?i)(?<=[\W_])H265(?=[\W_]) => x265
(?i)\.Atmos(?=\W) => `,
		"template_groups": "日番:{{title}} ({{year}})/Season {{season}}/{{title}} - {{season_episode}} [{{videoFormat}} {{videoCodec}}]{{fileExt}}",
	})
	st, body, _, err := mgr.InvokeAction(ctx, "SmartRename", "/config", http.MethodPost, cfgPayload, nil)
	if err != nil || st != http.StatusOK {
		t.Fatalf("保存 SmartRename 配置失败: st=%d err=%v body=%s", st, err, string(body))
	}

	// 2. 通过 metainfo.ApplyTransferRenameHook 端到端走 UDS 调用真实 SmartRename 进程（电影替换词 + 分隔符 + customization）
	movieTpl := "{{title}} ({{year}})/{{title}} ({{year}}) - {{videoFormat}} {{edition}} {{effect}} {{videoCodec}} {{audioCodec}}{% if customization %} [{{customization}}]{% endif %}{{fileExt}}"
	movieCtx := map[string]any{
		"title":         "沙丘2",
		"year":          "2024",
		"videoFormat":   "2160p",
		"edition":       "BluRay REMUX",
		"effect":        "HDR DV",
		"videoCodec":    "H265",
		"audioCodec":    "TrueHD Atmos 7.1",
		"customization": "简繁内封.特效",
		"fileExt":       ".mkv",
		"category":      "欧美电影",
		"tmdbid":        "693134",
	}
	baseRendered, err := metainfo.RenderRenamePath(movieTpl, movieCtx, "")
	if err != nil {
		t.Fatalf("初始渲染失败: %v", err)
	}
	gotMovie := metainfo.ApplyTransferRenameHook(ctx, mgr, movieTpl, movieCtx, &domain.MediaInfo{
		Title:    "沙丘2",
		Year:     "2024",
		TMDBID:   693134,
		Category: "欧美电影",
		Type:     domain.MediaTypeMovie,
	}, baseRendered, "")
	wantMovie := "沙丘2 (2024)/沙丘2 (2024) - 2160p REMUX DoVi.HDR x265 TrueHD.7.1 [简繁内封@特效].mkv"
	if gotMovie != wantMovie {
		t.Fatalf("电影 SmartRename E2E 路径不符合预期:\n got: %s\nwant: %s", gotMovie, wantMovie)
	}

	// 3. 验证二级分类模板覆盖（日番）+ 词替换叠加
	animeCtx := map[string]any{
		"title":          "药屋少女的呢喃",
		"year":           "2023",
		"season":         1,
		"season_episode": "S01E12",
		"videoFormat":    "1080p",
		"videoCodec":     "H265",
		"fileExt":        ".mkv",
		"category":       "日番",
		"tmdbid":         "220542",
	}
	gotAnime := metainfo.ApplyTransferRenameHook(ctx, mgr, "{{title}}/{{title}}{{fileExt}}", animeCtx, &domain.MediaInfo{
		Title:    "药屋少女的呢喃",
		Year:     "2023",
		TMDBID:   220542,
		Category: "日番",
		Type:     domain.MediaTypeTV,
	}, "药屋少女的呢喃/药屋少女的呢喃.mkv", "")
	wantAnime := "药屋少女的呢喃 (2023)/Season 1/药屋少女的呢喃 - S01E12 [1080p x265].mkv"
	if gotAnime != wantAnime {
		t.Fatalf("日番分类模板 E2E 路径不符合预期:\n got: %s\nwant: %s", gotAnime, wantAnime)
	}
}
