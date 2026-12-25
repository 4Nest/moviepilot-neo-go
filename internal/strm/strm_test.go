package strm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type mockCloudResolver struct {
	fn func(ctx context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error)
}

func (m *mockCloudResolver) ResolveDirectLink(ctx context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	return m.fn(ctx, req)
}
func (m *mockCloudResolver) PrewarmDirectLink(ctx context.Context, req domain.CloudLinkRequest) error {
	_, err := m.fn(ctx, req)
	return err
}
func (m *mockCloudResolver) GuardState(_ context.Context, _ string) domain.CloudGuardState {
	return domain.CloudGuardState{}
}

func TestAtomicWriterPreservesMtimeAndProtectsCompanions(t *testing.T) {
	tmpDir := t.TempDir()
	strmRoot := filepath.Join(tmpDir, "strm")
	proj := domain.PathProjector{
		LocalRoot: filepath.Join(tmpDir, "local"),
		CloudRoot: "/media",
		StrmRoot:  strmRoot,
	}
	store := NewMemoryStore()
	writer := NewWriter(WriterConfig{
		Projector:       proj,
		RedirectBaseURL: "http://127.0.0.1:3001/redirect",
		SigningSecret:   "test-secret",
		Store:           store,
	})

	rel, err := domain.NewMediaRelPath("电影/动画电影/Dune (2024)/Dune (2024) 2160p HDR10+.mkv")
	if err != nil {
		t.Fatal(err)
	}

	// 1. 强断言：cloud_path 严禁写入 HTTP URL
	if _, err := writer.WriteAtomic(context.Background(), WriteInput{
		MediaRelPath: rel,
		CloudPath:    "https://cdn.115.com/evil.mkv",
		PickCode:     "pc_bad",
	}); err == nil {
		t.Fatalf("cloud_path 写入 HTTP URL 应被强制拒绝")
	}

	// 2. 首次原子写入
	res1, err := writer.WriteAtomic(context.Background(), WriteInput{
		MediaRelPath:  rel,
		StorageSlug:   "u115",
		PickCode:      "pc_dune",
		FileSize:      20000000000,
		CloudUploaded: true,
	})
	if err != nil || res1.Unchanged {
		t.Fatalf("首次写入失败: err=%v res=%+v", err, res1)
	}

	// 将 mtime 设为 1 小时前，再重复写入相同内容应保持 mtime 不变
	past := time.Now().Add(-1 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(res1.StrmPath, past, past); err != nil {
		t.Fatal(err)
	}
	res2, err := writer.WriteAtomic(context.Background(), WriteInput{
		MediaRelPath:  rel,
		StorageSlug:   "u115",
		PickCode:      "pc_dune",
		FileSize:      20000000000,
		CloudUploaded: true,
	})
	if err != nil || !res2.Unchanged {
		t.Fatalf("相同内容再次写入应跳过改盘并标记 Unchanged，实际 err=%v res=%+v", err, res2)
	}
	fi, _ := os.Stat(res1.StrmPath)
	if !fi.ModTime().Equal(past) {
		t.Fatalf("内容未变但 mtime 被修改: got=%v want=%v", fi.ModTime(), past)
	}

	// 3. 保护同级伴生文件（.ass / .srt / .nfo / -mediainfo.json）
	dir := filepath.Dir(res1.StrmPath)
	for _, name := range []string{"Dune.zh.ass", "Dune.srt", "Dune.nfo", "Dune-mediainfo.json"} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := writer.SafeDeleteStrm(context.Background(), p); err == nil {
			t.Fatalf("SafeDeleteStrm 严禁删除伴生文件: %s", name)
		}
	}
	if err := writer.SafeDeleteStrm(context.Background(), res1.StrmPath); err != nil {
		t.Fatalf("删除 .strm 文件应成功: %v", err)
	}
}

