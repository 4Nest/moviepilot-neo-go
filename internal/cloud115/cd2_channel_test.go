package cloud115

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	cd2 "github.com/4Nest/moviepilot-neo-go/internal/cloud115/cd2"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// fakeCD2Backend 是 CD2Backend 的内存假实现，用于验证 115 通道的 CD2 分支。
type fakeCD2Backend struct {
	mu          sync.Mutex
	entries     map[string]CD2Entry
	listCalls   int
	seq         int
	directRaw   string
	directCalls int
	closed      bool
}

func newFakeCD2Backend() *fakeCD2Backend {
	return &fakeCD2Backend{
		entries: map[string]CD2Entry{
			"/": {ID: "root", Name: "/", Path: "/", IsDir: true},
		},
	}
}

func (f *fakeCD2Backend) nextID(prefix string) string {
	f.seq++
	return fmt.Sprintf("%s-%d", prefix, f.seq)
}

func (f *fakeCD2Backend) List(_ context.Context, cloudPath string) ([]CD2Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	dir := normalizeCloudPath(cloudPath, true)
	dir = strings.TrimSuffix(dir, "/")
	if dir == "" {
		dir = "/"
	}
	out := make([]CD2Entry, 0)
	for p, e := range f.entries {
		if p == dir || p == "/" {
			continue
		}
		parent := path.Dir(p)
		if parent == dir {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (f *fakeCD2Backend) Stat(_ context.Context, cloudPath string) (*CD2Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := normalizeCloudPath(cloudPath, false)
	if e, ok := f.entries[p]; ok {
		cp := e
		return &cp, nil
	}
	// 目录常带尾部 / 记录
	if e, ok := f.entries[p+"/"]; ok {
		cp := e
		cp.IsDir = true
		return &cp, nil
	}
	return nil, nil
}

func (f *fakeCD2Backend) CreateFolder(_ context.Context, parentPath, name string) (*CD2Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := normalizeCloudPath(path.Join(parentPath, name), false)
	if e, ok := f.entries[p]; ok {
		cp := e
		return &cp, nil
	}
	e := CD2Entry{ID: f.nextID("dir"), Name: name, Path: p, IsDir: true}
	f.entries[p] = e
	cp := e
	return &cp, nil
}

func (f *fakeCD2Backend) Rename(_ context.Context, cloudPath, newName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	old := normalizeCloudPath(cloudPath, false)
	e, ok := f.entries[old]
	if !ok {
		return fmt.Errorf("not found: %s", old)
	}
	delete(f.entries, old)
	newPath := normalizeCloudPath(path.Join(path.Dir(old), newName), false)
	e.Name = newName
	e.Path = newPath
	f.entries[newPath] = e
	return nil
}

func (f *fakeCD2Backend) moveOneLocked(old, destDir string) error {
	e, ok := f.entries[old]
	if !ok {
		return fmt.Errorf("not found: %s", old)
	}
	delete(f.entries, old)
	newPath := normalizeCloudPath(path.Join(destDir, path.Base(old)), false)
	e.Path = newPath
	f.entries[newPath] = e
	return nil
}

func (f *fakeCD2Backend) Move(_ context.Context, cloudPaths []string, destDir string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range cloudPaths {
		if err := f.moveOneLocked(normalizeCloudPath(p, false), destDir); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeCD2Backend) Copy(_ context.Context, cloudPaths []string, destDir string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range cloudPaths {
		old := normalizeCloudPath(p, false)
		e, ok := f.entries[old]
		if !ok {
			return fmt.Errorf("not found: %s", old)
		}
		newPath := normalizeCloudPath(path.Join(destDir, path.Base(old)), false)
		e.ID = f.nextID("copy")
		e.Path = newPath
		f.entries[newPath] = e
	}
	return nil
}

func (f *fakeCD2Backend) Delete(_ context.Context, cloudPaths []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range cloudPaths {
		del := normalizeCloudPath(p, false)
		for k := range f.entries {
			if k == del || strings.HasPrefix(k, del+"/") {
				delete(f.entries, k)
			}
		}
	}
	return nil
}

// DirectURL 返回预置的 CD2 HTTP static 地址（CD2 HTTP 直链通道）。
func (f *fakeCD2Backend) DirectURL(_ context.Context, cloudPath string) (string, time.Time, map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.directCalls++
	if strings.TrimSpace(f.directRaw) == "" {
		return "", time.Time{}, nil, fmt.Errorf("no direct url for %s", cloudPath)
	}
	return f.directRaw, time.Now().Add(20 * time.Minute), map[string]string{"X-Cd2-Test": "1"}, nil
}

func (f *fakeCD2Backend) PathByID(id string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for p, e := range f.entries {
		if e.ID == id {
			return p, true
		}
	}
	return "", false
}

func (f *fakeCD2Backend) RememberPath(id, cloudPath string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if e, ok := f.entries[normalizeCloudPath(cloudPath, false)]; ok {
		e.ID = id
		f.entries[normalizeCloudPath(cloudPath, false)] = e
	}
}

func (f *fakeCD2Backend) Close() error {
	f.closed = true
	return nil
}

func newCD2ChannelTestClient(t *testing.T, fb *fakeCD2Backend) *Client {
	t.Helper()
	cli := NewClient(Config{
		StorageSlug:     "u115",
		ChannelPriority: PriorityOpenAPIOnly,
		APIQPS:          100,
		DownURLQPS:      100,
	})
	cli.cd2Mu.Lock()
	cli.cd2 = fb
	cli.cd2Err = nil
	cli.cd2Config = CD2Config{Enabled: true, DirectLink: CD2DirectLinkCookie}
	cli.cd2Mu.Unlock()
	return cli
}

func TestCD2ChannelDirectoryAndFileOperations(t *testing.T) {
	ctx := context.Background()
	fb := newFakeCD2Backend()
	fb.entries["/媒体库"] = CD2Entry{ID: "dir-media", Name: "媒体库", Path: "/媒体库", IsDir: true}
	fb.entries["/媒体库/a.mkv"] = CD2Entry{ID: "file-a", Name: "a.mkv", Path: "/媒体库/a.mkv", Size: 1234, SHA1: "abcdef0123456789"}
	fb.entries["/dest"] = CD2Entry{ID: "dir-dest", Name: "dest", Path: "/dest", IsDir: true}
	cli := newCD2ChannelTestClient(t, fb)

	if !cli.CD2Enabled() {
		t.Fatal("CD2Enabled 应为 true")
	}

	items, err := cli.ListDir(ctx, domain.QoSP1Transfer, "0", "/")
	if err != nil {
		t.Fatalf("ListDir: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("ListDir 应返回 2 项，实际 %d", len(items))
	}
	var dirID string
	for _, it := range items {
		if it.Name == "媒体库" {
			dirID = it.FileID
			if !it.IsDir {
				t.Fatal("媒体库 应为目录")
			}
		}
		if it.Name == "a.mkv" && (it.FileID != "file-a" || it.Size != 1234 || it.SHA1 != "ABCDEF0123456789") {
			t.Fatalf("文件条目映射错误: %+v", it)
		}
	}
	if dirID != "dir-media" {
		t.Fatalf("目录 ID 未映射为 CD2 id: %q", dirID)
	}

	got, err := cli.GetItem(ctx, "/媒体库/a.mkv")
	if err != nil || got == nil || got.FileID != "file-a" || got.Size != 1234 {
		t.Fatalf("GetItem via CD2 失败: %+v err=%v", got, err)
	}

	info, err := cli.GetInfoByID(ctx, domain.QoSP2Backfill, "file-a")
	if err != nil || info == nil || info.FileName != "a.mkv" || info.FileID.String() != "file-a" {
		t.Fatalf("GetInfoByID via CD2 失败: %+v err=%v", info, err)
	}

	// EnsureFolder 应通过 CD2 CreateFolder 逐级建目录
	folder, err := cli.EnsureFolder(ctx, "/媒体库/新目录/子目录")
	if err != nil || folder == nil || !folder.IsDir {
		t.Fatalf("EnsureFolder via CD2 失败: %+v err=%v", folder, err)
	}
	if _, ok := fb.entries["/媒体库/新目录"]; !ok {
		t.Fatal("CD2 未创建中间目录")
	}
	if _, ok := fb.entries["/媒体库/新目录/子目录"]; !ok {
		t.Fatal("CD2 未创建最终目录")
	}

	// 改名：只给 file_id，验证通过 CD2 路径索引解析
	if err := cli.Rename(ctx, "file-a", "b.mkv"); err != nil {
		t.Fatalf("Rename via CD2: %v", err)
	}
	if _, ok := fb.entries["/媒体库/b.mkv"]; !ok {
		t.Fatal("CD2 改名未生效")
	}

	// 移动：file_id + dest cid，cdn 路径由 CD2 索引解析
	if err := cli.Move(ctx, []string{"file-a"}, "dir-dest"); err != nil {
		t.Fatalf("Move via CD2: %v", err)
	}
	if _, ok := fb.entries["/dest/b.mkv"]; !ok {
		t.Fatal("CD2 移动未生效")
	}

	// 删除：按 FileItem.Path
	if err := cli.Delete(ctx, FileItem{FileID: "file-a", Path: "/dest/b.mkv", IsDir: false}); err != nil {
		t.Fatalf("Delete via CD2: %v", err)
	}
	if _, ok := fb.entries["/dest/b.mkv"]; ok {
		t.Fatal("CD2 删除未生效")
	}

	// 批量删除按 ID
	fb.entries["/x.mkv"] = CD2Entry{ID: "file-x", Name: "x.mkv", Path: "/x.mkv", Size: 10}
	if _, err := cli.DeleteIDsWithResult(ctx, []string{"file-x"}); err != nil {
		t.Fatalf("DeleteIDsWithResult via CD2: %v", err)
	}
	if _, ok := fb.entries["/x.mkv"]; ok {
		t.Fatal("CD2 批量删除未生效")
	}
}

// TestCD2ChannelUploadAndAccountUseCookie：上传/秒传与账号容量都走 115 Cookie（不使用 CD2）。
func TestCD2ChannelUploadAndAccountUseCookie(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user/info" {
			http.NotFound(w, r)
			return
		}
		if !strings.Contains(r.Header.Get("Cookie"), "UID=1001_I1_1") {
			t.Errorf("Cookie 透传错误: %q", r.Header.Get("Cookie"))
		}
		w.Header().Set("Content-Type", "application/json")
		// 真实 115 webapi /user/info 的 data 是二次编码的 JSON 字符串
		_, _ = w.Write([]byte(`{"state":true,"data":"{\"user_id\":\"1001\",\"user_name\":\"tester\",\"vip_info\":{\"level_name\":\"VIP\",\"expire\":12345},\"rt_space_info\":{\"all_total\":{\"size\":1000,\"size_format\":\"1000B\"},\"all_remain\":{\"size\":600,\"size_format\":\"600B\"},\"all_use\":{\"size\":400,\"size_format\":\"400B\"}}}"}`))
	}))
	defer srv.Close()

	fb := newFakeCD2Backend()
	cli := NewClient(Config{
		StorageSlug:     "u115",
		WebAPIBaseURL:   srv.URL,
		ChannelPriority: PriorityOpenAPIOnly, // 即便优先级是 OpenAPI，CD2 模式下也须按 SA 走 Cookie
		APIQPS:          100,
		DownURLQPS:      100,
		Cookies: []CookieCredential{{
			ID:     "ck-test",
			App:    AppWeb,
			Cookie: "UID=1001_I1_1; CID=cid; SEID=seid;",
		}},
	})
	cli.cd2Mu.Lock()
	cli.cd2 = fb
	cli.cd2Err = nil
	cli.cd2Mu.Unlock()

	if !cli.shouldUseCookieUpload() {
		t.Fatal("CD2 模式下上传应固定走 115 Cookie")
	}

	acct, err := cli.AccountInfo(ctx)
	if err != nil {
		t.Fatalf("AccountInfo via Cookie: %v", err)
	}
	if acct.Total != 1000 || acct.Used != 400 || acct.Available != 600 {
		t.Fatalf("Cookie /user/info 空间解析不符: %+v", acct)
	}
	if acct.UserName != "tester" || acct.UserID != "1001" || acct.VIPLevel != "VIP" {
		t.Fatalf("Cookie /user/info 账号解析不符: %+v", acct)
	}
}

// TestCD2AccountInfoViaCookieTVSlot：只有 tv 端 Cookie 时，/user/info 只回手机号，空间需回退 /files/index_info?aid=1。
func TestCD2AccountInfoViaCookieTVSlot(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user/info":
			_, _ = w.Write([]byte(`{"state":true,"data":"180*****065"}`))
		case "/files/index_info":
			if r.URL.Query().Get("aid") != "1" {
				t.Errorf("index_info 应带 aid=1，实际 %q", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"state":true,"data":{"space_info":{"all_total":{"size":2000,"size_format":"2TB"},"all_remain":{"size":1500,"size_format":"1.5TB"},"all_use":{"size":500,"size_format":"500GB"}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	fb := newFakeCD2Backend()
	cli := NewClient(Config{
		StorageSlug:     "u115",
		WebAPIBaseURL:   srv.URL,
		ChannelPriority: PriorityCookieOnly,
		APIQPS:          100,
		DownURLQPS:      100,
		Cookies: []CookieCredential{{
			ID:     "ck-tv",
			App:    AppTV,
			Cookie: "UID=1001_A1_1; CID=cid; SEID=seid;",
		}},
	})
	cli.cd2Mu.Lock()
	cli.cd2 = fb
	cli.cd2Err = nil
	cli.cd2Config = CD2Config{Enabled: true, DirectLink: CD2DirectLinkCookie}
	cli.cd2Mu.Unlock()

	acct, err := cli.AccountInfo(ctx)
	if err != nil {
		t.Fatalf("tv Cookie AccountInfo: %v", err)
	}
	if acct.Total != 2000 || acct.Used != 500 || acct.Available != 1500 {
		t.Fatalf("index_info 空间解析不符: %+v", acct)
	}
	if acct.UserID != "1001" || acct.UserName != "180*****065" {
		t.Fatalf("账号信息解析不符: %+v", acct)
	}
}

// TestCD2ChannelDirectLinkUsesCD2Static：直链走 CD2 HTTP static 地址，不再走 115 Cookie pick_code。
func TestCD2ChannelDirectLinkUsesCD2Static(t *testing.T) {
	raw := cd2.BuildDownloadURL("127.0.0.1:19798", "/static/{SCHEME}/{HOST}/false/115open%2Fmovie.mkv?token=abc")
	want := "http://127.0.0.1:19798/static/http/127.0.0.1:19798/false/115open%2Fmovie.mkv?token=abc"
	if raw != want {
		t.Fatalf("BuildDownloadURL 不符: %q", raw)
	}

	fb := newFakeCD2Backend()
	fb.directRaw = raw
	cli := newCD2ChannelTestClient(t, fb)
	cli.cd2Mu.Lock()
	cli.cd2Config.DirectLink = CD2DirectLinkStatic
	cli.cd2Mu.Unlock()
	link, err := cli.ResolveDirectLink(context.Background(), domain.CloudLinkRequest{
		StorageSlug:  "u115",
		CloudPath:    "/movie.mkv",
		Priority:     domain.QoSP0Realtime,
		ForceRefresh: true,
	})
	if err != nil {
		t.Fatalf("CD2 直链解析失败: %v", err)
	}
	if link.Channel != "cd2" {
		t.Fatalf("直链通道应为 cd2，实际 %q", link.Channel)
	}
	if link.URL != want {
		t.Fatalf("直链 URL 不符: %q", link.URL)
	}
	if link.Headers["X-Cd2-Test"] != "1" {
		t.Fatalf("直链附加请求头丢失: %+v", link.Headers)
	}
}

// TestCD2DirectLinkDefaultUsesCookieCDN：默认直链模式必须走 115 Cookie 签发 CDN 直链（不经 NAS 上行），
// 不能悄悄落到 CD2 HTTP static。
func TestCD2DirectLinkDefaultUsesCookieCDN(t *testing.T) {
	fb := newFakeCD2Backend()
	fb.directRaw = "http://127.0.0.1:19798/static/x"
	cli := newCD2ChannelTestClient(t, fb)
	if cli.cd2DirectLinkStatic() {
		t.Fatal("默认直链模式不应是 CD2 HTTP static")
	}
	// 未配置任何 Cookie / pick_code：走 Cookie 直链解析应报未找到，而不是回退 CD2 static。
	if _, err := cli.ResolveDirectLink(context.Background(), domain.CloudLinkRequest{
		StorageSlug:  "u115",
		CloudPath:    "/movie.mkv",
		Priority:     domain.QoSP0Realtime,
		ForceRefresh: true,
	}); err == nil {
		t.Fatal("默认模式下应走 Cookie 直链解析并失败，不应返回 CD2 static 直链")
	}
	if fb.directCalls != 0 {
		t.Fatalf("默认模式不应调用 CD2 DirectURL，实际调用 %d 次", fb.directCalls)
	}
}

// TestCD2PickCodeViaCookie：CD2 不提供 pick_code，仍有旧 pick_code 链路需要时通过 Cookie 列目录补回。
func TestCD2PickCodeViaCookie(t *testing.T) {
	fb := newFakeCD2Backend()
	fb.entries["/媒体库"] = CD2Entry{ID: "dir-media", Name: "媒体库", Path: "/媒体库", IsDir: true}
	fb.entries["/媒体库/a.mkv"] = CD2Entry{ID: "file-a", Name: "a.mkv", Path: "/媒体库/a.mkv", Size: 123}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/files" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("cid") != "dir-media" {
			t.Errorf("Cookie 列目录 cid 应为 CD2 目录 id=dir-media，实际 %q", r.URL.Query().Get("cid"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":true,"data":[{"fid":"file-a","n":"a.mkv","pc":"pc-xyz","s":123,"ico":"mkv"}]}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:     "u115",
		WebAPIBaseURL:   srv.URL,
		APIQPS:          100,
		DownURLQPS:      100,
		ChannelPriority: PriorityCookieOnly,
		Cookies: []CookieCredential{{
			ID:     "ck-test",
			App:    AppWeb,
			Cookie: "UID=1001_I1_1; CID=cid; SEID=seid;",
		}},
	})
	cli.cd2Mu.Lock()
	cli.cd2 = fb
	cli.cd2Err = nil
	cli.cd2Mu.Unlock()

	if got := cli.pickCodeViaCookieForPath(context.Background(), "/媒体库/a.mkv"); got != "pc-xyz" {
		t.Fatalf("pick_code 补回应为 pc-xyz，实际 %q", got)
	}
}

// TestProbeCD2Validation：设置页「测试连接」的参数校验必须给出明确错误。
func TestProbeCD2Validation(t *testing.T) {
	if _, err := ProbeCD2(context.Background(), CD2Config{Addr: "", Token: "x"}); err == nil {
		t.Fatal("空地址应返回错误")
	}
	if _, err := ProbeCD2(context.Background(), CD2Config{Addr: "127.0.0.1:1", Token: ""}); err == nil {
		t.Fatal("空 Token 应返回错误")
	}
}
