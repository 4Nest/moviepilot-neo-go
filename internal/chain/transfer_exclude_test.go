package chain

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type stubExcludeConfigReader struct {
	vals map[string]any
}

func (s *stubExcludeConfigReader) GetConfig(_ context.Context, key string) (any, bool, error) {
	v, ok := s.vals[key]
	return v, ok, nil
}

func TestParseTransferExcludeWords(t *testing.T) {
	// 1. 多行文本保留注释过滤、去重与正则量词逗号
	gotMultiline := ParseTransferExcludeWords("# 注释\nSample\n  ^Extras$  \nfoo{1,3}\nSample\n\n# 另一条")
	wantMultiline := []string{"Sample", "^Extras$", "foo{1,3}"}
	if !reflect.DeepEqual(gotMultiline, wantMultiline) {
		t.Fatalf("多行解析不匹配: got=%v want=%v", gotMultiline, wantMultiline)
	}

	// 2. 单行逗号/中文逗号分隔同时保留 `{1,3}` 内逗号
	gotComma := ParseTransferExcludeWords("sample, trailer，promo{1,3}, [a,b]clip")
	wantComma := []string{"sample", "trailer", "promo{1,3}", "[a,b]clip"}
	if !reflect.DeepEqual(gotComma, wantComma) {
		t.Fatalf("单行逗号解析不匹配: got=%v want=%v", gotComma, wantComma)
	}

	// 3. []any 切片兼容
	gotSlice := ParseTransferExcludeWords([]any{"NCOP", "#ignore", "NCED", 123, "NCOP"})
	wantSlice := []string{"NCOP", "NCED"}
	if !reflect.DeepEqual(gotSlice, wantSlice) {
		t.Fatalf("[]any 解析不匹配: got=%v want=%v", gotSlice, wantSlice)
	}
}

func TestTransferExcludeMatcher_RegexFallbackAndRelativeMatching(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	matcher := CompileTransferExcludeMatcher([]string{
		"Sample",
		"^Extras$",
		`(?i)promo[\._-]cut`,
		"[unclosed-bad-regex",
		"Movie", // 用来验证 rootPath 自身的 Movie 段绝不会被误命中
	}, logger)

	if !strings.Contains(logBuf.String(), "整理屏蔽词正则语法无效") {
		t.Fatalf("非法正则应记录 Warn 日志并降级，实际日志=%q", logBuf.String())
	}

	root := "/mnt/media/Download/Movie"

	cases := []struct {
		name     string
		path     string
		wantHit  bool
		wantRule string
	}{
		{
			name:     "文件名命中关键字（大小写不敏感）",
			path:     filepath.Join(root, "Synthetic.Film.2022", "Synthetic.Film.2022.sample.mkv"),
			wantHit:  true,
			wantRule: "Sample",
		},
		{
			name:     "相对子目录段精确命中正则",
			path:     filepath.Join(root, "Synthetic.Film.2022", "Extras", "MakingOf.mkv"),
			wantHit:  true,
			wantRule: "^Extras$",
		},
		{
			name:     "BDMV 原盘根目录名命中正则",
			path:     filepath.Join(root, "Synthetic.Film.2022.Promo-Cut.Bluray"),
			wantHit:  true,
			wantRule: `(?i)promo[\._-]cut`,
		},
		{
			name:     "非法正则降级字面量包含仍生效",
			path:     filepath.Join(root, "Test.[UNCLOSED-BAD-REGEX].mkv"),
			wantHit:  true,
			wantRule: "[unclosed-bad-regex",
		},
		{
			name:    "rootPath 前缀含 Movie 但目标与相对路径不含时绝不误伤",
			path:    filepath.Join(root, "Synthetic.Film.2022", "Synthetic.Film.2022.1080p.mkv"),
			wantHit: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hit, rule := matcher.Match(tc.path, root)
			if hit != tc.wantHit {
				t.Fatalf("Match(%q) hit=%v rule=%q, wantHit=%v", tc.path, hit, rule, tc.wantHit)
			}
			if tc.wantHit && rule != tc.wantRule {
				t.Fatalf("Match(%q) rule=%q, want %q", tc.path, rule, tc.wantRule)
			}
		})
	}
}

