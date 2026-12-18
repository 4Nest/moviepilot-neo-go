package chain

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestIssue74_AC6_RSSPartialMatchNegCacheNoFullScanSpike(t *testing.T) {
	ctx := context.Background()
	_, subRepo, closeDB := openFix2KChainDB(t)
	defer closeDB()

	const (
		numSubs  = 200
		numItems = 500
	)
	subs := make([]*SubscribeRecord, 0, numSubs)
	for i := 1; i <= numSubs; i++ {
		sub := &SubscribeRecord{
			Name:   fmt.Sprintf("Issue74Movie%03d", i),
			Type:   domain.MediaTypeMovie,
			IMDBID: fmt.Sprintf("tt%d", i),
			State:  SubscribeStateRunning,
		}
		id, err := subRepo.CreateSubscribe(ctx, sub)
		if err != nil {
			t.Fatalf("CreateSubscribe #%d 失败: %v", i, err)
		}
		sub.ID = id
		subs = append(subs, sub)
	}

	torrents := make([]domain.TorrentInfo, 0, numItems)
	for i := 0; i < numItems; i++ {
		imdbNum := (i % 50) + 1
		torrents = append(torrents, domain.TorrentInfo{
			SiteID:   1,
			SiteName: "TestSite",
			Title:    fmt.Sprintf("Partial.Match.Movie.%04d.2026.1080p.WEB-DL-GRP", i),
			IMDBID:   fmt.Sprintf("tt%d", imdbNum),
			InfoHash: fmt.Sprintf("%040x", i+1),
			PageURL:  fmt.Sprintf("https://example.com/details.php?id=%d", i+1),
		})
	}

	rec := &countingRSSRecognizer{base: metainfo.NewEngine(metainfo.ParseOptions{})}
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       subRepo,
		Recognizer: rec,
	})

	start1 := time.Now()
	if _, err := sc.ProcessRSSBatchWithSubs(ctx, torrents, subs); err != nil {
		t.Fatalf("round 1 失败: %v", err)
	}
	dur1 := time.Since(start1)

	start2 := time.Now()
	if _, err := sc.ProcessRSSBatchWithSubs(ctx, torrents, subs); err != nil {
		t.Fatalf("round 2 失败: %v", err)
	}
	dur2 := time.Since(start2)

	sc.rssMu.Lock()
	missLen := len(sc.rssMissMap)
	nodePoolLen := len(sc.rssMissNodes)
	sc.rssMu.Unlock()

	if missLen > maxRSSMissEntries {
		t.Fatalf("rssMissMap 超出容量上限: got=%d max=%d", missLen, maxRSSMissEntries)
	}
	if nodePoolLen > maxRSSMissEntries+1 {
		t.Fatalf("rssMissNodes 槽位池超出上限: got=%d max=%d", nodePoolLen, maxRSSMissEntries+1)
	}
	t.Logf("AC-6 200subs x 500items partial match: round1=%v round2=%v missLen=%d nodePoolLen=%d",
		dur1, dur2, missLen, nodePoolLen)
}