func TestMediaInfoZstdUnder400BAndCloudBackfill(t *testing.T) {
	// 1. 验证典型电影多轨道（4K DoVi P8 + TrueHD Atmos + 国语 EAC3 + 简繁特效 ASS）经 zstd 压缩后 <400B
	streams := []domain.MediaStream{
		{Index: 0, Type: "Video", Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, VideoRange: "DoVi", VideoRangeType: "DoVi", DVProfile: 8, IsDefault: true},
		{Index: 1, Type: "Audio", Codec: "truehd", Language: "eng", Channels: 8, ChannelLayout: "7.1", SampleRate: 48000, IsDefault: true},
		{Index: 2, Type: "Audio", Codec: "eac3", Language: "chi", Channels: 6, ChannelLayout: "5.1", SampleRate: 48000},
		{Index: 3, Type: "Subtitle", Codec: "ass", Language: "chi", Title: "简中特效", IsDefault: true},
		{Index: 4, Type: "Subtitle", Codec: "srt", Language: "eng", Title: "English"},
	}
	zst, err := CompressMediaStreams(streams)
	if err != nil {
		t.Fatal(err)
	}
	if len(zst) >= 400 {
		t.Fatalf("zstd 压缩体积应 <400B，实际 %dB", len(zst))
	}
	decoded, err := DecompressMediaStreams(zst)
	if err != nil || len(decoded) != len(streams) || decoded[0].DVProfile != 8 || decoded[3].Title != "简中特效" {
		t.Fatalf("zstd 解压还原不一致: err=%v decoded=%+v", err, decoded)
	}

	// 2. 验证本地中文非 ASCII 路径探测（MKV EBML 魔数）+ 持久化 + -mediainfo.json 导出
	tmpDir := t.TempDir()
	cnVideo := filepath.Join(tmpDir, "沙丘2 (2024).mkv")
	if err := os.WriteFile(cnVideo, append([]byte{0x1A, 0x45, 0xDF, 0xA3}, make([]byte, 128)...), 0o644); err != nil {
		t.Fatal(err)
	}
	store := NewMemoryStore()
	prober := NewMediaInfoProber(store, nil)
	prober.MediaInfoBin = "" // 验证毫秒级纯 Go 容器头降级
	prober.FFprobeBin = ""
	prober.ExportSidecarJSON = true

	rec := &domain.StrmRecord{
		StorageSlug:  "u115",
		PickCode:     "pc_cn",
		MediaRelPath: "电影/外语电影/沙丘2 (2024).mkv",
		CloudPath:    "/media/电影/外语电影/沙丘2 (2024).mkv",
		FileSize:     132,
	}
	start := time.Now()
	info, zstBytes, err := prober.ProbeLocalAndPersist(context.Background(), cnVideo, rec, filepath.Join(tmpDir, "沙丘2 (2024).strm"))
	elapsed := time.Since(start)
	if err != nil || info.Container != "mkv" || len(zstBytes) == 0 {
		t.Fatalf("本地探测失败: err=%v info=%+v", err, info)
	}
	if elapsed > 50*time.Millisecond {
		t.Fatalf("本地快速探测耗时过长: %v", elapsed)
	}
	if _, err := os.Stat(filepath.Join(tmpDir, "沙丘2 (2024)-mediainfo.json")); err != nil {
		t.Fatalf("未生成伴生 -mediainfo.json: %v", err)
	}

	// 3. 验证 P2 云端开头字节限速探测
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Range"), "bytes=0-") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'm', 'p', '4', '2', 'a', 'v', 'c', '1'})
	}))
	defer cdnSrv.Close()

	prober.CloudResolver = &mockCloudResolver{
		fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			if req.Priority != domain.QoSP2Backfill {
				t.Errorf("云端补全必须使用 P2 优先级，实际 %d", req.Priority)
			}
			return &domain.CloudDirectLink{URL: cdnSrv.URL, FileSize: 9999}, nil
		},
	}
	cloudInfo, err := prober.BackfillCloudMediaInfo(context.Background(), &domain.StrmRecord{
		StorageSlug:  "u115",
		PickCode:     "pc_cloud",
		MediaRelPath: "电视剧/欧美剧/Show.mp4",
		CloudPath:    "/media/电视剧/欧美剧/Show.mp4",
		FileSize:     9999,
	})
	if err != nil || cloudInfo.Container != "mp4" || cloudInfo.ProbeStatus != "ready" {
		t.Fatalf("云端 P2 探测失败: err=%v info=%+v", err, cloudInfo)
	}
}

