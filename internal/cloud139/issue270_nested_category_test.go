package cloud139

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestIssue270_EnsureFolder_SplitsNestedCategoryIntoSingleSegments(t *testing.T) {
	var (
		mu           sync.Mutex
		createdNames []string
		nextID       = 10
	)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reqBody map[string]any
		_ = json.NewDecoder(r.Body).Decode(&reqBody)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/route":
			_ = json.NewEncoder(w).Encode(object{
				"success": true,
				"data": object{
					"routePolicyList": []object{
						{"modName": "personal", "httpsUrl": srv.URL + "/hcy"},
					},
				},
			})
		case "/hcy/file/list":
			_ = json.NewEncoder(w).Encode(object{
				"success": true,
				"data": object{
					"items":          []object{},
					"nextPageCursor": nil,
				},
			})
		case "/hcy/file/create":
			name := strVal(reqBody["name"])
			if strings.ContainsAny(name, `/\`) {
				t.Errorf("cloud139 建目录接口绝不能收到含斜杠的单段名称: %q", name)
			}
			mu.Lock()
			createdNames = append(createdNames, name)
			nextID++
			fid := fmt.Sprintf("dir-%d", nextID)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(object{
				"success": true,
				"data": object{
					"fileId": fid,
					"name":   name,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		MinRequestInterval: -1,
		RoutePolicyURL:     srv.URL + "/route",
		AllowAnyHost:       true,
	})
	cli.SyncCredential(Credential{
		Authorization: makeTestAuth("13900139000", time.Now().Add(30*24*time.Hour)),
		Mode:          ModePersonalNew,
		APIHost:       srv.URL + "/hcy",
	})

	dir, err := cli.EnsureFolder(context.Background(), "/Media/剧集/华语剧集/Example Show (2025)/Season 1")
	if err != nil || dir == nil {
		t.Fatalf("cloud139 EnsureFolder 多级分类目录失败: err=%v dir=%+v", err, dir)
	}
	wantCreated := []string{"Media", "剧集", "华语剧集", "Example Show (2025)", "Season 1"}
	mu.Lock()
	gotCreated := append([]string(nil), createdNames...)
	mu.Unlock()
	if !reflect.DeepEqual(gotCreated, wantCreated) {
		t.Fatalf("cloud139 逐级建目录顺序偏差: got %v, want %v", gotCreated, wantCreated)
	}
}
