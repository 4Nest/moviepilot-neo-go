package downloader

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestParityP1C_D403_RemoveTorrentTagsAllDrivers(t *testing.T) {
	ctx := context.Background()
	const hash = "0123456789abcdef0123456789abcdef01234567"

	t.Run("qbittorrent_remove_tags", func(t *testing.T) {
		var (
			mu         sync.Mutex
			rmHashes   string
			rmTags     string
			removeHits int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				http.SetCookie(w, &http.Cookie{Name: "SID", Value: "sid-p1c"})
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/removeTags":
				_ = r.ParseForm()
				mu.Lock()
				removeHits++
				rmHashes = r.FormValue("hashes")
				rmTags = r.FormValue("tags")
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{Name: "qb-p1c", Type: TypeQBittorrent, Host: srv.URL}, nil)
		if err != nil {
			t.Fatalf("NewQBittorrentClient failed: %v", err)
		}
		if err := RemoveTorrentTags(ctx, qb, []string{hash}, []string{TransferredTag}); err != nil {
			t.Fatalf("qB RemoveTorrentTags failed: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if removeHits != 1 || rmHashes != hash || rmTags != TransferredTag {
			t.Fatalf("qB removeTags 参数异常: hits=%d hashes=%q tags=%q", removeHits, rmHashes, rmTags)
		}
	})

	t.Run("transmission_remove_tags_preserves_others", func(t *testing.T) {
		var (
			mu          sync.Mutex
			savedLabels []string
			setHits     int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Transmission-Session-Id") == "" {
				w.Header().Set("X-Transmission-Session-Id", "tr-sess-p1c")
				w.WriteHeader(http.StatusConflict)
				return
			}
			body, _ := io.ReadAll(r.Body)
			var req struct {
				Method    string         `json:"method"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(body, &req)
			switch req.Method {
			case "torrent-get":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": "success",
					"arguments": map[string]any{
						"torrents": []map[string]any{
							{"hashString": hash, "name": "Example.Pack", "labels": []string{"MOVIEPILOT", TransferredTag, "保种"}},
						},
					},
				})
			case "torrent-set":
				mu.Lock()
				setHits++
				if raw, ok := req.Arguments["labels"].([]any); ok {
					savedLabels = nil
					for _, x := range raw {
						if s, ok := x.(string); ok {
							savedLabels = append(savedLabels, s)
						}
					}
				}
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})
			}
		}))
		defer srv.Close()

		tr, err := NewTransmissionClient(InstanceConfig{Name: "tr-p1c", Type: TypeTransmission, Host: srv.URL}, nil)
		if err != nil {
			t.Fatalf("NewTransmissionClient failed: %v", err)
		}
		if err := RemoveTorrentTags(ctx, tr, []string{hash}, []string{TransferredTag}); err != nil {
			t.Fatalf("TR RemoveTorrentTags failed: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if setHits != 1 || strings.Join(savedLabels, ",") != "MOVIEPILOT,保种" {
			t.Fatalf("TR 过滤后标签异常: hits=%d labels=%v", setHits, savedLabels)
		}
	})

	t.Run("rtorrent_remove_tags_preserves_others_and_fail_closed", func(t *testing.T) {
		var (
			mu        sync.Mutex
			custom1   = "MOVIEPILOT," + TransferredTag + ",PT"
			failRead  bool
			setCalled int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			body := string(raw)
			mu.Lock()
			defer mu.Unlock()
			if strings.Contains(body, "<methodName>d.custom1</methodName>") {
				if failRead {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><string>` + custom1 + `</string></value></param></params></methodResponse>`))
				return
			}
			if strings.Contains(body, "<methodName>d.custom1.set</methodName>") {
				setCalled++
				start := strings.LastIndex(body, "<string>")
				end := strings.LastIndex(body, "</string>")
				if start >= 0 && end > start {
					custom1 = body[start+len("<string>") : end]
				}
				_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><i4>0</i4></value></param></params></methodResponse>`))
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		rt, err := NewRTorrentClient(InstanceConfig{Name: "rt-p1c", Type: TypeRTorrent, Host: srv.URL}, nil)
		if err != nil {
			t.Fatalf("NewRTorrentClient failed: %v", err)
		}
		if err := RemoveTorrentTags(ctx, rt, []string{hash}, []string{TransferredTag}); err != nil {
			t.Fatalf("rT RemoveTorrentTags failed: %v", err)
		}
		mu.Lock()
		if setCalled != 1 || custom1 != "MOVIEPILOT,PT" {
			mu.Unlock()
			t.Fatalf("rT 过滤后 custom1 异常: setCalled=%d custom1=%q", setCalled, custom1)
		}
		failRead = true
		mu.Unlock()

		// 读旧标签失败时必须 Fail-Closed 报错且不覆盖
		if err := RemoveTorrentTags(ctx, rt, []string{hash}, []string{"PT"}); err == nil {
			t.Fatal("rT 读 d.custom1 失败时应返回错误")
		}
	})

	t.Run("cleanup_empty_dir_tree_blocks_root_slash", func(t *testing.T) {
		if n := CleanupEmptyDirTree([]string{t.TempDir()}, "/"); n != 0 {
			t.Fatalf("rootDir='/' 必须被拒绝，实际 removed=%d", n)
		}
	})
}
