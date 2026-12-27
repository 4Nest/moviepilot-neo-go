package pluginhost

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue446NotFoundSubscribeGW struct {
	issue436StubRollbackGW
}

func (g *issue446NotFoundSubscribeGW) RefreshSubscribeProgress(context.Context, string, pluginsdk.RefreshSubscribeProgressRequest) (*pluginsdk.SubscribeMutationResponse, error) {
	return nil, ErrSubscribeNotFound
}

func (g *issue446NotFoundSubscribeGW) BackfillSubscribeEpisodes(context.Context, string, pluginsdk.BackfillSubscribeEpisodesRequest) (*pluginsdk.SubscribeMutationResponse, error) {
	return nil, ErrSubscribeNotFound
}

func (g *issue446NotFoundSubscribeGW) MutateSubscribeBestVersion(context.Context, string, pluginsdk.MutateSubscribeBestVersionRequest) (*pluginsdk.SubscribeMutationResponse, error) {
	return nil, ErrSubscribeNotFound
}

func (g *issue446NotFoundSubscribeGW) RollbackSubscribeEpisodes(context.Context, string, pluginsdk.RollbackSubscribeEpisodesRequest) (*pluginsdk.RollbackSubscribeEpisodesResponse, error) {
	return nil, ErrSubscribeNotFound
}

func (g *issue446NotFoundSubscribeGW) GetSubscribe(context.Context, int64) (*pluginsdk.SubscribeItem, error) {
	return nil, ErrSubscribeNotFound
}

type issue446NotFoundDownloadContextGW struct{}

func (issue446NotFoundDownloadContextGW) GetDownloadContext(context.Context, string) (*pluginsdk.DownloadContextResponse, error) {
	return nil, ErrDownloadContextNotFound
}

type issue446BasicTransferHistoryGW struct{}

func (issue446BasicTransferHistoryGW) ListTransferHistorySince(context.Context, int64, int) ([]pluginsdk.TransferHistoryEntry, bool, error) {
	return []pluginsdk.TransferHistoryEntry{}, false, nil
}

func TestIssue446HostBridgeCapabilityErrorContractEndToEnd(t *testing.T) {
	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		Subscribes:      &issue446NotFoundSubscribeGW{},
		DownloadContext: issue446NotFoundDownloadContextGW{},
		TransferHistory: issue446BasicTransferHistoryGW{}, // 未实现 TransferHistoryFilterGateway -> 触发真实 501
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	allPerms := []string{
		pluginsdk.PermSubscribeRead,
		pluginsdk.PermSubscribeWrite,
		pluginsdk.PermDownloaderRead,
		pluginsdk.PermTransferRead,
	}
	registerBridgeTestPlugin(mgr, "CapPlug", "tok-cap", allPerms, allPerms)
	registerBridgeTestPlugin(mgr, "ReadOnlyPlug", "tok-ro", []string{pluginsdk.PermSubscribeRead}, []string{pluginsdk.PermSubscribeRead})

	sockDir, err := os.MkdirTemp("/tmp", "mp446-*")
	if err != nil {
		t.Fatalf("mkdirtemp failed: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "h.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix failed: %v", err)
	}
	srv := &http.Server{Handler: mgr.buildHostBridgeHandler()}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		_ = srv.Close()
		_ = ln.Close()
	}()

	ctx := context.Background()
	cli := pluginsdk.NewHostClient(sockPath, "tok-cap")

	// 1. 真实宿主业务 404（订阅不存在 / 下载上下文不存在）：IsHostStatus(404)=true 且绝不误判为 ErrUnsupportedCapability
	biz404Calls := []struct {
		name string
		call func() error
	}{
		{
			name: "RollbackSubscribeEpisodes",
			call: func() error {
				_, err := cli.RollbackSubscribeEpisodes(ctx, pluginsdk.RollbackSubscribeEpisodesRequest{SubscribeID: 999, Episodes: []int{1}})
				return err
			},
		},
		{
			name: "MutateSubscribeBestVersion",
			call: func() error {
				_, err := cli.MutateSubscribeBestVersion(ctx, pluginsdk.MutateSubscribeBestVersionRequest{
					SubscribeID: 999,
					Action:      pluginsdk.SubscribeBestVersionActionRollback,
				})
				return err
			},
		},
		{
			name: "BackfillSubscribeEpisodes",
			call: func() error {
				_, err := cli.BackfillSubscribeEpisodes(ctx, pluginsdk.BackfillSubscribeEpisodesRequest{SubscribeID: 999, Episodes: []int{1}})
				return err
			},
		},
		{
			name: "RefreshSubscribeProgress",
			call: func() error {
				_, err := cli.RefreshSubscribeProgress(ctx, 999)
				return err
			},
		},
		{
			name: "GetSubscribe",
			call: func() error {
				_, err := cli.GetSubscribe(ctx, 999)
				return err
			},
		},
		{
			name: "GetDownloadContext",
			call: func() error {
				_, err := cli.GetDownloadContext(ctx, "deadbeef01")
				return err
			},
		},
	}
	for _, tc := range biz404Calls {
		err := tc.call()
		if !pluginsdk.IsHostStatus(err, http.StatusNotFound) {
			t.Fatalf("%s: expected IsHostStatus(404)=true, got: %v", tc.name, err)
		}
		if pluginsdk.IsUnsupportedCapability(err) {
			t.Fatalf("%s: business 404 must NOT be classified as ErrUnsupportedCapability, got: %v", tc.name, err)
		}
	}

	// 2. 真实宿主 501（整理历史过滤网关未实现）：同时匹配 IsUnsupportedCapability 与 IsHostStatus(501)
	_, err = cli.ListTransferHistory(ctx, pluginsdk.ListTransferHistoryRequest{SubscribeID: 42})
	if !pluginsdk.IsUnsupportedCapability(err) || !pluginsdk.IsHostStatus(err, http.StatusNotImplemented) {
		t.Fatalf("ListTransferHistory 501: expected ErrUnsupportedCapability + status 501, got: %v", err)
	}

	// 3. 真实宿主 401/403：精确匹配 IsHostStatus + ErrForbidden，不匹配 ErrUnsupportedCapability
	badTokCli := pluginsdk.NewHostClient(sockPath, "wrong-token")
	_, err = badTokCli.RollbackSubscribeEpisodes(ctx, pluginsdk.RollbackSubscribeEpisodesRequest{SubscribeID: 1, Episodes: []int{1}})
	if !errors.Is(err, pluginsdk.ErrForbidden) || !pluginsdk.IsHostStatus(err, http.StatusUnauthorized) || pluginsdk.IsUnsupportedCapability(err) {
		t.Fatalf("401 mismatch: got %v", err)
	}

	roCli := pluginsdk.NewHostClient(sockPath, "tok-ro")
	_, err = roCli.RollbackSubscribeEpisodes(ctx, pluginsdk.RollbackSubscribeEpisodesRequest{SubscribeID: 1, Episodes: []int{1}})
	if !errors.Is(err, pluginsdk.ErrForbidden) || !pluginsdk.IsHostStatus(err, http.StatusForbidden) || pluginsdk.IsUnsupportedCapability(err) {
		t.Fatalf("403 mismatch: got %v", err)
	}
}
