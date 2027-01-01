package main

import "testing"

func TestParseDirectoryEntryPolicy_GenerateStrmSwitch(t *testing.T) {
	polOff := parseDirectoryEntryPolicy(map[string]any{
		"storage":         "local",
		"download_path":   "/downloads",
		"library_storage": "gdrive",
		"library_path":    "/Aniup",
		"transfer_type":   "copy",
		"generate_strm":   false,
	}, "/media")
	if !polOff.SkipStrm {
		t.Fatalf("generate_strm=false 时 SkipStrm 必须为 true")
	}

	polDefault := parseDirectoryEntryPolicy(map[string]any{
		"storage":         "local",
		"download_path":   "/downloads",
		"library_storage": "gdrive",
		"library_path":    "/Aniup",
		"transfer_type":   "copy",
	}, "/media")
	if polDefault.SkipStrm {
		t.Fatalf("未显式配置 generate_strm 时默认 SkipStrm 必须为 false（向后兼容）")
	}

	polOn := parseDirectoryEntryPolicy(map[string]any{
		"storage":         "local",
		"download_path":   "/downloads",
		"library_storage": "u115",
		"library_path":    "/media",
		"transfer_type":   "copy",
		"generate_strm":   true,
	}, "/media")
	if polOn.SkipStrm {
		t.Fatalf("generate_strm=true 时 SkipStrm 必须为 false")
	}
}
