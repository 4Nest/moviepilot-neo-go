package cloudguangya

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestGY2B_GY18_QRPollPerLoginIDSerialAndTerminalImmutable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 场景 1：并发双 PollQRLogin 经 per-loginID 互斥锁串行化，仅调用一次 /v1/auth/token，
	// 两个并发调用与后续轮询全部稳定返回 confirmed，绝不触发 invalid_grant 覆写终态。
	var tokenCalls atomic.Int32
	tokenStarted := make(chan struct{})
	releaseToken := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseToken) }) })

	accSrv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/auth/device/code":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":               "gy2b-dev-code-1",
				"expires_in":                120,
				"interval":                  2,
				"verification_uri_complete": "https://account.guangyapan.com/qr?code=gy2b-1",
			})
		case "/v1/auth/token":
			n := tokenCalls.Add(1)
			if n == 1 {
				close(tokenStarted)
				<-releaseToken
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "gy2b-qr-at-1",
					"refresh_token": "gy2b-qr-rt-1",
					"sub":           "uid123456789",
				})
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
		case "/v1/user/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"sub": "uid123456789"})
		case "/nd.bizassets.s/v1/get_assets":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"totalSpaceSize": 2048, "usedSpaceSize": 256},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer accSrv1.Close()

	cli1 := NewClient(Config{
		AccountBaseURL: accSrv1.URL,
		APIBaseURL:     accSrv1.URL,
		HTTPClient:     accSrv1.Client(),
		AllowAnyHost:   true,
	})
	sess1, err := cli1.StartQRLogin(ctx, "")
	if err != nil {
		t.Fatalf("StartQRLogin failed: %v", err)
	}

	type pollRes struct {
		res *QRPollResult
		err error
	}
	resCh := make(chan pollRes, 2)
	go func() {
		r, e := cli1.PollQRLogin(ctx, sess1.LoginID)
		resCh <- pollRes{r, e}
	}()

	select {
	case <-tokenStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first PollQRLogin did not reach /v1/auth/token")
	}

	// 启动第二个并发轮询，应当在 per-loginID pollMu 阻塞等待，不会提前发出第二个 /v1/auth/token
	go func() {
		r, e := cli1.PollQRLogin(ctx, sess1.LoginID)
		resCh <- pollRes{r, e}
	}()
	time.Sleep(40 * time.Millisecond)
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("expected second concurrent poll serialized before token exchange, got %d token calls", got)
	}

	releaseOnce.Do(func() { close(releaseToken) })
	for i := range 2 {
		out := <-resCh
		if out.err != nil || out.res == nil || out.res.Status != "confirmed" {
			t.Fatalf("poll #%d expected confirmed, got res=%+v err=%v", i+1, out.res, out.err)
		}
	}
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 upstream /v1/auth/token call, got %d", got)
	}

	// 再次轮询与人工尝试覆写终态均必须保持 confirmed 不可逆
	actual, _ := cli1.markQRStatus(sess1.LoginID, "failed")
	if actual != "confirmed" {
		t.Fatalf("markQRStatus must not overwrite confirmed terminal state, got %q", actual)
	}
	after, err := cli1.PollQRLogin(ctx, sess1.LoginID)
	if err != nil || after == nil || after.Status != "confirmed" {
		t.Fatalf("subsequent poll expected confirmed, got res=%+v err=%v", after, err)
	}

	// 场景 2：在途 PollQRLogin 期间外部 CancelQRLogin 置为 cancelled，迟到的 expired_token 不得覆写 cancelled
	cancelStarted := make(chan struct{})
	releaseCancel := make(chan struct{})
	var releaseCancelOnce sync.Once
	t.Cleanup(func() { releaseCancelOnce.Do(func() { close(releaseCancel) }) })

	accSrv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/auth/device/code":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":               "gy2b-dev-code-2",
				"expires_in":                120,
				"interval":                  2,
				"verification_uri_complete": "https://account.guangyapan.com/qr?code=gy2b-2",
			})
		case "/v1/auth/token":
			close(cancelStarted)
			<-releaseCancel
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "expired_token"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer accSrv2.Close()

	cli2 := NewClient(Config{
		AccountBaseURL: accSrv2.URL,
		APIBaseURL:     accSrv2.URL,
		HTTPClient:     accSrv2.Client(),
		AllowAnyHost:   true,
	})
	sess2, err := cli2.StartQRLogin(ctx, "")
	if err != nil {
		t.Fatalf("StartQRLogin 2 failed: %v", err)
	}
	var cancelPollRes *QRPollResult
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		cancelPollRes, _ = cli2.PollQRLogin(ctx, sess2.LoginID)
	}()

	<-cancelStarted
	cli2.CancelQRLogin(sess2.LoginID)
	releaseCancelOnce.Do(func() { close(releaseCancel) })
	wg.Wait()

	if cancelPollRes == nil || cancelPollRes.Status != "cancelled" {
		t.Fatalf("in-flight poll after cancel expected cancelled, got %+v", cancelPollRes)
	}
	afterCancel, err := cli2.PollQRLogin(ctx, sess2.LoginID)
	if err != nil || afterCancel == nil || afterCancel.Status != "cancelled" {
		t.Fatalf("terminal state cancelled must stay immutable, got %+v err=%v", afterCancel, err)
	}
}

