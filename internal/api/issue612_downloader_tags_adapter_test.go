package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue612_AdapterSetTorrentTagsDriverSpecificSanitization(t *testing.T) {
	ctx := context.Background()
	const hash = "0123456789abcdef0123456789abcdef01234567"

	var (
		mu          sync.Mutex
		trLabels    []string
		qbAddedTags string
		qbRmTags    string
	)

	trSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Transmission-Session-Id") == "" {
			w.Header().Set("X-Transmission-Session-Id", "tr-612-sess")
			w.WriteHeader(http.StatusConflict)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Method    string         `json:"method"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		defer mu.Unlock()
		switch req.Method {
		case "torrent-get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"arguments": map[string]any{
					"torrents": []map[string]any{
						{"hashString": hash, "name": "Example.TR", "labels": append([]string(nil), trLabels...)},
					},
				},
			})
		case "torrent-set":
			if raw, ok := req.Arguments["labels"].([]any); ok {
				next := make([]string, 0, len(raw))
				for _, x := range raw {
					if s, ok := x.(string); ok {
						next = append(next, s)
					}
				}
				trLabels = next
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})
		}
	}))
	defer trSrv.Close()

	qbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "qb-612-sid"})
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/info":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"hash": hash, "name": "Example.QB", "tags": ""},
			})
		case "/api/v2/torrents/addTags":
			_ = r.ParseForm()
			qbAddedTags = r.FormValue("tags")
			w.WriteHeader(http.StatusOK)
		case "/api/v2/torrents/removeTags":
			_ = r.ParseForm()
			qbRmTags = r.FormValue("tags")
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer qbSrv.Close()

	mgr := downloader.NewMultiManager(nil)
	if _, err := mgr.Register(downloader.InstanceConfig{Name: "tr-main", Type: downloader.TypeTransmission, Host: trSrv.URL}); err != nil {
		t.Fatalf("register tr failed: %v", err)
	}
	if _, err := mgr.Register(downloader.InstanceConfig{Name: "qb-main", Type: downloader.TypeQBittorrent, Host: qbSrv.URL}); err != nil {
		t.Fatalf("register qb failed: %v", err)
	}

	ad := &pluginDownloaderAdapter{dl: mgr}

	// 1. TR set/append/remove 全路径保真逗号与大小写
	if _, err := ad.SetTorrentTags(ctx, pluginsdk.SetTorrentTagsRequest{
		Downloader: "tr-main",
		Hashes:     []string{hash},
		Mode:       pluginsdk.TorrentTagModeSet,
		Tags:       []string{"Foo, Inc.", "HD", "hd"},
	}); err != nil {
		t.Fatalf("TR adapter set failed: %v", err)
	}
	mu.Lock()
	gotTR := append([]string(nil), trLabels...)
	mu.Unlock()
	if !slices.Equal(gotTR, []string{"Foo, Inc.", "HD", "hd"}) {
		t.Fatalf("TR adapter set labels=%#v", gotTR)
	}

	if _, err := ad.SetTorrentTags(ctx, pluginsdk.SetTorrentTagsRequest{
		Downloader: "tr-main",
		Hashes:     []string{hash},
		Mode:       pluginsdk.TorrentTagModeRemove,
		Tags:       []string{"Foo, Inc.", "hd"},
	}); err != nil {
		t.Fatalf("TR adapter remove failed: %v", err)
	}
	mu.Lock()
	gotTR = append([]string(nil), trLabels...)
	mu.Unlock()
	if !slices.Equal(gotTR, []string{"HD"}) {
		t.Fatalf("TR adapter remove labels=%#v want=[HD]", gotTR)
	}

	// 2. qB 逗号拆分向后兼容 + 纯逗号在 append/remove 清洗为空时返回 ErrDownloaderBadRequest
	if _, err := ad.SetTorrentTags(ctx, pluginsdk.SetTorrentTagsRequest{
		Downloader: "qb-main",
		Hashes:     []string{hash},
		Mode:       pluginsdk.TorrentTagModeAppend,
		Tags:       []string{"a,b", "A"},
	}); err != nil {
		t.Fatalf("qB adapter append failed: %v", err)
	}
	mu.Lock()
	gotQBAdd := qbAddedTags
	mu.Unlock()
	if gotQBAdd != "a,b" {
		t.Fatalf("qB adapter append got=%q want=%q", gotQBAdd, "a,b")
	}

	if _, err := ad.SetTorrentTags(ctx, pluginsdk.SetTorrentTagsRequest{
		Downloader: "qb-main",
		Hashes:     []string{hash},
		Mode:       pluginsdk.TorrentTagModeRemove,
		Tags:       []string{"x,y"},
	}); err != nil {
		t.Fatalf("qB adapter remove failed: %v", err)
	}
	mu.Lock()
	gotQBRm := qbRmTags
	mu.Unlock()
	if gotQBRm != "x,y" {
		t.Fatalf("qB adapter remove got=%q want=%q", gotQBRm, "x,y")
	}

	for _, mode := range []string{pluginsdk.TorrentTagModeAppend, pluginsdk.TorrentTagModeRemove} {
		_, err := ad.SetTorrentTags(ctx, pluginsdk.SetTorrentTagsRequest{
			Downloader: "qb-main",
			Hashes:     []string{hash},
			Mode:       mode,
			Tags:       []string{",,,", " , "},
		})
		if !errors.Is(err, pluginhost.ErrDownloaderBadRequest) {
			t.Fatalf("qB mode=%s comma-only tags expected ErrDownloaderBadRequest, got %v", mode, err)
		}
	}
}
