package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue631TransferStub struct {
	downloader.Downloader
	mu            sync.Mutex
	name          string
	typ           string
	hash          string
	exportBytes   []byte
	srcFiles      []downloader.TorrentFile
	srcFilesErr   error
	dstFileSeq    [][]downloader.TorrentFile
	dstFilesErr   error
	dstFilesCalls int
	setWantedErr  error
	recheckErr    error
	startErr      error
	alreadyExists bool

	events       []string
	addOpts      []downloader.AddOptions
	stopped      []string
	started      []string
	rechecked    []string
	unwantedSets [][]int
}

func (s *issue631TransferStub) Name() string { return s.name }
func (s *issue631TransferStub) Type() string { return s.typ }

func (s *issue631TransferStub) ListTorrents(_ context.Context, _ downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return []downloader.TorrentItem{{Hash: s.hash, Name: "MultiEp.S01", SavePath: "/downloads/tv"}}, nil
}

func (s *issue631TransferStub) ExportTorrent(_ context.Context, _ string) ([]byte, error) {
	return s.exportBytes, nil
}

func (s *issue631TransferStub) GetTorrentFiles(_ context.Context, _ string) ([]downloader.TorrentFile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.srcFilesErr != nil {
		return nil, s.srcFilesErr
	}
	if len(s.srcFiles) > 0 {
		s.events = append(s.events, "src.get_files")
		return append([]downloader.TorrentFile(nil), s.srcFiles...), nil
	}
	s.events = append(s.events, "dst.get_files")
	if s.dstFilesErr != nil {
		return nil, s.dstFilesErr
	}
	if len(s.dstFileSeq) > 0 {
		idx := s.dstFilesCalls
		s.dstFilesCalls++
		if idx >= len(s.dstFileSeq) {
			idx = len(s.dstFileSeq) - 1
		}
		return append([]downloader.TorrentFile(nil), s.dstFileSeq[idx]...), nil
	}
	return nil, nil
}

func (s *issue631TransferStub) SetWantedFiles(_ context.Context, _ string, _ []int, unwantedIDs []int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, "dst.set_wanted")
	s.unwantedSets = append(s.unwantedSets, append([]int(nil), unwantedIDs...))
	return s.setWantedErr
}

func (s *issue631TransferStub) AddTorrent(_ context.Context, opts downloader.AddOptions) (*downloader.AddResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, "dst.add")
	s.addOpts = append(s.addOpts, opts)
	return &downloader.AddResult{
		Hash:          s.hash,
		Name:          "MultiEp.S01",
		AlreadyExists: s.alreadyExists,
	}, nil
}

func (s *issue631TransferStub) StopTorrents(_ context.Context, hashes []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, "stop")
	s.stopped = append(s.stopped, hashes...)
	return nil
}

func (s *issue631TransferStub) StartTorrents(_ context.Context, hashes []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, "dst.start")
	s.started = append(s.started, hashes...)
	return s.startErr
}

func (s *issue631TransferStub) RecheckTorrents(_ context.Context, hashes []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, "dst.recheck")
	s.rechecked = append(s.rechecked, hashes...)
	return s.recheckErr
}

func buildIssue631MultiFileTorrent(t *testing.T, withPad bool) ([]byte, string) {
	t.Helper()
	files := []any{
		map[string]any{"length": int64(1000), "path": []any{"E05.mkv"}},
		map[string]any{"length": int64(2000), "path": []any{"E06.mkv"}},
	}
	info := map[string]any{
		"name":         "Show.S01",
		"piece length": int64(16384),
		"pieces":       strings.Repeat("a", 20),
	}
	if withPad {
		info["meta version"] = int64(2)
		files = []any{
			map[string]any{"length": int64(1000), "path": []any{"E05.mkv"}},
			map[string]any{"length": int64(15384), "attr": "p", "path": []any{".pad", "15384"}},
			map[string]any{"length": int64(2000), "path": []any{"E06.mkv"}},
		}
	}
	info["files"] = files
	raw, err := downloader.BencodeEncode(map[string]any{
		"announce": "https://tracker.example.invalid/announce?passkey=SECRET_631",
		"info":     info,
	})
	if err != nil {
		t.Fatal(err)
	}
	h, err := downloader.ExtractInfoHash(raw, "")
	if err != nil {
		t.Fatal(err)
	}
	return raw, h
}

