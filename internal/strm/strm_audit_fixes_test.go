package strm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestSTRM01_CloudExistenceCheckerEx_SamePathOverwrite_AuditorAndPlayHealth 验证 STRM-01：
// 同路径覆写更换 RemoteFileID（及 PickCode）时，Auditor 与 PlayHealthMonitor 均更新新标识并原子重建 .strm，绝不当死链误删。
func TestSTRM01_CloudExistenceCheckerEx_SamePathOverwrite_AuditorAndPlayHealth(t *testing.T) {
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
		RedirectBaseURL: "http://127.0.0.1:3801/redirect",
		SigningSecret:   "s01_secret",
		Store:           store,
	})

	// 1. Auditor.SetExistenceCheckerEx 处理同路径覆写更换 RemoteFileID + PickCode
	rel1, _ := domain.NewMediaRelPath("电影/外语电影/Dune (2021)/Dune (2021).mkv")
	res1, err := writer.WriteAtomic(ctx, WriteInput{
		MediaRelPath:  rel1,
		StorageSlug:   "u115",
		RemoteFileID:  "fid_old_1",
		PickCode:      "pc_old_1",
		CloudPath:     "/media/电影/外语电影/Dune (2021)/Dune (2021).mkv",
		CloudUploaded: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	auditor := NewAuditor(writer, store, proj, nil, nil)
	auditor.SetExistenceCheckerEx(func(_ context.Context, rec *domain.StrmRecord) (CloudExistenceResult, error) {
		if rec.RemoteFileID == "fid_old_1" {
			return CloudExistenceResult{
				Exists:          true,
				NewRemoteFileID: "fid_new_overwrite_1",
				NewPickCode:     "pc_new_overwrite_1",
			}, nil
		}
		return CloudExistenceResult{Exists: true}, nil
	})

	report, err := auditor.Run(ctx, false)
	if err != nil {
		t.Fatalf("Auditor.Run 失败: %v", err)
	}
	if report.TotalDead != 0 || report.TotalClean != 0 || report.TotalHealed != 1 {
		t.Fatalf("同路径覆写应自愈而非误删死链: dead=%d clean=%d healed=%d", report.TotalDead, report.TotalClean, report.TotalHealed)
	}
	if _, err := os.Stat(res1.StrmPath); err != nil {
		t.Fatalf("同路径覆写后 .strm 文件必须保留: %v", err)
	}
	rawStrm, err := os.ReadFile(res1.StrmPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawStrm), "pc_new_overwrite_1") {
		t.Fatalf("重建后的 .strm 应包含新 pick_code，实际=%s", string(rawStrm))
	}
	recAfterAudit, _ := store.GetStrmByPath(ctx, res1.StrmPath)
	if recAfterAudit == nil || recAfterAudit.RemoteFileID != "fid_new_overwrite_1" || recAfterAudit.PickCode != "pc_new_overwrite_1" {
		t.Fatalf("DB 记录应更新为新 RemoteFileID 与 PickCode，实际=%+v", recAfterAudit)
	}

	// 2. PlayHealthMonitor.CheckerEx 处理 u139 等同路径覆写仅更换 RemoteFileID
	rel2, _ := domain.NewMediaRelPath("电影/华语电影/Test139/Test139.mkv")
	res2, err := writer.WriteAtomic(ctx, WriteInput{
		MediaRelPath:  rel2,
		StorageSlug:   "u139",
		RemoteFileID:  "u139_fid_old",
		CloudPath:     "/media/电影/华语电影/Test139/Test139.mkv",
		CloudUploaded: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	health := NewPlayHealthMonitor(writer, store, nil, 2)
	health.SetCheckerEx(func(_ context.Context, rec *domain.StrmRecord) (CloudExistenceResult, error) {
		return CloudExistenceResult{
			Exists:          true,
			NewRemoteFileID: "u139_fid_new",
		}, nil
	})
	healRes, err := health.Heal(ctx, res2.StrmPath)
	if err != nil {
		t.Fatalf("PlayHealthMonitor.Heal 失败: %v", err)
	}
	if healRes.Action != "refreshed_pickcode" || healRes.NewRemoteFileID != "u139_fid_new" {
		t.Fatalf("期望 refreshed_pickcode 且携带新 RemoteFileID，实际=%+v", healRes)
	}
	recAfterHeal, _ := store.GetStrmByPath(ctx, res2.StrmPath)
	if recAfterHeal == nil || recAfterHeal.RemoteFileID != "u139_fid_new" {
		t.Fatalf("Heal 后 DB 记录未更新 RemoteFileID: %+v", recAfterHeal)
	}
	rawStrm2, _ := os.ReadFile(res2.StrmPath)
	if !strings.Contains(string(rawStrm2), "/f/u139_fid_new/") {
		t.Fatalf("u139 重建后 .strm 应指向新 file_id，实际=%s", string(rawStrm2))
	}
}

// TestSTRM01_PlayHealthMonitor_HealResetsConsecutiveAndCooldown 验证 STRM-01：
// 无论 Heal 返回 healthy / dead_link / err / refreshed_pickcode，均清零 consecutive[strmPath] 且冷却窗内防风暴。
func TestSTRM01_PlayHealthMonitor_HealResetsConsecutiveAndCooldown(t *testing.T) {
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
		RedirectBaseURL: "http://127.0.0.1:3801/redirect",
		Store:           store,
	})
	rel, _ := domain.NewMediaRelPath("Movies/Cooldown/Cooldown.mkv")
	res, err := writer.WriteAtomic(ctx, WriteInput{
		MediaRelPath: rel,
		StorageSlug:  "u115",
		PickCode:     "pc_cd",
		CloudPath:    "/media/Movies/Cooldown/Cooldown.mkv",
	})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name       string
		checkerFn  CloudExistenceChecker
		wantAction string
		wantErr    bool
	}{
		{
			name: "healthy",
			checkerFn: func(_ context.Context, rec *domain.StrmRecord) (bool, string, error) {
				return true, rec.PickCode, nil
			},
			wantAction: "healthy",
		},
		{
			name: "dead_link",
			checkerFn: func(_ context.Context, _ *domain.StrmRecord) (bool, string, error) {
				return false, "", nil
			},
			wantAction: "dead_link",
		},
		{
			name: "error",
			checkerFn: func(_ context.Context, _ *domain.StrmRecord) (bool, string, error) {
				return false, "", errors.New("upstream timeout")
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			h := NewPlayHealthMonitor(writer, store, func(ctx context.Context, rec *domain.StrmRecord) (bool, string, error) {
				calls.Add(1)
				return tc.checkerFn(ctx, rec)
			}, 2)
			// 先关闭冷却，验证 consecutive 清零后必须再次累计满 threshold(2) 才会再次调用上游
			h.SetHealCooldown(0)

			r1, err := h.ReportOutcome(ctx, res.StrmPath, false)
			if err != nil || r1.Action != "skipped" || calls.Load() != 0 {
				t.Fatalf("第 1 次失败应 skipped，calls=%d res=%+v err=%v", calls.Load(), r1, err)
			}
			r2, err := h.ReportOutcome(ctx, res.StrmPath, false)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("期望返回错误，实际 nil")
				}
			} else if err != nil || r2.Action != tc.wantAction {
				t.Fatalf("期望 action=%s err=nil，实际 res=%+v err=%v", tc.wantAction, r2, err)
			}
			if calls.Load() != 1 {
				t.Fatalf("应恰好触发 1 次上游核验，实际=%d", calls.Load())
			}

			// 关键验证：Heal 后 consecutive 必须归零，因此下一次失败（第 3 次）应是 skipped 而不是立刻再次打上游
			r3, err := h.ReportOutcome(ctx, res.StrmPath, false)
			if err != nil || r3.Action != "skipped" || calls.Load() != 1 {
				t.Fatalf("Heal 后 consecutive 未清零，第 3 次失败错误地再次触发上游: calls=%d res=%+v err=%v", calls.Load(), r3, err)
			}

			// 开启冷却窗（10 分钟），验证再次满阈值也被冷却拦截防风暴
			h.SetHealCooldown(10 * time.Minute)
			r4, err := h.ReportOutcome(ctx, res.StrmPath, false)
			if err != nil || r4.Action != "skipped" || calls.Load() != 1 {
				t.Fatalf("冷却窗内不应重复触发上游核验: calls=%d res=%+v err=%v", calls.Load(), r4, err)
			}
		})
	}
}

