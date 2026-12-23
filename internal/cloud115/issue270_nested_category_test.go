package cloud115

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestIssue270_EnsureFolder_SplitsNestedCategoryIntoSingleSegments(t *testing.T) {
	var (
		mu             sync.Mutex
		createdNames   []string
		foldersByPath  = map[string]string{"/Media": "10"}
		foldersByID    = map[string]string{"10": "/Media"}
		nextID         = 100
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open/folder/get_info":
			_ = r.ParseForm()
			p := r.FormValue("path")
			mu.Lock()
			fid, ok := foldersByPath[p]
			mu.Unlock()
			if !ok {
				_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0, "data": map[string]any{}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"code":  0,
				"data": map[string]any{
					"file_id":       fid,
					"file_name":     path.Base(p),
					"file_category": "0",
				},
			})
		case "/open/folder/add":
			_ = r.ParseForm()
			pid := r.FormValue("pid")
			name := r.FormValue("file_name")
			if strings.ContainsAny(name, `/\`) {
				t.Errorf("云盘 mkdir API 绝不能收到含斜杠的目录名: %q", name)
			}
			mu.Lock()
			createdNames = append(createdNames, name)
			parentPath := foldersByID[pid]
			if parentPath == "" {
				parentPath = "/"
			}
			full := path.Join(parentPath, name)
			nextID++
			fid := fmt.Sprintf("%d", nextID)
			foldersByPath[full] = fid
			foldersByID[fid] = full
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0, "data": map[string]any{"file_id": fid}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		APIQPS:         100,
		DownURLQPS:     100,
		OpenAPI: OpenAPICredential{
			AccessToken: "tok",
			RefreshTime: time.Now().Unix(),
			ExpiresIn:   3600,
		},
	})
	defer cli.Close()

	dir, err := cli.EnsureFolder(context.Background(), "/Media/剧集/华语剧集/Example Show (2025)/Season 1")
	if err != nil || dir == nil {
		t.Fatalf("EnsureFolder 多级分类目录失败: err=%v dir=%+v", err, dir)
	}
	wantCreated := []string{"剧集", "华语剧集", "Example Show (2025)", "Season 1"}
	mu.Lock()
	gotCreated := append([]string(nil), createdNames...)
	mu.Unlock()
	if !reflect.DeepEqual(gotCreated, wantCreated) {
		t.Fatalf("云盘逐级建目录顺序偏差: got %v, want %v", gotCreated, wantCreated)
	}
}
