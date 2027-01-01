package mediaproxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type issue647StubResolver struct {
	fn func(ctx context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error)
}

func (s *issue647StubResolver) ResolveDirectLink(ctx context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	return s.fn(ctx, req)
}

func (s *issue647StubResolver) PrewarmDirectLink(ctx context.Context, req domain.CloudLinkRequest) error {
	_, err := s.fn(ctx, req)
	return err
}

func (s *issue647StubResolver) GuardState(context.Context, string) domain.CloudGuardState {
	return domain.CloudGuardState{}
}

func TestIssue647_NeoWarpStream_NotFound404VsTransient502(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	const secret = "warp-issue647-secret"
	var curErr error
	resolver := &issue647StubResolver{
		fn: func(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			return nil, curErr
		},
	}

	p, err := NewProxy(Config{
		Enabled:       true,
		ServerName:    "emby",
		ServerType:    "emby",
		UpstreamURL:   upstream.URL,
		SigningSecret: secret,
		CloudResolver: resolver,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	cases := []struct {
		name       string
		itemID     string
		pickCode   string
		err        error
		wantStatus int
	}{
		{
			name:     "115_dual_not_found_returns_404",
			itemID:   "64701",
			pickCode: "pc_warp_deleted",
			err: errors.New(
				"cloud115 /open/ufile/downurl 业务错误 code=430004 msg=文件（夹）不存在或已删除。 | " +
					"proapi: cookie proapi(web)未返回有效直链 [code=50015]: 文件不存在或已删除。; " +
					"webapi: cookie webapi(web)未返回有效直链 [code=70005]: 文件不存在或已删除",
			),
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "rate_limit_429_stays_502",
			itemID:     "64702",
			pickCode:   "pc_warp_429",
			err:        errors.New("cookie 通道(web)触发 429 限流"),
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "numeric_404_in_transient_error_stays_502",
			itemID:     "64703",
			pickCode:   "pc404warp",
			err:        errors.New("dial tcp 10.0.0.1:4040: i/o timeout"),
			wantStatus: http.StatusBadGateway,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			curErr = tc.err
			sig, err := SignNeoSig(secret, NeoSigPayload{
				ItemID:      tc.itemID,
				StorageSlug: "u115",
				PickCode:    tc.pickCode,
				ExpiresAt:   time.Now().Add(time.Hour).Unix(),
			})
			if err != nil {
				t.Fatal(err)
			}
			rr := httptest.NewRecorder()
			p.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/emby/Videos/"+tc.itemID+"/stream?neo_sig="+sig, nil))
			if rr.Code != tc.wantStatus {
				t.Fatalf("expected HTTP %d, got %d (body=%q)", tc.wantStatus, rr.Code, rr.Body.String())
			}
		})
	}
}