func TestIssue74_AC6_RSSMissCacheSemanticsAndConcurrency(t *testing.T) {
	sc := NewSubscribeChain(SubscribeChainDeps{})
	baseNow := time.Unix(1700000000, 0)

	// 1. 容量上限与淘汰语义：写入超过 maxRSSMissEntries 的条目，总量严格封顶且最老条目被淘汰
	const extra = 500
	total := maxRSSMissEntries + extra
	batch := make([]rssMissKey, total)
	hashes := make([][20]byte, total)
	for i := 0; i < total; i++ {
		h := sha1.Sum([]byte(fmt.Sprintf("item-%d", i)))
		hashes[i] = h
		batch[i] = rssMissKey{subID: 1, fpHash: h}
	}
	sc.markRSSMissWithGen(1, hashes, baseNow, 0)

	sc.rssMu.Lock()
	gotLen := len(sc.rssMissMap)
	gotNodes := len(sc.rssMissNodes)
	_, oldestPresent := sc.rssMissMap[batch[0]]
	_, newestPresent := sc.rssMissMap[batch[total-1]]
	sc.rssMu.Unlock()

	if gotLen != maxRSSMissEntries {
		t.Fatalf("期望 rssMissMap 精确封顶为 %d，实际=%d", maxRSSMissEntries, gotLen)
	}
	if gotNodes != maxRSSMissEntries+1 {
		t.Fatalf("期望 rssMissNodes 长度为 %d，实际=%d", maxRSSMissEntries+1, gotNodes)
	}
	if oldestPresent {
		t.Fatal("最老条目应被淘汰")
	}
	if !newestPresent {
		t.Fatal("最新条目应被保留")
	}

	// 2. TTL 过期语义 + 规则变更失效
	sc2 := NewSubscribeChain(SubscribeChainDeps{})
	h1 := sha1.Sum([]byte("ttl-item-1"))
	h2 := sha1.Sum([]byte("ttl-item-2"))
	gen1 := sc2.syncSubscribeRSSSignature(10, "sig-v1")
	sc2.markRSSMissWithGen(10, [][20]byte{h1}, baseNow, gen1)

	entries := []batchRSSEntry{{fp: "ttl-item-1", fpHash: h1}}
	if mask := sc2.rssBatchSkipMask(10, entries, baseNow.Add(time.Hour)); !mask[0] {
		t.Fatal("TTL 有效期内应命中跳过")
	}
	if mask := sc2.rssBatchSkipMask(10, entries, baseNow.Add(DefaultRSSSeenTTL+time.Second)); mask[0] {
		t.Fatal("TTL 过期后不应跳过")
	}
	sc2.rssMu.Lock()
	_, stillInMap := sc2.rssMissMap[rssMissKey{subID: 10, fpHash: h1}]
	sc2.rssMu.Unlock()
	if stillInMap {
		t.Fatal("命中过期条目后应从 rssMissMap 清理")
	}

	// 验证头部分批清理能清理已过期的低水位条目
	sc2.markRSSMissWithGen(10, [][20]byte{h1}, baseNow, gen1)
	sc2.markRSSMissWithGen(10, [][20]byte{h2}, baseNow.Add(DefaultRSSSeenTTL+time.Second), gen1)
	sc2.rssMu.Lock()
	_, h1AfterSweep := sc2.rssMissMap[rssMissKey{subID: 10, fpHash: h1}]
	_, h2AfterSweep := sc2.rssMissMap[rssMissKey{subID: 10, fpHash: h2}]
	sc2.rssMu.Unlock()
	if h1AfterSweep {
		t.Fatal("分批过期清理应移除已过期头部条目 h1")
	}
	if !h2AfterSweep {
		t.Fatal("未过期新条目 h2 不应被误删")
	}

	// 规则变更失效
	sc2.syncSubscribeRSSSignature(10, "sig-v2")
	if mask := sc2.rssBatchSkipMask(10, []batchRSSEntry{{fp: "ttl-item-2", fpHash: h2}}, baseNow.Add(DefaultRSSSeenTTL+2*time.Second)); mask[0] {
		t.Fatal("规则签名变更后旧缓存应失效")
	}

	// 3. 并发 -race 安全
	scRace := NewSubscribeChain(SubscribeChainDeps{})
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			subID := int64((gid % 4) + 1)
			localHashes := make([][20]byte, 0, 50)
			localEntries := make([]batchRSSEntry, 0, 50)
			for j := 0; j < 50; j++ {
				fp := fmt.Sprintf("race-%d-%d", gid, j)
				fh := sha1.Sum([]byte(fp))
				localHashes = append(localHashes, fh)
				localEntries = append(localEntries, batchRSSEntry{fp: fp, fpHash: fh})
			}
			for round := 0; round < 10; round++ {
				now := baseNow.Add(time.Duration(round) * time.Minute)
				gen := scRace.syncSubscribeRSSSignature(subID, fmt.Sprintf("sig-%d", round%2))
				scRace.markRSSMissWithGen(subID, localHashes, now, gen)
				_ = scRace.rssBatchSkipMask(subID, localEntries, now)
				if round%5 == 0 {
					scRace.InvalidateRSSSeenForSubscribe(subID)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestIssue74_AC7_RSSSiteMismatchSkipsAliasLookup(t *testing.T) {
	ctx := context.Background()
	_, subRepo, closeDB := openFix2KChainDB(t)
	defer closeDB()

	const numSubs = 50
	subs := make([]*SubscribeRecord, 0, numSubs)
	for i := 1; i <= numSubs; i++ {
		sub := &SubscribeRecord{
			Name:   fmt.Sprintf("Site2OnlyShow%02d", i),
			Type:   domain.MediaTypeTV,
			TMDBID: 10000 + i,
			State:  SubscribeStateRunning,
			Sites:  []int64{2},
		}
		id, err := subRepo.CreateSubscribe(ctx, sub)
		if err != nil {
			t.Fatalf("CreateSubscribe #%d 失败: %v", i, err)
		}
		sub.ID = id
		subs = append(subs, sub)
	}

	var detailCalls atomic.Int32
	metaGW := &issue60StubMetadataGateway{
		detailFn: func(_ context.Context, _, _ string, _ domain.MediaType) (*domain.MediaInfo, error) {
			detailCalls.Add(1)
			return nil, errors.New("mock detail failure")
		},
	}
	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       subRepo,
		MediaChain: NewMediaChain(rec, metaGW),
		Recognizer: rec,
	})

	site1Torrent := domain.TorrentInfo{
		SiteID:   1,
		SiteName: "TestSite",
		Title:    "Unrelated.Site1.Release.S01E01.1080p.WEB-DL-GRP",
		InfoHash: "1111111111111111111111111111111111111111",
		PageURL:  "https://example.com/details.php?id=101",
	}

	for round := 1; round <= 2; round++ {
		matched, err := sc.ProcessRSSBatchWithSubs(ctx, []domain.TorrentInfo{site1Torrent}, subs)
		if err != nil {
			t.Fatalf("round %d 失败: %v", round, err)
		}
		if matched != 0 {
			t.Fatalf("round %d 预期 matched=0，实际=%d", round, matched)
		}
	}
	if got := detailCalls.Load(); got != 0 {
		t.Fatalf("站点不匹配时详情/别名服务调用次数必须为 0，实际=%d", got)
	}
}

func TestIssue74_AC7_RSSSiteAllowedUnrestrictedAndUnknownStillLoadAliases(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, name string, subSites []int64, versionRules []VersionRule, siteID int64, expectCalls bool, expectMatch bool) {
		t.Helper()
		_, subRepo, closeDB := openFix2KChainDB(t)
		defer closeDB()

		sub := &SubscribeRecord{
			Name:            "主标题不可命中",
			Type:            domain.MediaTypeTV,
			TMDBID:          20001,
			Season:          1,
			TotalEpisode:    1,
			StartEpisode:    1,
			MissingEpisodes: map[string][]int{"1": {1}},
			LackEpisode:     1,
			State:           SubscribeStateRunning,
			Sites:           subSites,
			VersionRules:    versionRules,
		}
		id, err := subRepo.CreateSubscribe(ctx, sub)
		if err != nil {
			t.Fatalf("%s CreateSubscribe 失败: %v", name, err)
		}
		sub.ID = id

		var detailCalls atomic.Int32
		metaGW := &issue60StubMetadataGateway{
			detailFn: func(_ context.Context, source, mediaID string, _ domain.MediaType) (*domain.MediaInfo, error) {
				detailCalls.Add(1)
				if source == "tmdb" && mediaID == "20001" {
					return &domain.MediaInfo{
						Source:  "tmdb",
						Type:    domain.MediaTypeTV,
						Title:   "主标题不可命中",
						EnTitle: "Alias Target Show",
						TMDBID:  20001,
					}, nil
				}
				return nil, nil
			},
			recognizeFn: func(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
				return &domain.MediaInfo{
					Source:  "tmdb",
					Type:    domain.MediaTypeTV,
					Title:   "主标题不可命中",
					EnTitle: "Alias Target Show",
					TMDBID:  20001,
				}, nil
			},
		}
		rec := metainfo.NewEngine(metainfo.ParseOptions{})
		disp := &flakyRSSDispatcher{}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:       subRepo,
			MediaChain: NewMediaChain(rec, metaGW),
			Recognizer: rec,
			Dispatcher: disp,
		})

		tor := domain.TorrentInfo{
			SiteID:    siteID,
			SiteName:  "TestSite",
			Title:     "Alias.Target.Show.S01E01.1080p.WEB-DL-GRP",
			Enclosure: "https://example.com/download.php?id=20001",
			PageURL:   "https://example.com/details.php?id=20001",
			InfoHash:  fmt.Sprintf("22222222222222222222222222222222222222%02d", siteID),
			Size:      512 * 1024 * 1024,
		}
		matched, err := sc.ProcessRSSBatchWithSubs(ctx, []domain.TorrentInfo{tor}, []*SubscribeRecord{sub})
		if err != nil {
			t.Fatalf("%s ProcessRSSBatchWithSubs 失败: %v", name, err)
		}
		gotCalls := detailCalls.Load()
		if expectCalls && gotCalls == 0 {
			t.Fatalf("%s 预期触发别名详情查询，实际 calls=0", name)
		}
		if !expectCalls && gotCalls != 0 {
			t.Fatalf("%s 预期跳过别名详情查询，实际 calls=%d", name, gotCalls)
		}
		if expectMatch && matched != 1 {
			t.Fatalf("%s 预期通过别名命中并推送 1 条，实际 matched=%d", name, matched)
		}
		if !expectMatch && matched != 0 {
			t.Fatalf("%s 预期不命中，实际 matched=%d", name, matched)
		}
	}

	disabled := false
	runCase(t, "允许站点匹配", []int64{2}, nil, 2, true, true)
	runCase(t, "未限制站点", nil, nil, 1, true, true)
	runCase(t, "未知站点SiteID=0放行", []int64{2}, nil, 0, true, true)
	runCase(t, "全部版本禁用跳过", nil, []VersionRule{{VersionID: "v1", Enabled: &disabled, Sites: []int64{1}}}, 1, false, false)
}
