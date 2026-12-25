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
