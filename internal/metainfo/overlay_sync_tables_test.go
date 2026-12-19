package metainfo

import (
	"context"
	"reflect"
	"testing"
)

func TestWordsSyncSourceTablesIsolation(t *testing.T) {
	cfg := OverlayConfig{
		CustomIdentifiers: []string{"LocalRuleA"},
		WordsSyncSources: []WordsSyncSource{
			{
				Name:    "legacy-no-tables",
				Enabled: true,
				Words:   []string{"LegacyIdentWord"},
			},
			{
				Name:    "exclude-only",
				Enabled: true,
				Tables:  []string{"excludeWords"},
				Words:   []string{"OnlyExcludePromo"},
			},
			{
				Name:    "both-tables",
				Enabled: true,
				Tables:  []string{"identifiers", "excludeWords"},
				Words:   []string{"SharedRule"},
			},
			{
				Name:    "disabled-source",
				Enabled: false,
				Tables:  []string{"identifiers"},
				Words:   []string{"DisabledRule"},
			},
		},
	}

	got := MergeCustomWords(cfg)
	want := []string{"LocalRuleA", "LegacyIdentWord", "SharedRule"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("MergeCustomWords 应仅合并未限表或含 identifiers 的启用源，got=%v want=%v", got, want)
	}

	if cfg.WordsSyncSources[0].IncludesExcludeWords() {
		t.Fatalf("旧配置无 Tables 字段时不应默认纳入 excludeWords")
	}
	if !cfg.WordsSyncSources[1].IncludesExcludeWords() || cfg.WordsSyncSources[1].IncludesIdentifiers() {
		t.Fatalf("exclude-only 源判定错误: excl=%v ident=%v", cfg.WordsSyncSources[1].IncludesExcludeWords(), cfg.WordsSyncSources[1].IncludesIdentifiers())
	}
	if !cfg.WordsSyncSources[2].IncludesExcludeWords() || !cfg.WordsSyncSources[2].IncludesIdentifiers() {
		t.Fatalf("both-tables 源应同时包含 identifiers 与 excludeWords")
	}
}

func TestDialectArchiveSkipsGenericContainerDirAsOnlyTitle(t *testing.T) {
	eng := NewEngine(ParseOptions{})
	ctx := context.Background()

	// 复现根因场景：BDMV 碎片文件名 00006.m2ts + 仅剩泛化监控根目录 Movie，严禁把 Movie 解析为片名去盲搜《电影43》
	for _, genericDir := range []string{"Movie", "Movies", "TV", "Downloads", "Download", "电影", "电视剧"} {
		pm, err := eng.Parse(ctx, "00006.m2ts", "", []string{"BDMV", genericDir}, true)
		if err != nil {
			t.Fatalf("Parse(%s) err=%v", genericDir, err)
		}
		if pm.Title != "" || pm.ENName != "" || pm.CNName != "" {
			t.Fatalf("泛化根容器名 %q 不应被解析为唯一片名，实际 title=%q en=%q cn=%q", genericDir, pm.Title, pm.ENName, pm.CNName)
		}
	}

	// 当 DirChain 含真实作品目录时仍可准确解析作品名与年份
	pmReal, err := eng.Parse(ctx, "00006.m2ts", "", []string{"Movie", "Synthetic.Film.2022.Bluray.1080i.AVC.TrueHD5.1-GRP", "BDMV"}, true)
	if err != nil {
		t.Fatalf("Parse real bluray dir err=%v", err)
	}
	if pmReal.Year != "2022" || pmReal.ENName != "Synthetic Film" {
		t.Fatalf("含真实作品目录的 BDMV 应准确解析，实际 en=%q year=%q title=%q", pmReal.ENName, pmReal.Year, pmReal.Title)
	}

	// 真实片名带年份 `Movie (2020)` 不应被误过滤
	pmNamed, err := eng.Parse(ctx, "00001.m2ts", "", []string{"Movie (2020)", "BDMV"}, true)
	if err != nil {
		t.Fatalf("Parse Movie (2020) err=%v", err)
	}
	if pmNamed.Year != "2020" || pmNamed.ENName != "Movie" {
		t.Fatalf("带年份的标准归档目录 Movie (2020) 不应被误跳过，实际 en=%q year=%q", pmNamed.ENName, pmNamed.Year)
	}
}
