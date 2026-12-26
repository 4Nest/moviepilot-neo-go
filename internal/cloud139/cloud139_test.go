package cloud139

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func makeTestAuth(phone string, exp time.Time) string {
	raw := fmt.Sprintf("web:%s:tokA|tokB|tokC|%d", phone, exp.UnixMilli())
	return base64.StdEncoding.EncodeToString([]byte(raw))
}

func TestMobileSignAndAuthParse(t *testing.T) {
	sig1 := MobileSign(`{"parentFileId":"/","name":"电影 (2024) + & !"}`, "2026-12-15 12:00:00", "0123456789abcdef")
	sig2 := MobileSign(`{"parentFileId":"/","name":"电影 (2024) + & !"}`, "2026-12-15 12:00:00", "0123456789abcdef")
	if len(sig1) != 32 || sig1 != sig2 || sig1 != strings.ToUpper(sig1) {
		t.Fatalf("unexpected MobileSign result: %q", sig1)
	}

	exp := time.Now().Add(30 * 24 * time.Hour).Truncate(time.Millisecond)
	auth := "Basic " + makeTestAuth("13800138000", exp)
	prefix, phone, token, expMs, err := ParseAuthorization(auth)
	if err != nil {
		t.Fatalf("ParseAuthorization failed: %v", err)
	}
	if prefix != "web" || phone != "13800138000" || !strings.HasPrefix(token, "tokA|") || expMs != exp.UnixMilli() {
		t.Fatalf("unexpected parsed fields: %s %s %s %d", prefix, phone, token, expMs)
	}
	if got := MaskPhone(phone); got != "138****8000" {
		t.Fatalf("MaskPhone mismatch: got %q", got)
	}
}

func TestValidateHosts(t *testing.T) {
	if _, err := ValidateAPIHost("https://personal-kd-njs.yun.139.com/hcy", false); err != nil {
		t.Fatalf("expected valid 139 host: %v", err)
	}
	if _, err := ValidateAPIHost("http://personal-kd-njs.yun.139.com/hcy", false); err == nil {
		t.Fatalf("expected http host rejected")
	}
	if _, err := ValidateAPIHost("https://127.0.0.1/hcy", false); err == nil {
		t.Fatalf("expected loopback host rejected")
	}
	if err := ValidateUploadURL("https://eos.cmecloud.cn/part1", false); err != nil {
		t.Fatalf("expected valid upload host: %v", err)
	}
	if err := ValidateUploadURL("https://evil.example.com/part1", false); err == nil {
		t.Fatalf("expected untrusted upload host rejected")
	}
}

