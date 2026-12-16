package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

func TestHandleSubscribeRefresh_UsesSpiderModeWhenConfigured(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "sub_spider.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	var spiderHits atomic.Int32
	mockSite := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/torrents.php" {
			spiderHits.Add(1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><body><table class="torrents"><tbody>
<tr>
	<td class="rowfollow">Movie</td>
	<td class="rowfollow"><table class="torrentname"><tr><td class="embedded">
		<a href="details.php?id=701" title="Manual.Spider.Movie.2026.2160p.WEB-DL-Group">Manual Spider</a>
		<img class="pro_free" /><br/>手动爬虫测试
		<a href="download.php?id=701">DL</a>
	</td></tr></table></td>
	<td class="rowfollow"><span title="2026-12-16 12:00:00">1m</span></td>
	<td class="rowfollow">8.0 GB</td>
	<td class="rowfollow">30</td>
	<td class="rowfollow">2</td>
	<td class="rowfollow">15</td>
	<td class="rowfollow">Group</td>
</tr>
</tbody></table></body></html>`))
			return
		}
		http.NotFound(w, r)
	}))
	defer mockSite.Close()

	res, err := database.Exec(ctx, `
		INSERT INTO site (name, domain, url, rss, pri, public, is_active)
		VALUES ('APISpiderSite', 'apispider.local', ?, '', 1, 1, 1)`,
		mockSite.URL+"/",
	)
	if err != nil {
		t.Fatal(err)
	}
	siteID, _ := res.LastInsertId()
	if err := database.SetConfig(ctx, "RssSites", []int64{siteID}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Env:SUBSCRIBE_MODE", "spider"); err != nil {
		t.Fatal(err)
	}

	reg, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	siteRepo := chain.NewDBSiteRepository(database).WithBundleRegistry(reg)
	siteChain := chain.NewSiteChain(reg, nil, nil, nil, siteRepo)
	siteChain.SetHTTPClient(mockSite.Client())
	siteChain.SetSpiders(indexer.NewSpiderRegistry(mockSite.Client(), nil))

	subRepo := chain.NewDBSubscribeRepository(database)
	if _, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:   "Unrelated Movie",
		Year:   "2026",
		Type:   domain.MediaTypeMovie,
		TMDBID: 991234,
		State:  chain.SubscribeStateRunning,
	}); err != nil {
		t.Fatal(err)
	}
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{Repo: subRepo})

	srv := NewServer(Dependencies{
		DB:             database,
		Config:         &config.Manager{Store: database},
		SiteChain:      siteChain,
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
	})

	rec := httptest.NewRecorder()
	srv.handleSubscribeRefresh(rec, httptest.NewRequest(http.MethodGet, "/api/v1/subscribe/refresh", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Success bool           `json:"success"`
		Data    map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !body.Success {
		t.Fatalf("expected success=true, body=%s", rec.Body.String())
	}
	if body.Data["mode"] != "spider" {
		t.Fatalf("expected data.mode=spider, got %v", body.Data["mode"])
	}
	if got, _ := body.Data["rss_fetched"].(float64); int(got) != 1 {
		t.Fatalf("expected data.rss_fetched=1, got %v", body.Data["rss_fetched"])
	}
	if spiderHits.Load() != 1 {
		t.Fatalf("expected spider list page hit once, got %d", spiderHits.Load())
	}
}
