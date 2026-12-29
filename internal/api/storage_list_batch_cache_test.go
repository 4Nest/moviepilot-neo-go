package api

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/cloudguangya"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

// countingSQLiteState 记录通过 WritePool 发起的写事务与独立 Exec 次数，并支持按批次注入错误或取消 ctx。
type countingSQLiteState struct {
	mu          sync.Mutex
	beginTxCnt  atomic.Int64
	execCnt     atomic.Int64
	prepareCnt  atomic.Int64
	failOnTx    int64 // >0 时在第 N 次 BeginTx 返回 errInjected
	errInjected error
	onBeginTx   func(n int64)
}

func (st *countingSQLiteState) reset() {
	st.beginTxCnt.Store(0)
	st.execCnt.Store(0)
	st.prepareCnt.Store(0)
	st.mu.Lock()
	st.failOnTx = 0
	st.errInjected = nil
	st.onBeginTx = nil
	st.mu.Unlock()
}

func (st *countingSQLiteState) setFailOnTx(n int64, err error) {
	st.mu.Lock()
	st.failOnTx = n
	st.errInjected = err
	st.mu.Unlock()
}

func (st *countingSQLiteState) setOnBeginTx(fn func(n int64)) {
	st.mu.Lock()
	st.onBeginTx = fn
	st.mu.Unlock()
}

var (
	countingDriverOnce sync.Once
	countingRegistryMu sync.Mutex
	countingStates     = map[string]*countingSQLiteState{}
)

type countingDriver struct {
	base driver.Driver
}

func (d *countingDriver) Open(name string) (driver.Conn, error) {
	countingRegistryMu.Lock()
	st := countingStates[name]
	countingRegistryMu.Unlock()
	// DSN 格式：<id>|<real-sqlite-dsn>
	idx := bytes.IndexByte([]byte(name), '|')
	realDSN := name
	if idx >= 0 {
		realDSN = name[idx+1:]
	}
	rawConn, err := d.base.Open(realDSN)
	if err != nil {
		return nil, err
	}
	return &countingConn{Conn: rawConn, state: st}, nil
}

type countingConn struct {
	driver.Conn
	state *countingSQLiteState
}

func (c *countingConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if c.state != nil {
		n := c.state.beginTxCnt.Add(1)
		c.state.mu.Lock()
		failAt := c.state.failOnTx
		failErr := c.state.errInjected
		cb := c.state.onBeginTx
		c.state.mu.Unlock()
		if cb != nil {
			cb(n)
		}
		if failAt > 0 && n == failAt {
			if failErr == nil {
				failErr = errors.New("injected batch tx error")
			}
			return nil, failErr
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if btx, ok := c.Conn.(driver.ConnBeginTx); ok {
		return btx.BeginTx(ctx, opts)
	}
	return c.Conn.Begin()
}

func (c *countingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.state != nil {
		c.state.execCnt.Add(1)
	}
	if ec, ok := c.Conn.(driver.ExecerContext); ok {
		return ec.ExecContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func (c *countingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if c.state != nil {
		c.state.prepareCnt.Add(1)
	}
	if pc, ok := c.Conn.(driver.ConnPrepareContext); ok {
		return pc.PrepareContext(ctx, query)
	}
	return c.Conn.Prepare(query)
}

func openCountingWriteDB(t *testing.T, name string) (*db.DB, *countingSQLiteState) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), name+".db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	countingDriverOnce.Do(func() {
		baseDB, oerr := sql.Open("sqlite", ":memory:")
		if oerr != nil {
			panic(oerr)
		}
		baseDrv := baseDB.Driver()
		_ = baseDB.Close()
		sql.Register("sqlite-counting-test", &countingDriver{base: baseDrv})
	})

	st := &countingSQLiteState{}
	dsnKey := fmt.Sprintf("%s-%d|file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_txlock=immediate", name, time.Now().UnixNano(), dbPath)
	countingRegistryMu.Lock()
	countingStates[dsnKey] = st
	countingRegistryMu.Unlock()

	writePool, err := sql.Open("sqlite-counting-test", dsnKey)
	if err != nil {
		_ = database.Close()
		t.Fatalf("open counting pool: %v", err)
	}
	writePool.SetMaxOpenConns(1)
	writePool.SetMaxIdleConns(1)

	origWritePool := database.WritePool
	database.WritePool = writePool
	t.Cleanup(func() {
		_ = writePool.Close()
		_ = origWritePool.Close()
		_ = database.ReadPool.Close()
		countingRegistryMu.Lock()
		delete(countingStates, dsnKey)
		countingRegistryMu.Unlock()
	})
	return database, st
}