// TestSTRM01_Redirect_StalePickCodeFallbackAndSyncHealRetry302 验证 STRM-01：
// 1. 客户端携带旧 pick_code 请求 /redirect 时，能按路径/唯一文件名兜底定位最新记录并切换新 pick_code 签发 302（杜绝旧 pick_code 死循环）；
// 2. 同名多文件时按文件名兜底 Fail-Closed 不误重定向；
// 3. ResolveDirectLink 失败达阈值时，单飞同步自愈并直接透明重试签发 302，而非先返回 502。
func TestSTRM01_Redirect_StalePickCodeFallbackAndSyncHealRetry302(t *testing.T) {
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
		RedirectBaseURL: "http://127.0.0.1:3801/redirect",
		SigningSecret:   "redir_secret",
		Store:           store,
	})

	// 场景 A：库中已刷新为 pc_latest，客户端仍持旧链接 /redirect/p/pc_stale/<sig>/UniqueMovie (2025).mkv
	relUnique, _ := domain.NewMediaRelPath("Movies/UniqueMovie (2025)/UniqueMovie (2025).mkv")
	_, err := writer.WriteAtomic(ctx, WriteInput{
		MediaRelPath:  relUnique,
		StorageSlug:   "u115",
		RemoteFileID:  "fid_unique_new",
		PickCode:      "pc_latest",
		CloudPath:     "/media/Movies/UniqueMovie (2025)/UniqueMovie (2025).mkv",
		CloudUploaded: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	var gotPickCode string
	redir := NewRedirectHandler(&mockCloudResolver{
		fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			gotPickCode = req.PickCode
			if req.PickCode != "pc_latest" {
				return nil, errors.New("stale pick_code rejected")
			}
			return &domain.CloudDirectLink{URL: "https://cdn.test/latest.mkv"}, nil
		},
	}, store, nil, "redir_secret")

	staleSig := SignRedirectParams("redir_secret", "u115", "pc_stale", "", "", "")
	staleURL := "/redirect/p/pc_stale/" + staleSig + "/UniqueMovie%20(2025).mkv"
	rr := httptest.NewRecorder()
	redir.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, staleURL, nil))
	if rr.Code != http.StatusFound || gotPickCode != "pc_latest" {
		t.Fatalf("旧 pick_code 应通过唯一文件名兜底切换为最新 pick_code 并返 302，实际 code=%d gotPickCode=%q body=%s", rr.Code, gotPickCode, rr.Body.String())
	}

	// 场景 B：同名多文件时，GetStrmByFilename 必须 Fail-Closed 返回 nil
	relDup1, _ := domain.NewMediaRelPath("Shows/ShowA/01.mkv")
	relDup2, _ := domain.NewMediaRelPath("Shows/ShowB/01.mkv")
	_, _ = writer.WriteAtomic(ctx, WriteInput{MediaRelPath: relDup1, StorageSlug: "u115", RemoteFileID: "f_a", PickCode: "pc_a", CloudPath: "/media/Shows/ShowA/01.mkv"})
	_, _ = writer.WriteAtomic(ctx, WriteInput{MediaRelPath: relDup2, StorageSlug: "u115", RemoteFileID: "f_b", PickCode: "pc_b", CloudPath: "/media/Shows/ShowB/01.mkv"})
	if dupRec, _ := store.GetStrmByFilename(ctx, "u115", "01.mkv"); dupRec != nil {
		t.Fatalf("同名多文件必须 Fail-Closed 返回 nil，实际=%+v", dupRec)
	}

	// 场景 C：ResolveDirectLink 失败达阈值 -> 单飞同步自愈并透明重试返回 302
	relHeal, _ := domain.NewMediaRelPath("Movies/SyncHeal/SyncHeal (2025).mkv")
	resHeal, err := writer.WriteAtomic(ctx, WriteInput{
		MediaRelPath:  relHeal,
		StorageSlug:   "u115",
		RemoteFileID:  "fid_sync_old",
		PickCode:      "pc_sync_old",
		CloudPath:     "/media/Movies/SyncHeal/SyncHeal (2025).mkv",
		CloudUploaded: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	var healCalls atomic.Int32
	health := NewPlayHealthMonitor(writer, store, nil, 2)
	health.SetCheckerEx(func(_ context.Context, rec *domain.StrmRecord) (CloudExistenceResult, error) {
		healCalls.Add(1)
		time.Sleep(30 * time.Millisecond) // 放大窗口验证单飞合流
		return CloudExistenceResult{
			Exists:          true,
			NewRemoteFileID: "fid_sync_new",
			NewPickCode:     "pc_sync_new",
		}, nil
	})
	defer health.Close(ctx)

	redirHeal := NewRedirectHandler(&mockCloudResolver{
		fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			if req.PickCode == "pc_sync_new" {
				return &domain.CloudDirectLink{URL: "https://cdn.test/healed_302.mkv"}, nil
			}
			return nil, errors.New("pick_code expired")
		},
	}, store, health, "redir_secret")

	targetURL := strings.TrimSpace(resHeal.Content)
	uHeal, _ := url.Parse(targetURL)

	// 第 1 次失败：未达阈值(2)，返 502
	rr1 := httptest.NewRecorder()
	redirHeal.ServeHTTP(rr1, httptest.NewRequest(http.MethodGet, uHeal.RequestURI(), nil))
	if rr1.Code != http.StatusBadGateway {
		t.Fatalf("第 1 次失败未达阈值应返回 502，实际=%d", rr1.Code)
	}
	if healCalls.Load() != 0 {
		t.Fatalf("未达阈值不应触发自愈，实际 calls=%d", healCalls.Load())
	}

	// 第 2 次并发 3 个请求同时到达阈值：单飞同步自愈仅打上游 1 次，且全部直接透明重试返回 302！
	var wg sync.WaitGroup
	codes := make([]int, 3)
	locs := make([]string, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			w := httptest.NewRecorder()
			redirHeal.ServeHTTP(w, httptest.NewRequest(http.MethodGet, uHeal.RequestURI(), nil))
			codes[idx] = w.Code
			locs[idx] = w.Header().Get("Location")
		}(i)
	}
	wg.Wait()

	if healCalls.Load() != 1 {
		t.Fatalf("并发达到阈值必须单飞合流仅调用 1 次自愈，实际=%d", healCalls.Load())
	}
	for i := 0; i < 3; i++ {
		if codes[i] != http.StatusFound || locs[i] != "https://cdn.test/healed_302.mkv" {
			t.Fatalf("同步自愈成功后第 %d 个请求应透明重试返回 302，实际 code=%d loc=%q", i, codes[i], locs[i])
		}
	}
}

