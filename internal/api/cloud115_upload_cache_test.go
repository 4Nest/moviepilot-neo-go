package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

func openTestUploadCacheDB(t *testing.T) *db.DB {
	t.Helper()
	database, err := db.Open(context.Background(), db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "upload_cache.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func TestDBUploadCacheStore_WriteThroughRestartCloseAndCleanup(t *testing.T) {
	ctx := context.Background()
	database := openTestUploadCacheDB(t)

	// 1. 首次运行写入带真实 61 位纳秒时间戳的 resume 断点、hash 缓存和内部 hash_index_v1
	wantID := cloud115.FileIdentity{
		Dev:     16777234,
		Ino:     (uint64(1) << 55) + 42,
		Size:    42_949_672_960,
		MtimeNS: 1765869123456789123, // 61 位非 256 倍数，检验零 float64 精度丢失
		Path:    "/media/Movie/4K.Remux.mkv",
	}
	resumePayload, _ := json.Marshal(cloud115.ResumeState{
		Version:    1,
		Identity:   wantID,
		FileSHA1:   "0123456789abcdef0123456789abcdef01234567",
		TargetCID:  "100",
		TargetName: "Movie.4K.Remux.mkv",
		PickCode:   "pc_resume_01",
		Bucket:     "fhnfile",
		Object:     "obj/key",
		UploadID:   "upload-id-99",
		PartSize:   10 * 1024 * 1024,
		UpdatedAt:  time.Now().Unix(),
	})

	store1 := api.NewDBUploadCacheStore(ctx, database, nil)
	if err := store1.Set("resume_abc123", resumePayload, cloud115.DefaultUploadCacheTTL); err != nil {
		t.Fatalf("写入 resume 断点失败: %v", err)
	}
	if err := store1.Set("hash_file_1", []byte(`{"sha1":"aaaa"}`), cloud115.DefaultUploadCacheTTL); err != nil {
		t.Fatalf("写入 hash 缓存失败: %v", err)
	}
	if err := store1.Set("hash_index_v1", []byte(`{"keys":["hash_file_1"]}`), cloud115.DefaultUploadCacheTTL); err != nil {
		t.Fatalf("写入 hash_index_v1 失败: %v", err)
	}

	// 验证独立表写入不污染 systemconfig
	if cfgs, err := database.ListConfigs(ctx); err != nil {
		t.Fatalf("ListConfigs 失败: %v", err)
	} else {
		if _, has := cfgs[api.Cloud115PendingResumesConfigKey]; has {
			t.Fatalf("新版应写入独立表，不应再写入 systemconfig.%s", api.Cloud115PendingResumesConfigKey)
		}
		if _, has := cfgs[api.Cloud115UploadHashCacheConfigKey]; has {
			t.Fatalf("新版应写入独立表，不应再写入 systemconfig.%s", api.Cloud115UploadHashCacheConfigKey)
		}
	}

	// 直接在独立表中预置 1 条确定已过期的记录，验证启动时精准裁剪
	if err := database.UpsertCloud115UploadCache(ctx, db.Cloud115UploadCacheRow{
		Key:         "hash_expired_row",
		GroupName:   "hash",
		Payload:     `{"sha1":"old"}`,
		ExpiresAtMS: time.Now().Add(-time.Minute).UnixMilli(),
	}); err != nil {
		t.Fatalf("预置过期行失败: %v", err)
	}

	// 2. 模拟进程重启：验证 ResumeState（含 61 位 MtimeNS / Ino）完整恢复、过期行被清理
	store2 := api.NewDBUploadCacheStore(ctx, database, nil)
	cli := cloud115.NewClient(cloud115.Config{
		StorageSlug: "u115",
		UploadCache: store2,
	})
	defer cli.Close()

	restoredResumes := cli.SnapshotPendingResumes()
	st, ok := restoredResumes["resume_abc123"]
	if !ok || st.UploadID != "upload-id-99" || st.PickCode != "pc_resume_01" || st.Identity != wantID {
		t.Fatalf("重启后未精确恢复分片续传断点与 64 位 FileIdentity: got=%+v wantID=%+v", st, wantID)
	}
	if gotHash, hit := store2.Get("hash_file_1"); !hit || string(gotHash) != `{"sha1":"aaaa"}` {
		t.Fatalf("重启后未恢复文件哈希缓存: hit=%v val=%q", hit, string(gotHash))
	}
	if _, hit := store2.Get("hash_expired_row"); hit {
		t.Fatalf("已过期的 hash_expired_row 不应在重启后恢复")
	}

	// Bucket 统计只读且不计入内部 hash_index_v1（应为 1 resume + 1 hash = 2）
	reg := cache.NewRegistry()
	reg.Register(store2.AsBucket("cloud115:upload", "115 上传哈希与续传缓存"))
	if bst := reg.Snapshot()[0]; bst.Size != 2 || bst.Evictions < 1 {
		t.Fatalf("Bucket 统计异常（期望 Size=2 且 Evictions>=1）: %+v", bst)
	}

	// 3. 通过 Registry Clear 仅清理可重建哈希缓存（含 hash_index_v1），绝不误删活跃 resume_* 断点
	if removed, matched := reg.ClearByName("cloud115:upload"); !matched || removed != 1 {
		t.Fatalf("ClearByName 期望清理 1 条用户哈希缓存，实际 matched=%v removed=%d", matched, removed)
	}
	if _, hit := store2.Get("hash_file_1"); hit {
		t.Fatalf("哈希缓存清理后不应继续命中")
	}
	if _, hit := store2.Get("hash_index_v1"); hit {
		t.Fatalf("hash_index_v1 应随 hash 分组一并清理")
	}
	if _, hit := store2.Get("resume_abc123"); !hit {
		t.Fatalf("清理哈希缓存不得误删活跃 resume_* 续传断点")
	}

	// 4. 亚秒 TTL 先命中、到期后 Get 惰性失效 + CleanUp 清扫独立表
	if err := store2.Set("hash_subsec", []byte(`{"sha1":"sub"}`), 80*time.Millisecond); err != nil {
		t.Fatalf("写入亚秒 TTL 失败: %v", err)
	}
	if _, hit := store2.Get("hash_subsec"); !hit {
		t.Fatalf("亚秒 TTL 条目写入后应立即可命中")
	}
	time.Sleep(120 * time.Millisecond)
	if _, hit := store2.Get("hash_subsec"); hit {
		t.Fatalf("亚秒 TTL 过期后不应命中")
	}
	store2.CleanUp()
	rowsAfterClean, err := database.ListCloud115UploadCache(ctx)
	if err != nil {
		t.Fatalf("ListCloud115UploadCache 失败: %v", err)
	}
	if len(rowsAfterClean) != 1 || rowsAfterClean[0].Key != "resume_abc123" {
		t.Fatalf("CleanUp 后独立表应仅剩活跃 resume_abc123，实际=%+v", rowsAfterClean)
	}

	// 5. Close(ctx) 关闭围栏：停机关闭后再写入不再落盘，避免与 TruncateAndClose 竞态
	if err := store2.Close(ctx); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}
	_ = store2.Set("hash_after_close", []byte(`{"sha1":"late"}`), time.Hour)
	rowsAfterClose, err := database.ListCloud115UploadCache(ctx)
	if err != nil {
		t.Fatalf("ListCloud115UploadCache 失败: %v", err)
	}
	if len(rowsAfterClose) != 1 || rowsAfterClose[0].Key != "resume_abc123" {
		t.Fatalf("Close 后写入不得落盘，实际=%+v", rowsAfterClose)
	}
}

