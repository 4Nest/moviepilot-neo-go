package chain

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type issue366RecordingEventBus struct {
	mu     sync.Mutex
	events []domain.Event
}

func (b *issue366RecordingEventBus) Publish(_ context.Context, topic domain.EventType, payload any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = append(b.events, domain.Event{
		Type:    topic,
		Payload: payload,
	})
}

func (b *issue366RecordingEventBus) DispatchChain(_ context.Context, _ domain.EventType, _ any) (*domain.ChainEvent, error) {
	return nil, nil
}

func (b *issue366RecordingEventBus) snapshot() []domain.Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]domain.Event, len(b.events))
	copy(out, b.events)
	return out
}

func (b *issue366RecordingEventBus) reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = nil
}

type issue366StubQBDriver struct {
	captureDownloaderDriver
	mu      sync.Mutex
	already bool
	next    string
}

func (d *issue366StubQBDriver) ListTorrents(_ context.Context, _ downloader.ListFilter) ([]downloader.TorrentItem, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.already || d.next == "" {
		return nil, nil
	}
	return []downloader.TorrentItem{
		{
			Hash:     d.next,
			Name:     "existing",
			SavePath: "/downloads/movies",
			Tags:     []string{downloader.DefaultTorrentTag},
		},
	}, nil
}
func (d *issue366StubQBDriver) AddTorrent(_ context.Context, opts downloader.AddOptions) (*downloader.AddResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.opts = append(d.opts, opts)
	return &downloader.AddResult{
		Hash:          d.next,
		Name:          opts.FileName,
		AlreadyExists: d.already,
	}, nil
}

