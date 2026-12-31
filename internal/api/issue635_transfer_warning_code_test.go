package api

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// issue635AddWarningStub 包装 issue631TransferStub，允许在 AddResult 中返回通用 Warning，
// 同时保持对 RecheckTorrents 的实现以便复用全量测试场景。
type issue635AddWarningStub struct {
	*issue631TransferStub
	addWarning string
}

func (s *issue635AddWarningStub) AddTorrent(ctx context.Context, opts downloader.AddOptions) (*downloader.AddResult, error) {
	res, err := s.issue631TransferStub.AddTorrent(ctx, opts)
	if err != nil || res == nil {
		return res, err
	}
	res.Warning = s.addWarning
	return res, nil
}

// issue635NoRecheckStub 不实现 downloader.TorrentRechecker，用于验证目标驱动不支持显式 recheck 的告警码。
type issue635NoRecheckStub struct {
	downloader.Downloader
	name string
	typ  string
	hash string
}

func (s *issue635NoRecheckStub) Name() string { return s.name }
func (s *issue635NoRecheckStub) Type() string { return s.typ }
func (s *issue635NoRecheckStub) AddTorrent(_ context.Context, _ downloader.AddOptions) (*downloader.AddResult, error) {
	return &downloader.AddResult{Hash: s.hash, Name: "MultiEp.S01"}, nil
}

