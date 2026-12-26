package chain

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

type batch3dPriorityFilter struct{}

func (f *batch3dPriorityFilter) Evaluate(_ context.Context, _ string, parsed *domain.ParsedMedia, _ *domain.TorrentInfo) (*domain.FilterDecision, error) {
	score := -500
	if parsed != nil && strings.EqualFold(parsed.ResourcePix, "2160p") {
		score = 500
	}
	return &domain.FilterDecision{
		Passed:          true,
		TierCount:       1,
		TierIndex:       0,
		TotalScore:      score,
		EncodedPriority: domain.EncodePriority(1, 0, score),
	}, nil
}

func TestBatch3D_H20R0704_AutoRoutedLeasePreemptCancelsActualDownloader(t *testing.T) {
	ctx := context.Background()
	lowHash := strings.Repeat("a", 40)
	highHash := strings.Repeat("b", 40)
	legacyHash := strings.Repeat("d", 40)

	var mu sync.Mutex
	mainDeleted := make([]string, 0)
	btDeleted := make([]string, 0)
	btTorrents := map[string]map[string]any{}

	newMockQB := func(name string, deletedLog *[]string, store map[string]map[string]any) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/add":
				_ = r.ParseMultipartForm(4 << 20)
				urls := r.FormValue("urls")
				h := lowHash
				if strings.Contains(urls, highHash) {
					h = highHash
				}
				if store != nil {
					mu.Lock()
					store[h] = map[string]any{
						"hash":      h,
						"name":      name + "-" + h[:6],
						"save_path": "/downloads/" + name,
						"tags":      "MOVIEPILOT",
						"state":     "downloading",
						"progress":  0.1,
					}
					mu.Unlock()
				}
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/info":
				mu.Lock()
				var rows []map[string]any
				for _, v := range store {
					rows = append(rows, v)
				}
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(rows)
			case "/api/v2/torrents/delete":
				_ = r.ParseForm()
				hashes := r.FormValue("hashes")
				mu.Lock()
				*deletedLog = append(*deletedLog, hashes)
				if store != nil {
					for _, h := range strings.Split(hashes, "|") {
						delete(store, strings.ToLower(strings.TrimSpace(h)))
					}
				}
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
	}

	mainSrv := newMockQB("Main", &mainDeleted, nil)
	defer mainSrv.Close()
	btSrv := newMockQB("BT", &btDeleted, btTorrents)
	defer btSrv.Close()

	mgr := downloader.NewMultiManager(nil)
	if _, err := mgr.Register(downloader.InstanceConfig{
		Name:    "Main",
		Type:    downloader.TypeQBittorrent,
		BaseURL: mainSrv.URL,
		Default: true,
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Register(downloader.InstanceConfig{
		Name:       "BT",
		Type:       downloader.TypeQBittorrent,
		BaseURL:    btSrv.URL,
		BTDefault:  true,
		BTSavePath: "/downloads/BT",
		Enabled:    true,
	}); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(t.TempDir(), "batch3d_r0704.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	repo := NewDBSubscribeRepository(database)
	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:            "Auto Route Show",
		Year:            "2026",
		Type:            domain.MediaTypeTV,
		TMDBID:          77001,
		Season:          1,
		TotalEpisode:    1,
		LackEpisode:     1,
		BestVersion:     true,
		Downloader:      "",
		MissingEpisodes: map[string][]int{"1": {1}},
		State:           SubscribeStateRunning,
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	disp := NewDownloaderDispatcherAdapter(mgr).WithHistoryDB(database)
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Dispatcher: disp,
		Filter:     &batch3dPriorityFilter{},
		NowFunc:    func() time.Time { return now },
	})

	s1, e1 := 1, 1
	round1 := []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{
				Title:      "Auto.Route.Show.S01E01.720p.WEB-DL-LOW",
				Enclosure:  "magnet:?xt=urn:btih:" + lowHash,
				SitePublic: true,
				SiteName:   "PublicBT",
				Seeders:    30,
				Size:       1 << 30,
			},
			Parsed: &domain.ParsedMedia{
				Title:        "Auto Route Show",
				Year:         "2026",
				Type:         domain.MediaTypeTV,
				BeginSeason:  &s1,
				BeginEpisode: &e1,
				EpisodeList:  []int{1},
				ResourcePix:  "720p",
				ResourceType: "WEB-DL",
			},
		},
	}
	if _, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", round1); err != nil {
		t.Fatalf("round 1 ExecuteSubscribeSearch failed: %v", err)
	}

	leaseKey := EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 1, VersionID: "default"}
	lease1, ok := sc.getActiveLease(leaseKey, now)
	if !ok || lease1.DownloadHash != lowHash {
		t.Fatalf("expected round 1 lease with hash=%s, got ok=%v lease=%+v", lowHash, ok, lease1)
	}
	if lease1.Downloader != "BT" {
		t.Fatalf("expected lease1.Downloader='BT' from resolved route, got %q", lease1.Downloader)
	}

	round2 := []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{
				Title:      "Auto.Route.Show.S01E01.2160p.BluRay.REMUX-HIGH",
				Enclosure:  "magnet:?xt=urn:btih:" + highHash,
				SitePublic: true,
				SiteName:   "PublicBT",
				Seeders:    80,
				Size:       10 << 30,
			},
			Parsed: &domain.ParsedMedia{
				Title:        "Auto Route Show",
				Year:         "2026",
				Type:         domain.MediaTypeTV,
				BeginSeason:  &s1,
				BeginEpisode: &e1,
				EpisodeList:  []int{1},
				ResourcePix:  "2160p",
				ResourceType: "BluRay REMUX",
			},
		},
	}
	if _, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", round2); err != nil {
		t.Fatalf("round 2 ExecuteSubscribeSearch failed: %v", err)
	}

	lease2, ok := sc.getActiveLease(leaseKey, now)
	if !ok || lease2.DownloadHash != highHash || lease2.Downloader != "BT" {
		t.Fatalf("expected round 2 lease hash=%s downloader=BT, got ok=%v lease=%+v", highHash, ok, lease2)
	}

	mu.Lock()
	if len(mainDeleted) != 0 {
		t.Fatalf("expected Main to receive 0 deletes, got mainDeleted=%v", mainDeleted)
	}
	if len(btDeleted) != 1 || btDeleted[0] != lowHash {
		t.Fatalf("expected BT to receive delete for %s, got btDeleted=%v", lowHash, btDeleted)
	}
	if _, stillAliveInBT := btTorrents[lowHash]; stillAliveInBT {
		t.Fatalf("expected preempted torrent %s removed from BT downloader", lowHash)
	}
	// 追加验证：历史空 downloader 租约调用 CancelDownload("", legacyHash, true) 时应跨实例定位到 BT 删除
	btTorrents[legacyHash] = map[string]any{
		"hash":      legacyHash,
		"name":      "BT-legacy",
		"save_path": "/downloads/BT",
		"tags":      "MOVIEPILOT",
		"state":     "downloading",
		"progress":  0.2,
	}
	mu.Unlock()

	if err := disp.CancelDownload(ctx, "", legacyHash, true); err != nil {
		t.Fatalf("CancelDownload with empty downloader failed: %v", err)
	}
	// 若种子在所有实例均不存在，也不得向默认实例 Main 盲发删种请求
	if err := disp.CancelDownload(ctx, "", strings.Repeat("f", 40), true); err != nil {
		t.Fatalf("CancelDownload for missing torrent failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(mainDeleted) != 0 {
		t.Fatalf("Main must never receive blind deletes, got mainDeleted=%v", mainDeleted)
	}
	if len(btDeleted) != 2 || btDeleted[1] != legacyHash {
		t.Fatalf("expected BT to receive second delete for %s, got btDeleted=%v", legacyHash, btDeleted)
	}
}

