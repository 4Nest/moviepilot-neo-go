package cloudgdrive

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCloudGDrive_ResumableUpload308_PatchInPlace_EmptyFile(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	sessDir := filepath.Join(tmpDir, "sessions")

	// 构造 600 KiB 测试文件（ChunkSize=256 KiB -> 3 块：256K + 256K + 88K）
	payload := bytes.Repeat([]byte("GDRIVE-RESUMABLE-308-DATA-012345"), 19200) // 614,400 bytes
	localFile := filepath.Join(tmpDir, "Movie.2026.mkv")
	if err := os.WriteFile(localFile, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	wantSum := md5.Sum(payload)
	wantMD5 := hex.EncodeToString(wantSum[:])

	var (
		mu             sync.Mutex
		uploadedBuf    = make([]byte, len(payload))
		highestByte    = int64(-1)
		failChunk2Once atomic.Bool
		initCalls      atomic.Int32
		patchUsed      atomic.Bool
		existingID     string
		uploadedChunks int
	)
	failChunk2Once.Store(true)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
			mu.Lock()
			eid := existingID
			mu.Unlock()
			if eid != "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{
						{"id": eid, "name": "Movie.2026.mkv", "mimeType": "video/x-matroska", "size": "100", "parents": []string{"dir-movies"}},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"files": []any{}})

		case (r.Method == http.MethodPost || r.Method == http.MethodPatch) && strings.HasPrefix(r.URL.Path, "/upload/drive/v3/files"):
			initCalls.Add(1)
			if r.Method == http.MethodPatch {
				patchUsed.Store(true)
			}
			w.Header().Set("Location", srv.URL+"/resumable/sess-1")
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPut && r.URL.Path == "/resumable/sess-1":
			cr := r.Header.Get("Content-Range")
			// 308 进度探测：Content-Range: bytes */<total>
			if strings.HasPrefix(cr, "bytes */") {
				mu.Lock()
				hb := highestByte
				mu.Unlock()
				if hb >= 0 {
					w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", hb))
				}
				w.WriteHeader(http.StatusPermanentRedirect)
				return
			}
			// 解析 bytes start-end/total
			parts := strings.Split(strings.TrimPrefix(cr, "bytes "), "/")
			se := strings.Split(parts[0], "-")
			startB, _ := strconv.ParseInt(se[0], 10, 64)
			endB, _ := strconv.ParseInt(se[1], 10, 64)
			body, _ := io.ReadAll(r.Body)

			// 首次上传第 2 块（startB > 0）人为返回 503 中断，触发跨 Client 重建持久化 308 续传
			if startB > 0 && failChunk2Once.CompareAndSwap(true, false) {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": 400, "message": "simulated interruption"}})
				return
			}

			mu.Lock()
			copy(uploadedBuf[startB:endB+1], body)
			if endB > highestByte {
				highestByte = endB
			}
			uploadedChunks++
			eid := existingID
			mu.Unlock()

			if endB+1 >= int64(len(payload)) {
				fid := "fid-new-1"
				if eid != "" {
					fid = eid
				}
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":          fid,
					"name":        "Movie.2026.mkv",
					"mimeType":    "video/x-matroska",
					"size":        strconv.Itoa(len(payload)),
					"md5Checksum": wantMD5,
					"parents":     []string{"dir-movies"},
				})
				return
			}
			w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", endB))
			w.WriteHeader(http.StatusPermanentRedirect)

		case r.Method == http.MethodPost && r.URL.Path == "/drive/v3/files":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "fid-empty-1", "name": "Empty.srt", "size": "0", "parents": []string{"dir-movies"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	makeCli := func() *Client {
		c := NewClient(Config{
			APIBaseURL:      srv.URL,
			UploadBaseURL:   srv.URL,
			AllowAnyHost:    true,
			SessionDir:      sessDir,
			UploadChunkSize: 256 * 1024,
			APIQPS:          -1,
			UploadQPS:       -1,
		})
		c.SyncCredential(Credential{
			AuthMode:    AuthModeOAuth2,
			AccessToken: "at-upload",
			TokenExpiry: time.Now().Add(time.Hour).Unix(),
		})
		return c
	}

	parent := FileItem{FileID: "dir-movies", Path: "/Movies", IsDir: true}

	// 1. 首次上传在第 2 块中断，验证 sessionURI 已持久化到磁盘
	cli1 := makeCli()
	if _, err := cli1.UploadWithOptions(ctx, parent, localFile, "Movie.2026.mkv", UploadOptions{Overwrite: true}); err == nil {
		t.Fatal("expected first upload interrupted on chunk 2")
	}
	if _, err := os.Stat(filepath.Join(sessDir, "gdrive_resumable_sessions.json")); err != nil {
		t.Fatalf("expected persisted resumable session file on disk: %v", err)
	}

	// 2. 模拟进程重启新建 Client2，必须直接探测 308 偏移量从第 2 块零重复续传成功（initCalls 仍为 1！）
	cli2 := makeCli()
	res, err := cli2.UploadWithOptions(ctx, parent, localFile, "Movie.2026.mkv", UploadOptions{Overwrite: true})
	if err != nil {
		t.Fatalf("resumed upload failed: %v", err)
	}
	if !res.Resumed || res.FileID != "fid-new-1" || initCalls.Load() != 1 {
		t.Fatalf("expected 308 resumed upload without re-init: res=%+v initCalls=%d", res, initCalls.Load())
	}
	if !bytes.Equal(uploadedBuf, payload) {
		t.Fatal("reassembled uploaded bytes mismatch")
	}
	if uploadedChunks != 3 {
		t.Fatalf("expected exactly 3 total chunk transfers (zero re-upload of chunk 1), got %d", uploadedChunks)
	}

	// 3. 同名文件覆盖：Overwrite=false 必须报 ErrFileExists；Overwrite=true 必须走 PATCH 原地覆盖保持 FileID 不变
	mu.Lock()
	existingID = "fid-existing-99"
	highestByte = -1
	mu.Unlock()

	if _, err := cli2.UploadWithOptions(ctx, parent, localFile, "Movie.2026.mkv", UploadOptions{Overwrite: false}); !errors.Is(err, ErrFileExists) {
		t.Fatalf("expected ErrFileExists when Overwrite=false, got %v", err)
	}
	resPatch, err := cli2.UploadWithOptions(ctx, parent, localFile, "Movie.2026.mkv", UploadOptions{Overwrite: true})
	if err != nil || !resPatch.UpdatedInPlace || !patchUsed.Load() || resPatch.FileID != "fid-existing-99" {
		t.Fatalf("expected in-place PATCH preserving fileId=fid-existing-99, res=%+v patch=%v err=%v", resPatch, patchUsed.Load(), err)
	}

	// 4. 0 字节空文件正常上传
	emptyFile := filepath.Join(tmpDir, "Empty.srt")
	if err := os.WriteFile(emptyFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	resEmpty, err := cli2.UploadWithOptions(ctx, parent, emptyFile, "Empty.srt", UploadOptions{Overwrite: true})
	if err != nil || resEmpty.FileID != "fid-empty-1" || resEmpty.Size != 0 {
		t.Fatalf("empty file upload failed: res=%+v err=%v", resEmpty, err)
	}
}
