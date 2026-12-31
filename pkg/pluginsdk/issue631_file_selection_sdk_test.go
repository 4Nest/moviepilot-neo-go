package pluginsdk

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestIssue631_FileSelectionFeatureAndTorrentDTO(t *testing.T) {
	if HostFeatureDownloaderFileSelection != "downloader.file_selection.v1" {
		t.Fatalf("HostFeatureDownloaderFileSelection = %q, want %q", HostFeatureDownloaderFileSelection, "downloader.file_selection.v1")
	}

	initReq := InitRequest{HostFeatures: []string{HostFeatureDownloaderFileSelection}}
	if !initReq.HasHostFeature(HostFeatureDownloaderFileSelection) {
		t.Fatal("InitRequest.HasHostFeature should match downloader.file_selection.v1")
	}

	// 验证指针字段区分 0/false 与 nil(未知省略)
	zero := int64(0)
	f := false
	trZero := DownloaderTorrent{
		Hash:             "1111111111111111111111111111111111111101",
		TotalSize:        2000,
		SelectedSize:     &zero,
		HasUnwantedFiles: &f,
		AllFilesComplete: &f,
	}
	rawZero, err := json.Marshal(trZero)
	if err != nil {
		t.Fatal(err)
	}
	sZero := string(rawZero)
	for _, want := range []string{`"total_size":2000`, `"selected_size":0`, `"has_unwanted_files":false`, `"all_files_complete":false`} {
		if !strings.Contains(sZero, want) {
			t.Fatalf("expected JSON to preserve %s, got %s", want, sZero)
		}
	}

	var decoded DownloaderTorrent
	if err := json.Unmarshal(rawZero, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.SelectedSize == nil || *decoded.SelectedSize != 0 ||
		decoded.HasUnwantedFiles == nil || *decoded.HasUnwantedFiles ||
		decoded.AllFilesComplete == nil || *decoded.AllFilesComplete {
		t.Fatalf("decoded pointer fields mismatch: %+v", decoded)
	}

	trUnknown := DownloaderTorrent{Hash: "1111111111111111111111111111111111111102"}
	rawUnknown, err := json.Marshal(trUnknown)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"total_size", "selected_size", "has_unwanted_files", "all_files_complete"} {
		if strings.Contains(string(rawUnknown), forbidden) {
			t.Fatalf("unknown fields must be omitted, got %s", string(rawUnknown))
		}
	}
}
