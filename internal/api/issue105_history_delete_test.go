package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

func TestIssue105HistoryTransferDeleteFilesAndLogs(t *testing.T) {
	env := newGroup2TestEnv(t)
	defer env.cleanup()
	ctx := context.Background()

	tmp := t.TempDir()
	dlDir := filepath.Join(tmp, "downloads")
	mediaDir := filepath.Join(tmp, "media", "TV", "Sample Drama (2025)", "Season 01")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Case 1: Query 参数 deletesrc=true&deletedest=true 删除本地源与媒体库目标文件并打日志
	src1 := filepath.Join(dlDir, "Sample.Drama.S01E01-TestGroup.mkv")
	dest1 := filepath.Join(mediaDir, "Sample Drama - S01E01.mkv")
	if err := os.WriteFile(src1, []byte("src1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest1, []byte("dest1"), 0o644); err != nil {
		t.Fatal(err)
	}
	res1, err := env.db.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, status, date) VALUES (?, 'local', ?, 'local', 'copy', '电视剧', 'Sample Drama', 90001, ?, '2026-12-18 12:00:00')`,
		src1, dest1, true)
	if err != nil {
		t.Fatalf("insert history 1: %v", err)
	}
	id1, _ := res1.LastInsertId()

	resp, body := doAuthedJSON(t, http.MethodDelete, env.ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(id1, 10)+"&deletesrc=true&deletedest=true", env.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, string(body))
	}
	var delOut1 struct {
		Success bool `json:"success"`
		Data    struct {
			SrcDeleted  bool `json:"src_deleted"`
			DestDeleted bool `json:"dest_deleted"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &delOut1); err != nil {
		t.Fatalf("decode resp1: %v", err)
	}
	if !delOut1.Success || !delOut1.Data.SrcDeleted || !delOut1.Data.DestDeleted {
		t.Fatalf("期望成功删除源和目标文件，实际=%s", string(body))
	}
	if _, err := os.Stat(src1); !os.IsNotExist(err) {
		t.Fatalf("源文件应已删除: %v", err)
	}
	if _, err := os.Stat(dest1); !os.IsNotExist(err) {
		t.Fatalf("媒体库文件应已删除: %v", err)
	}

	// 验证系统日志接口中包含文件删除日志
	_, logBody := doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/system/logging?domain=transfer&length=20", env.token, nil)
	if !strings.Contains(string(logBody), "已删除本地源文件") || !strings.Contains(string(logBody), "已删除本地媒体库文件") {
		t.Fatalf("缺少文件删除日志，实际日志:\n%s", string(logBody))
	}

	// Case 2: JSON body 传参删除
	src2 := filepath.Join(dlDir, "Sample.Drama.S01E02-TestGroup.mkv")
	dest2 := filepath.Join(mediaDir, "Sample Drama - S01E02.mkv")
	if err := os.WriteFile(src2, []byte("src2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest2, []byte("dest2"), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := env.db.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, status, date) VALUES (?, 'local', ?, 'local', 'copy', '电视剧', 'Sample Drama', 90001, ?, '2026-12-18 12:05:00')`,
		src2, dest2, true)
	if err != nil {
		t.Fatalf("insert history 2: %v", err)
	}
	id2, _ := res2.LastInsertId()

	reqBody, _ := json.Marshal(map[string]any{
		"id":         id2,
		"deletesrc":  true,
		"deletedest": true,
	})
	req, _ := http.NewRequest(http.MethodDelete, env.ts.URL+"/api/v1/history/transfer", bytes.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer "+env.token)
	req.Header.Set("Content-Type", "application/json")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("delete with body: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("body delete status=%d", resp2.StatusCode)
	}
	if _, err := os.Stat(src2); !os.IsNotExist(err) {
		t.Fatalf("JSON body 模式源文件应已删除: %v", err)
	}
	if _, err := os.Stat(dest2); !os.IsNotExist(err) {
		t.Fatalf("JSON body 模式目标文件应已删除: %v", err)
	}

	// Case 3: 当删除文件失败（例如目标指向受保护配置根目录）时，不得假成功删库，且返回明确错误
	if err := env.db.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"download_path": dlDir,
			"library_path":  mediaDir,
		},
	}); err != nil {
		t.Fatal(err)
	}
	res3, err := env.db.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, status, date) VALUES (?, 'local', ?, 'local', 'copy', '电视剧', 'Sample Drama', 90001, ?, '2026-12-18 12:10:00')`,
		dlDir, mediaDir, true)
	if err != nil {
		t.Fatal(err)
	}
	id3, _ := res3.LastInsertId()

	resp3, body3 := doAuthedJSON(t, http.MethodDelete, env.ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(id3, 10)+"&deletesrc=true&deletedest=true", env.token, nil)
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp3.StatusCode, string(body3))
	}
	var failOut struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body3, &failOut)
	if failOut.Success || !strings.Contains(failOut.Message, "拒绝删除") {
		t.Fatalf("删除受保护根目录时应返回失败与明确原因，实际=%s", string(body3))
	}
}

func TestIssue105SnapshotSQLPostgresRebind(t *testing.T) {
	pg := &db.DB{Dialect: db.DialectPostgres}
	raw := `SELECT COALESCE(t.src,''), COALESCE(CAST(t.src_fileitem AS TEXT),'') FROM transferhistory t LEFT JOIN strm_record s ON s.transfer_id = t.id WHERE t.id = ? LIMIT 1`
	rebound := pg.Rebind(raw)
	if !strings.Contains(rebound, "WHERE t.id = $1 LIMIT 1") {
		t.Fatalf("PG rebind 异常: %s", rebound)
	}
}
