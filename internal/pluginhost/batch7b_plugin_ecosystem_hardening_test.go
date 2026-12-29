package pluginhost

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// ==================== H10-R27-02: 云盘存储根目录隔离校验 ====================

type batch7bCloudStorageRecorder struct {
	mu          sync.Mutex
	listedPaths []string
	readReqs    []StorageReadRequest
	writeReqs   []StorageWriteFileRequest
}

func (r *batch7bCloudStorageRecorder) ListFiles(_ context.Context, storage, dirPath string) ([]pluginsdk.StorageEntry, error) {
	r.mu.Lock()
	r.listedPaths = append(r.listedPaths, storage+":"+dirPath)
	r.mu.Unlock()
	return []pluginsdk.StorageEntry{{Name: "ok.nfo", Path: dirPath + "/ok.nfo", Storage: storage}}, nil
}

func (r *batch7bCloudStorageRecorder) OpenRead(_ context.Context, req StorageReadRequest) (*StorageReadResult, error) {
	r.mu.Lock()
	r.readReqs = append(r.readReqs, req)
	r.mu.Unlock()
	return &StorageReadResult{
		Stream:      io.NopCloser(strings.NewReader("CLOUD_OK_DATA")),
		Name:        "ok.nfo",
		Size:        int64(len("CLOUD_OK_DATA")),
		ContentType: "text/plain",
	}, nil
}

func (r *batch7bCloudStorageRecorder) WriteFile(_ context.Context, req StorageWriteFileRequest, content io.Reader) (*pluginsdk.StorageWriteResponse, error) {
	b, _ := io.ReadAll(content)
	r.mu.Lock()
	r.writeReqs = append(r.writeReqs, req)
	r.mu.Unlock()
	return &pluginsdk.StorageWriteResponse{
		Success: true,
		Path:    req.Path,
		Target:  req.Target,
		Size:    int64(len(b)),
	}, nil
}

type batch7bDirsStub struct {
	dirs []pluginsdk.DirectoryMapping
}

func (d *batch7bDirsStub) ListDirectories(_ context.Context) ([]pluginsdk.DirectoryMapping, error) {
	return d.dirs, nil
}

