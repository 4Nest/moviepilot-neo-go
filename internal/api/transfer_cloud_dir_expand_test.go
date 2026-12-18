package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func newMockCloud115ForDirExpand(t *testing.T) (*cloud115.Client, func()) {
	t.Helper()
	// 模拟 115 开放平台目录树：
	// /MediaVault/电视剧/日番/败犬女主太多了！(2024) {tmdb-241535} (dir_show)
	//   └── Season 1 (dir_s1)
	//         ├── 败犬女主太多了！ - S01E01 - 1080p.mkv (fid_e01)
	//         ├── 败犬女主太多了！ - S01E01 - 1080p.zh.ass (fid_e01_sub)
	//         ├── 败犬女主太多了！ - S01E02 - 1080p.mkv (fid_e02)
	//         └── NCOP01.mkv (fid_ncop，噪音应剔除)
	// /media/Anime/败犬女主太多了！.mkv (dir_broken_mkv，模拟已被旧 Bug 误改名成 .mkv 的真目录)
	//   └── Season 1 (dir_broken_s1)
	//         └── 败犬女主太多了！ - S01E01 - 1080p.mkv (fid_broken_e01)
	pathToItem := map[string]map[string]any{
		"/MediaVault/电视剧/日番/败犬女主太多了！(2024) {tmdb-241535}": {
			"file_id": "dir_show", "file_name": "败犬女主太多了！(2024) {tmdb-241535}", "file_category": "0", "size": 10240000000,
		},
		"/MediaVault/电视剧/日番/败犬女主太多了！(2024) {tmdb-241535}/Season 1": {
			"file_id": "dir_s1", "file_name": "Season 1", "file_category": "0", "size": 10240000000,
		},
		"/media/Anime/败犬女主太多了！.mkv": {
			"file_id": "dir_broken_mkv", "file_name": "败犬女主太多了！.mkv", "file_category": "0", "size": 1100000000,
		},
		"/media/Anime/败犬女主太多了！.mkv/Season 1": {
			"file_id": "dir_broken_s1", "file_name": "Season 1", "file_category": "0", "size": 1100000000,
		},
	}
	cidToChildren := map[string][]map[string]any{
		"dir_show": {
			{"fid": "dir_s1", "fn": "Season 1", "fc": "0", "fs": 0},
		},
		"dir_s1": {
			{"fid": "fid_e01", "fn": "败犬女主太多了！ - S01E01 - 1080p.mkv", "fc": "1", "fs": 1100000000},
			{"fid": "fid_e01_sub", "fn": "败犬女主太多了！ - S01E01 - 1080p.zh.ass", "fc": "1", "fs": 45000},
			{"fid": "fid_e02", "fn": "败犬女主太多了！ - S01E02 - 1080p.mkv", "fc": "1", "fs": 1400000000},
			{"fid": "fid_ncop", "fn": "NCOP01.mkv", "fc": "1", "fs": 50000000},
		},
		"dir_broken_mkv": {
			{"fid": "dir_broken_s1", "fn": "Season 1", "fc": "0", "fs": 0},
		},
		"dir_broken_s1": {
			{"fid": "fid_broken_e01", "fn": "败犬女主太多了！ - S01E01 - 1080p.mkv", "fc": "1", "fs": 1100000000},
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open/folder/get_info":
			_ = r.ParseForm()
			p := strings.TrimSpace(r.FormValue("path"))
			if p == "" {
				p = strings.TrimSpace(r.URL.Query().Get("path"))
			}
			if info, ok := pathToItem[p]; ok {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": true,
					"code":  0,
					"data":  info,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state":   false,
				"code":    404,
				"message": "not found",
			})
		case "/open/ufile/files":
			cid := strings.TrimSpace(r.URL.Query().Get("cid"))
			list := cidToChildren[cid]
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"code":  0,
				"count": len(list),
				"data":  list,
			})
		default:
			http.NotFound(w, r)
		}
	}))

	client := cloud115.NewClient(cloud115.Config{
		OpenAPIBaseURL: srv.URL,
		OpenAPI: cloud115.OpenAPICredential{
			AccessToken: "test_open_token",
		},
	})
	return client, srv.Close
}

