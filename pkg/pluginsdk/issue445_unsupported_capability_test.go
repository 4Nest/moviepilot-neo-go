package pluginsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestIssue445_HostClientUnsupportedCapabilityWrappingAndBusiness404(t *testing.T) {
	ctx := context.Background()
	const token = "sdk-test-token-445"

	t.Run("legacy_host_unregistered_routes_plain_404_wrap_unsupported", func(t *testing.T) {
		// 空 ServeMux 模拟完全未注册这些端点的旧宿主（返回标准 text/plain "404 page not found"）
		mux := http.NewServeMux()
		sockPath, cleanup := startMockHostUDS(t, mux)
		defer cleanup()

		cli := NewHostClient(sockPath, token)

		checks := []struct {
			name string
			call func() error
		}{
			{
				name: "GetHostCapabilities",
				call: func() error { _, err := cli.GetHostCapabilities(ctx); return err },
			},
			{
				name: "RollbackSubscribeEpisodes",
				call: func() error {
					_, err := cli.RollbackSubscribeEpisodes(ctx, RollbackSubscribeEpisodesRequest{
						SubscribeID: 42,
						Episodes:    []int{2},
					})
					return err
				},
			},
			{
				name: "MutateSubscribeBestVersion",
				call: func() error {
					_, err := cli.MutateSubscribeBestVersion(ctx, MutateSubscribeBestVersionRequest{
						SubscribeID: 42,
						Action:      SubscribeBestVersionActionRollback,
						Episodes:    []int{2},
					})
					return err
				},
			},
			{
				name: "BackfillSubscribeEpisodes",
				call: func() error {
					_, err := cli.BackfillSubscribeEpisodes(ctx, BackfillSubscribeEpisodesRequest{
						SubscribeID: 42,
						Episodes:    []int{2},
					})
					return err
				},
			},
			{
				name: "RefreshSubscribeProgress",
				call: func() error { _, err := cli.RefreshSubscribeProgress(ctx, 42); return err },
			},
			{
				name: "ResolveSubscribeMissing",
				call: func() error {
					_, err := cli.ResolveSubscribeMissing(ctx, ResolveSubscribeMissingRequest{SubscribeID: 42})
					return err
				},
			},
			{
				name: "GetSubscribe",
				call: func() error { _, err := cli.GetSubscribe(ctx, 42); return err },
			},
			{
				name: "CreateSubscribe",
				call: func() error {
					_, err := cli.CreateSubscribe(ctx, CreateSubscribeRequest{Title: "Demo", Type: "电视剧"})
					return err
				},
			},
			{
				name: "UpdateSubscribe",
				call: func() error { _, err := cli.UpdateSubscribe(ctx, UpdateSubscribeRequest{ID: 42}); return err },
			},
			{
				name: "ForceSearchSubscribe",
				call: func() error { _, err := cli.ForceSearchSubscribe(ctx, 42); return err },
			},
			{
				name: "GetSubscribeDecisions",
				call: func() error { _, err := cli.GetSubscribeDecisions(ctx, 42); return err },
			},
			{
				name: "ListSubscribeCandidateEvidence",
				call: func() error { _, err := cli.ListSubscribeCandidateEvidence(ctx, 42); return err },
			},
			{
				name: "ControlTorrents",
				call: func() error {
					_, err := cli.ControlTorrents(ctx, ControlTorrentsRequest{
						Downloader: "qb",
						Hashes:     []string{"0123456789abcdef0123456789abcdef01234567"},
						Action:     DownloaderActionStart,
					})
					return err
				},
			},
			{
				name: "GetDownloadContext",
				call: func() error { _, err := cli.GetDownloadContext(ctx, "abcdef123456"); return err },
			},
			{
				name: "DeleteStorageFile",
				call: func() error {
					_, err := cli.DeleteStorageFile(ctx, DeleteStorageFileRequest{Storage: "local", Path: "/media/demo.mkv"})
					return err
				},
			},
			{
				name: "DeleteTransferHistory",
				call: func() error {
					_, err := cli.DeleteTransferHistory(ctx, DeleteTransferHistoryRequest{ID: 1})
					return err
				},
			},
		}

		for _, tc := range checks {
			err := tc.call()
			if !errors.Is(err, ErrUnsupportedCapability) {
				t.Errorf("%s: 旧宿主纯文本 404 应包装为 ErrUnsupportedCapability，实际=%v", tc.name, err)
			}
		}
	})

	t.Run("legacy_host_prefix_fallback_404_wrap_unsupported", func(t *testing.T) {
		// 模拟已注册 /host/v1/subscribes/ 前缀路由、但尚未注册 rollback-episodes 与 candidate-evidence 的旧宿主
		mux := http.NewServeMux()
		mux.HandleFunc("/host/v1/subscribes/", func(w http.ResponseWriter, r *http.Request) {
			rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/host/v1/subscribes/"), "/")
			parts := strings.Split(rest, "/")
			if len(parts) == 1 && parts[0] == "rollback-episodes" {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "无效的订阅 ID"})
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "未找到对应订阅能力端点"})
		})
		sockPath, cleanup := startMockHostUDS(t, mux)
		defer cleanup()

		cli := NewHostClient(sockPath, token)
		if _, err := cli.RollbackSubscribeEpisodes(ctx, RollbackSubscribeEpisodesRequest{
			SubscribeID: 42,
			Episodes:    []int{2},
		}); !errors.Is(err, ErrUnsupportedCapability) {
			t.Fatalf("旧前缀路由将 rollback-episodes 拒为「无效的订阅 ID」404 时应包装为 ErrUnsupportedCapability，实际=%v", err)
		}
		if _, err := cli.ListSubscribeCandidateEvidence(ctx, 42); !errors.Is(err, ErrUnsupportedCapability) {
			t.Fatalf("旧前缀路由返回「未找到对应订阅能力端点」404 时应包装为 ErrUnsupportedCapability，实际=%v", err)
		}
	})

	t.Run("legacy_host_405_method_not_allowed_wrap_unsupported", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/host/v1/capabilities", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusMethodNotAllowed)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "method not allowed"})
		})
		mux.HandleFunc("/host/v1/subscribes", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusMethodNotAllowed)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "method not allowed"})
		})
		mux.HandleFunc("/host/v1/subscribes/rollback-episodes", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		})
		mux.HandleFunc("/host/v1/subscribes/best-version", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusMethodNotAllowed)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "method not allowed"})
		})
		mux.HandleFunc("/host/v1/subscribes/backfill-episodes", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		})
		sockPath, cleanup := startMockHostUDS(t, mux)
		defer cleanup()

		cli := NewHostClient(sockPath, token)
		if _, err := cli.GetHostCapabilities(ctx); !errors.Is(err, ErrUnsupportedCapability) {
			t.Errorf("GetHostCapabilities 405 应包装为 ErrUnsupportedCapability，实际=%v", err)
		}
		if _, err := cli.CreateSubscribe(ctx, CreateSubscribeRequest{Title: "Demo", Type: "电影"}); !errors.Is(err, ErrUnsupportedCapability) {
			t.Errorf("CreateSubscribe 405 应包装为 ErrUnsupportedCapability，实际=%v", err)
		}
		if _, err := cli.RollbackSubscribeEpisodes(ctx, RollbackSubscribeEpisodesRequest{SubscribeID: 1, Episodes: []int{1}}); !errors.Is(err, ErrUnsupportedCapability) {
			t.Errorf("RollbackSubscribeEpisodes 405 应包装为 ErrUnsupportedCapability，实际=%v", err)
		}
		if _, err := cli.MutateSubscribeBestVersion(ctx, MutateSubscribeBestVersionRequest{SubscribeID: 1, Action: SubscribeBestVersionActionRollback}); !errors.Is(err, ErrUnsupportedCapability) {
			t.Errorf("MutateSubscribeBestVersion 405 应包装为 ErrUnsupportedCapability，实际=%v", err)
		}
		if _, err := cli.BackfillSubscribeEpisodes(ctx, BackfillSubscribeEpisodesRequest{SubscribeID: 1, Episodes: []int{1}}); !errors.Is(err, ErrUnsupportedCapability) {
			t.Errorf("BackfillSubscribeEpisodes 405 应包装为 ErrUnsupportedCapability，实际=%v", err)
		}
	})

	t.Run("business_entity_not_found_json_404_not_wrapped_as_unsupported", func(t *testing.T) {
		mux := http.NewServeMux()
		writeBiz404 := func(w http.ResponseWriter, msg string) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: msg})
		}
		mux.HandleFunc("/host/v1/subscribes/rollback-episodes", func(w http.ResponseWriter, _ *http.Request) {
			writeBiz404(w, "订阅不存在")
		})
		mux.HandleFunc("/host/v1/subscribes/best-version", func(w http.ResponseWriter, _ *http.Request) {
			writeBiz404(w, "订阅不存在: id=404")
		})
		mux.HandleFunc("/host/v1/subscribes/backfill-episodes", func(w http.ResponseWriter, _ *http.Request) {
			writeBiz404(w, "订阅不存在")
		})
		mux.HandleFunc("/host/v1/subscribes/404", func(w http.ResponseWriter, _ *http.Request) {
			writeBiz404(w, "订阅不存在")
		})
		mux.HandleFunc("/host/v1/downloaders/control", func(w http.ResponseWriter, _ *http.Request) {
			writeBiz404(w, "未找到对应下载器或种子任务")
		})
		mux.HandleFunc("/host/v1/download/context", func(w http.ResponseWriter, _ *http.Request) {
			writeBiz404(w, "未找到对应下载上下文记录")
		})
		mux.HandleFunc("/host/v1/transfer/history/delete", func(w http.ResponseWriter, _ *http.Request) {
			writeBiz404(w, "未找到对应整理历史记录")
		})
		mux.HandleFunc("/host/v1/plugins/OtherPlugin/call/missing_action", func(w http.ResponseWriter, _ *http.Request) {
			writeBiz404(w, "目标插件不存在: OtherPlugin")
		})

		sockPath, cleanup := startMockHostUDS(t, mux)
		defer cleanup()

		cli := NewHostClient(sockPath, token)

		bizCases := []struct {
			name    string
			wantMsg string
			call    func() error
		}{
			{
				name:    "RollbackSubscribeEpisodes",
				wantMsg: "订阅不存在",
				call: func() error {
					_, err := cli.RollbackSubscribeEpisodes(ctx, RollbackSubscribeEpisodesRequest{SubscribeID: 404, Episodes: []int{1}})
					return err
				},
			},
			{
				name:    "MutateSubscribeBestVersion",
				wantMsg: "订阅不存在",
				call: func() error {
					_, err := cli.MutateSubscribeBestVersion(ctx, MutateSubscribeBestVersionRequest{SubscribeID: 404, Action: SubscribeBestVersionActionRollback})
					return err
				},
			},
			{
				name:    "BackfillSubscribeEpisodes",
				wantMsg: "订阅不存在",
				call: func() error {
					_, err := cli.BackfillSubscribeEpisodes(ctx, BackfillSubscribeEpisodesRequest{SubscribeID: 404, Episodes: []int{1}})
					return err
				},
			},
			{
				name:    "GetSubscribe",
				wantMsg: "订阅不存在",
				call: func() error {
					_, err := cli.GetSubscribe(ctx, 404)
					return err
				},
			},
			{
				name:    "ControlTorrents",
				wantMsg: "未找到对应下载器或种子任务",
				call: func() error {
					_, err := cli.ControlTorrents(ctx, ControlTorrentsRequest{
						Downloader: "missing",
						Hashes:     []string{"0123456789abcdef0123456789abcdef01234567"},
						Action:     DownloaderActionStart,
					})
					return err
				},
			},
			{
				name:    "GetDownloadContext",
				wantMsg: "未找到对应下载上下文记录",
				call: func() error {
					_, err := cli.GetDownloadContext(ctx, "deadbeef")
					return err
				},
			},
			{
				name:    "DeleteTransferHistory",
				wantMsg: "未找到对应整理历史记录",
				call: func() error {
					_, err := cli.DeleteTransferHistory(ctx, DeleteTransferHistoryRequest{ID: 404})
					return err
				},
			},
			{
				name:    "CallPluginTargetNotFound",
				wantMsg: "目标插件不存在: OtherPlugin",
				call: func() error {
					return cli.CallPlugin(ctx, "OtherPlugin", "missing_action", nil, nil)
				},
			},
		}

		for _, tc := range bizCases {
			err := tc.call()
			if err == nil {
				t.Errorf("%s: 业务 404 应返回错误", tc.name)
				continue
			}
			if errors.Is(err, ErrUnsupportedCapability) {
				t.Errorf("%s: 业务实体不存在 JSON 404 严禁误判为 ErrUnsupportedCapability，实际=%v", tc.name, err)
			}
			if !strings.Contains(err.Error(), "(404)") || !strings.Contains(err.Error(), tc.wantMsg) {
				t.Errorf("%s: 应保留 (404) 与业务错误文案 %q，实际=%v", tc.name, tc.wantMsg, err)
			}
		}
	})
}