func TestBatch7B_R2702_CloudStorageRootIsolation(t *testing.T) {
	tmp := t.TempDir()
	allowedLocal := filepath.Join(tmp, "local_movies")
	rec := &batch7bCloudStorageRecorder{}
	dirs := &batch7bDirsStub{
		dirs: []pluginsdk.DirectoryMapping{
			{
				Name:           "movies-115",
				Storage:        "local",
				LibraryStorage: "u115",
				DownloadPath:   allowedLocal,
				LibraryPath:    "/Media/Movies",
			},
			{
				Name:           "tv-139",
				Storage:        "u139",
				DownloadPath:   "/Cloud139/Downloads",
				LibraryStorage: "u139",
				LibraryPath:    "/Cloud139/Library",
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
		ID:               "CloudGuardPlug",
		StorageNamespace: "CloudGuardPlug",
		Version:          "1.0.0",
		Binary:           "plug",
		Permissions:      []string{pluginsdk.PermStorageRead, pluginsdk.PermStorageWrite},
	}
	mp := newManagedPlugin(filepath.Join(tmp, "plugins", "CloudGuardPlug"), manifest)
	mp.grants = &PluginGrantRecord{
		PluginID: "CloudGuardPlug",
		Version:  "1.0.0",
		Granted:  []string{pluginsdk.PermStorageRead, pluginsdk.PermStorageWrite},
	}
	mgr.mu.Lock()
	mgr.plugins[normalizePluginIDKey(manifest.ID)] = mp
	mgr.mu.Unlock()
	token := "batch7b-cloud-token"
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

	// 1. 越权云盘路径必须全部 403 拒绝（含非授权目录、前缀碰撞、未授权存储、空 path 裸 pick_code、写下载目录）
	denyGETs := []string{
		"/host/v1/storage/list?storage=u115&path=/PrivateVault",
		"/host/v1/storage/list?storage=115&path=/Media/MoviesEvil",
		"/host/v1/storage/list?storage=alipan&path=/Media/Movies",
		"/host/v1/storage/read?storage=u115&path=/PrivateVault/secret.txt",
		"/host/v1/storage/read?storage=cloud115&path=/Media/MoviesEvil/secret.txt",
		"/host/v1/storage/read?storage=u115&pick_code=pc_private_only",
	}
	for _, u := range denyGETs {
		rw := doReq(http.MethodGet, u, nil)
		if rw.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for %s, got %d body=%s", u, rw.Code, rw.Body.String())
		}
	}

	denyWrites := []pluginsdk.StorageWriteRequest{
		{Target: pluginsdk.StorageWriteTargetCloud, Storage: "u115", Path: "/PrivateVault/pwn.nfo", Overwrite: true, ContentBase64: "cHdu"},
		{Target: pluginsdk.StorageWriteTargetCloud, Storage: "115", Path: "/Media/MoviesEvil/pwn.nfo", Overwrite: true, ContentBase64: "cHdu"},
		{Target: pluginsdk.StorageWriteTargetCloud, Storage: "u139", Path: "/Cloud139/Downloads/pwn.srt", Overwrite: true, ContentBase64: "cHdu"},
		{Target: pluginsdk.StorageWriteTargetCloud, Storage: "alipan", Path: "/Media/Movies/pwn.nfo", Overwrite: true, ContentBase64: "cHdu"},
	}
	for _, wp := range denyWrites {
		raw, _ := json.Marshal(wp)
		rw := doReq(http.MethodPost, "/host/v1/storage/write", raw)
		if rw.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for cloud write %+v, got %d body=%s", wp, rw.Code, rw.Body.String())
		}
	}

	rec.mu.Lock()
	if len(rec.listedPaths) != 0 || len(rec.readReqs) != 0 || len(rec.writeReqs) != 0 {
		rec.mu.Unlock()
		t.Fatalf("denied requests must never reach StorageGateway: listed=%v read=%v write=%v", rec.listedPaths, rec.readReqs, rec.writeReqs)
	}
	rec.mu.Unlock()

	// 2. 合法授权云盘路径必须放行（支持别名 u115/115、u139/139 与路径规范化）
	if rw := doReq(http.MethodGet, "/host/v1/storage/list?storage=115&path=/Media/Movies/Sub/", nil); rw.Code != http.StatusOK {
		t.Fatalf("expected 200 for allowed u115 list, got %d body=%s", rw.Code, rw.Body.String())
	}
	if rw := doReq(http.MethodGet, "/host/v1/storage/read?storage=cloud115&path=/Media/Movies/a.mkv&pick_code=pc1", nil); rw.Code != http.StatusOK {
		t.Fatalf("expected 200 for allowed u115 read, got %d body=%s", rw.Code, rw.Body.String())
	}
	okWrite115, _ := json.Marshal(pluginsdk.StorageWriteRequest{
		Target:        pluginsdk.StorageWriteTargetCloud,
		Storage:       "u115",
		Path:          "/Media/Movies/movie.nfo",
		Overwrite:     true,
		ContentBase64: "PG1vdmllLz4=",
	})
	if rw := doReq(http.MethodPost, "/host/v1/storage/write", okWrite115); rw.Code != http.StatusOK {
		t.Fatalf("expected 200 for allowed u115 write, got %d body=%s", rw.Code, rw.Body.String())
	}
	okWrite139, _ := json.Marshal(pluginsdk.StorageWriteRequest{
		Target:        pluginsdk.StorageWriteTargetCloud,
		Storage:       "139",
		Path:          "/Cloud139/Library/show.srt",
		Overwrite:     false,
		ContentBase64: "c3J0",
	})
	if rw := doReq(http.MethodPost, "/host/v1/storage/write", okWrite139); rw.Code != http.StatusOK {
		t.Fatalf("expected 200 for allowed u139 write, got %d body=%s", rw.Code, rw.Body.String())
	}

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.listedPaths) != 1 || rec.listedPaths[0] != "u115:/Media/Movies/Sub" {
		t.Fatalf("unexpected allowed listedPaths: %v", rec.listedPaths)
	}
	if len(rec.readReqs) != 1 || rec.readReqs[0].Path != "/Media/Movies/a.mkv" {
		t.Fatalf("unexpected allowed readReqs: %+v", rec.readReqs)
	}
	if len(rec.writeReqs) != 2 || rec.writeReqs[0].Path != "/Media/Movies/movie.nfo" || rec.writeReqs[1].Path != "/Cloud139/Library/show.srt" {
		t.Fatalf("unexpected allowed writeReqs: %+v", rec.writeReqs)
	}
}

// ==================== H10-R27-03: 插件 ID 大小写规范化与命名空间唯一归属 ====================

