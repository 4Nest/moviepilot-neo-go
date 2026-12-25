package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type issue336LocalFP struct {
	Path          string `json:"path,omitempty"`
	Size          int64  `json:"size"`
	MtimeUnixNano int64  `json:"mtime_unix_nano"`
	ProcessedAt   int64  `json:"processed_at"`
}

type issue336U115Entry struct {
	RemoteFileID string `json:"remote_file_id,omitempty"`
	PickCode     string `json:"pick_code,omitempty"`
	SHA1         string `json:"sha1,omitempty"`
	Path         string `json:"path,omitempty"`
	DestPath     string `json:"dest_path,omitempty"`
	Size         int64  `json:"size,omitempty"`
	ProcessedAt  int64  `json:"processed_at"`
}

func buildIssue336LocalState(n int) map[string]issue336LocalFP {
	state := make(map[string]issue336LocalFP, n)
	baseMtime := int64(1770000000123456789)
	for i := 0; i < n; i++ {
		p := fmt.Sprintf("/downloads/movies/Movie_%05d/Movie_%05d.2160p.mkv", i, i)
		state[p] = issue336LocalFP{
			Path:          p,
			Size:          (1 << 53) + int64(i),
			MtimeUnixNano: baseMtime + int64(i),
			ProcessedAt:   1770000000 + int64(i),
		}
	}
	return state
}

func buildIssue336U115State(files int) map[string]issue336U115Entry {
	state := make(map[string]issue336U115Entry, files*4)
	for i := 0; i < files; i++ {
		fid := fmt.Sprintf("%d", 9007199254740993+int64(i))
		pc := fmt.Sprintf("pc%08d", i)
		sha1 := fmt.Sprintf("%040x", i+1)
		cloudPath := fmt.Sprintf("/cloud/shows/Show_%04d/S01E%02d.mkv", i/20, i%20+1)
		ent := issue336U115Entry{
			RemoteFileID: fid,
			PickCode:     pc,
			SHA1:         sha1,
			Path:         cloudPath,
			DestPath:     fmt.Sprintf("/library/shows/Show_%04d/S01E%02d.mkv", i/20, i%20+1),
			Size:         (1 << 53) + int64(i*17),
			ProcessedAt:  1770000000 + int64(i),
		}
		state["fid:"+fid] = ent
		state["pc:"+pc] = ent
		state["sha1:"+sha1+"|"+cloudPath] = ent
		state["path:"+cloudPath] = ent
	}
	return state
}

func loginTestAdminToken(t testing.TB, handler http.Handler) string {
	t.Helper()
	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "Admin@2026!")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/login/access-token", bytes.NewBufferString(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("测试管理员登录失败: code=%d body=%s", rr.Code, rr.Body.String())
	}
	var body struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil || body.AccessToken == "" {
		t.Fatalf("解析登录令牌失败: err=%v body=%s", err, rr.Body.String())
	}
	return body.AccessToken
}

func fetchSystemEnvBytes(t testing.TB, handler http.Handler, token string) []byte {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/system/env", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/system/env 失败: code=%d body=%s", rr.Code, rr.Body.String())
	}
	return append([]byte(nil), rr.Body.Bytes()...)
}

// TestIssue336_SystemEnvMaskedResponseByteIdenticalAcrossMonitorStates 验证：
// 无论是否存在本地目录监控状态、115 目录监控状态或两者并存，
// GET /api/v1/system/env 的默认脱敏响应体必须字节级完全一致。
func TestIssue336_SystemEnvMaskedResponseByteIdenticalAcrossMonitorStates(t *testing.T) {
	ctx := context.Background()
	srv, _, database, cleanup := newTestServer(t)
	defer cleanup()

	handler := srv.Handler()
	token := loginTestAdminToken(t, handler)

	// 预置若干常规配置与敏感字段，验证脱敏一致
	if err := database.SetConfig(ctx, "Env:TMDB_API_KEY", "tmdb_secret_value_123456789"); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Env:PROXY_HOST", "http://user:secret_pass_99@127.0.0.1:7890"); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "SmallNormalSetting", map[string]any{"enabled": true, "tag": "ok"}); err != nil {
		t.Fatal(err)
	}

	baseline := fetchSystemEnvBytes(t, handler, token)
	if bytes.Contains(baseline, []byte("tmdb_secret_value_123456789")) || bytes.Contains(baseline, []byte("secret_pass_99")) {
		t.Fatalf("默认 /api/v1/system/env 响应不得包含明文凭据: %s", string(baseline))
	}

	localSmall := buildIssue336LocalState(200)
	u115Small := buildIssue336U115State(100)

	scenarios := []struct {
		name     string
		hasLocal bool
		has115   bool
	}{
		{"only_local", true, false},
		{"only_u115", false, true},
		{"both", true, true},
		{"cleared_back_to_empty", false, false},
	}
	for _, sc := range scenarios {
		if sc.hasLocal {
			if err := database.SetConfig(ctx, "DirectoryMonitorProcessedState", localSmall); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := database.DeleteConfig(ctx, "DirectoryMonitorProcessedState"); err != nil {
				t.Fatal(err)
			}
		}
		if sc.has115 {
			if err := database.SetConfig(ctx, "U115DirectoryMonitorProcessedState", u115Small); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := database.DeleteConfig(ctx, "U115DirectoryMonitorProcessedState"); err != nil {
				t.Fatal(err)
			}
		}

		// 缓存命中与失效后首次请求均需字节级一致
		gotHit := fetchSystemEnvBytes(t, handler, token)
		if !bytes.Equal(baseline, gotHit) {
			t.Fatalf("[%s] 缓存命中响应与基线字节不一致", sc.name)
		}
		if err := database.SetConfig(ctx, "UnrelatedToggle", sc.name); err != nil {
			t.Fatal(err)
		}
		gotMiss := fetchSystemEnvBytes(t, handler, token)
		if !bytes.Equal(baseline, gotMiss) {
			t.Fatalf("[%s] 缓存失效后响应与基线字节不一致", sc.name)
		}
	}
}

