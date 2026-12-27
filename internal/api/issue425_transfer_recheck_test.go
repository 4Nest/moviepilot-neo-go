package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// issue425NoRecheckStub 仅实现基础 Downloader（加源端 ExportTorrent），刻意不实现 TorrentRechecker。
type issue425NoRecheckStub struct {
	downloader.Downloader
	mu         sync.Mutex
	name       string
	typ        string
	hash       string
	addWarning string
	stopped    []string
	started    []string
	addedCount int
}

func (s *issue425NoRecheckStub) Name() string { return s.name }
func (s *issue425NoRecheckStub) Type() string { return s.typ }

func (s *issue425NoRecheckStub) ListTorrents(_ context.Context, _ downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return []downloader.TorrentItem{{Hash: s.hash, Name: "Sample.Movie.2026"}}, nil
}

func (s *issue425NoRecheckStub) ExportTorrent(_ context.Context, _ string) ([]byte, error) {
	return []byte("d4:infod6:lengthi1024e4:name17:Sample.Movie.2026ee"), nil
}

func (s *issue425NoRecheckStub) StopTorrents(_ context.Context, hashes []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = append(s.stopped, hashes...)
	return nil
}

func (s *issue425NoRecheckStub) StartTorrents(_ context.Context, hashes []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started = append(s.started, hashes...)
	return nil
}

func (s *issue425NoRecheckStub) AddTorrent(_ context.Context, _ downloader.AddOptions) (*downloader.AddResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addedCount++
	return &downloader.AddResult{
		Hash:    s.hash,
		Name:    "Sample.Movie.2026",
		Warning: s.addWarning,
	}, nil
}

// issue425RecheckableStub 扩展实现 TorrentRechecker，用于验证正常校验与真实错误处理。
type issue425RecheckableStub struct {
	*issue425NoRecheckStub
	recheckErr    error
	recheckHashes []string
}

func (s *issue425RecheckableStub) RecheckTorrents(_ context.Context, hashes []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recheckHashes = append(s.recheckHashes, hashes...)
	return s.recheckErr
}

