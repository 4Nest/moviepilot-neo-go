package strm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue647_RedirectStatusCodeSplit_NotFound404VsTransient502(t *testing.T) {
	const secret = "issue647-secret"

	cases := []struct {
		name       string
		storage    string
		pickCode   string
		fileID     string
		resolveErr error
		wantStatus int
	}{
		{
			name:       "115_openapi_430004_returns_404",
			storage:    "u115",
			pickCode:   "pc_deleted_430004",
			resolveErr: errors.New("cloud115 /open/ufile/downurl 业务错误 code=430004 msg=文件（夹）不存在或已删除。"),
			wantStatus: http.StatusNotFound,
		},
		{
			name:     "115_dual_channel_430004_50015_70005_returns_404",
			storage:  "u115",
			pickCode: "pc_deleted_dual",
			resolveErr: errors.New(
				"cloud115 /open/ufile/downurl 业务错误 code=430004 msg=文件（夹）不存在或已删除。 | " +
					"proapi: cookie proapi(web)未返回有效直链 [code=50015]: 文件不存在或已删除。; " +
					"webapi: cookie webapi(web)未返回有效直链 [code=70005]: 文件不存在或已删除",
			),
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "os_err_not_exist_returns_404",
			storage:    "u115",
			pickCode:   "pc_os_notexist",
			resolveErr: fmt.Errorf("lookup failed: %w", os.ErrNotExist),
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "cloud139_http_404_returns_404",
			storage:    "u139",
			fileID:     "fid_139_gone",
			resolveErr: errors.New("移动云盘资源不存在（HTTP 404）"),
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "guangya_code_10004_returns_404",
			storage:    "guangya",
			fileID:     "fid_gy_gone",
			resolveErr: errors.New("签发光鸭直链失败: code=10004 msg=文件不存在"),
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "gdrive_not_found_returns_404",
			storage:    "gdrive",
			fileID:     "fid_gd_gone",
			resolveErr: errors.New("Google Drive API 错误 (HTTP 404, notFound): File not found"),
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "rate_limit_429_stays_502",
			storage:    "u115",
			pickCode:   "pc_429",
			resolveErr: errors.New("cookie 通道(web)触发 429 限流"),
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "cloudguard_cooldown_stays_502",
			storage:    "u115",
			pickCode:   "pc_cooling",
			resolveErr: errors.New("cloud115: CloudGuard 风控冷却中且无可用直链缓存"),
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "context_deadline_exceeded_stays_502",
			storage:    "u115",
			pickCode:   "pc_timeout",
			resolveErr: fmt.Errorf("do request: %w", context.DeadlineExceeded),
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "upstream_5xx_stays_502",
			storage:    "u115",
			pickCode:   "pc_503",
			resolveErr: errors.New("cloud115 /open/ufile/downurl HTTP 503"),
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "auth_expired_stays_502",
			storage:    "u115",
			pickCode:   "pc_auth",
			resolveErr: errors.New("cloud115: 未登录或缺少有效凭证"),
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "numeric_404_in_pickcode_or_trace_stays_502",
			storage:    "u115",
			pickCode:   "pc404abc",
			resolveErr: errors.New("upstream transport failure for pick_code=pc404abc trace_id=t-40499"),
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "unexpected_eof_stays_502",
			storage:    "u115",
			pickCode:   "pc_eof",
			resolveErr: fmt.Errorf("read downurl body: %w", io.ErrUnexpectedEOF),
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "mixed_dual_channel_notfound_and_429_stays_502",
			storage:    "u115",
			pickCode:   "pc_mixed_429",
			resolveErr: errors.New("cloud115 /open/ufile/downurl 业务错误 code=430004 msg=文件（夹）不存在或已删除。 | cookie 通道(web)触发 429 限流"),
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "mixed_dual_channel_notfound_and_webapi_911_stays_502",
			storage:    "u115",
			pickCode:   "pc_mixed_911",
			resolveErr: errors.New("cloud115 /open/ufile/downurl 业务错误 code=430004 msg=文件（夹）不存在或已删除。 | proapi: cookie proapi(web)未返回有效直链 [code=50015]: 文件不存在或已删除。; webapi: cookie webapi(web)未返回有效直链 [code=911]: 账号异常"),
			wantStatus: http.StatusBadGateway,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewRedirectHandler(&mockCloudResolver{
				fn: func(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
					return nil, tc.resolveErr
				},
			}, nil, nil, secret)

			var reqPath string
			if tc.pickCode != "" {
				sig := SignRedirectParams(secret, tc.storage, tc.pickCode, "", "", "")
				reqPath = fmt.Sprintf("/redirect/p/%s/%s/Demo.mkv", tc.pickCode, sig)
			} else {
				sig := SignRedirectParams(secret, tc.storage, "", "", tc.fileID, "")
				reqPath = fmt.Sprintf("/redirect/s/%s/f/%s/%s/Demo.mkv", tc.storage, tc.fileID, sig)
			}

			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, reqPath, nil))
			if rr.Code != tc.wantStatus {
				t.Fatalf("expected HTTP %d, got %d (body=%q)", tc.wantStatus, rr.Code, strings.TrimSpace(rr.Body.String()))
			}
		})
	}
}