// TestSTRM02_MediaInfoProber_TransientErrorsStayPendingWithBackoff 验证 STRM-02：
// 瞬时错误（HTTP 429/502/503、deadline exceeded、EOF、cloud guard/限流/未登录）保持 probe_status="pending" 并触发内存退避；
// 确定性错误（0 字节、HTTP 404/不存在、不支持的容器）写 probe_status="failed"。
func TestSTRM02_MediaInfoProber_TransientErrorsStayPendingWithBackoff(t *testing.T) {
	ctx := context.Background()
	transientCases := []struct {
		name string
		err  error
	}{
		{"http_429", errors.New("云端探测 HTTP 429")},
		{"http_502", errors.New("云端探测 HTTP 502")},
		{"http_503", errors.New("云端探测 HTTP 503")},
		{"deadline", context.DeadlineExceeded},
		{"eof", io.ErrUnexpectedEOF},
		{"cloud_guard", errors.New("u115 cloud guard 冷却中")},
		{"rate_limit", errors.New("接口触发限流，请稍后重试")},
		{"not_logged_in", errors.New("115 网盘未登录或 cookie 已失效")},
	}

	for _, tc := range transientCases {
		t.Run("transient_"+tc.name, func(t *testing.T) {
			var resolveCalls atomic.Int32
			store := NewMemoryStore()
			prober := &MediaInfoProber{
				Store: store,
				CloudResolver: &mockCloudResolver{fn: func(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
					resolveCalls.Add(1)
					return nil, tc.err
				}},
				HTTPClient:           &http.Client{Timeout: 5 * time.Second},
				TransientBackoffBase: 5 * time.Minute,
			}
			rec := &domain.StrmRecord{
				StorageSlug:  "u115",
				PickCode:     "pc_tr_" + tc.name,
				MediaRelPath: "Movies/Transient/" + tc.name + ".mkv",
			}
			if _, err := prober.BackfillCloudMediaInfo(ctx, rec); err == nil {
				t.Fatalf("期望返回错误")
			}
			mi, _ := store.GetStrmMediaInfo(ctx, "u115", MediaKeyForRecord(rec))
			if mi == nil || mi.ProbeStatus != "pending" || mi.LastError == "" {
				t.Fatalf("瞬时错误 %s 必须保持 pending 并记录 last_error，实际=%+v", tc.name, mi)
			}
			if !prober.IsInProbeBackoff(rec) {
				t.Fatalf("瞬时错误后应进入内存退避窗")
			}
			// 同轮再次调用应被内存退避直接拦截，绝不狂扫上游
			if _, err := prober.BackfillCloudMediaInfo(ctx, rec); !errors.Is(err, ErrMediaInfoProbeBackoff) {
				t.Fatalf("退避窗内再次调用应返回 ErrMediaInfoProbeBackoff，实际=%v", err)
			}
			if resolveCalls.Load() != 1 {
				t.Fatalf("退避窗内不应重复调用上游，实际 calls=%d", resolveCalls.Load())
			}
		})
	}

	permanentCases := []struct {
		name string
		err  error
	}{
		{"empty_file", errors.New("云端文件为空（0 字节，可能已损坏或被网盘屏蔽）")},
		{"http_404", errors.New("云端探测 HTTP 404")},
		{"not_found", errors.New("文件不存在")},
		{"bad_container", errors.New("未识别到有效的视频容器魔数头")},
	}
	for _, tc := range permanentCases {
		t.Run("permanent_"+tc.name, func(t *testing.T) {
			store := NewMemoryStore()
			prober := &MediaInfoProber{
				Store: store,
				CloudResolver: &mockCloudResolver{fn: func(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
					return nil, tc.err
				}},
				HTTPClient: &http.Client{Timeout: 5 * time.Second},
			}
			rec := &domain.StrmRecord{
				StorageSlug:  "u115",
				PickCode:     "pc_pm_" + tc.name,
				MediaRelPath: "Movies/Permanent/" + tc.name + ".mkv",
			}
			if _, err := prober.BackfillCloudMediaInfo(ctx, rec); err == nil {
				t.Fatalf("期望返回错误")
			}
			mi, _ := store.GetStrmMediaInfo(ctx, "u115", MediaKeyForRecord(rec))
			if mi == nil || mi.ProbeStatus != "failed" {
				t.Fatalf("确定性不可探测错误 %s 必须写入 failed，实际=%+v", tc.name, mi)
			}
			if prober.IsInProbeBackoff(rec) {
				t.Fatalf("确定性错误不应进入瞬时退避窗")
			}
		})
	}
}