func medianDuration(ds []time.Duration) time.Duration {
	cp := append([]time.Duration(nil), ds...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	return cp[len(cp)/2]
}

func medianUint64(vs []uint64) uint64 {
	cp := append([]uint64(nil), vs...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	return cp[len(cp)/2]
}

func measureMemBytes(fn func()) (time.Duration, uint64) {
	runtime.GC()
	var m1, m2 runtime.MemStats
	runtime.ReadMemStats(&m1)
	start := time.Now()
	fn()
	dur := time.Since(start)
	runtime.ReadMemStats(&m2)
	if m2.TotalAlloc >= m1.TotalAlloc {
		return dur, m2.TotalAlloc - m1.TotalAlloc
	}
	return dur, 0
}

// BenchmarkIssue336_FourGroupsPerf 按 Issue #336 复现规模（20,000 条本地指纹 + 5,000 个 115 文件×4 键）
// 输出四组数据对照结果（普通 GetConfig、GET /api/v1/system/env 命中/失效、6 并发 GetConfig 耗时与分配量）。
// 通过 `go test -run=^$ -bench=BenchmarkIssue336_FourGroupsPerf -benchtime=1x -v ./internal/api` 执行。
func BenchmarkIssue336_FourGroupsPerf(b *testing.B) {
	ctx := context.Background()
	local20k := buildIssue336LocalState(20000)
	u115_5k := buildIssue336U115State(5000)

	groups := []struct {
		name     string
		hasLocal bool
		has115   bool
	}{
		{"空", false, false},
		{"仅本地", true, false},
		{"仅115", false, true},
		{"同时存在", true, true},
	}

	var baselineEnv []byte
	for _, g := range groups {
		b.Run(g.name, func(b *testing.B) {
			srv, database, cleanup := newIssue336BenchServer(b)
			defer cleanup()

			handler := srv.Handler()
			token := loginTestAdminToken(b, handler)

			// 预置 39 字节普通设置与脱敏环境变量
			if err := database.SetConfig(ctx, "SmallSetting", map[string]any{"enabled": true, "mode": "rss", "v": 1}); err != nil {
				b.Fatal(err)
			}
			if err := database.SetConfig(ctx, "Env:TMDB_API_KEY", "tmdb_bench_secret_123456"); err != nil {
				b.Fatal(err)
			}
			if err := database.SetConfig(ctx, "Env:PROXY_HOST", "http://user:bench_pass@127.0.0.1:7890"); err != nil {
				b.Fatal(err)
			}
			if g.hasLocal {
				if err := database.SetConfig(ctx, "DirectoryMonitorProcessedState", local20k); err != nil {
					b.Fatal(err)
				}
			}
			if g.has115 {
				if err := database.SetConfig(ctx, "U115DirectoryMonitorProcessedState", u115_5k); err != nil {
					b.Fatal(err)
				}
			}

			// 校验脱敏响应字节级一致
			envBody := fetchSystemEnvBytes(b, handler, token)
			if baselineEnv == nil {
				baselineEnv = envBody
			} else if !bytes.Equal(baselineEnv, envBody) {
				b.Fatalf("组 [%s] 的 /api/v1/system/env 响应与空组不一致", g.name)
			}

			const rounds = 5

			// 1. 普通 GetConfig（失效后首次读取）
			_, _, _ = database.GetConfig(ctx, "SmallSetting") // 预热
			getMissDurs := make([]time.Duration, 0, rounds)
			getMissAllocs := make([]uint64, 0, rounds)
			for i := 0; i < rounds; i++ {
				if err := database.SetConfig(ctx, "SmallBump", i); err != nil {
					b.Fatal(err)
				}
				d, a := measureMemBytes(func() {
					if _, ok, err := database.GetConfig(ctx, "SmallSetting"); err != nil || !ok {
						b.Fatalf("GetConfig 失败: ok=%v err=%v", ok, err)
					}
				})
				getMissDurs = append(getMissDurs, d)
				getMissAllocs = append(getMissAllocs, a)
			}

			// 2. GET /api/v1/system/env 缓存命中
			_ = fetchSystemEnvBytes(b, handler, token) // 预热
			envHitDurs := make([]time.Duration, 0, rounds)
			envHitAllocs := make([]uint64, 0, rounds)
			for i := 0; i < rounds; i++ {
				d, a := measureMemBytes(func() {
					_ = fetchSystemEnvBytes(b, handler, token)
				})
				envHitDurs = append(envHitDurs, d)
				envHitAllocs = append(envHitAllocs, a)
			}

			// 3. GET /api/v1/system/env 失效后首次请求
			envMissDurs := make([]time.Duration, 0, rounds)
			envMissAllocs := make([]uint64, 0, rounds)
			for i := 0; i < rounds; i++ {
				if err := database.SetConfig(ctx, "SmallBump", 100+i); err != nil {
					b.Fatal(err)
				}
				d, a := measureMemBytes(func() {
					_ = fetchSystemEnvBytes(b, handler, token)
				})
				envMissDurs = append(envMissDurs, d)
				envMissAllocs = append(envMissAllocs, a)
			}

			// 4. 失效后 6 并发普通 GetConfig 读取
			concDurs := make([]time.Duration, 0, rounds)
			concAllocs := make([]uint64, 0, rounds)
			for i := 0; i < rounds; i++ {
				if err := database.SetConfig(ctx, "SmallBump", 200+i); err != nil {
					b.Fatal(err)
				}
				d, a := measureMemBytes(func() {
					var wg sync.WaitGroup
					gate := make(chan struct{})
					for w := 0; w < 6; w++ {
						wg.Add(1)
						go func() {
							defer wg.Done()
							<-gate
							if _, ok, err := database.GetConfig(ctx, "SmallSetting"); err != nil || !ok {
								b.Errorf("并发 GetConfig 失败: ok=%v err=%v", ok, err)
							}
						}()
					}
					close(gate)
					wg.Wait()
				})
				concDurs = append(concDurs, d)
				concAllocs = append(concAllocs, a)
			}

			b.Logf("ISSUE336_PERF | group=%s | get_miss=%.3fms (%.1f KiB) | env_hit=%.3fms (%.1f KiB) | env_miss=%.3fms (%.1f KiB) | conc6_get=%.3fms (total %.1f KiB, avg %.1f KiB)",
				g.name,
				float64(medianDuration(getMissDurs).Microseconds())/1000.0,
				float64(medianUint64(getMissAllocs))/1024.0,
				float64(medianDuration(envHitDurs).Microseconds())/1000.0,
				float64(medianUint64(envHitAllocs))/1024.0,
				float64(medianDuration(envMissDurs).Microseconds())/1000.0,
				float64(medianUint64(envMissAllocs))/1024.0,
				float64(medianDuration(concDurs).Microseconds())/1000.0,
				float64(medianUint64(concAllocs))/1024.0,
				float64(medianUint64(concAllocs))/1024.0/6.0,
			)
		})
	}
}

func newIssue336BenchServer(tb testing.TB) (*api.Server, *db.DB, func()) {
	tb.Helper()
	ctx := context.Background()
	tmpDir := tb.TempDir()

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3801,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "bench_test_secret_key_001",
		ResourceSecretKey:                "bench_test_res_secret_001",
		APIToken:                         "bench_global_api_token",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: boot.DBSQLitePath,
		WALEnable:  true,
	})
	if err != nil {
		tb.Fatal(err)
	}
	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{
		LogDir:       boot.LogDir,
		DefaultLevel: "ERROR",
	})
	if err != nil {
		_ = database.Close()
		tb.Fatal(err)
	}
	bus := eventbus.New(64)
	lru := cache.NewShardedLRU(256, 4)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		bus.Close()
		_ = logMgr.Close(context.Background())
		_ = database.Close()
		tb.Fatal(err)
	}

	srv := api.NewServer(api.Dependencies{
		Config: cfgMgr,
		DB:     database,
		Logs:   logMgr,
		Cache:  lru,
		Bus:    bus,
		Auth:   authSvc,
	})
	cleanup := func() {
		bus.Close()
		_ = logMgr.Close(context.Background())
		_ = database.Close()
	}
	return srv, database, cleanup
}
