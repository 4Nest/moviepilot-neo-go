package cloudgdrive

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestAuditRegression_AuthAndSAPool 回归覆盖 GD-01 / GD-06 / GD-07 / GD-16 / GD-17。
func TestAuditRegression_AuthAndSAPool(t *testing.T) {
	ctx := context.Background()

	// 1. GD-06：IdentityFingerprint 覆盖纯 AccessToken、ClientSecret、UserEmail 与 SA PrivateKey 材料哈希
	fpBase := (Credential{AuthMode: AuthModeOAuth2, AccessToken: "at-1"}).IdentityFingerprint()
	fpAT2 := (Credential{AuthMode: AuthModeOAuth2, AccessToken: "at-2"}).IdentityFingerprint()
	if fpBase == fpAT2 {
		t.Fatal("GD-06: pure AccessToken switch must change IdentityFingerprint")
	}
	fpSec1 := (Credential{AuthMode: AuthModeOAuth2, ClientID: "c", ClientSecret: "s1", RefreshToken: "rt"}).IdentityFingerprint()
	fpSec2 := (Credential{AuthMode: AuthModeOAuth2, ClientID: "c", ClientSecret: "s2", RefreshToken: "rt"}).IdentityFingerprint()
	if fpSec1 == fpSec2 {
		t.Fatal("GD-06: ClientSecret rotation must change IdentityFingerprint")
	}
	saA := generateTestServiceAccount(t, "same@proj.iam.gserviceaccount.com", "same-kid", "")
	saB := generateTestServiceAccount(t, "same@proj.iam.gserviceaccount.com", "same-kid", "")
	if (Credential{AuthMode: AuthModeServiceAccount, ServiceAccounts: []ServiceAccountKey{saA}}).IdentityFingerprint() ==
		(Credential{AuthMode: AuthModeServiceAccount, ServiceAccounts: []ServiceAccountKey{saB}}).IdentityFingerprint() {
		t.Fatal("GD-06: SA PrivateKey rotation with same email/kid must change IdentityFingerprint")
	}

	// 2. GD-01：OAuth2 在途刷新遇并发切号/登出，严禁返回旧 Token 或在登出后写回旧凭据复活
	refreshEntered := make(chan struct{})
	releaseRefresh := make(chan struct{})
	var persistedOld atomic.Int32
	srvAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			close(refreshEntered)
			<-releaseRefresh
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "stale-refreshed-at-A",
				"expires_in":   3600,
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srvAuth.Close()

	cli := NewClient(Config{
		APIBaseURL:   srvAuth.URL,
		TokenURL:     srvAuth.URL + "/token",
		AllowAnyHost: true,
		APIQPS:       -1,
		OnTokenRefreshed: func(c Credential) {
			if c.RefreshToken == "rt-A" {
				persistedOld.Add(1)
			}
		},
	})
	cli.SyncCredential(Credential{
		AuthMode:     AuthModeOAuth2,
		ClientID:     "cid-A",
		ClientSecret: "sec-A",
		RefreshToken: "rt-A",
	})

	errCh := make(chan error, 1)
	tokCh := make(chan string, 1)
	go func() {
		tok, _, _, _, err := cli.acquireAccessToken(ctx, true)
		tokCh <- tok
		errCh <- err
	}()
	<-refreshEntered
	// 刷新在途期间登出切空
	cli.SyncCredential(Credential{})
	close(releaseRefresh)
	if err := <-errCh; !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("GD-01: in-flight refresh across credGen switch must return ErrAuthExpired, got err=%v", err)
	}
	if tok := <-tokCh; tok != "" {
		t.Fatalf("GD-01: must not leak stale token %q across credGen switch", tok)
	}
	if persistedOld.Load() != 0 {
		t.Fatalf("GD-01: stale refresh callback must not persist after disconnect, count=%d", persistedOld.Load())
	}

	// 3. GD-07：单 SA 遇 403 必须进入冷却，且切池后旧代际不擦除新池冷却态
	saSingle := generateTestServiceAccount(t, "single@proj.iam.gserviceaccount.com", "k-single", "")
	var saTokenSeq atomic.Int32
	srvSA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			n := saTokenSeq.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": fmt.Sprintf("sa-tok-%d", n),
				"expires_in":   3600,
			})
		case strings.HasPrefix(r.URL.Path, "/drive/v3/files/"):
			fid := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": fid, "name": "v.mkv", "mimeType": "video/x-matroska", "size": "100"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srvSA.Close()

	cliSA := NewClient(Config{APIBaseURL: srvSA.URL, TokenURL: srvSA.URL + "/token", AllowAnyHost: true, APIQPS: -1})
	cliSA.SyncCredential(Credential{AuthMode: AuthModeServiceAccount, ServiceAccounts: []ServiceAccountKey{saSingle}})
	_, _, gen1, idx1, err := cliSA.acquireAccessToken(ctx, false)
	if err != nil || idx1 != 0 {
		t.Fatalf("acquire single SA token failed: idx=%d err=%v", idx1, err)
	}
	if rotated := cliSA.markSACooldownAndRotate(gen1, 0, "quota_403"); rotated {
		t.Fatal("GD-07: single SA cannot rotate to another SA")
	}
	total, avail, cooling := cliSA.PoolStatus()
	if total != 1 || avail != 0 || cooling != 1 {
		t.Fatalf("GD-07: single SA must enter cooldown, got total=%d avail=%d cooling=%d", total, avail, cooling)
	}
	if _, _, _, _, err := cliSA.acquireAccessToken(ctx, false); !errors.Is(err, ErrAllServiceAccountsExhausted) {
		t.Fatalf("GD-07: cooled single SA must return ErrAllServiceAccountsExhausted, got %v", err)
	}

	// 4. GD-16 + GD-17：ForceRefresh 强刷新直链 & 并发 8 路 403 仅冷却 SA#0 绝不误杀健康 SA#1/#2
	sa1 := generateTestServiceAccount(t, "p1@proj.iam.gserviceaccount.com", "k1", "")
	sa2 := generateTestServiceAccount(t, "p2@proj.iam.gserviceaccount.com", "k2", "")
	sa3 := generateTestServiceAccount(t, "p3@proj.iam.gserviceaccount.com", "k3", "")
	cliSA.SyncCredential(Credential{AuthMode: AuthModeServiceAccount, ServiceAccounts: []ServiceAccountKey{sa1, sa2, sa3}})
	l1, err := cliSA.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: StorageSlug, RemoteFileID: "f-stream-1"})
	if err != nil {
		t.Fatalf("initial ResolveDirectLink failed: %v", err)
	}
	firstAuth := l1.Headers["Authorization"]

	// 模拟 8 个并发 Range 首包同时对 SA#0 触发 403（测试无 token 旧签名与带 failedAuth 新签名混合并发）
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var ok bool
			if i%2 == 0 {
				ok = cliSA.NotifyStreamUpstreamErrorForAuth(ctx, http.StatusForbidden, firstAuth)
			} else {
				ok = cliSA.NotifyStreamUpstreamError(ctx, http.StatusForbidden)
			}
			if !ok {
				t.Errorf("GD-17: expected concurrent 403 notification to advise retry")
			}
		}(i)
	}
	wg.Wait()
	total, avail, cooling = cliSA.PoolStatus()
	if total != 3 || cooling != 1 || avail != 2 {
		t.Fatalf("GD-17: concurrent 403 storm must cool ONLY SA#0, got total=%d avail=%d cooling=%d", total, avail, cooling)
	}

	// GD-16：ForceRefresh=true 必须签发新 SA#1 的 Token，不再返回缓存中的旧 Token
	l2, err := cliSA.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: StorageSlug, RemoteFileID: "f-stream-1", ForceRefresh: true})
	if err != nil {
		t.Fatalf("GD-16: ForceRefresh ResolveDirectLink failed: %v", err)
	}
	if l2.Headers["Authorization"] == firstAuth {
		t.Fatalf("GD-16: ForceRefresh must return rotated SA token, still got %q", l2.Headers["Authorization"])
	}
}