func TestManualTransfer_Cloud115DirectoryRecursivelyExpandsInsteadOfRenamingDirToMKV(t *testing.T) {
	c115, closeMock := newMockCloud115ForDirExpand(t)
	defer closeMock()

	media := &domain.MediaInfo{
		Title:    "败犬女主太多了！",
		Year:     "2024",
		Type:     domain.MediaTypeTV,
		TMDBID:   241535,
		Category: "日番",
	}
	_, _, cloudExec, ts, tok := setupReorgE2EEnv(t, media, c115)
	defer ts.Close()

	// 1. 干跑预览：即使不传 type="dir" 只传 115 文件夹路径，也必须递归展开为 2 集正片视频（过滤 NCOP），绝不把目录当 .mkv
	respDry, dryBody := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", tok, map[string]any{
		"src_storage":    "u115",
		"target_storage": "u115",
		"dest_root":      "/media/Anime",
		"path":           "/MediaVault/电视剧/日番/败犬女主太多了！(2024) {tmdb-241535}",
		"dry_run":        true,
	})
	if respDry.StatusCode != http.StatusOK {
		t.Fatalf("dry_run 状态码异常: %d body=%s", respDry.StatusCode, string(dryBody))
	}
	var dryOut struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    struct {
			Items []struct {
				Src    string `json:"src"`
				Target string `json:"target"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(dryBody, &dryOut); err != nil {
		t.Fatalf("解析 dry_run 响应失败: %v", err)
	}
	if !dryOut.Success || len(dryOut.Data.Items) != 2 {
		t.Fatalf("云端整季目录 dry_run 应展开为 2 个正片视频（过滤 NCOP），实际=%+v raw=%s", dryOut, string(dryBody))
	}
	for _, it := range dryOut.Data.Items {
		if !strings.Contains(it.Src, "Season 1/") || !strings.HasSuffix(it.Src, ".mkv") {
			t.Fatalf("展开后的源路径必须是真实视频文件而非目录: %+v", it)
		}
		if !strings.Contains(it.Target, "S01E01") && !strings.Contains(it.Target, "S01E02") {
			t.Fatalf("目标文件名必须包含规范集号，不能是无集号的目录名.mkv: %+v", it)
		}
	}

	// 2. 真实执行整季云端整理：只改名并移动真实视频文件（fid_e01 / fid_e02）及伴生字幕（fid_e01_sub），绝不碰目录 ID dir_show / dir_s1
	respExec, execBody := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", tok, map[string]any{
		"src_storage":    "u115",
		"target_storage": "u115",
		"dest_root":      "/media/Anime",
		"fileitems": []map[string]any{
			{
				"storage": "u115",
				"path":    "/MediaVault/电视剧/日番/败犬女主太多了！(2024) {tmdb-241535}",
				"fileid":  "dir_show",
				"type":    "dir",
			},
		},
		"dry_run": false,
	})
	if respExec.StatusCode != http.StatusOK {
		t.Fatalf("执行整季整理失败: %d body=%s", respExec.StatusCode, string(execBody))
	}
	var execOut struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(execBody, &execOut)
	if !execOut.Success {
		t.Fatalf("云端整季整理应成功，实际=%+v raw=%s", execOut, string(execBody))
	}

	cloudExec.mu.Lock()
	renames := append([][2]string(nil), cloudExec.renameCalls...)
	moves := append([][2]string(nil), cloudExec.moveCalls...)
	cloudExec.mu.Unlock()

	seenFiles := map[string]bool{}
	for _, rc := range renames {
		if rc[0] == "dir_show" || rc[0] == "dir_s1" {
			t.Fatalf("严禁对云端文件夹执行改名操作: %+v", rc)
		}
		seenFiles[rc[0]] = true
	}
	for _, mc := range moves {
		if mc[0] == "dir_show" || mc[0] == "dir_s1" {
			t.Fatalf("严禁对云端文件夹执行单文件移动操作: %+v", mc)
		}
	}
	if !seenFiles["fid_e01"] || !seenFiles["fid_e02"] || !seenFiles["fid_e01_sub"] {
		t.Fatalf("应改名两集视频与伴生字幕，实际 renames=%+v", renames)
	}
	if seenFiles["fid_ncop"] {
		t.Fatalf("NCOP 噪音文件不得入库，实际 renames=%+v", renames)
	}

	// 3. 历史受害目录（路径名本身已被旧 Bug 改成了 *.mkv 但实为文件夹）：同样正确识别为目录并展开内部视频
	respBroken, brokenBody := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", tok, map[string]any{
		"src_storage":    "u115",
		"target_storage": "u115",
		"dest_root":      "/media/Anime",
		"path":           "/media/Anime/败犬女主太多了！.mkv",
		"dry_run":        true,
	})
	if respBroken.StatusCode != http.StatusOK {
		t.Fatalf("假 .mkv 目录 dry_run 异常: %d body=%s", respBroken.StatusCode, string(brokenBody))
	}
	var brokenOut struct {
		Success bool `json:"success"`
		Data    struct {
			Items []struct {
				Src string `json:"src"`
			} `json:"items"`
		} `json:"data"`
	}
	_ = json.Unmarshal(brokenBody, &brokenOut)
	if !brokenOut.Success || len(brokenOut.Data.Items) != 1 || !strings.Contains(brokenOut.Data.Items[0].Src, "Season 1/败犬女主太多了！ - S01E01") {
		t.Fatalf("假 .mkv 文件夹应被识别为目录并展开内部视频，实际=%+v raw=%s", brokenOut, string(brokenBody))
	}
}

func TestManualTransfer_BlocksUnexpandableCloudDirWithoutClient(t *testing.T) {
	media := &domain.MediaInfo{
		Title:  "JOJO的奇妙冒险",
		Year:   "2012",
		Type:   domain.MediaTypeTV,
		TMDBID: 45790,
	}
	// Cloud115=nil 模拟云盘未就绪/无客户端：传入无扩展名路径或显式 dir 必须直接拦截，绝不降级成 .mkv
	_, _, _, ts, tok := setupReorgE2EEnv(t, media, nil)
	defer ts.Close()

	resp, body := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", tok, map[string]any{
		"src_storage":    "u115",
		"target_storage": "u115",
		"dest_root":      "/media/Anime",
		"path":           "/MediaVault/电视剧/日番/JOJO的奇妙冒险 (2012) {tmdbid=45790}",
		"dry_run":        false,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码异常: %d body=%s", resp.StatusCode, string(body))
	}
	var out struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &out)
	if out.Success || !strings.Contains(out.Message, "已阻止按单文件整理") {
		t.Fatalf("无法展开云端目录时必须拦截，不得降级为单文件整理: %+v", out)
	}
}

type cloudDirGuardExec struct {
	renameCalled bool
	moveCalled   bool
}

func (e *cloudDirGuardExec) UploadToCloud(_ context.Context, _, _, _ string) (*chain.CloudUploadResult, error) {
	return nil, nil
}
func (e *cloudDirGuardExec) RenameCloudFile(_ context.Context, _, _, _ string) error {
	e.renameCalled = true
	return nil
}
func (e *cloudDirGuardExec) MoveCloudFile(_ context.Context, _, _, _ string) (*chain.CloudUploadResult, error) {
	e.moveCalled = true
	return nil, nil
}
func (e *cloudDirGuardExec) StatCloudPath(_ context.Context, _, _ string) (*chain.CloudFileStat, error) {
	return &chain.CloudFileStat{RemoteFileID: "dir_45790", IsDir: true}, nil
}
func (e *cloudDirGuardExec) DeleteCloudFile(_ context.Context, _, _, _ string, _ bool) error {
	return nil
}

func TestTransferChain_CloudMoveBlocksCloudDirectory(t *testing.T) {
	exec := &cloudDirGuardExec{}
	tc := chain.NewTransferChain(chain.TransferChainDeps{
		CloudExec: exec,
	})
	rel, rerr := domain.NewMediaRelPath("日番/JOJO的奇妙冒险 (2012) {tmdb-45790}/Season 01/JOJO的奇妙冒险.mkv")
	if rerr != nil {
		t.Fatal(rerr)
	}
	_, err := tc.Execute(context.Background(), chain.TransferTask{
		Mode:            chain.TransferModeCloud115Move,
		SrcStorage:      "u115",
		SrcPath:         "/MediaVault/电视剧/日番/JOJO的奇妙冒险 (2012) {tmdbid=45790}",
		SrcRemoteFileID: "dir_45790",
		DestStorage:     "u115",
		StorageSlug:     "u115",
		DestRoot:        "/media/Anime",
		MediaRelPath:    rel,
	})
	if err == nil || !strings.Contains(err.Error(), "文件夹") {
		t.Fatalf("TransferChain 云端单文件移动遇到云端目录必须拦截，实际 err=%v", err)
	}
	if exec.renameCalled || exec.moveCalled {
		t.Fatalf("拦截后严禁调用 RenameCloudFile/MoveCloudFile: rename=%v move=%v", exec.renameCalled, exec.moveCalled)
	}
}

func TestTransferChain_LocalMoveBlocksPlainLocalDir(t *testing.T) {
	tmpDir := t.TempDir()
	plainDir := filepath.Join(tmpDir, "JOJO的奇妙冒险 (2012)")
	if err := os.MkdirAll(plainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	localExec := &reorgAPILocalExec{}
	tc := chain.NewTransferChain(chain.TransferChainDeps{
		LocalExec: localExec,
	})
	rel, err := domain.NewMediaRelPath("日番/JOJO的奇妙冒险 (2012)/Season 01/JOJO的奇妙冒险.mkv")
	if err != nil {
		t.Fatal(err)
	}
	_, err = tc.Execute(context.Background(), chain.TransferTask{
		Mode:         chain.TransferModeLocalMove,
		SrcStorage:   "local",
		SrcPath:      plainDir,
		DestStorage:  "local",
		DestRoot:     filepath.Join(tmpDir, "library"),
		MediaRelPath: rel,
	})
	if err == nil || !strings.Contains(err.Error(), "普通目录") {
		t.Fatalf("TransferChain 本地整理遇到非 BDMV 普通目录必须拦截，实际 err=%v", err)
	}
	if _, statErr := os.Stat(plainDir); statErr != nil {
		t.Fatalf("拦截后源目录必须保持原样未被移动: %v", statErr)
	}
}

func TestTransferNamePreview_AutoDetectsLocalPlainDir(t *testing.T) {
	media := &domain.MediaInfo{
		Title:  "败犬女主太多了！",
		Year:   "2024",
		Type:   domain.MediaTypeTV,
		TMDBID: 241535,
	}
	tmpDir, _, _, ts, tok := setupReorgE2EEnv(t, media, nil)
	defer ts.Close()

	plainDir := filepath.Join(tmpDir, "downloads", "败犬女主太多了！(2024)")
	if err := os.MkdirAll(plainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/transfer/name?path="+url.QueryEscape(plainDir), nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Success bool `json:"success"`
		Data    struct {
			Name  string `json:"name"`
			IsDir bool   `json:"is_dir"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if !out.Success || !out.Data.IsDir || strings.HasSuffix(strings.ToLower(out.Data.Name), ".mkv") {
		t.Fatalf("本地普通目录预览未显式传 is_dir 时也应自动识别为目录且不附带 .mkv，实际=%+v", out)
	}
}
