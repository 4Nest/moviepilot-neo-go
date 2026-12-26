package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

func TestBatch3D_H20R0706_LoadDownloadersFromDBPreservesPathAndPort(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	seenPaths := map[string]int{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenPaths[r.URL.Path]++
		mu.Unlock()
		if r.URL.Path != "/RPC2" && r.URL.Path != "/custom-rpc" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><string>0.9.8</string></value></param></params></methodResponse>`))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	portNum, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(t.TempDir(), "batch3d_dl.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	if err := database.SetConfig(ctx, "Downloaders", []any{
		map[string]any{
			"name":    "rt-default-ui",
			"type":    downloader.TypeRTorrent,
			"enabled": true,
			"default": true,
			"config": map[string]any{
				"host": srv.URL,
			},
		},
		map[string]any{
			"name":    "rt-custom-path-port",
			"type":    downloader.TypeRTorrent,
			"enabled": true,
			"config": map[string]any{
				"host": u.Hostname(),
				"port": portNum,
				"path": "/custom-rpc",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	mgr := downloader.NewMultiManager(srv.Client())
	loadDownloadersFromDB(ctx, database, mgr, nil)

	for _, name := range []string{"rt-default-ui", "rt-custom-path-port"} {
		drv, gerr := mgr.Get(name)
		if gerr != nil {
			t.Fatalf("Get(%s) failed: %v", name, gerr)
		}
		ver, perr := drv.Ping(ctx)
		if perr != nil || ver != "0.9.8" {
			t.Fatalf("Ping(%s) failed: ver=%q err=%v", name, ver, perr)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if seenPaths["/RPC2"] != 1 || seenPaths["/custom-rpc"] != 1 || seenPaths["/"] != 0 {
		t.Fatalf("expected 1 hit on /RPC2 and 1 hit on /custom-rpc, got=%+v", seenPaths)
	}
}

func TestBatch3D_H20R0709_ParseDownloaderPathMappingsWindowsAndArrows(t *testing.T) {
	t.Run("Windows 盘符冒号与双向箭头分隔符对齐前端解析", func(t *testing.T) {
		m1 := parseDownloaderPathMappings(`C:\downloads:/mnt/media/downloads`)
		if len(m1) != 1 || m1[0].RemotePrefix != `C:\downloads` || m1[0].LocalPrefix != `/mnt/media/downloads` {
			t.Fatalf("Windows->POSIX colon mapping misparsed: %+v", m1)
		}

		m2 := parseDownloaderPathMappings([]any{`C:\dl:C:\media`})
		if len(m2) != 1 || m2[0].RemotePrefix != `C:\dl` || m2[0].LocalPrefix != `C:\media` {
			t.Fatalf("Windows->Windows colon mapping in []any misparsed: %+v", m2)
		}

		m3 := parseDownloaderPathMappings("D:\\downloads -> /mnt/media\r\n/downloads => /data/downloads; /anime:/mnt/anime")
		if len(m3) != 3 {
			t.Fatalf("expected 3 mappings from multiline/semicolon arrow text, got=%+v", m3)
		}
		if m3[0].RemotePrefix != `D:\downloads` || m3[0].LocalPrefix != `/mnt/media` {
			t.Fatalf("arrow mapping #0 mismatch: %+v", m3[0])
		}
		if m3[1].RemotePrefix != `/downloads` || m3[1].LocalPrefix != `/data/downloads` {
			t.Fatalf("fat-arrow mapping #1 mismatch: %+v", m3[1])
		}
		if m3[2].RemotePrefix != `/anime` || m3[2].LocalPrefix != `/mnt/anime` {
			t.Fatalf("colon mapping #2 mismatch: %+v", m3[2])
		}

		m4 := parseDownloaderPathMappings([]string{`E:\pt -> /vol1/pt`, `F:\tv=>/vol1/tv`})
		if len(m4) != 2 || m4[0].RemotePrefix != `E:\pt` || m4[0].LocalPrefix != `/vol1/pt` || m4[1].RemotePrefix != `F:\tv` || m4[1].LocalPrefix != `/vol1/tv` {
			t.Fatalf("[]string arrow mappings misparsed: %+v", m4)
		}
	})
}