func TestTwelvePartitionAuditShareMountPlayHealthAndRedirectPlusAmp(t *testing.T) {
	tmpDir := t.TempDir()
	strmRoot := filepath.Join(tmpDir, "strm")
	proj := domain.PathProjector{CloudRoot: "/media", StrmRoot: strmRoot}
	store := NewMemoryStore()
	writer := NewWriter(WriterConfig{
		Projector:       proj,
		RedirectBaseURL: "http://127.0.0.1:3001/redirect",
		SigningSecret:   "sig_key",
		Store:           store,
	})

	// 1. ShareMount 直挂含 + 和 & 的特殊路径（Disney+ / HDR10+ / Fast & Furious）
	mounter := NewShareMounter(writer, store)
	mounted, err := mounter.MountFiles(context.Background(), "电影/外语电影", "u115", []ShareMountFile{
		{
			RemoteFileID:     "sf_1",
			RelPath:          "Disney+/Fast & Furious HDR10+ (2024).mkv",
			FileSize:         4096000,
			ShareCode:        "sw_share1",
			ShareReceiveCode: "a1b2",
		},
	})
	if err != nil || len(mounted) != 1 {
		t.Fatalf("ShareMount 直挂失败: err=%v mounted=%+v", err, mounted)
	}

	// 再写入一条自有 115 记录用于测试 12 子库审计和播放故障自愈
	relDead, _ := domain.NewMediaRelPath("电视剧/动漫番剧/DeadShow/S01E01.mkv")
	resDead, err := writer.WriteAtomic(context.Background(), WriteInput{
		MediaRelPath: relDead,
		StorageSlug:  "u115",
		PickCode:     "pc_old_dead",
		CloudUploaded: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 在死链同目录放一条伴生 .ass 字幕，审计清理后必须完好保留
	companionASS := filepath.Join(filepath.Dir(resDead.StrmPath), "S01E01.zh.ass")
	if err := os.WriteFile(companionASS, []byte("[Script Info]"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. StrmPlayHealth 连续 2 次失败触发自愈重刷 pick_code
	relHeal, _ := domain.NewMediaRelPath("电视剧/欧美剧/HealShow/S01E01.mkv")
	resHeal, err := writer.WriteAtomic(context.Background(), WriteInput{
		MediaRelPath:  relHeal,
		StorageSlug:   "u115",
		PickCode:      "pc_stale",
		CloudUploaded: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	health := NewPlayHealthMonitor(writer, store, func(_ context.Context, rec *domain.StrmRecord) (bool, string, error) {
		if rec.PickCode == "pc_stale" {
			return true, "pc_fresh_healed", nil
		}
		return false, "", nil
	}, 2)
	r1, _ := health.ReportOutcome(context.Background(), resHeal.StrmPath, false)
	if r1.Action != "skipped" {
		t.Fatalf("第 1 次失败未达阈值应跳过，实际 %s", r1.Action)
	}
	r2, err := health.ReportOutcome(context.Background(), resHeal.StrmPath, false)
	if err != nil || r2.Action != "refreshed_pickcode" || r2.NewPickCode != "pc_fresh_healed" {
		t.Fatalf("第 2 次失败应自动重刷 pick_code，实际 err=%v res=%+v", err, r2)
	}
	updatedRec, _ := store.GetStrmByPath(context.Background(), resHeal.StrmPath)
	if updatedRec.PickCode != "pc_fresh_healed" {
		t.Fatalf("数据库记录未更新为新 pick_code: %+v", updatedRec)
	}

	// 3. 12 子库分区死链审计
	auditor := NewAuditor(writer, store, proj, nil, func(_ context.Context, rec *domain.StrmRecord) (bool, string, error) {
		return rec.PickCode != "pc_old_dead", rec.PickCode, nil
	})
	report, err := auditor.Run(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Partitions) != 12 {
		t.Fatalf("期望 12 个子库分区，实际 %d", len(report.Partitions))
	}
	if report.TotalDead != 1 || report.TotalClean != 1 {
		t.Fatalf("期望检出并清理 1 条死链，实际 dead=%d clean=%d", report.TotalDead, report.TotalClean)
	}
	if _, err := os.Stat(companionASS); err != nil {
		t.Fatalf("审计清理不得误删伴生 .ass 字幕: %v", err)
	}

	// 4. 通用 /redirect 302 测试未编码 '+' 与 '&'（Disney+ / HDR10+ / Fast & Furious）双候选无损解码
	var capturedReq domain.CloudLinkRequest
	redir := NewRedirectHandler(&mockCloudResolver{
		fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			capturedReq = req
			return &domain.CloudDirectLink{URL: "https://cdn.115.test/stream_ok"}, nil
		},
	}, store, health, "sig_key")

	relSpecial := "电影/外语电影/Disney+/Fast & Furious HDR10+ (2024).mkv"
	sig := SignRedirectParams("sig_key", "u115", "", "sw_share1", "sf_1", relSpecial)
	// 故意保留未编码 '+' 和路径中间的 '&'（空格按 HTTP 请求行编码为 %20），模拟各种播放器/Emby 原始请求
	rawReqURL := "/redirect?storage=u115&share_code=sw_share1&receive_code=a1b2&file_id=sf_1&path=" + strings.ReplaceAll(relSpecial, " ", "%20") + "&sig=" + sig
	req := httptest.NewRequest(http.MethodGet, rawReqURL, nil)
	req.Header.Set("User-Agent", "Infuse/7.8")
	recW := httptest.NewRecorder()
	redir.ServeHTTP(recW, req)

	if recW.Code != http.StatusFound {
		t.Fatalf("期望 302 Found，实际 %d body=%s", recW.Code, recW.Body.String())
	}
	if recW.Header().Get("Location") != "https://cdn.115.test/stream_ok" {
		t.Fatalf("302 Location 错误: %s", recW.Header().Get("Location"))
	}
	if capturedReq.ShareCode != "sw_share1" || capturedReq.RemoteFileID != "sf_1" || capturedReq.UserAgent != "Infuse/7.8" {
		t.Fatalf("转发给 CloudLinkResolver 参数不完整: %+v", capturedReq)
	}
	if !strings.Contains(capturedReq.CloudPath, "Fast & Furious HDR10+") {
		t.Fatalf("未无损保留 + 与 & 路径字符: %s", capturedReq.CloudPath)
	}

	// 5. 自有 115 网盘文件（ShareCode 为空，RemoteFileID 非空）BuildRedirectURL 路径前置参数 + 尾部 RFC 3986 编码文件名与 RedirectHandler 签名对称性验证
	relOwn, _ := domain.NewMediaRelPath("电影/外语电影/Signal (2016)/Signal (2016) - [1080p].mkv")
	ownURL := writer.BuildRedirectURL(WriteInput{
		MediaRelPath:  relOwn,
		StorageSlug:   "u115",
		PickCode:      "evbc3q74lgoiqzsc9",
		RemoteFileID:  "3581436199107036570",
		CloudPath:     "/media/Test/strm_e2e/Signal (2016).mkv",
		CloudUploaded: true,
	})
	if strings.Contains(ownURL, "?") || strings.Contains(ownURL, " ") || strings.Contains(ownURL, "storage=u115") {
		t.Fatalf("自有 115 默认 URL 应无 query 尾巴且不含裸空格，实际=%s", ownURL)
	}
	wantOwnSuffix := "/" + escapeStrmPathSegment("Signal (2016) - [1080p].mkv")
	if !strings.Contains(ownURL, "/redirect/p/evbc3q74lgoiqzsc9/") || !strings.HasSuffix(ownURL, wantOwnSuffix) {
		t.Fatalf("默认 URL 应将 pick_code/sig 置于前导路径段且以 RFC 3986 编码文件名收尾: got=%s wantSuffix=%s", ownURL, wantOwnSuffix)
	}
	uOwn, err := url.Parse(ownURL)
	if err != nil {
		t.Fatalf("解析自有网盘 URL 失败: %v", err)
	}
	if !strings.HasSuffix(uOwn.Path, "/Signal (2016) - [1080p].mkv") {
		t.Fatalf("URL 解码后应还原完整文件名，实际 path=%s", uOwn.Path)
	}
	ownRec := httptest.NewRecorder()
	redir.ServeHTTP(ownRec, httptest.NewRequest(http.MethodGet, ownURL, nil))
	if ownRec.Code != http.StatusFound {
		t.Fatalf("自有网盘 .strm URL 重定向签名校验必须返回 302，实际=%d body=%s url=%s", ownRec.Code, ownRec.Body.String(), ownURL)
	}

	// 6. 中文片名 RFC 3986 编码验证（路径最末尾按 RFC 3986 百分号编码，解码还原完整中文/空格/[] 括号，严格 URL 解析器直接可用）
	relCN, _ := domain.NewMediaRelPath("Anime/日番/桃源暗鬼 (2025)/Season 02/桃源暗鬼 - S02E11 - [1080p].mkv")
	cnURL := writer.BuildRedirectURL(WriteInput{
		MediaRelPath:  relCN,
		StorageSlug:   "u115",
		PickCode:      "aymzw87jr9udehjpl",
		CloudUploaded: true,
	})
	wantCNSuffix := "/" + escapeStrmPathSegment("桃源暗鬼 - S02E11 - [1080p].mkv")
	if !strings.Contains(cnURL, "/redirect/p/aymzw87jr9udehjpl/") || !strings.HasSuffix(cnURL, wantCNSuffix) {
		t.Fatalf("中文片名应以 RFC 3986 编码置于路径最末尾，实际=%s wantSuffix=%s", cnURL, wantCNSuffix)
	}
	uCN, err := url.Parse(cnURL)
	if err != nil {
		t.Fatalf("中文精简 URL 解析失败: %v", err)
	}
	if !strings.HasSuffix(uCN.Path, "/桃源暗鬼 - S02E11 - [1080p].mkv") {
		t.Fatalf("中文 URL 解码后应还原完整文件名，实际 path=%s", uCN.Path)
	}
	cnRec := httptest.NewRecorder()
	redir.ServeHTTP(cnRec, httptest.NewRequest(http.MethodGet, cnURL, nil))
	if cnRec.Code != http.StatusFound {
		t.Fatalf("中文精简 .strm URL 重定向校验必须返回 302，实际=%d body=%s", cnRec.Code, cnRec.Body.String())
	}

	// 7. 向下兼容验证：旧版 query 格式 ?pick_code=...&sig=... 依然可正常 302 播放
	legacySig := SignRedirectParams("sig_key", "u115", "evbc3q74lgoiqzsc9", "", "", "")
	legacyRec := httptest.NewRecorder()
	redir.ServeHTTP(legacyRec, httptest.NewRequest(http.MethodGet, "/redirect/Signal%20(2016).mkv?pick_code=evbc3q74lgoiqzsc9&sig="+legacySig, nil))
	if legacyRec.Code != http.StatusFound {
		t.Fatalf("旧版 query 格式 STRM 链接必须 100%% 向下兼容返回 302，实际=%d", legacyRec.Code)
	}
}

func TestWriterCustomTemplateAndRewriteKeepMtime(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	proj := domain.PathProjector{
		LocalRoot: filepath.Join(tmpDir, "local"),
		CloudRoot: "/media",
		StrmRoot:  filepath.Join(tmpDir, "strm"),
	}
	store := NewMemoryStore()
	writer := NewWriter(WriterConfig{
		Projector:       proj,
		RedirectBaseURL: "http://192.168.2.110:4500/redirect",
		SigningSecret:   "custom-tpl-secret",
		Store:           store,
	})

	rel, _ := domain.NewMediaRelPath("Movies/Inception (2010)/Inception (2010) - [2160p].mkv")
	strmPath := proj.StrmPath(rel)
	// 1. 先按旧版冗余格式写入磁盘并设定一个明确的过去 mtime
	oldTime := time.Date(2025, 3, 15, 8, 30, 0, 0, time.UTC)
	oldURL := "http://192.168.2.110:4500/redirect/Inception%20(2010).mkv?path=Movies%2FInception&pick_code=pc999&storage=u115&sig=stale\n"
	if err := os.MkdirAll(filepath.Dir(strmPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(strmPath, []byte(oldURL), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(strmPath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	_ = store.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     strmPath,
		MediaRelPath: rel.String(),
		StorageSlug:  "u115",
		PickCode:     "pc999",
		CloudPath:    "/media/" + rel.String(),
	})

	// 2. 应用包含 {{redirect_base}} 的自定义模板并验证 sig 与 RedirectHandler 互通
	writer.UpdateConfig(proj, "http://192.168.2.110:4500/redirect", "{{redirect_base}}/p/{{pick_code}}/{{sig}}/{{filename}}")
	stats, err := writer.RewriteExistingKeepMtime(ctx)
	if err != nil {
		t.Fatalf("RewriteExistingKeepMtime 失败: %v", err)
	}
	if stats.Updated != 1 || stats.Failed != 0 {
		t.Fatalf("期望更新 1 条且无失败，实际=%+v", stats)
	}
	afterInfo, err := os.Stat(strmPath)
	if err != nil {
		t.Fatal(err)
	}
	if !afterInfo.ModTime().Equal(oldTime) {
		t.Fatalf("重写 STRM 必须严格保持原有 mtime（防 Emby 全库重扫），期望=%v 实际=%v", oldTime, afterInfo.ModTime())
	}
	gotRaw, err := os.ReadFile(strmPath)
	if err != nil {
		t.Fatal(err)
	}
	gotURL := strings.TrimSpace(string(gotRaw))
	wantRewriteSuffix := "/" + escapeStrmPathSegment("Inception (2010) - [2160p].mkv")
	if !strings.HasPrefix(gotURL, "http://192.168.2.110:4500/redirect/p/pc999/") || !strings.HasSuffix(gotURL, wantRewriteSuffix) {
		t.Fatalf("重写后 STRM URL 格式不符合预期: %s", gotURL)
	}

	redir := NewRedirectHandler(&mockCloudResolver{
		fn: func(context.Context, domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			return &domain.CloudDirectLink{URL: "https://cdn.example/inception.mkv"}, nil
		},
	}, store, nil, "custom-tpl-secret")
	parsed, _ := url.Parse(gotURL)
	rec := httptest.NewRecorder()
	redir.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, parsed.RequestURI(), nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("自定义模板重写后的 STRM URL 必须通过 302 签名校验，实际=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3. 再次执行幂等应计为 Unchanged
	stats2, err := writer.RewriteExistingKeepMtime(ctx)
	if err != nil || stats2.Updated != 0 || stats2.Unchanged != 1 {
		t.Fatalf("重复执行应幂等跳过，实际 err=%v stats=%+v", err, stats2)
	}
}

func TestExtractRedirectDeviceIDSupportsPlexHeaderAndQuery(t *testing.T) {
	// 1. Plex Header 透传
	req1 := httptest.NewRequest(http.MethodGet, "/redirect/p/pc123/test.mkv", nil)
	req1.Header.Set("X-Plex-Client-Identifier", "plex-atv-living-room")
	if got := extractRedirectDeviceID(req1); got != "plex-atv-living-room" {
		t.Fatalf("期望从 X-Plex-Client-Identifier Header 提取设备 ID，实际=%q", got)
	}

	// 2. Plex Query 透传
	req2 := httptest.NewRequest(http.MethodGet, "/redirect/p/pc123/test.mkv?X-Plex-Client-Identifier=plex-iphone-01", nil)
	if got := extractRedirectDeviceID(req2); got != "plex-iphone-01" {
		t.Fatalf("期望从 X-Plex-Client-Identifier Query 提取设备 ID，实际=%q", got)
	}

	// 3. Emby Header 兼容不受影响
	req3 := httptest.NewRequest(http.MethodGet, "/redirect/p/pc123/test.mkv", nil)
	req3.Header.Set("X-Emby-Device-Id", "emby-infuse-01")
	if got := extractRedirectDeviceID(req3); got != "emby-infuse-01" {
		t.Fatalf("期望兼容 X-Emby-Device-Id，实际=%q", got)
	}
}

func TestGeneratorSyncCleanSkipsOnListErrorAndSharedRoot(t *testing.T) {
	if !IsStagingCloudPath("/TempStream/mp-1234/demo.mkv", nil) {
		t.Fatalf("默认中转黑名单必须拦截 /TempStream")
	}

	tmpDir := t.TempDir()
	strmRoot := filepath.Join(tmpDir, "strm")
	store := NewMemoryStore()
	writer := NewWriter(WriterConfig{
		Projector:       domain.PathProjector{CloudRoot: "/media", StrmRoot: strmRoot},
		RedirectBaseURL: "http://127.0.0.1:4500/redirect",
		Store:           store,
	})

	// 预先放置健康文件与真实孤儿文件
	healthyA := filepath.Join(strmRoot, "A", "movieA.strm")
	healthyB := filepath.Join(strmRoot, "B", "movieB.strm")
	orphan := filepath.Join(strmRoot, "orphan.strm")
	for _, p := range []string{healthyA, healthyB, orphan} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("http://127.0.0.1:4500/redirect/p/old/x.mkv\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 1. 子目录列举失败时，sync_clean 必须跳过清理，绝不误删 healthyA/healthyB/orphan
	failGen := NewGenerator(writer, store, func(_ context.Context, _, cid, cloudPath string) ([]CloudEntry, error) {
		switch cloudPath {
		case "/media":
			return []CloudEntry{
				{FileID: "dA", Name: "A", Path: "/media/A", IsDir: true},
				{FileID: "dB", Name: "B", Path: "/media/B", IsDir: true},
			}, nil
		case "/media/A":
			return []CloudEntry{
				{FileID: "fA", Name: "movieA.mkv", Path: "/media/A/movieA.mkv", PickCode: "pcA", Size: 100},
			}, nil
		case "/media/B":
			return nil, errors.New("429 rate limited")
		default:
			return nil, nil
		}
	}, func(_ context.Context, _, _ string) (string, error) { return "cid_media", nil }, nil, nil)

	st1, _ := failGen.RunSync(context.Background(), GenerateRequest{
		Mode: GenerateModeSyncClean,
		Mappings: []SyncMapping{
			{ID: "m1", StorageSlug: "u115", CloudDir: "/media", StrmDir: strmRoot, Enabled: true},
		},
	})
	if st1.CleanedOrphans != 0 {
		t.Fatalf("列举失败时 sync_clean 必须跳过清理，实际 cleaned=%d", st1.CleanedOrphans)
	}
	if _, err := os.Stat(healthyB); err != nil {
		t.Fatalf("列举失败目录下健康 STRM 不得被误删: %v", err)
	}

	// 2. 多映射共用同一 strmRoot 且均成功时：汇总两边 generatedStrms，互不误删对方，仅清理真正孤儿
	okGen := NewGenerator(writer, store, func(_ context.Context, slug, _, cloudPath string) ([]CloudEntry, error) {
		switch cloudPath {
		case "/cloud115":
			return []CloudEntry{{FileID: "fA", Name: "movieA.mkv", Path: "/cloud115/movieA.mkv", PickCode: "pcA", Size: 100}}, nil
		case "/cloud139":
			return []CloudEntry{{FileID: "fB", Name: "movieB.mkv", Path: "/cloud139/movieB.mkv", Size: 200}}, nil
		default:
			return nil, nil
		}
	}, func(_ context.Context, _, p string) (string, error) { return p, nil }, nil, nil)

	st2, err := okGen.RunSync(context.Background(), GenerateRequest{
		Mode: GenerateModeSyncClean,
		Mappings: []SyncMapping{
			{ID: "m115", StorageSlug: "u115", CloudDir: "/cloud115", StrmDir: filepath.Join(strmRoot, "A"), Enabled: true},
			{ID: "m139", StorageSlug: "u139", CloudDir: "/cloud139", StrmDir: filepath.Join(strmRoot, "B"), Enabled: true},
		},
	})
	if err != nil {
		t.Fatalf("正常双映射 sync_clean 失败: %v", err)
	}
	if _, err := os.Stat(healthyA); err != nil {
		t.Fatalf("映射 A 的 STRM 不应被误删: %v", err)
	}
	if _, err := os.Stat(healthyB); err != nil {
		t.Fatalf("映射 B 的 STRM 不应被误删: %v", err)
	}
	// 同 strmRoot 共享场景：两条映射指向完全相同的 strmRoot
	if err := os.WriteFile(filepath.Join(strmRoot, "shared_orphan.strm"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st3, err := okGen.RunSync(context.Background(), GenerateRequest{
		Mode: GenerateModeSyncClean,
		Mappings: []SyncMapping{
			{ID: "s1", StorageSlug: "u115", CloudDir: "/cloud115", StrmDir: strmRoot, Enabled: true},
			{ID: "s2", StorageSlug: "u139", CloudDir: "/cloud139", StrmDir: strmRoot, Enabled: true},
		},
	})
	if err != nil {
		t.Fatalf("共享根双映射 sync_clean 失败: %v", err)
	}
	if st3.CleanedOrphans < 1 {
		t.Fatalf("共享根应清理真正孤儿，实际=%d (st2=%d)", st3.CleanedOrphans, st2.CleanedOrphans)
	}
	if _, err := os.Stat(filepath.Join(strmRoot, "movieA.strm")); err != nil {
		t.Fatalf("共享根下映射 1 的 movieA.strm 不应被映射 2 误删: %v", err)
	}
	if _, err := os.Stat(filepath.Join(strmRoot, "movieB.strm")); err != nil {
		t.Fatalf("共享根下映射 2 的 movieB.strm 不应被映射 1 误删: %v", err)
	}
}

func TestBug040_LightweightHeaderRejectsNonVideoAndFakeGPrefix(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	store := NewMemoryStore()
	prober := NewMediaInfoProber(store, nil)
	prober.MediaInfoBin = ""
	prober.FFprobeBin = ""

	// 1. 21 字节 ASCII 伪装的 .mkv 必须探测失败，不得兜底返回 mkv + hevc
	fakeMKV := filepath.Join(tmpDir, "fake_text.mkv")
	if err := os.WriteFile(fakeMKV, []byte("not-a-real-video-file"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec1 := &domain.StrmRecord{
		StorageSlug:  "u115",
		PickCode:     "pc_fake_1",
		MediaRelPath: "电影/伪装文本.mkv",
		CloudPath:    "/media/电影/伪装文本.mkv",
		FileSize:     21,
	}
	if info, _, err := prober.ProbeLocalAndPersist(ctx, fakeMKV, rec1, ""); err == nil || info != nil {
		t.Fatalf("非视频伪装 .mkv 应返回探测错误，实际 info=%+v err=%v", info, err)
	}

	// 2. 首字节恰好是 'G' (0x47) 的纯英文文本（如 "GET /index.html HTTP/1.1"）绝不能误判为 MPEG-TS 视频
	fakeTS := filepath.Join(tmpDir, "fake_http_get.mkv")
	if err := os.WriteFile(fakeTS, []byte("GET /index.html HTTP/1.1\r\nHost: example.com\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec2 := &domain.StrmRecord{
		StorageSlug:  "u115",
		PickCode:     "pc_fake_ts",
		MediaRelPath: "电影/G开头文本.mkv",
		CloudPath:    "/media/电影/G开头文本.mkv",
		FileSize:     45,
	}
	if info, _, err := prober.ProbeLocalAndPersist(ctx, fakeTS, rec2, ""); err == nil || info != nil {
		t.Fatalf("首字节 'G' 的纯文本不应被误判为 TS 视频，实际 info=%+v err=%v", info, err)
	}

	// 3. 云端回填探测非视频内容时，必须标记 ProbeStatus="failed"，绝不能标记为 "ready"
	fakeCDN := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("GET /corrupted_text_payload_not_ts"))
	}))
	defer fakeCDN.Close()
	prober.CloudResolver = &mockCloudResolver{
		fn: func(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			return &domain.CloudDirectLink{URL: fakeCDN.URL, FileSize: 34}, nil
		},
	}
	if _, err := prober.BackfillCloudMediaInfo(ctx, rec2); err == nil {
		t.Fatalf("云端回填伪装文件应返回错误")
	}
	stored, err := store.GetStrmMediaInfo(ctx, "u115", MediaKeyForRecord(rec2))
	if err != nil || stored == nil || stored.ProbeStatus != "failed" {
		t.Fatalf("探测失败后应持久化 ProbeStatus=failed，实际 stored=%+v err=%v", stored, err)
	}

	// 4. 真实双同步字节 MPEG-TS 头（0x47 ... offset 188 = 0x47）、AVI 头、FLV 头均能正确识别且不虚构 hevc
	tsBuf := make([]byte, 200)
	tsBuf[0] = 0x47
	tsBuf[1] = 0x40
	tsBuf[188] = 0x47
	tsFile := filepath.Join(tmpDir, "real.ts")
	if err := os.WriteFile(tsFile, tsBuf, 0o644); err != nil {
		t.Fatal(err)
	}
	tsInfo, err := probeLightweightHeader(tsFile, int64(len(tsBuf)))
	if err != nil || tsInfo.Container != "ts" || tsInfo.Streams[0].Codec == "hevc" {
		t.Fatalf("真实 MPEG-TS 魔数识别异常: info=%+v err=%v", tsInfo, err)
	}

	aviFile := filepath.Join(tmpDir, "real.avi")
	if err := os.WriteFile(aviFile, []byte("RIFF\x10\x00\x00\x00AVI LIST"), 0o644); err != nil {
		t.Fatal(err)
	}
	if aviInfo, err := probeLightweightHeader(aviFile, 16); err != nil || aviInfo.Container != "avi" {
		t.Fatalf("真实 AVI 魔数识别异常: info=%+v err=%v", aviInfo, err)
	}

	flvFile := filepath.Join(tmpDir, "real.flv")
	if err := os.WriteFile(flvFile, []byte{'F', 'L', 'V', 0x01, 0x05, 0x00, 0x00, 0x00, 0x09}, 0o644); err != nil {
		t.Fatal(err)
	}
	if flvInfo, err := probeLightweightHeader(flvFile, 9); err != nil || flvInfo.Container != "flv" {
		t.Fatalf("真实 FLV 魔数识别异常: info=%+v err=%v", flvInfo, err)
	}
}

func TestBug033AndBug010_WriterGeneratorPathGuardAndSafeDeleteBounds(t *testing.T) {
	ctx := context.Background()
	tmpRoot := t.TempDir()
	cfgDir := filepath.Join(tmpRoot, "config")
	defaultStrmRoot := filepath.Join(cfgDir, "strm")
	outsideDir := filepath.Join(cfgDir, "bt-strm-probe")
	if err := os.MkdirAll(defaultStrmRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}

	store := NewMemoryStore()
	writer := NewWriter(WriterConfig{
		Projector: domain.PathProjector{
			CloudRoot: "/media",
			StrmRoot:  defaultStrmRoot,
		},
		RedirectBaseURL: "http://127.0.0.1:3801/redirect",
		ProtectedDirs:   []string{cfgDir},
		ProtectedFiles:  []string{filepath.Join(cfgDir, "user.db")},
		Store:           store,
	})

	rel, err := domain.NewMediaRelPath("电影/测试片 (2025).mkv")
	if err != nil {
		t.Fatal(err)
	}

	// 1. 默认合法的 <ConfigDir>/strm 正常放行写入
	okRes, err := writer.WriteAtomic(ctx, WriteInput{
		MediaRelPath: rel,
		StorageSlug:  "u115",
		PickCode:     "pc_ok",
	})
	if err != nil || !strings.HasPrefix(okRes.StrmPath, defaultStrmRoot) {
		t.Fatalf("合法默认 StrmRoot 应允许写入，实际 res=%+v err=%v", okRes, err)
	}

	// 2. 尝试向 <ConfigDir>、<ConfigDir>/bt-strm-probe、/etc、相对路径或含 .. 路径写入必须拒绝
	badTargets := []string{
		filepath.Join(cfgDir, "evil.strm"),
		filepath.Join(outsideDir, "evil.strm"),
		"/etc/evil.strm",
		"relative/evil.strm",
		defaultStrmRoot + "/../evil.strm",
	}
	for _, bt := range badTargets {
		if _, err := writer.WriteAtomic(ctx, WriteInput{
			MediaRelPath:   rel,
			TargetStrmPath: bt,
			StorageSlug:    "u115",
			PickCode:       "pc_bad",
		}); err == nil {
			t.Fatalf("非法 TargetStrmPath %q 必须被拦截拒绝", bt)
		}
	}

	// 3. Generator 对非法 StrmDir（如 <ConfigDir> 或 <ConfigDir>/bt-strm-probe 或 /etc）必须拒绝扫描落盘
	gen := NewGenerator(writer, store, func(_ context.Context, _, _, _ string) ([]CloudEntry, error) {
		return []CloudEntry{{FileID: "f1", Name: "a.mkv", Path: "/media/a.mkv", PickCode: "pc1", Size: 100}}, nil
	}, func(_ context.Context, _, _ string) (string, error) { return "cid1", nil }, nil, nil)

	for _, badDir := range []string{cfgDir, outsideDir, "/etc/strm", "rel_strm", defaultStrmRoot + "/.."} {
		st, gerr := gen.RunSync(ctx, GenerateRequest{
			Mode: GenerateModeIncremental,
			Mappings: []SyncMapping{
				{ID: "bad", StorageSlug: "u115", CloudDir: "/media", StrmDir: badDir, Enabled: true},
			},
		})
		if gerr == nil && st.Errors == 0 {
			t.Fatalf("Generator 传入非法 StrmDir %q 应报错拦截", badDir)
		}
	}

	// 4. SafeDeleteStrm 越界拒绝，且 cleanupEmptyParentDirs 绝不越过 stopRoot 删除父目录
	outsideStrm := filepath.Join(outsideDir, "probe.strm")
	if err := os.WriteFile(outsideStrm, []byte("http://x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writer.SafeDeleteStrm(ctx, outsideStrm); err == nil {
		t.Fatalf("SafeDeleteStrm 必须拒绝删除 StrmRoot 之外的 .strm 文件")
	}
	if _, err := os.Stat(outsideStrm); err != nil {
		t.Fatalf("越界 .strm 文件不得被删除: %v", err)
	}

	// 删除 defaultStrmRoot 下唯一子目录中的 .strm 后，子目录被清理但 defaultStrmRoot 本身及其父目录 cfgDir 必须完好存在
	if err := writer.SafeDeleteStrm(ctx, okRes.StrmPath); err != nil {
		t.Fatalf("删除合法 StrmRoot 内的 .strm 应成功: %v", err)
	}
	if _, err := os.Stat(defaultStrmRoot); err != nil {
		t.Fatalf("stopRoot (%s) 本身绝不能被 cleanupEmptyParentDirs 删除: %v", defaultStrmRoot, err)
	}
}