func TestBatch3D_H20R0705_RTorrentNewTorrentWithOldCreationDateNotReaped(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	freshLoadTime := now.Add(-5 * time.Minute).Unix()
	staleLoadTime := now.Add(-8 * time.Hour).Unix()
	const freshHash = "cccccccccccccccccccccccccccccccccccccccc"
	const staleHash = "dddddddddddddddddddddddddddddddddddddddd"

	dlRoot := t.TempDir()
	freshFile := filepath.Join(dlRoot, "Catalog.Movie.2024.1080p.mkv")
	staleFile := filepath.Join(dlRoot, "Dead.Torrent.2024.1080p.mkv")
	if err := os.WriteFile(freshFile, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staleFile, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		mu              sync.Mutex
		multicallFields string
		erasedHashes    []string
	)
	rtSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		text := string(body)
		w.Header().Set("Content-Type", "text/xml")
		switch {
		case strings.Contains(text, "<methodName>d.multicall2</methodName>"):
			mu.Lock()
			multicallFields = text
			mu.Unlock()
			// 若误查 creation_date 则模拟返回 48h 前制种时间；正确查 load_date 则返回各自真实入队时间
			freshTS := freshLoadTime
			staleTS := staleLoadTime
			if strings.Contains(text, "d.creation_date=") {
				freshTS = now.Add(-48 * time.Hour).Unix()
			}
			_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><array><data>` +
				`<value><array><data>` +
				`<value><string>` + strings.ToUpper(freshHash) + `</string></value>` +
				`<value><string>Catalog.Movie.2024.1080p.mkv</string></value>` +
				`<value><i8>2000000000</i8></value><value><i8>0</i8></value><value><i8>0</i8></value><value><i8>0</i8></value>` +
				`<value><i4>1</i4></value><value><i4>0</i4></value><value><string>` + dlRoot + `</string></value>` +
				`<value><string>MOVIEPILOT</string></value><value><i4>1</i4></value><value><i4>1</i4></value><value><i4>0</i4></value>` +
				`<value><string>` + freshFile + `</string></value><value><i8>` + strconv.FormatInt(freshTS, 10) + `</i8></value>` +
				`</data></array></value>` +
				`<value><array><data>` +
				`<value><string>` + strings.ToUpper(staleHash) + `</string></value>` +
				`<value><string>Dead.Torrent.2024.1080p.mkv</string></value>` +
				`<value><i8>2000000000</i8></value><value><i8>0</i8></value><value><i8>0</i8></value><value><i8>0</i8></value>` +
				`<value><i4>1</i4></value><value><i4>0</i4></value><value><string>` + dlRoot + `</string></value>` +
				`<value><string>MOVIEPILOT</string></value><value><i4>1</i4></value><value><i4>1</i4></value><value><i4>0</i4></value>` +
				`<value><string>` + staleFile + `</string></value><value><i8>` + strconv.FormatInt(staleTS, 10) + `</i8></value>` +
				`</data></array></value>` +
				`</data></array></value></param></params></methodResponse>`))
		case strings.Contains(text, "<methodName>d.base_path</methodName>"):
			p := staleFile
			if strings.Contains(text, strings.ToUpper(freshHash)) {
				p = freshFile
			}
			_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><string>` + p + `</string></value></param></params></methodResponse>`))
		case strings.Contains(text, "<methodName>d.erase</methodName>"):
			mu.Lock()
			if strings.Contains(text, strings.ToUpper(freshHash)) {
				erasedHashes = append(erasedHashes, freshHash)
			}
			if strings.Contains(text, strings.ToUpper(staleHash)) {
				erasedHashes = append(erasedHashes, staleHash)
			}
			mu.Unlock()
			_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><i4>0</i4></value></param></params></methodResponse>`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer rtSrv.Close()

	mgr := downloader.NewMultiManager(rtSrv.Client())
	if _, err := mgr.Register(downloader.InstanceConfig{
		Name:         "rt-main",
		Type:         downloader.TypeRTorrent,
		BaseURL:      rtSrv.URL + "/RPC2",
		DownloadRoot: dlRoot,
		Default:      true,
		Enabled:      true,
	}); err != nil {
		t.Fatal(err)
	}

	repo := newMockSubRepo()
	disp := NewDownloaderDispatcherAdapter(mgr)
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:             repo,
		Dispatcher:       disp,
		NowFunc:          func() time.Time { return now },
		StalledThreshold: 6 * time.Hour,
	})

	reaped, err := sc.ReapStalledDownloads(ctx)
	if err != nil {
		t.Fatalf("ReapStalledDownloads failed: %v", err)
	}

	mu.Lock()
	fieldsCopy := multicallFields
	erasedCopy := append([]string(nil), erasedHashes...)
	mu.Unlock()

	if !strings.Contains(fieldsCopy, "<string>d.load_date=</string>") || strings.Contains(fieldsCopy, "d.creation_date=") {
		t.Fatalf("expected RTorrentClient.ListTorrents to query d.load_date= without d.creation_date=, got=%s", fieldsCopy)
	}
	if len(reaped) != 1 || reaped[0] != staleHash || len(erasedCopy) != 1 || erasedCopy[0] != staleHash {
		t.Fatalf("expected only genuinely stale torrent reaped, reaped=%v erased=%v", reaped, erasedCopy)
	}
	if bl, _ := repo.IsDownloadBlacklisted(ctx, freshHash, now); bl {
		t.Fatalf("newly added torrent must not be blacklisted")
	}
	if bl, _ := repo.IsDownloadBlacklisted(ctx, staleHash, now); !bl {
		t.Fatalf("genuinely stale torrent must be blacklisted")
	}
}