func TestIssue635_TransferTorrentWarningCode(t *testing.T) {
	origDelays := transferTargetFilesPollDelays
	transferTargetFilesPollDelays = []time.Duration{0, time.Millisecond, time.Millisecond}
	defer func() { transferTargetFilesPollDelays = origDelays }()

	ctx := context.Background()
	v1Raw, v1Hash := buildIssue631MultiFileTorrent(t, false)

	unwantedSrcFiles := func() []downloader.TorrentFile {
		return []downloader.TorrentFile{
			{Index: 0, Name: "Show.S01/E05.mkv", Size: 1000, Priority: 0, Wanted: false},
			{Index: 1, Name: "Show.S01/E06.mkv", Size: 2000, Priority: 1, Wanted: true},
		}
	}
	allWantedSrcFiles := func() []downloader.TorrentFile {
		return []downloader.TorrentFile{
			{Index: 0, Name: "Show.S01/E05.mkv", Size: 1000, Priority: 1, Wanted: true},
			{Index: 1, Name: "Show.S01/E06.mkv", Size: 2000, Priority: 1, Wanted: true},
		}
	}
	matchedDstFiles := func() [][]downloader.TorrentFile {
		return [][]downloader.TorrentFile{{
			{Index: 0, Name: "Show.S01/E05.mkv", Size: 1000, Priority: 1, Wanted: true},
			{Index: 1, Name: "Show.S01/E06.mkv", Size: 2000, Priority: 1, Wanted: true},
		}}
	}

	// 1. 非原子排除路径 poll / map / set 三条失败路径均返回 selection_guard_failed，Rechecked=false 且不启动
	t.Run("selection_guard_failed_all_three_paths", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			dstFileSeq   [][]downloader.TorrentFile
			setWantedErr error
			wantMsgPart  string
		}{
			{
				name:        "poll_failed",
				dstFileSeq:  [][]downloader.TorrentFile{{}},
				wantMsgPart: "获取目标文件清单失败",
			},
			{
				name: "map_failed",
				dstFileSeq: [][]downloader.TorrentFile{{
					{Index: 0, Name: "Unrelated.mkv", Size: 9999, Priority: 1, Wanted: true},
				}},
				wantMsgPart: "对齐源端未勾选文件失败",
			},
			{
				name:         "set_wanted_failed",
				dstFileSeq:   matchedDstFiles(),
				setWantedErr: errors.New("filePrio 500"),
				wantMsgPart:  "应用源端文件勾选失败",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				src := &issue631TransferStub{
					name:        "qb-src",
					typ:         downloader.TypeQBittorrent,
					hash:        v1Hash,
					exportBytes: v1Raw,
					srcFiles:    unwantedSrcFiles(),
				}
				dst := &issue631TransferStub{
					name:         "qb-dst",
					typ:          downloader.TypeQBittorrent,
					hash:         v1Hash,
					dstFileSeq:   tc.dstFileSeq,
					setWantedErr: tc.setWantedErr,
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
					t.Fatalf("expected partial success response, got err=%v", err)
				}
				if resp == nil || !resp.Success || resp.Rechecked {
					t.Fatalf("unexpected response: %+v", resp)
				}
				if resp.WarningCode != pluginsdk.TransferWarningSelectionGuardFailed {
					t.Fatalf("WarningCode = %q, want %q", resp.WarningCode, pluginsdk.TransferWarningSelectionGuardFailed)
				}
				if len(dst.started) != 0 || len(dst.rechecked) != 0 {
					t.Fatalf("target must stay paused without recheck/start: started=%v rechecked=%v", dst.started, dst.rechecked)
				}
				if !strings.Contains(resp.Message, tc.wantMsgPart) || !strings.Contains(resp.Message, "目标种子已保持暂停、未自动启动") {
					t.Fatalf("unexpected Message: %q", resp.Message)
				}
			})
		}
	})

	// 2. alreadyExists && hasSourceUnwanted 返回 already_exists_selection_kept
	t.Run("already_exists_selection_kept", func(t *testing.T) {
		src := &issue631TransferStub{
			name:        "qb-src",
			typ:         downloader.TypeQBittorrent,
			hash:        v1Hash,
			exportBytes: v1Raw,
			srcFiles:    unwantedSrcFiles(),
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
			Recheck:          true,
		})
		if err != nil {
			t.Fatalf("TransferTorrent failed: %v", err)
		}
		if resp.WarningCode != pluginsdk.TransferWarningAlreadyExistsSelectionKept || !resp.AlreadyExists || !resp.Rechecked {
			t.Fatalf("unexpected response: %+v", resp)
		}
		if !strings.Contains(resp.Message, "目标种子已存在，未覆盖其现有文件勾选状态") {
			t.Fatalf("unexpected Message: %q", resp.Message)
		}
	})

	// 3. recheck 不支持或触发失败返回 recheck_failed
	t.Run("recheck_failed_unsupported_and_error", func(t *testing.T) {
		t.Run("driver_unsupported", func(t *testing.T) {
			src := &issue631TransferStub{
				name:        "qb-src",
				typ:         downloader.TypeQBittorrent,
				hash:        v1Hash,
				exportBytes: v1Raw,
				srcFiles:    allWantedSrcFiles(),
			}
			dst := &issue635NoRecheckStub{
				name: "custom-dst",
				typ:  "custom",
				hash: v1Hash,
			}
			mm := downloader.NewMultiManager(nil)
			mm.RegisterDriver(downloader.InstanceConfig{Name: "qb-src", Type: downloader.TypeQBittorrent}, src)
			mm.RegisterDriver(downloader.InstanceConfig{Name: "custom-dst", Type: "custom"}, dst)

			ad := &pluginDownloaderAdapter{dl: mm}
			resp, err := ad.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
				SourceDownloader: "qb-src",
				TargetDownloader: "custom-dst",
				Hash:             v1Hash,
				Recheck:          true,
			})
			if err != nil {
				t.Fatalf("TransferTorrent failed: %v", err)
			}
			if resp.WarningCode != pluginsdk.TransferWarningRecheckFailed || resp.Rechecked {
				t.Fatalf("unexpected response: %+v", resp)
			}
			if !strings.Contains(resp.Message, "不支持显式 recheck") {
				t.Fatalf("unexpected Message: %q", resp.Message)
			}
		})

		t.Run("trigger_error", func(t *testing.T) {
			src := &issue631TransferStub{
				name:        "qb-src",
				typ:         downloader.TypeQBittorrent,
				hash:        v1Hash,
				exportBytes: v1Raw,
				srcFiles:    allWantedSrcFiles(),
			}
			dst := &issue631TransferStub{
				name:       "qb-dst",
				typ:        downloader.TypeQBittorrent,
				hash:       v1Hash,
				recheckErr: errors.New("recheck rpc timeout"),
			}
			mm := downloader.NewMultiManager(nil)
			mm.RegisterDriver(downloader.InstanceConfig{Name: "qb-src", Type: downloader.TypeQBittorrent}, src)
			mm.RegisterDriver(downloader.InstanceConfig{Name: "qb-dst", Type: downloader.TypeQBittorrent}, dst)

			ad := &pluginDownloaderAdapter{dl: mm}
			resp, err := ad.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
				SourceDownloader: "qb-src",
				TargetDownloader: "qb-dst",
				Hash:             v1Hash,
				Recheck:          true,
			})
			if err != nil {
				t.Fatalf("TransferTorrent failed: %v", err)
			}
			if resp.WarningCode != pluginsdk.TransferWarningRecheckFailed || resp.Rechecked {
				t.Fatalf("unexpected response: %+v", resp)
			}
			if !strings.Contains(resp.Message, "触发 recheck 失败") {
				t.Fatalf("unexpected Message: %q", resp.Message)
			}
		})
	})

	// 4. 非原子路径应用勾选后 StartTorrents 失败返回 start_failed
	t.Run("start_failed", func(t *testing.T) {
		src := &issue631TransferStub{
			name:        "qb-src",
			typ:         downloader.TypeQBittorrent,
			hash:        v1Hash,
			exportBytes: v1Raw,
			srcFiles:    unwantedSrcFiles(),
		}
		dst := &issue631TransferStub{
			name:       "qb-dst",
			typ:        downloader.TypeQBittorrent,
			hash:       v1Hash,
			dstFileSeq: matchedDstFiles(),
			startErr:   errors.New("resume rejected"),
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
			t.Fatalf("TransferTorrent failed: %v", err)
		}
		if resp.WarningCode != pluginsdk.TransferWarningStartFailed || !resp.Rechecked {
			t.Fatalf("unexpected response: %+v", resp)
		}
		if !strings.Contains(resp.Message, "恢复启动失败") {
			t.Fatalf("unexpected Message: %q", resp.Message)
		}
	})

	// 5. 多告警并发优先级收敛验证
	t.Run("priority_already_exists_beats_recheck_failed", func(t *testing.T) {
		src := &issue631TransferStub{
			name:        "qb-src",
			typ:         downloader.TypeQBittorrent,
			hash:        v1Hash,
			exportBytes: v1Raw,
			srcFiles:    unwantedSrcFiles(),
		}
		dst := &issue631TransferStub{
			name:          "qb-dst",
			typ:           downloader.TypeQBittorrent,
			hash:          v1Hash,
			alreadyExists: true,
			recheckErr:    errors.New("recheck failed"),
		}
		mm := downloader.NewMultiManager(nil)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "qb-src", Type: downloader.TypeQBittorrent}, src)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "qb-dst", Type: downloader.TypeQBittorrent}, dst)

		ad := &pluginDownloaderAdapter{dl: mm}
		resp, err := ad.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
			SourceDownloader: "qb-src",
			TargetDownloader: "qb-dst",
			Hash:             v1Hash,
			Recheck:          true,
		})
		if err != nil {
			t.Fatalf("TransferTorrent failed: %v", err)
		}
		if resp.WarningCode != pluginsdk.TransferWarningAlreadyExistsSelectionKept || resp.Rechecked {
			t.Fatalf("WarningCode = %q (rechecked=%v), want %q", resp.WarningCode, resp.Rechecked, pluginsdk.TransferWarningAlreadyExistsSelectionKept)
		}
		if !strings.Contains(resp.Message, "未覆盖其现有文件勾选状态") || !strings.Contains(resp.Message, "触发 recheck 失败") {
			t.Fatalf("expected both warning messages preserved, got %q", resp.Message)
		}
	})

	t.Run("priority_start_failed_beats_recheck_failed", func(t *testing.T) {
		src := &issue631TransferStub{
			name:        "qb-src",
			typ:         downloader.TypeQBittorrent,
			hash:        v1Hash,
			exportBytes: v1Raw,
			srcFiles:    unwantedSrcFiles(),
		}
		dst := &issue631TransferStub{
			name:       "qb-dst",
			typ:        downloader.TypeQBittorrent,
			hash:       v1Hash,
			dstFileSeq: matchedDstFiles(),
			recheckErr: errors.New("recheck failed"),
			startErr:   errors.New("start failed"),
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
			t.Fatalf("TransferTorrent failed: %v", err)
		}
		if resp.WarningCode != pluginsdk.TransferWarningStartFailed || resp.Rechecked {
			t.Fatalf("WarningCode = %q (rechecked=%v), want %q", resp.WarningCode, resp.Rechecked, pluginsdk.TransferWarningStartFailed)
		}
		if !strings.Contains(resp.Message, "触发 recheck 失败") || !strings.Contains(resp.Message, "恢复启动失败") {
			t.Fatalf("expected both warning messages preserved, got %q", resp.Message)
		}
	})

	// 6. 普通成功、源端全选 alreadyExists、以及仅有通用 addRes.Warning 时 WarningCode 均为空字符串
	t.Run("empty_warning_code_for_normal_success_full_already_exists_and_generic_warning", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			alreadyExists bool
			addWarning    string
			wantMessage   string
		}{
			{
				name:        "normal_success",
				wantMessage: "ok",
			},
			{
				name:          "all_wanted_already_exists",
				alreadyExists: true,
				wantMessage:   "ok",
			},
			{
				name:        "generic_add_warning_only",
				addWarning:  "分类创建跳过",
				wantMessage: "分类创建跳过",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				src := &issue631TransferStub{
					name:        "qb-src",
					typ:         downloader.TypeQBittorrent,
					hash:        v1Hash,
					exportBytes: v1Raw,
					srcFiles:    allWantedSrcFiles(),
				}
				dst := &issue635AddWarningStub{
					issue631TransferStub: &issue631TransferStub{
						name:          "qb-dst",
						typ:           downloader.TypeQBittorrent,
						hash:          v1Hash,
						alreadyExists: tc.alreadyExists,
					},
					addWarning: tc.addWarning,
				}
				mm := downloader.NewMultiManager(nil)
				mm.RegisterDriver(downloader.InstanceConfig{Name: "qb-src", Type: downloader.TypeQBittorrent}, src)
				mm.RegisterDriver(downloader.InstanceConfig{Name: "qb-dst", Type: downloader.TypeQBittorrent}, dst)

				ad := &pluginDownloaderAdapter{dl: mm}
				resp, err := ad.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
					SourceDownloader: "qb-src",
					TargetDownloader: "qb-dst",
					Hash:             v1Hash,
				})
				if err != nil {
					t.Fatalf("TransferTorrent failed: %v", err)
				}
				if resp.WarningCode != "" {
					t.Fatalf("WarningCode = %q, want empty", resp.WarningCode)
				}
				if resp.Message != tc.wantMessage {
					t.Fatalf("Message = %q, want %q", resp.Message, tc.wantMessage)
				}
			})
		}
	})
}