func TestIssue647_PathFallback_NotFoundReturns404AndNumeric404TransientDoesNotRetry(t *testing.T) {
	// 1. 纯路径所有候选都返回不存在 -> 依次回退全部候选后返回 404
	var calls atomic.Int32
	hNotFound := NewRedirectHandler(&mockCloudResolver{
		fn: func(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			calls.Add(1)
			return nil, errors.New("cloud115 /open/ufile/downurl 业务错误 code=430004 msg=文件（夹）不存在或已删除。")
		},
	}, nil, nil, "")
	rr1 := httptest.NewRecorder()
	hNotFound.ServeHTTP(rr1, httptest.NewRequest(http.MethodGet, "/redirect?path=Movies%2FMy+Missing.mkv", nil))
	if rr1.Code != http.StatusNotFound {
		t.Fatalf("all-candidate not-found should return 404, got %d", rr1.Code)
	}
	if calls.Load() != 3 {
		t.Fatalf("expected 3 fallback candidates tried (PathUnescape/QueryUnescape/raw), got %d", calls.Load())
	}

	// 2. 首候选返回含 404 数字的瞬时网络错误 -> 不误判为 not-found，不额外回退，直接返回 502
	calls.Store(0)
	hTransient := NewRedirectHandler(&mockCloudResolver{
		fn: func(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			calls.Add(1)
			return nil, errors.New("dial tcp 10.0.0.1:4040: connection reset by peer")
		},
	}, nil, nil, "")
	rr2 := httptest.NewRecorder()
	hTransient.ServeHTTP(rr2, httptest.NewRequest(http.MethodGet, "/redirect?path=Movies%2FMy+Movie.mkv", nil))
	if rr2.Code != http.StatusBadGateway {
		t.Fatalf("transient error with port 4040 must stay 502, got %d", rr2.Code)
	}
	if calls.Load() != 1 {
		t.Fatalf("transient error should not trigger not-found path fallback, got calls=%d", calls.Load())
	}
}

func TestIssue647_PlayHealthHeal_DeletedFileReturns404WhileHealedFileReturns302(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	proj := domain.PathProjector{LocalRoot: t.TempDir(), CloudRoot: "/media", StrmRoot: t.TempDir()}
	writer := NewWriter(WriterConfig{Projector: proj, Store: store})
	rel, err := domain.NewMediaRelPath("Movies/Demo (2025)/Demo.mkv")
	if err != nil {
		t.Fatal(err)
	}
	res, err := writer.WriteAtomic(ctx, WriteInput{
		MediaRelPath: rel,
		StorageSlug:  "u115",
		PickCode:     "pc_old_deleted",
		CloudPath:    "/media/Movies/Demo (2025)/Demo.mkv",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 场景 A：文件已在云端彻底删除，自愈检查返回 Exists=false -> /redirect 最终返回 404
	healthDeleted := NewPlayHealthMonitor(writer, store, nil, 1)
	healthDeleted.SetCheckerEx(func(_ context.Context, _ *domain.StrmRecord) (CloudExistenceResult, error) {
		return CloudExistenceResult{Exists: false}, nil
	})
	defer healthDeleted.Close(ctx)

	hDeleted := NewRedirectHandler(&mockCloudResolver{
		fn: func(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			return nil, errors.New("cloud115 /open/ufile/downurl 业务错误 code=430004 msg=文件（夹）不存在或已删除。")
		},
	}, store, healthDeleted, "")

	rrDel := httptest.NewRecorder()
	hDeleted.ServeHTTP(rrDel, httptest.NewRequest(http.MethodGet, "/redirect/p/pc_old_deleted/Demo.mkv", nil))
	if rrDel.Code != http.StatusNotFound {
		t.Fatalf("permanently deleted cloud file should return 404 after heal check, got %d", rrDel.Code)
	}

	// 场景 B：重新入库后模拟同路径换新 pick_code，自愈刷出新 pick_code 后透明重试返回 302
	_, err = writer.WriteAtomic(ctx, WriteInput{
		MediaRelPath: rel,
		StorageSlug:  "u115",
		PickCode:     "pc_stale_moved",
		CloudPath:    "/media/Movies/Demo (2025)/Demo.mkv",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = res
	healthHealed := NewPlayHealthMonitor(writer, store, nil, 1)
	healthHealed.SetCheckerEx(func(_ context.Context, _ *domain.StrmRecord) (CloudExistenceResult, error) {
		return CloudExistenceResult{Exists: true, NewPickCode: "pc_fresh_ok"}, nil
	})
	defer healthHealed.Close(ctx)

	hHealed := NewRedirectHandler(&mockCloudResolver{
		fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			if req.PickCode == "pc_fresh_ok" {
				return &domain.CloudDirectLink{URL: "https://cdn.example.test/healed.mkv", ExpiresAt: time.Now().Add(time.Hour)}, nil
			}
			return nil, errors.New("cloud115 /open/ufile/downurl 业务错误 code=430004 msg=文件（夹）不存在或已删除。")
		},
	}, store, healthHealed, "")

	rrHeal := httptest.NewRecorder()
	hHealed.ServeHTTP(rrHeal, httptest.NewRequest(http.MethodGet, "/redirect/p/pc_stale_moved/Demo.mkv", nil))
	if rrHeal.Code != http.StatusFound || rrHeal.Header().Get("Location") != "https://cdn.example.test/healed.mkv" {
		t.Fatalf("healed pick_code should transparently return 302, got code=%d loc=%q", rrHeal.Code, rrHeal.Header().Get("Location"))
	}
}