// TestSTRM03_MoveOrRenameStrm_DoesNotStealLongerStemCompanions 验证 STRM-03：
// 移动短主干 Movie.strm 时，绝不抢夺同目录更长主干 Movie.DirectorCut.strm 或 Movie-1080p.mkv 的伴生文件。
func TestSTRM03_MoveOrRenameStrm_DoesNotStealLongerStemCompanions(t *testing.T) {
	ctx := context.Background()
	strmRoot := t.TempDir()
	proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"}
	w := NewWriter(WriterConfig{
		Projector:        proj,
		RedirectBaseURL:  "http://media.example/redirect",
		AllowedStrmRoots: []string{strmRoot},
		Store:            NewMemoryStore(),
	})

	oldRel, _ := domain.NewMediaRelPath("Movies/Set/Movie.mkv")
	oldRes, err := w.WriteAtomic(ctx, WriteInput{
		MediaRelPath: oldRel,
		PickCode:     "pc_short",
		CloudPath:    "/media/Movies/Set/Movie.mkv",
	})
	if err != nil {
		t.Fatal(err)
	}
	oldDir := filepath.Dir(oldRes.StrmPath)

	// 同目录更长主干的 .strm 与 .mkv 及其伴生文件
	mustWrite := func(name, body string) string {
		p := filepath.Join(oldDir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	mustWrite("Movie.DirectorCut.strm", "http://media.example/redirect/p/pc_dc/Movie.DirectorCut.mkv\n")
	mustWrite("Movie-1080p.mkv", "fake-video")
	shortSub := mustWrite("Movie.zh.ass", "short-sub")
	shortPoster := mustWrite("Movie-poster.jpg", "short-poster")
	dcSub := mustWrite("Movie.DirectorCut.zh.ass", "dc-sub")
	dcNFO := mustWrite("Movie.DirectorCut.nfo", "dc-nfo")
	v1080MI := mustWrite("Movie-1080p-mediainfo.json", `{"ok":true}`)

	newRel, _ := domain.NewMediaRelPath("Movies/Moved/MovieNew.mkv")
	newRes, err := w.MoveOrRenameStrm(ctx, oldRes.StrmPath, WriteInput{
		MediaRelPath: newRel,
		PickCode:     "pc_short",
		CloudPath:    "/media/Movies/Moved/MovieNew.mkv",
	}, true)
	if err != nil {
		t.Fatalf("MoveOrRenameStrm 失败: %v", err)
	}
	newDir := filepath.Dir(newRes.StrmPath)

	// 1. 属于短主干 Movie.strm 的伴生必须成功迁走
	if _, err := os.Stat(filepath.Join(newDir, "MovieNew.zh.ass")); err != nil {
		t.Fatalf("短主干字幕应迁移到新目录: %v", err)
	}
	if _, err := os.Stat(filepath.Join(newDir, "MovieNew-poster.jpg")); err != nil {
		t.Fatalf("短主干海报应迁移到新目录: %v", err)
	}
	if _, err := os.Stat(shortSub); !os.IsNotExist(err) {
		t.Fatalf("原短主干字幕应已移走")
	}
	if _, err := os.Stat(shortPoster); !os.IsNotExist(err) {
		t.Fatalf("原短主干海报应已移走")
	}

	// 2. 属于更长主干 Movie.DirectorCut.strm / Movie-1080p.mkv 的伴生绝不能被抢夺
	for _, keep := range []string{dcSub, dcNFO, v1080MI} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("更长主干的伴生文件 %s 不得被抢夺: %v", filepath.Base(keep), err)
		}
	}
	for _, unexpected := range []string{"MovieNew.DirectorCut.zh.ass", "MovieNew.DirectorCut.nfo", "MovieNew-1080p-mediainfo.json"} {
		if _, err := os.Stat(filepath.Join(newDir, unexpected)); !os.IsNotExist(err) {
			t.Fatalf("更长主干伴生不应出现在目标目录: %s", unexpected)
		}
	}
}

