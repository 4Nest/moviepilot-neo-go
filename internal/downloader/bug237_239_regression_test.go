package downloader

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// TestBug237_QBAddRejectsMismatchedAddedTorrentIDs 验证 BUG-237：
// qB /torrents/add 返回不匹配的 added_torrent_ids 且 /torrents/info 未查到 expectedHash 时，
// AddTorrent 必须拒绝并报错，严禁返回 AddedTorrentIDs[0] 冒充本次任务。
func TestBug237_QBAddRejectsMismatchedAddedTorrentIDs(t *testing.T) {
	const (
		expectedHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		otherHash    = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/add":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"failure_count":     0,
				"added_torrent_ids": []string{otherHash},
			})
		case "/api/v2/torrents/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("[]"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	qb, err := NewQBittorrentClient(InstanceConfig{
		Name: "qb-237", Type: TypeQBittorrent, Host: srv.URL, Username: "admin", Password: "pwd",
	}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}

	res, err := qb.AddTorrent(context.Background(), AddOptions{
		Magnet: "magnet:?xt=urn:btih:" + expectedHash,
	})
	if err == nil {
		t.Fatalf("BUG-237 回归：响应返回其他 hash(%s) 时必须报错拒绝，实际返回 res=%+v", otherHash, res)
	}
	if res != nil && res.Hash == otherHash {
		t.Fatalf("BUG-237 回归：严禁返回其他任务的 hash")
	}
}

// TestBug238_SetTorrentTagsReadFailureFailsClosed 验证 BUG-238：
// 1. qB SetTorrentTags(append=false) 读取旧标签(/torrents/info)失败时必须报错，绝不跳过 removeTags 直接 addTags；
// 2. rTorrent SetTorrentTags(append=true) 读取 d.custom1 失败时必须报错，绝不覆盖丢失旧标签。
func TestBug238_SetTorrentTagsReadFailureFailsClosed(t *testing.T) {
	ctx := context.Background()
	const h = "1111111111111111111111111111111111111111"

	t.Run("qBittorrent replace fails on info 500", func(t *testing.T) {
		var addCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/info":
				http.Error(w, "upstream info error", http.StatusInternalServerError)
			case "/api/v2/torrents/addTags":
				addCalls.Add(1)
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{
			Name: "qb-238", Type: TypeQBittorrent, Host: srv.URL, Username: "admin", Password: "pwd",
		}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		if err := qb.SetTorrentTags(ctx, []string{h}, []string{"NEW"}, false); err == nil {
			t.Fatalf("BUG-238 回归：qB 覆盖标签读旧标签失败时必须返回错误")
		}
		if addCalls.Load() != 0 {
			t.Fatalf("BUG-238 回归：读旧标签失败时严禁继续调用 addTags，实际 calls=%d", addCalls.Load())
		}
	})

	t.Run("rTorrent append fails on d.custom1 500", func(t *testing.T) {
		var setCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			text := string(body)
			if strings.Contains(text, "<methodName>d.custom1</methodName>") {
				http.Error(w, "custom1 read failed", http.StatusInternalServerError)
				return
			}
			if strings.Contains(text, "<methodName>d.custom1.set</methodName>") {
				setCalls.Add(1)
				w.Header().Set("Content-Type", "text/xml")
				_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><i4>0</i4></value></param></params></methodResponse>`))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		rt, err := NewRTorrentClient(InstanceConfig{
			Name: "rt-238", Type: TypeRTorrent, Host: srv.URL,
		}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.SetTorrentTags(ctx, []string{h}, []string{"NEW"}, true); err == nil {
			t.Fatalf("BUG-238 回归：rTorrent 追加标签读 d.custom1 失败时必须返回错误")
		}
		if setCalls.Load() != 0 {
			t.Fatalf("BUG-238 回归：读 d.custom1 失败时严禁调用 d.custom1.set 覆盖旧标签，实际 calls=%d", setCalls.Load())
		}
	})
}

// TestBug239_RTorrentRemoveTorrentsReturnsPartialErrorOnLocalDeleteFailure 验证 BUG-239：
// rTorrent RemoveTorrents(deleteFiles=true) 在 d.erase 成功但本地文件删除失败或越界被拒时，
// 必须返回错误并保留 DeletedCount 与 ResidualPaths，不得静默返回 err=nil。
func TestBug239_RTorrentRemoveTorrentsReturnsPartialErrorOnLocalDeleteFailure(t *testing.T) {
	ctx := context.Background()
	const h = "2222222222222222222222222222222222222222"

	downloadRoot := t.TempDir()
	lockedDir := filepath.Join(downloadRoot, "locked")
	if err := os.MkdirAll(lockedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(lockedDir, "movie.mkv")
	if err := os.WriteFile(targetFile, []byte("media-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 使父目录只读以稳定触发本地删除失败（退出时恢复权限便于 TempDir 清理）
	if err := os.Chmod(lockedDir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(lockedDir, 0o755) }()

	// 非 root 进程才会命中 0555 权限拒绝；若是 root，则额外测试 DownloadRoot 越界拒绝分支
	targetBasePath := targetFile
	if os.Geteuid() == 0 {
		outsideDir := t.TempDir()
		targetBasePath = filepath.Join(outsideDir, "outside.mkv")
		_ = os.WriteFile(targetBasePath, []byte("outside"), 0o644)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		text := string(body)
		w.Header().Set("Content-Type", "text/xml")
		switch {
		case strings.Contains(text, "<methodName>d.base_path</methodName>"):
			_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><string>` + targetBasePath + `</string></value></param></params></methodResponse>`))
		case strings.Contains(text, "<methodName>d.erase</methodName>"):
			_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><i4>0</i4></value></param></params></methodResponse>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	rt, err := NewRTorrentClient(InstanceConfig{
		Name: "rt-239", Type: TypeRTorrent, Host: srv.URL, DownloadRoot: downloadRoot,
	}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}

	res, err := rt.RemoveTorrents(ctx, []string{h}, true)
	if err == nil {
		t.Fatalf("BUG-239 回归：本地文件删除失败/被拒时 RemoveTorrents 不得返回 err=nil，实际 res=%+v", res)
	}
	if res == nil || res.DeletedCount != 1 {
		t.Fatalf("应保留已删种子计数 DeletedCount=1，实际 res=%+v", res)
	}
	if len(res.ResidualPaths) != 1 || res.ResidualPaths[0] != targetBasePath {
		t.Fatalf("应记录残留文件路径 %q，实际=%v", targetBasePath, res.ResidualPaths)
	}
}
