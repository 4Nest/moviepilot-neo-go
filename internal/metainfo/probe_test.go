package metainfo

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func writeFakeProbeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell stub test requires POSIX")
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatalf("write fake script %s: %v", name, err)
	}
	return p
}

func TestLocalProberNonASCIIPrefersDirectMediainfoWithoutTempDir(t *testing.T) {
	base := t.TempDir()
	mediaDir := filepath.Join(base, "更新媒体库", "电影")
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatalf("mkdir mediaDir: %v", err)
	}
	mediaFile := filepath.Join(mediaDir, "流浪地球.mkv")
	if err := os.WriteFile(mediaFile, []byte("fake-mkv-payload"), 0o644); err != nil {
		t.Fatalf("write mediaFile: %v", err)
	}

	probeTmp := filepath.Join(base, "probe-tmp")
	if err := os.MkdirAll(probeTmp, 0o755); err != nil {
		t.Fatalf("mkdir probeTmp: %v", err)
	}

	invokedArgFile := filepath.Join(base, "mediainfo-arg.txt")
	fakeMI := writeFakeProbeScript(t, base, "fake-mediainfo", `
printf '%s' "$2" > "`+invokedArgFile+`"
cat <<'JSON'
{"media":{"track":[{"@type":"General","Duration":"120.0"},{"@type":"Video","Format":"HEVC","Width":"3840","Height":"2160"}]}}
JSON
`)

	prober := NewLocalProber(ProbeOptions{
		MediainfoBin: fakeMI,
		FFprobeBin:   filepath.Join(base, "nonexistent-ffprobe"),
		TempBaseDir:  probeTmp,
		Timeout:      5 * time.Second,
	})

	info, err := prober.ProbeFile(context.Background(), mediaFile)
	if err != nil {
		t.Fatalf("ProbeFile failed: %v", err)
	}
	if len(info.Streams) != 1 || info.Streams[0].Width != 3840 {
		t.Fatalf("unexpected probe info: %+v", info)
	}

	gotArg, err := os.ReadFile(invokedArgFile)
	if err != nil {
		t.Fatalf("read invoked arg: %v", err)
	}
	if string(gotArg) != mediaFile {
		t.Fatalf("expected mediainfo to probe original non-ASCII path directly, got %q want %q", string(gotArg), mediaFile)
	}

	entries, err := os.ReadDir(probeTmp)
	if err != nil {
		t.Fatalf("readdir probeTmp: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected no temp dirs created when direct mediainfo succeeds, got %d", len(entries))
	}
}