// TestAuditRegression_ProxyRedirectAndWorker 回归覆盖 GD-08 / GD-12 / GD-13 / GD-14 / GD-19 / GD-20。
func TestAuditRegression_ProxyRedirectAndWorker(t *testing.T) {
	ctx := context.Background()

	// 1. GD-08：ValidateProxyURL 与 MaskProxyURL
	for _, bad := range []string{
		"http://user:pass#frag@127.0.0.1:7890",
		"http://127.0.0.1:7890#frag",
		"http://127.0.0.1:",
		"http://127.0.0.1:0",
		"http://127.0.0.1:70000",
		"ftp://127.0.0.1:7890",
	} {
		if _, err := ValidateProxyURL(bad); err == nil {
			t.Fatalf("GD-08: expected invalid proxy rejected: %q", bad)
		}
	}
	if masked := MaskProxyURL("http://u:s#ecret@127.0.0.1:7890"); masked != "******" {
		t.Fatalf("GD-08: proxy with # must fail-closed to ******, got %q", masked)
	}
	if masked := MaskProxyURL("socks5://alice:mySecret@127.0.0.1:7890"); masked != "socks5://alice:******@127.0.0.1:7890" {
		t.Fatalf("GD-08: expected unified 6-star proxy mask, got %q", masked)
	}

	// 2. GD-20：BuildWorkerRedirectURL 对 query 段转义 & 和 = 防参数注入
	wURL, err := BuildWorkerRedirectURL(
		"https://gd.worker.example/d/{file_id}?name={name}&exp={exp}&sig={sig}",
		"hmac-key",
		"fid123",
		"Movie&sig=evil&admin=1.mkv",
		time.Unix(1800000000, 0),
	)
	if err != nil {
		t.Fatalf("GD-20: BuildWorkerRedirectURL failed: %v", err)
	}
	parsedW, err := url.Parse(wURL)
	if err != nil {
		t.Fatalf("GD-20: parse worker url failed: %v", err)
	}
	q := parsedW.Query()
	if q.Get("admin") != "" || q.Get("sig") == "evil" || q.Get("name") != "Movie&sig=evil&admin=1.mkv" {
		t.Fatalf("GD-20: query parameter injection detected in %q (query=%v)", wURL, q)
	}

	// 3. GD-12：ProbeHTTPClient 在生产模式 (!allowAnyHost) 下通过 CheckRedirect 拦截 302 内网/元数据 SSRF 与非 HTTPS 降级
	cliProd := NewClient(Config{AllowAnyHost: false, APIQPS: -1})
	cliProd.SyncCredential(Credential{
		AuthMode:    AuthModeOAuth2,
		AccessToken: "at-prod",
		TokenExpiry: time.Now().Add(time.Hour).Unix(),
		ProxyMode:   ProxyModeCustom,
		ProxyURL:    "http://127.0.0.1:7890",
	})
	probeCli, err := cliProd.ProbeHTTPClient(ctx)
	if err != nil || probeCli.CheckRedirect == nil {
		t.Fatalf("GD-12: ProbeHTTPClient must install CheckRedirect, cli=%v err=%v", probeCli, err)
	}
	origReq, _ := http.NewRequest(http.MethodGet, "https://www.googleapis.com/drive/v3/files/f1?alt=media", nil)
	for _, evilTarget := range []string{
		"http://127.0.0.1:8080/secret",
		"https://169.254.169.254/latest/meta-data/",
		"http://www.googleapis.com/downgrade",
		"https://evil.example.com/exfil",
	} {
		rReq, _ := http.NewRequest(http.MethodGet, evilTarget, nil)
		if err := probeCli.CheckRedirect(rReq, []*http.Request{origReq}); err == nil {
			t.Fatalf("GD-12: CheckRedirect must block %q", evilTarget)
		}
	}
	// GD-13：合法 Google CDN 302 必须放行并跨源剥离 Authorization
	cdnReq, _ := http.NewRequest(http.MethodGet, "https://doc-0k-12-docs.googleusercontent.com/docs/securesc/abc", nil)
	cdnReq.Header.Set("Authorization", "Bearer secret-oauth-token")
	if err := probeCli.CheckRedirect(cdnReq, []*http.Request{origReq}); err != nil {
		t.Fatalf("GD-13: CheckRedirect must allow trusted googleusercontent.com CDN 302, got %v", err)
	}
	if cdnReq.Header.Get("Authorization") != "" {
		t.Fatalf("GD-13: cross-origin CDN redirect must strip Authorization header")
	}

	// 4. GD-13 实测：StreamHTTPClient 跟随 302 分流返回 200 视频字节（allowAnyHost 本地 mock）
	var cdnGotAuth string
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnGotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("VIDEO-BYTES"))
	}))
	defer cdnSrv.Close()
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, cdnSrv.URL+"/signed-stream", http.StatusFound)
	}))
	defer apiSrv.Close()

	cliStream := NewClient(Config{APIBaseURL: apiSrv.URL, AllowAnyHost: true, APIQPS: -1})
	cliStream.SyncCredential(Credential{AuthMode: AuthModeOAuth2, AccessToken: "at-s", TokenExpiry: time.Now().Add(time.Hour).Unix()})
	sCli, err := cliStream.StreamHTTPClient(ctx)
	if err != nil {
		t.Fatalf("StreamHTTPClient failed: %v", err)
	}
	req302, _ := http.NewRequest(http.MethodGet, apiSrv.URL+"/drive/v3/files/f1?alt=media", nil)
	req302.Header.Set("Authorization", "Bearer at-s")
	resp302, err := sCli.Do(req302)
	if err != nil {
		t.Fatalf("GD-13: StreamHTTPClient 302 follow failed: %v", err)
	}
	body302, _ := io.ReadAll(resp302.Body)
	_ = resp302.Body.Close()
	if resp302.StatusCode != http.StatusPartialContent || string(body302) != "VIDEO-BYTES" {
		t.Fatalf("GD-13: expected 206 VIDEO-BYTES after 302 follow, got %d %q", resp302.StatusCode, string(body302))
	}
	if cdnGotAuth != "" {
		t.Fatalf("GD-13: cross-origin redirect leaked Authorization=%q", cdnGotAuth)
	}

	// 5. GD-14：ProxyModeInherit + HTTP_PROXY=127.0.0.1 代理不触发 CheckIP 误拦
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:7890")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:7890")
	cliEnv := NewClient(Config{AllowAnyHost: false, APIQPS: -1})
	cliEnv.SyncCredential(Credential{AuthMode: AuthModeOAuth2, AccessToken: "at-e", ProxyMode: ProxyModeInherit})
	_, pu, cacheKey, err := cliEnv.resolveProxySpec(ctx, cliEnv.SnapshotCredential())
	if err != nil || pu == nil || !strings.HasPrefix(cacheKey, "inherit:env:") {
		t.Fatalf("GD-14: inherit mode must resolve env proxy as resolvedProxy, pu=%v key=%q err=%v", pu, cacheKey, err)
	}

	// 6. GD-19：切换至非法代理必须清理旧 Transport 缓存
	cliTr := NewClient(Config{AllowAnyHost: true, APIQPS: -1})
	cliTr.SyncCredential(Credential{AuthMode: AuthModeOAuth2, AccessToken: "at-tr", ProxyMode: ProxyModeDirect})
	if _, err := cliTr.getTransport(ctx, cliTr.SnapshotCredential()); err != nil {
		t.Fatalf("initial getTransport failed: %v", err)
	}
	if _, err := cliTr.getTransport(ctx, Credential{ProxyMode: ProxyModeCustom, ProxyURL: "ftp://invalid:1234"}); err == nil {
		t.Fatal("GD-19: invalid proxy must fail")
	}
	cliTr.trMu.Lock()
	staleTr := cliTr.cachedTr
	cliTr.trMu.Unlock()
	if staleTr != nil {
		t.Fatal("GD-19: switching to invalid proxy must clear cachedTr")
	}
}

