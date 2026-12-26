package strm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type batch7DRecordingResolver struct {
	lastReq domain.CloudLinkRequest
}

func (r *batch7DRecordingResolver) ResolveDirectLink(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	r.lastReq = req
	return &domain.CloudDirectLink{URL: "https://cdn.example.com/" + req.StorageSlug + "/" + req.PickCode}, nil
}

func (r *batch7DRecordingResolver) PrewarmDirectLink(context.Context, domain.CloudLinkRequest) error {
	return nil
}

func (r *batch7DRecordingResolver) GuardState(context.Context, string) domain.CloudGuardState {
	return domain.CloudGuardState{}
}

// TestBatch7D_H10R3002_RedirectRelPathFallbackIsolatesStorage 验证 /redirect 路径兜底按 storage 严格隔离，
// 绝不把 u115 的 pick_code / remote_file_id 串装到 u139 合法签名请求上。
func TestBatch7D_H10R3002_RedirectRelPathFallbackIsolatesStorage(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "batch7d_redirect.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	relPath := "Movies/Dune (2024)/Dune.2024.1080p.mkv"

	// 场景 A：u139 与 u115 同 media_rel_path，u115 后插入（id 更大）；u139 携带已轮转旧 pick_code 应精准切到 u139 最新记录
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      "/strm139/Movies/Dune (2024)/Dune.2024.1080p.strm",
		MediaRelPath:  relPath,
		StorageSlug:   "u139",
		RemoteFileID:  "u139-fid-222",
		PickCode:      "u139-new-pick",
		CloudPath:     "/u139_media/Movies/Dune (2024)/Dune.2024.1080p.mkv",
		CloudUploaded: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      "/strm115/Movies/Dune (2024)/Dune.2024.1080p.strm",
		MediaRelPath:  relPath,
		StorageSlug:   "u115",
		RemoteFileID:  "u115-fid-999",
		PickCode:      "u115-pick-999",
		CloudPath:     "/u115_media/Movies/Dune (2024)/Dune.2024.1080p.mkv",
		CloudUploaded: true,
	}); err != nil {
		t.Fatal(err)
	}

	secret := "batch7d-redirect-secret"
	stalePick := "stale-u139-pick"
	sig := SignRedirectParams(secret, "u139", stalePick, "", "", relPath)
	reqURL := "/redirect/" + url.PathEscape(relPath) +
		"?storage=u139&pick_code=" + url.QueryEscape(stalePick) + "&sig=" + sig

	resolver := &batch7DRecordingResolver{}
	h := NewRedirectHandler(resolver, database, nil, secret)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, reqURL, nil))

	if rec.Code != http.StatusFound {
		t.Fatalf("期望 302，实际 status=%d body=%s", rec.Code, rec.Body.String())
	}
	if resolver.lastReq.StorageSlug != "u139" {
		t.Fatalf("期望 StorageSlug=u139，实际=%q", resolver.lastReq.StorageSlug)
	}
	if resolver.lastReq.PickCode != "u139-new-pick" || resolver.lastReq.RemoteFileID != "u139-fid-222" {
		t.Fatalf("u139 路径兜底必须命中 u139 自身记录，实际 pick=%q fileID=%q cloudPath=%q",
			resolver.lastReq.PickCode, resolver.lastReq.RemoteFileID, resolver.lastReq.CloudPath)
	}
	if resolver.lastReq.CloudPath != "/u139_media/Movies/Dune (2024)/Dune.2024.1080p.mkv" {
		t.Fatalf("期望 u139 CloudPath，实际=%q", resolver.lastReq.CloudPath)
	}

	// 场景 B：DB 中仅存在 u115 记录、不存在 u139 记录时，u139 请求绝不得借用 u115 的 pick_code / file_id
	only115Rel := "Movies/Interstellar (2014)/Interstellar.2014.mkv"
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      "/strm115/Movies/Interstellar (2014)/Interstellar.2014.strm",
		MediaRelPath:  only115Rel,
		StorageSlug:   "u115",
		RemoteFileID:  "u115-only-fid",
		PickCode:      "u115-only-pick",
		CloudPath:     "/u115_media/Movies/Interstellar (2014)/Interstellar.2014.mkv",
		CloudUploaded: true,
	}); err != nil {
		t.Fatal(err)
	}
	sigB := SignRedirectParams(secret, "u139", "u139-stale-only", "", "", only115Rel)
	reqURLB := "/redirect/" + url.PathEscape(only115Rel) +
		"?storage=u139&pick_code=u139-stale-only&sig=" + sigB
	resolverB := &batch7DRecordingResolver{}
	hB := NewRedirectHandler(resolverB, database, nil, secret)
	recB := httptest.NewRecorder()
	hB.ServeHTTP(recB, httptest.NewRequest(http.MethodGet, reqURLB, nil))

	if resolverB.lastReq.PickCode == "u115-only-pick" || resolverB.lastReq.RemoteFileID == "u115-only-fid" {
		t.Fatalf("u139 请求绝不得跨云拼装 u115 标识: %+v", resolverB.lastReq)
	}
}
