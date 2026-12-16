package main

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

func TestFilterVideoFilesByTorrentWanted(t *testing.T) {
	root := filepath.Join("/downloads", "Frieren.S01.E01-E04")
	ep1 := filepath.Join(root, "Frieren.S01E01.mkv")
	ep2 := filepath.Join(root, "Frieren.S01E02.mkv")
	ep3 := filepath.Join(root, "Frieren.S01E03.mkv")
	ep4 := filepath.Join(root, "Frieren.S01E04.mkv")
	allLocal := []string{ep1, ep2, ep3, ep4}

	// 1. qB/TR 存在跨片残留未勾选文件（Wanted=false）-> 仅保留 Wanted=true 的视频文件
	dlFiles := []downloader.TorrentFile{
		{Index: 0, Name: "Frieren.S01.E01-E04/Frieren.S01E01.mkv", Wanted: false},
		{Index: 1, Name: "Frieren.S01.E01-E04/Frieren.S01E02.mkv", Wanted: false},
		{Index: 2, Name: "Frieren.S01.E01-E04/Frieren.S01E03.mkv", Wanted: true},
		{Index: 3, Name: "Frieren.S01.E01-E04/Frieren.S01E04.mkv", Wanted: true},
	}
	got := filterVideoFilesByTorrentWanted(root, allLocal, dlFiles)
	want := []string{ep3, ep4}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("filterVideoFilesByTorrentWanted=%v want %v", got, want)
	}

	// 2. 全量 Wanted=true -> 原样返回
	allWanted := []downloader.TorrentFile{
		{Index: 0, Name: "Frieren.S01.E01-E04/Frieren.S01E01.mkv", Wanted: true},
		{Index: 1, Name: "Frieren.S01.E01-E04/Frieren.S01E02.mkv", Wanted: true},
	}
	if got2 := filterVideoFilesByTorrentWanted(root, allLocal, allWanted); !reflect.DeepEqual(got2, allLocal) {
		t.Fatalf("全量 Wanted=true 时应原样返回，实际=%v", got2)
	}

	// 3. 异常全量 Wanted=false -> 防御性不清空
	allUnwanted := []downloader.TorrentFile{
		{Index: 0, Name: "Frieren.S01.E01-E04/Frieren.S01E01.mkv", Wanted: false},
		{Index: 1, Name: "Frieren.S01.E01-E04/Frieren.S01E02.mkv", Wanted: false},
	}
	if got3 := filterVideoFilesByTorrentWanted(root, allLocal, allUnwanted); !reflect.DeepEqual(got3, allLocal) {
		t.Fatalf("异常全量 Wanted=false 时应防御性原样返回，实际=%v", got3)
	}

	// 4. 根目录在客户端被重命名（localTarget basename 与 dlFiles 首段不一致）时，仍能按 commonRoot 精准过滤
	renamedRoot := filepath.Join("/downloads", "CustomRenamedFolder")
	r1 := filepath.Join(renamedRoot, "Frieren.S01E01.mkv")
	r2 := filepath.Join(renamedRoot, "Frieren.S01E03.mkv")
	gotRenamed := filterVideoFilesByTorrentWanted(renamedRoot, []string{r1, r2}, dlFiles)
	if !reflect.DeepEqual(gotRenamed, []string{r2}) {
		t.Fatalf("重命名根目录后应仍能过滤未勾选残留文件，got=%v want=[%s]", gotRenamed, r2)
	}
}