func TestLoadTransferExcludeMatcher_MergesDBEnvSyncAndInvalidatesOnChange(t *testing.T) {
	ctx := context.Background()
	t.Setenv("TRANSFER_EXCLUDE_WORDS", "EnvBlockedWord")

	cfg := &stubExcludeConfigReader{
		vals: map[string]any{
			"TransferExcludeWords": []string{"DBBlockedWord"},
			"WordsSyncSources": []metainfo.WordsSyncSource{
				{
					Name:    "ident-only",
					Enabled: true,
					Tables:  []string{"identifiers"},
					Words:   []string{"ShouldNotExclude"},
				},
				{
					Name:    "exclude-enabled",
					Enabled: true,
					Tables:  []string{"excludeWords"},
					Words:   []string{"SyncedExcludeWord"},
				},
				{
					Name:    "exclude-disabled",
					Enabled: false,
					Tables:  []string{"excludeWords"},
					Words:   []string{"DisabledExcludeWord"},
				},
			},
		},
	}

	m1 := LoadTransferExcludeMatcher(ctx, cfg)
	if hit, _ := m1.Match("/dl/DBBlockedWord.mkv", "/dl"); !hit {
		t.Fatalf("应命中 DB TransferExcludeWords")
	}
	if hit, _ := m1.Match("/dl/EnvBlockedWord.mkv", "/dl"); !hit {
		t.Fatalf("应命中环境变量 TRANSFER_EXCLUDE_WORDS")
	}
	if hit, _ := m1.Match("/dl/SyncedExcludeWord.mkv", "/dl"); !hit {
		t.Fatalf("应命中 WordsSyncSources(excludeWords)")
	}
	if hit, _ := m1.Match("/dl/ShouldNotExclude.mkv", "/dl"); hit {
		t.Fatalf("仅勾选 identifiers 的同步源不应污染整理屏蔽词")
	}
	if hit, _ := m1.Match("/dl/DisabledExcludeWord.mkv", "/dl"); hit {
		t.Fatalf("禁用的同步源不应生效")
	}

	// 动态修改配置后必须零重启失效并生效新规则
	cfg.vals["TransferExcludeWords"] = []string{"HotReloadedWord"}
	m2 := LoadTransferExcludeMatcher(ctx, cfg)
	if hit, _ := m2.Match("/dl/HotReloadedWord.mkv", "/dl"); !hit {
		t.Fatalf("修改配置后新屏蔽词应立即生效")
	}
	if hit, _ := m2.Match("/dl/DBBlockedWord.mkv", "/dl"); hit {
		t.Fatalf("移除旧屏蔽词后不应再命中")
	}
}

func TestTransferChainExecute_BlocksSingleBDMVStreamFile(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	bdRoot := filepath.Join(tmp, "dl", "Synthetic.Film.2022.Bluray.1080i.AVC.TrueHD5.1-GRP")
	streamFile := filepath.Join(bdRoot, "BDMV", "STREAM", "00006.m2ts")
	if err := os.MkdirAll(filepath.Dir(streamFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bdRoot, "BDMV", "index.bdmv"), []byte("INDX0200"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(streamFile, []byte("m2ts-payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	libRoot := filepath.Join(tmp, "lib")
	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{LocalRoot: libRoot},
	})
	rel, err := domain.NewMediaRelPath("外语电影/Synthetic Film (2022)/Synthetic Film (2022).m2ts")
	if err != nil {
		t.Fatal(err)
	}
	out, execErr := tc.Execute(ctx, TransferTask{
		SrcStorage:   "local",
		SrcPath:      streamFile,
		DestStorage:  "local",
		DestRoot:     libRoot,
		MediaRelPath: rel,
		Mode:         TransferModeLocalCopy,
		Media:        &domain.MediaInfo{Title: "Synthetic Film", Year: "2022", Type: domain.MediaTypeMovie},
	})
	if execErr == nil {
		t.Fatalf("TransferChain.Execute 应硬拦截 BDMV/STREAM 单文件拆散整理，实际成功 out=%+v", out)
	}
	if !strings.Contains(execErr.Error(), "蓝光原盘（BDMV）内部文件") {
		t.Fatalf("错误信息应明确提示 BDMV 内部文件拦截，实际=%v", execErr)
	}
	destFile := filepath.Join(libRoot, filepath.FromSlash(rel.String()))
	if _, statErr := os.Stat(destFile); !os.IsNotExist(statErr) {
		t.Fatalf("被拦截的 BDMV 内部 m2ts 不得写入目标库: %s", destFile)
	}
}