func TestHandleStorageList_BatchCloudFileCacheUpsert_Guangya(t *testing.T) {
	ctx := context.Background()
	database, counter := openCountingWriteDB(t, "guangya_batch")

	const totalValid = 620
	var (
		mu             sync.Mutex
		upstreamCalls  atomic.Int32
		renamedFirst   bool
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/userres/v1/file/get_file_list" {
			http.NotFound(w, r)
			return
		}
		upstreamCalls.Add(1)
		var body struct {
			Page     int `json:"page"`
			PageSize int `json:"pageSize"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		renamed := renamedFirst
		mu.Unlock()

		// 构造 620 条有效记录（GY-13 协议层已拒绝缺少 fileId 的异常条目）
		all := make([]map[string]any, 0, totalValid)
		for i := 0; i < totalValid; i++ {
			name := fmt.Sprintf("gy_file_%04d.mkv", i)
			size := int64(1000 + i)
			if i == 0 && renamed {
				name = "gy_file_0000_renamed.mkv"
				size = 99999
			}
			all = append(all, map[string]any{
				"fileId":   fmt.Sprintf("gy-fid-%04d", i),
				"parentId": "",
				"fileName": name,
				"fileSize": size,
				"resType":  1,
				"utime":    int64(1735400000 + i),
			})
		}

		start := body.Page * body.PageSize
		if start >= len(all) {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success", "data": map[string]any{"total": len(all), "list": []any{}}})
			return
		}
		end := start + body.PageSize
		if end > len(all) {
			end = len(all)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0, "msg": "success",
			"data": map[string]any{"total": len(all), "list": all[start:end]},
		})
	}))
	defer upstream.Close()

	gyCli := cloudguangya.NewClient(cloudguangya.Config{
		APIBaseURL:   upstream.URL,
		HTTPClient:   upstream.Client(),
		AllowAnyHost: true,
	})
	gyCli.SyncCredential(cloudguangya.Credential{AccessToken: "tok", RefreshToken: "rt"})

	srv := NewServer(Dependencies{DB: database, CloudGuangya: gyCli})

	callList := func(reqCtx context.Context) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/storage/list", bytes.NewBufferString(`{"storage":"guangya","path":"/"}`))
		req = req.WithContext(reqCtx)
		rec := httptest.NewRecorder()
		srv.handleStorageList(rec, req)
		return rec
	}

	// 1. 首次入库：620 条有效项分 2 批（500 + 120），0 次单条 Exec
	counter.reset()
	rec := callList(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("first list failed: %d %s", rec.Code, rec.Body.String())
	}
	var gotItems []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &gotItems); err != nil || len(gotItems) != totalValid {
		t.Fatalf("expected %d items in HTTP response, got len=%d err=%v", totalValid, len(gotItems), err)
	}
	if counter.execCnt.Load() != 0 {
		t.Fatalf("expected 0 standalone Exec calls, got %d", counter.execCnt.Load())
	}
	if counter.beginTxCnt.Load() != 2 {
		t.Fatalf("expected 2 batch transactions for 620 records, got %d", counter.beginTxCnt.Load())
	}
	firstRec, err := database.GetCloudFileCacheByID(ctx, "guangya", "gy-fid-0000")
	if err != nil || firstRec == nil || firstRec.CloudPath != "/gy_file_0000.mkv" || firstRec.FileSize != 1000 {
		t.Fatalf("unexpected first cached record: rec=%+v err=%v", firstRec, err)
	}
	firstUpdatedAt := firstRec.UpdatedAt
	lastRec, err := database.GetCloudFileCacheByID(ctx, "guangya", "gy-fid-0619")
	if err != nil || lastRec == nil || lastRec.CloudPath != "/gy_file_0619.mkv" {
		t.Fatalf("unexpected last cached record: rec=%+v err=%v", lastRec, err)
	}

	// 2. 重复打开（命中光鸭内存缓存、记录不变）：上游 0 次调用、DB 仅 2 批事务、未变化记录 updated_at 不改写
	callsBefore := upstreamCalls.Load()
	counter.reset()
	time.Sleep(15 * time.Millisecond)
	rec2 := callList(ctx)
	if rec2.Code != http.StatusOK {
		t.Fatalf("repeat list failed: %d", rec2.Code)
	}
	if upstreamCalls.Load() != callsBefore {
		t.Fatalf("expected guangya dir cache hit (0 upstream calls), got +%d", upstreamCalls.Load()-callsBefore)
	}
	if counter.execCnt.Load() != 0 || counter.beginTxCnt.Load() != 2 {
		t.Fatalf("expected repeat list to batch in 2 tx with 0 standalone exec, got tx=%d exec=%d", counter.beginTxCnt.Load(), counter.execCnt.Load())
	}
	unchangedRec, _ := database.GetCloudFileCacheByID(ctx, "guangya", "gy-fid-0000")
	if unchangedRec == nil || !unchangedRec.UpdatedAt.Equal(firstUpdatedAt) {
		t.Fatalf("expected unchanged record updated_at preserved (%v), got %+v", firstUpdatedAt, unchangedRec)
	}

	// 3. 改名更新：失效内存缓存并改名后重新列表
	mu.Lock()
	renamedFirst = true
	mu.Unlock()
	gyCli.InvalidateCache()
	counter.reset()
	rec3 := callList(ctx)
	if rec3.Code != http.StatusOK {
		t.Fatalf("renamed list failed: %d", rec3.Code)
	}
	renamedRec, err := database.GetCloudFileCacheByID(ctx, "guangya", "gy-fid-0000")
	if err != nil || renamedRec == nil || renamedRec.CloudPath != "/gy_file_0000_renamed.mkv" || renamedRec.FileSize != 99999 {
		t.Fatalf("expected renamed record updated in DB, got rec=%+v err=%v", renamedRec, err)
	}

	// 4. 批次写失败（第 1 批注入失败 & 第 2 批注入失败）：均不得影响目录列表返回
	for _, failTx := range []int64{1, 2} {
		counter.reset()
		counter.setFailOnTx(failTx, errors.New("simulated sqlite busy"))
		recFail := callList(ctx)
		if recFail.Code != http.StatusOK {
			t.Fatalf("batch failure on tx %d broke HTTP status: %d %s", failTx, recFail.Code, recFail.Body.String())
		}
		var listResp []map[string]any
		if err := json.Unmarshal(recFail.Body.Bytes(), &listResp); err != nil || len(listResp) != totalValid {
			t.Fatalf("batch failure on tx %d broke directory items: len=%d err=%v", failTx, len(listResp), err)
		}
	}

	// 4b. 未解析父路径的非根 fileid 严禁回写 cloud_file_cache（0 次写 DB）
	counter.reset()
	reqUnresolved := httptest.NewRequest(http.MethodPost, "/api/v1/storage/list", bytes.NewBufferString(`{"storage":"guangya","fileid":"orphan-dir-gy"}`))
	recUnresolved := httptest.NewRecorder()
	srv.handleStorageList(recUnresolved, reqUnresolved)
	if recUnresolved.Code != http.StatusOK || counter.beginTxCnt.Load() != 0 || counter.execCnt.Load() != 0 {
		t.Fatalf("expected 0 DB writes for unresolved guangya parent path, got code=%d tx=%d exec=%d", recUnresolved.Code, counter.beginTxCnt.Load(), counter.execCnt.Load())
	}

	// 5. ctx 取消：第 1 批开始后取消 ctx，中止第 2 批且不报错崩溃
	cancelCtx, cancel := context.WithCancel(ctx)
	counter.reset()
	counter.setOnBeginTx(func(n int64) {
		if n == 1 {
			cancel()
		}
	})
	recCancel := callList(cancelCtx)
	if recCancel.Code != http.StatusOK {
		t.Fatalf("cancel during cache flush broke response: %d", recCancel.Code)
	}
	if counter.beginTxCnt.Load() > 1 {
		t.Fatalf("expected second batch skipped after ctx cancel, got beginTx=%d", counter.beginTxCnt.Load())
	}
}

func TestHandleStorageList_BatchCloudFileCacheUpsert_U139(t *testing.T) {
	ctx := context.Background()
	database, counter := openCountingWriteDB(t, "u139_batch")

	const totalValid = 560
	var (
		mu      sync.Mutex
		renamed bool
	)
	var mockSrv *httptest.Server
	mockSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/route":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"routePolicyList": []map[string]any{{"modName": "personal", "httpsUrl": mockSrv.URL + "/hcy"}},
				},
			})
		case "/hcy/file/list":
			mu.Lock()
			isRenamed := renamed
			mu.Unlock()
			items := make([]map[string]any, 0, totalValid)
			for i := 0; i < totalValid; i++ {
				name := fmt.Sprintf("c139_%04d.mkv", i)
				size := int64(2048 + i)
				if i == 0 && isRenamed {
					name = "c139_0000_v2.mkv"
					size = 88888
				}
				items = append(items, map[string]any{
					"fileId":       fmt.Sprintf("f139-%04d", i),
					"parentFileId": "/",
					"name":         name,
					"type":         "file",
					"size":         size,
					"contentHash":  fmt.Sprintf("sha256-%04d", i),
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data":    map[string]any{"items": items, "nextPageCursor": nil},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockSrv.Close()

	c139 := cloud139.NewClient(cloud139.Config{
		MinRequestInterval: -1,
		RoutePolicyURL:     mockSrv.URL + "/route",
		AllowAnyHost:       true,
	})
	c139.SyncCredential(cloud139.Credential{
		Authorization: makeTestCloud139Auth("13800138000", time.Now().Add(30*24*time.Hour)),
		Mode:          cloud139.ModePersonalNew,
	})
	srv := NewServer(Dependencies{DB: database, Cloud139: c139})

	callList := func(reqCtx context.Context) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/storage/list", bytes.NewBufferString(`{"storage":"u139","path":"/"}`))
		req = req.WithContext(reqCtx)
		rec := httptest.NewRecorder()
		srv.handleStorageList(rec, req)
		return rec
	}

	// 1. 首次入库：560 有效条 -> 2 批事务，0 次独立 Exec，保留 SHA256->SHA1 字段映射
	counter.reset()
	rec := callList(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("u139 list failed: %d %s", rec.Code, rec.Body.String())
	}
	if counter.execCnt.Load() != 0 || counter.beginTxCnt.Load() != 2 {
		t.Fatalf("expected u139 batch 2 tx & 0 standalone exec, got tx=%d exec=%d", counter.beginTxCnt.Load(), counter.execCnt.Load())
	}
	r0, err := database.GetCloudFileCacheByID(ctx, "u139", "f139-0000")
	if err != nil || r0 == nil || r0.CloudPath != "/c139_0000.mkv" || r0.SHA1 != "sha256-0000" || r0.FileSize != 2048 {
		t.Fatalf("unexpected u139 cached record: rec=%+v err=%v", r0, err)
	}
	firstTS := r0.UpdatedAt

	// 2. 重复打开（记录不变）
	counter.reset()
	time.Sleep(15 * time.Millisecond)
	rec2 := callList(ctx)
	if rec2.Code != http.StatusOK || counter.beginTxCnt.Load() != 2 || counter.execCnt.Load() != 0 {
		t.Fatalf("u139 repeat list unexpected: code=%d tx=%d exec=%d", rec2.Code, counter.beginTxCnt.Load(), counter.execCnt.Load())
	}
	r0Repeat, _ := database.GetCloudFileCacheByID(ctx, "u139", "f139-0000")
	if r0Repeat == nil || !r0Repeat.UpdatedAt.Equal(firstTS) {
		t.Fatalf("expected u139 unchanged record updated_at preserved")
	}

	// 3. 改名更新
	mu.Lock()
	renamed = true
	mu.Unlock()
	c139.InvalidateCache()
	rec3 := callList(ctx)
	if rec3.Code != http.StatusOK {
		t.Fatalf("u139 renamed list failed: %d", rec3.Code)
	}
	r0Updated, _ := database.GetCloudFileCacheByID(ctx, "u139", "f139-0000")
	if r0Updated == nil || r0Updated.CloudPath != "/c139_0000_v2.mkv" || r0Updated.FileSize != 88888 {
		t.Fatalf("expected u139 renamed record updated, got %+v", r0Updated)
	}

	// 4. 批次写失败不影响目录列表返回
	counter.reset()
	counter.setFailOnTx(1, errors.New("u139 db write failed"))
	recFail := callList(ctx)
	if recFail.Code != http.StatusOK {
		t.Fatalf("u139 batch failure broke HTTP response: %d", recFail.Code)
	}
	var got []map[string]any
	if err := json.Unmarshal(recFail.Body.Bytes(), &got); err != nil || len(got) != totalValid {
		t.Fatalf("u139 batch failure broke response items: len=%d err=%v", len(got), err)
	}

	// 5. 未能解析父路径的非根 fileid 严禁回写 cloud_file_cache（0 次写 DB）
	counter.reset()
	reqUnresolved := httptest.NewRequest(http.MethodPost, "/api/v1/storage/list", bytes.NewBufferString(`{"storage":"u139","fileid":"orphan-dir-139"}`))
	recUnresolved := httptest.NewRecorder()
	srv.handleStorageList(recUnresolved, reqUnresolved)
	if recUnresolved.Code != http.StatusOK || counter.beginTxCnt.Load() != 0 || counter.execCnt.Load() != 0 {
		t.Fatalf("expected 0 DB writes for unresolved u139 parent path, got code=%d tx=%d exec=%d", recUnresolved.Code, counter.beginTxCnt.Load(), counter.execCnt.Load())
	}

	// 6. ctx 取消时中止后续批次
	cancelCtx, cancel := context.WithCancel(ctx)
	counter.reset()
	counter.setOnBeginTx(func(n int64) {
		if n == 1 {
			cancel()
		}
	})
	recCancel := callList(cancelCtx)
	if recCancel.Code != http.StatusOK || counter.beginTxCnt.Load() > 1 {
		t.Fatalf("u139 cancel expected <=1 tx and 200, got code=%d tx=%d", recCancel.Code, counter.beginTxCnt.Load())
	}
}

func TestHandleStorageList_BatchCloudFileCacheUpsert_U115(t *testing.T) {
	ctx := context.Background()
	database, counter := openCountingWriteDB(t, "u115_batch")

	const totalValid = 580
	var (
		mu      sync.Mutex
		renamed bool
	)
	u115Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/open/ufile/files" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("offset") != "0" {
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0, "data": []any{}})
			return
		}
		mu.Lock()
		isRenamed := renamed
		mu.Unlock()
		entries := make([]map[string]any, 0, totalValid+1)
		for i := 0; i < totalValid; i++ {
			name := fmt.Sprintf("u115_%04d.mkv", i)
			size := int64(4096 + i)
			if i == 0 && isRenamed {
				name = "u115_0000_renamed.mkv"
				size = 77777
			}
			entries = append(entries, map[string]any{
				"fid":  fmt.Sprintf("%d", 300000+i),
				"fn":   name,
				"fc":   "1",
				"fs":   size,
				"ico":  "mkv",
				"upt":  int64(1735400000 + i),
				"pc":   fmt.Sprintf("pc%04d", i),
				"sha1": fmt.Sprintf("SHA1-%04d", i),
			})
		}
		// 异常空 fid 条目跳过入库
		entries = append(entries, map[string]any{"fid": "", "fn": "empty_fid.mkv", "fc": "1", "fs": 10, "pc": "pcx"})
		_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0, "data": entries})
	}))
	defer u115Srv.Close()

	c115 := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: u115Srv.URL,
		APIQPS:         1000,
		DownURLQPS:     1000,
		OpenAPI: cloud115.OpenAPICredential{
			AccessToken: "test-115-tok",
			ExpiresIn:   7200,
			RefreshTime: time.Now().Unix(),
		},
	})
	srv := NewServer(Dependencies{DB: database, Cloud115: c115})

	callList := func(reqCtx context.Context, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/storage/list", bytes.NewBufferString(body))
		req = req.WithContext(reqCtx)
		rec := httptest.NewRecorder()
		srv.handleStorageList(rec, req)
		return rec
	}

	// 1. 首次入库：580 有效条 -> 2 批事务，0 次独立 Exec，保留 PickCode / SHA1 / ParentCID
	counter.reset()
	rec := callList(ctx, `{"storage":"u115","path":"/"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("u115 list failed: %d %s", rec.Code, rec.Body.String())
	}
	if counter.execCnt.Load() != 0 || counter.beginTxCnt.Load() != 2 {
		t.Fatalf("expected u115 batch 2 tx & 0 standalone exec, got tx=%d exec=%d", counter.beginTxCnt.Load(), counter.execCnt.Load())
	}
	r0, err := database.GetCloudFileCacheByID(ctx, "u115", "300000")
	if err != nil || r0 == nil || r0.CloudPath != "/u115_0000.mkv" || r0.PickCode != "pc0000" || r0.SHA1 != "SHA1-0000" || r0.ParentCID != "0" {
		t.Fatalf("unexpected u115 cached record: rec=%+v err=%v", r0, err)
	}
	firstTS := r0.UpdatedAt

	// 2. 重复打开（记录不变）：保持批量事务且 updated_at 不变
	counter.reset()
	time.Sleep(15 * time.Millisecond)
	rec2 := callList(ctx, `{"storage":"u115","path":"/"}`)
	if rec2.Code != http.StatusOK || counter.beginTxCnt.Load() != 2 || counter.execCnt.Load() != 0 {
		t.Fatalf("u115 repeat list unexpected: code=%d tx=%d exec=%d", rec2.Code, counter.beginTxCnt.Load(), counter.execCnt.Load())
	}
	r0Repeat, _ := database.GetCloudFileCacheByID(ctx, "u115", "300000")
	if r0Repeat == nil || !r0Repeat.UpdatedAt.Equal(firstTS) {
		t.Fatalf("expected u115 unchanged record updated_at preserved")
	}

	// 3. 改名更新
	mu.Lock()
	renamed = true
	mu.Unlock()
	rec3 := callList(ctx, `{"storage":"u115","path":"/"}`)
	if rec3.Code != http.StatusOK {
		t.Fatalf("u115 renamed list failed: %d", rec3.Code)
	}
	r0Updated, _ := database.GetCloudFileCacheByID(ctx, "u115", "300000")
	if r0Updated == nil || r0Updated.CloudPath != "/u115_0000_renamed.mkv" || r0Updated.FileSize != 77777 {
		t.Fatalf("expected u115 renamed record updated, got %+v", r0Updated)
	}

	// 4. 批次写失败不影响列表返回
	counter.reset()
	counter.setFailOnTx(2, errors.New("u115 batch 2 failed"))
	recFail := callList(ctx, `{"storage":"u115","path":"/"}`)
	if recFail.Code != http.StatusOK {
		t.Fatalf("u115 batch failure broke HTTP response: %d", recFail.Code)
	}
	var got []map[string]any
	if err := json.Unmarshal(recFail.Body.Bytes(), &got); err != nil || len(got) != totalValid+1 {
		t.Fatalf("u115 batch failure broke response items: len=%d err=%v", len(got), err)
	}

	// 5. 未能解析父路径的非根 fileid（无 path 且无缓存）严禁写入 cloud_file_cache
	counter.reset()
	recUnresolved := callList(ctx, `{"storage":"u115","fileid":"999999"}`)
	if recUnresolved.Code != http.StatusOK {
		t.Fatalf("u115 unresolved parent list failed: %d", recUnresolved.Code)
	}
	if counter.beginTxCnt.Load() != 0 || counter.execCnt.Load() != 0 {
		t.Fatalf("expected 0 DB writes when parent path unresolved, got tx=%d exec=%d", counter.beginTxCnt.Load(), counter.execCnt.Load())
	}

	// 6. ctx 取消时中止后续批次
	cancelCtx, cancel := context.WithCancel(ctx)
	counter.reset()
	counter.setOnBeginTx(func(n int64) {
		if n == 1 {
			cancel()
		}
	})
	recCancel := callList(cancelCtx, `{"storage":"u115","path":"/"}`)
	if recCancel.Code != http.StatusOK || counter.beginTxCnt.Load() > 1 {
		t.Fatalf("u115 cancel expected <=1 tx and 200, got code=%d tx=%d", recCancel.Code, counter.beginTxCnt.Load())
	}
}