// TestSTRM05_FullCompatQueryPathSpaceSignatureAndRawFilenameSpecialChars 验证 STRM-05：
// 1. full_compat 模板 query {{path}} 空格编码为 %20（非 '+'）且与 RedirectHandler 签名完全对称（同时兼容客户端将空格编为 %20 或 '+'）；
// 2. {{raw_filename}} 遇到 # / ? / % 时安全转义，绝不截断后续 ?pick_code=...&sig=... 参数。
func TestSTRM05_FullCompatQueryPathSpaceSignatureAndRawFilenameSpecialChars(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	proj := domain.PathProjector{
		LocalRoot: filepath.Join(tmpDir, "local"),
		CloudRoot: "/media",
		StrmRoot:  filepath.Join(tmpDir, "strm"),
	}
	store := NewMemoryStore()
	const secret = "strm05_sig_secret"
	writer := NewWriter(WriterConfig{
		Projector:       proj,
		RedirectBaseURL: "http://127.0.0.1:3801/redirect",
		URLTemplate:     "{{redirect_base}}/{{raw_filename}}?storage={{storage}}&pick_code={{pick_code}}&path={{path}}&sig={{sig}}",
		SigningSecret:   secret,
		Store:           store,
	})

	rel, err := domain.NewMediaRelPath("Movies/Disney+ Fast & Furious (2024)/Movie #1 100% What? (2024).mkv")
	if err != nil {
		t.Fatal(err)
	}
	res, err := writer.WriteAtomic(ctx, WriteInput{
		MediaRelPath:  rel,
		StorageSlug:   "u115",
		RemoteFileID:  "fid_s05",
		PickCode:      "pc_s05",
		CloudPath:     "/media/" + rel.String(),
		CloudUploaded: true,
	})
	if err != nil {
		t.Fatalf("WriteAtomic 失败: %v", err)
	}
	gotURL := strings.TrimSpace(res.Content)

	u, err := url.Parse(gotURL)
	if err != nil {
		t.Fatalf("生成的 URL 无法解析: %v url=%s", err, gotURL)
	}
	if u.Fragment != "" {
		t.Fatalf("{{raw_filename}} 中的 # 不应截断生成 URL fragment: url=%s fragment=%q", gotURL, u.Fragment)
	}
	if !strings.Contains(u.RawQuery, "pick_code=pc_s05") || !strings.Contains(u.RawQuery, "sig=") {
		t.Fatalf("{{raw_filename}} 中的 ?/# 不应截断 query 参数: url=%s rawQuery=%q", gotURL, u.RawQuery)
	}
	if strings.Contains(u.RawQuery, "+") {
		t.Fatalf("query {{path}} 空格应编码为 %%20（'+' 编码为 %%2B），不应包含裸 '+': rawQuery=%q", u.RawQuery)
	}

	redir := NewRedirectHandler(&mockCloudResolver{
		fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			return &domain.CloudDirectLink{URL: "https://cdn.test/s05_ok.mkv"}, nil
		},
	}, store, nil, secret)

	// 1. 生成的原始 URL（%20 空格）直接请求 /redirect 必须 302 通过验签
	rr1 := httptest.NewRecorder()
	redir.ServeHTTP(rr1, httptest.NewRequest(http.MethodGet, u.RequestURI(), nil))
	if rr1.Code != http.StatusFound {
		t.Fatalf("原始 full_compat URL 验签应返回 302，实际=%d body=%s url=%s", rr1.Code, rr1.Body.String(), gotURL)
	}

	// 2. 模拟播放器/客户端把 query 中的 %20 空格替换为 '+' 发请求，也必须 302 通过验签
	plusQuery := strings.ReplaceAll(u.RawQuery, "%20", "+")
	plusReqURI := u.EscapedPath() + "?" + plusQuery
	rr2 := httptest.NewRecorder()
	redir.ServeHTTP(rr2, httptest.NewRequest(http.MethodGet, plusReqURI, nil))
	if rr2.Code != http.StatusFound {
		t.Fatalf("客户端用 '+' 表示空格的 query 也应验签返回 302，实际=%d body=%s uri=%s", rr2.Code, rr2.Body.String(), plusReqURI)
	}
}
