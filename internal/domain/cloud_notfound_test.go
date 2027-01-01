package domain

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"testing"
)

type stubStructuredNotFoundErr struct {
	notFound bool
	msg      string
}

func (e stubStructuredNotFoundErr) Error() string    { return e.msg }
func (e stubStructuredNotFoundErr) IsNotFound() bool { return e.notFound }

type stubTimeoutErr struct {
	msg string
}

func (e stubTimeoutErr) Error() string { return e.msg }
func (e stubTimeoutErr) Timeout() bool { return true }

type stubMultiErr struct {
	msg  string
	errs []error
}

func (e stubMultiErr) Error() string   { return e.msg }
func (e stubMultiErr) Unwrap() []error { return e.errs }

func TestIsCloudFileNotFound(t *testing.T) {
	notFoundCases := []struct {
		name string
		err  error
	}{
		{"os_err_not_exist", os.ErrNotExist},
		{"wrapped_os_err_not_exist", fmt.Errorf("resolve link: %w", os.ErrNotExist)},
		{"domain_sentinel", ErrCloudFileNotFound},
		{"structured_is_not_found", stubStructuredNotFoundErr{notFound: true, msg: "Google Drive API 错误 (HTTP 404, notFound): File not found"}},
		{"115_openapi_430004", errors.New("cloud115 /open/ufile/downurl 业务错误 code=430004 msg=文件（夹）不存在或已删除。")},
		{"115_openapi_430004_code_only", errors.New("cloud115 /open/ufile/downurl 业务错误 code=430004 msg=")},
		{"115_openapi_50003", errors.New("cloud115 /open/file/info 业务错误 code=50003 msg=")},
		{"115_openapi_990009", errors.New("cloud115 /open/ufile/downurl 业务错误 code=990009 msg=")},
		{"115_cookie_proapi_50015", errors.New("cookie proapi(web)未返回有效直链 [code=50015]: 文件不存在或已删除。")},
		{"115_cookie_webapi_70005", errors.New("cookie webapi(web)未返回有效直链 [code=70005]: 文件不存在或已删除")},
		{
			"115_dual_channel_all_not_found_text",
			errors.New("cloud115 /open/ufile/downurl 业务错误 code=430004 msg=文件（夹）不存在或已删除。 | proapi: cookie proapi(web)未返回有效直链 [code=50015]: 文件不存在或已删除。; webapi: cookie webapi(web)未返回有效直链 [code=70005]: 文件不存在或已删除"),
		},
		{
			"115_dual_channel_all_not_found_multi_unwrap",
			stubMultiErr{
				msg: "cloud115 /open/ufile/downurl 业务错误 code=430004 msg=文件（夹）不存在或已删除。 | proapi: cookie proapi(web)未返回有效直链 [code=50015]: 文件不存在或已删除。; webapi: cookie webapi(web)未返回有效直链 [code=70005]: 文件不存在或已删除",
				errs: []error{
					errors.New("cloud115 /open/ufile/downurl 业务错误 code=430004 msg=文件（夹）不存在或已删除。"),
					fmt.Errorf("proapi: %w; webapi: %w",
						errors.New("cookie proapi(web)未返回有效直链 [code=50015]: 文件不存在或已删除。"),
						errors.New("cookie webapi(web)未返回有效直链 [code=70005]: 文件不存在或已删除"),
					),
				},
			},
		},
		{"cloud139_http_404", errors.New("移动云盘资源不存在（HTTP 404）")},
		{"cloud139_biz_not_found", errors.New("移动云盘拒绝请求（40401）：文件不存在")},
		{"guangya_code_10004", errors.New("签发光鸭直链失败: code=10004 msg=file missing")},
		{"guangya_http_404", errors.New("光鸭 API /nd.bizuserres.s/v1/get_res_download_url 请求失败 (HTTP 404): not found")},
		{"gdrive_not_found", errors.New("Google Drive 目标文件或目录不存在")},
		{"generic_http_404", errors.New("upstream returned HTTP 404")},
		{"generic_404_not_found", errors.New("remote server: 404 Not Found")},
		{"generic_file_deleted", errors.New("object has been deleted on cloud storage")},
	}

	for _, tc := range notFoundCases {
		t.Run("not_found/"+tc.name, func(t *testing.T) {
			if !IsCloudFileNotFound(tc.err) {
				t.Fatalf("expected IsCloudFileNotFound=true for %q", tc.err)
			}
		})
	}

	nonNotFoundCases := []struct {
		name string
		err  error
	}{
		{"nil_err", nil},
		{"context_deadline", context.DeadlineExceeded},
		{"wrapped_context_deadline", fmt.Errorf("resolve failed: %w", context.DeadlineExceeded)},
		{"context_canceled", context.Canceled},
		{"io_eof", io.EOF},
		{"unexpected_eof", io.ErrUnexpectedEOF},
		{"net_timeout_with_not_found_filename", stubTimeoutErr{msg: "GET https://cdn.example/不存在的电影.mkv: i/o timeout"}},
		{"http_429_rate_limit", errors.New("cookie 通道(web)触发 429 限流")},
		{"cloudguard_cooling", errors.New("cloud115: CloudGuard 风控冷却中且无可用直链缓存")},
		{"risk_911", errors.New("cookie proapi(web)触发 115 风控 [code=911]: 账号异常")},
		{"http_502_bad_gateway", errors.New("cloud115 /open/ufile/downurl HTTP 502")},
		{"http_503_unavailable", errors.New("移动云盘服务暂时不可用（HTTP 503）")},
		{"auth_401", errors.New("cloud115: 未登录或缺少有效凭证")},
		{"auth_token_expired", errors.New("cloud115 /open/ufile/downurl 业务错误 code=40140125 msg=access_token 已过期")},
		{"cookie_auth_expired", errors.New("cookie proapi(web)认证失效 (code=99): 请重新登录")},
		{"channel_unavailable", errors.New("cloud115: 当前无可用认证通道")},
		{"pick_code_contains_404", errors.New("upstream connection reset for pick_code=abc404def")},
		{"pick_code_equals_430004", errors.New("upstream failed for pick_code=430004")},
		{"port_contains_404", errors.New("dial tcp 10.0.0.1:4040: connection refused")},
		{"trace_id_contains_404", errors.New("request trace_id=req-404912 failed")},
		{"url_contains_404_http_500", errors.New("GET https://cdn.example/video_404.mkv returned HTTP 500")},
		{"code_4300041_prefix_collision", errors.New("cloud115 业务错误 code=4300041 msg=unknown")},
		{"pick_code_expired_generic", errors.New("pick_code expired")},
		{"guangya_code_254", errors.New("签发光鸭直链失败: code=254 msg=non-vip limit")},
		{"guangya_code_40004_empty", errors.New("签发光鸭直链失败: code=40004 msg=")},
		{"cookie_50028_large_file", errors.New("cookie proapi(web)未返回有效直链 [code=50028]: 文件过大")},
		{"host_not_found_dns", errors.New("dial tcp: host not found")},
		{"session_not_found", errors.New("扫码会话不存在，请重新获取二维码")},
		{
			"mixed_dual_channel_text_notfound_and_429",
			errors.New("cloud115 /open/ufile/downurl 业务错误 code=430004 msg=文件（夹）不存在或已删除。 | cookie 通道(web)触发 429 限流"),
		},
		{
			"mixed_dual_channel_text_notfound_and_webapi_911",
			errors.New("cloud115 /open/ufile/downurl 业务错误 code=430004 msg=文件（夹）不存在或已删除。 | proapi: cookie proapi(web)未返回有效直链 [code=50015]: 文件不存在或已删除。; webapi: cookie webapi(web)未返回有效直链 [code=911]: 账号异常"),
		},
		{
			"mixed_dual_channel_multi_unwrap_notfound_and_timeout",
			fmt.Errorf("outer wrap: %w", stubMultiErr{
				msg: "cloud115 /open/ufile/downurl 业务错误 code=430004 msg=文件（夹）不存在或已删除。 | cookie webapi timeout",
				errs: []error{
					os.ErrNotExist,
					context.DeadlineExceeded,
				},
			}),
		},
		{
			"mixed_dual_channel_multi_unwrap_notfound_and_502",
			stubMultiErr{
				msg: "cloud115 /open/ufile/downurl 业务错误 code=430004 msg=文件（夹）不存在或已删除。 | cookie proapi(web) HTTP 502",
				errs: []error{
					errors.New("cloud115 /open/ufile/downurl 业务错误 code=430004 msg=文件（夹）不存在或已删除。"),
					errors.New("cookie proapi(web) HTTP 502"),
				},
			},
		},
	}

	for _, tc := range nonNotFoundCases {
		t.Run("non_not_found/"+tc.name, func(t *testing.T) {
			if IsCloudFileNotFound(tc.err) {
				t.Fatalf("expected IsCloudFileNotFound=false for %v", tc.err)
			}
		})
	}
}