func TestIssue631_TransferTorrentInheritsUnwantedFiles(t *testing.T) {
	origDelays := transferTargetFilesPollDelays
	transferTargetFilesPollDelays = []time.Duration{0, time.Millisecond, time.Millisecond}
	defer func() { transferTargetFilesPollDelays = origDelays }()

	ctx := context.Background()
	v1Raw, v1Hash := buildIssue631MultiFileTorrent(t, false)
	padRaw, padHash := buildIssue631MultiFileTorrent(t, true)

	t.Run("qb_to_tr_v1_uses_atomic_files_unwanted", func(t *testing.T) {
		var (
			mu          sync.Mutex
			trAddArgs   map[string]any
			trVerifyIDs []string
			trSetCalls  int
		)
		trSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var req struct {
				Method    string         `json:"method"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(body, &req)
			w.Header().Set("Content-Type", "application/json")
			mu.Lock()
			defer mu.Unlock()
			switch req.Method {
			case "session-get":
				_ = json.NewEncoder(w).Encode(map[string]any{"result": "success", "arguments": map[string]any{"rpc-version": 17}})
			case "torrent-add":
				trAddArgs = req.Arguments
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": "success",
					"arguments": map[string]any{
						"torrent-added": map[string]any{"id": 1, "name": "Show.S01", "hashString": v1Hash},
					},
				})
			case "torrent-verify":
				if ids, ok := req.Arguments["ids"].([]any); ok {
					for _, id := range ids {
						trVerifyIDs = append(trVerifyIDs, id.(string))
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"result": "success", "arguments": map[string]any{}})
			case "torrent-set":
				trSetCalls++
				_ = json.NewEncoder(w).Encode(map[string]any{"result": "success", "arguments": map[string]any{}})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"result": "success", "arguments": map[string]any{}})
			}
		}))
		defer trSrv.Close()

		src := &issue631TransferStub{
			name:        "qb-src",
			typ:         downloader.TypeQBittorrent,
			hash:        v1Hash,
			exportBytes: v1Raw,
			srcFiles: []downloader.TorrentFile{
				{Index: 0, Name: "Show.S01/E05.mkv", Size: 1000, Priority: 0, Wanted: false},
				{Index: 1, Name: "Show.S01/E06.mkv", Size: 2000, Priority: 1, Wanted: true},
			},
		}
		mm := downloader.NewMultiManager(trSrv.Client())
		mm.RegisterDriver(downloader.InstanceConfig{Name: "qb-src", Type: downloader.TypeQBittorrent}, src)
		if _, err := mm.Register(downloader.InstanceConfig{Name: "tr-dst", Type: downloader.TypeTransmission, BaseURL: trSrv.URL}); err != nil {
			t.Fatal(err)
		}

		ad := &pluginDownloaderAdapter{dl: mm}
		resp, err := ad.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
			SourceDownloader: "qb-src",
			TargetDownloader: "tr-dst",
			Hash:             v1Hash,
			Paused:           false,
			Recheck:          true,
			StopSource:       true,
		})
		if err != nil {
			t.Fatalf("TransferTorrent qB->TR failed: %v", err)
		}
		if !resp.Success || !resp.SourceStopped || !resp.Rechecked || resp.Message != "ok" {
			t.Fatalf("unexpected response: %+v", resp)
		}

		mu.Lock()
		defer mu.Unlock()
		unwanted, ok := trAddArgs["files-unwanted"].([]any)
		if !ok || len(unwanted) != 1 || int(unwanted[0].(float64)) != 0 {
			t.Fatalf("expected atomic files-unwanted=[0], got %#v", trAddArgs["files-unwanted"])
		}
		if paused, exists := trAddArgs["paused"]; exists && paused == true {
			t.Fatalf("atomic TR transfer should respect Paused=false, got %#v", trAddArgs["paused"])
		}
		if trSetCalls != 0 {
			t.Fatalf("atomic TR transfer should not issue extra torrent-set, got %d", trSetCalls)
		}
		if !slices.Equal(trVerifyIDs, []string{v1Hash}) {
			t.Fatalf("expected torrent-verify=[%s], got %v", v1Hash, trVerifyIDs)
		}
	})

	t.Run("qb_to_qb_paused_add_poll_set_recheck_start_order", func(t *testing.T) {
		src := &issue631TransferStub{
			name:        "qb-src",
			typ:         downloader.TypeQBittorrent,
			hash:        v1Hash,
			exportBytes: v1Raw,
			srcFiles: []downloader.TorrentFile{
				{Index: 0, Name: "Show.S01/E05.mkv", Size: 1000, Priority: 0, Wanted: false},
				{Index: 1, Name: "Show.S01/E06.mkv", Size: 2000, Priority: 1, Wanted: true},
			},
		}
		dst := &issue631TransferStub{
			name: "qb-dst",
			typ:  downloader.TypeQBittorrent,
			hash: v1Hash,
			// 首次轮询返回空列表，二次轮询就绪
			dstFileSeq: [][]downloader.TorrentFile{
				{},
				{
					{Index: 0, Name: "Show.S01/E05.mkv", Size: 1000, Priority: 1, Wanted: true},
					{Index: 1, Name: "Show.S01/E06.mkv", Size: 2000, Priority: 1, Wanted: true},
				},
			},
		}
		mm := downloader.NewMultiManager(nil)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "qb-src", Type: downloader.TypeQBittorrent}, src)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "qb-dst", Type: downloader.TypeQBittorrent}, dst)

		ad := &pluginDownloaderAdapter{dl: mm}
		resp, err := ad.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
			SourceDownloader: "qb-src",
			TargetDownloader: "qb-dst",
			Hash:             v1Hash,
			Paused:           false,
			Recheck:          true,
		})
		if err != nil {
			t.Fatalf("TransferTorrent qB->qB failed: %v", err)
		}
		if !resp.Success || !resp.Rechecked || resp.Message != "ok" {
			t.Fatalf("unexpected resp: %+v", resp)
		}
		if len(dst.addOpts) != 1 || !dst.addOpts[0].Paused {
			t.Fatalf("qB target must be added paused before SetWantedFiles, got %+v", dst.addOpts)
		}
		wantOrder := []string{"dst.add", "dst.get_files", "dst.get_files", "dst.set_wanted", "dst.recheck", "dst.start"}
		if !slices.Equal(dst.events, wantOrder) {
			t.Fatalf("unexpected target event order: got %v want %v", dst.events, wantOrder)
		}
		if len(dst.unwantedSets) != 1 || !slices.Equal(dst.unwantedSets[0], []int{0}) {
			t.Fatalf("expected SetWantedFiles unwanted=[0], got %v", dst.unwantedSets)
		}
	})

	t.Run("qb_to_tr_hybrid_with_pad_files_uses_paused_path_alignment", func(t *testing.T) {
		src := &issue631TransferStub{
			name:        "qb-src",
			typ:         downloader.TypeQBittorrent,
			hash:        padHash,
			exportBytes: padRaw,
			// qB 隐藏 .pad 文件，E06 在 qB 是索引 1
			srcFiles: []downloader.TorrentFile{
				{Index: 0, Name: "Show.S01/E05.mkv", Size: 1000, Priority: 1, Wanted: true},
				{Index: 1, Name: "Show.S01/E06.mkv", Size: 2000, Priority: 0, Wanted: false},
			},
		}
		dst := &issue631TransferStub{
			name: "tr-dst",
			typ:  downloader.TypeTransmission,
			hash: padHash,
			// TR 保留 .pad 文件在索引 1，导致 E06 偏移到索引 2
			dstFileSeq: [][]downloader.TorrentFile{{
				{Index: 0, Name: "Show.S01/E05.mkv", Size: 1000, Priority: 1, Wanted: true},
				{Index: 1, Name: "Show.S01/.pad/15384", Size: 15384, Priority: 1, Wanted: true},
				{Index: 2, Name: "Show.S01/E06.mkv", Size: 2000, Priority: 1, Wanted: true},
			}},
		}
		mm := downloader.NewMultiManager(nil)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "qb-src", Type: downloader.TypeQBittorrent}, src)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "tr-dst", Type: downloader.TypeTransmission}, dst)

		ad := &pluginDownloaderAdapter{dl: mm}
		resp, err := ad.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
			SourceDownloader: "qb-src",
			TargetDownloader: "tr-dst",
			Hash:             padHash,
			Paused:           false,
		})
		if err != nil {
			t.Fatalf("TransferTorrent hybrid failed: %v", err)
		}
		if !resp.Success || resp.Message != "ok" {
			t.Fatalf("unexpected resp: %+v", resp)
		}
		if len(dst.addOpts) != 1 || !dst.addOpts[0].Paused || len(dst.addOpts[0].UnwantedFiles) != 0 {
			t.Fatalf("hybrid pad torrent must use paused add without raw UnwantedFiles, got %+v", dst.addOpts)
		}
		if len(dst.unwantedSets) != 1 || !slices.Equal(dst.unwantedSets[0], []int{2}) {
			t.Fatalf("expected path-aligned TR unwanted index [2], got %v", dst.unwantedSets)
		}
		if len(dst.started) != 1 {
			t.Fatalf("expected target started after alignment, got %v", dst.started)
		}
	})

	t.Run("source_get_files_failure_fails_closed_before_stop_source_and_sanitizes", func(t *testing.T) {
		src := &issue631TransferStub{
			name:        "qb-src",
			typ:         downloader.TypeQBittorrent,
			hash:        v1Hash,
			exportBytes: v1Raw,
			srcFilesErr: errors.New("Get http://admin:SECRET_PASS@10.0.0.9:8080/api/v2/torrents/files?passkey=SECRET_PK: timeout"),
		}
		dst := &issue631TransferStub{name: "tr-dst", typ: downloader.TypeTransmission, hash: v1Hash}
		mm := downloader.NewMultiManager(nil)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "qb-src", Type: downloader.TypeQBittorrent}, src)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "tr-dst", Type: downloader.TypeTransmission}, dst)

		ad := &pluginDownloaderAdapter{dl: mm}
		resp, err := ad.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
			SourceDownloader: "qb-src",
			TargetDownloader: "tr-dst",
			Hash:             v1Hash,
			StopSource:       true,
		})
		if err == nil || resp != nil {
			t.Fatalf("expected fail-closed error when source GetTorrentFiles fails, got resp=%+v err=%v", resp, err)
		}
		if len(src.stopped) != 0 {
			t.Fatalf("source must not be stopped when GetTorrentFiles fails, stopped=%v", src.stopped)
		}
		if len(dst.addOpts) != 0 {
			t.Fatalf("target must not receive AddTorrent when source GetTorrentFiles fails")
		}
		for _, secret := range []string{"SECRET_PASS", "SECRET_PK", "10.0.0.9"} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaked sensitive token %q: %v", secret, err)
			}
		}
	})

	t.Run("target_set_wanted_failure_keeps_target_paused_skips_recheck_and_returns_hash", func(t *testing.T) {
		src := &issue631TransferStub{
			name:        "qb-src",
			typ:         downloader.TypeQBittorrent,
			hash:        v1Hash,
			exportBytes: v1Raw,
			srcFiles: []downloader.TorrentFile{
				{Index: 0, Name: "Show.S01/E05.mkv", Size: 1000, Priority: 0, Wanted: false},
				{Index: 1, Name: "Show.S01/E06.mkv", Size: 2000, Priority: 1, Wanted: true},
			},
		}
		dst := &issue631TransferStub{
			name: "qb-dst",
			typ:  downloader.TypeQBittorrent,
			hash: v1Hash,
			dstFileSeq: [][]downloader.TorrentFile{{
				{Index: 0, Name: "Show.S01/E05.mkv", Size: 1000, Priority: 1, Wanted: true},
				{Index: 1, Name: "Show.S01/E06.mkv", Size: 2000, Priority: 1, Wanted: true},
			}},
			setWantedErr: errors.New("Post http://admin:SECRET_DST@10.0.0.8:8080/api/v2/torrents/filePrio: 500"),
		}
		mm := downloader.NewMultiManager(nil)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "qb-src", Type: downloader.TypeQBittorrent}, src)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "qb-dst", Type: downloader.TypeQBittorrent}, dst)

		ad := &pluginDownloaderAdapter{dl: mm}
		resp, err := ad.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
			SourceDownloader: "qb-src",
			TargetDownloader: "qb-dst",
			Hash:             v1Hash,
			Paused:           false,
			Recheck:          true,
		})
		if err != nil {
			t.Fatalf("expected structured partial success with target hash, got err=%v", err)
		}
		if resp == nil || !resp.Success || resp.Hash != v1Hash || resp.Rechecked {
			t.Fatalf("unexpected response: %+v", resp)
		}
		if len(dst.started) != 0 {
			t.Fatalf("fail-closed guard violated: target must stay paused, started=%v", dst.started)
		}
		if len(dst.rechecked) != 0 {
			t.Fatalf("fail-closed guard violated: recheck must be skipped when SetWantedFiles fails, rechecked=%v", dst.rechecked)
		}
		if !strings.Contains(resp.Message, "目标种子已保持暂停、未自动启动") {
			t.Fatalf("expected paused guard warning in message, got %q", resp.Message)
		}
		for _, secret := range []string{"SECRET_DST", "10.0.0.8"} {
			if strings.Contains(resp.Message, secret) {
				t.Fatalf("message leaked %q: %q", secret, resp.Message)
			}
		}
	})

	t.Run("target_poll_timeout_or_mapping_failure_keeps_target_paused", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			dstFileSeq [][]downloader.TorrentFile
			wantSubstr string
		}{
			{
				name:       "poll_timeout",
				dstFileSeq: [][]downloader.TorrentFile{{}},
				wantSubstr: "获取目标文件清单失败",
			},
			{
				name: "mapping_failure",
				dstFileSeq: [][]downloader.TorrentFile{{
					{Index: 0, Name: "Completely.Different.mkv", Size: 99999, Priority: 1, Wanted: true},
				}},
				wantSubstr: "对齐源端未勾选文件失败",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				src := &issue631TransferStub{
					name:        "qb-src",
					typ:         downloader.TypeQBittorrent,
					hash:        v1Hash,
					exportBytes: v1Raw,
					srcFiles: []downloader.TorrentFile{
						{Index: 0, Name: "Show.S01/E05.mkv", Size: 1000, Priority: 0, Wanted: false},
						{Index: 1, Name: "Show.S01/E06.mkv", Size: 2000, Priority: 1, Wanted: true},
					},
				}
				dst := &issue631TransferStub{
					name:       "qb-dst",
					typ:        downloader.TypeQBittorrent,
					hash:       v1Hash,
					dstFileSeq: tc.dstFileSeq,
				}
				mm := downloader.NewMultiManager(nil)
				mm.RegisterDriver(downloader.InstanceConfig{Name: "qb-src", Type: downloader.TypeQBittorrent}, src)
				mm.RegisterDriver(downloader.InstanceConfig{Name: "qb-dst", Type: downloader.TypeQBittorrent}, dst)

				ad := &pluginDownloaderAdapter{dl: mm}
				resp, err := ad.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
					SourceDownloader: "qb-src",
					TargetDownloader: "qb-dst",
					Hash:             v1Hash,
					Paused:           false,
					Recheck:          true,
				})
				if err != nil {
					t.Fatalf("expected structured partial success, got err=%v", err)
				}
				if resp == nil || !resp.Success || resp.Hash != v1Hash || resp.Rechecked {
					t.Fatalf("unexpected response: %+v", resp)
				}
				if len(dst.started) != 0 || len(dst.rechecked) != 0 || len(dst.unwantedSets) != 0 {
					t.Fatalf("fail-closed guard violated: started=%v rechecked=%v unwanted=%v", dst.started, dst.rechecked, dst.unwantedSets)
				}
				if !strings.Contains(resp.Message, tc.wantSubstr) || !strings.Contains(resp.Message, "目标种子已保持暂停、未自动启动") {
					t.Fatalf("unexpected message: %q", resp.Message)
				}
			})
		}
	})

	t.Run("target_already_exists_preserves_existing_selection_and_warns", func(t *testing.T) {
		src := &issue631TransferStub{
			name:        "qb-src",
			typ:         downloader.TypeQBittorrent,
			hash:        v1Hash,
			exportBytes: v1Raw,
			srcFiles: []downloader.TorrentFile{
				{Index: 0, Name: "Show.S01/E05.mkv", Size: 1000, Priority: 0, Wanted: false},
				{Index: 1, Name: "Show.S01/E06.mkv", Size: 2000, Priority: 1, Wanted: true},
			},
		}
		dst := &issue631TransferStub{
			name:          "qb-dst",
			typ:           downloader.TypeQBittorrent,
			hash:          v1Hash,
			alreadyExists: true,
		}
		mm := downloader.NewMultiManager(nil)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "qb-src", Type: downloader.TypeQBittorrent}, src)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "qb-dst", Type: downloader.TypeQBittorrent}, dst)

		ad := &pluginDownloaderAdapter{dl: mm}
		resp, err := ad.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
			SourceDownloader: "qb-src",
			TargetDownloader: "qb-dst",
			Hash:             v1Hash,
			Paused:           false,
			Recheck:          true,
		})
		if err != nil {
			t.Fatalf("TransferTorrent already_exists failed: %v", err)
		}
		if !resp.Success || !resp.AlreadyExists || !resp.Rechecked {
			t.Fatalf("unexpected response: %+v", resp)
		}
		if len(dst.unwantedSets) != 0 || len(dst.started) != 0 {
			t.Fatalf("already_exists target must not overwrite selection or start, unwanted=%v started=%v", dst.unwantedSets, dst.started)
		}
		if !strings.Contains(resp.Message, "目标种子已存在，未覆盖其现有文件勾选状态") {
			t.Fatalf("expected already-exists notice in message, got %q", resp.Message)
		}
	})

	t.Run("all_wanted_source_has_zero_extra_overhead", func(t *testing.T) {
		src := &issue631TransferStub{
			name:        "qb-src",
			typ:         downloader.TypeQBittorrent,
			hash:        v1Hash,
			exportBytes: v1Raw,
			srcFiles: []downloader.TorrentFile{
				{Index: 0, Name: "Show.S01/E05.mkv", Size: 1000, Priority: 1, Wanted: true},
				{Index: 1, Name: "Show.S01/E06.mkv", Size: 2000, Priority: 1, Wanted: true},
			},
		}
		dst := &issue631TransferStub{name: "qb-dst", typ: downloader.TypeQBittorrent, hash: v1Hash}
		mm := downloader.NewMultiManager(nil)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "qb-src", Type: downloader.TypeQBittorrent}, src)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "qb-dst", Type: downloader.TypeQBittorrent}, dst)

		ad := &pluginDownloaderAdapter{dl: mm}
		resp, err := ad.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
			SourceDownloader: "qb-src",
			TargetDownloader: "qb-dst",
			Hash:             v1Hash,
			Paused:           false,
		})
		if err != nil {
			t.Fatalf("TransferTorrent all-wanted failed: %v", err)
		}
		if !resp.Success || resp.Message != "ok" {
			t.Fatalf("unexpected response: %+v", resp)
		}
		if len(dst.addOpts) != 1 || dst.addOpts[0].Paused {
			t.Fatalf("all-wanted transfer must not force paused, got %+v", dst.addOpts)
		}
		if !slices.Equal(dst.events, []string{"dst.add"}) {
			t.Fatalf("all-wanted transfer should only call dst.add, got %v", dst.events)
		}
	})
}

func TestIssue631_MapSourceUnwantedFilesToTarget(t *testing.T) {
	// 1. 剥离首段顶层目录前缀匹配
	src := []downloader.TorrentFile{
		{Index: 0, Name: "Show.S01\\Sub\\E05.mkv", Size: 1000, Wanted: false},
		{Index: 1, Name: "Show.S01\\Sub\\E06.mkv", Size: 2000, Wanted: true},
	}
	dst := []downloader.TorrentFile{
		{Index: 10, Name: "Sub/E05.mkv", Size: 1000, Wanted: true},
		{Index: 11, Name: "Sub/E06.mkv", Size: 2000, Wanted: true},
	}
	got, err := mapSourceUnwantedFilesToTarget(src, []int{0}, dst)
	if err != nil || !slices.Equal(got, []int{10}) {
		t.Fatalf("prefix-stripped match failed: got=%v err=%v", got, err)
	}

	// 2. 路径不同但文件数量与逐项 Size 完全一致时安全回退按索引映射
	dstRenamed := []downloader.TorrentFile{
		{Index: 0, Name: "Renamed0.mkv", Size: 1000, Wanted: true},
		{Index: 1, Name: "Renamed1.mkv", Size: 2000, Wanted: true},
	}
	got, err = mapSourceUnwantedFilesToTarget(src, []int{0}, dstRenamed)
	if err != nil || !slices.Equal(got, []int{0}) {
		t.Fatalf("same-layout size fallback failed: got=%v err=%v", got, err)
	}

	// 3. 路径不同且布局/大小不一致时 Fail-Closed 报错
	dstMismatch := []downloader.TorrentFile{
		{Index: 0, Name: "Other.mkv", Size: 9999, Wanted: true},
	}
	if _, err := mapSourceUnwantedFilesToTarget(src, []int{0}, dstMismatch); err == nil {
		t.Fatal("expected mapping error when path and layout both mismatch")
	}
}

func TestIssue631_ListDownloadersSnapshotFileSelectionFields(t *testing.T) {
	ctx := context.Background()
	qbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/transfer/info":
			_, _ = w.Write([]byte(`{"dl_info_speed":0,"up_info_speed":0}`))
		case "/api/v2/torrents/info":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"hash":        "1111111111111111111111111111111111111101",
					"name":        "Partial.Done",
					"size":        1000,
					"total_size":  2000,
					"amount_left": 0,
					"completed":   1000,
					"progress":    1.0,
					"state":       "stalledUP",
				},
				{
					"hash":        "1111111111111111111111111111111111111102",
					"name":        "All.Unwanted",
					"size":        0,
					"total_size":  2000,
					"amount_left": 0,
					"completed":   0,
					"progress":    1.0,
					"state":       "pausedUP",
				},
				{
					"hash":        "1111111111111111111111111111111111111103",
					"name":        "MetaDL",
					"size":        0,
					"total_size":  -1,
					"amount_left": 0,
					"completed":   0,
					"progress":    0.0,
					"state":       "metaDL",
				},
				{
					"hash":        "1111111111111111111111111111111111111104",
					"name":        "Hybrid.Pad.Full.Seeding",
					"size":        3000,
					"total_size":  3512,
					"amount_left": 0,
					"completed":   3000,
					"progress":    1.0,
					"state":       "stalledUP",
				},
				{
					"hash":        "1111111111111111111111111111111111111105",
					"name":        "FailSafe.Unknown.Done",
					"size":        3000,
					"total_size":  3512,
					"amount_left": 0,
					"completed":   3000,
					"progress":    1.0,
					"state":       "stalledUP",
				},
			})
		case "/api/v2/torrents/files":
			switch r.URL.Query().Get("hash") {
			case "1111111111111111111111111111111111111101":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"index": 0, "name": "Partial.Done/E01.mkv", "size": 1000, "progress": 1.0, "priority": 1},
					{"index": 1, "name": "Partial.Done/E02.mkv", "size": 1000, "progress": 0.0, "priority": 0},
				})
			case "1111111111111111111111111111111111111104":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"index": 0, "name": "Hybrid.Pad.Full.Seeding/E01.mkv", "size": 1000, "progress": 1.0, "priority": 1},
					{"index": 1, "name": "Hybrid.Pad.Full.Seeding/E02.mkv", "size": 2000, "progress": 1.0, "priority": 1},
				})
			case "1111111111111111111111111111111111111105":
				http.Error(w, "upstream busy", http.StatusInternalServerError)
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer qbSrv.Close()

	mm := downloader.NewMultiManager(qbSrv.Client())
	if _, err := mm.Register(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, BaseURL: qbSrv.URL, APIKey: "k"}); err != nil {
		t.Fatal(err)
	}
	ad := &pluginDownloaderAdapter{dl: mm}
	snaps, err := ad.ListDownloaders(ctx)
	if err != nil || len(snaps) != 1 || len(snaps[0].Torrents) != 5 {
		t.Fatalf("ListDownloaders failed: snaps=%+v err=%v", snaps, err)
	}
	byHash := make(map[string]map[string]any, 5)
	for _, row := range snaps[0].Torrents {
		byHash[row["hash"].(string)] = row
	}

	partial := byHash["1111111111111111111111111111111111111101"]
	if partial["size"] != int64(1000) || partial["completed"] != true || partial["total_size"] != int64(2000) ||
		partial["selected_size"] != int64(1000) || partial["has_unwanted_files"] != true || partial["all_files_complete"] != false {
		t.Fatalf("unexpected partial snapshot row: %+v", partial)
	}

	allUnwanted := byHash["1111111111111111111111111111111111111102"]
	if allUnwanted["selected_size"] != int64(0) || allUnwanted["has_unwanted_files"] != true || allUnwanted["all_files_complete"] != false {
		t.Fatalf("all-unwanted snapshot row must keep 0/false values: %+v", allUnwanted)
	}

	meta := byHash["1111111111111111111111111111111111111103"]
	for _, k := range []string{"total_size", "selected_size", "has_unwanted_files", "all_files_complete"} {
		if _, exists := meta[k]; exists {
			t.Fatalf("metaDL snapshot row must omit %q, got %+v", k, meta)
		}
	}

	hybridFull := byHash["1111111111111111111111111111111111111104"]
	if hybridFull["total_size"] != int64(3000) || hybridFull["selected_size"] != int64(3000) ||
		hybridFull["has_unwanted_files"] != false || hybridFull["all_files_complete"] != true {
		t.Fatalf("hybrid pad full seeding snapshot row mismatch: %+v", hybridFull)
	}

	failSafe := byHash["1111111111111111111111111111111111111105"]
	if failSafe["total_size"] != int64(3512) || failSafe["selected_size"] != int64(3000) {
		t.Fatalf("fail-safe snapshot row must keep total_size and selected_size: %+v", failSafe)
	}
	for _, k := range []string{"has_unwanted_files", "all_files_complete"} {
		if _, exists := failSafe[k]; exists {
			t.Fatalf("fail-safe snapshot row must omit %q, got %+v", k, failSafe)
		}
	}
}
