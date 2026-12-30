package domain

import "testing"

func TestMonitorTypeSemantics(t *testing.T) {
	// 核查既有前端(settingsTypes.ts)与后端(routes_transfer_download.go)：
	// 有效模式仅 ''(不整理) / downloader / monitor / manual / all，不存在将 "none" 视为允许手动整理的逻辑；
	// "none" 与 "disabled" / "off" 统一作为显式关闭/禁用语义处理。
	cases := []struct {
		raw            string
		forTransfer    bool
		forDownloader  bool
		forMonitorScan bool
		forManual      bool
	}{
		{raw: "", forTransfer: true, forDownloader: true, forMonitorScan: false, forManual: false},
		{raw: "downloader", forTransfer: true, forDownloader: true, forMonitorScan: false, forManual: false},
		{raw: "monitor", forTransfer: true, forDownloader: true, forMonitorScan: true, forManual: false},
		{raw: " MONITOR ", forTransfer: true, forDownloader: true, forMonitorScan: true, forManual: false},
		{raw: "all", forTransfer: true, forDownloader: true, forMonitorScan: true, forManual: false},
		{raw: "manual", forTransfer: true, forDownloader: false, forMonitorScan: false, forManual: true},
		{raw: "disabled", forTransfer: false, forDownloader: false, forMonitorScan: false, forManual: false},
		{raw: "off", forTransfer: false, forDownloader: false, forMonitorScan: false, forManual: false},
		{raw: "none", forTransfer: false, forDownloader: false, forMonitorScan: false, forManual: false},
		{raw: " NONE ", forTransfer: false, forDownloader: false, forMonitorScan: false, forManual: false},
	}
	for _, tc := range cases {
		if got := IsDirectoryRuleEnabledForTransfer(tc.raw); got != tc.forTransfer {
			t.Errorf("IsDirectoryRuleEnabledForTransfer(%q) = %v, want %v", tc.raw, got, tc.forTransfer)
		}
		if got := IsDownloaderMonitorType(tc.raw); got != tc.forDownloader {
			t.Errorf("IsDownloaderMonitorType(%q) = %v, want %v", tc.raw, got, tc.forDownloader)
		}
		if got := IsDirectoryMonitorScanEnabled(tc.raw); got != tc.forMonitorScan {
			t.Errorf("IsDirectoryMonitorScanEnabled(%q) = %v, want %v", tc.raw, got, tc.forMonitorScan)
		}
		if got := IsDirectoryMonitorType(tc.raw); got != tc.forMonitorScan {
			t.Errorf("IsDirectoryMonitorType(%q) = %v, want %v", tc.raw, got, tc.forMonitorScan)
		}
		if got := IsManualMonitorType(tc.raw); got != tc.forManual {
			t.Errorf("IsManualMonitorType(%q) = %v, want %v", tc.raw, got, tc.forManual)
		}
	}
}

