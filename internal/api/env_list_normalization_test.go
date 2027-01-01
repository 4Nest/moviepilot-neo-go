package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

func TestHandleGetEnv_NormalizesStringifiedJSONArrayNetworkSettings(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "test.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	// 模拟历史 DB / app.env 以 JSON 数组字符串形态写入的网段与 NO_PROXY
	if err := database.SetConfig(ctx, "Env:IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", `["198.18.0.0/15"]`); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Env:SECURITY_IMAGE_DOMAINS", `["image.tmdb.org", "cdn.example.com"]`); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Env:NO_PROXY", `["localhost", "127.0.0.1"]`); err != nil {
		t.Fatal(err)
	}

	mgr := config.NewManager(&config.BootstrapConfig{ProjectName: "MoviePilot"}, database)
	srv := NewServer(Dependencies{DB: database, Config: mgr})

	getEnv := func() map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/system/env", nil)
		rec := httptest.NewRecorder()
		srv.handleGetEnv(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /system/env status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			Success bool           `json:"success"`
			Data    map[string]any `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Data
	}

	data := getEnv()
	if got := data["IMAGE_PROXY_ALLOWED_PRIVATE_RANGES"]; !reflect.DeepEqual(got, []any{"198.18.0.0/15"}) {
		t.Fatalf("GET /system/env 必须将字符串化 JSON 数组归一化为真实数组，实际=%#v", got)
	}
	if got := data["SECURITY_IMAGE_DOMAINS"]; !reflect.DeepEqual(got, []any{"image.tmdb.org", "cdn.example.com"}) {
		t.Fatalf("SECURITY_IMAGE_DOMAINS 应归一化为真实数组，实际=%#v", got)
	}
	if got := data["NO_PROXY"]; got != "localhost,127.0.0.1" {
		t.Fatalf("NO_PROXY 应归一化为逗号分隔文本，实际=%#v", got)
	}

	// 保存后再次读取往返校验：不会再退化回带方括号/引号的字符串
	body, _ := json.Marshal(map[string]any{
		"IMAGE_PROXY_ALLOWED_PRIVATE_RANGES": []string{"198.18.0.0/15", "fc00::/18"},
		"NO_PROXY":                           "localhost,127.0.0.1",
	})
	postReq := httptest.NewRequest(http.MethodPost, "/api/v1/system/env", bytes.NewReader(body))
	postRec := httptest.NewRecorder()
	srv.handleSetEnv(postRec, postReq)
	if postRec.Code != http.StatusOK {
		t.Fatalf("POST /system/env status=%d body=%s", postRec.Code, postRec.Body.String())
	}

	dataAfter := getEnv()
	if got := dataAfter["IMAGE_PROXY_ALLOWED_PRIVATE_RANGES"]; !reflect.DeepEqual(got, []any{"198.18.0.0/15", "fc00::/18"}) {
		t.Fatalf("保存后重新打开应稳定返回规范数组，实际=%#v", got)
	}
}
