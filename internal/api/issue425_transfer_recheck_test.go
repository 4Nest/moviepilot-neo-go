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
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// issue425NoRecheckStub 仅实现基础 Downloader（加源端 ExportTorrent），刻意不实现 TorrentRechecker。
type issue425NoRecheckStub struct {
	downloader.Downloader
	mu            sync.Mutex
	name          string
	typ           string
	hash          string
	addHash       string
	addName       string
	alreadyExists bool
	addWarning    string
	stopped       []string
	started       []string
	addedCount    int
}

func (s *issue425NoRecheckStub) Name() string { return s.name }
func (s *issue425NoRecheckStub) Type() string { return s.typ }

func (s *issue425NoRecheckStub) ListTorrents(_ context.Context, _ downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return []downloader.TorrentItem{{Hash: s.hash, Name: "Sample.Movie.2026"}}, nil
}

func (s *issue425NoRecheckStub) ExportTorrent(_ context.Context, _ string) ([]byte, error) {
	return []byte("d4:infod6:lengthi1024e4:name17:Sample.Movie.2026ee"), nil
}

func (s *issue425NoRecheckStub) GetTorrentFiles(_ context.Context, _ string) ([]downloader.TorrentFile, error) {
	return []downloader.TorrentFile{{Index: 0, Name: "Sample.Movie.2026", Size: 1024, Progress: 100, Priority: 1, Wanted: true}}, nil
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
	outHash := s.hash
	if s.addHash != "" {
		outHash = s.addHash
	}
	outName := "Sample.Movie.2026"
	if s.addName != "" {
		outName = s.addName
	}
	return &downloader.AddResult{
		Hash:          outHash,
		Name:          outName,
		AlreadyExists: s.alreadyExists,
		Warning:       s.addWarning,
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

	t.Run("real_recheck_error_returns_partial_success_with_target_hash", func(t *testing.T) {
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
		if err != nil {
			t.Fatalf("expected structured partial success on recheck error, got err=%v", err)
		}
		if resp == nil || !resp.Success {
			t.Fatalf("expected Success=true response, got %+v", resp)
		}
		if resp.SourceHash != sampleHash || resp.Hash != sampleHash {
			t.Fatalf("expected SourceHash=%s and Hash=%s, got %+v", sampleHash, sampleHash, resp)
		}
		if resp.Rechecked {
			t.Fatalf("expected Rechecked=false on recheck failure, got %+v", resp)
		}
		if !strings.Contains(resp.Message, "种子已添加至目标下载器 dst-qb，但触发 recheck 失败") || !strings.Contains(resp.Message, "rpc connection reset") {
			t.Fatalf("expected descriptive recheck failure warning in Message, got %q", resp.Message)
		}
		if !slices.Equal(dst.recheckHashes, []string{sampleHash}) {
			t.Fatalf("expected RecheckTorrents called with [%s], got %v", sampleHash, dst.recheckHashes)
		}
	})
}

func TestIssue609_TransferTorrentRecheckFailurePartialSuccessHybridAndSanitize(t *testing.T) {
	ctx := context.Background()
	const (
		srcV1Hash         = "1111111111222222222233333333334444444444"
		dstHybridV2Short  = "abcdef0123456789abcdef0123456789abcdef01"
		dstTorrentName    = "Hybrid.Release.2026"
		addWarningMessage = "种子已添加但补写标签失败"
	)

	// 模拟包含凭据、下载器内网 URL、内网 IP 与认证头的真实 RPC 错误，确保脱敏后不外泄任何敏感信息。
	leakyErr := errors.New(
		`Post "http://admin:fake-pass-609@10.0.0.8:8080/api/v2/torrents/recheck?passkey=fake-pk-609&token=fake-tok-609": ` +
			`dial tcp 10.0.0.8:8080: connect: connection refused; Cookie: SID=fake-sid-609; Authorization: Bearer fake-jwt-609`,
	)

	for _, alreadyExists := range []bool{false, true} {
		name := "new_torrent"
		if alreadyExists {
			name = "already_exists"
		}
		t.Run(name, func(t *testing.T) {
			src := &issue425NoRecheckStub{
				name: "src-qb4",
				typ:  downloader.TypeQBittorrent,
				hash: srcV1Hash,
			}
			dst := &issue425RecheckableStub{
				issue425NoRecheckStub: &issue425NoRecheckStub{
					name:          "dst-qb5",
					typ:           downloader.TypeQBittorrent,
					hash:          srcV1Hash,
					addHash:       strings.ToUpper(dstHybridV2Short),
					addName:       dstTorrentName,
					alreadyExists: alreadyExists,
					addWarning:    addWarningMessage,
				},
				recheckErr: leakyErr,
			}

			mm := downloader.NewMultiManager(nil)
			mm.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
			mm.RegisterDriver(downloader.InstanceConfig{Name: "src-qb4", Type: downloader.TypeQBittorrent}, src)
			mm.RegisterDriver(downloader.InstanceConfig{Name: "dst-qb5", Type: downloader.TypeQBittorrent}, dst)

			adapter := &pluginDownloaderAdapter{dl: mm}
			resp, err := adapter.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
				SourceDownloader: "src-qb4",
				TargetDownloader: "dst-qb5",
				Hash:             srcV1Hash,
				Recheck:          true,
				StopSource:       true,
			})
			if err != nil {
				t.Fatalf("expected partial success (err=nil) when AddTorrent succeeded and Recheck failed, got err=%v", err)
			}
			if resp == nil || !resp.Success {
				t.Fatalf("expected non-nil Success=true response, got %+v", resp)
			}
			if resp.SourceDownloader != "src-qb4" || resp.TargetDownloader != "dst-qb5" {
				t.Fatalf("unexpected downloader names in response: %+v", resp)
			}
			if resp.SourceHash != srcV1Hash {
				t.Fatalf("expected SourceHash=%s, got %s", srcV1Hash, resp.SourceHash)
			}
			if resp.Hash != dstHybridV2Short {
				t.Fatalf("expected normalized targetHash=%s, got %s", dstHybridV2Short, resp.Hash)
			}
			if resp.Name != dstTorrentName {
				t.Fatalf("expected Name=%q, got %q", dstTorrentName, resp.Name)
			}
			if resp.AlreadyExists != alreadyExists {
				t.Fatalf("expected AlreadyExists=%v, got %v", alreadyExists, resp.AlreadyExists)
			}
			if !resp.SourceStopped {
				t.Fatalf("expected SourceStopped=true, got %+v", resp)
			}
			if resp.Rechecked {
				t.Fatalf("expected Rechecked=false, got %+v", resp)
			}
			if !slices.Equal(dst.recheckHashes, []string{dstHybridV2Short}) {
				t.Fatalf("expected RecheckTorrents called with targetHash [%s], got %v", dstHybridV2Short, dst.recheckHashes)
			}
			if len(src.started) != 0 {
				t.Fatalf("source must not be resumed after successful target add, got started=%v", src.started)
			}

			// 校验 Message 保留两段告警且已完整脱敏
			wantPrefix := addWarningMessage + "；种子已添加至目标下载器 dst-qb5，但触发 recheck 失败:"
			if !strings.Contains(resp.Message, wantPrefix) {
				t.Fatalf("expected Message to contain %q, got %q", wantPrefix, resp.Message)
			}
			if !strings.Contains(resp.Message, "connection refused") || !strings.Contains(resp.Message, "[redacted-url]") || !strings.Contains(resp.Message, "[redacted-ip]") {
				t.Fatalf("expected sanitized summary with placeholders in Message, got %q", resp.Message)
			}
			for _, leaked := range []string{
				"fake-pass-609",
				"10.0.0.8",
				"fake-pk-609",
				"fake-tok-609",
				"fake-sid-609",
				"fake-jwt-609",
				"/api/v2/torrents/recheck",
			} {
				if strings.Contains(resp.Message, leaked) {
					t.Fatalf("Message leaked sensitive fragment %q: %q", leaked, resp.Message)
				}
			}
		})
	}
}
