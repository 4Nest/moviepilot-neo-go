package chain

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

type crossSeedStubDownloader struct {
	name        string
	mu          sync.Mutex
	torrents    []downloader.TorrentItem
	files       map[string][]downloader.TorrentFile
	removed     []string
	deleteFiles []bool
	tags        map[string][]string
}

func (d *crossSeedStubDownloader) Name() string                         { return d.name }
func (d *crossSeedStubDownloader) Type() string                         { return downloader.TypeQBittorrent }
func (d *crossSeedStubDownloader) Ping(context.Context) (string, error) { return "v5.0.0", nil }
func (d *crossSeedStubDownloader) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]downloader.TorrentItem(nil), d.torrents...), nil
}
func (d *crossSeedStubDownloader) AddTorrent(context.Context, downloader.AddOptions) (*downloader.AddResult, error) {
	return &downloader.AddResult{}, nil
}
func (d *crossSeedStubDownloader) StartTorrents(context.Context, []string) error { return nil }
func (d *crossSeedStubDownloader) StopTorrents(context.Context, []string) error  { return nil }
func (d *crossSeedStubDownloader) RemoveTorrents(_ context.Context, hashes []string, del bool) (*downloader.DeleteResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, h := range hashes {
		d.removed = append(d.removed, h)
		d.deleteFiles = append(d.deleteFiles, del)
	}
	return &downloader.DeleteResult{DeletedCount: len(hashes)}, nil
}
func (d *crossSeedStubDownloader) SetTorrentTags(_ context.Context, hashes []string, tags []string, _ bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.tags == nil {
		d.tags = map[string][]string{}
	}
	for _, h := range hashes {
		d.tags[h] = append(d.tags[h], tags...)
	}
	return nil
}
func (d *crossSeedStubDownloader) SetTorrentCategory(context.Context, []string, string) error { return nil }
func (d *crossSeedStubDownloader) SetSpeedLimit(context.Context, downloader.SpeedLimit) error { return nil }
func (d *crossSeedStubDownloader) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *crossSeedStubDownloader) GetTorrentFiles(_ context.Context, hash string) ([]downloader.TorrentFile, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.files[hash], nil
}
func (d *crossSeedStubDownloader) SetWantedFiles(context.Context, string, []int, []int) error { return nil }
func (d *crossSeedStubDownloader) Reannounce(context.Context, []string) error                 { return nil }

