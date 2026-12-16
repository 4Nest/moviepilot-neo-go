package cloud139

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestBug189_ValidateUploadURLRequiresHTTPSByDefault 验证 BUG-189：
// 默认（allowAny=false）下即使是可信移动云盘上传域也必须拒绝明文 HTTP，仅放行 HTTPS。
func TestBug189_ValidateUploadURLRequiresHTTPSByDefault(t *testing.T) {
	if err := ValidateUploadURL("http://eos.cmecloud.cn/upload", false); err == nil {
		t.Fatalf("BUG-189：allowAny=false 时必须拒绝明文 HTTP 分片上传地址")
	}
	if err := ValidateUploadURL("https://eos.cmecloud.cn/upload", false); err != nil {
		t.Fatalf("可信域名 HTTPS 分片上传地址应放行，实际 err=%v", err)
	}
	if err := ValidateUploadURL("https://evil.example.com/upload", false); err == nil {
		t.Fatalf("非可信域名即使 HTTPS 也应拒绝")
	}
	if err := ValidateUploadURL("http://127.0.0.1:18080/upload", true); err != nil {
		t.Fatalf("allowAny=true（测试开关）应放行本地 HTTP 测试地址，实际 err=%v", err)
	}
}

// TestBug190_EnsureReadySingleflightRespectsCredentialHotSwap 验证 BUG-190：
// 旧账号路由探测在途时热切换为无 APIHost 的新账号，新请求绝不复用旧 flight 结果返回未探测路由的新凭据。
func TestBug190_EnsureReadySingleflightRespectsCredentialHotSwap(t *testing.T) {
	futureMs := time.Now().Add(60 * 24 * time.Hour).UnixMilli()
	makeAuth := func(phone string) string {
		raw := "web:" + phone + ":tok|a|b|" + string(jsonNumber(futureMs))
		return base64.StdEncoding.EncodeToString([]byte(raw))
	}
	authOld := makeAuth("13800001111")
	authNew := makeAuth("13900002222")

	oldEntered := make(chan struct{})
	releaseOld := make(chan struct{})
	var routeHits atomic.Int32
	var newHostURL string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/route":
			n := routeHits.Add(1)
			authHdr := r.Header.Get("Authorization")
			if authHdr == "Basic "+authOld {
				if n == 1 {
					close(oldEntered)
				}
				<-releaseOld
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"data": map[string]any{
						"routePolicyList": []map[string]any{
							{"modName": "personal", "httpsUrl": newHostURL + "/old-api"},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"routePolicyList": []map[string]any{
						{"modName": "personal", "httpsUrl": newHostURL + "/new-api"},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	newHostURL = srv.URL

	cli := NewClient(Config{
		RoutePolicyURL:     srv.URL + "/route",
		AllowAnyHost:       true,
		MinRequestInterval: -1,
	})
	cli.SyncCredential(Credential{
		Authorization: authOld,
		Mode:          ModePersonalNew,
		APIHost:       "",
	})

	var wg sync.WaitGroup
	wg.Add(1)
	var oldCred Credential
	var oldErr error
	go func() {
		defer wg.Done()
		oldCred, oldErr = cli.ensureReady(context.Background())
	}()

	// 等待旧账号探测进入 singleflight 在途状态
	<-oldEntered

	// 热切换为新账号（无 APIHost）
	cli.SyncCredential(Credential{
		Authorization: authNew,
		Mode:          ModePersonalNew,
		APIHost:       "",
	})

	// 新账号请求立即 ensureReady：必须使用独立 generation key 完成路由探测，绝不阻塞复用旧 flight 并返回空 APIHost
	newCred, newErr := cli.ensureReady(context.Background())
	close(releaseOld)
	wg.Wait()

	if newErr != nil {
		t.Fatalf("新账号 ensureReady 失败: %v", newErr)
	}
	if newCred.APIHost != srv.URL+"/new-api" {
		t.Fatalf("BUG-190：新账号必须拿到已探测的 /new-api 路由，实际 APIHost=%q", newCred.APIHost)
	}
	if oldErr != nil {
		t.Fatalf("旧并发请求在热切换后重新探测失败: %v", oldErr)
	}
	if oldCred.APIHost == "" {
		t.Fatalf("热切换后返回的凭据不得缺少 APIHost: %+v", oldCred)
	}
	if routeHits.Load() < 2 {
		t.Fatalf("新旧账号应分别触发路由探测（>=2 次），实际=%d", routeHits.Load())
	}
}

func jsonNumber(v int64) []byte {
	b, _ := json.Marshal(v)
	return b
}