func TestAppendDownloadSubdirs_SwitchMatrixAndDedup(t *testing.T) {
	cases := []struct {
		name     string
		base     string
		mType    MediaType
		cat      string
		useType  bool
		useCat   bool
		wantPath string
	}{
		{
			name:     "both_disabled_keeps_base_verbatim",
			base:     "/Media1/Downloads/",
			mType:    MediaTypeTV,
			cat:      "国漫",
			useType:  false,
			useCat:   false,
			wantPath: "/Media1/Downloads/",
		},
		{
			name:     "type_only_tv",
			base:     "/Media1/Downloads",
			mType:    MediaTypeTV,
			cat:      "国漫",
			useType:  true,
			useCat:   false,
			wantPath: "/Media1/Downloads/电视剧",
		},
		{
			name:     "type_only_movie_with_trailing_slash",
			base:     "/Media1/Downloads/",
			mType:    MediaTypeMovie,
			cat:      "华语电影",
			useType:  true,
			useCat:   false,
			wantPath: "/Media1/Downloads/电影",
		},
		{
			name:     "category_only",
			base:     "/Media1/Downloads",
			mType:    MediaTypeTV,
			cat:      "日番",
			useType:  false,
			useCat:   true,
			wantPath: "/Media1/Downloads/日番",
		},
		{
			name:     "both_enabled",
			base:     "/Media1/Downloads",
			mType:    MediaTypeTV,
			cat:      "国漫",
			useType:  true,
			useCat:   true,
			wantPath: "/Media1/Downloads/电视剧/国漫",
		},
		{
			name:     "both_enabled_empty_category",
			base:     "/Media1/Downloads",
			mType:    MediaTypeMovie,
			cat:      "",
			useType:  true,
			useCat:   true,
			wantPath: "/Media1/Downloads/电影",
		},
		{
			name:     "category_only_empty_category_keeps_base",
			base:     "/Media1/Downloads",
			mType:    MediaTypeMovie,
			cat:      "   ",
			useType:  false,
			useCat:   true,
			wantPath: "/Media1/Downloads",
		},
		{
			name:     "unknown_media_type_does_not_append_type",
			base:     "/Media1/Downloads",
			mType:    MediaTypeUnknown,
			cat:      "国漫",
			useType:  true,
			useCat:   true,
			wantPath: "/Media1/Downloads/国漫",
		},
		{
			name:     "nested_category_with_same_leading_type_deduped",
			base:     "/Media1/Downloads",
			mType:    MediaTypeMovie,
			cat:      "电影/华语电影",
			useType:  true,
			useCat:   true,
			wantPath: "/Media1/Downloads/电影/华语电影",
		},
		{
			name:     "nested_category_distinct_from_type",
			base:     "/Media1/Downloads",
			mType:    MediaTypeTV,
			cat:      "动漫/日韩动漫",
			useType:  true,
			useCat:   true,
			wantPath: "/Media1/Downloads/电视剧/动漫/日韩动漫",
		},
		{
			name:     "base_already_ends_with_type_dedups_type",
			base:     "/Media1/Downloads/电视剧",
			mType:    MediaTypeTV,
			cat:      "国漫",
			useType:  true,
			useCat:   true,
			wantPath: "/Media1/Downloads/电视剧/国漫",
		},
		{
			name:     "base_already_ends_with_type_and_category_dedups_both",
			base:     "/Media1/Downloads/电视剧/国漫",
			mType:    MediaTypeTV,
			cat:      "国漫",
			useType:  true,
			useCat:   true,
			wantPath: "/Media1/Downloads/电视剧/国漫",
		},
		{
			name:     "base_already_ends_with_category_dedups_category",
			base:     "/Media1/Downloads/国漫",
			mType:    MediaTypeTV,
			cat:      "国漫",
			useType:  false,
			useCat:   true,
			wantPath: "/Media1/Downloads/国漫",
		},
		{
			name:     "posix_root_path",
			base:     "/",
			mType:    MediaTypeMovie,
			cat:      "华语电影",
			useType:  true,
			useCat:   true,
			wantPath: "/电影/华语电影",
		},
		{
			name:     "windows_drive_path",
			base:     `D:\Downloads`,
			mType:    MediaTypeTV,
			cat:      "国漫",
			useType:  true,
			useCat:   true,
			wantPath: `D:\Downloads\电视剧\国漫`,
		},
		{
			name:     "windows_drive_path_with_trailing_backslash",
			base:     `D:\Downloads\`,
			mType:    MediaTypeMovie,
			cat:      "华语电影",
			useType:  true,
			useCat:   true,
			wantPath: `D:\Downloads\电影\华语电影`,
		},
		{
			name:     "windows_drive_root",
			base:     `D:\`,
			mType:    MediaTypeTV,
			cat:      "日番",
			useType:  true,
			useCat:   true,
			wantPath: `D:\电视剧\日番`,
		},
		{
			name:     "windows_unc_path",
			base:     `\\NAS\Downloads`,
			mType:    MediaTypeTV,
			cat:      "国漫",
			useType:  true,
			useCat:   true,
			wantPath: `\\NAS\Downloads\电视剧\国漫`,
		},
		{
			name:     "windows_dedup_existing_tail",
			base:     `D:\Downloads\电视剧`,
			mType:    MediaTypeTV,
			cat:      "国漫",
			useType:  true,
			useCat:   true,
			wantPath: `D:\Downloads\电视剧\国漫`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := AppendDownloadSubdirs(tc.base, tc.mType, tc.cat, tc.useType, tc.useCat)
			if got != tc.wantPath {
				t.Fatalf("AppendDownloadSubdirs(%q, %q, %q, %v, %v) = %q, want %q",
					tc.base, tc.mType, tc.cat, tc.useType, tc.useCat, got, tc.wantPath)
			}
		})
	}
}

func TestAppendDownloadSubdirs_SecurityGuards(t *testing.T) {
	maliciousCategories := []string{
		"../etc",
		"../../etc/passwd",
		"a/../b",
		"..",
		".",
		"...",
		"/etc/passwd",
		"国漫/",
		"a//b",
		`a\b`,
		`..\etc`,
		"C:/Windows",
		"cat:bad",
		"cat*bad",
		"cat?bad",
		"cat\x00bad",
		"cat\nbad",
		"cat\tbad",
		"a/b/c/d/e",
	}

	for _, badCat := range maliciousCategories {
		gotCatOnly := AppendDownloadSubdirs("/downloads", MediaTypeTV, badCat, false, true)
		if gotCatOnly != "/downloads" {
			t.Fatalf("恶意分类 %q (仅开分类) 应被拦截回退 /downloads，实际=%q", badCat, gotCatOnly)
		}
		gotBoth := AppendDownloadSubdirs("/downloads", MediaTypeTV, badCat, true, true)
		if gotBoth != "/downloads/电视剧" {
			t.Fatalf("恶意分类 %q (双开) 应仅保留合法类型段 /downloads/电视剧，实际=%q", badCat, gotBoth)
		}
	}

	maliciousTypes := []MediaType{
		"../etc",
		"a/b",
		`a\b`,
		"/etc",
		"电影\x00",
		"custom_unknown",
	}
	for _, badType := range maliciousTypes {
		got := AppendDownloadSubdirs("/downloads", badType, "", true, false)
		if got != "/downloads" {
			t.Fatalf("非法媒体类型 %q 不应被拼接，实际=%q", badType, got)
		}
	}
}

func TestResolveDownloadDirFromRules(t *testing.T) {
	rules := []any{
		map[string]any{
			"name":                     "已禁用高优规则",
			"enabled":                  false,
			"priority":                 0,
			"monitor_type":             "downloader",
			"download_path":            "/disabled",
			"download_type_folder":     true,
			"download_category_folder": true,
		},
		map[string]any{
			"name":                     "仅手动规则",
			"priority":                 0,
			"monitor_type":             "manual",
			"download_path":            "/manual",
			"download_type_folder":     true,
			"download_category_folder": true,
		},
		map[string]any{
			"name":          "默认平铺通用规则",
			"priority":      10,
			"monitor_type":  "downloader",
			"download_path": "/downloads/default",
		},
		map[string]any{
			"name":                     "剧集分目录规则",
			"priority":                 5,
			"monitor_type":             "downloader",
			"media_type":               "电视剧",
			"download_path":            "/downloads/tv",
			"download_type_folder":     true,
			"download_category_folder": true,
		},
		map[string]any{
			"name":                     "日番仅分类规则",
			"priority":                 1,
			"monitor_type":             "downloader",
			"media_type":               "电视剧",
			"media_category":           "日番",
			"download_path":            "/downloads/anime",
			"download_type_folder":     false,
			"download_category_folder": true,
		},
	}

	// 1. 电影落入默认平铺通用规则（缺省 download_type_folder / download_category_folder 均为 false）
	if got := ResolveDownloadDirFromRules(rules, MediaTypeMovie, "华语电影"); got != "/downloads/default" {
		t.Fatalf("默认关闭开关应保持原 download_path=/downloads/default，实际=%q", got)
	}
	// 2. 国漫命中「剧集分目录规则」（双开）
	if got := ResolveDownloadDirFromRules(rules, MediaTypeTV, "国漫"); got != "/downloads/tv/电视剧/国漫" {
		t.Fatalf("剧集分目录规则应返回 /downloads/tv/电视剧/国漫，实际=%q", got)
	}
	// 3. 日番命中更高特异度「日番仅分类规则」（仅开二级分类）
	if got := ResolveDownloadDirFromRules(rules, MediaTypeTV, "日番"); got != "/downloads/anime/日番" {
		t.Fatalf("日番仅分类规则应返回 /downloads/anime/日番，实际=%q", got)
	}
	// 4. 未知媒体类型不误跳过通用规则
	if got := ResolveDownloadDirFromRules(rules, MediaTypeUnknown, ""); got != "/downloads/default" {
		t.Fatalf("MediaTypeUnknown 应回退默认规则 /downloads/default，实际=%q", got)
	}
}

func TestMatchDirectoryRuleMedia_And_UnmatchedPenalty(t *testing.T) {
	animeRule := map[string]any{
		"name":           "动漫规则",
		"priority":       1,
		"monitor_type":   "downloader",
		"media_type":     "电视剧",
		"media_category": "动漫",
		"download_path":  "/downloads/anime",
	}
	wildcardTVRule := map[string]any{
		"name":           "普通剧集通配规则",
		"priority":       2,
		"monitor_type":   "downloader",
		"media_type":     "电视剧",
		"media_category": "",
		"download_path":  "/downloads/tv",
	}

	// 1. mediaCategory == "" 时，限定分类规则应记录 unmatched=1，通配规则 unmatched=0
	okA, specA, unmA := MatchDirectoryRuleMedia(animeRule, MediaTypeTV, "")
	if !okA || specA != 2 || unmA != 1 {
		t.Fatalf("animeRule(TV, \"\") = (%v, %d, %d), want (true, 2, 1)", okA, specA, unmA)
	}
	okW, specW, unmW := MatchDirectoryRuleMedia(wildcardTVRule, MediaTypeTV, "")
	if !okW || specW != 2 || unmW != 0 {
		t.Fatalf("wildcardTVRule(TV, \"\") = (%v, %d, %d), want (true, 2, 0)", okW, specW, unmW)
	}
	if !IsBetterDirectoryRuleCandidate(true, specW, unmW, 2, specA, unmA, 1) {
		t.Fatalf("同 spec 下 unmatched 更小的通配规则应胜过更高 priority 的限定规则")
	}

	// 2. 精准命中分类
	okHit, specHit, unmHit := MatchDirectoryRuleMedia(animeRule, MediaTypeTV, "动漫")
	if !okHit || specHit != 6 || unmHit != 0 {
		t.Fatalf("animeRule(TV, \"动漫\") = (%v, %d, %d), want (true, 6, 0)", okHit, specHit, unmHit)
	}

	// 3. 非空分类不匹配应直接拒绝
	okMiss, _, _ := MatchDirectoryRuleMedia(animeRule, MediaTypeTV, "纪录片")
	if okMiss {
		t.Fatalf("animeRule(TV, \"纪录片\") 应返回 false")
	}

	// 4. MediaTypeUnknown 应归一化为空，累计 unmatched 而不冲突拒绝
	okUnk, specUnk, unmUnk := MatchDirectoryRuleMedia(animeRule, MediaTypeUnknown, "")
	if !okUnk || specUnk != 0 || unmUnk != 2 {
		t.Fatalf("animeRule(Unknown, \"\") = (%v, %d, %d), want (true, 0, 2)", okUnk, specUnk, unmUnk)
	}

	// 5. 下载侧端到端：限定规则 priority 更高但 mediaCategory == "" 时应命中通配规则；无通配规则时兼容兜底
	if got := ResolveDownloadDirFromRules([]any{animeRule, wildcardTVRule}, MediaTypeTV, ""); got != "/downloads/tv" {
		t.Fatalf("空二级分类应命中通配规则 /downloads/tv，实际=%q", got)
	}
	if got := ResolveDownloadDirFromRules([]any{animeRule}, MediaTypeTV, ""); got != "/downloads/anime" {
		t.Fatalf("无通配规则且空二级分类应兼容兜底命中 /downloads/anime，实际=%q", got)
	}
}

func TestResolveDownloadDirFromRules_UnknownMediaTypeDoesNotMisroute(t *testing.T) {
	typedOnlyRules := []any{
		map[string]any{
			"name":           "动漫",
			"priority":       0,
			"monitor_type":   "downloader",
			"media_type":     "电视剧",
			"media_category": "动漫",
			"download_path":  "/media/download/anime",
		},
		map[string]any{
			"name":           "综艺",
			"priority":       1,
			"monitor_type":   "downloader",
			"media_type":     "电视剧",
			"media_category": "综艺",
			"download_path":  "/media/download/variety",
		},
		map[string]any{
			"name":           "电影",
			"priority":       2,
			"monitor_type":   "downloader",
			"media_type":     "电影",
			"media_category": "",
			"download_path":  "/movies/download/movie",
		},
		map[string]any{
			"name":           "电视剧",
			"priority":       3,
			"monitor_type":   "downloader",
			"media_type":     "电视剧",
			"media_category": "",
			"download_path":  "/media/download/tv",
		},
		map[string]any{
			"name":           "电影保种",
			"priority":       4,
			"monitor_type":   "downloader",
			"media_type":     "电影",
			"media_category": "",
			"download_path":  "/media4/downloads/seed",
		},
		map[string]any{
			"name":           "电视剧保种",
			"priority":       5,
			"monitor_type":   "downloader",
			"media_type":     "电视剧",
			"media_category": "",
			"download_path":  "/media3/downloads/seed",
		},
	}

	// 1. mediaType 为空或未知且仅有带 media_type 的规则时，不得按 priority 误选电影目录，应返回空交由下载器默认路径处理
	for _, mt := range []MediaType{"", "   ", MediaTypeUnknown, "unknown"} {
		if got := ResolveDownloadDirFromRules(typedOnlyRules, mt, ""); got != "" {
			t.Fatalf("ResolveDownloadDirFromRules(typedOnlyRules, %q, \"\") = %q, want \"\"", mt, got)
		}
	}

	// 2. 存在 media_type 为空的通用规则时，未知媒体类型应命中通用规则
	withGeneric := append(append([]any(nil), typedOnlyRules...), map[string]any{
		"name":           "通用默认",
		"priority":       10,
		"monitor_type":   "downloader",
		"media_type":     "",
		"media_category": "",
		"download_path":  "/media/download/default",
	})
	for _, mt := range []MediaType{"", MediaTypeUnknown} {
		if got := ResolveDownloadDirFromRules(withGeneric, mt, ""); got != "/media/download/default" {
			t.Fatalf("ResolveDownloadDirFromRules(withGeneric, %q, \"\") = %q, want /media/download/default", mt, got)
		}
	}

	// 3. 明确为电视剧且无二级分类时，正确命中「电视剧」目录而非高优先级「动漫/综艺」或「电影」
	if got := ResolveDownloadDirFromRules(typedOnlyRules, MediaTypeTV, ""); got != "/media/download/tv" {
		t.Fatalf("ResolveDownloadDirFromRules(typedOnlyRules, TV, \"\") = %q, want /media/download/tv", got)
	}
	if got := ResolveDownloadDirFromRules(typedOnlyRules, MediaTypeTV, "动漫"); got != "/media/download/anime" {
		t.Fatalf("ResolveDownloadDirFromRules(typedOnlyRules, TV, \"动漫\") = %q, want /media/download/anime", got)
	}
	if got := ResolveDownloadDirFromRules(typedOnlyRules, MediaTypeMovie, ""); got != "/movies/download/movie" {
		t.Fatalf("ResolveDownloadDirFromRules(typedOnlyRules, Movie, \"\") = %q, want /movies/download/movie", got)
	}
}

func TestResolveExplicitDownloadDirFromRules_ExactRootAndDisambiguation(t *testing.T) {
	multiDiskRules := []any{
		map[string]any{
			"name":                     "媒体库1",
			"priority":                 0,
			"monitor_type":             "downloader",
			"download_path":            "/Media1/Downloads",
			"download_type_folder":     true,
			"download_category_folder": true,
		},
		map[string]any{
			"name":                     "媒体库2",
			"priority":                 1,
			"monitor_type":             "downloader",
			"download_path":            "/Media2/Downloads/",
			"download_type_folder":     true,
			"download_category_folder": true,
		},
		map[string]any{
			"name":          "媒体库3平铺",
			"priority":      2,
			"monitor_type":  "downloader",
			"download_path": "/Media3/Flat",
		},
		map[string]any{
			"name":                     "已禁用盘",
			"enabled":                  false,
			"priority":                 0,
			"monitor_type":             "downloader",
			"download_path":            "/MediaDisabled/Downloads",
			"download_type_folder":     true,
			"download_category_folder": true,
		},
		map[string]any{
			"name":                     "手动整理盘",
			"priority":                 0,
			"monitor_type":             "manual",
			"download_path":            "/MediaManual/Downloads",
			"download_type_folder":     true,
			"download_category_folder": true,
		},
		map[string]any{
			"name":                     "POSIX根目录规则",
			"priority":                 3,
			"monitor_type":             "downloader",
			"download_path":            "/",
			"download_type_folder":     true,
			"download_category_folder": true,
		},
		map[string]any{
			"name":                     "Windows目录规则",
			"priority":                 4,
			"monitor_type":             "downloader",
			"download_path":            `D:\Downloads\`,
			"download_type_folder":     true,
			"download_category_folder": true,
		},
		map[string]any{
			"name":                     "Windows盘符根规则",
			"priority":                 5,
			"monitor_type":             "downloader",
			"download_path":            `E:\`,
			"download_type_folder":     true,
			"download_category_folder": false,
		},
		map[string]any{
			"name":                     "Windows UNC规则",
			"priority":                 6,
			"monitor_type":             "downloader",
			"download_path":            `\\NAS\Downloads`,
			"download_type_folder":     true,
			"download_category_folder": true,
		},
		map[string]any{
			"name":                     "带local前缀规则",
			"priority":                 7,
			"monitor_type":             "downloader",
			"download_path":            "local:/MediaLocal/Downloads",
			"download_type_folder":     true,
			"download_category_folder": true,
		},
	}

	cases := []struct {
		name     string
		savePath string
		mType    MediaType
		cat      string
		want     string
	}{
		{
			name:     "second_disk_with_trailing_slash",
			savePath: "/Media2/Downloads/",
			mType:    MediaTypeTV,
			cat:      "欧美剧",
			want:     "/Media2/Downloads/电视剧/欧美剧",
		},
		{
			name:     "second_disk_without_trailing_slash",
			savePath: "/Media2/Downloads",
			mType:    MediaTypeMovie,
			cat:      "华语电影",
			want:     "/Media2/Downloads/电影/华语电影",
		},
		{
			name:     "second_disk_with_local_prefix_preserves_prefix",
			savePath: "local:/Media2/Downloads/",
			mType:    MediaTypeTV,
			cat:      "国漫",
			want:     "local:/Media2/Downloads/电视剧/国漫",
		},
		{
			name:     "rule_has_local_prefix_input_plain_keeps_plain",
			savePath: "/MediaLocal/Downloads/",
			mType:    MediaTypeTV,
			cat:      "日番",
			want:     "/MediaLocal/Downloads/电视剧/日番",
		},
		{
			name:     "flat_root_switches_disabled_unchanged",
			savePath: "/Media3/Flat/",
			mType:    MediaTypeTV,
			cat:      "欧美剧",
			want:     "/Media3/Flat/",
		},
		{
			name:     "disabled_rule_unchanged",
			savePath: "/MediaDisabled/Downloads",
			mType:    MediaTypeTV,
			cat:      "欧美剧",
			want:     "/MediaDisabled/Downloads",
		},
		{
			name:     "manual_monitor_type_rule_unchanged",
			savePath: "/MediaManual/Downloads",
			mType:    MediaTypeTV,
			cat:      "欧美剧",
			want:     "/MediaManual/Downloads",
		},
		{
			name:     "custom_non_root_path_passthrough",
			savePath: "/Custom/Manual/Save",
			mType:    MediaTypeTV,
			cat:      "欧美剧",
			want:     "/Custom/Manual/Save",
		},
		{
			name:     "already_has_subdirs_passthrough_no_duplicate",
			savePath: "/Media2/Downloads/电视剧/欧美剧",
			mType:    MediaTypeTV,
			cat:      "欧美剧",
			want:     "/Media2/Downloads/电视剧/欧美剧",
		},
		{
			name:     "dotdot_not_folded_to_root",
			savePath: "/Media2/Downloads/sub/..",
			mType:    MediaTypeTV,
			cat:      "欧美剧",
			want:     "/Media2/Downloads/sub/..",
		},
		{
			name:     "non_local_storage_prefix_not_matched_to_local_root",
			savePath: "u115:/Media2/Downloads",
			mType:    MediaTypeTV,
			cat:      "欧美剧",
			want:     "u115:/Media2/Downloads",
		},
		{
			name:     "posix_root_matched_without_emptying",
			savePath: "/",
			mType:    MediaTypeMovie,
			cat:      "外语电影",
			want:     "/电影/外语电影",
		},
		{
			name:     "windows_drive_dir_matched_and_keeps_backslash_style",
			savePath: `D:\Downloads`,
			mType:    MediaTypeTV,
			cat:      "国漫",
			want:     `D:\Downloads\电视剧\国漫`,
		},
		{
			name:     "windows_drive_dir_forward_slash_matches_backslash_rule",
			savePath: "d:/Downloads/",
			mType:    MediaTypeTV,
			cat:      "国漫",
			want:     "d:/Downloads/电视剧/国漫",
		},
		{
			name:     "windows_drive_root_matched",
			savePath: `E:\`,
			mType:    MediaTypeMovie,
			cat:      "华语电影",
			want:     `E:\电影`,
		},
		{
			name:     "windows_unc_root_matched",
			savePath: `\\NAS\Downloads\`,
			mType:    MediaTypeTV,
			cat:      "日番",
			want:     `\\NAS\Downloads\电视剧\日番`,
		},
		{
			name:     "malicious_category_traversal_blocked",
			savePath: "/Media2/Downloads/",
			mType:    MediaTypeTV,
			cat:      "../../etc/passwd",
			want:     "/Media2/Downloads/电视剧",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveExplicitDownloadDirFromRules(multiDiskRules, tc.savePath, tc.mType, tc.cat)
			if got != tc.want {
				t.Fatalf("ResolveExplicitDownloadDirFromRules(%q, %q, %q) = %q, want %q",
					tc.savePath, tc.mType, tc.cat, got, tc.want)
			}
		})
	}

	// 同根路径多规则消歧：按 media_type / media_category 特异度 + unmatched 惩罚 + priority 选优，且未知类型不跨类型误选
	sameRootRules := []any{
		map[string]any{
			"name":                     "同根电影仅类型",
			"priority":                 0,
			"monitor_type":             "downloader",
			"media_type":               "电影",
			"download_path":            "/Media2/Shared",
			"download_type_folder":     true,
			"download_category_folder": false,
		},
		map[string]any{
			"name":                     "同根日番仅分类",
			"priority":                 1,
			"monitor_type":             "downloader",
			"media_type":               "电视剧",
			"media_category":           "日番",
			"download_path":            "/Media2/Shared",
			"download_type_folder":     false,
			"download_category_folder": true,
		},
		map[string]any{
			"name":                     "同根剧集双开",
			"priority":                 2,
			"monitor_type":             "downloader",
			"media_type":               "电视剧",
			"download_path":            "/Media2/Shared",
			"download_type_folder":     true,
			"download_category_folder": true,
		},
	}

	if got := ResolveExplicitDownloadDirFromRules(sameRootRules, "/Media2/Shared/", MediaTypeMovie, "华语电影"); got != "/Media2/Shared/电影" {
		t.Fatalf("同根电影规则应仅拼类型 /Media2/Shared/电影，实际=%q", got)
	}
	if got := ResolveExplicitDownloadDirFromRules(sameRootRules, "/Media2/Shared/", MediaTypeTV, "日番"); got != "/Media2/Shared/日番" {
		t.Fatalf("同根日番特异规则应仅拼分类 /Media2/Shared/日番，实际=%q", got)
	}
	if got := ResolveExplicitDownloadDirFromRules(sameRootRules, "/Media2/Shared/", MediaTypeTV, "欧美剧"); got != "/Media2/Shared/电视剧/欧美剧" {
		t.Fatalf("同根剧集通配规则应双开拼接 /Media2/Shared/电视剧/欧美剧，实际=%q", got)
	}
	if got := ResolveExplicitDownloadDirFromRules(sameRootRules, "/Media2/Shared/", MediaTypeTV, ""); got != "/Media2/Shared/电视剧" {
		t.Fatalf("同根空分类剧集应跳过高优限定日番规则命中通配剧集规则 /Media2/Shared/电视剧，实际=%q", got)
	}
	// 未知媒体类型不得误选限定了 media_type 的规则，保持原样
	if got := ResolveExplicitDownloadDirFromRules(sameRootRules, "/Media2/Shared/", MediaTypeUnknown, "日番"); got != "/Media2/Shared/" {
		t.Fatalf("同根未知媒体类型不得跨类型误选限定规则，实际=%q", got)
	}
	// 增加通用规则后，未知媒体类型应命中通用规则
	sameRootWithGeneric := append(append([]any(nil), sameRootRules...), map[string]any{
		"name":                     "同根通用",
		"priority":                 10,
		"monitor_type":             "downloader",
		"download_path":            "/Media2/Shared",
		"download_type_folder":     true,
		"download_category_folder": true,
	})
	if got := ResolveExplicitDownloadDirFromRules(sameRootWithGeneric, "/Media2/Shared/", MediaTypeUnknown, "纪录片"); got != "/Media2/Shared/纪录片" {
		t.Fatalf("同根存在通用规则时未知类型应命中通用规则拼分类 /Media2/Shared/纪录片，实际=%q", got)
	}
}

func TestInspectExplicitDownloadRootSubdirNeeds(t *testing.T) {
	rules := []any{
		map[string]any{
			"name":                     "双开根",
			"monitor_type":             "downloader",
			"download_path":            "/Media2/Both",
			"download_type_folder":     true,
			"download_category_folder": true,
		},
		map[string]any{
			"name":                     "仅类型根",
			"monitor_type":             "downloader",
			"download_path":            "/Media2/TypeOnly",
			"download_type_folder":     true,
			"download_category_folder": false,
		},
		map[string]any{
			"name":          "平铺根",
			"monitor_type":  "downloader",
			"download_path": "/Media3/Flat",
		},
		map[string]any{
			"name":                     "同根电影仅类型",
			"monitor_type":             "downloader",
			"media_type":               "电影",
			"download_path":            "/Media4/Mixed",
			"download_type_folder":     true,
			"download_category_folder": false,
		},
		map[string]any{
			"name":                     "同根剧集开分类",
			"monitor_type":             "downloader",
			"media_type":               "电视剧",
			"download_path":            "/Media4/Mixed",
			"download_type_folder":     true,
			"download_category_folder": true,
		},
	}

	if nt, nc := InspectExplicitDownloadRootSubdirNeeds(rules, "/Custom/Manual/Save", MediaTypeTV); nt || nc {
		t.Fatalf("非规则根应返回 (false, false)，实际=(%v, %v)", nt, nc)
	}
	if nt, nc := InspectExplicitDownloadRootSubdirNeeds(rules, "/Media2/Both/电视剧/欧美剧", MediaTypeTV); nt || nc {
		t.Fatalf("已带子目录路径应返回 (false, false)，实际=(%v, %v)", nt, nc)
	}
	if nt, nc := InspectExplicitDownloadRootSubdirNeeds(rules, "/Media3/Flat/", MediaTypeTV); nt || nc {
		t.Fatalf("双关规则根应返回 (false, false)，实际=(%v, %v)", nt, nc)
	}
	if nt, nc := InspectExplicitDownloadRootSubdirNeeds(rules, "/Media2/TypeOnly/", MediaTypeTV); !nt || nc {
		t.Fatalf("仅类型规则根应返回 (true, false)，实际=(%v, %v)", nt, nc)
	}
	if nt, nc := InspectExplicitDownloadRootSubdirNeeds(rules, "local:/Media2/Both/", ""); !nt || !nc {
		t.Fatalf("双开规则根应返回 (true, true)，实际=(%v, %v)", nt, nc)
	}
	if nt, nc := InspectExplicitDownloadRootSubdirNeeds(rules, "/Media4/Mixed", MediaTypeMovie); !nt || nc {
		t.Fatalf("同根已知电影应过滤剧集规则返回 (true, false)，实际=(%v, %v)", nt, nc)
	}
	if nt, nc := InspectExplicitDownloadRootSubdirNeeds(rules, "/Media4/Mixed", MediaTypeTV); !nt || !nc {
		t.Fatalf("同根已知剧集应返回 (true, true)，实际=(%v, %v)", nt, nc)
	}
}

func TestAssembleLibraryRelPath_DedupAndGuards(t *testing.T) {
	cases := []struct {
		name     string
		destRoot string
		prefixes []string
		rendered string
		want     string
	}{
		{
			name:     "stageA_nested_category_overlaps_dest_root_tail",
			destRoot: "/media/Tv",
			prefixes: []string{"Tv", "日韩剧"},
			rendered: "孤单又灿烂的神：鬼怪 (2016)/Season 01/孤单又灿烂的神：鬼怪 - S01E01.mkv",
			want:     "日韩剧/孤单又灿烂的神：鬼怪 (2016)/Season 01/孤单又灿烂的神：鬼怪 - S01E01.mkv",
		},
		{
			name:     "stageA_case_insensitive_dedup",
			destRoot: "/media/tv",
			prefixes: []string{"TV", "日韩剧"},
			rendered: "Show (2024)/Season 01/Show - S01E01.mkv",
			want:     "日韩剧/Show (2024)/Season 01/Show - S01E01.mkv",
		},
		{
			name:     "stageA_chinese_type_folder_overlaps_dest_root",
			destRoot: "/media/电视剧",
			prefixes: []string{"电视剧", "日韩剧"},
			rendered: "Show (2024)/Season 01/Show - S01E01.mkv",
			want:     "日韩剧/Show (2024)/Season 01/Show - S01E01.mkv",
		},
		{
			name:     "stageA_default_behavior_preserved_when_no_overlap",
			destRoot: "/media/Tv",
			prefixes: []string{"电视剧", "日韩剧"},
			rendered: "Show (2024)/Season 01/Show - S01E01.mkv",
			want:     "电视剧/日韩剧/Show (2024)/Season 01/Show - S01E01.mkv",
		},
		{
			name:     "stageB_rename_template_leading_segment_overlaps_dest_root_tv",
			destRoot: "/media/Tv",
			prefixes: nil,
			rendered: "Tv/孤单又灿烂的神：鬼怪 (2016)/Season 01/孤单又灿烂的神：鬼怪 - S01E01.mkv",
			want:     "孤单又灿烂的神：鬼怪 (2016)/Season 01/孤单又灿烂的神：鬼怪 - S01E01.mkv",
		},
		{
			name:     "stageB_rename_template_leading_segment_case_insensitive_movie",
			destRoot: "/media/movies",
			prefixes: nil,
			rendered: "MOVIES/沙丘 (2021)/沙丘 (2021).mkv",
			want:     "沙丘 (2021)/沙丘 (2021).mkv",
		},
		{
			name:     "stageB_guard_single_level_movie_same_name_as_library_not_stripped",
			destRoot: "/media/Movies",
			prefixes: nil,
			rendered: "Movies/Movies.mkv",
			want:     "Movies/Movies.mkv",
		},
		{
			name:     "stageB_guard_bare_filename_not_stripped",
			destRoot: "/media/Movies",
			prefixes: nil,
			rendered: "Movies.mkv",
			want:     "Movies.mkv",
		},
		{
			name:     "stageB_guard_tv_show_named_same_as_library_keeps_show_dir_before_season",
			destRoot: "/media/Tv",
			prefixes: nil,
			rendered: "Tv/Season 01/Tv - S01E01.mkv",
			want:     "Tv/Season 01/Tv - S01E01.mkv",
		},
		{
			name:     "stageB_guard_season_leading_segment_never_stripped",
			destRoot: "/media/Season 01",
			prefixes: nil,
			rendered: "Season 01/Show/ep01.mkv",
			want:     "Season 01/Show/ep01.mkv",
		},
		{
			name:     "stageB_movie_named_season_of_the_witch_still_dedups_library_prefix",
			destRoot: "/media/Movies",
			prefixes: nil,
			rendered: "Movies/Season of the Witch (2011)/Season of the Witch (2011).mkv",
			want:     "Season of the Witch (2011)/Season of the Witch (2011).mkv",
		},
		{
			name:     "windows_path_separators_and_drive_letter_supported",
			destRoot: `D:\media\Tv\`,
			prefixes: []string{"TV", "日韩剧"},
			rendered: `Show (2024)\Season 01\Show - S01E01.mkv`,
			want:     "日韩剧/Show (2024)/Season 01/Show - S01E01.mkv",
		},
		{
			name:     "empty_dest_root_keeps_prefixes_backward_compatible",
			destRoot: "",
			prefixes: []string{"剧集", "华语剧集"},
			rendered: "Example Show (2025)/Season 01/Example Show - S01E01.mkv",
			want:     "剧集/华语剧集/Example Show (2025)/Season 01/Example Show - S01E01.mkv",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := AssembleLibraryRelPath(tc.destRoot, tc.prefixes, tc.rendered)
			if got != tc.want {
				t.Fatalf("AssembleLibraryRelPath(%q, %v, %q) = %q, want %q",
					tc.destRoot, tc.prefixes, tc.rendered, got, tc.want)
			}
		})
	}
}
