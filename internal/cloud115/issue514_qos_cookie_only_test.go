package cloud115

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func newFakeClock(start time.Time) (nowFn func() time.Time, advance func(time.Duration)) {
	var ns atomic.Int64
	ns.Store(start.UnixNano())
	return func() time.Time {
			return time.Unix(0, ns.Load()).UTC()
		}, func(d time.Duration) {
			ns.Add(int64(d))
		}
}

func TestIssue514_SteppedCooldownPreservesL4AfterExpiry(t *testing.T) {
	nowFn, advance := newFakeClock(time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC))
	sched := NewQoSScheduler("u115", 10, 10, 30*time.Minute, nil, nil)
	defer sched.Close()
	sched.nowFn = nowFn

	ctx := context.Background()

	// 1. L1(30s) -> L2(5m) -> L3(15m) -> L4(30m) 逐级升档
	wantSteps := []struct {
		tier int
		wait time.Duration
	}{
		{1, 30 * time.Second},
		{2, 5 * time.Minute},
		{3, 15 * time.Minute},
		{4, 30 * time.Minute},
	}
	for i, step := range wantSteps {
		if i > 0 {
			advance(wantSteps[i-1].wait + time.Second)
		}
		gotTier, gotWait := sched.RecordChannelRateLimit(ctx, "openapi", "OpenAPI 触发访问上限风控", 30*time.Minute)
		if gotTier != step.tier || gotWait != step.wait {
			t.Fatalf("第 %d 次限流期望 L%d/%v，实际 L%d/%v", i+1, step.tier, step.wait, gotTier, gotWait)
		}
	}

	// 2. L4(30m) 到期后仅 1 秒再次命中限流：绝不能因距 lastTripAt > 20m 而清零回 L1，必须继续维持 L4(30m)
	advance(30*time.Minute + time.Second)
	gotTier, gotWait := sched.RecordChannelRateLimit(ctx, "openapi", "OpenAPI 触发访问上限风控", 30*time.Minute)
	if gotTier != 4 || gotWait != 30*time.Minute {
		t.Fatalf("L4 到期 1s 后再次限流应维持 L4/30m，实际 L%d/%v", gotTier, gotWait)
	}

	// 3. L4 到期后静默 59m59s（未达 60m 静默重置窗口）再次限流：仍维持 L4(30m)
	advance(30*time.Minute + 59*time.Minute + 59*time.Second)
	gotTier, gotWait = sched.RecordChannelRateLimit(ctx, "openapi", "OpenAPI 触发访问上限风控", 30*time.Minute)
	if gotTier != 4 || gotWait != 30*time.Minute {
		t.Fatalf("L4 到期静默不足 60m 再次限流应维持 L4/30m，实际 L%d/%v", gotTier, gotWait)
	}

	// 4. L4 到期后 10m 导出/恢复持久化快照：重启后仍记住 L4 档位，再次限流不会跌回 L1
	advance(30*time.Minute + 10*time.Minute)
	snap := sched.ExportGuardSnapshot()
	if ch, ok := snap.Channels["openapi"]; !ok || ch.Tier != 4 {
		t.Fatalf("静默窗口内导出快照应保留 openapi L4 档位，实际=%+v", snap.Channels)
	}
	sched2 := NewQoSScheduler("u115", 10, 10, 30*time.Minute, nil, nil)
	defer sched2.Close()
	sched2.nowFn = nowFn
	sched2.RestoreGuardSnapshot(snap)
	gotTier, gotWait = sched2.RecordChannelRateLimit(ctx, "openapi", "OpenAPI 触发访问上限风控", 30*time.Minute)
	if gotTier != 4 || gotWait != 30*time.Minute {
		t.Fatalf("快照恢复后仍在静默窗口内再次限流应维持 L4/30m，实际 L%d/%v", gotTier, gotWait)
	}

	// 5. 冷却自然到期后再经历完整 60m 无故障稳定静默期：自然衰减归零，之后首次限流重新从 L1(30s) 起步
	advance(30*time.Minute + 60*time.Minute)
	if cooling, _, tier, _, _ := sched2.ChannelGuardInfo("openapi"); cooling || tier != 0 {
		t.Fatalf("经历完整静默衰减期后应自然恢复为 tier=0，实际 cooling=%v tier=%d", cooling, tier)
	}
	gotTier, gotWait = sched2.RecordChannelRateLimit(ctx, "openapi", "OpenAPI 触发访问上限风控", 30*time.Minute)
	if gotTier != 1 || gotWait != 30*time.Second {
		t.Fatalf("经历完整静默期后再次限流应从 L1/30s 重新起步，实际 L%d/%v", gotTier, gotWait)
	}
}