func TestDBUploadCacheStore_MigratesLegacyPendingResumesWithExactMtimeNS(t *testing.T) {
	ctx := context.Background()
	database := openTestUploadCacheDB(t)

	// 关键边界：61 位 MtimeNS 和 >2^53 Ino，若走 db.GetConfig(any/float64) 必定丢失精度！
	exactID := cloud115.FileIdentity{
		Dev:     2049,
		Ino:     (uint64(1) << 56) + 1234567,
		Size:    50_123_456_789,
		MtimeNS: 1765869123456789321,
		Path:    "/downloads/Remux/Exact.mkv",
	}
	legacy := map[string]cloud115.ResumeState{
		"resume_live": {
			Version:    1,
			Identity:   exactID,
			FileSHA1:   "1111111111111111111111111111111111111111",
			TargetCID:  "200",
			TargetName: "Live.mkv",
			PickCode:   "pc_live",
			Bucket:     "bkt",
			Object:     "obj/live",
			UploadID:   "uid-live",
			PartSize:   10 * 1024 * 1024,
			UpdatedAt:  time.Now().Add(-1 * time.Hour).Unix(),
		},
		"resume_stale": {
			Version:    1,
			FileSHA1:   "2222222222222222222222222222222222222222",
			TargetCID:  "200",
			TargetName: "Stale.mkv",
			PickCode:   "pc_stale",
			Bucket:     "bkt",
			Object:     "obj/stale",
			UploadID:   "uid-stale",
			PartSize:   10 * 1024 * 1024,
			UpdatedAt:  time.Now().Add(-10 * 24 * time.Hour).Unix(),
		},
	}
	if err := database.SetConfig(ctx, api.Cloud115PendingResumesConfigKey, legacy); err != nil {
		t.Fatalf("预置旧格式 Cloud115PendingResumes 失败: %v", err)
	}
	// 同时放入一个损坏的旧 Hash 缓存键验证启动安全清理不崩溃
	if err := database.SetConfig(ctx, api.Cloud115UploadHashCacheConfigKey, "corrupt-not-envelope"); err != nil {
		t.Fatalf("预置损坏旧键失败: %v", err)
	}

	store := api.NewDBUploadCacheStore(ctx, database, nil)
	rawLive, hit := store.Get("resume_live")
	if !hit {
		t.Fatalf("旧格式中未过期的 resume_live 应成功迁移恢复")
	}
	var gotState cloud115.ResumeState
	if err := json.Unmarshal(rawLive, &gotState); err != nil {
		t.Fatalf("解析迁移后的 ResumeState 失败: %v", err)
	}
	if gotState.Identity != exactID {
		t.Fatalf("旧格式迁移丢失 64 位 FileIdentity 精度:\n got=%+v\nwant=%+v", gotState.Identity, exactID)
	}
	if _, hit := store.Get("resume_stale"); hit {
		t.Fatalf("旧格式中超 7 天的 resume_stale 应被过滤剔除")
	}

	// 旧 systemconfig 键迁移完成后应被清理
	if _, exists, _ := database.GetConfig(ctx, api.Cloud115PendingResumesConfigKey); exists {
		t.Fatalf("旧键 Cloud115PendingResumes 迁移后应已从 systemconfig 删除")
	}
	if _, exists, _ := database.GetConfig(ctx, api.Cloud115UploadHashCacheConfigKey); exists {
		t.Fatalf("旧键 Cloud115UploadHashCache 迁移清理后应已从 systemconfig 删除")
	}

	// 再次重启从独立表直接读取，验证 64 位精度依然完好且只剩 1 条有效断点
	storeAfter := api.NewDBUploadCacheStore(ctx, database, nil)
	snaps := storeAfter.SnapshotKeys("resume_")
	if len(snaps) != 1 {
		t.Fatalf("重启后期望仅剩 1 条有效断点，实际 %d", len(snaps))
	}
	var gotAfter cloud115.ResumeState
	_ = json.Unmarshal(snaps["resume_live"], &gotAfter)
	if gotAfter.Identity != exactID {
		t.Fatalf("二次重启后 FileIdentity 不一致: got=%+v want=%+v", gotAfter.Identity, exactID)
	}
}

