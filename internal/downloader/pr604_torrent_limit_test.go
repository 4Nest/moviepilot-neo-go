package downloader

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func TestPR604_QBittorrentAddTorrentAppliesPerTorrentLimits(t *testing.T) {
	ctx := context.Background()
	var gotUp, gotDl string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/torrents/add" {
			http.NotFound(w, r)
			return
		}
		_ = r.ParseMultipartForm(4 << 20)
		gotUp = r.FormValue("upLimit")
		gotDl = r.FormValue("dlLimit")
		_, _ = w.Write([]byte("Ok."))
	}))
	defer srv.Close()

	qb, err := NewQBittorrentClient(InstanceConfig{Name: "qb-limit", Type: TypeQBittorrent, Host: srv.URL}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}

	if _, err := qb.AddTorrent(ctx, AddOptions{
		Magnet:             "magnet:?xt=urn:btih:4444444444444444444444444444444444444444",
		UploadLimitBytes:   1048576,
		DownloadLimitBytes: 2097152,
	}); err != nil {
		t.Fatalf("AddTorrent failed: %v", err)
	}
	if gotUp != strconv.FormatInt(1048576, 10) || gotDl != strconv.FormatInt(2097152, 10) {
		t.Fatalf("单种限速未透传：upLimit=%q dlLimit=%q", gotUp, gotDl)
	}

	if _, err := qb.AddTorrent(ctx, AddOptions{
		Magnet: "magnet:?xt=urn:btih:5555555555555555555555555555555555555555",
	}); err != nil {
		t.Fatalf("AddTorrent without limits failed: %v", err)
	}
	if gotUp != "" || gotDl != "" {
		t.Fatalf("未设置限速时不应下发 upLimit/dlLimit：upLimit=%q dlLimit=%q", gotUp, gotDl)
	}
}
