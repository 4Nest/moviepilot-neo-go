package strm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestGY06_AuditIgnoresSystemReservedEntriesFailClosed 验证 GY-06：
// 掉盘/重挂载空卷仅存在 lost+found、.DS_Store、.Trash-1000、@eaDir、System Volume Information、
// $RECYCLE.BIN、#recycle 等系统/NAS 保留项时，Auditor 必须判为空卷并触发 Fail-Closed，严禁误删 strm_record。
func TestGY06_AuditIgnoresSystemReservedEntriesFailClosed(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	strmRoot := filepath.Join(tmp, "strm_vol")

	for _, dirName := range []string{
		"lost+found",
		"@eaDir",
		"#recycle",
		".Trash-1000",
		"System Volume Information",
		"$RECYCLE.BIN",
	} {
		dirPath := filepath.Join(strmRoot, dirName)
		if err := os.MkdirAll(dirPath, 0o755); err != nil {
			t.Fatal(err)
		}
		// 即便保留目录内部存在碎片文件，也必须被 filepath.SkipDir 跳过，不得击穿 Fail-Closed
		if err := os.WriteFile(filepath.Join(dirPath, "orphan_fragment.tmp"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, fileName := range []string{".DS_Store", "Thumbs.db", "._AppleDouble"} {
		if err := os.WriteFile(filepath.Join(strmRoot, fileName), []byte("meta"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	store := NewMemoryStore()
	gyStrm := filepath.Join(strmRoot, "电影", "外语电影", "Dune (2024)", "Dune (2024).strm")
	if err := store.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     gyStrm,
		MediaRelPath: "电影/外语电影/Dune (2024)/Dune (2024).mkv",
		StorageSlug:  "guangya",
		RemoteFileID: "gy-fid-lostfound-1",
		CloudPath:    "/media/电影/外语电影/Dune (2024)/Dune (2024).mkv",
		Source:       "full_scan",
	}); err != nil {
		t.Fatal(err)
	}

	writer := NewWriter(WriterConfig{
		Projector:        domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"},
		RedirectBaseURL:  "http://127.0.0.1:3801/redirect",
		AllowedStrmRoots: []string{strmRoot},
		Store:            store,
	})
	auditor := NewAuditor(writer, store, domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"}, DefaultLibraryPartitions, nil)

	report, err := auditor.Run(ctx, false)
	if err != nil {
		t.Fatalf("auditor.Run failed: %v", err)
	}

	got, _ := store.GetStrmByPath(ctx, gyStrm)
	if got == nil {
		t.Fatalf("掉盘空卷仅含系统保留项时应触发 Fail-Closed 保护，不得误删 strm_record; report=%+v", report)
	}
	if report.TotalDead != 0 || report.TotalClean != 0 {
		t.Fatalf("期望 Fail-Closed 跳过反向清理(TotalDead=0, TotalClean=0)，实际 report=%+v", report)
	}
}

// TestGY07_AuditNestedSubrootIndependentFailClosed 验证 GY-07：
//  1. 嵌套子根（如 /strm/guangya 位于 /strm 下）独立掉盘变空时，必须按最长前缀独立触发 Fail-Closed，
//     绝不被健康父根误删光鸭 strm_record；
//  2. 同时不重复扫描健康子树中的同一 .strm 文件，且父根下真实已删的僵尸记录仍可正常清理。
func TestGY07_AuditNestedSubrootIndependentFailClosed(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	mainRoot := filepath.Join(tmp, "strm")
	guangyaSubRoot := filepath.Join(mainRoot, "guangya")
	healthySubRoot := filepath.Join(mainRoot, "u139")

	// 父根下存在健康的 u115 .strm；另一个嵌套子根 u139 也健康；光鸭嵌套子根独立掉盘为空目录（含 lost+found）
	u115Strm := filepath.Join(mainRoot, "电影", "华语电影", "Movie115", "Movie115.strm")
	u139Strm := filepath.Join(healthySubRoot, "电影", "动画电影", "Movie139", "Movie139.strm")
	if err := os.MkdirAll(filepath.Dir(u115Strm), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(u115Strm, []byte("http://127.0.0.1:3801/redirect/p/pc115/Movie115.mkv\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(u139Strm), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(u139Strm, []byte("http://127.0.0.1:3801/redirect/s/u139/f/fid139/Movie139.mkv\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(guangyaSubRoot, "lost+found"), 0o755); err != nil {
		t.Fatal(err)
	}

	store := NewMemoryStore()
	deadU115Strm := filepath.Join(mainRoot, "电影", "华语电影", "Gone115", "Gone115.strm")
	gyStrm := filepath.Join(guangyaSubRoot, "电影", "外语电影", "MovieGY", "MovieGY.strm")
	for _, rec := range []*domain.StrmRecord{
		{
			StrmPath:     u115Strm,
			MediaRelPath: "电影/华语电影/Movie115/Movie115.mkv",
			StorageSlug:  "u115",
			PickCode:     "pc115",
			RemoteFileID: "fid-115",
			CloudPath:    "/media/电影/华语电影/Movie115/Movie115.mkv",
			Source:       "full_scan",
		},
		{
			StrmPath:     deadU115Strm,
			MediaRelPath: "电影/华语电影/Gone115/Gone115.mkv",
			StorageSlug:  "u115",
			PickCode:     "pc-gone",
			RemoteFileID: "fid-gone",
			CloudPath:    "/media/电影/华语电影/Gone115/Gone115.mkv",
			Source:       "full_scan",
		},
		{
			StrmPath:     u139Strm,
			MediaRelPath: "电影/动画电影/Movie139/Movie139.mkv",
			StorageSlug:  "u139",
			RemoteFileID: "fid-139",
			CloudPath:    "/u139/电影/动画电影/Movie139/Movie139.mkv",
			Source:       "full_scan",
		},
		{
			StrmPath:     gyStrm,
			MediaRelPath: "电影/外语电影/MovieGY/MovieGY.mkv",
			StorageSlug:  "guangya",
			RemoteFileID: "fid-gy",
			CloudPath:    "/guangya/电影/外语电影/MovieGY/MovieGY.mkv",
			Source:       "full_scan",
		},
	} {
		if err := store.UpsertStrmRecord(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	writer := NewWriter(WriterConfig{
		Projector:        domain.PathProjector{StrmRoot: mainRoot, CloudRoot: "/media"},
		RedirectBaseURL:  "http://127.0.0.1:3801/redirect",
		AllowedStrmRoots: []string{mainRoot, guangyaSubRoot, healthySubRoot},
		Store:            store,
	})
	auditor := NewAuditor(writer, store, domain.PathProjector{StrmRoot: mainRoot, CloudRoot: "/media"}, DefaultLibraryPartitions, nil)
	auditor.UpdateConfig(domain.PathProjector{StrmRoot: mainRoot, CloudRoot: "/media"}, []string{guangyaSubRoot, healthySubRoot}, nil)

	report, err := auditor.Run(ctx, false)
	if err != nil {
		t.Fatalf("auditor.Run failed: %v", err)
	}

	// 磁盘共 2 个 .strm 文件（u115 + u139），严禁被父根与子根重复扫描统计
	if report.TotalStrm != 2 {
		t.Fatalf("嵌套子根不得重复统计 .strm，期望 TotalStrm=2，实际=%d (report=%+v)", report.TotalStrm, report)
	}
	// 掉盘子根下的光鸭记录必须完好保留
	gotGY, _ := store.GetStrmByPath(ctx, gyStrm)
	if gotGY == nil {
		t.Fatalf("掉盘嵌套子根 /strm/guangya 下的光鸭 strm_record 必须受 Fail-Closed 保护，不应被误删")
	}
	// 健康父根下磁盘确实消失的 u115 僵尸记录应正常清理，不影响健康卷审计
	gotGone, _ := store.GetStrmByPath(ctx, deadU115Strm)
	if gotGone != nil {
		t.Fatalf("健康父根下已消失的 u115 僵尸记录应正常清理，实际仍存在=%+v", gotGone)
	}
	if report.TotalClean != 1 || report.TotalDead != 1 {
		t.Fatalf("期望仅清理 1 条健康父根僵尸记录，实际 report=%+v", report)
	}
}

type gyBatch3RecordingResolver struct {
	mu     sync.Mutex
	calls  []domain.CloudLinkRequest
	bySlug map[string]string
}

func (r *gyBatch3RecordingResolver) ResolveDirectLink(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	r.mu.Lock()
	r.calls = append(r.calls, req)
	r.mu.Unlock()
	base := r.bySlug[req.StorageSlug]
	if base == "" {
		base = "https://cdn.unknown.example/dl"
	}
	target := req.RemoteFileID
	if target == "" {
		target = req.PickCode
	}
	return &domain.CloudDirectLink{URL: base + "/" + target}, nil
}

func (r *gyBatch3RecordingResolver) PrewarmDirectLink(ctx context.Context, req domain.CloudLinkRequest) error {
	_, err := r.ResolveDirectLink(ctx, req)
	return err
}

func (r *gyBatch3RecordingResolver) GuardState(_ context.Context, _ string) domain.CloudGuardState {
	return domain.CloudGuardState{}
}

func (r *gyBatch3RecordingResolver) lastCall() domain.CloudLinkRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.calls) == 0 {
		return domain.CloudLinkRequest{}
	}
	return r.calls[len(r.calls)-1]
}

// TestGY29_CustomTemplateNonU115CarriesStorageAndAlignedSig 验证 GY-29：
// 光鸭/移动云盘使用含 {{file_id}} 或 {{path}} 但不含 {{storage}}/{{pick_code}} 的自定义模板时，
// 必须自动补齐 storage=<slug> 并按规范 slug 计算 HMAC 签名，RedirectHandler 验签通过且精确路由到对应云盘。
func TestGY29_CustomTemplateNonU115CarriesStorageAndAlignedSig(t *testing.T) {
	ctx := context.Background()
	strmRoot := t.TempDir()
	proj := domain.PathProjector{CloudRoot: "/cloud", StrmRoot: strmRoot}
	store := NewMemoryStore()
	const secret = "gy29-secret"

	t.Run("file_id_template_routes_to_guangya", func(t *testing.T) {
		gyRec := &domain.StrmRecord{
			StrmPath:     filepath.Join(strmRoot, "GyMovie.strm"),
			MediaRelPath: "GyMovie.mkv",
			CloudPath:    "/gy-movies/GyMovie.mkv",
			StorageSlug:  "guangya",
			RemoteFileID: "gy_fid_777",
		}
		if err := store.UpsertStrmRecord(ctx, gyRec); err != nil {
			t.Fatal(err)
		}
		w := NewWriter(WriterConfig{
			Projector:       proj,
			RedirectBaseURL: "http://mp.test/redirect",
			URLTemplate:     "{{redirect_base}}/f/{{file_id}}/{{sig}}/{{filename}}",
			SigningSecret:   secret,
			Store:           store,
		})
		rawURL := w.BuildRedirectURL(WriteInput{
			MediaRelPath: domain.MediaRelPath(gyRec.MediaRelPath),
			StorageSlug:  "GuangYaPan", // 别名也应收敛为 guangya
			RemoteFileID: gyRec.RemoteFileID,
			CloudPath:    gyRec.CloudPath,
		})
		if !strings.Contains(rawURL, "storage=guangya") {
			t.Fatalf("自定义 file_id 模板应自动补齐 storage=guangya，实际 URL=%s", rawURL)
		}

		resolver := &gyBatch3RecordingResolver{bySlug: map[string]string{
			"u115":    "https://cdn.u115.example/dl",
			"guangya": "https://cdn.guangya.example/dl",
		}}
		h := NewRedirectHandler(resolver, store, nil, secret)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, rawURL, nil))

		last := resolver.lastCall()
		if rr.Code != http.StatusFound {
			t.Fatalf("期望 302 验签通过，实际 status=%d body=%s url=%s", rr.Code, rr.Body.String(), rawURL)
		}
		if last.StorageSlug != "guangya" || last.RemoteFileID != "gy_fid_777" {
			t.Fatalf("期望路由到 guangya(gy_fid_777)，实际 req=%+v", last)
		}
		if rr.Header().Get("Location") != "https://cdn.guangya.example/dl/gy_fid_777" {
			t.Fatalf("期望 302 到光鸭直链，实际 Location=%q", rr.Header().Get("Location"))
		}
	})

	t.Run("path_template_isolates_guangya_from_same_relpath_u115", func(t *testing.T) {
		sharedRel := "Movies/Shared/CrossFilm.mkv"
		if err := store.UpsertStrmRecord(ctx, &domain.StrmRecord{
			StrmPath:     filepath.Join(strmRoot, "u115_CrossFilm.strm"),
			MediaRelPath: sharedRel,
			CloudPath:    "/u115-movies/Shared/CrossFilm.mkv",
			StorageSlug:  "u115",
			RemoteFileID: "u115_fid_111",
			PickCode:     "pc_u115_cross",
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertStrmRecord(ctx, &domain.StrmRecord{
			StrmPath:     filepath.Join(strmRoot, "gy_CrossFilm.strm"),
			MediaRelPath: sharedRel,
			CloudPath:    "/gy-movies/Shared/CrossFilm.mkv",
			StorageSlug:  "guangya",
			RemoteFileID: "gy_fid_222",
		}); err != nil {
			t.Fatal(err)
		}
		w := NewWriter(WriterConfig{
			Projector:       proj,
			RedirectBaseURL: "http://mp.test/redirect",
			URLTemplate:     "{{redirect_base}}/{{filename}}?path={{path}}&sig={{sig}}",
			SigningSecret:   secret,
			Store:           store,
		})
		rawURL := w.BuildRedirectURL(WriteInput{
			MediaRelPath: domain.MediaRelPath(sharedRel),
			StorageSlug:  "guangya",
			RemoteFileID: "gy_fid_222",
			CloudPath:    "/gy-movies/Shared/CrossFilm.mkv",
		})
		if !strings.Contains(rawURL, "storage=guangya") {
			t.Fatalf("自定义 path 模板应自动补齐 storage=guangya，实际 URL=%s", rawURL)
		}

		resolver := &gyBatch3RecordingResolver{bySlug: map[string]string{
			"u115":    "https://cdn.u115.example/dl",
			"guangya": "https://cdn.guangya.example/dl",
		}}
		h := NewRedirectHandler(resolver, store, nil, secret)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, rawURL, nil))

		loc := rr.Header().Get("Location")
		last := resolver.lastCall()
		if rr.Code != http.StatusFound || last.StorageSlug != "guangya" || loc != "https://cdn.guangya.example/dl/gy_fid_222" {
			t.Fatalf("期望 302 命中光鸭记录而非 u115，实际 status=%d loc=%q req=%+v", rr.Code, loc, last)
		}
	})

	t.Run("explicit_slash_s_slug_does_not_duplicate_storage_param", func(t *testing.T) {
		w := NewWriter(WriterConfig{
			Projector:       proj,
			RedirectBaseURL: "http://mp.test/redirect",
			URLTemplate:     "{{redirect_base}}/s/{{storage}}/f/{{file_id}}/{{sig}}/{{filename}}",
			SigningSecret:   secret,
			Store:           store,
		})
		rawURL := w.BuildRedirectURL(WriteInput{
			MediaRelPath: domain.MediaRelPath("GyMovie.mkv"),
			StorageSlug:  "guangya",
			RemoteFileID: "gy_fid_777",
			CloudPath:    "/gy-movies/GyMovie.mkv",
		})
		if strings.Contains(rawURL, "storage=") {
			t.Fatalf("已携带 /s/guangya/ 路径段时不应重复追加 ?storage= 参数，实际 URL=%s", rawURL)
		}
	})
}

// TestGY31_WriterSymlinkAliasSharesLockAndPendingCommit 验证 GY-31：
// 符号链接别名路径与真实路径必须解析至同一规范键，共享 pendingCommit 保护与路径互斥锁，
// 并发审计调用 SafeDeleteOrphanStrm 绝不得经由真实路径误删刚通过别名路径写入的 .strm 文件。
func TestGY31_WriterSymlinkAliasSharesLockAndPendingCommit(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	realRoot := filepath.Join(tmp, "real_strm")
	linkRoot := filepath.Join(tmp, "link_strm")
	if err := os.MkdirAll(filepath.Join(realRoot, "Movies"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Fatalf("create symlink failed: %v", err)
	}

	store := NewMemoryStore()
	writer := NewWriter(WriterConfig{
		Projector:        domain.PathProjector{StrmRoot: realRoot, CloudRoot: "/media"},
		RedirectBaseURL:  "http://127.0.0.1:3801/redirect",
		AllowedStrmRoots: []string{realRoot, linkRoot},
		Store:            store,
	})

	aliasPath := filepath.Join(linkRoot, "Movies", "Dune.strm")
	realPath := filepath.Join(realRoot, "Movies", "Dune.strm")
	rel, err := domain.NewMediaRelPath("Movies/Dune.mkv")
	if err != nil {
		t.Fatal(err)
	}

	// 1. 验证别名与真实路径共享 pendingCommit 计数
	writer.MarkPendingCommit(aliasPath)
	if !writer.IsPendingCommit(realPath) {
		t.Fatalf("通过软链接别名 MarkPendingCommit 后，真实路径 IsPendingCommit 必须返回 true")
	}
	if _, err := writer.WriteAtomic(ctx, WriteInput{
		MediaRelPath:   rel,
		TargetStrmPath: aliasPath,
		StorageSlug:    "guangya",
		RemoteFileID:   "gy-fid-alias-1",
		CloudPath:      "/media/Movies/Dune.mkv",
		SkipDBWrite:    true,
	}); err != nil {
		t.Fatalf("WriteAtomic via symlink alias failed: %v", err)
	}

	deleted, err := writer.SafeDeleteOrphanStrm(ctx, realPath, nil)
	if err != nil {
		t.Fatalf("SafeDeleteOrphanStrm failed: %v", err)
	}
	if deleted {
		t.Fatalf("处于 pendingCommit 保护期的文件绝不得被真实路径 SafeDeleteOrphanStrm 删除")
	}
	if _, statErr := os.Stat(realPath); statErr != nil {
		t.Fatalf("物理 .strm 文件应完好保留，statErr=%v", statErr)
	}

	writer.UnmarkPendingCommit(realPath)
	if writer.IsPendingCommit(aliasPath) || writer.IsPendingCommit(realPath) {
		t.Fatalf("通过真实路径解除 pendingCommit 后，别名与真实路径均应清除待提交状态")
	}

	// 2. 验证 lockPath 在别名与真实路径之间严格互斥（-race 并发验证）
	unlockAlias := writer.lockPath(aliasPath)
	acquiredReal := make(chan struct{})
	go func() {
		unlockReal := writer.lockPath(realPath)
		close(acquiredReal)
		unlockReal()
	}()
	select {
	case <-acquiredReal:
		unlockAlias()
		t.Fatalf("持有别名路径锁期间，真实路径 lockPath 不应立即获得锁")
	default:
	}
	unlockAlias()
	<-acquiredReal
}

// TestGY59_RedirectHandlerNormalizesGuangyaAlias 验证 GY-59：
// RedirectHandler 收到光鸭别名（如 ?storage=guangyapan）时，必须归一化为 guangya 查库回填 CloudPath 并路由给解析器。
func TestGY59_RedirectHandlerNormalizesGuangyaAlias(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	if err := store.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     "/strm/Show/S01E01.strm",
		MediaRelPath: "Show/S01E01.mkv",
		StorageSlug:  "guangya",
		RemoteFileID: "gy-fid-alias-100",
		CloudPath:    "/GuangYaLib/Show/S01E01.mkv",
	}); err != nil {
		t.Fatal(err)
	}

	resolver := &gyBatch3RecordingResolver{bySlug: map[string]string{
		"guangya": "https://cdn.guangya.example/dl",
	}}
	h := NewRedirectHandler(resolver, store, nil, "")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/redirect?storage=guangyapan&file_id=gy-fid-alias-100", nil))

	last := resolver.lastCall()
	if rr.Code != http.StatusFound {
		t.Fatalf("期望 302，实际 status=%d body=%s", rr.Code, rr.Body.String())
	}
	if last.StorageSlug != "guangya" || last.CloudPath != "/GuangYaLib/Show/S01E01.mkv" {
		t.Fatalf("期望光鸭别名归一化并回填 CloudPath，实际 req=%+v", last)
	}
}