func TestDBUploadCacheStore_ConcurrentStressNoRace(t *testing.T) {
	ctx := context.Background()
	database := openTestUploadCacheDB(t)
	store := api.NewDBUploadCacheStore(ctx, database, nil)

	var (
		wg     sync.WaitGroup
		errMu  sync.Mutex
		dbErrs []error
	)
	recordErr := func(err error) {
		if err != nil {
			errMu.Lock()
			dbErrs = append(dbErrs, err)
			errMu.Unlock()
		}
	}

	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				hk := fmt.Sprintf("hash_%d_%d", id, i%5)
				rk := fmt.Sprintf("resume_%d_%d", id, i%3)
				recordErr(store.Set(hk, []byte(fmt.Sprintf(`{"g":%d,"i":%d}`, id, i)), time.Hour))
				recordErr(store.Set(rk, []byte(fmt.Sprintf(`{"upload_id":"u-%d-%d"}`, id, i)), time.Hour))
				_, _ = store.Get(hk)
				_, _ = store.Get(rk)
				if i%7 == 0 {
					recordErr(store.Delete(rk))
				}
			}
		}(g)
	}
	wg.Wait()
	if len(dbErrs) > 0 {
		t.Fatalf("并发写穿不应出现数据库错误，实际错误数=%d 首个=%v", len(dbErrs), dbErrs[0])
	}

	// 在调用 Sync 之前直接从 DB 重载，真正验证并发写穿串行一致性（而非被 Sync 掩盖）
	reloaded := api.NewDBUploadCacheStore(ctx, database, nil)
	if !reflect.DeepEqual(store.SnapshotKeys("hash_"), reloaded.SnapshotKeys("hash_")) {
		t.Fatalf("未 Sync 时内存与 DB hash 键值不一致")
	}
	if !reflect.DeepEqual(store.SnapshotKeys("resume_"), reloaded.SnapshotKeys("resume_")) {
		t.Fatalf("未 Sync 时内存与 DB resume 键值不一致")
	}
}

