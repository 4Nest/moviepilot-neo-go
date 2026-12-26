package cloud139

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func batch0PlusTestAuth(now time.Time) string {
	expMs := now.Add(30 * 24 * time.Hour).UnixMilli()
	raw := "Basic:13800138000:tokpart|a|b|" + strconv.FormatInt(expMs, 10)
	return base64.StdEncoding.EncodeToString([]byte(raw))
}

// TestBatch0Plus_H10R2101_SyncCredentialRootAndAPIHostInvalidatesCache 验证 H10-R21-01：
// 1. 仅变更 RootID 时 SyncCredential 必须同时递增 credGen 与调用 InvalidateCache()，
//    EnsureFolder 绝不命中旧根的 45s dirCache；
// 2. 仅变更 APIHost 时 SyncCredential 同样必须调用 InvalidateCache()；
// 3. 结合 RootID 维度隔离 dirCache，防止在途旧根请求滞后回填污染新根缓存。
func TestBatch0Plus_H10R2101_SyncCredentialRootAndAPIHostInvalidatesCache(t *testing.T) {
	ctx := context.Background()
	var listCalls atomic.Int32

	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/file/list" {
			http.NotFound(w, r)
			return
		}
		listCalls.Add(1)
		var req struct {
			ParentFileID string `json:"parentFileId"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.ParentFileID {
		case "ROOT_OLD_111":
			_, _ = w.Write([]byte(`{"success":true,"code":"0","data":{"items":[{"fileId":"movies-in-old-root","name":"Movies","type":"folder"}]}}`))
		case "ROOT_NEW_222":
			_, _ = w.Write([]byte(`{"success":true,"code":"0","data":{"items":[{"fileId":"movies-in-new-root","name":"Movies","type":"folder"}]}}`))
		default:
			_, _ = w.Write([]byte(`{"success":true,"code":"0","data":{"items":[]}}`))
		}
	}))
	defer srv1.Close()

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/file/list" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"code":"0","data":{"items":[{"fileId":"movies-in-host2","name":"Movies","type":"folder"}]}}`))
	}))
	defer srv2.Close()

	authStr := batch0PlusTestAuth(time.Now())
	c := NewClient(Config{
		StorageSlug:        "u139",
		AllowAnyHost:       true,
		MinRequestInterval: -1,
		HTTPClient:         srv1.Client(),
	})

	c.SyncCredential(Credential{
		Authorization: authStr,
		Mode:          ModePersonalNew,
		RootID:        "ROOT_OLD_111",
		APIHost:       srv1.URL,
	})

	// 首次 EnsureFolder 命中 ROOT_OLD_111 并建立 45s dirCache
	oldDir, err := c.EnsureFolder(ctx, "/Movies")
	if err != nil {
		t.Fatalf("旧根 EnsureFolder 失败: %v", err)
	}
	if oldDir.FileID != "movies-in-old-root" {
		t.Fatalf("旧根预期 movies-in-old-root，实际=%q", oldDir.FileID)
	}
	if _, hit := c.cachedDirItems("/"); !hit {
		t.Fatal("旧根首次列目录后应命中 dirCache")
	}

	credGenBefore := c.credGen
	cacheGenBefore := c.snapshotCacheGen()

	// 1. 仅热更新 RootID（Authorization/Mode/APIHost 均不变）
	c.SyncCredential(Credential{
		Authorization: authStr,
		Mode:          ModePersonalNew,
		RootID:        "ROOT_NEW_222",
		APIHost:       srv1.URL,
	})
	if c.credGen == credGenBefore {
		t.Fatal("RootID 变更应递增 credGen")
	}
	if c.snapshotCacheGen() == cacheGenBefore {
		t.Fatal("RootID 变更必须触发 InvalidateCache 递增 cacheGen")
	}
	if _, hit := c.cachedDirItems("/"); hit {
		t.Fatal("RootID 变更后旧根 dirCache 必须立即清空")
	}

	// EnsureFolder 必须向新根回源并返回新根目录 ID，绝不返回旧根 FileID
	newDir, err := c.EnsureFolder(ctx, "/Movies")
	if err != nil {
		t.Fatalf("新根 EnsureFolder 失败: %v", err)
	}
	if newDir.FileID != "movies-in-new-root" {
		t.Fatalf("切换 RootID 后预期 movies-in-new-root，实际=%q", newDir.FileID)
	}

	// 2. 纵深防御：即使滞后的旧根在途请求携带当前 cacheGen 回填旧根快照，也必须被 RootID 校验丢弃
	curGen := c.snapshotCacheGen()
	c.cacheDirListingIfGenForRoot("ROOT_OLD_111", "/", []FileItem{
		{Storage: "u139", FileID: "stale-old-root-dir", Name: "Movies", Path: "/Movies", IsDir: true},
	}, curGen)
	gotAfterStaleWrite, err := c.EnsureFolder(ctx, "/Movies")
	if err != nil {
		t.Fatalf("EnsureFolder after stale write failed: %v", err)
	}
	if gotAfterStaleWrite.FileID != "movies-in-new-root" {
		t.Fatalf("旧根滞后回填不得污染新根缓存，实际=%q", gotAfterStaleWrite.FileID)
	}
	// 即使缓存内存在异根条目，按新 RootID 查询也绝不可命中
	c.cacheMu.Lock()
	c.dirCache["/"] = dirCacheEntry{
		rootID:    "ROOT_OLD_111",
		items:     []FileItem{{Storage: "u139", FileID: "wrong-root", Name: "Movies", Path: "/Movies", IsDir: true}},
		expiresAt: time.Now().Add(time.Minute),
	}
	c.cacheMu.Unlock()
	if _, hit := c.cachedDirItemsForRoot("ROOT_NEW_222", "/"); hit {
		t.Fatal("cachedDirItemsForRoot 绝不可命中其他 RootID 的缓存条目")
	}

	// 3. 仅变更 APIHost（Authorization/Mode/RootID 均不变）：必须同步失效缓存并命中新主机
	cacheGenBeforeHost := c.snapshotCacheGen()
	c.SyncCredential(Credential{
		Authorization: authStr,
		Mode:          ModePersonalNew,
		RootID:        "ROOT_NEW_222",
		APIHost:       srv2.URL,
	})
	if c.snapshotCacheGen() == cacheGenBeforeHost {
		t.Fatal("APIHost 变更必须触发 InvalidateCache 递增 cacheGen")
	}
	host2Dir, err := c.EnsureFolder(ctx, "/Movies")
	if err != nil {
		t.Fatalf("切换 APIHost 后 EnsureFolder 失败: %v", err)
	}
	if host2Dir.FileID != "movies-in-host2" {
		t.Fatalf("切换 APIHost 后预期 movies-in-host2，实际=%q", host2Dir.FileID)
	}
}