func TestIssue514_RecordChannelSuccessRequiresStableWindow(t *testing.T) {
	nowFn, advance := newFakeClock(time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC))
	sched := NewQoSScheduler("u115", 10, 10, 30*time.Minute, nil, nil)
	defer sched.Close()
	sched.nowFn = nowFn
	ctx := context.Background()

	// 快速升至 L4(30m)
	for _, stepWait := range []time.Duration{0, 31 * time.Second, 5*time.Minute + time.Second, 15*time.Minute + time.Second} {
		advance(stepWait)
		sched.RecordChannelRateLimit(ctx, "openapi", "OpenAPI 触发访问上限风控", 30*time.Minute)
	}
	if cooling, _, tier, _, _ := sched.ChannelGuardInfo("openapi"); !cooling || tier != 4 {
		t.Fatalf("前置条件应为 L4 活跃冷却，实际 cooling=%v tier=%d", cooling, tier)
	}

	// 1. 活跃冷却期内（仅过了 10 分钟，还剩 20 分钟）：并发收尾成功绝不能清空冷却或降档
	advance(10 * time.Minute)
	for i := 0; i < 10; i++ {
		sched.RecordChannelSuccess("openapi")
	}
	if cooling, rem, tier, _, _ := sched.ChannelGuardInfo("openapi"); !cooling || tier != 4 || rem != 20*time.Minute {
		t.Fatalf("活跃冷却期内成功不应清冷却或降档，实际 cooling=%v rem=%v tier=%d", cooling, rem, tier)
	}

	// 2. 冷却自然到期后仅 1 次成功，或 30 秒内短突发 10 次成功：未满 5m 稳定时间窗，档位仍保持 L4
	advance(20*time.Minute + time.Second)
	sched.RecordChannelSuccess("openapi")
	if cooling, _, tier, _, _ := sched.ChannelGuardInfo("openapi"); cooling || tier != 4 {
		t.Fatalf("单次成功不应把 L4 清零，实际 cooling=%v tier=%d", cooling, tier)
	}
	for i := 0; i < 9; i++ {
		advance(3 * time.Second)
		sched.RecordChannelSuccess("openapi")
	}
	if _, _, tier, _, _ := sched.ChannelGuardInfo("openapi"); tier != 4 {
		t.Fatalf("短时突发成功（不足 5 分钟窗口）不应降档，实际 tier=%d", tier)
	}

	// 3. 中途再次命中限流：已累计的未满窗口稳定成功清零，维持 L4(30m)
	advance(10 * time.Second)
	if tier, wait := sched.RecordChannelRateLimit(ctx, "openapi", "OpenAPI 触发访问上限风控", 30*time.Minute); tier != 4 || wait != 30*time.Minute {
		t.Fatalf("中途再限流应维持 L4/30m，实际 L%d/%v", tier, wait)
	}

	// 4. L4 冷却再次到期后，跨越 6 分钟但只成功 3 次（不足 5 次阈值）：不应降档
	advance(30*time.Minute + time.Second)
	sched.RecordChannelSuccess("openapi")
	advance(3 * time.Minute)
	sched.RecordChannelSuccess("openapi")
	advance(3 * time.Minute)
	sched.RecordChannelSuccess("openapi")
	if _, _, tier, _, _ := sched.ChannelGuardInfo("openapi"); tier != 4 {
		t.Fatalf("成功次数不足阈值时不应降档，实际 tier=%d", tier)
	}

	// 5. 继续补足第 4、5 次成功（满足 >=5 次且跨越 >=5m）：从 L4 稳步降至 L3
	advance(time.Minute)
	sched.RecordChannelSuccess("openapi")
	advance(time.Minute)
	sched.RecordChannelSuccess("openapi")
	if _, _, tier, _, _ := sched.ChannelGuardInfo("openapi"); tier != 3 {
		t.Fatalf("满足稳定成功窗口后应从 L4 降至 L3，实际 tier=%d", tier)
	}

	// 6. 再经历 3 个稳定成功窗口，逐级降档 L3 -> L2 -> L1 -> 0（归零）
	for _, wantTier := range []int{2, 1, 0} {
		for k := 0; k < channelStableSuccessMinCount; k++ {
			if k > 0 {
				advance(2 * time.Minute)
			}
			sched.RecordChannelSuccess("openapi")
		}
		if _, _, tier, _, _ := sched.ChannelGuardInfo("openapi"); tier != wantTier {
			t.Fatalf("连续稳定窗口后期望降至 L%d，实际 L%d", wantTier, tier)
		}
		advance(time.Minute)
	}

	// 7. 显式 ResetChannelGuard 立即清除指定通道冷却与档位（供换绑/清理凭据使用）
	sched.RecordChannelRateLimit(ctx, "cookie:ck-1", "Cookie 限流", 30*time.Minute)
	if !sched.IsChannelCooling("cookie:ck-1") {
		t.Fatal("前置条件应为 cookie:ck-1 冷却中")
	}
	sched.ResetChannelGuard("cookie:ck-1")
	if cooling, _, tier, _, _ := sched.ChannelGuardInfo("cookie:ck-1"); cooling || tier != 0 {
		t.Fatalf("ResetChannelGuard 应立即清除冷却与档位，实际 cooling=%v tier=%d", cooling, tier)
	}
}