func TestIssue366_SubscribeSearchAndRSSPublishMatchedAndDownloadAddedWithResolvedDownloader(t *testing.T) {
	ctx := context.Background()
	repo := newMockSubRepo()
	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	evBus := &issue366RecordingEventBus{}

	qbDrv := &issue366StubQBDriver{
		captureDownloaderDriver: captureDownloaderDriver{name: "qb"},
		next:                    "1122334455667788990011223344556677889900",
	}
	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name:    "qb",
		Type:    downloader.TypeQBittorrent,
		Enabled: true,
		Default: true,
	}, qbDrv)
	dlAdapter := NewDownloaderDispatcherAdapter(dlMgr).WithDownloadDirResolver(func(_ context.Context, sub *SubscribeRecord, _ domain.TorrentInfo) string {
		if sub != nil && sub.Type == domain.MediaTypeTV {
			return "local:/downloads/tv"
		}
		return "local:/downloads/movies"
	})

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Recognizer: rec,
		Dispatcher: dlAdapter,
		Events:     evBus,
	})

	// 1. 电影订阅未显式填写 Downloader / SavePath，命中后应回填真实解析的 qb 与 /downloads/movies，
	//    并按序发布 EventSubscribeMatched + EventDownloadAdded。
	movieSubID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:   "西虹市首富",
		Year:   "2018",
		Type:   domain.MediaTypeMovie,
		TMDBID: 531593,
		State:  SubscribeStateNew,
	})
	if err != nil {
		t.Fatalf("CreateSubscribe 失败: %v", err)
	}

	movieTor := domain.TorrentInfo{
		SiteName:  "DemoIndexer",
		Title:     "西虹市首富 Hello.Mr.Billionaire.2018.2160p.WEB-DL.H265.AAC",
		Enclosure: "magnet:?xt=urn:btih:1122334455667788990011223344556677889900",
		InfoHash:  "1122334455667788990011223344556677889900",
		Size:      4509715660,
		Seeders:   42,
	}
	round, err := sc.ExecuteSubscribeSearch(ctx, movieSubID, "immediate", []indexer.SearchResultItem{{Torrent: movieTor}})
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch(movie) 失败: %v", err)
	}
	if round.SelectedCount != 1 {
		t.Fatalf("期望命中 1 个候选，实际 selected=%d", round.SelectedCount)
	}

	evs := evBus.snapshot()
	if len(evs) != 2 {
		t.Fatalf("期望按序发布 2 条事件 (subscribe.matched + download.added)，实际=%d (%+v)", len(evs), evs)
	}
	if evs[0].Type != domain.EventSubscribeMatched {
		t.Fatalf("第 1 条事件应为 EventSubscribeMatched，实际=%q", evs[0].Type)
	}
	matchedMap, ok := evs[0].Payload.(map[string]any)
	if !ok {
		t.Fatalf("EventSubscribeMatched payload 应为 map[string]any，实际=%T", evs[0].Payload)
	}
	if gotID, _ := matchedMap["subscribe_id"].(int64); gotID != movieSubID {
		t.Fatalf("subscribe_id=%v want=%d", matchedMap["subscribe_id"], movieSubID)
	}
	if matchedMap["title"] != "西虹市首富" || matchedMap["year"] != "2018" ||
		matchedMap["media_type"] != string(domain.MediaTypeMovie) ||
		matchedMap["site"] != "DemoIndexer" ||
		matchedMap["torrent_title"] != strings.TrimSpace(movieTor.Title) {
		t.Fatalf("EventSubscribeMatched payload 字段不匹配: %+v", matchedMap)
	}
	if gotTMDB, _ := matchedMap["tmdb_id"].(int); gotTMDB != 531593 {
		t.Fatalf("tmdb_id=%v want=531593", matchedMap["tmdb_id"])
	}
	if _, hasSeason := matchedMap["season"]; hasSeason {
		t.Fatalf("电影订阅命中不应包含 season 字段: %+v", matchedMap)
	}

	if evs[1].Type != domain.EventDownloadAdded {
		t.Fatalf("第 2 条事件应为 EventDownloadAdded，实际=%q", evs[1].Type)
	}
	dlMap, ok := evs[1].Payload.(map[string]any)
	if !ok {
		t.Fatalf("EventDownloadAdded payload 应为 map[string]any，实际=%T", evs[1].Payload)
	}
	if dlMap["download_hash"] != "1122334455667788990011223344556677889900" {
		t.Fatalf("download_hash 不匹配: %+v", dlMap)
	}
	if dlMap["downloader"] != "qb" {
		t.Fatalf("downloader 应为真实解析出的 qb（绝非 site_name），实际=%#v", dlMap["downloader"])
	}
	if dlMap["save_path"] != "/downloads/movies" {
		t.Fatalf("save_path 应为脱敏后的 /downloads/movies，实际=%#v", dlMap["save_path"])
	}
	if dlMap["title_year"] != "西虹市首富 (2018)" || dlMap["torrent_title"] != strings.TrimSpace(movieTor.Title) {
		t.Fatalf("title_year / torrent_title 不匹配: %+v", dlMap)
	}
	if gotBytes, _ := dlMap["size_bytes"].(int64); gotBytes != 4509715660 {
		t.Fatalf("size_bytes=%v want=4509715660", dlMap["size_bytes"])
	}
	if gotSizeText, _ := dlMap["size"].(string); !strings.Contains(gotSizeText, "GB") {
		t.Fatalf("面向通知模板的展示字段 size 应保留可读文本，实际=%#v", dlMap["size"])
	}
	if gotSubID, _ := dlMap["subscribe_id"].(int64); gotSubID != movieSubID {
		t.Fatalf("subscribe_id=%v want=%d", dlMap["subscribe_id"], movieSubID)
	}

	// 2. 剧集 RSS 命中：验证 EventSubscribeMatched 携带 season 且 EventDownloadAdded 携带解析后的下载目录与下载器
	evBus.reset()
	qbDrv.next = "aabbccddeeff00112233445566778899aabbccdd"
	tvSubID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:         "星际迷航示例",
		Year:         "2025",
		Type:         domain.MediaTypeTV,
		TMDBID:       600001,
		Season:       2,
		TotalEpisode: 12,
		LackEpisode:  12,
		State:        SubscribeStateRunning,
	})
	if err != nil {
		t.Fatalf("CreateSubscribe(tv) 失败: %v", err)
	}
	tvTor := domain.TorrentInfo{
		SiteName:  "DemoTVIndexer",
		Title:     "星际迷航示例 S02E01 2025 1080p WEB-DL H265",
		Enclosure: "magnet:?xt=urn:btih:aabbccddeeff00112233445566778899aabbccdd",
		InfoHash:  "aabbccddeeff00112233445566778899aabbccdd",
		Size:      1073741824,
		Seeders:   20,
	}
	tvRound, err := sc.ExecuteSubscribeSearch(ctx, tvSubID, "rss", []indexer.SearchResultItem{{Torrent: tvTor}})
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch(tv) 失败: %v", err)
	}
	if tvRound.SelectedCount != 1 {
		t.Fatalf("期望剧集 RSS 命中 1 个候选，实际 selected=%d", tvRound.SelectedCount)
	}
	tvEvs := evBus.snapshot()
	if len(tvEvs) != 2 || tvEvs[0].Type != domain.EventSubscribeMatched || tvEvs[1].Type != domain.EventDownloadAdded {
		t.Fatalf("剧集 RSS 命中应发布 subscribe.matched + download.added，实际=%+v", tvEvs)
	}
	tvMatched := tvEvs[0].Payload.(map[string]any)
	if gotSeason, ok := tvMatched["season"].(int); !ok || gotSeason != 2 {
		t.Fatalf("剧集订阅命中应携带 season=2，实际=%#v", tvMatched["season"])
	}
	tvDL := tvEvs[1].Payload.(map[string]any)
	if tvDL["downloader"] != "qb" || tvDL["save_path"] != "/downloads/tv" {
		t.Fatalf("剧集下载事件 downloader/save_path 异常: %+v", tvDL)
	}

	// 3. 当种子已存在于下载器（ErrTorrentAlreadyInDownloader）时，绝不重复发布 subscribe.matched 或 download.added
	evBus.reset()
	qbDrv.already = true
	qbDrv.next = "ffeeddccbbaa99887766554433221100ffeeddcc"
	dupSubID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:   "重复任务防重测试",
		Year:   "2024",
		Type:   domain.MediaTypeMovie,
		TMDBID: 600002,
		State:  SubscribeStateRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	dupTor := domain.TorrentInfo{
		SiteName:  "DemoIndexer",
		Title:     "重复任务防重测试 2024 1080p WEB-DL",
		Enclosure: "magnet:?xt=urn:btih:ffeeddccbbaa99887766554433221100ffeeddcc",
		InfoHash:  "ffeeddccbbaa99887766554433221100ffeeddcc",
		Size:      2147483648,
	}
	if _, err := sc.ExecuteSubscribeSearch(ctx, dupSubID, "rss", []indexer.SearchResultItem{{Torrent: dupTor}}); err != nil {
		t.Fatalf("ExecuteSubscribeSearch(dup) 失败: %v", err)
	}
	if got := evBus.snapshot(); len(got) != 0 {
		t.Fatalf("下载器已有种子时绝不应广播 subscribe.matched 或 download.added，实际=%+v", got)
	}
}