func TestLocalProberNonASCIIFallbackZeroCopyHardlinkAndNoCopyOnEXDEV(t *testing.T) {
	base := t.TempDir()
	mediaDir := filepath.Join(base, "更新媒体库", "剧集")
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatalf("mkdir mediaDir: %v", err)
	}
	mediaFile := filepath.Join(mediaDir, "三体 S01E01.mkv")
	if err := os.WriteFile(mediaFile, []byte("fake-4k-payload"), 0o644); err != nil {
		t.Fatalf("write mediaFile: %v", err)
	}

	probeTmp := filepath.Join(base, "probe-tmp")
	if err := os.MkdirAll(probeTmp, 0o755); err != nil {
		t.Fatalf("mkdir probeTmp: %v", err)
	}

	// 1. mediainfo 拒绝非 ASCII 路径，但接受 ASCII 临时硬链路径（零拷贝验证）
	targetLog := filepath.Join(base, "mi-targets.log")
	fakeMI := writeFakeProbeScript(t, base, "fake-mediainfo-ascii-only", `
printf '%s\n' "$2" >> "`+targetLog+`"
case "$2" in
  *[![:ascii:]]*)
    echo "non-ascii unsupported" >&2
    exit 1
    ;;
esac
cat <<'JSON'
{"media":{"track":[{"@type":"General","Duration":"2400.0"},{"@type":"Video","Format":"HEVC","Width":"1920","Height":"1080"}]}}
JSON
`)

	var linkedSameInode bool
	origLink := probeLinkFile
	t.Cleanup(func() { probeLinkFile = origLink })
	probeLinkFile = func(oldname, newname string) error {
		if err := origLink(oldname, newname); err != nil {
			return err
		}
		st1, e1 := os.Stat(oldname)
		st2, e2 := os.Stat(newname)
		linkedSameInode = e1 == nil && e2 == nil && os.SameFile(st1, st2)
		return nil
	}

	prober := NewLocalProber(ProbeOptions{
		MediainfoBin: fakeMI,
		FFprobeBin:   filepath.Join(base, "nonexistent-ffprobe"),
		TempBaseDir:  probeTmp,
		Timeout:      5 * time.Second,
	})
	info, err := prober.ProbeFile(context.Background(), mediaFile)
	if err != nil {
		t.Fatalf("ProbeFile with ASCII hardlink fallback failed: %v", err)
	}
	if !linkedSameInode {
		t.Fatalf("expected zero-copy hardlink sharing same inode")
	}
	if len(info.Streams) != 1 || info.Streams[0].Width != 1920 {
		t.Fatalf("unexpected info: %+v", info)
	}
	if left, _ := os.ReadDir(probeTmp); len(left) != 0 {
		t.Fatalf("expected temp probe dir cleaned up, remaining=%d", len(left))
	}

	// 2. 跨挂载点硬链返回 EXDEV：严禁退回整文件拷贝，应立即清理临时目录并降级 ffprobe
	prober.ClearCache()
	probeLinkFile = func(_, _ string) error { return syscall.EXDEV }

	ffprobeArgFile := filepath.Join(base, "ffprobe-arg.txt")
	fakeFF := writeFakeProbeScript(t, base, "fake-ffprobe", `
eval "last=\$$#"
printf '%s' "$last" > "`+ffprobeArgFile+`"
cat <<'JSON'
{"format":{"duration":"1800.0","format_name":"matroska"},"streams":[{"codec_type":"video","codec_name":"hevc","width":3840,"height":2160}]}
JSON
`)

	proberEXDEV := NewLocalProber(ProbeOptions{
		MediainfoBin: fakeMI,
		FFprobeBin:   fakeFF,
		TempBaseDir:  probeTmp,
		Timeout:      5 * time.Second,
	})
	fbInfo, err := proberEXDEV.ProbeFile(context.Background(), mediaFile)
	if err != nil {
		t.Fatalf("ProbeFile should fall back to ffprobe on EXDEV without copying: %v", err)
	}
	if len(fbInfo.Streams) != 1 || fbInfo.Streams[0].Width != 3840 {
		t.Fatalf("unexpected ffprobe fallback info: %+v", fbInfo)
	}
	gotFFArg, err := os.ReadFile(ffprobeArgFile)
	if err != nil {
		t.Fatalf("read ffprobe arg: %v", err)
	}
	if string(gotFFArg) != mediaFile {
		t.Fatalf("expected ffprobe to receive original path %q, got %q", mediaFile, string(gotFFArg))
	}
	if left, _ := os.ReadDir(probeTmp); len(left) != 0 {
		t.Fatalf("expected zero leftover dirs/files in probeTmp on EXDEV, remaining=%d", len(left))
	}
}

func TestCleanupOrphanProbeDirs(t *testing.T) {
	base := t.TempDir()
	staleDir := filepath.Join(base, probeTempDirPrefix+"stale-001")
	freshDir := filepath.Join(base, probeTempDirPrefix+"fresh-002")
	unrelatedDir := filepath.Join(base, "other-dir")
	for _, d := range []string{staleDir, freshDir, unrelatedDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
		if err := os.WriteFile(filepath.Join(d, "media.mkv"), []byte("x"), 0o644); err != nil {
			t.Fatalf("write file in %s: %v", d, err)
		}
	}
	oldTime := time.Now().Add(-10 * time.Minute)
	if err := os.Chtimes(staleDir, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes staleDir: %v", err)
	}

	cleanupOrphanProbeDirs(base, 5*time.Minute)

	if _, err := os.Stat(staleDir); !os.IsNotExist(err) {
		t.Fatalf("expected stale orphan dir removed, stat err=%v", err)
	}
	if _, err := os.Stat(freshDir); err != nil {
		t.Fatalf("expected fresh dir preserved, stat err=%v", err)
	}
	if _, err := os.Stat(unrelatedDir); err != nil {
		t.Fatalf("expected unrelated dir preserved, stat err=%v", err)
	}
	// 顺带验证非 ASCII 检测不会误把纯 ASCII 路径判成非 ASCII
	if !isASCIIPath("/tmp/mp-probe-123/media.mkv") || isASCIIPath(strings.Join([]string{"/media", "电影"}, "/")) {
		t.Fatalf("isASCIIPath behavior unexpected")
	}
}