func TestIssue425_TransferTorrentRecheckDegradationAndSuccess(t *testing.T) {
	ctx := context.Background()
	const sampleHash = "1111111111222222222233333333334444444444"

	t.Run("unsupported_recheck_degrades_to_success_with_rechecked_false", func(t *testing.T) {
		for _, withLogger := range []bool{false, true} {
			name := "raw_driver"
			if withLogger {
				name = "logged_driver"
			}
			t.Run(name, func(t *testing.T) {
				src := &issue425NoRecheckStub{name: "src-qb", typ: downloader.TypeQBittorrent, hash: sampleHash}
				dst := &issue425NoRecheckStub{name: "dst-custom", typ: "custom", hash: sampleHash}

				mm := downloader.NewMultiManager(nil)
				if withLogger {
					mm.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
				}
				mm.RegisterDriver(downloader.InstanceConfig{Name: "src-qb", Type: downloader.TypeQBittorrent}, src)
				mm.RegisterDriver(downloader.InstanceConfig{Name: "dst-custom", Type: "custom"}, dst)

				adapter := &pluginDownloaderAdapter{dl: mm}
				resp, err := adapter.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
					SourceDownloader: "src-qb",
					TargetDownloader: "dst-custom",
					Hash:             sampleHash,
					Recheck:          true,
					StopSource:       true,
				})
				if err != nil {
					t.Fatalf("expected degraded success when target lacks TorrentRechecker, got err: %v", err)
				}
				if resp == nil || !resp.Success {
					t.Fatalf("expected Success=true response, got %+v", resp)
				}
				if resp.Rechecked {
					t.Fatalf("expected Rechecked=false when recheck unsupported, got %+v", resp)
				}
				if resp.Hash != sampleHash || !resp.SourceStopped {
					t.Fatalf("unexpected response fields: %+v", resp)
				}
				if resp.Message == "" || resp.Message == "ok" || !strings.Contains(resp.Message, "不支持") || !strings.Contains(resp.Message, "recheck") {
					t.Fatalf("expected degradation note in Message, got %q", resp.Message)
				}
				if dst.addedCount != 1 {
					t.Fatalf("expected target AddTorrent called once, got %d", dst.addedCount)
				}
				if len(src.started) != 0 {
					t.Fatalf("source must not be resumed after successful target add, got started=%v", src.started)
				}
			})
		}
	})

	t.Run("unsupported_recheck_preserves_add_warning", func(t *testing.T) {
		src := &issue425NoRecheckStub{name: "src-qb", typ: downloader.TypeQBittorrent, hash: sampleHash}
		dst := &issue425NoRecheckStub{
			name:       "dst-custom",
			typ:        "custom",
			hash:       sampleHash,
			addWarning: "种子已添加但补写标签失败",
		}

		mm := downloader.NewMultiManager(nil)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "src-qb", Type: downloader.TypeQBittorrent}, src)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "dst-custom", Type: "custom"}, dst)

		adapter := &pluginDownloaderAdapter{dl: mm}
		resp, err := adapter.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
			SourceDownloader: "src-qb",
			TargetDownloader: "dst-custom",
			Hash:             sampleHash,
			Recheck:          true,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !resp.Success || resp.Rechecked {
			t.Fatalf("expected Success=true Rechecked=false, got %+v", resp)
		}
		if !strings.Contains(resp.Message, "补写标签失败") || !strings.Contains(resp.Message, "recheck") {
			t.Fatalf("expected both add warning and recheck degradation note in Message, got %q", resp.Message)
		}
	})

	t.Run("supported_recheck_succeeds_with_rechecked_true", func(t *testing.T) {
		src := &issue425NoRecheckStub{name: "src-qb", typ: downloader.TypeQBittorrent, hash: sampleHash}
		dst := &issue425RecheckableStub{
			issue425NoRecheckStub: &issue425NoRecheckStub{name: "dst-qb", typ: downloader.TypeQBittorrent, hash: sampleHash},
		}

		mm := downloader.NewMultiManager(nil)
		mm.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
		mm.RegisterDriver(downloader.InstanceConfig{Name: "src-qb", Type: downloader.TypeQBittorrent}, src)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "dst-qb", Type: downloader.TypeQBittorrent}, dst)

		adapter := &pluginDownloaderAdapter{dl: mm}
		resp, err := adapter.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
			SourceDownloader: "src-qb",
			TargetDownloader: "dst-qb",
			Hash:             sampleHash,
			Recheck:          true,
		})
		if err != nil {
			t.Fatalf("TransferTorrent failed: %v", err)
		}
		if !resp.Success || !resp.Rechecked || resp.Message != "ok" {
			t.Fatalf("expected Success=true Rechecked=true Message=ok, got %+v", resp)
		}
		if !slices.Equal(dst.recheckHashes, []string{sampleHash}) {
			t.Fatalf("expected RecheckTorrents called with [%s], got %v", sampleHash, dst.recheckHashes)
		}
	})

	t.Run("transmission_target_triggers_torrent_verify_and_returns_rechecked_true", func(t *testing.T) {
		var (
			mu        sync.Mutex
			verifyIDs []string
			addCalls  int
		)
		trSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var req struct {
				Method    string         `json:"method"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(body, &req)

			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case "session-get":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result":    "success",
					"arguments": map[string]any{"rpc-version": 17, "version": "4.0.0"},
				})
			case "torrent-add":
				addCalls++
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": "success",
					"arguments": map[string]any{
						"torrent-added": map[string]any{
							"id":         10,
							"name":       "Sample.Movie.2026",
							"hashString": sampleHash,
						},
					},
				})
			case "torrent-verify":
				if ids, ok := req.Arguments["ids"].([]any); ok {
					for _, id := range ids {
						if s, ok := id.(string); ok {
							verifyIDs = append(verifyIDs, s)
						}
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"result": "success", "arguments": map[string]any{}})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"result": "success", "arguments": map[string]any{}})
			}
		}))
		defer trSrv.Close()

		src := &issue425NoRecheckStub{name: "src-qb", typ: downloader.TypeQBittorrent, hash: sampleHash}
		mm := downloader.NewMultiManager(trSrv.Client())
		mm.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
		mm.RegisterDriver(downloader.InstanceConfig{Name: "src-qb", Type: downloader.TypeQBittorrent}, src)
		if _, err := mm.Register(downloader.InstanceConfig{
			Name:    "dst-tr",
			Type:    downloader.TypeTransmission,
			BaseURL: trSrv.URL,
		}); err != nil {
			t.Fatalf("register transmission failed: %v", err)
		}

		adapter := &pluginDownloaderAdapter{dl: mm}
		resp, err := adapter.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
			SourceDownloader: "src-qb",
			TargetDownloader: "dst-tr",
			Hash:             sampleHash,
			Recheck:          true,
		})
		if err != nil {
			t.Fatalf("TransferTorrent to Transmission failed: %v", err)
		}
		if !resp.Success || !resp.Rechecked || resp.Message != "ok" {
			t.Fatalf("expected Success=true Rechecked=true Message=ok, got %+v", resp)
		}
		mu.Lock()
		defer mu.Unlock()
		if addCalls != 1 || !slices.Equal(verifyIDs, []string{sampleHash}) {
			t.Fatalf("expected torrent-add=1 and torrent-verify=[%s], got add=%d verify=%v", sampleHash, addCalls, verifyIDs)
		}
	})

	t.Run("real_recheck_error_is_still_returned", func(t *testing.T) {
		injectedErr := errors.New("rpc connection reset")
		src := &issue425NoRecheckStub{name: "src-qb", typ: downloader.TypeQBittorrent, hash: sampleHash}
		dst := &issue425RecheckableStub{
			issue425NoRecheckStub: &issue425NoRecheckStub{name: "dst-qb", typ: downloader.TypeQBittorrent, hash: sampleHash},
			recheckErr:            injectedErr,
		}

		mm := downloader.NewMultiManager(nil)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "src-qb", Type: downloader.TypeQBittorrent}, src)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "dst-qb", Type: downloader.TypeQBittorrent}, dst)

		adapter := &pluginDownloaderAdapter{dl: mm}
		resp, err := adapter.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
			SourceDownloader: "src-qb",
			TargetDownloader: "dst-qb",
			Hash:             sampleHash,
			Recheck:          true,
		})
		if err == nil || resp != nil {
			t.Fatalf("expected error for real recheck failure, got resp=%+v err=%v", resp, err)
		}
		if errors.Is(err, pluginhost.ErrDownloaderUnsupported) {
			t.Fatalf("real recheck failure must not wrap ErrDownloaderUnsupported: %v", err)
		}
		if !errors.Is(err, injectedErr) {
			t.Fatalf("expected error to wrap injectedErr, got %v", err)
		}
		if !strings.Contains(err.Error(), "触发 recheck 失败") {
			t.Fatalf("expected descriptive recheck failure message, got %v", err)
		}
	})
}
