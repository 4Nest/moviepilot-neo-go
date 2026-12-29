package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// TestGY1A_GY04_HostBridgeNormalizesStorageSlugAndBlocksCloudLocalTarget 验证 Host Bridge：
// 1) /host/v1/storage/{list,read,write} 统一将光鸭/139/115 别名归一化后再传给 StorageGateway；
// 2) target=cloud 搭配 storage=local 时 403 拒绝；
// 3) guangya 与 u115 白名单严格隔离。
func TestGY1A_GY04_HostBridgeNormalizesStorageSlugAndBlocksCloudLocalTarget(t *testing.T) {
	tmp := t.TempDir()
	rec := &batch7bCloudStorageRecorder{}
	dirs := &batch7bDirsStub{
		dirs: []pluginsdk.DirectoryMapping{
			{
				Name:           "lib-115",
				Storage:        "u115",
				DownloadPath:   "/115Only",
				LibraryStorage: "u115",
				LibraryPath:    "/115Only",
			},
			{
				Name:           "lib-guangya",
				Storage:        "guangya",
				DownloadPath:   "/GuangYaOnly",
				LibraryStorage: "guangya",
				LibraryPath:    "/GuangYaOnly",
			},
		},
	}
	mgr, err := NewManager(Config{
		PluginsDir: filepath.Join(tmp, "plugins"),
		ConfigDir:  tmp,
	}, Capabilities{
		Directories: dirs,
		Storage:     rec,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	manifest := pluginsdk.Manifest{
		APIVersion:       1,
		Runtime:          pluginsdk.RuntimeBinary,
		ID:               "GY1ABridgePlug",
		StorageNamespace: "GY1ABridgePlug",
		Version:          "1.0.0",
		Binary:           "plug",
		Permissions:      []string{pluginsdk.PermStorageRead, pluginsdk.PermStorageWrite},
	}
	mp := newManagedPlugin(filepath.Join(tmp, "plugins", "GY1ABridgePlug"), manifest)
	mp.grants = &PluginGrantRecord{
		PluginID: manifest.ID,
		Version:  manifest.Version,
		Granted:  []string{pluginsdk.PermStorageRead, pluginsdk.PermStorageWrite},
	}
	mgr.mu.Lock()
	mgr.plugins[normalizePluginIDKey(manifest.ID)] = mp
	mgr.mu.Unlock()
	token := "gy1a-bridge-token"
	mgr.registerPluginToken(mp, token)
	h := mgr.buildHostBridgeHandler()

	doReq := func(method, urlPath string, body []byte) *httptest.ResponseRecorder {
		var rdr io.Reader
		if body != nil {
			rdr = bytes.NewReader(body)
		}
		req := httptest.NewRequest(method, urlPath, rdr)
		req.Header.Set(pluginsdk.HeaderPluginToken, token)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rw := httptest.NewRecorder()
		h.ServeHTTP(rw, req)
		return rw
	}

	// 1. list/read/write 传光鸭别名 GuangYaPan / gy 必须被归一化为 "guangya" 透传给网关
	if rw := doReq(http.MethodGet, "/host/v1/storage/list?storage=GuangYaPan&path=/GuangYaOnly/Movies", nil); rw.Code != http.StatusOK {
		t.Fatalf("list(GuangYaPan) 应返回 200，实际=%d body=%s", rw.Code, rw.Body.String())
	}
	if rw := doReq(http.MethodGet, "/host/v1/storage/read?storage=gy&path=/GuangYaOnly/Movies/sub.srt", nil); rw.Code != http.StatusOK {
		t.Fatalf("read(gy) 应返回 200，实际=%d body=%s", rw.Code, rw.Body.String())
	}
	writeBody, _ := json.Marshal(pluginsdk.StorageWriteRequest{
		Target:        pluginsdk.StorageWriteTargetCloud,
		Storage:       "GuangYaPan",
		Path:          "/GuangYaOnly/Movies/sub.srt",
		Overwrite:     true,
		ContentBase64: "c3Vi",
	})
	if rw := doReq(http.MethodPost, "/host/v1/storage/write", writeBody); rw.Code != http.StatusOK {
		t.Fatalf("write(GuangYaPan) 应返回 200，实际=%d body=%s", rw.Code, rw.Body.String())
	}

	rec.mu.Lock()
	listed := append([]string(nil), rec.listedPaths...)
	reads := append([]StorageReadRequest(nil), rec.readReqs...)
	writes := append([]StorageWriteFileRequest(nil), rec.writeReqs...)
	rec.mu.Unlock()

	if len(listed) != 1 || listed[0] != "guangya:/GuangYaOnly/Movies" {
		t.Fatalf("list 透传 storage 应归一化为 guangya，实际=%v", listed)
	}
	if len(reads) != 1 || reads[0].Storage != "guangya" {
		t.Fatalf("read 透传 storage 应归一化为 guangya，实际=%+v", reads)
	}
	if len(writes) != 1 || writes[0].Storage != "guangya" {
		t.Fatalf("write 透传 storage 应归一化为 guangya，实际=%+v", writes)
	}

	// 2. target=cloud + storage=local 必须被 403 拒绝
	localCloudBody, _ := json.Marshal(pluginsdk.StorageWriteRequest{
		Target:        pluginsdk.StorageWriteTargetCloud,
		Storage:       "local",
		Path:          "/115Only/sub.srt",
		Overwrite:     true,
		ContentBase64: "c3Vi",
	})
	if rw := doReq(http.MethodPost, "/host/v1/storage/write", localCloudBody); rw.Code != http.StatusForbidden {
		t.Fatalf("target=cloud + storage=local 应返回 403，实际=%d body=%s", rw.Code, rw.Body.String())
	}

	// 3. u115 访问 /GuangYaOnly 必须 403，guangya 访问 /115Only 必须 403
	cross1, _ := json.Marshal(pluginsdk.StorageWriteRequest{
		Target:        pluginsdk.StorageWriteTargetCloud,
		Storage:       "u115",
		Path:          "/GuangYaOnly/sub.srt",
		Overwrite:     true,
		ContentBase64: "c3Vi",
	})
	if rw := doReq(http.MethodPost, "/host/v1/storage/write", cross1); rw.Code != http.StatusForbidden {
		t.Fatalf("u115 写 /GuangYaOnly 应返回 403，实际=%d", rw.Code)
	}
	cross2, _ := json.Marshal(pluginsdk.StorageWriteRequest{
		Target:        pluginsdk.StorageWriteTargetCloud,
		Storage:       "guangya",
		Path:          "/115Only/sub.srt",
		Overwrite:     true,
		ContentBase64: "c3Vi",
	})
	if rw := doReq(http.MethodPost, "/host/v1/storage/write", cross2); rw.Code != http.StatusForbidden {
		t.Fatalf("guangya 写 /115Only 应返回 403，实际=%d", rw.Code)
	}
}