func TestClientPersonalNewFullLifecycle(t *testing.T) {
	var (
		refreshCalls atomic.Int32
		routeCalls   atomic.Int32
		putBody      []byte
		renamedTo    string
		movedTo      string
		trashedIDs   []string
	)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/refresh":
			refreshCalls.Add(1)
			newExp := time.Now().Add(45 * 24 * time.Hour).UnixMilli()
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprintf(w, `<root><return>0</return><token>newA|newB|newC|%d</token></root>`, newExp)
			return
		case "/upload/part1":
			putBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
			return
		}

		// 所有 JSON API 必须携带合法的 Mcloud-Sign 与 Authorization
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Basic ") {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		signHdr := r.Header.Get("Mcloud-Sign")
		if len(strings.Split(signHdr, ",")) != 3 {
			http.Error(w, "missing sign", http.StatusBadRequest)
			return
		}
		var reqBody map[string]any
		_ = json.NewDecoder(r.Body).Decode(&reqBody)
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/route":
			routeCalls.Add(1)
			_ = json.NewEncoder(w).Encode(object{
				"success": true,
				"data": object{
					"routePolicyList": []object{
						{"modName": "personal", "httpsUrl": srv.URL + "/hcy"},
					},
				},
			})
		case "/quota":
			_ = json.NewEncoder(w).Encode(object{
				"success": true,
				"data": object{
					"diskSize":     1048576, // 1 TB in MB
					"freeDiskSize": 524288,  // 512 GB in MB
				},
			})
		case "/hcy/file/list":
			pid := strVal(reqBody["parentFileId"])
			pageInfo := objVal(reqBody["pageInfo"])
			cursor := strVal(pageInfo["pageCursor"])
			if pid == "/" && cursor == "" {
				_ = json.NewEncoder(w).Encode(object{
					"success": true,
					"data": object{
						"items": []object{
							{"fileId": "dir-media", "name": "media", "type": "folder", "updatedAt": "2026-12-15T10:00:00+08:00"},
						},
						"nextPageCursor": "cur-2",
					},
				})
			} else if pid == "/" && cursor == "cur-2" {
				_ = json.NewEncoder(w).Encode(object{
					"success": true,
					"data": object{
						"items": []object{
							{"fileId": "file-top", "name": "demo.mkv", "type": "file", "size": 1024, "updatedAt": "2026-12-15T10:00:00+08:00"},
						},
						"nextPageCursor": nil,
					},
				})
			} else if pid == "dir-media" {
				_ = json.NewEncoder(w).Encode(object{
					"success": true,
					"data": object{
						"items": []object{
							{"fileId": "dir-movies", "name": "Movies", "type": "folder"},
						},
						"nextPageCursor": nil,
					},
				})
			} else {
				_ = json.NewEncoder(w).Encode(object{
					"success": true,
					"data": object{
						"items":          []object{},
						"nextPageCursor": nil,
					},
				})
			}
		case "/hcy/file/create":
			if strVal(reqBody["type"]) == "folder" {
				_ = json.NewEncoder(w).Encode(object{
					"success": true,
					"data": object{
						"fileId": "dir-created",
						"name":   strVal(reqBody["name"]),
					},
				})
				return
			}
			// 模拟秒传与分片上传两种分支
			if strVal(reqBody["name"]) == "rapid.mkv" {
				_ = json.NewEncoder(w).Encode(object{
					"success": true,
					"data": object{
						"fileId":      "file-rapid-1",
						"name":        "rapid.mkv",
						"rapidUpload": true,
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(object{
				"success": true,
				"data": object{
					"fileId":      "file-up-1",
					"name":        strVal(reqBody["name"]),
					"uploadId":    "up-session-1",
					"rapidUpload": false,
					"partInfos": []object{
						{"partNumber": 1, "uploadUrl": srv.URL + "/upload/part1"},
					},
				},
			})
		case "/hcy/file/complete":
			_ = json.NewEncoder(w).Encode(object{"success": true, "data": object{"fileId": strVal(reqBody["fileId"])}})
		case "/hcy/file/getDownloadUrl":
			_ = json.NewEncoder(w).Encode(object{
				"success": true,
				"data": object{
					"url":       "https://origin.139.com/video.mkv",
					"cdnSwitch": true,
					"cdnUrl":    "https://cdn.139.com/video.mkv?Expires=1999999999",
				},
			})
		case "/hcy/file/update":
			if len(reqBody) != 2 {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(object{"success": false, "code": "400", "message": "请求参数不合法: 仅允许 fileId 与 fileName"})
				return
			}
			if _, hasOldName := reqBody["name"]; hasOldName {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(object{"success": false, "code": "400", "message": "请求参数不合法: 不应包含 name"})
				return
			}
			if _, hasDesc := reqBody["description"]; hasDesc {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(object{"success": false, "code": "400", "message": "请求参数不合法: 不应包含 description"})
				return
			}
			if strVal(reqBody["fileId"]) == "" || strVal(reqBody["fileName"]) == "" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(object{"success": false, "code": "400", "message": "请求参数不合法: 缺少 fileId 或 fileName"})
				return
			}
			renamedTo = strVal(reqBody["fileName"])
			_ = json.NewEncoder(w).Encode(object{"success": true, "data": object{}})
		case "/hcy/file/batchMove":
			movedTo = strVal(reqBody["toParentFileId"])
			_ = json.NewEncoder(w).Encode(object{"success": true, "data": object{}})
		case "/hcy/recyclebin/batchTrash":
			for _, x := range arrVal(reqBody["fileIds"]) {
				trashedIDs = append(trashedIDs, strVal(x))
			}
			_ = json.NewEncoder(w).Encode(object{"success": true, "data": object{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var persistedCred Credential
	cli := NewClient(Config{
		MinRequestInterval: -1,
		AuthRefreshURL:     srv.URL + "/auth/refresh",
		RoutePolicyURL:     srv.URL + "/route",
		QuotaURL:           srv.URL + "/quota",
		AllowAnyHost:       true,
		OnCredentialUpdate: func(c Credential) {
			persistedCred = c
		},
	})
	// 5 天后过期 -> 应自动触发提前续期
	cli.SyncCredential(Credential{
		Authorization: makeTestAuth("13900139000", time.Now().Add(5*24*time.Hour)),
		Mode:          ModePersonalNew,
	})

	ctx := context.Background()
	quota, err := cli.Quota(ctx)
	if err != nil {
		t.Fatalf("Quota failed: %v", err)
	}
	if refreshCalls.Load() != 1 || routeCalls.Load() != 1 {
		t.Fatalf("expected 1 refresh & 1 route call, got %d & %d", refreshCalls.Load(), routeCalls.Load())
	}
	if persistedCred.APIHost != srv.URL+"/hcy" || !strings.Contains(persistedCred.Phone, "13900139000") {
		t.Fatalf("expected persisted updated credential, got %+v", persistedCred)
	}
	if quota.Total != 1048576*1024*1024 || quota.Available != 524288*1024*1024 {
		t.Fatalf("unexpected quota: %+v", quota)
	}

	// 多页列目录（含 cur-2 -> null）
	items, err := cli.ListDir(ctx, "/", "/")
	if err != nil || len(items) != 2 {
		t.Fatalf("ListDir failed: len=%d err=%v", len(items), err)
	}
	// 路径解析
	moviesDir, err := cli.GetItemStrict(ctx, "/media/Movies")
	if err != nil || moviesDir.FileID != "dir-movies" {
		t.Fatalf("GetItemStrict failed: %+v err=%v", moviesDir, err)
	}
	// 创建子目录
	subDir, err := cli.EnsureFolder(ctx, "/media/Movies/Action")
	if err != nil || subDir.FileID != "dir-created" {
		t.Fatalf("EnsureFolder failed: %+v err=%v", subDir, err)
	}

	// 直链解析（优先 cdnUrl）
	link, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{
		StorageSlug:  "u139",
		RemoteFileID: "file-top",
	})
	if err != nil || !strings.HasPrefix(link.URL, "https://cdn.139.com/video.mkv") {
		t.Fatalf("ResolveDirectLink failed: %+v err=%v", link, err)
	}

	// 准备本地测试文件测试秒传 + RapidOnly + 真实分片上传
	tmpDir := t.TempDir()
	sampleData := []byte("moviepilot-cloud139-upload-payload")
	samplePath := filepath.Join(tmpDir, "test.mkv")
	if err := os.WriteFile(samplePath, sampleData, 0o644); err != nil {
		t.Fatal(err)
	}
	wantHash := sha256.Sum256(sampleData)

	rapidRes, err := cli.UploadWithOptions(ctx, *moviesDir, samplePath, "rapid.mkv", UploadOptions{})
	if err != nil || !rapidRes.Rapid || rapidRes.Item == nil || rapidRes.Item.FileID != "file-rapid-1" {
		t.Fatalf("rapid upload failed: %+v err=%v", rapidRes, err)
	}
	rapidOnlyRes, err := cli.UploadWithOptions(ctx, *moviesDir, samplePath, "normal.mkv", UploadOptions{RapidOnly: true})
	if err != nil || !rapidOnlyRes.NeedUpload {
		t.Fatalf("rapid-only miss expected NeedUpload=true, got %+v err=%v", rapidOnlyRes, err)
	}
	if len(trashedIDs) != 1 || trashedIDs[0] != "file-up-1" {
		t.Fatalf("rapid-only miss expected orphan session cleanup via batchTrash, got trashedIDs=%v", trashedIDs)
	}
	trashedIDs = nil
	upRes, err := cli.UploadWithOptions(ctx, *moviesDir, samplePath, "normal.mkv", UploadOptions{})
	if err != nil || upRes.Rapid || upRes.Item == nil || upRes.Item.FileID != "file-up-1" {
		t.Fatalf("normal upload failed: %+v err=%v", upRes, err)
	}
	if !bytes.Equal(putBody, sampleData) || upRes.FileSHA256 != hex.EncodeToString(wantHash[:]) {
		t.Fatalf("uploaded payload or sha256 mismatch")
	}

	// 重命名（文件与目录）、移动、移入回收站
	if err := cli.Rename(ctx, "file-up-1", "renamed.mkv", false); err != nil || renamedTo != "renamed.mkv" {
		t.Fatalf("Rename file failed: renamedTo=%q err=%v", renamedTo, err)
	}
	if err := cli.Rename(ctx, "dir-created", "ActionRenamed", true); err != nil || renamedTo != "ActionRenamed" {
		t.Fatalf("Rename folder failed: renamedTo=%q err=%v", renamedTo, err)
	}
	if err := cli.Move(ctx, []string{"file-up-1"}, "dir-created"); err != nil || movedTo != "dir-created" {
		t.Fatalf("Move failed: movedTo=%q err=%v", movedTo, err)
	}
	if err := cli.Trash(ctx, []string{"file-up-1"}, false); err != nil || len(trashedIDs) != 1 || trashedIDs[0] != "file-up-1" {
		t.Fatalf("Trash failed: ids=%v err=%v", trashedIDs, err)
	}
}

func TestClientRefreshFailureNonBlockingAndHotReloadNoOverwrite(t *testing.T) {
	var (
		refreshCalls atomic.Int32
		refreshGate  = make(chan struct{})
		refreshStart = make(chan struct{}, 1)
		failRefresh  atomic.Bool
	)
	failRefresh.Store(true)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/refresh":
			refreshCalls.Add(1)
			if failRefresh.Load() {
				http.Error(w, "upstream temporary error", http.StatusBadGateway)
				return
			}
			select {
			case refreshStart <- struct{}{}:
			default:
			}
			<-refreshGate
			newExp := time.Now().Add(45 * 24 * time.Hour).UnixMilli()
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprintf(w, `<root><return>0</return><token>oldA|oldB|oldC|%d</token></root>`, newExp)
		case "/route":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(object{
				"success": true,
				"data": object{
					"routePolicyList": []object{
						{"modName": "personal", "httpsUrl": srv.URL + "/hcy"},
					},
				},
			})
		case "/quota":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(object{
				"success": true,
				"data":    object{"diskSize": 1024, "freeDiskSize": 512},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var persistCount atomic.Int32
	cli := NewClient(Config{
		MinRequestInterval: -1,
		AuthRefreshURL:     srv.URL + "/auth/refresh",
		RoutePolicyURL:     srv.URL + "/route",
		QuotaURL:           srv.URL + "/quota",
		AllowAnyHost:       true,
		OnCredentialUpdate: func(Credential) {
			persistCount.Add(1)
		},
	})

	// 1. 临期（未过期）凭据续期接口返回 502 时，不得阻断业务且进入冷却不重复刷续期接口
	expSoon := time.Now().Add(5 * 24 * time.Hour)
	cli.SyncCredential(Credential{
		Authorization: makeTestAuth("13800000001", expSoon),
		Mode:          ModePersonalNew,
	})
	if _, err := cli.Quota(context.Background()); err != nil {
		t.Fatalf("未过期凭据提前续期失败不应阻断 Quota 业务: %v", err)
	}
	if _, err := cli.Quota(context.Background()); err != nil {
		t.Fatalf("冷却期内二次 Quota 失败: %v", err)
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("提前续期失败后应进入退避冷却仅调用 1 次，实际=%d", got)
	}

	// 2. 并发热重载竞态：ensureReady 正在为账号 A 续期期间，外部 SyncCredential 切换至账号 B，
	// 账号 A 的旧续期完成后绝不能覆盖账号 B 凭据，也不得将旧账号持久化写回 DB。
	failRefresh.Store(false)
	oldAuth := makeTestAuth("13800000002", expSoon)
	newAuth := makeTestAuth("13999999999", time.Now().Add(60*24*time.Hour))
	cli.SyncCredential(Credential{Authorization: oldAuth, Mode: ModePersonalNew})
	beforePersist := persistCount.Load()

	done := make(chan error, 1)
	go func() {
		_, err := cli.Quota(context.Background())
		done <- err
	}()
	<-refreshStart
	// 在续期进行中热切换到新账号 B
	cli.SyncCredential(Credential{Authorization: newAuth, Mode: ModePersonalNew, APIHost: srv.URL + "/hcy"})
	close(refreshGate)
	if err := <-done; err != nil {
		t.Fatalf("热切换期间并发 Quota 失败: %v", err)
	}
	snap := cli.SnapshotCredential()
	if snap.Authorization != newAuth || snap.Phone != "13999999999" {
		t.Fatalf("旧续期结果不得覆盖 SyncCredential 注入的新凭据，实际=%+v", snap)
	}
	if persistCount.Load() != beforePersist {
		t.Fatalf("被替换掉的旧凭据续期结果不得触发持久化回调")
	}
}