func TestGY2B_GY27_OfflineStatusProtocolAndRetryByTaskIDsAndCodeCheck(t *testing.T) {
	ctx := context.Background()

	// 1. 验证离线状态唯一真源枚举映射
	statusChecks := []struct {
		code      int
		wantState string
		wantLabel string
		retryable bool
	}{
		{OfflineStatusQueued, "queued", "排队中", false},
		{OfflineStatusRunning, "running", "下载中", false},
		{OfflineStatusCompleted, "completed", "已完成", false},
		{OfflineStatusFailed, "failed", "失败", true},
		{OfflineStatusCancelled, "cancelled", "已取消", false},
		{OfflineStatusPartial, "partial", "部分完成", true},
		{-1, "failed", "失败", true},
		{99, "unknown", "状态 99", false},
	}
	for _, tc := range statusChecks {
		if got := OfflineStatusState(tc.code); got != tc.wantState {
			t.Errorf("OfflineStatusState(%d) = %q, want %q", tc.code, got, tc.wantState)
		}
		if got := OfflineStatusLabel(tc.code); got != tc.wantLabel {
			t.Errorf("OfflineStatusLabel(%d) = %q, want %q", tc.code, got, tc.wantLabel)
		}
		if got := OfflineStatusRetryable(tc.code); got != tc.retryable {
			t.Errorf("OfflineStatusRetryable(%d) = %v, want %v", tc.code, got, tc.retryable)
		}
	}

	// 2. 验证 RetryOfflineTasks 按 taskIds 下发 & RetryOfflineTasksByStatuses 默认仅重试 [3, 5]
	var (
		mu             sync.Mutex
		retryPayloads  []map[string]any
		listStatuses   [][]int
		failWithCode128 atomic.Bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if failWithCode128.Load() {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 128, "msg": ""})
			return
		}
		switch r.URL.Path {
		case "/cloudcollection/v1/list_task":
			var req struct {
				Status []int `json:"status"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			listStatuses = append(listStatuses, append([]int(nil), req.Status...))
			mu.Unlock()
			// 故意混入 status=2(已完成) 与 status=4(已取消)，验证客户端二次状态过滤
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{
					"total": 4,
					"list": []map[string]any{
						{"taskId": "t-done-2", "fileName": "done.mkv", "status": 2, "progress": 100},
						{"taskId": "t-fail-3", "fileName": "fail.mkv", "status": 3, "progress": 10},
						{"taskId": "t-cancel-4", "fileName": "cancel.mkv", "status": 4, "progress": 40},
						{"taskId": "t-partial-5", "fileName": "partial.mkv", "status": 5, "progress": 80},
					},
				},
			})
		case "/cloudcollection/v2/retry_task":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			retryPayloads = append(retryPayloads, body)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success"})
		case "/cloudcollection/v2/delete_task":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		APIBaseURL:   srv.URL,
		HTTPClient:   srv.Client(),
		AllowAnyHost: true,
	})
	cli.SyncCredential(Credential{AccessToken: "at", RefreshToken: "rt"})

	if err := cli.RetryOfflineTasks(ctx, []string{"t-explicit-1", "t-explicit-2"}); err != nil {
		t.Fatalf("RetryOfflineTasks explicit failed: %v", err)
	}
	retried, err := cli.RetryOfflineTasksByStatuses(ctx, nil)
	if err != nil {
		t.Fatalf("RetryOfflineTasksByStatuses failed: %v", err)
	}
	if retried != 2 {
		t.Fatalf("expected 2 retried tasks (status 3 and 5), got %d", retried)
	}

	mu.Lock()
	if len(listStatuses) != 1 || !reflect.DeepEqual(listStatuses[0], []int{OfflineStatusFailed, OfflineStatusPartial}) {
		t.Fatalf("expected default retry query statuses [3 5], got %v", listStatuses)
	}
	if len(retryPayloads) != 2 {
		t.Fatalf("expected 2 retry_task calls, got %d (%v)", len(retryPayloads), retryPayloads)
	}
	for i, p := range retryPayloads {
		if _, hasStatus := p["status"]; hasStatus {
			t.Fatalf("retry_task payload #%d must not send status filter, got %v", i, p)
		}
	}
	gotExplicit := toStringSlice(retryPayloads[0]["taskIds"])
	gotByStatus := toStringSlice(retryPayloads[1]["taskIds"])
	mu.Unlock()

	if !reflect.DeepEqual(gotExplicit, []string{"t-explicit-1", "t-explicit-2"}) {
		t.Fatalf("explicit retry taskIds mismatch: %v", gotExplicit)
	}
	if !reflect.DeepEqual(gotByStatus, []string{"t-fail-3", "t-partial-5"}) {
		t.Fatalf("status-based retry must only include [3,5] tasks, got %v", gotByStatus)
	}

	// 3. 验证上游 HTTP 200 返回 code=128 msg="" 时全部离线接口严格报错
	failWithCode128.Store(true)
	if _, err := cli.ResolveOfflineResource(ctx, "https://example.com/a.mkv"); err == nil || !strings.Contains(err.Error(), "128") {
		t.Fatalf("ResolveOfflineResource expected code=128 error, got %v", err)
	}
	if _, _, err := cli.ListOfflineTasks(ctx, 0, 20, nil); err == nil || !strings.Contains(err.Error(), "128") {
		t.Fatalf("ListOfflineTasks expected code=128 error, got %v", err)
	}
	if err := cli.RetryOfflineTasks(ctx, []string{"t-1"}); err == nil || !strings.Contains(err.Error(), "128") {
		t.Fatalf("RetryOfflineTasks expected code=128 error, got %v", err)
	}
	if err := cli.DeleteOfflineTasks(ctx, []string{"t-1"}, false); err == nil || !strings.Contains(err.Error(), "128") {
		t.Fatalf("DeleteOfflineTasks expected code=128 error, got %v", err)
	}
}

func TestGY2B_GY47_OfflineURLAllowlistAndContextCancel(t *testing.T) {
	validURLs := []string{
		"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
		"ed2k://|file|Movie.2026.mkv|1024|0123456789ABCDEF0123456789ABCDEF|/",
		"http://example.com/files/a.mkv",
		"https://cdn.example.com/dl/movie.mkv",
		"thunder://QUFodHRwOi8vZXhhbXBsZS5jb20vYS5ta3ZaWg==",
	}
	for _, u := range validURLs {
		if _, err := ValidateOfflineURL(u); err != nil {
			t.Errorf("expected valid offline URL %q, got err: %v", u, err)
		}
	}

	invalidURLs := []string{
		"",
		"file:///etc/passwd",
		"ftp://127.0.0.1/share/a.mkv",
		"not-a-url-at-all",
		"magnet:",
		"magnet:?",
		"ed2k://",
		"thunder://",
		"http:///missing-host.mkv",
		"https://example.com/a\nb.mkv",
		"https://example.com/" + strings.Repeat("a", MaxOfflineURLLength),
	}
	for _, u := range invalidURLs {
		if _, err := ValidateOfflineURL(u); err == nil {
			t.Errorf("expected invalid offline URL %q to be rejected", u)
		}
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success"})
	}))
	defer srv.Close()

	cli := NewClient(Config{
		APIBaseURL:   srv.URL,
		HTTPClient:   srv.Client(),
		AllowAnyHost: true,
	})
	cli.SyncCredential(Credential{AccessToken: "at", RefreshToken: "rt"})

	if _, err := cli.ResolveOfflineResource(context.Background(), "file:///etc/passwd"); err == nil {
		t.Fatal("expected file:// rejected by ResolveOfflineResource")
	}
	if calls.Load() != 0 {
		t.Fatalf("expected 0 upstream calls for rejected scheme, got %d", calls.Load())
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := cli.ResolveOfflineResource(canceledCtx, "https://example.com/a.mkv"); err == nil {
		t.Fatal("expected canceled context error from ResolveOfflineResource")
	}
	if err := cli.RetryOfflineTasks(canceledCtx, []string{"t-1"}); err == nil {
		t.Fatal("expected canceled context error from RetryOfflineTasks")
	}
	if _, err := cli.RetryOfflineTasksByStatuses(canceledCtx, nil); err == nil {
		t.Fatal("expected canceled context error from RetryOfflineTasksByStatuses")
	}
	if calls.Load() != 0 {
		t.Fatalf("expected 0 upstream calls on canceled context, got %d", calls.Load())
	}
}

func TestGY2B_GY48_ResolveURLResInfoAndEmuleResInfo(t *testing.T) {
	ctx := context.Background()

	var (
		mu             sync.Mutex
		createPayloads []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/cloudcollection/v1/resolve_res":
			var body struct {
				URL string `json:"url"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch {
			case strings.HasPrefix(strings.ToLower(body.URL), "ed2k://"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{
						"resType":      3,
						"url":          body.URL,
						"emuleResInfo": map[string]any{"fileName": "ED2K.Real.Name.mkv", "fileSize": int64(734003200)},
					},
				})
			case strings.Contains(body.URL, "no-name"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{"resType": 2, "url": body.URL},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{
						"resType":    2,
						"url":        body.URL,
						"urlResInfo": map[string]any{"fileName": "Movie.2026.1080p.mkv", "fileSize": int64(2147483648)},
					},
				})
			}
		case "/cloudcollection/v1/create_task":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			createPayloads = append(createPayloads, body)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"taskId": "task-gy48", "url": body["url"]},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		APIBaseURL:   srv.URL,
		HTTPClient:   srv.Client(),
		AllowAnyHost: true,
	})
	cli.SyncCredential(Credential{AccessToken: "at", RefreshToken: "rt"})

	httpTask, err := cli.CreateOfflineTask(ctx, "https://cdn.example.com/dl/", "dir-1", "")
	if err != nil {
		t.Fatalf("CreateOfflineTask HTTP failed: %v", err)
	}
	if httpTask.FileName != "Movie.2026.1080p.mkv" || httpTask.TotalSize != 2147483648 {
		t.Fatalf("expected urlResInfo name/size preserved, got %+v", httpTask)
	}

	ed2kTask, err := cli.CreateOfflineTask(ctx, "ed2k://|file|ED2K.Real.Name.mkv|734003200|0123456789ABCDEF0123456789ABCDEF|/", "dir-1", "")
	if err != nil {
		t.Fatalf("CreateOfflineTask ed2k failed: %v", err)
	}
	if ed2kTask.FileName != "ED2K.Real.Name.mkv" || ed2kTask.TotalSize != 734003200 {
		t.Fatalf("expected emuleResInfo name/size preserved, got %+v", ed2kTask)
	}

	// 当上游未返回任何文件名且调用方未指定 customName 时，不应把兜底名作为 newName 下发强行重命名
	if _, err := cli.CreateOfflineTask(ctx, "https://cdn.example.com/no-name/", "dir-1", ""); err != nil {
		t.Fatalf("CreateOfflineTask fallback failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(createPayloads) != 3 {
		t.Fatalf("expected 3 create_task calls, got %d", len(createPayloads))
	}
	if createPayloads[0]["newName"] != "Movie.2026.1080p.mkv" {
		t.Fatalf("expected HTTP newName=Movie.2026.1080p.mkv, got %v", createPayloads[0]["newName"])
	}
	if createPayloads[1]["newName"] != "ED2K.Real.Name.mkv" {
		t.Fatalf("expected ed2k newName=ED2K.Real.Name.mkv, got %v", createPayloads[1]["newName"])
	}
	if _, hasFallbackNewName := createPayloads[2]["newName"]; hasFallbackNewName {
		t.Fatalf("expected no fallback newName sent when upstream returned no filename, got %v", createPayloads[2])
	}
}

func toStringSlice(raw any) []string {
	arr, _ := raw.([]any)
	out := make([]string, 0, len(arr))
	for _, v := range arr {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