func TestAutoDeleteMovedTorrentsProtectsCrossSeedAcrossSymlinkAlias(t *testing.T) {
	t.Run("symlink_alias_subpath_protected_and_tagged", func(t *testing.T) {
		base := t.TempDir()
		realRoot := filepath.Join(base, "real_dl")
		if err := os.MkdirAll(realRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		aliasRoot := filepath.Join(base, "alias_dl")
		if err := os.Symlink(realRoot, aliasRoot); err != nil {
			t.Fatal(err)
		}

		packReal := filepath.Join(realRoot, "Shared.Pack")
		subDirReal := filepath.Join(packReal, "E01.Sub")
		if err := os.MkdirAll(subDirReal, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(subDirReal, "info.nfo"), []byte("shared-nfo"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(packReal, "Shared.Pack.E02.mkv"), []byte("E02-STILL-SEEDING"), 0o644); err != nil {
			t.Fatal(err)
		}

		libDir := filepath.Join(base, "library")
		if err := os.MkdirAll(libDir, 0o755); err != nil {
			t.Fatal(err)
		}
		destE01 := filepath.Join(libDir, "Shared.Pack.E01.mkv")
		if err := os.WriteFile(destE01, []byte("E01-MOVED"), 0o644); err != nil {
			t.Fatal(err)
		}

		tor1Alias := filepath.Join(aliasRoot, "Shared.Pack", "E01.Sub")
		h1 := "1111111111111111111111111111111111111111"
		h2 := "2222222222222222222222222222222222222222"
		dl1 := &crossSeedStubDownloader{
			name: "dl1",
			torrents: []downloader.TorrentItem{
				{Hash: h1, Name: "E01.Sub", SavePath: tor1Alias, ContentPath: tor1Alias, IsCompleted: true},
			},
			files: map[string][]downloader.TorrentFile{
				h1: {{Name: "info.nfo", Size: 10, Priority: 1, Wanted: true}},
			},
		}
		dl2 := &crossSeedStubDownloader{
			name: "dl2",
			torrents: []downloader.TorrentItem{
				{Hash: h2, Name: "Shared.Pack", SavePath: packReal, ContentPath: packReal, IsCompleted: true},
			},
			files: map[string][]downloader.TorrentFile{
				h2: {
					{Name: "Shared.Pack.E02.mkv", Size: 17, Priority: 1, Wanted: true},
					{Name: "E01.Sub/info.nfo", Size: 10, Priority: 1, Wanted: true},
				},
			},
		}
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "dl1", Type: downloader.TypeQBittorrent}, dl1)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "dl2", Type: downloader.TypeQBittorrent}, dl2)

		n := AutoDeleteMovedTorrentsBySrcPaths(context.Background(), MoveCleanupDeps{Downloader: mgr}, []MovedSrcCandidate{{
			SrcPath:       filepath.Join(tor1Alias, "info.nfo"),
			DestLocalPath: destE01,
			SourceRoot:    realRoot,
		}}, libDir, true)

		if n != 0 || len(dl1.removed) != 0 || len(dl2.removed) != 0 {
			t.Fatalf("expected symlink cross-seed protected (deleted=0), got n=%d dl1Removed=%v dl2Removed=%v", n, dl1.removed, dl2.removed)
		}
		if len(dl1.tags[h1]) == 0 || dl1.tags[h1][0] != downloader.TransferredTag {
			t.Fatalf("expected transferred tag applied on cross-seed skip, got tags=%v", dl1.tags)
		}
	})

	t.Run("flat_layout_moved_file_uses_nearest_existing_ancestor_symlink", func(t *testing.T) {
		base := t.TempDir()
		realFlat := filepath.Join(base, "real_flat")
		if err := os.MkdirAll(realFlat, 0o755); err != nil {
			t.Fatal(err)
		}
		aliasFlat := filepath.Join(base, "alias_flat")
		if err := os.Symlink(realFlat, aliasFlat); err != nil {
			t.Fatal(err)
		}

		// 源文件 Show.E01.mkv 已被移走，但两个下载器均以 flat 布局指向该同一物理路径（一侧走软链）
		libDir := filepath.Join(base, "library")
		if err := os.MkdirAll(libDir, 0o755); err != nil {
			t.Fatal(err)
		}
		destE01 := filepath.Join(libDir, "Show.E01.mkv")
		if err := os.WriteFile(destE01, []byte("E01-MOVED"), 0o644); err != nil {
			t.Fatal(err)
		}

		h1 := "3333333333333333333333333333333333333333"
		h2 := "4444444444444444444444444444444444444444"
		dl1 := &crossSeedStubDownloader{
			name: "dl1",
			torrents: []downloader.TorrentItem{
				{Hash: h1, Name: "Show.E01.mkv", SavePath: aliasFlat, ContentPath: aliasFlat, IsCompleted: true},
			},
			files: map[string][]downloader.TorrentFile{
				h1: {{Name: "Show.E01.mkv", Size: 9, Priority: 1, Wanted: true}},
			},
		}
		dl2 := &crossSeedStubDownloader{
			name: "dl2",
			torrents: []downloader.TorrentItem{
				{Hash: h2, Name: "Show.E01.mkv", SavePath: realFlat, ContentPath: realFlat, IsCompleted: true},
			},
			files: map[string][]downloader.TorrentFile{
				h2: {{Name: "Show.E01.mkv", Size: 9, Priority: 1, Wanted: true}},
			},
		}
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "dl1", Type: downloader.TypeQBittorrent}, dl1)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "dl2", Type: downloader.TypeQBittorrent}, dl2)

		n := AutoDeleteMovedTorrentsBySrcPaths(context.Background(), MoveCleanupDeps{Downloader: mgr}, []MovedSrcCandidate{{
			SrcPath:       filepath.Join(realFlat, "Show.E01.mkv"),
			DestLocalPath: destE01,
			SourceRoot:    realFlat,
		}}, libDir, true)

		if n != 0 || len(dl1.removed) != 0 || len(dl2.removed) != 0 {
			t.Fatalf("expected flat moved file cross-seed protected via ancestor symlink, got n=%d dl1Removed=%v dl2Removed=%v", n, dl1.removed, dl2.removed)
		}
		if len(dl1.tags[h1]) == 0 {
			t.Fatalf("expected dl1 tagged on cross-seed skip, got tags=%v", dl1.tags)
		}
	})

	t.Run("case_variant_cross_seed_matches_filesystem_case_sensitivity", func(t *testing.T) {
		base := t.TempDir()
		realRoot := filepath.Join(base, "downloads")
		packUpper := filepath.Join(realRoot, "CasePack")
		if err := os.MkdirAll(packUpper, 0o755); err != nil {
			t.Fatal(err)
		}
		packLower := filepath.Join(realRoot, "casepack")
		stUpper, err := os.Stat(packUpper)
		if err != nil {
			t.Fatal(err)
		}
		stLower, errLower := os.Stat(packLower)
		caseInsensitiveFS := errLower == nil && os.SameFile(stUpper, stLower)

		libDir := filepath.Join(base, "library")
		if err := os.MkdirAll(libDir, 0o755); err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(libDir, "CasePack.mkv")
		if err := os.WriteFile(dest, []byte("moved"), 0o644); err != nil {
			t.Fatal(err)
		}

		h1 := "5555555555555555555555555555555555555555"
		h2 := "6666666666666666666666666666666666666666"
		if caseInsensitiveFS {
			subUpper := filepath.Join(packUpper, "Sub")
			if err := os.MkdirAll(subUpper, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(subUpper, "info.nfo"), []byte("nfo"), 0o644); err != nil {
				t.Fatal(err)
			}
			subLower := filepath.Join(packLower, "sub")
			dl1 := &crossSeedStubDownloader{
				name: "dl1",
				torrents: []downloader.TorrentItem{
					{Hash: h1, Name: "sub", SavePath: subLower, ContentPath: subLower, IsCompleted: true},
				},
				files: map[string][]downloader.TorrentFile{
					h1: {{Name: "info.nfo", Size: 3, Priority: 1, Wanted: true}},
				},
			}
			dl2 := &crossSeedStubDownloader{
				name: "dl2",
				torrents: []downloader.TorrentItem{
					{Hash: h2, Name: "CasePack", SavePath: packUpper, ContentPath: packUpper, IsCompleted: true},
				},
				files: map[string][]downloader.TorrentFile{
					h2: {{Name: "Sub/info.nfo", Size: 3, Priority: 1, Wanted: true}},
				},
			}
			mgr := downloader.NewMultiManager(nil)
			mgr.RegisterDriver(downloader.InstanceConfig{Name: "dl1", Type: downloader.TypeQBittorrent}, dl1)
			mgr.RegisterDriver(downloader.InstanceConfig{Name: "dl2", Type: downloader.TypeQBittorrent}, dl2)

			n := AutoDeleteMovedTorrentsBySrcPaths(context.Background(), MoveCleanupDeps{Downloader: mgr}, []MovedSrcCandidate{{
				SrcPath:       filepath.Join(subLower, "info.nfo"),
				DestLocalPath: dest,
				SourceRoot:    realRoot,
			}}, libDir, true)
			if n != 0 || len(dl1.removed) != 0 {
				t.Fatalf("expected case-insensitive FS case variant cross-seed protected, got n=%d removed=%v", n, dl1.removed)
			}
		} else {
			// 大小写敏感 FS（如 Linux ext4）：独立的 CasePack 与 casepack 不应误判辅种
			if err := os.MkdirAll(packLower, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(packLower, "info.nfo"), []byte("nfo"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(packUpper, "Other.mkv"), []byte("other"), 0o644); err != nil {
				t.Fatal(err)
			}
			dl1 := &crossSeedStubDownloader{
				name: "dl1",
				torrents: []downloader.TorrentItem{
					{Hash: h1, Name: "casepack", SavePath: realRoot, ContentPath: packLower, IsCompleted: true},
				},
				files: map[string][]downloader.TorrentFile{
					h1: {{Name: "casepack/info.nfo", Size: 3, Priority: 1, Wanted: true}},
				},
			}
			dl2 := &crossSeedStubDownloader{
				name: "dl2",
				torrents: []downloader.TorrentItem{
					{Hash: h2, Name: "CasePack", SavePath: realRoot, ContentPath: packUpper, IsCompleted: true},
				},
				files: map[string][]downloader.TorrentFile{
					h2: {{Name: "CasePack/Other.mkv", Size: 5, Priority: 1, Wanted: true}},
				},
			}
			mgr := downloader.NewMultiManager(nil)
			mgr.RegisterDriver(downloader.InstanceConfig{Name: "dl1", Type: downloader.TypeQBittorrent}, dl1)
			mgr.RegisterDriver(downloader.InstanceConfig{Name: "dl2", Type: downloader.TypeQBittorrent}, dl2)

			n := AutoDeleteMovedTorrentsBySrcPaths(context.Background(), MoveCleanupDeps{Downloader: mgr}, []MovedSrcCandidate{{
				SrcPath:       filepath.Join(packLower, "info.nfo"),
				DestLocalPath: dest,
				SourceRoot:    realRoot,
			}}, libDir, true)
			if n != 1 || len(dl1.removed) != 1 || len(dl2.removed) != 0 {
				t.Fatalf("expected distinct case dirs on case-sensitive FS to clean dl1 only, got n=%d dl1=%v dl2=%v", n, dl1.removed, dl2.removed)
			}
		}
	})

	t.Run("no_cross_seed_symlink_torrent_cleaned_normally", func(t *testing.T) {
		base := t.TempDir()
		realRoot := filepath.Join(base, "real_dl")
		soloDir := filepath.Join(realRoot, "Solo.Movie")
		otherDir := filepath.Join(realRoot, "Other.Movie")
		if err := os.MkdirAll(soloDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(otherDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(soloDir, "movie.nfo"), []byte("solo-nfo"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(otherDir, "Other.Movie.mkv"), []byte("other-video"), 0o644); err != nil {
			t.Fatal(err)
		}
		aliasRoot := filepath.Join(base, "alias_dl")
		if err := os.Symlink(realRoot, aliasRoot); err != nil {
			t.Fatal(err)
		}

		libDir := filepath.Join(base, "library")
		if err := os.MkdirAll(libDir, 0o755); err != nil {
			t.Fatal(err)
		}
		destMovie := filepath.Join(libDir, "Solo.Movie.mkv")
		if err := os.WriteFile(destMovie, []byte("SOLO-MOVED"), 0o644); err != nil {
			t.Fatal(err)
		}

		h1 := "7777777777777777777777777777777777777777"
		h2 := "8888888888888888888888888888888888888888"
		soloAlias := filepath.Join(aliasRoot, "Solo.Movie")
		dl1 := &crossSeedStubDownloader{
			name: "dl1",
			torrents: []downloader.TorrentItem{
				{Hash: h1, Name: "Solo.Movie", SavePath: aliasRoot, ContentPath: soloAlias, IsCompleted: true},
			},
			files: map[string][]downloader.TorrentFile{
				h1: {
					{Name: "Solo.Movie/Solo.Movie.mkv", Size: 10, Priority: 1, Wanted: true},
					{Name: "Solo.Movie/movie.nfo", Size: 8, Priority: 1, Wanted: true},
				},
			},
		}
		dl2 := &crossSeedStubDownloader{
			name: "dl2",
			torrents: []downloader.TorrentItem{
				{Hash: h2, Name: "Other.Movie", SavePath: realRoot, ContentPath: otherDir, IsCompleted: true},
			},
			files: map[string][]downloader.TorrentFile{
				h2: {{Name: "Other.Movie/Other.Movie.mkv", Size: 11, Priority: 1, Wanted: true}},
			},
		}
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "dl1", Type: downloader.TypeQBittorrent}, dl1)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "dl2", Type: downloader.TypeQBittorrent}, dl2)

		n := AutoDeleteMovedTorrentsBySrcPaths(context.Background(), MoveCleanupDeps{Downloader: mgr}, []MovedSrcCandidate{{
			SrcPath:       filepath.Join(realRoot, "Solo.Movie", "Solo.Movie.mkv"),
			DestLocalPath: destMovie,
			SourceRoot:    realRoot,
		}}, libDir, true)

		if n != 1 || len(dl1.removed) != 1 || dl1.removed[0] != h1 || len(dl1.deleteFiles) != 1 || !dl1.deleteFiles[0] {
			t.Fatalf("expected solo torrent deleted normally with deleteFiles=true, got n=%d removed=%v delFlags=%v", n, dl1.removed, dl1.deleteFiles)
		}
		if len(dl2.removed) != 0 {
			t.Fatalf("expected unrelated dl2 torrent untouched, got removed=%v", dl2.removed)
		}
	})
}