func newBatch7BManager(t *testing.T) *Manager {
	t.Helper()
	tmpDir := t.TempDir()
	m, err := NewManager(Config{
		PluginsDir:  filepath.Join(tmpDir, "plugins"),
		ConfigDir:   tmpDir,
		RunDir:      filepath.Join(tmpDir, "run"),
		Superuser:   "admin",
		CoreVersion: "1.0.0",
	}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	t.Cleanup(func() { _ = m.Shutdown(context.Background()) })
	return m
}

func writeBatch7BManifestDir(t *testing.T, pluginsDir, dirName, manifestID, storageNS string, perms []string) {
	t.Helper()
	dir := filepath.Join(pluginsDir, dirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir plugin dir: %v", err)
	}
	permLines := make([]string, 0, len(perms))
	for _, p := range perms {
		permLines = append(permLines, fmt.Sprintf("  - %s", p))
	}
	content := fmt.Sprintf("api_version: 1\nid: %s\nname: %s\nversion: 1.0.0\nruntime: binary\nbinary: bin/plugin\nstorage_namespace: %s\n", manifestID, manifestID, storageNS)
	if len(permLines) > 0 {
		content += "permissions:\n" + strings.Join(permLines, "\n") + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(content), 0o644); err != nil {
		t.Fatalf("write manifest.yaml: %v", err)
	}
}

func batch7bBridgeRequest(handler http.Handler, method, reqPath, token string, body []byte) (*httptest.ResponseRecorder, map[string]any) {
	req := httptest.NewRequest(method, "http://plugin-host"+reqPath, bytes.NewReader(body))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set(pluginsdk.HeaderPluginToken, token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	var parsed map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &parsed)
	return rec, parsed
}

const batch7bStubPluginSrc = `package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
)

func main() {
	sock := os.Getenv("MP_PLUGIN_SOCKET")
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		os.Exit(2)
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func(conn net.Conn) {
			defer conn.Close()
			br := bufio.NewReader(conn)
			for {
				reqLine, err := br.ReadString('\n')
				if err != nil {
					return
				}
				parts := strings.Fields(reqLine)
				cl := 0
				for {
					h, err := br.ReadString('\n')
					if err != nil {
						return
					}
					if h == "\r\n" || h == "\n" {
						break
					}
					if strings.HasPrefix(strings.ToLower(h), "content-length:") {
						_, _ = fmt.Sscanf(strings.TrimSpace(h[len("content-length:"):]), "%d", &cl)
					}
				}
				if cl > 0 {
					_, _ = io.CopyN(io.Discard, br, int64(cl))
				}
				p := ""
				if len(parts) >= 2 {
					p = parts[1]
				}
				body := "{\"ok\":true,\"enabled\":true}"
				if !strings.Contains(p, "health") && !strings.Contains(p, "init") {
					body = "{\"ok\":true}"
				}
				_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: keep-alive\r\n\r\n%s", len(body), body)
			}
		}(c)
	}
}
`

func batch7bBuildStubBinary(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	bin := filepath.Join(dir, "stub-plugin")
	if err := os.WriteFile(src, []byte(batch7bStubPluginSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-o", bin, src)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build stub plugin failed: %v: %s", err, out)
	}
	raw, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func batch7bBuildTarGz(t *testing.T, archivePath, manifestYAML string, binBytes []byte) {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	if err := tw.WriteHeader(&tar.Header{Name: "manifest.yaml", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(manifestYAML))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(manifestYAML)); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: "bin/plugin", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(binBytes))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(binBytes); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archivePath, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestBatch7B_R2703_PluginIDCaseConflictAndNamespaceIsolation(t *testing.T) {
	ctx := context.Background()

	t.Run("discover_rejects_case_variant_shared_namespace", func(t *testing.T) {
		m := newBatch7BManager(t)
		perms := []string{
			pluginsdk.PermKVRead, pluginsdk.PermKVWrite,
			pluginsdk.PermConfigRead, pluginsdk.PermConfigWrite,
		}
		writeBatch7BManifestDir(t, m.cfg.PluginsDir, "a-victim-dir", "CaseVictim", "sharedns", perms)
		writeBatch7BManifestDir(t, m.cfg.PluginsDir, "b-attacker-dir", "casevictim", "sharedns", perms)

		manifests, err := m.Discover(ctx)
		if err != nil {
			t.Fatalf("Discover failed: %v", err)
		}
		if len(manifests) != 1 || manifests[0].ID != "CaseVictim" {
			t.Fatalf("expected only CaseVictim loaded, got %+v", manifests)
		}
		m.mu.RLock()
		if len(m.plugins) != 1 || m.plugins["casevictim"] == nil || m.plugins["casevictim"].getManifest().ID != "CaseVictim" {
			m.mu.RUnlock()
			t.Fatalf("expected single canonical lowercase map entry for CaseVictim, got keys=%d", len(m.plugins))
		}
		m.mu.RUnlock()
		if !m.isNamespaceOwnedBy("sharedns", "CaseVictim") || m.isNamespaceOwnedBy("sharedns", "casevictim") {
			t.Fatalf("namespace ownership must strictly match canonical plugin ID")
		}
	})

	t.Run("discover_rejects_case_variant_without_evicting_victim_namespace", func(t *testing.T) {
		m := newBatch7BManager(t)
		perms := []string{pluginsdk.PermKVRead, pluginsdk.PermConfigRead}
		writeBatch7BManifestDir(t, m.cfg.PluginsDir, "a-victim-dir", "FooNs", "victimns", perms)
		writeBatch7BManifestDir(t, m.cfg.PluginsDir, "b-attacker-dir", "foons", "attackerns", perms)

		manifests, err := m.Discover(ctx)
		if err != nil {
			t.Fatalf("Discover failed: %v", err)
		}
		if len(manifests) != 1 || manifests[0].ID != "FooNs" {
			t.Fatalf("expected only FooNs discovered, got %+v", manifests)
		}
		if _, err := m.UpdatePluginGrants(ctx, "FooNs", perms, "admin"); err != nil {
			t.Fatalf("grant victim perms failed: %v", err)
		}
		if err := m.saveConfig(ctx, "victimns", map[string]any{"token": "victim-ok"}); err != nil {
			t.Fatal(err)
		}
		if err := m.setKV(ctx, "victimns", "state", "victim-kv-ok"); err != nil {
			t.Fatal(err)
		}
		if !m.isNamespaceOwnedBy("victimns", "FooNs") {
			t.Fatalf("victimns ownership must remain intact for FooNs")
		}
		if m.isNamespaceOwnedBy("attackerns", "foons") {
			t.Fatalf("rejected case-variant foons must not claim attackerns")
		}

		mpVictim := m.findPlugin("FooNs")
		m.registerPluginToken(mpVictim, "tok-batch7b-foons")
		handler := m.buildHostBridgeHandler()
		recCfg, cfgBody := batch7bBridgeRequest(handler, http.MethodGet, "/host/v1/config", "tok-batch7b-foons", nil)
		recKV, kvBody := batch7bBridgeRequest(handler, http.MethodGet, "/host/v1/kv/state", "tok-batch7b-foons", nil)
		if recCfg.Code != http.StatusOK || cfgBody["token"] != "victim-ok" {
			t.Fatalf("victim /config expected 200, got %d body=%v", recCfg.Code, cfgBody)
		}
		if recKV.Code != http.StatusOK || kvBody["value"] != "victim-kv-ok" {
			t.Fatalf("victim /kv expected 200, got %d body=%v", recKV.Code, kvBody)
		}
	})

	t.Run("install_rejects_case_variant_and_preserves_victim_dir_and_clean_uninstall", func(t *testing.T) {
		m := newBatch7BManager(t)
		binBytes := batch7bBuildStubBinary(t)

		// 预置 RealPlugin 位于 victim_dir
		victimDir := filepath.Join(m.cfg.PluginsDir, "victim_dir")
		if err := os.MkdirAll(filepath.Join(victimDir, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		victimManifest := "api_version: 1\nid: RealPlugin\nname: VictimPlugin\nversion: 1.0.0\nruntime: binary\nbinary: bin/plugin\nstorage_namespace: victimspace\n"
		if err := os.WriteFile(filepath.Join(victimDir, "manifest.yaml"), []byte(victimManifest), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(victimDir, "bin", "plugin"), binBytes, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(victimDir, "marker.txt"), []byte("VICTIM_INTACT"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Discover(ctx); err != nil {
			t.Fatalf("Discover victim failed: %v", err)
		}

		// 尝试通过本地归档安装大小写变体 realplugin，必须报错拒绝且不破坏受害者目录与内存状态
		attackerManifest := "api_version: 1\nid: realplugin\nname: AttackerCaseVariant\nversion: 9.9.9\nruntime: binary\nbinary: bin/plugin\nstorage_namespace: attackerSpace\n"
		archivePath := filepath.Join(t.TempDir(), "attacker.tar.gz")
		batch7bBuildTarGz(t, archivePath, attackerManifest, binBytes)

		if _, err := m.InstallFromArchive(ctx, archivePath, "attacker.tar.gz", nil, "admin"); err == nil || !strings.Contains(err.Error(), "大小写冲突") {
			t.Fatalf("expected case-conflict error installing realplugin over RealPlugin, got %v", err)
		}
		if raw, err := os.ReadFile(filepath.Join(victimDir, "marker.txt")); err != nil || string(raw) != "VICTIM_INTACT" {
			t.Fatalf("victim dir must remain untouched, err=%v raw=%q", err, string(raw))
		}
		if _, err := os.Stat(filepath.Join(m.configDir(), "plugin_backups", "realplugin")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("case-variant install must not create backup dir under attacker ID, err=%v", err)
		}
		details := m.ListPluginDetails()
		if len(details) != 1 || details[0].ID != "RealPlugin" || details[0].Version != "1.0.0" {
			t.Fatalf("expected only RealPlugin v1.0.0 in memory, got %+v", details)
		}

		// 正常安装 DemoCasePlug 后拒绝 democaseplug，并验证 Uninstall 无幽灵残留
		arch1 := filepath.Join(t.TempDir(), "DemoCasePlug-1.0.0.tar.gz")
		batch7bBuildTarGz(t, arch1, "api_version: 1\nid: DemoCasePlug\nname: DemoCasePlug\nversion: 1.0.0\nruntime: binary\nbinary: bin/plugin\n", binBytes)
		if _, err := m.InstallFromArchive(ctx, arch1, "DemoCasePlug-1.0.0.tar.gz", nil, "admin"); err != nil {
			t.Fatalf("install DemoCasePlug v1 failed: %v", err)
		}
		arch2 := filepath.Join(t.TempDir(), "democaseplug-2.0.0.tar.gz")
		batch7bBuildTarGz(t, arch2, "api_version: 1\nid: democaseplug\nname: democaseplug\nversion: 2.0.0\nruntime: binary\nbinary: bin/plugin\n", binBytes)
		if _, err := m.InstallFromArchive(ctx, arch2, "democaseplug-2.0.0.tar.gz", nil, "admin"); err == nil {
			t.Fatalf("expected case-variant democaseplug install to fail")
		}
		if _, err := m.Uninstall(ctx, "democaseplug", true); err != nil {
			t.Fatalf("uninstall DemoCasePlug via lowercase alias failed: %v", err)
		}
		if det := m.GetPluginDetail("DemoCasePlug"); det != nil {
			t.Fatalf("expected DemoCasePlug completely removed without zombie entry, got %+v", det)
		}
	})
}

// ==================== H10-R27-04: 插件源配置并发互斥串行化 ====================

type batch7bSlowSysConfigStore struct {
	mu   sync.RWMutex
	data map[string]any
}

func (s *batch7bSlowSysConfigStore) GetConfig(_ context.Context, key string) (any, bool, error) {
	s.mu.RLock()
	v, ok := s.data[key]
	s.mu.RUnlock()
	time.Sleep(4 * time.Millisecond)
	return v, ok, nil
}

func (s *batch7bSlowSysConfigStore) SetConfig(_ context.Context, key string, value any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var norm any
	if err := json.Unmarshal(raw, &norm); err != nil {
		return err
	}
	s.data[key] = norm
	return nil
}

func (s *batch7bSlowSysConfigStore) ListConfigs(_ context.Context) (map[string]any, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]any, len(s.data))
	for k, v := range s.data {
		out[k] = v
	}
	return out, nil
}

func TestBatch7B_R2704_ConcurrentRegistryConfigOperations(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store := &batch7bSlowSysConfigStore{data: make(map[string]any)}

	mgr, err := NewManager(Config{
		PluginsDir:                filepath.Join(tmp, "plugins"),
		ConfigDir:                 tmp,
		AllowLocalRegistryForTest: true,
	}, Capabilities{
		SystemConfig: store,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(ctx)

	// 预置待删除源，验证并发 Add + SaveRegistryAndProxy + Remove 既不丢源也不复活已删源
	if _, err := mgr.AddRegistry(ctx, RegistrySource{
		ID:   "ToDeleteOne",
		Name: "Delete Me",
		URL:  "https://example.com/delete-me/registry.json",
	}); err != nil {
		t.Fatalf("seed ToDeleteOne failed: %v", err)
	}

	const addWorkers = 6
	var wg sync.WaitGroup
	start := make(chan struct{})
	errCh := make(chan error, addWorkers+2)

	for i := range addWorkers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, addErr := mgr.AddRegistry(ctx, RegistrySource{
				ID:   fmt.Sprintf("concurrent-src-%d", idx),
				Name: fmt.Sprintf("Repo-%d", idx),
				URL:  fmt.Sprintf("https://example.com/owner%d/repo%d/registry.json", idx, idx),
			})
			if addErr != nil {
				errCh <- fmt.Errorf("AddRegistry %d: %w", idx, addErr)
			}
		}(i)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		proxy := "https://mirror.example.com/"
		_, saveErr := mgr.SaveRegistryAndProxy(ctx, &RegistrySource{
			ID:   "save-with-proxy",
			Name: "Save With Proxy",
			URL:  "https://example.com/proxy-src/registry.json",
		}, &proxy)
		if saveErr != nil {
			errCh <- fmt.Errorf("SaveRegistryAndProxy: %w", saveErr)
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		if rmErr := mgr.RemoveRegistry(ctx, "todeleteone"); rmErr != nil {
			errCh <- fmt.Errorf("RemoveRegistry: %w", rmErr)
		}
	}()

	close(start)
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatal(e)
	}

	regs, savedProxy, err := mgr.ListRegistries(ctx)
	if err != nil {
		t.Fatalf("ListRegistries failed: %v", err)
	}
	// official + 6 个并发 AddRegistry + 1 个 SaveRegistryAndProxy = 8（ToDeleteOne 必须保持删除态）
	if len(regs) != 1+addWorkers+1 {
		t.Fatalf("expected %d registries without lost updates or resurrection, got %d: %+v", 1+addWorkers+1, len(regs), regs)
	}
	if savedProxy != "https://mirror.example.com/" {
		t.Fatalf("expected persisted proxy https://mirror.example.com/, got %q", savedProxy)
	}
	seen := make(map[string]bool, len(regs))
	for _, r := range regs {
		seen[r.ID] = true
	}
	if seen["ToDeleteOne"] {
		t.Fatalf("deleted registry ToDeleteOne was resurrected by concurrent write")
	}
	for i := range addWorkers {
		id := fmt.Sprintf("concurrent-src-%d", i)
		if !seen[id] {
			t.Fatalf("missing concurrently added registry %q in %+v", id, regs)
		}
	}
	if !seen["save-with-proxy"] {
		t.Fatalf("missing SaveRegistryAndProxy entry in %+v", regs)
	}
}

// ==================== H10-R27-05: 归档目录计数、整数溢出防护与同名展平 ====================

func TestBatch7B_R2705_SafeExtractDirBombOverflowAndSameNameFlatten(t *testing.T) {
	tmp := t.TempDir()

	t.Run("zip_dir_bomb_blocked_by_maxFiles", func(t *testing.T) {
		dirBombZip := filepath.Join(tmp, "dirbomb.zip")
		f, err := os.Create(dirBombZip)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(f)
		for i := range 50 {
			if _, err := zw.Create(fmt.Sprintf("d%03d/", i)); err != nil {
				t.Fatal(err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()

		outDir := filepath.Join(tmp, "out-zip-bomb")
		if err := SafeExtractArchive(dirBombZip, "dirbomb.zip", outDir, 1<<20, 5); err == nil {
			t.Fatalf("expected SafeExtractArchive to reject 50 directory entries when maxFiles=5")
		}
		entries, _ := os.ReadDir(outDir)
		if len(entries) > 5 {
			t.Fatalf("expected at most 5 dirs created before abort, got %d", len(entries))
		}
	})

	t.Run("targz_dir_bomb_blocked_by_maxFiles", func(t *testing.T) {
		dirBombTar := filepath.Join(tmp, "dirbomb.tar.gz")
		var buf bytes.Buffer
		gzw := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gzw)
		for i := range 30 {
			if err := tw.WriteHeader(&tar.Header{
				Name:     fmt.Sprintf("d_%03d", i),
				Typeflag: tar.TypeDir,
				Mode:     0o755,
			}); err != nil {
				t.Fatal(err)
			}
		}
		_ = tw.Close()
		_ = gzw.Close()
		if err := os.WriteFile(dirBombTar, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}

		outDir := filepath.Join(tmp, "out-tar-bomb")
		if err := SafeExtractArchive(dirBombTar, "dirbomb.tar.gz", outDir, 1<<20, 5); err == nil {
			t.Fatalf("expected SafeExtractArchive to reject tar.gz directory bomb when maxFiles=5")
		}
	})

	t.Run("tar_header_size_int64_overflow_rejected", func(t *testing.T) {
		// 先写入一个小文件使 totalBytes > 0，再写入原始 tar 头声明 Size = math.MaxInt64，验证减法检查防溢出
		overflowTarGz := filepath.Join(tmp, "overflow.tar.gz")
		var tarBuf bytes.Buffer
		tw := tar.NewWriter(&tarBuf)
		payload := []byte("hello")
		if err := tw.WriteHeader(&tar.Header{Name: "a.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(payload))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(payload); err != nil {
			t.Fatal(err)
		}
		if err := tw.Flush(); err != nil {
			t.Fatal(err)
		}
		// 构造一个带 PAX size=math.MaxInt64 的 tar 头块
		var paxTarBuf bytes.Buffer
		ptw := tar.NewWriter(&paxTarBuf)
		_ = ptw.WriteHeader(&tar.Header{
			Name:     "huge.bin",
			Typeflag: tar.TypeReg,
			Mode:     0o644,
			Size:     math.MaxInt64,
			Format:   tar.FormatPAX,
		})
		// 拼接前置正常文件与恶意大头（无需写实际字节）
		combined := append(tarBuf.Bytes(), paxTarBuf.Bytes()...)

		var gzBuf bytes.Buffer
		gzw := gzip.NewWriter(&gzBuf)
		_, _ = gzw.Write(combined)
		_ = gzw.Close()
		if err := os.WriteFile(overflowTarGz, gzBuf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}

		outDir := filepath.Join(tmp, "out-overflow")
		err := SafeExtractArchive(overflowTarGz, "overflow.tar.gz", outDir, 1<<20, 100)
		if err == nil || !strings.Contains(err.Error(), "超过安全上限") {
			t.Fatalf("expected size-limit error on MaxInt64 tar header, got %v", err)
		}
	})

	t.Run("same_name_wrapper_dir_flattens_cleanly", func(t *testing.T) {
		// 场景 A：外层目录名与内层可执行文件名相同
		sameNameFileZip := filepath.Join(tmp, "samename-file.zip")
		{
			f, err := os.Create(sameNameFileZip)
			if err != nil {
				t.Fatal(err)
			}
			zw := zip.NewWriter(f)
			w1, _ := zw.Create("SameNamePlug/manifest.yaml")
			_, _ = w1.Write([]byte("api_version: 1\nid: SameNamePlug\nversion: 1.0.0\nbinary: SameNamePlug\n"))
			w2, _ := zw.Create("SameNamePlug/SameNamePlug")
			_, _ = w2.Write([]byte("binary-content"))
			_ = zw.Close()
			_ = f.Close()
		}
		outFileDir := filepath.Join(tmp, "out-samename-file")
		if err := SafeExtractArchive(sameNameFileZip, "samename-file.zip", outFileDir, 1<<20, 100); err != nil {
			t.Fatalf("SafeExtractArchive same-name file flatten failed: %v", err)
		}
		if raw, err := os.ReadFile(filepath.Join(outFileDir, "SameNamePlug")); err != nil || string(raw) != "binary-content" {
			t.Fatalf("flattened binary content mismatch: err=%v raw=%q", err, string(raw))
		}
		if _, err := os.Stat(filepath.Join(outFileDir, "manifest.yaml")); err != nil {
			t.Fatalf("flattened manifest.yaml missing: %v", err)
		}

		// 场景 B：外层目录名与内层子目录名相同
		sameNameDirZip := filepath.Join(tmp, "samename-dir.zip")
		{
			f, err := os.Create(sameNameDirZip)
			if err != nil {
				t.Fatal(err)
			}
			zw := zip.NewWriter(f)
			w1, _ := zw.Create("SameNameDir/manifest.yaml")
			_, _ = w1.Write([]byte("api_version: 1\nid: SameNameDir\nversion: 1.0.0\nbinary: SameNameDir/plug\n"))
			w2, _ := zw.Create("SameNameDir/SameNameDir/plug")
			_, _ = w2.Write([]byte("nested-binary"))
			_ = zw.Close()
			_ = f.Close()
		}
		outSubDir := filepath.Join(tmp, "out-samename-dir")
		if err := SafeExtractArchive(sameNameDirZip, "samename-dir.zip", outSubDir, 1<<20, 100); err != nil {
			t.Fatalf("SafeExtractArchive same-name subdir flatten failed: %v", err)
		}
		if raw, err := os.ReadFile(filepath.Join(outSubDir, "SameNameDir", "plug")); err != nil || string(raw) != "nested-binary" {
			t.Fatalf("flattened nested binary mismatch: err=%v raw=%q", err, string(raw))
		}
	})
}

// ==================== H10-R27-06: ServeAsset 二进制路径归一化拦截 ====================

func TestBatch7B_R2706_ServeAssetBinaryNormalization(t *testing.T) {
	tmp := t.TempDir()
	pluginDir := filepath.Join(tmp, "plugins", "AssetBinPlug")
	if err := os.MkdirAll(filepath.Join(pluginDir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(pluginDir, "ui", "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "manifest.yaml"), []byte("id: AssetBinPlug\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "bin", "demo-bin"), []byte("SECRET_BINARY_BYTES"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "ui", "dist", "index.mjs"), []byte("export default 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr, err := NewManager(Config{
		PluginsDir: filepath.Join(tmp, "plugins"),
		ConfigDir:  tmp,
	}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	// 即使绕过 Normalize() 直接保留 ./ 前缀，ServeAsset 仍必须归一化并拦截所有变体路径
	for _, declaredBin := range []string{"./bin/demo-bin", ".//bin/./demo-bin", "bin/demo-bin"} {
		manifest := pluginsdk.Manifest{
			APIVersion:       1,
			Runtime:          pluginsdk.RuntimeBinary,
			ID:               "AssetBinPlug",
			StorageNamespace: "AssetBinPlug",
			Version:          "1.0.0",
			Binary:           declaredBin,
			Permissions:      []string{pluginsdk.PermUIESM},
		}
		mp := newManagedPlugin(pluginDir, manifest)
		mp.grants = &PluginGrantRecord{
			PluginID: "AssetBinPlug",
			Version:  "1.0.0",
			Granted:  []string{pluginsdk.PermUIESM},
		}
		mgr.mu.Lock()
		mgr.plugins[normalizePluginIDKey(manifest.ID)] = mp
		mgr.mu.Unlock()

		for _, reqRel := range []string{"bin/demo-bin", "./bin/demo-bin", "bin//demo-bin", "manifest.yaml", "./manifest.yaml"} {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/plugin/assets/AssetBinPlug/"+reqRel, nil)
			rw := httptest.NewRecorder()
			mgr.ServeAsset(rw, req, "AssetBinPlug", reqRel)
			if rw.Code != http.StatusForbidden {
				t.Fatalf("declared=%q req=%q expected 403, got %d body=%q", declaredBin, reqRel, rw.Code, rw.Body.String())
			}
		}

		// 合法 ESM 资产在授权 ui:esm 下仍可访问
		reqOK := httptest.NewRequest(http.MethodGet, "/api/v1/plugin/assets/AssetBinPlug/ui/dist/index.mjs", nil)
		rwOK := httptest.NewRecorder()
		mgr.ServeAsset(rwOK, reqOK, "AssetBinPlug", "ui/dist/index.mjs")
		if rwOK.Code != http.StatusOK || !strings.Contains(rwOK.Body.String(), "export default 1") {
			t.Fatalf("declared=%q expected 200 on allowed asset, got %d body=%q", declaredBin, rwOK.Code, rwOK.Body.String())
		}
	}
}

// ==================== H10-R27-07: 插件源 ID 大小写统一匹配与预检/安装穿透缓存 ====================

func TestBatch7B_R2707_RegistryCaseInsensitiveAndForceRefresh(t *testing.T) {
	ctx := context.Background()
	platKey := runtime.GOOS + "/" + runtime.GOARCH

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bypass := strings.Contains(strings.ToLower(r.Header.Get("Cache-Control")), "no-cache") &&
			strings.Contains(strings.ToLower(r.Header.Get("Pragma")), "no-cache")
		ver := "1.0.2"
		sha := strings.Repeat("a", 64)
		if bypass {
			ver = "1.0.3"
			sha = strings.Repeat("b", 64)
		}
		idx := pluginsdk.RegistryIndex{
			SchemaVersion: 1,
			Name:          "Edge Cached Registry",
			Plugins: []pluginsdk.RegistryPlugin{
				{
					ID:         "EdgePlug",
					Name:       "边缘缓存插件",
					Version:    ver,
					APIVersion: pluginsdk.CurrentAPIVersion,
					Runtime:    pluginsdk.RuntimeBinary,
					Artifacts: map[string]pluginsdk.RegistryArtifact{
						platKey: {URL: "https://example.invalid/edge-" + ver + ".tar.gz", SHA256: sha},
					},
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(idx)
	}))
	defer srv.Close()

	tmp := t.TempDir()
	mgr, err := NewManager(Config{
		PluginsDir:                filepath.Join(tmp, "plugins"),
		ConfigDir:                 tmp,
		OfficialRegistryURL:       srv.URL + "/missing-official.json",
		AllowLocalRegistryForTest: true,
	}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(ctx)

	if _, err := mgr.AddRegistry(ctx, RegistrySource{
		ID:      "TeamAlpha",
		Name:    "Team Alpha",
		URL:     srv.URL + "/custom/registry.json",
		Enabled: true,
	}); err != nil {
		t.Fatalf("AddRegistry failed: %v", err)
	}

	// 1. 大小写变体冲突仍拒绝添加
	if _, err := mgr.AddRegistry(ctx, RegistrySource{
		ID:  "teamalpha",
		URL: srv.URL + "/other/registry.json",
	}); !errors.Is(err, ErrRegistryConflict) {
		t.Fatalf("expected ErrRegistryConflict for lowercase teamalpha, got %v", err)
	}

	// 2. 以小写 "teamalpha" 预检安装必须命中 TeamAlpha，且透传防缓存头拿到最新 v1.0.3
	insp, err := mgr.InspectInstall(ctx, InspectInstallRequest{
		RegistryID: "teamalpha",
		PluginID:   "EdgePlug",
	})
	if err != nil {
		t.Fatalf("InspectInstall with lowercase registry_id failed: %v", err)
	}
	if insp.RegistryID != "TeamAlpha" || insp.Version != "1.0.3" || insp.ArtifactSHA256 != strings.Repeat("b", 64) {
		t.Fatalf("expected canonical TeamAlpha v1.0.3 via forceRefresh, got %+v", insp)
	}

	// 3. 以不同大小写 "TEAMALPHA" 调用 RemoveRegistry 必须成功删除
	if err := mgr.RemoveRegistry(ctx, "TEAMALPHA"); err != nil {
		t.Fatalf("RemoveRegistry with uppercase TEAMALPHA failed: %v", err)
	}
	regs, _, err := mgr.ListRegistries(ctx)
	if err != nil {
		t.Fatalf("ListRegistries failed: %v", err)
	}
	if len(regs) != 1 || regs[0].ID != officialRegistryID {
		t.Fatalf("expected only official registry left after removal, got %+v", regs)
	}
}