func TestSystemSettingBlocksInternalUploadCacheKeys(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	cfgDir := filepath.Join(tmpDir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	boot := &config.BootstrapConfig{
		ProjectName:              "MoviePilot",
		Host:                     "127.0.0.1",
		Port:                     3811,
		ConfigDir:                cfgDir,
		LogDir:                   filepath.Join(cfgDir, "logs"),
		DBType:                   "sqlite",
		DBSQLitePath:             filepath.Join(cfgDir, "user.db"),
		DBWALEnable:              true,
		SecretKey:                "upload_cache_sec_key_001",
		APIToken:                 "upload_cache_api_token_001",
		Superuser:                "admin",
		SuperuserPassword:        "Admin@2026!",
		AccessTokenExpireMinutes: 60,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)
	cfgMgr := config.NewManager(boot, database)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	srv := api.NewServer(api.Dependencies{Config: cfgMgr, DB: database, Logs: logMgr, Auth: authSvc})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	adminTok := loginTestToken(t, ts.URL, "admin", "Admin@2026!")

	for _, key := range []string{api.Cloud115PendingResumesConfigKey, api.Cloud115UploadHashCacheConfigKey} {
		resp, body := doAuthedJSON(t, http.MethodGet, ts.URL+"/api/v1/system/setting/"+key, adminTok, nil)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("GET /system/setting/%s 应返回 403，实际=%d body=%s", key, resp.StatusCode, string(body))
		}
		resp, body = doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/system/setting/"+key, adminTok, strings.NewReader(`{"value":{"hack":1}}`))
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("POST /system/setting/%s 应返回 403，实际=%d body=%s", key, resp.StatusCode, string(body))
		}
	}
}