func TestIssue514_CookieOnlyBlocksAllOpenAPICallsWithoutQoSPollution(t *testing.T) {
	runCase := func(t *testing.T, name string, useEnv bool) {
		t.Helper()
		var openAPICalls atomic.Int32
		var cookieReadCalls atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasPrefix(r.URL.Path, "/open/") {
				openAPICalls.Add(1)
				t.Errorf("[%s] cookie_only 模式严禁发出任何 OpenAPI 请求，收到: %s %s", name, r.Method, r.URL.Path)
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"code":40500,"message":"已达到当前访问上限"}`))
				return
			}
			switch r.URL.Path {
			case "/files/getid":
				cookieReadCalls.Add(1)
				_, _ = w.Write([]byte(`{"state":true,"id":"dir_100"}`))
			case "/files", "/natsort/files.php":
				cookieReadCalls.Add(1)
				_, _ = w.Write([]byte(`{"state":true,"data":[{"fid":"f_1","cid":"dir_100","n":"demo.mkv","s":1024,"pc":"pc_demo","sha":"0123456789abcdef0123456789abcdef01234567"}]}`))
			case "/files/add":
				cookieReadCalls.Add(1)
				_, _ = w.Write([]byte(`{"state":true,"cid":"dir_new"}`))
			case "/files/uploadinfo":
				cookieReadCalls.Add(1)
				_, _ = w.Write([]byte(`{"state":true,"user_id":"80009434","userkey":"test-userkey"}`))
			case "/4.0/initupload.php":
				cookieReadCalls.Add(1)
				_, _ = w.Write([]byte(`{"status":2,"statuscode":0,"file_id":"f_1","pick_code":"pc_demo","bucket":"b","object":"o"}`))
			case "/files/batch_rename", "/files/move", "/rb/delete":
				cookieReadCalls.Add(1)
				_, _ = w.Write([]byte(`{"state":true}`))
			case "/files/download":
				cookieReadCalls.Add(1)
				exp := time.Now().Add(30 * time.Minute).Unix()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state":     true,
					"file_url":  fmt.Sprintf("https://cdn.example.invalid/demo.mkv?t=%d", exp),
					"file_name": "demo.mkv",
					"file_size": 1024,
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cfg := Config{
			StorageSlug:          "u115",
			OpenAPIBaseURL:       srv.URL,
			ChromeDownURLBaseURL: srv.URL,
			PassportBaseURL:      srv.URL,
			WebAPIBaseURL:        srv.URL,
			APIQPS:               100,
			DownURLQPS:           100,
			OpenAPI: OpenAPICredential{
				AccessToken:  "synthetic-openapi-token",
				RefreshToken: "synthetic-refresh-token",
				ExpiresIn:    7200,
				RefreshTime:  time.Now().Unix(),
			},
			Cookies: []CookieCredential{
				{ID: "ck-tv", App: AppTV, Cookie: "UID=1001_I1_1700; CID=cid1; SEID=seid1"},
			},
		}
		if useEnv {
			t.Setenv("U115_AUTH_MODE", "cookie_only")
		} else {
			cfg.ChannelPriority = PriorityCookieOnly
		}

		cli := NewClient(cfg)
		defer cli.Close()

		if !cli.IsOpenAPIDisabled() {
			t.Fatalf("[%s] 期望 IsOpenAPIDisabled()==true，实际 priority=%s", name, cli.channelPriority())
		}

		tmpFile := filepath.Join(t.TempDir(), "sample.mkv")
		if err := os.WriteFile(tmpFile, []byte("synthetic-media-payload"), 0o644); err != nil {
			t.Fatal(err)
		}

		ctx := context.Background()
		targetDir := FileItem{FileID: "dir_100", Path: "/Movies", IsDir: true}

		assertBlocked := func(op string, err error) {
			t.Helper()
			if !errors.Is(err, ErrOpenAPIDisabled) {
				t.Fatalf("[%s] %s 应 fail-closed 返回 ErrOpenAPIDisabled，实际 err=%v", name, op, err)
			}
			low := strings.ToLower(err.Error())
			for _, bad := range []string{"cloudguard", "风控冷却", "触发限流", "访问上限", "429", "rate limit"} {
				if strings.Contains(low, bad) {
					t.Fatalf("[%s] %s 错误信息不应包含限流/风控词 %q，避免上游误判重试: %v", name, op, bad, err)
				}
			}
		}

		// 1. cookie_only 下写路径已改走 Cookie 通道（仍零 OpenAPI 请求）；未实现 Cookie 版的仍 fail-closed
		if _, uerr := cli.UploadWithOptions(ctx, targetDir, tmpFile, "sample.mkv", UploadOptions{RapidOnly: true}); uerr != nil {
			t.Fatalf("[%s] UploadWithOptions(RapidOnly) cookie path err=%v", name, uerr)
		}
		if _, uerr := cli.UploadWithOptions(ctx, targetDir, tmpFile, "sample.mkv", UploadOptions{RapidOnly: false}); uerr != nil {
			t.Fatalf("[%s] UploadWithOptions(Full) cookie path err=%v", name, uerr)
		}
		if d, nerr := cli.negotiateUploadSession(ctx, tmpFile, "sample.mkv", 23, "U_1_dir_100", strings.Repeat("a", 40), strings.Repeat("b", 40)); nerr != nil || d == nil || d.Status != 2 || !d.CookieUpload {
			t.Fatalf("[%s] negotiateUploadSession cookie path: data=%+v err=%v", name, d, nerr)
		}
		if err := cli.Rename(ctx, "f_1", "renamed.mkv"); err != nil {
			t.Fatalf("[%s] Rename cookie path err=%v", name, err)
		}
		if err := cli.Move(ctx, []string{"f_1"}, "dir_200"); err != nil {
			t.Fatalf("[%s] Move cookie path err=%v", name, err)
		}
		if err := cli.CloudRenameAndMove(ctx, FileItem{FileID: "f_1", Name: "a.mkv"}, nil, "b.mkv", "dir_200"); err != nil {
			t.Fatalf("[%s] CloudRenameAndMove cookie path err=%v", name, err)
		}
		if err := cli.Delete(ctx, FileItem{FileID: "f_1", Path: "/Movies/demo.mkv"}); err != nil {
			t.Fatalf("[%s] Delete cookie path err=%v", name, err)
		}
		if err := cli.DeleteIDs(ctx, []string{"f_1", "f_2"}); err != nil {
			t.Fatalf("[%s] DeleteIDs cookie path err=%v", name, err)
		}

		_, err := cli.AccountInfo(ctx)
		assertBlocked("AccountInfo", err)

		_, err = cli.GetOfflineQuota(ctx)
		assertBlocked("GetOfflineQuota", err)

		_, err = cli.doOpenAPIRequest(ctx, domain.QoSP1Transfer, BucketAPI, http.MethodPost, "/open/upload/init", nil, url.Values{"file_name": {"x"}}, "", defaultAcceptedCodes)
		assertBlocked("doOpenAPIRequest", err)

		// 2. 零 OpenAPI HTTP 请求、零 OpenAPI QoS 限流记录、零全局熔断
		if got := openAPICalls.Load(); got != 0 {
			t.Fatalf("[%s] cookie_only 模式下 OpenAPI 请求数必须为 0，实际 %d", name, got)
		}
		if cooling, _, tier, _, _ := cli.QoS().ChannelGuardInfo("openapi"); cooling || tier != 0 {
			t.Fatalf("[%s] cookie_only 拦截不应污染 OpenAPI QoS 状态，实际 cooling=%v tier=%d", name, cooling, tier)
		}
		if cli.QoS().IsGlobalGuardActive() {
			t.Fatalf("[%s] cookie_only 拦截不应触发全局 CloudGuard", name)
		}

		// 3. Cookie 读取 / 目录浏览 / 创建目录 / 直链解析正常不受影响
		item, err := cli.GetItemStrict(ctx, "/Movies")
		if err != nil || item == nil || item.FileID != "dir_100" {
			t.Fatalf("[%s] cookie_only 下 GetItemStrict 应正常走 Cookie，实际 item=%+v err=%v", name, item, err)
		}
		children, err := cli.ListDir(ctx, domain.QoSP1Transfer, "dir_100", "/Movies")
		if err != nil || len(children) != 1 || children[0].FileID != "f_1" {
			t.Fatalf("[%s] cookie_only 下 ListDir 应正常走 Cookie，实际 children=%+v err=%v", name, children, err)
		}
		created, err := cli.CreateFolder(ctx, "dir_100", "/Movies", "Sub")
		if err != nil || created == nil || created.FileID != "dir_new" {
			t.Fatalf("[%s] cookie_only 下 CreateFolder 应正常走 Cookie，实际 created=%+v err=%v", name, created, err)
		}
		link, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{
			StorageSlug: "u115",
			PickCode:    "pc_demo",
			Priority:    domain.QoSP0Realtime,
		})
		if err != nil || link == nil || !strings.HasPrefix(link.Channel, "cookie_") {
			t.Fatalf("[%s] cookie_only 下 ResolveDirectLink 应正常走 Cookie，实际 link=%+v err=%v", name, link, err)
		}
		if cookieReadCalls.Load() == 0 || openAPICalls.Load() != 0 {
			t.Fatalf("[%s] 期望仅 Cookie 调用生效且 OpenAPI=0，实际 cookie=%d openapi=%d", name, cookieReadCalls.Load(), openAPICalls.Load())
		}

		// 4. TreeSynchronizer 在 cookie_only 模式下禁止降级走 OpenAPI 巡检
		syncer := NewTreeSynchronizer(cli, []WatchRoot{{CID: "dir_100", CloudPath: "/Movies"}})
		if _, err := syncer.syncViaOpenAPIPoll(ctx); !errors.Is(err, ErrOpenAPIDisabled) {
			t.Fatalf("[%s] cookie_only 下 syncViaOpenAPIPoll 应返回 ErrOpenAPIDisabled，实际 err=%v", name, err)
		}
		if openAPICalls.Load() != 0 {
			t.Fatalf("[%s] TreeSynchronizer 后 OpenAPI 请求数仍必须为 0，实际 %d", name, openAPICalls.Load())
		}
	}

	t.Run("channel_priority=cookie_only", func(t *testing.T) {
		runCase(t, "channel_priority", false)
	})
	t.Run("U115_AUTH_MODE=cookie_only", func(t *testing.T) {
		runCase(t, "env_U115_AUTH_MODE", true)
	})
}

func TestIssue514_OtherChannelPrioritiesAllowOpenAPIOperations(t *testing.T) {
	for _, prio := range []ChannelPriority{PriorityCookieFirst, PriorityOpenAPIFirst, PriorityOpenAPIOnly} {
		t.Run(string(prio), func(t *testing.T) {
			var openCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				openCalls.Add(1)
				switch r.URL.Path {
				case "/open/ufile/update", "/open/ufile/move", "/open/ufile/delete":
					_, _ = w.Write([]byte(`{"code":0,"state":true,"data":{}}`))
				case "/open/upload/init":
					_, _ = w.Write([]byte(`{"code":0,"state":true,"data":{"status":1,"pick_code":"pc1","bucket":"b1","object":"o1"}}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			cli := NewClient(Config{
				StorageSlug:     "u115",
				OpenAPIBaseURL:  srv.URL,
				ChannelPriority: prio,
				APIQPS:          100,
				DownURLQPS:      100,
				OpenAPI: OpenAPICredential{
					AccessToken: "synthetic-token",
					ExpiresIn:   7200,
					RefreshTime: time.Now().Unix(),
				},
			})
			defer cli.Close()

			ctx := context.Background()
			if err := cli.Rename(ctx, "f_1", "a.mkv"); err != nil {
				t.Fatalf("%s Rename 失败: %v", prio, err)
			}
			if err := cli.Move(ctx, []string{"f_1"}, "dir_2"); err != nil {
				t.Fatalf("%s Move 失败: %v", prio, err)
			}
			if err := cli.Delete(ctx, FileItem{FileID: "f_1"}); err != nil {
				t.Fatalf("%s Delete 失败: %v", prio, err)
			}
			initData, err := cli.negotiateUploadSession(ctx, "", "a.mkv", 1024, "U_1_dir_2", strings.Repeat("a", 40), strings.Repeat("b", 40))
			if err != nil || initData == nil || initData.PickCode != "pc1" {
				t.Fatalf("%s negotiateUploadSession 失败: data=%+v err=%v", prio, initData, err)
			}
			if openCalls.Load() != 4 {
				t.Fatalf("%s 期望 4 次 OpenAPI 请求，实际 %d", prio, openCalls.Load())
			}
		})
	}
}
