package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func makeTestCloud139Auth(phone string, exp time.Time) string {
	raw := fmt.Sprintf("web:%s:tokA|tokB|tokC|%d", phone, exp.UnixMilli())
	return base64.StdEncoding.EncodeToString([]byte(raw))
}

func TestCloud139StorageEndpointsAndStrmRedirectFlow(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/route":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"routePolicyList": []map[string]any{
						{"modName": "personal", "httpsUrl": srv.URL + "/hcy"},
					},
				},
			})
		case "/quota":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"diskSize":     204800,
					"freeDiskSize": 102400,
				},
			})
		case "/hcy/file/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"items": []map[string]any{
						{"fileId": "f139-1", "name": "Dune (2024).mkv", "type": "file", "size": 4096},
					},
					"nextPageCursor": nil,
				},
			})
		case "/hcy/file/create":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"fileId": "d139-new",
					"name":   body["name"],
				},
			})
		case "/hcy/file/update", "/hcy/recyclebin/batchTrash":
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		case "/hcy/file/getDownloadUrl":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"url":       "https://origin.139.com/Dune.mkv",
					"cdnSwitch": true,
					"cdnUrl":    "https://cdn.139.com/Dune.mkv?Expires=1999999999",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c139 := cloud139.NewClient(cloud139.Config{
		MinRequestInterval: -1,
		RoutePolicyURL:     srv.URL + "/route",
		QuotaURL:           srv.URL + "/quota",
		AllowAnyHost:       true,
	})
	auth := makeTestCloud139Auth("13800138000", time.Now().Add(30*24*time.Hour))
	c139.SyncCredential(cloud139.Credential{
		Authorization: auth,
		Mode:          cloud139.ModePersonalNew,
	})

	// 1. 测试 STRM Writer 生成 /redirect/s/u139/f/<file_id>/<sig>/<filename> 与 RedirectHandler 302 签发
	memStore := strm.NewMemoryStore()
	secret := "test-sign-secret-139"
	rel, err := domain.NewMediaRelPath("Movies/Dune (2024)/Dune (2024).mkv")
	if err != nil {
		t.Fatal(err)
	}
	writer := strm.NewWriter(strm.WriterConfig{
		Projector:       domain.PathProjector{CloudRoot: "/media", StrmRoot: t.TempDir()},
		RedirectBaseURL: "http://127.0.0.1:4500/redirect",
		SigningSecret:   secret,
		Store:           memStore,
	})
	res, err := writer.WriteAtomic(context.Background(), strm.WriteInput{
		MediaRelPath: rel,
		StorageSlug:  "u139",
		RemoteFileID: "f139-1",
		CloudPath:    "/media/Movies/Dune (2024)/Dune (2024).mkv",
		FileSize:     4096,
		Source:       "organize",
		CloudUploaded: true,
	})
	if err != nil {
		t.Fatalf("WriteAtomic failed: %v", err)
	}
	strmURL := strings.TrimSpace(res.Content)
	if !strings.Contains(strmURL, "/redirect/s/u139/f/f139-1/") || !strings.HasSuffix(strmURL, "/Dune (2024).mkv") {
		t.Fatalf("unexpected u139 strm url: %q", strmURL)
	}

	rh := strm.NewRedirectHandler(c139, memStore, nil, secret)
	reqURL := strings.ReplaceAll(strings.TrimPrefix(strmURL, "http://127.0.0.1:4500"), " ", "%20")
	req := httptest.NewRequest(http.MethodGet, reqURL, nil)
	rec := httptest.NewRecorder()
	rh.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302 redirect, got %d body=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "https://cdn.139.com/Dune.mkv") {
		t.Fatalf("unexpected redirect location: %q", loc)
	}

	// 2. 测试 API 层 /cloud/139/status, /cloud/139/test, /storage/{list,mkdir,rename,delete,usage}
	s := NewServer(Dependencies{
		Cloud139: c139,
	})
	doReq := func(handler func(http.ResponseWriter, *http.Request), method, target string, payload any) *httptest.ResponseRecorder {
		var rBody bytes.Buffer
		if payload != nil {
			_ = json.NewEncoder(&rBody).Encode(payload)
		}
		hReq := httptest.NewRequest(method, target, &rBody)
		hRec := httptest.NewRecorder()
		handler(hRec, hReq)
		return hRec
	}

	if r := doReq(s.handleCloud139Status, http.MethodGet, "/api/v1/cloud/139/status", nil); r.Code != 200 || !strings.Contains(r.Body.String(), `"healthy":true`) {
		t.Fatalf("handleCloud139Status failed: %d %s", r.Code, r.Body.String())
	}
	if r := doReq(s.handleCloud139Test, http.MethodPost, "/api/v1/cloud/139/test", map[string]any{"authorization": auth, "mode": "personal_new"}); r.Code != 200 || !strings.Contains(r.Body.String(), `"success":true`) {
		t.Fatalf("handleCloud139Test failed: %d %s", r.Code, r.Body.String())
	}
	if r := doReq(s.handleStorageList, http.MethodPost, "/api/v1/storage/list", map[string]any{"storage": "u139", "path": "/"}); r.Code != 200 || !strings.Contains(r.Body.String(), `"f139-1"`) {
		t.Fatalf("handleStorageList u139 failed: %d %s", r.Code, r.Body.String())
	}
	if r := doReq(s.handleStorageMkdir, http.MethodPost, "/api/v1/storage/mkdir", map[string]any{"storage": "u139", "path": "/", "name": "NewDir"}); r.Code != 200 || !strings.Contains(r.Body.String(), `"success":true`) {
		t.Fatalf("handleStorageMkdir u139 failed: %d %s", r.Code, r.Body.String())
	}
	if r := doReq(s.handleStorageRename, http.MethodPost, "/api/v1/storage/rename", map[string]any{"storage": "u139", "fileid": "f139-1", "new_name": "Dune2.mkv"}); r.Code != 200 || !strings.Contains(r.Body.String(), `"success":true`) {
		t.Fatalf("handleStorageRename u139 failed: %d %s", r.Code, r.Body.String())
	}
	if r := doReq(s.handleStorageDelete, http.MethodPost, "/api/v1/storage/delete", map[string]any{"storage": "u139", "fileid": "f139-1"}); r.Code != 200 || !strings.Contains(r.Body.String(), `"success":true`) {
		t.Fatalf("handleStorageDelete u139 failed: %d %s", r.Code, r.Body.String())
	}
	usageReq := httptest.NewRequest(http.MethodGet, "/api/v1/storage/usage/u139", nil)
	usageReq.SetPathValue("name", "u139")
	usageRec := httptest.NewRecorder()
	s.handleStorageUsage(usageRec, usageReq)
	if usageRec.Code != 200 || !strings.Contains(usageRec.Body.String(), `"configured":true`) {
		t.Fatalf("handleStorageUsage u139 failed: %d %s", usageRec.Code, usageRec.Body.String())
	}
}