// TestAuditRegression_ShortcutsTreeAndChanges 回归覆盖 GD-21 / GD-22 / GD-23 / GD-38 / GD-39 / GD-42。
func TestAuditRegression_ShortcutsTreeAndChanges(t *testing.T) {
	ctx := context.Background()

	var (
		mu             sync.Mutex
		trashedTargets []string
		patchedUpload  []string
		changeCalls    []string
	)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
			q := r.URL.Query().Get("q")
			if strings.Contains(q, `name = 'LinkFilm.mkv'`) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{
						{
							"id": "sc-film", "name": "LinkFilm.mkv", "mimeType": ShortcutMimeType, "parents": []string{"safe-root"},
							"shortcutDetails": map[string]any{"targetId": "ext-orig-film", "targetMimeType": "video/x-matroska"},
						},
					},
				})
				return
			}
			// ExportCloudTree 全盘文件列表（含目录快捷方式 + 已回收站悬空快捷方式）
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": []map[string]any{
					// 目录快捷方式指向根外共享目录 ext-shared-dir
					{
						"id": "sc-dir", "name": "SharedMovies", "mimeType": ShortcutMimeType, "parents": []string{"safe-root"},
						"shortcutDetails": map[string]any{"targetId": "ext-shared-dir", "targetMimeType": FolderMimeType},
					},
					{"id": "ext-shared-dir", "name": "ExternalShared", "mimeType": FolderMimeType, "parents": []string{"other-root"}},
					{"id": "f-in-shared", "name": "SharedEp01.mkv", "mimeType": "video/x-matroska", "size": "8888", "parents": []string{"ext-shared-dir"}},
					// 悬空/回收站目标快捷方式
					{
						"id": "sc-dead", "name": "DeadLink.mkv", "mimeType": ShortcutMimeType, "parents": []string{"safe-root"},
						"shortcutDetails": map[string]any{"targetId": "f-dead-target", "targetMimeType": "video/x-matroska"},
					},
				},
			})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/drive/v3/files/"):
			fid := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
			switch fid {
			case "f-dead-target":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "f-dead-target", "name": "Dead.mkv", "trashed": true})
			case "f-moved-out":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "f-moved-out", "name": "Out.mkv", "mimeType": "video/x-matroska", "parents": []string{"other-root"}})
			case "other-root":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "other-root", "name": "Other", "mimeType": FolderMimeType, "parents": []string{}})
			case "f-err-parent":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "f-err-parent", "name": "Err.mkv", "mimeType": "video/x-matroska", "parents": []string{"parent-500"}})
			case "parent-500":
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"code":500,"message":"upstream failed"}}`))
			case "sc-film":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "sc-film", "name": "LinkFilm.mkv", "mimeType": ShortcutMimeType, "parents": []string{"safe-root"},
					"shortcutDetails": map[string]any{"targetId": "ext-orig-film", "targetMimeType": "video/x-matroska"},
				})
			case "ext-orig-film":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "ext-orig-film", "name": "Orig.mkv", "mimeType": "video/x-matroska", "size": "4096"})
			default:
				w.WriteHeader(http.StatusNotFound)
			}

		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/drive/v3/files/"):
			fid := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
			mu.Lock()
			trashedTargets = append(trashedTargets, fid)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": fid, "parents": []string{"safe-root"}})

		case (r.Method == http.MethodPost || r.Method == http.MethodPatch) && strings.HasPrefix(r.URL.Path, "/upload/drive/v3/files"):
			mu.Lock()
			patchedUpload = append(patchedUpload, r.Method+" "+r.URL.Path)
			mu.Unlock()
			w.Header().Set("Location", srv.URL+"/resumable/new-upload")
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPut && r.URL.Path == "/resumable/new-upload":
			body, _ := io.ReadAll(r.Body)
			sum := md5.Sum(body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "f-new-created", "name": "LinkFilm.mkv", "size": strconv.Itoa(len(body)), "md5Checksum": hex.EncodeToString(sum[:]),
			})

		case r.URL.Path == "/drive/v3/changes/startPageToken":
			_ = json.NewEncoder(w).Encode(map[string]any{"startPageToken": "999"})

		case r.URL.Path == "/drive/v3/changes":
			pt := r.URL.Query().Get("pageToken")
			mu.Lock()
			changeCalls = append(changeCalls, pt)
			mu.Unlock()
			switch pt {
			case "bad-cross-drive-token":
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{"code": 400, "message": "Invalid value for pageToken", "errors": []map[string]any{{"reason": "invalid"}}},
				})
			case "100":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"newStartPageToken": "101",
					"changes": []map[string]any{
						{"fileId": "d-rename", "time": "2026-12-30T10:00:00Z", "file": map[string]any{"id": "d-rename", "name": "Dir2", "mimeType": FolderMimeType, "parents": []string{"safe-root"}}},
					},
				})
			case "101":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"newStartPageToken": "102",
					"changes": []map[string]any{
						{"fileId": "f-moved-out", "time": "2026-12-30T10:05:00Z", "file": map[string]any{"id": "f-moved-out", "name": "Out.mkv", "mimeType": "video/x-matroska", "size": "100", "parents": []string{"other-root"}}},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"newStartPageToken": pt, "changes": []any{}})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var persistCount atomic.Int32
	cli := NewClient(Config{
		APIBaseURL:    srv.URL,
		UploadBaseURL: srv.URL,
		AllowAnyHost:  true,
		APIQPS:        -1,
		UploadQPS:     -1,
		OnTokenRefreshed: func(Credential) {
			persistCount.Add(1)
		},
	})
	cli.SyncCredential(Credential{
		AuthMode:         AuthModeOAuth2,
		AccessToken:      "at-sc",
		TokenExpiry:      time.Now().Add(time.Hour).Unix(),
		RootID:           "safe-root",
		ChangesPageToken: "100",
	})

	// GD-23：ExportCloudTree 必须展开目录快捷方式且剔除指向回收站目标的悬空快捷方式
	items, err := cli.ExportCloudTree(ctx, "", "/")
	if err != nil {
		t.Fatalf("GD-23: ExportCloudTree failed: %v", err)
	}
	byPath := map[string]domain.CloudItem{}
	for _, it := range items {
		byPath[it.Path] = it
	}
	if _, ok := byPath["/SharedMovies/SharedEp01.mkv"]; !ok {
		t.Fatalf("GD-23: expected shortcut folder child /SharedMovies/SharedEp01.mkv exported, got %+v", byPath)
	}
	if _, leaked := byPath["/DeadLink.mkv"]; leaked {
		t.Fatalf("GD-23: dangling/trashed shortcut /DeadLink.mkv must not be exported")
	}

	// GD-21：Overwrite=true 覆盖快捷方式必须先 Trash 快捷方式自身 sc-film 再 POST 新建，绝不 PATCH ext-orig-film
	tmpFile := filepath.Join(t.TempDir(), "LinkFilm.mkv")
	_ = os.WriteFile(tmpFile, []byte("new-film-bytes"), 0o600)
	upRes, err := cli.UploadWithOptions(ctx, FileItem{FileID: "safe-root", Path: "/", IsDir: true}, tmpFile, "LinkFilm.mkv", UploadOptions{Overwrite: true})
	if err != nil || upRes.FileID != "f-new-created" || upRes.UpdatedInPlace {
		t.Fatalf("GD-21: overwrite shortcut must create new file after trashing shortcut, res=%+v err=%v", upRes, err)
	}
	mu.Lock()
	gotTrashed := append([]string(nil), trashedTargets...)
	gotUploadCalls := append([]string(nil), patchedUpload...)
	mu.Unlock()
	if len(gotTrashed) != 1 || gotTrashed[0] != "sc-film" {
		t.Fatalf("GD-21: expected only shortcut sc-film trashed, got %v", gotTrashed)
	}
	if len(gotUploadCalls) != 1 || !strings.HasPrefix(gotUploadCalls[0], "POST ") {
		t.Fatalf("GD-21: expected POST new file instead of PATCH target, got %v", gotUploadCalls)
	}

	// GD-21 播放：传快捷方式自身 FileID=sc-film 必须透明解引用读取 ext-orig-film 流
	link, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: StorageSlug, RemoteFileID: "sc-film"})
	if err != nil || !strings.Contains(link.URL, "/drive/v3/files/ext-orig-film?") {
		t.Fatalf("GD-21: ResolveDirectLink(sc-film) must stream target ext-orig-film, got link=%+v err=%v", link, err)
	}

	// GD-39：移出 RootID 的文件标 OutOfRoot=true；父链回溯遇 500 严格透传错误
	detOut, err := cli.GetFileDetail(ctx, "f-moved-out")
	if err != nil || !detOut.OutOfRoot || detOut.Path != "" {
		t.Fatalf("GD-39: expected OutOfRoot=true for f-moved-out, got det=%+v err=%v", detOut, err)
	}
	if _, err := cli.GetFileDetail(ctx, "f-err-parent"); err == nil {
		t.Fatal("GD-39: parent chain 500 error must be returned, not swallowed")
	}

	// GD-38：PollCloudChanges 不提前持久化游标；needFullResync 后传新 cursor 打破死循环；移出 RootID 标 Deleted=true；400 自愈
	_, cur1, needFull1, err := cli.PollCloudChanges(ctx, 100)
	if err != nil || !needFull1 || cur1 != 101 {
		t.Fatalf("GD-38: first poll unexpected: cur=%d needFull=%v err=%v", cur1, needFull1, err)
	}
	if persistCount.Load() != 0 {
		t.Fatalf("GD-38: PollCloudChanges must NOT prematurely persist token before consumer ack, count=%d", persistCount.Load())
	}
	// 上层完成全量对账后传入 cur1=101，必须推进到 pageToken=101（不卡在 100），并检出移出 RootID 的 f-moved-out 为 Deleted=true
	changes2, cur2, _, err := cli.PollCloudChanges(ctx, cur1)
	if err != nil || cur2 != 102 || len(changes2) != 1 || !changes2[0].Deleted || changes2[0].FileID != "f-moved-out" {
		t.Fatalf("GD-38: expected moved-out file detected as Deleted and cursor=102, got changes=%+v cur=%d err=%v", changes2, cur2, err)
	}
	cli.CommitChangesPageToken("102")
	if cli.SnapshotCredential().ChangesPageToken != "102" || persistCount.Load() != 1 {
		t.Fatalf("GD-38: CommitChangesPageToken must persist 102")
	}
	// 400 invalidPageToken 自动清空并自愈返回 needFullResync=true + fresh startPageToken 999
	_, healedTok, healedFull, err := cli.PollCloudChangesByToken(ctx, "bad-cross-drive-token")
	if err != nil || !healedFull || healedTok != "999" {
		t.Fatalf("GD-38: 400 invalidPageToken must self-heal to 999 + needFullResync, got tok=%q full=%v err=%v", healedTok, healedFull, err)
	}
	// 切换 DriveID 必须自动清空旧 ChangesPageToken
	cli.SyncCredential(Credential{AuthMode: AuthModeOAuth2, AccessToken: "at-sc", DriveID: "sd-new", ChangesPageToken: "102"})
	if tok := cli.SnapshotCredential().ChangesPageToken; tok != "" {
		t.Fatalf("GD-38: switching DriveID must clear stale ChangesPageToken, got %q", tok)
	}
}

// TestAuditRegression_UploadAndCacheSafety 回归覆盖 GD-25..28 / GD-31..37 / GD-42。
func TestAuditRegression_UploadAndCacheSafety(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	sessDir := filepath.Join(tmpDir, "sessions")

	// 1. GD-25：0 字节覆盖必须走 PATCH /upload/drive/v3/files/{id}?uploadType=media
	var emptyMediaPatchHit atomic.Bool
	srvEmpty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": []map[string]any{{"id": "f-exist-0", "name": "zero.srt", "size": "4096", "parents": []string{"root"}}},
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/upload/drive/v3/files/f-exist-0":
			if r.URL.Query().Get("uploadType") == "media" {
				emptyMediaPatchHit.Store(true)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "f-exist-0", "name": "zero.srt", "size": "0"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srvEmpty.Close()
	cliEmpty := NewClient(Config{APIBaseURL: srvEmpty.URL, UploadBaseURL: srvEmpty.URL, AllowAnyHost: true, APIQPS: -1, UploadQPS: -1})
	cliEmpty.SyncCredential(Credential{AuthMode: AuthModeOAuth2, AccessToken: "at-0", TokenExpiry: time.Now().Add(time.Hour).Unix()})
	zeroFile := filepath.Join(tmpDir, "zero.srt")
	_ = os.WriteFile(zeroFile, nil, 0o600)
	if _, err := cliEmpty.UploadWithOptions(ctx, FileItem{FileID: "root", Path: "/", IsDir: true}, zeroFile, "zero.srt", UploadOptions{Overwrite: true}); err != nil {
		t.Fatalf("GD-25: zero-byte overwrite failed: %v", err)
	}
	if !emptyMediaPatchHit.Load() {
		t.Fatal("GD-25: zero-byte overwrite must hit PATCH /upload/drive/v3/files/{id}?uploadType=media")
	}

	// 2. GD-26 / GD-27 / GD-28：308 停滞报错防零空洞 & 503 探测保留断点 & 200 探测 MD5 不匹配拒绝假成功
	payload := bytes.Repeat([]byte("A"), 512*1024)
	upFile := filepath.Join(tmpDir, "chunked.mkv")
	_ = os.WriteFile(upFile, payload, 0o600)

	var probeMode atomic.Int32 // 0=stall308, 1=503, 2=200-wrong-md5
	var srvUp *httptest.Server
	srvUp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
			_ = json.NewEncoder(w).Encode(map[string]any{"files": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/upload/drive/v3/files":
			w.Header().Set("Location", srvUp.URL+"/resumable/s1")
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/resumable/s1":
			cr := r.Header.Get("Content-Range")
			if strings.HasPrefix(cr, "bytes */") {
				switch probeMode.Load() {
				case 1:
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				case 2:
					w.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(w).Encode(map[string]any{"id": "f-stale", "name": "chunked.mkv", "size": strconv.Itoa(len(payload)), "md5Checksum": "00000000000000000000000000000000"})
					return
				}
			}
			// 首次发送 chunk 1 后返回停滞 308（未确认新字节）
			if probeMode.Load() == 0 {
				w.Header().Set("Range", "bytes=0-0")
				if strings.HasPrefix(cr, "bytes 0-") {
					// 模拟不返回 Range 头导致 nextOff=0 <= offset
					w.Header().Del("Range")
				}
				w.WriteHeader(http.StatusPermanentRedirect)
				return
			}
			body, _ := io.ReadAll(r.Body)
			if strings.HasPrefix(cr, "bytes 0-262143/") {
				w.Header().Set("Range", "bytes=0-262143")
				w.WriteHeader(http.StatusPermanentRedirect)
				return
			}
			sum := md5.Sum(payload)
			_ = body
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "f-real-ok", "name": "chunked.mkv", "size": strconv.Itoa(len(payload)), "md5Checksum": hex.EncodeToString(sum[:])})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srvUp.Close()

	cliUp := NewClient(Config{APIBaseURL: srvUp.URL, UploadBaseURL: srvUp.URL, AllowAnyHost: true, SessionDir: sessDir, UploadChunkSize: 256 * 1024, APIQPS: -1, UploadQPS: -1})
	cliUp.SyncCredential(Credential{AuthMode: AuthModeOAuth2, AccessToken: "at-u", TokenExpiry: time.Now().Add(time.Hour).Unix()})

	// GD-26：308 未推进 Range 必须返回错误，严禁跳块制造零空洞
	probeMode.Store(0)
	if _, err := cliUp.UploadWithOptions(ctx, FileItem{FileID: "root", Path: "/", IsDir: true}, upFile, "chunked.mkv", UploadOptions{Overwrite: true}); err == nil {
		t.Fatal("GD-26: stalled 308 without advancing Range must fail")
	}
	// GD-28：503 探测错误必须保留本地持久化断点会话
	probeMode.Store(1)
	if _, err := cliUp.UploadWithOptions(ctx, FileItem{FileID: "root", Path: "/", IsDir: true}, upFile, "chunked.mkv", UploadOptions{Overwrite: true}); err == nil {
		t.Fatal("GD-28: 503 probe must return error")
	}
	rawSess, err := os.ReadFile(filepath.Join(sessDir, "gdrive_resumable_sessions.json"))
	if err != nil || !strings.Contains(string(rawSess), "/resumable/s1") {
		t.Fatalf("GD-28: transient 503 probe must preserve persisted session, got err=%v body=%s", err, string(rawSess))
	}
	// GD-27：200 探测返回错误 MD5 必须拒绝旧文件冒充成功并重新上传新文件
	probeMode.Store(2)
	resOK, err := cliUp.UploadWithOptions(ctx, FileItem{FileID: "root", Path: "/", IsDir: true}, upFile, "chunked.mkv", UploadOptions{Overwrite: true})
	if err != nil || resOK.FileID != "f-real-ok" {
		t.Fatalf("GD-27: mismatched probe 200 MD5 must re-upload real file, got res=%+v err=%v", resOK, err)
	}

	// 3. GD-31：8 个 SA 池前 6 个 403 满额后顺利轮换到第 7 个 SA 成功
	sas := make([]ServiceAccountKey, 8)
	for i := range sas {
		sas[i] = generateTestServiceAccount(t, fmt.Sprintf("sa%d@proj.iam.gserviceaccount.com", i), fmt.Sprintf("k%d", i), "")
	}
	var saReq atomic.Int32
	var srv8 *httptest.Server
	srv8 = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			n := saReq.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": fmt.Sprintf("t-%d", n), "expires_in": 3600})
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
			_ = json.NewEncoder(w).Encode(map[string]any{"files": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/upload/drive/v3/files":
			auth := r.Header.Get("Authorization")
			if auth != "Bearer t-7" && auth != "Bearer t-8" {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": 403, "errors": []map[string]any{{"reason": "dailyLimitExceeded"}}}})
				return
			}
			w.Header().Set("Location", srv8.URL+"/resumable/sa7")
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/resumable/sa7":
			b, _ := io.ReadAll(r.Body)
			sum := md5.Sum(b)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "f-sa7", "name": "small.bin", "size": strconv.Itoa(len(b)), "md5Checksum": hex.EncodeToString(sum[:])})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv8.Close()
	cli8 := NewClient(Config{APIBaseURL: srv8.URL, UploadBaseURL: srv8.URL, TokenURL: srv8.URL + "/token", AllowAnyHost: true, APIQPS: -1, UploadQPS: -1})
	cli8.SyncCredential(Credential{AuthMode: AuthModeServiceAccount, ServiceAccounts: sas})
	smallFile := filepath.Join(tmpDir, "small.bin")
	_ = os.WriteFile(smallFile, []byte("hello-sa7"), 0o600)
	if res7, err := cli8.UploadWithOptions(ctx, FileItem{FileID: "root", Path: "/", IsDir: true}, smallFile, "small.bin", UploadOptions{Overwrite: true}); err != nil || res7.FileID != "f-sa7" {
		t.Fatalf("GD-31: 8-SA pool must rotate past 6th SA to 7th SA, got res=%+v err=%v", res7, err)
	}

	// 4. GD-32 / GD-33 / GD-34 / GD-35 / GD-36 / GD-37：缓存失效、root 别名、部分失败原子失效、根目录保护
	var rootListCalls atomic.Int32
	srvCache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
			if strings.Contains(q, `'root' in parents`) {
				rootListCalls.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{{"id": "f-root-1", "name": "R.mkv", "mimeType": "video/x-matroska", "size": "10", "parents": []string{"0ACanonicalRoot"}}},
				})
				return
			}
			if strings.Contains(q, `'d-direct' in parents`) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{{"id": "f-sub-direct", "name": "Sub.mkv", "mimeType": "video/x-matroska", "size": "99", "parents": []string{"d-direct"}}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"files": []any{}})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/drive/v3/files/"):
			fid := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": fid, "name": fid, "mimeType": "video/x-matroska", "size": "99", "parents": []string{"0ACanonicalRoot"}})
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/drive/v3/files/"):
			fid := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
			if fid == "f-fail-2" {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"code":500,"message":"boom"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": fid, "parents": []string{"0ACanonicalRoot"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srvCache.Close()

	cliC := NewClient(Config{APIBaseURL: srvCache.URL, AllowAnyHost: true, APIQPS: -1})
	cliC.SyncCredential(Credential{AuthMode: AuthModeOAuth2, AccessToken: "at-c", TokenExpiry: time.Now().Add(time.Hour).Unix()})

	// GD-34：列举 "root" 后，对返回 parents=["0ACanonicalRoot"] 的节点做 Trash 必须联动清 dirCache["root"]
	if _, err := cliC.ListDir(ctx, "root", "/"); err != nil {
		t.Fatal(err)
	}
	if _, err := cliC.TrashWithResult(ctx, []string{"f-root-1", "f-fail-2"}); err == nil {
		t.Fatal("GD-35: partial Trash failure must return error")
	}
	// GD-34 + GD-35：即使第 2 项失败，第 1 项已生效必须已清空 dirCache["root"]
	if _, err := cliC.ListDir(ctx, "root", "/"); err != nil {
		t.Fatal(err)
	}
	if rootListCalls.Load() < 2 {
		t.Fatalf("GD-34/35: expected dirCache[root] invalidated after canonical-root child partial Trash, calls=%d", rootListCalls.Load())
	}

	// GD-32 + GD-33：直接按 ID 列举目录 d-direct（目录自身不在 idIndex），Trash 后子文件 idIndex 与带前缀 linkCache 全清
	if _, err := cliC.ListDir(ctx, "d-direct", "/DirectDir"); err != nil {
		t.Fatal(err)
	}
	if _, err := cliC.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: StorageSlug, RemoteFileID: "f-sub-direct"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := cliC.linkCache.Get("proxy_stream:f-sub-direct", cliC.credGen.Load(), false); !ok {
		t.Fatal("expected linkCache populated before Trash")
	}
	if err := cliC.Trash(ctx, []string{"d-direct"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := cliC.LookupCachedItemByID("f-sub-direct"); ok {
		t.Fatal("GD-33: direct-listed dir child must be evicted from idIndex on Trash")
	}
	if _, ok := cliC.linkCache.Get("proxy_stream:f-sub-direct", cliC.credGen.Load(), true); ok {
		t.Fatal("GD-32: prefixed linkCache key must be evicted on Trash")
	}

	// GD-36：非根子目录传 "/" 禁止伪造根路径；且有 RootID+DriveID 时保护全部根别名（GD-37）
	subItems, err := cliC.ListDir(ctx, "d-direct", "/")
	if err != nil {
		t.Fatal(err)
	}
	if len(subItems) != 1 || subItems[0].Path != "" {
		t.Fatalf("GD-36: non-root dir with '/' must NOT fabricate root path, got %+v", subItems)
	}
	// 同目录先无路径再带路径查不能串返回空路径
	subWithPath, err := cliC.ListDir(ctx, "d-direct", "/RealSub")
	if err != nil || len(subWithPath) != 1 || subWithPath[0].Path != "/RealSub/Sub.mkv" {
		t.Fatalf("GD-36: expected path /RealSub/Sub.mkv without stale empty path, got %+v err=%v", subWithPath, err)
	}

	cliC.SyncCredential(Credential{AuthMode: AuthModeOAuth2, AccessToken: "at-c", DriveID: "sd-1", RootID: "sub-root"})
	if err := cliC.Rename(ctx, "", "X"); err == nil {
		t.Fatal("GD-37: Rename must block empty fileID")
	}
	for _, protected := range []string{"/", "0", "ROOT", "root", "sd-1", "sub-root"} {
		if err := cliC.Rename(ctx, protected, "X"); err == nil {
			t.Fatalf("GD-37: Rename must block protected root %q", protected)
		}
		if err := cliC.Trash(ctx, []string{protected}); err == nil {
			t.Fatalf("GD-37: Trash must block protected root %q", protected)
		}
	}
}
